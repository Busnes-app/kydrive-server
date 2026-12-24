import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { FakeLocks, FakeVault, seal } from './fake.test-support';
import { FeedRolledBack, VaultRefused, VaultSession, fingerprint, lockVaultSession, resetVaultSession, vaultSession } from './client';
import type { Wrap } from './keyring';

// The history a browser stores of a workspace (stored.ts, which browser/vault-stored.spec.mjs
// tests in a real one) and what the page makes of it. Here a map stands in for the storage, which
// like the real one deletes only after a while: what forgetAll made unusable at once is usable()'s.
const { kept, on, usable } = vi.hoisted(() => {
  const kept = new Map<string, { bytes: Uint8Array; mark: string }>();
  return { kept, on: { storing: () => {} }, usable: (k: string) => { const r = kept.get(k); return r && r.mark === localStorage.getItem('kydrive-vault-keeping') ? r.bytes : undefined; } };
});
vi.mock('./stored', async original => ({
  mark: (await original<typeof import('./stored')>()).mark,
  stored: async (u: string, v: string, mark: string) => { const r = usable(`${u}:${v}`); return r && kept.get(`${u}:${v}`)!.mark === mark ? r : null; },
  store: async (u: string, v: string, bytes: Uint8Array, mark: string) => { await null; on.storing(); if (mark && localStorage.getItem('kydrive-vault-keeping') === mark) kept.set(`${u}:${v}`, { bytes, mark }); },
  forget: async (u: string, v: string) => { kept.delete(`${u}:${v}`); },
  forgetAll: async () => { localStorage.removeItem('kydrive-vault-keeping'); await new Promise(r => setTimeout(r, 100)); kept.clear(); },
}));

const PASSPHRASE = 'correct horse battery staple';
const config = { enabled: true, witness_key: 'd2l0bmVzcw==', seen_witness_key: 'c2Vlbg==', origin: location.origin, identity_origin: 'https://id.example' };
let fake: FakeVault, asked: string[];

beforeEach(async () => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
  kept.clear();
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear();
  resetVaultSession();
  const locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
  asked = [];
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => { asked.push(String(input)); return fake.fetch(input, init); });
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

const settle = () => vi.advanceTimersByTimeAsync(1000);
const reads = () => asked.filter(a => a.includes('/feed?')).map(a => a.split('after=')[1]);
const names = (s: VaultSession) => s.list('').map(i => i.name).sort();

async function ready(folders = ['a', 'b', 'c']) {
  const s = await vaultSession('u1', config, async () => fake.bridge);
  await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
  await s.createKey(PASSPHRASE);
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault);
  fake.record = true;
  await s.loadTree();
  const add = (Name: string) => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name }, vault);
  for (const f of folders) await add(f);
  await settle();
  asked = [];
  return { s, vault, add, key: `u1:${vault}` };
}
// reloaded is the page after a reload: a new WebAssembly and session over what the browser stored.
async function reloaded(vault: string) {
  resetVaultSession();
  fake.bridge.call('closeVault');
  const s = await vaultSession('u1', config, async () => fake.bridge);
  await s.unlock(PASSPHRASE);
  await s.open(vault);
  asked = [];
  return s;
}
// theirs is a folder another device made, which the witness knows of.
function theirs(vault: string, name: string) {
  const feed = fake.feed.get(vault)!, log = `feed-${vault}`, cp = fake.checkpoints.get(log)!;
  feed.push({ seq: feed.length + 1, op: { ...feed[0].op!, file: crypto.randomUUID(), name: seal(name) } });
  fake.checkpoints.set(log, { ...cp, head: { ...cp.head, sequence: cp.head.sequence + 1 } });
}

it('reads only what came after the stored history when the page is opened again', async () => {
  const { vault } = await ready();
  theirs(vault, 'd');
  const s = await reloaded(vault);
  await s.loadTree();
  expect(reads()).toEqual(['2']); // the last entry stored, and what follows it
  expect(names(s)).toEqual(['a', 'b', 'c', 'd']);
  await s.loadTree();
  expect(reads()).toEqual(['2', '3']);
});

it('lists nothing from the stored history before the check has passed', async () => {
  const { vault } = await ready();
  const s = await reloaded(vault), real = fake.fetch;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    expect(() => s.list('')).toThrow();
    if (String(input).includes('/vault-witness/feed-')) throw new TypeError('network');
    return real(input, init);
  }) as typeof fake.fetch;
  await expect(s.loadTree()).rejects.toThrow('network');
  expect(() => s.list('')).toThrow();
  // A lost connection says nothing about it: it is still there for the next opening.
  fake.fetch = real;
  const again = await reloaded(vault);
  await again.loadTree();
  expect(reads()).toEqual(['2']);
});

it('never shows an older list when the history and this browser\'s own marks are put back together', async () => {
  const { vault, add, key } = await ready(['a', 'b']);
  const before = { history: kept.get(key)!, marks: { ...localStorage } as Record<string, string>, feed: [...fake.feed.get(vault)!] };
  await add('c');
  await add('d');
  const putBack = async () => {
    localStorage.clear();
    for (const [k, v] of Object.entries(before.marks)) localStorage.setItem(k, v);
    kept.set(key, before.history);
    return reloaded(vault);
  };
  // An honest server: it reads more.
  const s = await putBack();
  await s.loadTree();
  expect([reads(), names(s)]).toEqual([['1'], ['a', 'b', 'c', 'd']]);
  // One that serves the old feed too: the witness knows better, also when all of it is read.
  const all = fake.feed.get(vault)!;
  fake.feed.set(vault, before.feed);
  const t = await putBack();
  await expect(t.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
  expect(() => t.list('')).toThrow();
  expect(kept.has(key)).toBe(false);
  fake.feed.set(vault, all);
  await t.loadTree();
  expect(names(t)).toEqual(['a', 'b', 'c', 'd']);
});

it('reads everything once the feed no longer continues the stored history', async () => {
  const { vault, key } = await ready();
  const feed = fake.feed.get(vault)!, old = kept.get(key);
  feed[2] = { ...feed[2], op: { ...feed[2].op!, name: seal('changed') } };
  const s = await reloaded(vault);
  await s.loadTree();
  expect(reads()).toEqual(['2', '0']);
  expect(names(s)).toEqual(['a', 'b', 'changed']);
  await settle();
  expect(kept.get(key)).not.toEqual(old); // the whole read takes its place, however little it is longer
});

it.each([
  ['damaged', (b: Uint8Array) => b.slice(0, 9)],
  ['another browser\'s', (b: Uint8Array) => { localStorage.setItem('kydrive-vault-device:u1', crypto.randomUUID()); return b; }],
])('drops a stored history that is %s and reads everything', async (_, change) => {
  const { vault, key } = await ready();
  kept.set(key, { ...kept.get(key)!, bytes: change(kept.get(key)!.bytes) });
  const s = await reloaded(vault);
  await s.loadTree();
  expect(reads()).toEqual(['0']);
  expect(kept.has(key)).toBe(false);
  expect(names(s)).toEqual(['a', 'b', 'c']);
  await settle();
  expect(kept.has(key)).toBe(true);
});

it('drops the stored history after a refusal', async () => {
  const { vault, key } = await ready();
  const s = await reloaded(vault);
  fake.outcomes.push({ code: 'forked' }, { code: 'forked' });
  await expect(s.loadTree()).rejects.toBeInstanceOf(VaultRefused);
  expect(kept.has(key)).toBe(false);
});

// The device showed the feed, and the look at the witnesses after it refused: the feed the device
// verified is as little believed as any other refused one.
it('neither stores nor continues what the last look at the witness refused', async () => {
  const { s, vault, key } = await ready();
  for (let i = 0; i < 64; i++) theirs(vault, `t${i}`);
  await s.loadTree(); // stores again in a moment
  const real = fake.fetch, runs = fake.runs.length;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const r = await real(input, init);
    if (fake.runs.length === runs || !String(input).endsWith(`/api/vault-witness/log-${vault}`)) return r;
    const cp = await r.json() as object;
    return Response.json({ ...cp, signature: looked++ ? 'bm90' : (cp as { signature: string }).signature });
  }) as typeof fake.fetch;
  let looked = 0;
  await expect(s.loadTree()).rejects.toBeInstanceOf(VaultRefused);
  expect(looked).toBe(2);
  fake.fetch = real;
  await settle();
  expect(kept.has(key)).toBe(false);
  asked = [];
  await s.loadTree();
  expect(reads()).toEqual(['0']);
  await settle();
  expect(kept.has(key)).toBe(true);
});

it('waits with storing until a check has passed to its end', async () => {
  const { s, vault, key } = await ready();
  const first = kept.get(key);
  for (let i = 0; i < 64; i++) theirs(vault, `t${i}`);
  await s.loadTree(); // stores again in a moment
  const real = fake.fetch, runs = fake.runs.length;
  let looked = 0;
  fake.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (fake.runs.length > runs && String(input).endsWith(`/api/vault-witness/log-${vault}`) && looked++) throw new TypeError('network');
    return real(input, init);
  }) as typeof fake.fetch;
  await expect(s.loadTree()).rejects.toThrow('network');
  fake.fetch = real;
  await settle();
  expect(kept.get(key)).toBe(first);
  await s.loadTree();
  await settle();
  expect(kept.get(key)).not.toBe(first);
});

it('stores a workspace again whose history made room for others', async () => {
  const { s, vault, key } = await ready();
  kept.clear();
  await s.open(vault);
  await s.loadTree();
  await settle();
  expect(kept.has(key)).toBe(true);
});

it('stores the workspace that is open when another was left just before', async () => {
  const { s, vault } = await ready();
  const other = await s.createWorkspaceVault('w2');
  kept.clear();
  await s.open(vault);
  await s.loadTree();
  await s.open(other);
  await s.loadTree();
  await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'x' }, other);
  await settle();
  expect([...kept.keys()]).toEqual([`u1:${other}`]);
  // The first was read whole before it was left: that says nothing of what is stored of the second.
  const before = fake.sealing;
  await s.loadTree();
  await settle();
  expect(fake.sealing).toBe(before);
});

it('asks once only for a history that is too large to store', async () => {
  const { s, vault } = await ready();
  kept.clear();
  resetVaultSession();
  fake.tooLarge = true;
  const before = fake.sealing, t = await reloaded(vault);
  expect(t).not.toBe(s);
  for (let i = 0; i < 3; i++) { await t.loadTree(); await settle(); }
  expect([fake.sealing - before, kept.size]).toEqual([1, 0]);
});

it('stores nothing of a restored workspace that waits for a manager', async () => {
  const { vault, key } = await ready();
  kept.clear();
  const t = await reloaded(vault), before = fake.sealing;
  t.role = () => 'editor';
  fake.feedFenced.add(vault);
  for (let i = 0; i < 2; i++) { await t.loadTree(); await settle(); }
  expect([fake.sealing - before, kept.has(key)]).toEqual([0, false]);
});

it('stores again only once it lacks 64 entries', async () => {
  const { s, vault, key } = await ready();
  const first = kept.get(key);
  for (let i = 0; i < 63; i++) theirs(vault, `t${i}`);
  await s.loadTree();
  await settle();
  expect(kept.get(key)).toBe(first);
  theirs(vault, 'one more');
  await s.loadTree();
  await settle();
  expect(kept.get(key)).not.toBe(first);
  const again = await reloaded(vault);
  await again.loadTree();
  expect(reads()).toEqual(['66']);
});

// gone: nothing of it can be used from now on, and a moment later nothing is there.
async function gone(key: string) {
  expect(usable(key)).toBeUndefined();
  await settle();
  expect(kept.size).toBe(0);
}

it('leaves nothing stored after signing out, not even what was being stored', async () => {
  const { s, vault, key } = await ready();
  for (let i = 0; i < 64; i++) theirs(vault, `t${i}`);
  await s.loadTree(); // stores again in a moment
  expect(usable(key)).toBeDefined();
  void lockVaultSession();
  await vi.advanceTimersByTimeAsync(0);
  await gone(key);
});

it('stores nothing of a session that was signed out in another tab', async () => {
  const { s, vault, key } = await ready();
  for (let i = 0; i < 64; i++) theirs(vault, `t${i}`);
  await s.loadTree(); // stores again in a moment
  const { forgetAll } = await import('./stored');
  void forgetAll(); // the other tab
  await gone(key);
  // Nor once somebody signed in again there: this session is still the one from before.
  localStorage.setItem('kydrive-vault-keeping', 'the next session\'s');
  for (let i = 0; i < 64; i++) theirs(vault, `u${i}`);
  await s.loadTree();
  await settle();
  expect(kept.size).toBe(0);
});

it.each([
  ['a removed or signed-out browser', { error: 'device_revoked', wipe: false }, true],
  ['a wipe', { error: 'device_revoked', wipe: true }, true],
  ['a wipe that waits', { error: 'device_wipe_pending' }, true],
  ['a sign-in that only ran out', { error: 'Invalid device credential' }, false],
])('%s: drops what is stored or keeps it', async (_, answer, drops) => {
  for (const hosted of [false, true]) {
    const { vault, key } = await ready();
    const s = await reloaded(vault), real = fake.fetch;
    if (hosted) s.useKeyring({} as Wrap);
    fake.fetch = (async () => Response.json(answer, { status: 401 })) as unknown as typeof fake.fetch;
    await expect(s.loadTree()).rejects.toThrow();
    fake.fetch = real;
    if (drops) await gone(key);
    else { await settle(); expect(usable(key)).toBeDefined(); }
    resetVaultSession(); localStorage.clear(); kept.clear();
    fake = Object.assign(new FakeVault(), { keyFP: fake.keyFP });
  }
});

it('stores nothing of a session that was signed out while it was storing', async () => {
  const { vault, key } = await ready();
  kept.clear();
  const t = await reloaded(vault);
  await t.loadTree();
  const storing = on.storing = vi.fn(() => { void lockVaultSession(); });
  await settle();
  on.storing = () => {};
  expect(storing).toHaveBeenCalledTimes(1);
  await gone(key);
});
