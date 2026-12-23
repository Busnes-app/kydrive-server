import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { FakeLocks, FakeVault, seal } from './fake.test-support';
import { DeviceWiped, VaultSession, fingerprint } from './client';
import type { Transport } from './bridge';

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
const atTheEnd = ['GET /api/vault-seen-witness/seen-0', 'GET /api/vault-witness/feed-:id', 'GET /api/vault-witness/feed-:id-1', 'GET /api/vault-witness/log-:id'];
const members = /^GET .*witness\/log-/, feedWitness = /^GET .*vault-witness\/feed-:id$/, nextEpoch = /^GET .*vault-witness\/feed-:id-1$/, receipts = /feed\/receipts/;

it('uploads a small file in 28 rounds of requests', async () => {
  const { s, vault } = await ready();
  await s.upload(vault, '', new File([new Uint8Array(64 << 10)], 'small.bin'), 'small.bin', () => {});
  // It was 56 rounds and 57 requests while each check asked for the same thing up to four times.
  expect([rounds, asked.length]).toEqual([28, 52]);
  expect(s.list('').map(i => i.name)).toEqual(['first', 'small.bin']);
});

it('asks once for what a check compares: the record, the members and the feed together, the feed\'s witness after the feed, and every witness once more at the end', async () => {
  const { s } = await ready();
  await s.loadTree();
  expect(rounds).toBe(3);
  expect(asked).toHaveLength(10);
  expect(asked.slice(0, 3).sort()).toEqual(['GET /api/vault-seen-heads?log=0&after=0', expect.stringMatching(members), expect.stringMatching(/^GET .*\/feed\?after=0$/)]);
  // The witness already holds every receipt of the feed, so none is read.
  expect([count(feedWitness), count(nextEpoch), count(receipts)]).toEqual([2, 2, 0]);
  expect(asked.slice(6).sort()).toEqual(atTheEnd);
});

it('asks the feed\'s witness again once it published or cancelled something', async () => {
  const { s, vault, add } = await ready();
  await add('second');
  // Before the write once; after it once with the feed, and once more after the record was written,
  // together. Each of the two checks asks again at its end.
  expect([count(feedWitness), count(nextEpoch)]).toEqual([5, 5]);
  localStorage.setItem(`kydrive-vault-intent:u1:${vault}:left`, '{"intent_id":"left"}');
  asked = [];
  await s.loadTree();
  expect(fake.cancels).toEqual(['left']);
  expect(count(feedWitness)).toBe(3);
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
  await expect(add('third')).rejects.toThrow('older than this device or the witness has seen');
});

it('hands the device the checkpoint the witness answered a receipt with', async () => {
  const { s, vault } = await ready();
  const log = `feed-${vault}`;
  fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, head: { log, sequence: 1, hash: 'h' } });
  await s.loadTree();
  expect([count(feedWitness), count(receipts), count(/^POST .*vault-witness/)]).toEqual([2, 1, 1]); // and at the end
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
  expect(count(members)).toBe(4); // two a check
  const real = fake.fetch, now = Date.now;
  let late = 0;
  vi.spyOn(Date, 'now').mockImplementation(() => now() + late);
  // The answer takes 31 seconds, so the checkpoint is that old once the check has passed.
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => { const r = await real(input, init); if (members.test(`GET ${String(input)}`)) late += 31_000; return r; }) as typeof fake.fetch;
  asked = [];
  await add('third');
  expect(count(members)).toBe(5);
  vi.restoreAllMocks();
  expect(s.list('').map(i => i.name)).toEqual(['first', 'second', 'third']);
});

it('believes a refusal only from answers asked for in order', async () => {
  const { s, add } = await ready();
  // Another device's write between two early answers looks like a rollback; in order it does not.
  fake.outcomes.push({ code: 'rolled_back' });
  await s.loadTree();
  expect(s.list('').map(i => i.name)).toEqual(['first']);
  expect(asked.slice(-4).sort()).toEqual(atTheEnd);
  expect(asked.slice(6, -4)).toEqual(['GET /api/vault-seen-heads?log=0&after=0', 'GET /api/vault-seen-witness/seen-0', expect.stringMatching(members), expect.stringMatching(/\/feed\?after=0$/), expect.stringMatching(feedWitness), expect.stringMatching(nextEpoch)]);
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

// afterRun calls what each time the device has answered: from then on only the end of the check is
// left to see it.
function afterRun(what: (run: number) => void) {
  const real = fake.bridge.wait.bind(fake.bridge);
  let run = 0;
  fake.bridge.wait = (async (action: string, input: unknown, t: Transport) => { const r = await real(action, input, t); what(++run); return r; }) as typeof fake.bridge.wait;
  return () => run;
}
const ahead = (log: string, sequence: number) => { fake.checkpoints.set(log, { head: { log, sequence, hash: 'h' + sequence }, issued_ms: Date.now(), signature: 'c2ln' }); };
const restored = (log: string) => { fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, restored_ms: 5 }); };
// other is another device's new folder in the feed, its receipt already with the witness.
function other(vault: string, name: string) {
  const feed = fake.feed.get(vault)!, log = `feed-${vault}`;
  feed.push({ seq: feed.length + 1, op: { ...feed[0].op!, file: crypto.randomUUID(), name: seal(name) } });
  ahead(log, fake.checkpoints.get(log)!.head.sequence + 1);
}

it.each([
  ['the feed', (vault: string) => other(vault, 'theirs'), ['first', 'theirs']],
  ['the members', (vault: string) => { const r = fake.records.get(vault)!; r.push({ ...r[r.length - 1], sequence: r.length + 1 }); ahead(`log-${vault}`, r.length); }, ['first']],
  ['the record', () => { fake.seenHead++; void fake.fetch('/api/vault-seen-witness/seen-0', { method: 'POST', body: JSON.stringify([{ link: { sequence: fake.seenHead } }]) }); }, ['first']],
  ['the feed\'s last entry', (vault: string) => { const log = `feed-${vault}`; ahead(log, fake.checkpoints.get(log)!.head.sequence); }, ['first']],
  // A witness restored meanwhile signs the same head with a new stamp, which the device must judge.
  ['the feed\'s witness was restored: it', (vault: string) => restored(`feed-${vault}`), ['first']],
  ['the members\' witness was restored: it', (vault: string) => restored(`log-${vault}`), ['first']],
  ['the record\'s witness was restored: it', () => { fake.seenRestored = 5; }, ['first']],
] as const)('runs again when %s moved after the device compared it', async (_, move, names) => {
  const { s, vault } = await ready();
  const runs = afterRun(run => { if (run === 1) move(vault); });
  await s.loadTree();
  expect(runs()).toBe(2);
  expect(s.list('').map(i => i.name).sort()).toEqual(names);
});

it.each([['the witness did not sign', { signature: 'bWFkZQ==' }], ['of the feed that is five minutes old', { issued_ms: Date.now() - 300_000 }]])('refuses a last answer %s', async (_, change) => {
  const { s, vault } = await ready();
  afterRun(() => { const log = `feed-${vault}`; fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, ...change }); });
  await expect(s.loadTree()).rejects.toThrow('checkpoint did not verify');
});

it('refuses a hidden epoch the witness learns of after the device asked', async () => {
  const { s, vault } = await ready();
  afterRun(run => { if (run === 1) ahead(`feed-${vault}-1`, 2); });
  await expect(s.loadTree()).rejects.toThrow('older than this device or the witness has seen');
});

it('says so when the workspace keeps moving, after five runs', async () => {
  const { s, vault } = await ready();
  const runs = afterRun(run => other(vault, `theirs ${run}`));
  await expect(s.loadTree()).rejects.toThrow('keeps changing on another device');
  expect(runs()).toBe(5);
});

it('still asks about a first open whose run counted only the second time', async () => {
  const { s, vault } = await ready();
  fake.reduceUnfloored = true;
  localStorage.removeItem(`kydrive-vault-feed:u1:${vault}`);
  const runs = afterRun(run => { if (run === 1) other(vault, 'theirs'); });
  await s.loadTree();
  expect([runs(), s.assurance().reduced]).toEqual([2, true]);
});

it('does not wait for an unused request that never ends', async () => {
  const { s } = await ready();
  const real = fake.fetch;
  let stopped = 0;
  fake.fetch = ((input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/feed?')
    ? new Promise<Response>((_, no) => { init?.signal?.addEventListener('abort', () => { stopped++; no(new DOMException('stopped', 'AbortError')); }); })
    : real(input, init)) as typeof fake.fetch;
  fake.recordCode = 'unrecorded';
  await expect(s.loadTree()).rejects.toThrow('Can\'t record this workspace');
  expect(stopped).toBe(1);
});

it.each(['256', '1e9', '1e999', '1.5', '-1', '"1"'])('refuses a feed that names epoch %s before it counts to it', async epoch => {
  const { s } = await ready();
  const real = fake.fetch;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/feed?') ? new Response(`{"entries":[{"restart":{"epoch":${epoch}}}],"next":1,"more":false}`) : real(input, init)) as typeof fake.fetch;
  await expect(s.loadTree()).rejects.toThrow('Invalid vault response');
  expect(count(/vault-witness\/feed/)).toBe(0);
});

// Last: a wiped account stays wiped for as long as the page is open.
it('obeys a wipe that only a request the device did not use was answered with', async () => {
  const { s } = await ready();
  const real = fake.fetch;
  // It has answered 401 when the device is done, and the rest of the answer comes later.
  const wipe = (signal?: AbortSignal | null) => new Response(new ReadableStream({ start(c) {
    signal?.addEventListener('abort', () => { c.error(signal.reason); });
    setTimeout(() => { if (!signal?.aborted) { c.enqueue(new TextEncoder().encode('{"error":"device_revoked","wipe":true}')); c.close(); } }, 60);
  } }), { status: 401 });
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/feed?') ? wipe(init?.signal) : real(input, init)) as typeof fake.fetch;
  Object.assign(s, { keys: {} }); // a hosted browser
  fake.recordCode = 'unrecorded';
  await expect(s.loadTree()).rejects.toThrow(DeviceWiped);
});
