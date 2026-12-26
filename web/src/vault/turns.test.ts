import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { FakeLocks, FakeVault } from './fake.test-support';
import { VaultSession, fingerprint, resetVaultSession } from './client';

// A save's turn among everybody who saves in the vault (VaultSession.inLine).
const config = { enabled: true, witness_key: 'd2l0bmVzcw==', seen_witness_key: 'c2Vlbg==', origin: location.origin, identity_origin: 'https://id.example' };
let fake: FakeVault, locks: FakeLocks, sent: string[], heard: number[];
let answer: (method: string, path: string) => Response | Promise<never> | undefined;

beforeEach(async () => {
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear();
  resetVaultSession();
  locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
  sent = []; heard = []; answer = () => undefined;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const method = init?.method ?? 'GET', path = String(input);
    sent.push(`${method} ${path}`);
    return await answer(method, path) ?? fake.fetch(input, init);
  });
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

async function ready() {
  const s = new VaultSession('u1', config, fake.bridge);
  await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
  await s.createKey('correct horse battery staple');
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault);
  await s.loadTree();
  s.onSaving((_, ahead) => heard.push(ahead));
  sent = []; fake.turnAsks = [];
  const add = (Name = 'folder') => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name }, vault);
  return { s, vault, add };
}
const names = (s: VaultSession) => s.list('').map(i => i.name);
const isTurn = (r: string) => r.includes('/turns/');
const settle = async () => { for (let i = 0; i < 20; i++) await Promise.resolve(); await new Promise(r => { setImmediate(r); }); };

it('asks until it is its turn, saves only then, and gives the turn back', async () => {
  const { s, add } = await ready();
  fake.turns = [2, 1, 0];
  await add();
  await settle();
  expect(sent.slice(0, 4).map(isTurn)).toEqual([true, true, true, false]); // nothing else before it
  expect(isTurn(sent.at(-1)!)).toBe(true);
  const [first, ...rest] = fake.turnAsks, id = first.slice(4);
  expect([first, ...rest]).toEqual([`PUT ${id}`, `PUT ${id}`, `PUT ${id}`, `DELETE ${id}`]);
  expect([names(s), heard]).toEqual([['folder'], [0, 0]]);
});

it('takes one turn for a new file and its place, after all of it but the end is there', async () => {
  const { s, vault } = await ready();
  await s.upload(vault, '', new File([new Uint8Array(1 << 20)], 'large.bin'), 'large.bin', () => {});
  await settle();
  expect(fake.turnAsks.map(a => a.split(' ')[0])).toEqual(['PUT', 'DELETE']);
  const at = (kind: RegExp) => sent.findIndex(r => kind.test(r));
  expect(at(/PUT .*vault-uploads/)).toBeLessThan(at(/turns/));
  expect(at(/turns/)).toBeLessThan(at(/complete$/));
  // A small one's only part goes along with the check.
  sent = [];
  await s.upload(vault, '', new File([new Uint8Array(1 << 10)], 'small.bin'), 'small.bin', () => {});
  expect(at(/turns/)).toBeLessThan(at(/PUT .*vault-uploads/));
  expect(names(s)).toEqual(['large.bin', 'small.bin']);
});

it('leaves the browser\'s other tabs alone while it waits', async () => {
  const { add } = await ready();
  const request = vi.spyOn(locks, 'request');
  fake.turns = [1, 1, 1, 0];
  let while_ = -1;
  answer = (_, path) => { if (path.includes('/turns/') && fake.turns!.length === 1) while_ = request.mock.calls.length; return undefined; };
  await add();
  expect(while_).toBe(0);
  expect(request).toHaveBeenCalled();
});

// given: how many of its two requests it gives back; one that was refused has none, and after a lost answer nobody knows.
it.each<[string, number, () => void]>([
  ['an older server knows no turns', 0, () => { fake.turns = null; }],
  ['the server fails', 0, () => { answer = (_, path) => path.includes('/turns/') ? new Response('{"error":"x"}', { status: 500 }) : undefined; }],
  ['the answer is lost', 2, () => { answer = (_, path) => path.includes('/turns/') ? Promise.reject(new TypeError('network')) : undefined; }],
  ['the answer makes no sense', 2, () => { answer = (_, path) => path.includes('/turns/') ? new Response('<html>') : undefined; }],
])('saves without a turn when %s', async (_, given, set) => {
  const { s, vault, add } = await ready();
  set();
  await add();
  await s.upload(vault, '', new File(['x'], 'x.txt'), 'x.txt', () => {});
  expect(names(s)).toEqual(['folder', 'x.txt']);
  expect(sent.filter(r => r.startsWith('PUT') && isTurn(r))).toHaveLength(2);
  await settle();
  expect(sent.filter(r => r.startsWith('DELETE'))).toHaveLength(given);
});

it('says how many come first once it has waited a while, and saves without a turn after a minute', async () => {
  const { s, add } = await ready();
  fake.turns = Array<number>(200).fill(3);
  let atSave = -1;
  answer = (_, path) => { if (path.includes('/items/')) atSave = heard.at(-1)!; return undefined; };
  vi.useFakeTimers({ toFake: ['setTimeout', 'Date'] });
  const start = Date.now();
  let done = false;
  const saving = add().then(() => { done = true; });
  const until = async (ms: number) => { while (!done && Date.now() - start < ms) { await vi.advanceTimersByTimeAsync(100); } };
  await until(4_900);
  expect([done, heard]).toEqual([false, [0]]);
  await until(8_000);
  expect(heard.slice(0, 3)).toEqual([0, 3, 3]);
  expect(fake.turnAsks.length).toBeLessThan(20);
  await until(59_000);
  expect(done).toBe(false);
  await until(62_000);
  await saving;
  expect([names(s), atSave, heard.at(-1)]).toEqual([['folder'], 0, 0]); // it says so no more once it saves
});

it('keeps a turn it needs for long, and gives it back only after the last request for it', async () => {
  const { add } = await ready();
  vi.useFakeTimers({ toFake: ['setTimeout', 'setInterval', 'clearInterval'] });
  let go = () => {}, renewed = () => {};
  const held = new Promise<void>(r => { go = r; }), late = new Promise<void>(r => { renewed = r; });
  let asks = 0;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input).includes('/items/')) await held;
    if (init?.method === 'PUT' && isTurn(String(input)) && ++asks === 3) await late;
    return fake.fetch(input, init);
  });
  const saving = add();
  await vi.advanceTimersByTimeAsync(10_100);
  expect(asks).toBe(3);
  go();
  await vi.advanceTimersByTimeAsync(100);
  await saving; // which waits for no answer about its turn
  expect(fake.turnAsks.map(a => a.split(' ')[0])).toEqual(['PUT', 'PUT']);
  renewed();
  await vi.advanceTimersByTimeAsync(10_000);
  expect(fake.turnAsks.map(a => a.split(' ')[0])).toEqual(['PUT', 'PUT', 'PUT', 'DELETE']);
});

it('gives a turn back only after an earlier renewal that takes longer than the last, and repeats no refused one', async () => {
  const { add } = await ready();
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] });
  let go = () => {}, renewed = () => {};
  const held = new Promise<void>(r => { go = r; }), late = new Promise<void>(r => { renewed = r; });
  const asks: string[] = [];
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input).includes('/items/')) await held;
    if (!isTurn(String(input))) return fake.fetch(input, init);
    const n = asks.push(init!.method!);
    if (n === 2) await late;
    return n === 3 ? Response.json({ error: 'busy' }, { status: 429 }) : fake.fetch(input, init);
  });
  const saving = add();
  await vi.advanceTimersByTimeAsync(14_900); // the renewals at 5 s, which hangs, and at 10 s, which is refused
  expect(asks).toEqual(['PUT', 'PUT', 'PUT']);
  go();
  await vi.advanceTimersByTimeAsync(0);
  await saving;
  await vi.advanceTimersByTimeAsync(60_000);
  expect(asks).toEqual(['PUT', 'PUT', 'PUT']);
  renewed();
  await vi.advanceTimersByTimeAsync(0);
  await settle();
  expect(asks).toEqual(['PUT', 'PUT', 'PUT', 'DELETE']);
});

it('gives the turn back when the page is closed, with a request that outlives it', async () => {
  const { add } = await ready();
  let go = () => {}, kept: unknown;
  const held = new Promise<void>(r => { go = r; });
  const reached = new Promise<void>(r => {
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'DELETE') kept ??= init.keepalive;
      if (String(input).includes('/items/')) { r(); await held; }
      return fake.fetch(input, init);
    });
  });
  const saving = add();
  await reached;
  expect(fake.turnAsks).toHaveLength(1);
  dispatchEvent(new Event('pagehide'));
  await settle();
  expect([fake.turnAsks.map(a => a.split(' ')[0]), kept]).toEqual([['PUT', 'DELETE'], true]);
  go();
  await saving;
  await settle();
  const asked = fake.turnAsks.length;
  dispatchEvent(new Event('pagehide')); // nothing left to give back
  await settle();
  expect(fake.turnAsks).toHaveLength(asked);
});

it('renews no turn it was not given', async () => {
  const { add } = await ready();
  fake.turns = null;
  let go = () => {};
  const held = new Promise<void>(r => { go = r; });
  answer = (_, path) => path.includes('/items/') ? held.then(() => undefined) as unknown as Promise<never> : undefined;
  vi.useFakeTimers({ toFake: ['setTimeout', 'setInterval', 'clearInterval'] });
  const saving = add();
  await vi.advanceTimersByTimeAsync(30_000);
  expect(fake.turnAsks).toHaveLength(1);
  go();
  await vi.advanceTimersByTimeAsync(100);
  await saving;
  expect(fake.turnAsks).toHaveLength(1);
});

it('stops waiting when another workspace is opened, and lets the others go on', async () => {
  const { s, vault, add } = await ready();
  const other = await s.createWorkspaceVault('w2');
  await s.open(vault);
  await s.loadTree();
  sent = []; fake.turnAsks = [];
  fake.turns = Array<number>(200).fill(3);
  const saving = add();
  saving.catch(() => {});
  await settle();
  await s.open(other);
  const asked = fake.turnAsks.length;
  await expect(saving).rejects.toThrow('You switched workspaces');
  await settle();
  expect(fake.turnAsks.slice(asked).map(a => a.split(' ')[0])).toEqual(['DELETE']);
});

it('saves nothing in another workspace that was opened while it waited', async () => {
  const { s, vault, add } = await ready();
  const other = await s.createWorkspaceVault('w2');
  await s.open(vault);
  await s.loadTree();
  sent = [];
  fake.turns = [1, 0];
  answer = (method, path) => { if (method === 'PUT' && isTurn(path) && fake.turns!.length === 1) return s.open(other).then(() => { sent = []; throw new TypeError('network'); }) as Promise<never>; return undefined; };
  await expect(add()).rejects.toThrow('You switched workspaces');
  expect(sent.filter(r => !isTurn(r))).toEqual([]); // nor checks it
});
