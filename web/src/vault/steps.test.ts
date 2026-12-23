import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { FakeLocks, FakeVault } from './fake.test-support';
import { VaultSession, fingerprint } from './client';

// steps counts what a write costs on a slow connection: requests, and rounds of them. A round is
// everything asked before the answers to the round before arrive, so rounds times the connection's
// delay is about the time the write takes.
const config = { enabled: true, witness_key: 'd2l0bmVzcw==', seen_witness_key: 'c2Vlbg==', origin: location.origin, identity_origin: 'https://id.example' };
let fake: FakeVault, waiting: (() => void)[], asked: string[], rounds: number, stop: () => void;

beforeEach(async () => {
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear();
  const locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
  waiting = []; asked = []; rounds = 0;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    asked.push(`${init?.method ?? 'GET'} ${String(input).replace(/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}/g, ':id')}`);
    await new Promise<void>(r => { waiting.push(r); });
    return fake.fetch(input, init);
  });
  const timer = setInterval(() => { if (waiting.length) { rounds++; for (const go of waiting.splice(0)) go(); } }, 5);
  stop = () => clearInterval(timer);
});
afterEach(() => { stop(); vi.unstubAllGlobals(); });

async function ready() {
  const s = new VaultSession('u1', config, fake.bridge);
  await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
  await s.createKey('correct horse battery staple');
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault);
  fake.record = true;
  await s.loadTree();
  const add = (Name: string) => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name }, vault);
  await add('first');
  asked = []; rounds = 0;
  return { s, vault, add };
}
const count = (kind: RegExp) => asked.filter(a => kind.test(a)).length;
const members = /^GET .*witness\/log-/, feedWitness = /^GET .*vault-witness\/feed-:id$/, nextEpoch = /^GET .*vault-witness\/feed-:id-1$/, receipts = /feed\/receipts/;

it('uploads a small file in 27 rounds of requests', async () => {
  const { s, vault } = await ready();
  await s.upload(vault, '', new File([new Uint8Array(64 << 10)], 'small.bin'), 'small.bin', () => {});
  // It was 56 rounds and 57 requests while each check asked for the same thing up to four times.
  expect([rounds, asked.length]).toEqual([27, 40]);
  expect(s.list('').map(i => i.name)).toEqual(['first', 'small.bin']);
});

it('asks once for what a check compares: the record, the members and the feed together, the feed\'s witness after the feed', async () => {
  const { s } = await ready();
  await s.loadTree();
  expect(rounds).toBe(2);
  expect(asked).toHaveLength(6);
  expect(asked.slice(0, 3).sort()).toEqual(['GET /api/vault-seen-heads?log=0&after=0', expect.stringMatching(members), expect.stringMatching(/^GET .*\/feed\?after=0$/)]);
  // The witness already holds every receipt of the feed, so none is read.
  expect([count(feedWitness), count(nextEpoch), count(receipts)]).toEqual([1, 1, 0]);
});

it('asks the feed\'s witness again once it published or cancelled something', async () => {
  const { s, vault, add } = await ready();
  await add('second');
  // Before the write once; after it once with the feed, and once more after the record was written.
  expect([count(feedWitness), count(nextEpoch)]).toEqual([3, 3]);
  localStorage.setItem(`kydrive-vault-intent:u1:${vault}:left`, '{"intent_id":"left"}');
  asked = [];
  await s.loadTree();
  expect(fake.cancels).toEqual(['left']);
  expect(count(feedWitness)).toBe(2);
});

it('refuses a feed that hides an epoch the witness knows, whenever the witness learns of it', async () => {
  const { s, vault, add } = await ready();
  const next = `feed-${vault}-1`, cp = { head: { log: next, sequence: 2, hash: 'h' }, issued_ms: Date.now(), signature: 'c2ln' };
  fake.checkpoints.set(next, cp);
  await expect(s.loadTree()).rejects.toThrow('older than this device or the witness has seen');
  fake.checkpoints.delete(next);
  await add('second');
  // It appears once the write is recorded: the questions after the record are new ones.
  const real = fake.fetch;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => { if (init?.method === 'PUT' && String(input) === '/api/vault-seen-heads') fake.checkpoints.set(next, cp); return real(input, init); }) as typeof fake.fetch;
  asked = [];
  await add('third').catch(() => {});
  expect(count(nextEpoch)).toBe(3);
});

it('hands the device the checkpoint the witness answered a receipt with', async () => {
  const { s, vault } = await ready();
  const log = `feed-${vault}`;
  fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, head: { log, sequence: 1, hash: 'h' } });
  await s.loadTree();
  expect([count(feedWitness), count(receipts), count(/^POST .*vault-witness/)]).toEqual([1, 1, 1]);
  // A witness that refuses the receipts is asked, and what it holds refuses the feed.
  const real = fake.fetch;
  fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, head: { log, sequence: 1, hash: 'h' } });
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method !== 'POST' || !String(input).includes(encodeURIComponent(log))) return real(input, init);
    fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, head: { log, sequence: 9, hash: 'h' } });
    return new Response('{"error":"conflict"}', { status: 409 });
  }) as typeof fake.fetch;
  await expect(s.loadTree()).rejects.toThrow('older than this device or the witness has seen');
});

it('signs with the members\' checkpoint its check asked for, and asks again once that is 30 seconds old', async () => {
  const { s, add } = await ready();
  await add('second');
  expect(count(members)).toBe(2); // one a check
  const real = fake.fetch, now = Date.now;
  let late = 0;
  vi.spyOn(Date, 'now').mockImplementation(() => now() + late);
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => { const r = await real(input, init); if (String(input).includes('/feed?')) late += 31_000; return r; }) as typeof fake.fetch;
  asked = [];
  await add('third');
  expect(count(members)).toBe(3);
  vi.restoreAllMocks();
  expect(s.list('').map(i => i.name)).toEqual(['first', 'second', 'third']);
});

it('believes a refusal only from answers asked for in order', async () => {
  const { s, add } = await ready();
  // Another device's write between two early answers looks like a rollback; in order it does not.
  fake.outcomes.push({ code: 'rolled_back' });
  await s.loadTree();
  expect(s.list('').map(i => i.name)).toEqual(['first']);
  expect(asked.slice(6)).toEqual(['GET /api/vault-seen-heads?log=0&after=0', 'GET /api/vault-seen-witness/seen-0', expect.stringMatching(members), expect.stringMatching(/\/feed\?after=0$/), expect.stringMatching(feedWitness), expect.stringMatching(nextEpoch)]);
  // Refused in order too: it stays refused, and nothing is written.
  for (const [code, runs] of [['rolled_back', 2], ['forked', 2], ['behind', 4], ['unrecorded', 1]] as const) {
    fake.outcomes.push(...Array.from({ length: runs }, () => ({ code })));
    const before = fake.runs.length;
    await expect(add('no')).rejects.toThrow();
    expect([code, fake.runs.length - before]).toEqual([code, runs]);
  }
  expect(count(/^POST .*\/items\//)).toBe(0);
});

it('leaves no early request going when a check ends', async () => {
  const { s } = await ready();
  const real = fake.fetch;
  let open = 0;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    open++;
    try {
      if (String(input).includes('/feed?')) await new Promise(r => setTimeout(r, 40));
      if (String(input).endsWith('/vault-seen-heads?log=0&after=0')) throw new TypeError('network');
      return await real(input, init);
    } finally { open--; }
  }) as typeof fake.fetch;
  fake.recordCode = 'unrecorded'; // the device stops before it asks for the members or the feed
  await expect(s.loadTree()).rejects.toThrow('Can\'t record this workspace');
  expect(open).toBe(0);
});
