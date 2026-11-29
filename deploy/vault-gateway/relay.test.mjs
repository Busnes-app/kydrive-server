import assert from 'node:assert/strict';
import { EventEmitter } from 'node:events';
import { generateKeyPairSync, verify } from 'node:crypto';
import test from 'node:test';
import { historyKeeper } from './netflux.mjs';
import { adminPublicKey, HistoryLedger, RelaySession } from './relay.mjs';

const room = 'a0'.repeat(16);
const { privateKey, publicKey } = generateKeyPairSync('ed25519');

// A fake relay: answers each RPC through reply(data) as the history keeper would.
function fakeRelay(reply) {
  const sent = [];
  const open = () => {
    const socket = new EventEmitter();
    socket.send = raw => {
      const frame = JSON.parse(raw);
      sent.push(frame);
      if (frame[2] !== historyKeeper) return;
      const [txid, data] = JSON.parse(frame[3]);
      const answer = reply(data);
      if (answer) queueMicrotask(() => socket.emit('message', JSON.stringify([0, historyKeeper, 'MSG', 'me', JSON.stringify([txid, ...answer])])));
    };
    socket.terminate = () => {};
    queueMicrotask(() => socket.emit('message', JSON.stringify([0, '', 'IDENT', 'me'])));
    return socket;
  };
  return { open, sent };
}

test('reads stored history size with the anonymous size RPC', async () => {
  const relay = fakeRelay(data => data[0] === 'GET_FILE_SIZE' && data[1] === room ? [null, 1168, null] : ['ERROR', 'EINVAL']);
  const session = new RelaySession(relay.open, privateKey);
  assert.equal(await session.size(room), 1168);
  assert.equal(await session.size('b0'.repeat(17)), 0, 'an ephemeral room stores nothing');
  await assert.rejects(session.size('c0'.repeat(16)));
});

test('removes a room with a signed admin command after a cookie', async () => {
  const relay = fakeRelay(data => {
    const [signature, key, cookie, command, content] = data;
    assert.equal(key, adminPublicKey(privateKey));
    assert.ok(verify(null, Buffer.from(JSON.stringify([cookie, command, content])), publicKey, Buffer.from(signature, 'base64')));
    if (command === 'COOKIE') return ['1|2|3'];
    assert.equal(cookie, '1|2|3');
    assert.deepEqual(content, ['REMOVE_DOCUMENT', { id: content[1].id, reason: 'kydrive purge' }]);
    return content[1].id === room ? ['1|2|3', null] : ['ERROR', content[1].id === 'b0'.repeat(16) ? 'E_REMOVE_CHANNEL' : 'FORBIDDEN'];
  });
  const session = new RelaySession(relay.open, privateKey);
  assert.equal(await session.remove(room), true);
  assert.equal(await session.remove('b0'.repeat(16)), true, 'a room never stored is gone');
  assert.equal(await session.remove('c0'.repeat(16)), false);
  assert.equal(adminPublicKey(privateKey).length, 44);
});

test('a closed relay session fails its calls and reconnects', async () => {
  let opened = 0;
  const open = () => {
    opened++;
    const socket = new EventEmitter();
    socket.terminate = () => {};
    socket.send = () => queueMicrotask(() => socket.emit('close'));
    queueMicrotask(() => socket.emit('message', JSON.stringify([0, '', 'IDENT', 'me'])));
    return socket;
  };
  const session = new RelaySession(open, privateKey);
  await assert.rejects(session.size(room));
  await assert.rejects(session.size(room));
  assert.equal(opened, 2);
});

const org = 'org-1';
const allow = () => async () => true;

test('the ledger charges unmeasured writes until a later reported measurement covers them', async () => {
  let stored = 0;
  const reports = [];
  const relay = { size: async () => stored, remove: async () => true };
  const ledger = new HistoryLedger(relay, async body => { reports.push(body); return []; }, 1e9);
  let seen;
  assert.ok(await ledger.admit(org, room, 100, allow()));
  assert.ok(await ledger.admit(org, room, 50, async bytes => { seen = bytes; return true; }));
  assert.equal(seen, 150, 'the check sees earlier writes and this frame');
  assert.ok(!await ledger.admit(org, room, 70, async () => false));
  assert.equal(ledger.orgs.get(org), 150, 'a refused frame releases its reservation');
  stored = 400;
  await ledger.sync();
  assert.deepEqual(reports.at(-1).history, [{ room, bytes: 400 }]);
  assert.equal(ledger.orgs.get(org), 150, 'a write may still be queued at the relay');
  await ledger.sync();
  assert.equal(ledger.orgs.get(org), undefined, 'the next measurement covers it');
  assert.ok(!ledger.pending.has(room));
  clearTimeout(ledger.timer);
});

test('a failed report keeps the unmeasured bytes', async () => {
  const relay = { size: async () => 10, remove: async () => true };
  const ledger = new HistoryLedger(relay, async () => { throw Error('KyDrive unavailable'); }, 1e9);
  await ledger.admit(org, room, 70, allow());
  await assert.rejects(ledger.sync());
  await assert.rejects(ledger.sync());
  assert.equal(ledger.orgs.get(org), 70);
  clearTimeout(ledger.timer);
});

test('a write during measurement stays charged', async () => {
  let ledger;
  let writes = 1;
  const relay = { size: async () => { if (writes--) await ledger.admit(org, room, 30, allow()); return 5; }, remove: async () => true };
  ledger = new HistoryLedger(relay, async () => [], 1e9);
  await ledger.admit(org, room, 20, allow());
  await ledger.sync();
  await ledger.sync();
  assert.equal(ledger.orgs.get(org), 30);
  clearTimeout(ledger.timer);
});

test('an ephemeral room keeps no charge', async () => {
  const ledger = new HistoryLedger({}, async () => [], 1e9);
  assert.ok(await ledger.admit(org, 'b0'.repeat(17), 40, allow()));
  assert.equal(ledger.orgs.size + ledger.pending.size, 0);
});

// KyDrive's check with delayed answers: measured history plus the gateway's pending bytes must
// fit the quota. No measurement lands while the writes race.
for (const shared of [true, false]) {
  test('concurrent writes stay within the quota, ' + (shared ? 'same room' : 'rooms sharing a quota'), async () => {
    const quota = 1000, measured = 400, frame = 100;
    const ledger = new HistoryLedger({ size: async () => measured, remove: async () => true }, async () => [], 1e9);
    const check = async bytes => {
      await new Promise(resolve => setTimeout(resolve, Math.random() * 20));
      return measured + bytes <= quota;
    };
    const rooms = Array.from({ length: 20 }, (_, i) => shared ? room : 'c' + i.toString(16).padStart(31, '0'));
    const admitted = await Promise.all(rooms.map(r => ledger.admit(org, r, frame, check)));
    const total = admitted.filter(Boolean).length * frame;
    assert.ok(total <= quota - measured, 'admitted ' + total);
    assert.ok(total > 0);
    assert.equal(ledger.orgs.get(org), total, 'refused frames left no reservation');
    assert.ok(await ledger.admit('org-2', room, frame, check), 'another org has its own quota');
    clearTimeout(ledger.timer);
  });
}

test('every pending room is measured within a bounded number of syncs', async () => {
  const measured = new Set();
  const relay = { size: async r => { measured.add(r); return 0; }, remove: async () => true };
  const ledger = new HistoryLedger(relay, async () => [], 1e9);
  const rooms = Array.from({ length: 600 }, (_, i) => 'd' + i.toString(16).padStart(31, '0'));
  for (const r of rooms) await ledger.admit(org, r, 1, allow());
  for (let i = 0; i < 3; i++) {
    await ledger.sync();
    // The first batch keeps writing, which must not starve the rest.
    for (const r of rooms.slice(0, 256)) await ledger.admit(org, r, 1, allow());
  }
  assert.equal(measured.size, rooms.length);
  clearTimeout(ledger.timer);
});

test('retired rooms are deleted and acknowledged on the next report', async () => {
  const reports = [];
  const removed = [];
  const relay = { size: async () => 0, remove: async r => { removed.push(r); return r === room; } };
  const ledger = new HistoryLedger(relay, async body => { reports.push(body); return reports.length === 1 ? [room, 'b0'.repeat(16)] : []; }, 1e9);
  await ledger.sync();
  assert.deepEqual(removed, [room, 'b0'.repeat(16)]);
  await ledger.sync();
  assert.deepEqual(reports[1].removed, [room], 'a failed deletion is not acknowledged');
  assert.deepEqual(ledger.removed, []);
  clearTimeout(ledger.timer);
});

// KY_TEST_RELAY=ws://host:port/cryptpad_websocket and KY_TEST_RELAY_ADMIN_KEY (PEM) run this
// against the pinned relay configured with deploy/vault-gateway/relay-config.js.
test('measures and deletes history on the pinned relay', { skip: !process.env.KY_TEST_RELAY }, async () => {
  const { createPrivateKey } = await import('node:crypto');
  const { readFileSync } = await import('node:fs');
  const { WebSocket } = await import('ws');
  const url = process.env.KY_TEST_RELAY;
  const session = new RelaySession(() => new WebSocket(url), createPrivateKey(readFileSync(process.env.KY_TEST_RELAY_ADMIN_KEY)));
  const channel = [...crypto.getRandomValues(new Uint8Array(16))].map(b => b.toString(16).padStart(2, '0')).join('');
  assert.equal(await session.size(channel), 0);
  const client = new WebSocket(url);
  const frames = [];
  client.on('message', data => frames.push(JSON.parse(data)));
  const wait = async match => {
    for (let i = 0; i < 200 && !frames.some(match); i++) await new Promise(r => setTimeout(r, 25));
    assert.ok(frames.some(match));
  };
  await wait(f => f[2] === 'IDENT');
  client.send(JSON.stringify([1, 'JOIN', channel]));
  await wait(f => f[1] === 'JACK');
  client.send(JSON.stringify([2, 'MSG', historyKeeper, JSON.stringify(['GET_HISTORY', channel, { txid: 't' }])]));
  await wait(f => typeof f[4] === 'string' && f[4].includes('"state":1'));
  client.send(JSON.stringify([3, 'MSG', channel, 'A'.repeat(1000)]));
  await wait(f => f[0] === 3 && f[1] === 'ACK');
  const first = await session.size(channel);
  assert.ok(first > 1000, 'stored history includes the write: ' + first);
  client.send(JSON.stringify([4, 'MSG', channel, 'B'.repeat(1000)]));
  await wait(f => f[0] === 4 && f[1] === 'ACK');
  assert.ok(await session.size(channel) > first + 1000);
  assert.equal(await session.remove(channel), true);
  assert.equal(await session.size(channel), 0, 'the relay deleted the history');
  await wait(f => typeof f[4] === 'string' && f[4].includes('EDELETED'));
  assert.equal(await session.remove(channel), true, 'deleting again is a no-op');
  const { privateKey: stranger } = generateKeyPairSync('ed25519');
  const other = new RelaySession(() => new WebSocket(url), stranger);
  assert.equal(await other.remove(channel), false, 'only the admin key deletes');
  client.terminate();
  for (const s of [session, other]) s.socket?.fail(Error('done'));
});
