import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { FakeLocks, FakeVault, seal } from './fake.test-support';
import { FeedRolledBack, VaultRefused, VaultSession, fingerprint, lockVaultSession, resetVaultSession, vaultSession } from './client';
import type { Wrap } from './keyring';

// The history a browser stores of a workspace (stored.ts, which browser/vault-history.spec.mjs
// tests in a real one) and what the page makes of it. Here a map stands in for the storage.
const { kept, on } = vi.hoisted(() => ({ kept: new Map<string, Uint8Array>(), on: { storing: () => {} } }));
vi.mock('./stored', () => ({
  stored: async (u: string, v: string) => kept.get(`${u}:${v}`) ?? null,
  store: async (u: string, v: string, bytes: Uint8Array, still: () => boolean) => { await null; on.storing(); if (still()) kept.set(`${u}:${v}`, bytes); },
  forget: async (u: string, v: string) => { kept.delete(`${u}:${v}`); },
  forgetAll: async () => { kept.clear(); },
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
  const { vault, add, key } = await ready(['a']);
  const before = { history: kept.get(key)!, marks: { ...localStorage } as Record<string, string>, feed: [...fake.feed.get(vault)!] };
  await add('b');
  await add('c');
  const putBack = async () => {
    localStorage.clear();
    for (const [k, v] of Object.entries(before.marks)) localStorage.setItem(k, v);
    kept.set(key, before.history);
    return reloaded(vault);
  };
  // An honest server: it reads more.
  const s = await putBack();
  await s.loadTree();
  expect([reads(), names(s)]).toEqual([['0'], ['a', 'b', 'c']]);
  // One that serves the old feed too: the witness knows better, also when all of it is read.
  const all = fake.feed.get(vault)!;
  fake.feed.set(vault, before.feed);
  const t = await putBack();
  await expect(t.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
  expect(() => t.list('')).toThrow();
  expect(kept.has(key)).toBe(false);
  fake.feed.set(vault, all);
  await t.loadTree();
  expect(names(t)).toEqual(['a', 'b', 'c']);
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
  kept.set(key, change(kept.get(key)!));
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

it('leaves nothing stored after signing out or a wipe, not even what was being stored', async () => {
  const { s, vault } = await ready();
  for (let i = 0; i < 64; i++) theirs(vault, `t${i}`);
  await s.loadTree(); // stores again in a moment
  expect(kept.size).toBe(1);
  await lockVaultSession();
  expect(kept.size).toBe(0);
  await settle();
  expect(kept.size).toBe(0);

  const t = await reloaded(vault);
  await t.loadTree();
  await settle();
  expect(kept.size).toBe(1);
  t.useKeyring({} as Wrap); // only a hosted browser is wiped
  const real = fake.fetch;
  fake.fetch = (async () => Response.json({ error: 'device_revoked', wipe: true }, { status: 401 })) as unknown as typeof fake.fetch;
  await expect(t.loadTree()).rejects.toThrow('removed from your account');
  fake.fetch = real;
  expect(kept.size).toBe(0);
  await settle();
  expect(kept.size).toBe(0);
});

it('stores nothing of a session that was locked while it was storing', async () => {
  const { s, vault, key } = await ready();
  kept.clear();
  theirs(vault, 'd');
  const t = await reloaded(vault);
  expect(t).not.toBe(s);
  await t.loadTree();
  const storing = on.storing = vi.fn(() => t.lock());
  await settle();
  on.storing = () => {};
  expect(storing).toHaveBeenCalledTimes(1);
  expect(kept.has(key)).toBe(false);
});
