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
  constructor(open, key) {
    this.open = open; // () => WebSocket to the relay
    this.key = key;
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
      fail = error => {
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
        if (frame[1] === '' && frame[2] === 'IDENT') return resolve();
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
          }, rpcTimeout);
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

// HistoryLedger tracks the history bytes forwarded to each stored room and not yet covered by a
// reported measurement, summed per org, and syncs measurements and relay deletions with KyDrive.
export class HistoryLedger {
  constructor(relay, report, delay = 250) {
    this.relay = relay;
    this.report = report; // async ({ history, removed }) => rooms to retire
    this.delay = delay;
    this.pending = new Map(); // room => { org, forwarded, settling }, in measurement order
    this.orgs = new Map(); // org => bytes forwarded, settling or reserved for its rooms
    this.removed = [];
    this.timer = null;
    this.running = null;
  }

  // Admits a write of frame bytes to room when check(bytes) allows it. The frame is reserved
  // against its org before the check, so concurrent writes to every room of the org (a
  // workspace's quota is part of it) each see the others' bytes.
  async admit(org, room, frame, check) {
    this.charge(org, frame);
    let ok = false;
    try {
      ok = await check(this.orgs.get(org));
    } finally {
      if (ok && room.length === 32) this.touch(org, room, frame);
      else this.charge(org, -frame); // refused, or an ephemeral room, which stores nothing
    }
    return ok;
  }

  charge(org, bytes) {
    const left = (this.orgs.get(org) || 0) + bytes;
    if (left > 0) this.orgs.set(org, left);
    else this.orgs.delete(org);
  }

  // Marks a room to measure; forwarded counts admitted bytes already charged to org.
  touch(org, room, forwarded = 0) {
    if (room.length !== 32) return;
    const entry = this.pending.get(room);
    if (entry) entry.forwarded += forwarded;
    else this.pending.set(room, { org, forwarded, settling: 0 });
    this.schedule(this.delay);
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
      const taken = [...this.pending].slice(0, 256).map(([room, entry]) => ({ room, entry, forwarded: entry.forwarded }));
      const history = [];
      for (const { room } of taken) history.push({ room, bytes: await this.relay.size(room) });
      const removed = this.removed.slice(0, 100);
      const retire = await this.report({ history, removed });
      this.removed = this.removed.slice(removed.length);
      // A write can still be in the relay's queue when it is measured, so bytes leave the ledger
      // only after the next reported measurement. Measured rooms move to the back of the queue.
      for (const { room, entry, forwarded } of taken) {
        this.charge(entry.org, -entry.settling);
        entry.settling = forwarded;
        entry.forwarded -= forwarded;
        this.pending.delete(room);
        if (entry.forwarded || entry.settling) this.pending.set(room, entry);
      }
      for (const room of retire) {
        if (!this.removed.includes(room) && await this.relay.remove(room)) this.removed.push(room);
      }
      if (this.pending.size || this.removed.length) this.schedule(this.delay);
    })().finally(() => { this.running = null; });
    return this.running;
  }
}
