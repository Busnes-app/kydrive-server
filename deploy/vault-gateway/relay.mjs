// The gateway's own relay session (decision 9A). CryptPad 2026.10.1 keeps a room's history in
// datastore/<id[0:2]>/<id>.ndjson and .metadata.ndjson; the anonymous GET_FILE_SIZE RPC sums
// both. Retired rooms are deleted with the admin REMOVE_DOCUMENT command, signed by the key
// the relay lists in adminKeys. Clients never reach this session or its commands.
import { createPublicKey, randomBytes, sign } from 'node:crypto';
import { historyKeeper } from './netflux.mjs';

const rpcTimeout = 5000;

// The relay's adminKeys entry for an Ed25519 private key: its raw public key, std base64.
export function adminPublicKey(key) {
  return Buffer.from(createPublicKey(key).export({ format: 'jwk' }).x, 'base64url').toString('base64');
}

export class RelaySession {
  constructor(open, key, timeout = rpcTimeout) {
    this.open = open; // () => WebSocket to the relay
    this.key = key;
    this.timeout = timeout;
    this.public = key && adminPublicKey(key);
    this.socket = null;
  }

  connect() {
    if (this.socket) return this.socket;
    const socket = this.open();
    const pending = new Map();
    let seq = 0;
    let fail, session, failed = false;
    const ready = new Promise((resolve, reject) => {
      // A relay that never identifies fails the session, so the next call reconnects. The timer
      // stays referenced: a caller awaiting identification must see it fire, not an emptied loop.
      const identity = setTimeout(() => fail(Error('relay identity timed out')), this.timeout);
      fail = error => {
        clearTimeout(identity);
        if (failed) return;
        failed = true;
        if (this.socket === session) this.socket = null;
        socket.terminate?.();
        reject(error);
        for (const [, wait] of pending) wait.reject(error);
        pending.clear();
      };
      socket.on('error', fail);
      socket.on('close', () => fail(Error('relay session closed')));
      socket.on('message', data => {
        let frame;
        try { frame = JSON.parse(data.toString()); } catch { return; }
        if (!Array.isArray(frame)) return;
        if (frame[1] === '' && frame[2] === 'IDENT') {
          clearTimeout(identity);
          return resolve();
        }
        if (frame[1] === '' && frame[2] === 'PING') { // keepalive, echoed as netflux does
          frame[2] = 'PONG';
          return socket.send(JSON.stringify(frame));
        }
        if (frame[1] !== historyKeeper || frame[2] !== 'MSG' || typeof frame[4] !== 'string') return;
        let reply;
        try { reply = JSON.parse(frame[4]); } catch { return; }
        const wait = Array.isArray(reply) && pending.get(reply[0]);
        if (!wait) return;
        pending.delete(reply[0]);
        wait.resolve(reply.slice(1));
      });
    });
    ready.catch(() => {});
    this.socket = session = {
      ready,
      send: async data => {
        await ready;
        const txid = randomBytes(8).toString('hex');
        const reply = new Promise((resolve, reject) => {
          const timer = setTimeout(() => {
            pending.delete(txid);
            reject(Error('relay RPC timed out'));
          }, this.timeout);
          pending.set(txid, {
            resolve: value => { clearTimeout(timer); resolve(value); },
            reject: error => { clearTimeout(timer); reject(error); },
          });
        });
        socket.send(JSON.stringify([++seq, 'MSG', historyKeeper, JSON.stringify([txid, data])]));
        return reply;
      },
      fail,
    };
    return this.socket;
  }

  async call(data) {
    const session = this.connect();
    try {
      return await session.send(data);
    } catch (error) {
      session.fail(error);
      throw error;
    }
  }

  // Stored history bytes of a room; an ephemeral (34-character) room stores none.
  async size(room) {
    if (room.length !== 32) return 0;
    const reply = await this.call(['GET_FILE_SIZE', room]);
    if (reply[0] === 'ERROR' || !Number.isSafeInteger(reply[1]) || reply[1] < 0) throw Error('relay size refused');
    return reply[1];
  }

  // Authenticated RPC: sign [cookie, command, content] and send [signature, key, ...signed].
  async signed(cookie, command, content) {
    const message = [cookie, command, content];
    const signature = sign(null, Buffer.from(JSON.stringify(message)), this.key).toString('base64');
    return this.call([signature, this.public, ...message]);
  }

  // Deletes a retired room's history. True when it is gone, including a room never stored.
  async remove(room) {
    if (room.length !== 32) return true;
    const challenge = await this.signed(null, 'COOKIE', '');
    if (typeof challenge[0] !== 'string' || !challenge[0].includes('|')) throw Error('relay cookie refused');
    const reply = await this.signed(challenge[0], 'ADMIN', ['REMOVE_DOCUMENT', { id: room, reason: 'kydrive purge' }]);
    // removeChannel reports a room with neither file as E_REMOVE_CHANNEL (storage.worker.js:2537).
    return reply[0] !== 'ERROR' || reply[1] === 'E_REMOVE_CHANNEL';
  }
}

// HistoryLedger queues the rooms to measure, each in turn, and syncs measurements and relay
// deletions with KyDrive. KyDrive reserves each admitted write in its quota and answers with the
// rooms whose reservations still wait for a measurement, so a restart loses nothing.
export class HistoryLedger {
  constructor(relay, report, delay = 250, budget = 20_000) {
    this.relay = relay;
    this.report = report; // async ({ at, history, removed }) => ({ retire, measure })
    this.delay = delay;
    this.budget = budget; // ms of measuring per sync, well inside KyDrive's one-minute window
    this.pending = new Set(); // rooms to measure, in order
    this.removed = [];
    this.timer = null;
    this.running = null;
  }

  // Queues a room to measure; a room already queued keeps its place.
  touch(room) {
    if (room.length !== 32) return;
    this.pending.add(room);
    this.schedule(this.delay);
  }

  requeue(rooms) {
    this.pending = new Set([...rooms, ...this.pending]);
  }

  schedule(delay) {
    if (this.timer) return;
    this.timer = setTimeout(() => {
      this.timer = null;
      this.sync().catch(() => this.schedule(5000));
    }, delay);
    this.timer.unref?.();
  }

  async sync() {
    if (this.running) return this.running;
    this.running = (async () => {
      const at = Date.now(); // before measuring: KyDrive expires reservations older than this
      // Dequeue the batch first, so a room touched while it is measured stays queued.
      const taken = [...this.pending].slice(0, 256);
      for (const room of taken) this.pending.delete(room);
      const history = [];
      let reply;
      try {
        for (const room of taken) {
          if (Date.now() - at > this.budget) break;
          history.push({ room, bytes: await this.relay.size(room) });
        }
        const removed = this.removed.slice(0, 100);
        reply = await this.report({ at, history, removed });
        this.removed = this.removed.slice(removed.length);
      } catch (error) {
        this.requeue(taken);
        throw error;
      }
      // Rooms the budget left unmeasured go back to the front; KyDrive lists any whose writes
      // the measurement missed, and they rejoin at the back.
      this.requeue(taken.slice(history.length));
      const { retire, measure } = reply;
      for (const room of measure) this.pending.add(room);
      for (const room of retire) {
        if (!this.removed.includes(room) && await this.relay.remove(room)) this.removed.push(room);
      }
      if (this.pending.size || this.removed.length) this.schedule(this.delay);
    })().finally(() => { this.running = null; });
    return this.running;
  }
}
