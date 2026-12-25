import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { FakeLocks, FakeVault, seal } from './fake.test-support';
import { AckRequired, DeviceWiped, MAYBE_SAVED, VaultRefused, VaultSession, fingerprint, resetVaultSession } from './client';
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
  resetVaultSession();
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

it('uploads a small file in 26 rounds of requests', async () => {
  const { s, vault } = await ready();
  await s.upload(vault, '', new File([new Uint8Array(64 << 10)], 'small.bin'), 'small.bin', () => {});
  // It was 56 rounds and 57 requests while each check asked for the same thing up to four times. One
  // round asks for the page's turn; nothing waits for the answer to its end.
  // The receipts are asked for together with the witness's checkpoint, once in each of the two checks after a write.
  expect([rounds, asked.length]).toEqual([26, 53]);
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
  localStorage.setItem(`kydrive-vault-intent:u1:${vault}:left`, '{"intent_id":"left","item":"i","base":"after-2"}');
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

it('asks to acknowledge a restart only after answers asked for in order, also the one it acknowledges itself', async () => {
  const { s, vault, add } = await ready();
  fake.outcomes.push({ code: 'ack_required', ack: 'h' });
  await s.loadTree();
  expect(asked.filter(a => /\/feed\?/.test(a))).toHaveLength(2); // the second run asked in order, and asks nothing of the user
  fake.outcomes.push({ code: 'ack_required', ack: 'h' }, { code: 'ack_required', ack: 'h' });
  await expect(s.loadTree()).rejects.toBeInstanceOf(AckRequired);
  // A restart this page posted: the early answer about it is not acknowledged either.
  await s.loadTree();
  await add('second');
  fake.feed.get(vault)!.pop();
  await expect(s.loadTree()).rejects.toThrow('older than');
  const before = fake.runs.length;
  await s.acceptRestart(await s.discardOffer());
  expect(fake.runs.slice(before).filter(r => r.action === 'rollbackOpen').map(r => r.input.Acknowledge)).toEqual([[], [], ['restart-1']]);
});

it('signs nothing for the next file until a check passed after the one that got no answer', async () => {
  const { s, vault } = await ready();
  const file = (name: string) => s.upload(vault, '', new File([name], name), name, () => {});
  const sealed = vi.spyOn(fake.bridge, 'call');
  const seals = () => sealed.mock.calls.filter(([a]) => a === 'sealBegin' || a === 'intentCreate').length;
  let placed = false;
  const real = fake.fetch;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (placed && String(input).includes('/vault-witness/feed-')) throw new TypeError('network');
    const r = await real(input, init);
    placed ||= init?.method === 'POST' && String(input).includes('/items/');
    return r;
  }) as typeof fake.fetch;
  // The check that follows the first file, which the page then repeats by itself before it gives up.
  vi.useFakeTimers({ toFake: ['setTimeout'] });
  let said = '';
  file('one').catch((e: Error) => { said = e.message; });
  while (!said) {
    await vi.advanceTimersByTimeAsync(5_000);
    await new Promise<void>(r => { const t = setInterval(() => { clearInterval(t); r(); }, 5); }); // the answers come in real time
  }
  vi.useRealTimers();
  expect(said).toBe(MAYBE_SAVED);
  expect(placed).toBe(true);
  const signed = seals();
  await expect(file('two')).rejects.toThrow('network');
  expect(seals()).toBe(signed);
  fake.fetch = real;
  await file('three');
  expect(seals()).toBeGreaterThan(signed);
  expect(s.list('').map(i => i.name).sort()).toEqual(['first', 'one', 'three']);
  vi.restoreAllMocks();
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
  ['the feed\'s last entry', (vault: string) => { const log = `feed-${vault}`, { head } = fake.checkpoints.get(log)!; ahead(log, head.sequence); fake.checkpoints.get(log)!.head = { ...head, hash: 'other' }; }, ['first']],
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

// A check that stops after the device showed the feed leaves nothing listed, whatever stopped it.
// Only a refusal is a VaultRefused: a page may keep showing what an earlier check verified after
// the others (EncryptedDrive).
const change = (log: string, to: object) => { fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, ...to }); };
const last = (answer: (url: string) => Response | null) => {
  const real = fake.fetch;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => answer(String(input)) ?? real(input, init)) as typeof fake.fetch;
  return () => { fake.fetch = real; };
};
const lost = () => { throw new TypeError('network'); };
it.each([
  ['a last answer about the feed the witness did not sign', (v: string) => { change(`feed-${v}`, { signature: 'bWFkZQ==' }); }, 'could not be checked', true],
  ['a last answer about the feed that is five minutes old', (v: string) => { change(`feed-${v}`, { issued_ms: Date.now() - 300_000 }); }, 'could not be checked', true],
  ['a last answer about the members the witness did not sign', (v: string) => { change(`log-${v}`, { signature: 'bWFkZQ==' }); }, 'could not be checked', true],
  ['a lost connection', () => last(url => url.includes('/vault-witness/feed-') ? lost() : null), 'network', false],
  ['a lost connection to the members\' witness', () => last(url => url.includes('/vault-witness/log-') ? lost() : null), 'network', false],
  ['a server that is down', () => last(url => url.includes('/vault-witness/feed-') ? new Response('{"error":"unavailable"}', { status: 503 }) : null), 'unavailable', false],
  ['an answer that is not one', () => last(url => url.includes('/vault-witness/feed-') ? new Response('{}') : null), 'Invalid vault response', false],
  ['a workspace that keeps moving', (v: string) => { other(v, 'theirs'); }, 'keeps changing', false],
  ['a full browser storage', () => { const set = vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => { throw new Error('storage'); }); return () => set.mockRestore(); }, 'storage', false],
] as const)('lists nothing after %s', async (_, stop, message, refused) => {
  const { s, vault } = await ready();
  const folder = s.list('')[0].id, wait = fake.bridge.wait;
  const undo: (void | (() => void))[] = [];
  afterRun(() => { undo.push(stop(vault)); });
  const e = await s.refresh().catch((x: unknown) => x) as Error;
  for (const back of undo) back?.();
  expect(e.message).toContain(message);
  expect(e instanceof VaultRefused).toBe(refused);
  for (const list of [() => s.list(''), () => s.list(folder), () => s.all()]) expect(list).toThrow('can\'t be listed right now');
  expect(() => fake.bridge.call('treeList', { Parent: '' })).toThrow('unconfirmed tree');
  // Once the answers are good again, so is the list.
  fake.bridge.wait = wait;
  for (const log of [`feed-${vault}`, `log-${vault}`]) change(log, { signature: 'c2ln', issued_ms: Date.now() });
  await s.refresh();
  expect(s.list('').map(i => i.name)).toContain('first');
});

it('lists nothing after a first answer about the members the witness did not sign', async () => {
  const { s, vault } = await ready();
  change(`log-${vault}`, { signature: 'bWFkZQ==' });
  for (const check of [() => s.refresh(), () => s.loadTree()]) {
    await expect(check()).rejects.toBeInstanceOf(VaultRefused);
    expect(() => s.list('')).toThrow('can\'t be listed right now');
  }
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

const feedReads = () => asked.filter(a => /\/feed\?/.test(a)).map(a => a.split('after=')[1]);

it('asks only for what is new in the feed, from the last entry it verified', async () => {
  const { s, vault, add } = await ready();
  await add('second'); // two checks: one before the write, one after it
  await add('third');
  expect(feedReads()).toEqual(['0', '0', '1', '1']);
  other(vault, 'theirs');
  other(vault, 'theirs too');
  asked = [];
  await s.loadTree();
  await s.loadTree();
  expect(feedReads()).toEqual(['2', '4']);
  expect(s.list('').map(i => i.name)).toEqual(['first', 'second', 'third', 'theirs', 'theirs too']);
});

it('continues over what another device wrote while a file was uploaded', async () => {
  const { s, vault } = await ready();
  const real = fake.fetch;
  let theirs = 0;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === 'PUT' && String(input).includes('/vault-uploads/')) for (let i = 0; i < 2; i++) other(vault, `theirs ${++theirs}`);
    return real(input, init);
  }) as typeof fake.fetch;
  await s.upload(vault, '', new File([new Uint8Array(64 << 10)], 'small.bin'), 'small.bin', () => {});
  fake.fetch = real;
  expect(feedReads()).toEqual(['0', '0', '2', '3']); // the second check meets their two entries, the third its own
  expect(s.list('').map(i => i.name).sort()).toEqual(['first', 'small.bin', 'theirs 1', 'theirs 2']);
});

it('gives the witness the receipts it lacks, also of entries it verified before', async () => {
  const { s, vault, add } = await ready();
  await add('second');
  await add('third');
  const log = `feed-${vault}`;
  ahead(log, 2);
  asked = [];
  await s.loadTree();
  expect([feedReads(), asked.filter(a => receipts.test(a))]).toEqual([['2'], [expect.stringMatching(/receipts\?epoch=0&after=2$/)]]);
  expect(fake.checkpoints.get(log)!.head.sequence).toBe(4);
});

it.each([
  ['the server says it was restored', (vault: string) => { fake.feedFenced.add(vault); }, ['2', '0'], null],
  ['its members were restored', (vault: string) => { fake.restored.add(vault); }, ['2', '0'], null],
  ['the server no longer has its last entry', (vault: string) => { fake.feed.get(vault)!.pop(); }, ['2', '0', '1', '0', '0'], 'older than this device or the witness has seen'],
  ['the server has another last entry', (vault: string) => { const feed = fake.feed.get(vault)!; feed.push({ ...feed.pop()!, intent: 'x' }); }, ['2', '0'], null],
  ['a check was refused', () => { fake.outcomes.push({ code: 'rolled_back' }); }, ['2', '0'], null],
  ['the workspace was closed', () => 'reopen', ['0'], null],
] as const)('reads the whole feed again when %s', async (_, what, reads, refusal) => {
  const { s, vault, add } = await ready();
  await add('second');
  await add('third');
  const reopen = what(vault) === 'reopen';
  if (reopen) { s.close(); await s.open(vault); }
  asked = [];
  if (refusal) await expect(s.loadTree()).rejects.toThrow(refusal); else await s.loadTree();
  expect(feedReads()).toEqual(reads);
  if (refusal) return;
  asked = [];
  await s.loadTree();
  expect([feedReads(), s.list('').map(i => i.name)]).toEqual([['2'], ['first', 'second', 'third']]);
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

// paged serves the feed two entries a page.
function paged(real: typeof fake.fetch, page: (after: number, body: { entries: { seq: number }[]; more: boolean; next: number }) => Response | Promise<Response>) {
  return (async (input: RequestInfo | URL, init?: RequestInit) => {
    const after = /\/feed\?after=(\d+)$/.exec(String(input)), r = await real(input, init);
    if (!after || !r.ok) return r;
    const body = await r.json() as { entries: { seq: number }[]; more: boolean; next: number };
    const entries = body.entries.slice(0, 2);
    return page(+after[1], { ...body, entries, more: body.entries.length > 2, next: entries.at(-1)?.seq ?? +after[1] });
  }) as typeof fake.fetch;
}

it('asks for the next page of a long feed before the device took the one before, and gives the receipts once', async () => {
  const { s, vault, add } = await ready();
  for (const name of ['a', 'b', 'c', 'd']) await add(name);
  const order: string[] = [], real = fake.fetch;
  fake.fetch = paged(real, (after, body) => { order.push(`page ${after}`); return Response.json(body); });
  const wait = fake.bridge.wait.bind(fake.bridge);
  vi.spyOn(fake.bridge, 'wait').mockImplementation(((action: string, input: unknown, t: Transport) => wait(action, input, { ...t,
    feed: async a => { const r = await t.feed(a); order.push('device feed'); return r; },
    moreFeed: async a => { const r = await t.moreFeed(a); order.push(`device ${(JSON.parse(r) as { entries: unknown[] }).entries.length}`); return r; } })) as typeof wait);
  await s.open(vault);
  asked = [];
  await s.loadTree();
  expect(s.list('').map(i => i.name).sort()).toEqual(['a', 'b', 'c', 'd', 'first']);
  expect(order).toEqual(['page 0', 'page 2', 'device feed', 'device 2', 'page 4', 'device 1', 'device 0']);
  expect(count(/feed\/receipts/)).toBeLessThanOrEqual(1);
  vi.restoreAllMocks();
});

it('stops the page read ahead when the device refuses the one before it', async () => {
  const { s, vault, add } = await ready();
  for (const name of ['a', 'b', 'c', 'd']) await add(name);
  let stopped = 0;
  const pages = paged(fake.fetch, (_, body) => Response.json({ ...body, entries: body.entries.map(e => ({ ...e, seq: 99 })) }));
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (!String(input).endsWith('/feed?after=2')) return pages(input, init);
    // This page never comes: only a stop ends it.
    return new Promise<Response>((_, fail) => {
      const end = () => { stopped++; fail(init!.signal!.reason); };
      if (init?.signal?.aborted) end(); else init?.signal?.addEventListener('abort', end);
    });
  }) as typeof fake.fetch;
  await s.open(vault);
  await expect(s.loadTree()).rejects.toThrow();
  expect(stopped).toBe(2); // asked for together, then once more in order
});

it.each(['lost', 'refused', 'changed'])('shows nothing when the third page of a long feed is %s, and leaves no request going', async how => {
  const { s, vault, add } = await ready();
  for (const name of ['a', 'b', 'c', 'd']) await add(name);
  const real = fake.fetch;
  let pages = 0, broken = true;
  fake.fetch = paged(real, (after, body) => {
    pages++;
    if (!broken || after < 4) return Response.json(body);
    if (how === 'lost') throw new TypeError('network');
    return how === 'refused' ? Response.json({ error: 'gone' }, { status: 503 }) : Response.json({ ...body, entries: body.entries.map(e => ({ ...e, seq: 99 })), more: false });
  });
  await s.open(vault);
  await expect(s.loadTree()).rejects.toThrow();
  expect(() => s.list('')).toThrow();
  expect(waiting).toEqual([]);
  // The next check starts from the first page.
  broken = false; pages = 0; asked = [];
  await s.loadTree();
  expect(asked.filter(a => a.includes('/feed?after='))).toEqual(['GET /api/vaults/:id/feed?after=0', 'GET /api/vaults/:id/feed?after=2', 'GET /api/vaults/:id/feed?after=4']);
  expect(pages).toBe(3);
  expect(s.list('')).toHaveLength(5);
});

// moving serves a feed of six entries two a page, each page saying about the restore what say answers
// for it: how many it is of all, and of the feed (1 to 3; the entry kept last is on the third).
async function moving(say: (nth: number, page: number) => boolean, field = 'membership_restored') {
  const { s, vault, add } = await ready();
  for (const name of ['a', 'b', 'c', 'd', 'e']) await add(name);
  let nth = 0;
  fake.restored.add(vault);
  fake.fetch = paged(fake.fetch, (after, body) => Response.json({ ...body, [field]: say(++nth, Math.floor(after / 2) + 1) && fake.restored.has(vault) }));
  asked = [];
  return { s, vault, replays: () => count(/^POST .*\/replay$/), pages: () => asked.filter(a => a.includes('/feed?after=')).map(a => a.at(-1)).join('') };
}

it.each([
  ['the first page of the whole feed', false, 2, '505024'], ['the second page', true, 2, '02024'], ['the last page', true, 3, '024024'],
] as const)('reads the feed again when %s says something else about a restore, and then finishes it', async (_, opened, other, want) => {
  const { s, vault, replays, pages } = await moving(nth => nth !== other);
  if (opened) await s.open(vault); // nothing is kept
  await s.loadTree();
  expect(pages()).toBe(want);
  expect(s.list('')).toHaveLength(6);
  expect(replays()).toBe(1);
  expect(fake.restored.has(vault)).toBe(false);
});

it.each([
  [1, 'membership_restored'], [2, 'membership_restored'], [3, 'membership_restored'], [2, 'restored'], [3, 'restored'],
] as const)('shows nothing and finishes nothing while only page %i says %s, and gives up after five reads', async (told, field) => {
  const { s, vault, replays } = await moving((_, page) => page === told, field);
  await s.open(vault);
  await expect(s.loadTree()).rejects.toThrow('changed while it was read');
  expect(() => s.list('')).toThrow();
  expect(replays()).toBe(0);
  expect(fake.restored.has(vault)).toBe(true);
  expect(count(/feed\?after=0$/)).toBe(5);
});
