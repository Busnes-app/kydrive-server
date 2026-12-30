import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { useState } from 'react';
import { FakeVault, installLocks, seal } from './fake.test-support';
import { MAYBE_SAVED, FOLDER_LIMIT, KEY_CHANGE, KeyChange, UNMANAGED, Unconfirmed, VaultChanged, fingerprint, lockVaultSession, notChosen, otherKey, resetVaultSession, vaultSession } from './client';
import type { Kept, PeopleFolder, VaultSession } from './client';
import { toBase64 } from './bridge';
import { UnsavedFiles, addUnsaved } from './unsaved';
import type { SharedFolders } from '../pages/Drive';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
vi.mock('../pages/Login', () => ({
  Login: ({ onSuccess }: { onSuccess: () => void }) => <button onClick={onSuccess}>Sign in as Ben</button>,
}));
const { Drive } = await import('../pages/Drive');
const { App } = await import('../App');
const { loadFolders } = await import('./people');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example', people_folders: true };
const keyOf = (id: string) => ({ recipient: 'age1' + id, signing: toBase64(new TextEncoder().encode(id)) });
const fp: Record<string, string> = {};
const member = (user: string, role = 'editor') => ({ user, fingerprint: fp[user], role });
const T = 'a1111111-1111-4111-8111-111111111111';

beforeEach(async () => {
  fake = new FakeVault();
  fake.peopleOn = true;
  fake.keyFP = fp.u1 = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  fake.directory = [{ id: 'u1', name: 'Ann', username: 'ann', address: 'ann@acme.example', key: true }];
  for (const [id, name] of [['ben', 'Ben'], ['cleo', 'Cleo'], ['dora', 'Dora']]) {
    fake.directory.push({ id, name, username: id, address: `${id}@acme.example`, key: id !== 'dora' });
    if (id !== 'dora') fake.keys.set(id, keyOf(id));
    fp[id] = await fingerprint(keyOf(id));
  }
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch); installLocks();
});
afterEach(() => { cleanup(); vi.useRealTimers(); vi.unstubAllGlobals(); });

// ready is a browser with its key unlocked: this page's session, which the pages use too.
async function ready(): Promise<VaultSession> {
  const s = await vaultSession('u1', config);
  await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
  await s.createKey('correct horse battery staple');
  s.recoverySaved();
  return s;
}
const opened = async (s: VaultSession, id = T) => { s.expectVault(id, id, 'people'); await s.open(id); await s.loadTree(); return s; };
const posts = (part: string, method = 'POST') => fake.requests.filter(r => r.method === method && r.url.includes(part));
const bodyOf = (r: { body: Uint8Array }) => JSON.parse(new TextDecoder().decode(r.body));
const who = (id = T) => fake.inFolder(id).map(m => `${m.user}:${m.role}`).sort();
const notes = () => Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-upload:')).length;
// answering gives some requests another answer than the server's; it returns how often it did.
function answering(which: (url: string, method: string) => boolean, answer: () => Response | Promise<Response>) {
  const inner = fetch, seen = { n: 0 };
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => { if (!which(String(input), init?.method ?? 'GET')) return inner(input, init); seen.n++; return answer(); });
  return seen;
}
const invite = (user: string, name: string, role = 'editor') => ({ user, name, fingerprint: fp[user], role });

describe('people folders: the client', () => {
  it('makes a folder in one request and gets the same one after a lost answer', async () => {
    const s = await ready(), kept = {};
    fake.loseReply = true;
    await expect(s.createPeopleFolder('Budget 2027', kept)).rejects.toThrow(TypeError);
    const id = await s.createPeopleFolder('Budget 2027', kept);
    const sent = posts('/people-folders');
    expect(sent.map(bodyOf)[1]).toEqual(sent.map(bodyOf)[0]);
    expect(fake.folders.size).toBe(1);
    expect(sent.some(r => new TextDecoder().decode(r.body).includes('Budget'))).toBe(false);
    await opened(s, id);
    expect([s.people(), s.role()]).toEqual([true, 'manager']);
    // It remembers the key it was made with, even if the page closes before it ever opens.
    const next = await s.createPeopleFolder('Next', {});
    fake.records.set(next, [{ vault: next, sequence: 1, signer: 'ben', state: { members: [member('ben', 'manager'), member('u1')] } }]);
    s.expectVault(next, next, 'people');
    await expect(s.open(next)).rejects.toThrow('no longer starts from the key this browser saw first');
    fake.records.delete(next); fake.folders.delete(next);
    // A refusal made nothing, so the next try is a new folder.
    fake.records.set('x', []);
    fake.peopleOn = false;
    await expect(s.createPeopleFolder('Other', kept)).rejects.toThrow('Not found');
    expect(kept).toEqual({ made: undefined });
  });

  it('says how many encrypted folders one can be in', async () => {
    const s = await ready();
    fake.recordedVaults = 256;
    await expect(s.createPeopleFolder('One more', {})).rejects.toThrow(FOLDER_LIMIT(256));
    expect(posts('/people-folders')).toEqual([]);
  });

  it('reads the names of folders without opening them, and again only when they changed', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await ready(), [f] = await s.peopleFolders();
    expect(f).toMatchObject({ id: T, name: null, role: 'editor', members: 2, managers: 1, key_change: false, deleted: false });
    expect(await s.folderName(f)).toBe('Budget');
    expect(s.role()).toBe('');
    expect((await s.peopleFolders())[0].name).toBe('Budget');
    fake.folders.get(T)!.name = fake.sealName('Budget 2028', 'ben');
    expect((await s.peopleFolders())[0].name).toBeNull();
  });

  it('keeps no name that a passing error left unread, and none that does not verify', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await ready(), [f] = await s.peopleFolders(), name = async () => (await s.peopleFolders())[0].name;
    // Signed out meanwhile, or a server that is away: neither says anything about the name.
    answering(url => url.includes(`/vaults/${T}/records`), () => Response.json({ error: 'Sign in' }, { status: 401 }));
    await expect(s.folderName(f)).rejects.toThrow('Sign in');
    expect(await name()).toBeNull();
    vi.stubGlobal('fetch', fake.fetch);
    answering(url => url.includes('/api/vault-keys/ben'), () => Response.json({ error: 'busy' }, { status: 503 }));
    expect([await s.folderName(f), await name()]).toEqual(['', null]);
    vi.stubGlobal('fetch', fake.fetch);
    expect([await s.folderName(f), await name()]).toEqual(['Budget', 'Budget']);
    // The next person here reads their own.
    s.lock();
    expect((s as unknown as { names: Map<string, unknown> }).names.size).toBe(0);
  });

  it('shows a folder without a name when its name does not verify under a valid history', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await ready(), [f] = await s.peopleFolders(), real = fake.bridge.call.bind(fake.bridge), asked: unknown[] = [];
    vi.spyOn(fake.bridge, 'call').mockImplementation(<X,>(action: string, input?: unknown): X => {
      if (action !== 'folderName') return real<X>(action, input);
      real(action, input); // the history is fine
      asked.push(input);
      throw new Error('The folder name did not verify');
    });
    expect(await s.folderName(f)).toBe('');
    expect(asked).toMatchObject([{ Kind: 'people' }]);
    expect((await s.peopleFolders())[0].name).toBe(''); // that is known, and not read again
  });

  it('waits out a busy server for the list and its names only while a person waits for them', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await ready();
    let refused = 1, asked = 0;
    const limit = (what: RegExp) => { refused = 1; asked = 0; vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => {
      if (!what.test(String(i))) return fake.fetch(i, o);
      asked++;
      return refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '1' } }) : fake.fetch(i, o);
    }); };
    const shown: (string | null)[] = [], show = (f: PeopleFolder[]) => { shown.push(f[0].name); };
    limit(/people-folders/);
    await expect(loadFolders(s, show)).rejects.toMatchObject({ status: 429 });
    expect([asked, shown]).toEqual([1, []]);
    limit(new RegExp(`/vaults/${T}/records`));
    await loadFolders(s, show, () => false);
    expect(shown).toEqual([null, 'Budget']);
    expect(asked).toBeGreaterThan(1);
  });

  it('shows no list of folders that was read for a place the person has left, and reads no more names for it', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await ready(), shown: unknown[] = [], names = vi.spyOn(s, 'folderName');
    let left = false;
    vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => { if (String(i).endsWith('/people-folders')) left = true; return fake.fetch(i, o); });
    await loadFolders(s, f => shown.push(f), () => left);
    expect([shown, names.mock.calls]).toEqual([[], []]);
    left = false;
    names.mockImplementation(async () => { left = true; return 'Budget'; });
    vi.stubGlobal('fetch', fake.fetch);
    await loadFolders(s, f => shown.push(f), () => left);
    expect(shown).toHaveLength(1);
  });

  it('reads a name with the key it holds of somebody whose key the server lost', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await ready(), held = (s as unknown as { held: { get: () => Promise<unknown> } }).held, [f] = await s.peopleFolders();
    fake.keys.delete('ben');
    vi.spyOn(held, 'get').mockResolvedValue({ records: [], keys: { ben: keyOf('ben') }, recovery: {} });
    expect(await s.folderName(f)).toBe('Budget');
  });

  it('lets in exactly the key that was shown, and nobody for whom it has seen another key', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager')]);
    const s = await opened(await ready());
    fake.keys.set('ben', keyOf('mallory'));
    await expect(s.letIn(invite('ben', 'Ben'))).rejects.toThrow('The key of Ben is not the one you saw');
    fake.keys.set('ben', keyOf('ben'));
    await s.letIn(invite('ben', 'Ben'));
    expect(who()).toEqual(['ben:editor', 'u1:manager']);
    // Somebody else let Ben in with a key that is not the one shown here.
    await expect(s.letIn({ ...invite('ben', 'Ben'), fingerprint: fp.cleo })).rejects.toThrow('The key of Ben is not the one you saw');
    // Taken out again and offered with another key: this browser knows better.
    await s.removePerson('ben');
    fake.keys.set('ben', keyOf('mallory'));
    const other = await fingerprint(keyOf('mallory'));
    expect(await s.candidates([{ id: 'ben', name: 'Ben' }])).toMatchObject([{ user: 'ben', fingerprint: other, other: true }]);
    await expect(s.letIn({ ...invite('ben', 'Ben'), fingerprint: other })).rejects.toThrow(otherKey('Ben'));
    expect(who()).toEqual(['u1:manager']);
  });

  it('reads the members again when another manager was faster, and signs a new record', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('dora', 'manager')]);
    fake.keys.set('dora', keyOf('dora'));
    const s = await opened(await ready());
    fake.meanwhile = () => fake.sign(T, 'dora', [member('u1', 'manager'), member('dora', 'manager'), member('cleo')], 'add');
    await s.letIn(invite('ben', 'Ben'));
    expect(who()).toEqual(['ben:editor', 'cleo:editor', 'dora:manager', 'u1:manager']);
    // Done by the other one already: nothing is signed.
    const before = fake.records.get(T)!.length;
    await s.letIn(invite('cleo', 'Cleo'));
    expect(fake.records.get(T)!.length).toBe(before);
    // No manager any more: it says so and signs nothing.
    fake.meanwhile = () => fake.sign(T, 'dora', [member('u1'), member('dora', 'manager'), member('cleo'), member('ben')], 'role');
    await expect(s.removePerson('cleo')).rejects.toThrow('You can no longer manage this folder.');
    expect(who()).toEqual(['ben:editor', 'cleo:editor', 'dora:manager', 'u1:editor']);
  });

  it('gives up after three tries, and leaves the folder open', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    const s = await opened(await ready());
    let n = 0;
    const again = () => { fake.sign(T, 'ben', [member('u1', 'manager'), member('ben', 'manager')], 'role'); n++; queueMicrotask(() => { fake.meanwhile = again; }); };
    fake.meanwhile = again;
    await expect(s.letIn(invite('cleo', 'Cleo'))).rejects.toThrow('Other people are changing this folder right now');
    expect(n).toBe(3);
    expect(s.list('')).toEqual([]);
  });

  it('asks again when the role or key changed after the page was shown', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    const s = await opened(await ready());
    await expect(s.setFolderRole({ user: 'ben', fingerprint: fp.ben, role: 'reader' }, 'manager')).rejects.toThrow('key or role changed meanwhile');
    await expect(s.setFolderRole({ user: 'ben', fingerprint: fp.cleo, role: 'editor' }, 'manager')).rejects.toThrow('key or role changed meanwhile');
    await s.setFolderRole(member('ben'), 'manager');
    expect(who()).toEqual(['ben:manager', 'u1:manager']);
    await expect(s.setFolderRole(member('cleo'), 'manager')).rejects.toThrow('no longer in the folder');
  });

  it('signs a change once when the answer to it was lost, and none in a workspace', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager')]);
    const s = await opened(await ready());
    let lost = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await fake.fetch(input, init);
      if (!lost && String(input).endsWith('/records') && init?.method === 'POST') { lost = true; throw new TypeError('network'); }
      return r;
    });
    await s.letIn(invite('ben', 'Ben'));
    expect(fake.records.get(T)!.map(r => r.change)).toEqual([undefined, 'add']);
    await s.open(await s.createWorkspaceVault('mine'));
    const before = posts('/records').length;
    await expect(s.letIn(invite('cleo', 'Cleo'))).rejects.toThrow();
    expect(posts('/records').length).toBe(before);
  });

  it('shows a server that was restored meanwhile the newest members before it changes them', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager')]);
    const s = await opened(await ready());
    fake.restored.add(T);
    fake.requests.length = 0;
    await s.letIn(invite('ben', 'Ben'));
    expect(fake.replays.length).toBe(1);
    // Before it decided what to sign, not after.
    const at = (part: string) => fake.requests.map(r => r.url.includes(part)).lastIndexOf(true);
    expect(at('/replay')).toBeLessThan(at('/vault-keys/ben'));
    expect(who()).toEqual(['ben:editor', 'u1:manager']);
  });

  it('renames again when another manager changed the folder meanwhile, and closes one it left', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    const s = await opened(await ready());
    let first = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (first && String(input).endsWith('/name')) { first = false; return Response.json({ error: 'Vault state changed' }, { status: 409 }); }
      return fake.fetch(input, init);
    });
    await s.renamePeopleFolder('Budget 2028');
    expect(fake.folders.get(T)!.name).toMatchObject({ sealed: seal('Budget 2028') });
    expect(await s.leavePeopleFolder(T)).toBe(false);
    expect(s.role()).toBe('');
  });

  it('says that a change is saved when only the witness did not answer', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    const s = await opened(await ready());
    let stored = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (stored && String(input).includes('/vault-witness/')) throw new TypeError('network');
      const r = await fake.fetch(input, init);
      if (String(input).endsWith('/records') && init?.method === 'POST') stored = true;
      return r;
    });
    await expect(s.removePerson('ben')).rejects.toThrow(Unconfirmed);
    expect(who()).toEqual(['u1:manager']);
  });

  it('only takes people out after a restore, until somebody has said who is in the folder', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben'), member('cleo')]);
    fake.feedFenced.add(T);
    const s = await opened(await ready()), first = 'This folder was restored from a backup. Check first who is in it.', before = fake.requests.length;
    fake.keys.set('dora', keyOf('dora'));
    await expect(s.letIn(invite('dora', 'Dora'))).rejects.toThrow(first);
    await expect(s.setFolderRole(member('ben'), 'manager')).rejects.toThrow(first);
    await expect(s.renamePeopleFolder('Other')).rejects.toThrow(first);
    expect(fake.requests.slice(before).filter(r => r.method !== 'GET' && !r.url.includes('witness'))).toEqual([]);
    expect(await s.removePerson('ben')).toBe(true);
    expect(who()).toEqual(['cleo:editor', 'u1:manager']);
    await s.confirmPeople(s.unconfirmed());
    await s.setFolderRole(member('cleo'), 'manager');
    expect(who()).toEqual(['cleo:manager', 'u1:manager']);
    // What was said of this folder says nothing about the next one.
    fake.feedFenced.add(T); await s.loadTree();
    const next = await s.createPeopleFolder('Next', {});
    s.expectVault(next, next, 'people');
    await s.open(next);
    expect(s.unconfirmed()).toBe('');
  });

  it('lists who signed records say is in the folder, with what the server adds to it', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben'), member('cleo')]);
    const s = await opened(await ready());
    answering(url => url.endsWith(`/${T}/members`), () => Response.json({ members: [{ user_id: 'ben', name: 'Ben', address: 'ben@acme.example', role: 'manager', state: 'active' }, { user_id: 'mallory', name: 'Mallory', address: '', role: 'manager', state: 'active' }] }));
    expect((await s.folderMembers()).map(m => [m.user_id, m.name, m.role])).toEqual([['u1', '', 'manager'], ['ben', 'Ben', 'editor'], ['cleo', '', 'editor']]);
  });

  it('takes out who is gone, says exactly whom, and never this account', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben'), member('cleo'), member('dora')]);
    fake.keys.set('dora', keyOf('dora'));
    const s = await opened(await ready());
    fake.folders.get(T)!.left.push('ben', 'cleo', 'dora');
    const list = () => Response.json({ members: ['u1', 'ben', 'cleo', 'dora'].map(user_id => ({ user_id, name: user_id === 'dora' ? '' : user_id, address: '', role: 'editor', state: user_id === 'dora' ? 'gone' : 'left' })) });
    answering(url => url.endsWith(`/${T}/members`), list);
    // Somebody else was faster with Ben.
    fake.meanwhile = () => fake.sign(T, 'cleo', [member('u1', 'manager'), member('cleo'), member('dora')]);
    expect((await s.removeGone()).map(m => m.user_id)).toEqual(['cleo', 'dora']);
    expect(who()).toEqual(['u1:manager']);
    expect([s.takeRemoved().map(m => m.name), s.takeRemoved()]).toEqual([['cleo', ''], []]);
  });

  it('takes out everyone who is gone before it writes, and seals the file again', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben'), member('cleo')]);
    const s = await opened(await ready());
    await s.upload(T, '', new File(['one'], 'one.txt'), 'one.txt', () => {});
    let once = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      // Both leave when the second file is half sent.
      if (!once && init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) { once = true; fake.folders.get(T)!.left.push('ben', 'cleo'); }
      return fake.fetch(input, init);
    });
    const started = posts('/uploads').length, said: string[] = [];
    await s.upload(T, '', new File(['two'], 'two.txt'), 'two.txt', () => {}, undefined, (on, text) => { if (on && text) said.push(text); });
    expect(who()).toEqual(['u1:manager']);
    expect(said).toEqual([KEY_CHANGE]);
    expect(posts('/uploads').length - started).toBe(2);
    expect(s.list('').map(i => i.name).sort()).toEqual(['one.txt', 'two.txt']);
    expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-upload:'))).toEqual([]);
  });

  it('asks again for the new key after a busy server, while an upload waits for it', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    const s = await opened(await ready());
    let once = false, refused = 2;
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (!once && init?.method === 'PUT' && url.startsWith('/api/vault-uploads/')) { once = true; fake.folders.get(T)!.left.push('ben'); }
      return url.endsWith('/people-folders') && refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '15' } }) : fake.fetch(input, init);
    });
    const said: string[] = [];
    let done = false;
    const up = s.upload(T, '', new File(['two'], 'two.txt'), 'two.txt', () => {}, undefined, (on, text) => { if (on && text) said.push(text); }).finally(() => { done = true; });
    up.catch(() => {});
    while (!done) { await vi.advanceTimersByTimeAsync(5_000); await new Promise(r => setImmediate(r)); }
    await up;
    expect([refused < 0, said]).toEqual([true, [KEY_CHANGE]]);
    expect(s.list('').map(i => i.name)).toEqual(['two.txt']);
  });

  // A key change ends an upload at any of its requests, and the server says so in two ways.
  for (const at of ['PUT', 'complete', 'GET']) for (const status of [409, 404])
    it(`seals the file again when the key changed before ${at}, answered ${status}`, async () => {
      fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1'), member('cleo')]);
      const s = await opened(await ready()), notes = () => Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-upload:')).length;
      let changed = false, starts = 0;
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input), step = url.endsWith('/complete') ? 'complete' : init?.method ?? 'GET';
        // A page that closes right now still finds which file to ask for again.
        if (step === 'POST' && url.endsWith('/uploads') && ++starts === 2) expect(notes()).toBe(1);
        if (changed || !url.startsWith('/api/vault-uploads/')) return fake.fetch(input, init);
        if (at === 'GET' && step === 'complete') throw new TypeError('network');
        if (step !== at) return fake.fetch(input, init);
        changed = true;
        fake.sign(T, 'ben', [member('ben', 'manager'), member('u1')]);
        for (const u of fake.uploads.values()) u.done = true;
        return status === 409 ? Response.json({ error: 'Vault state changed', code: 'key_change' }, { status }) : fake.fetch(input, init);
      });
      let done = false;
      const up = s.upload(T, '', new File(['two'], 'two.txt'), 'two.txt', () => {}).finally(() => { done = true; });
      up.catch(() => {});
      while (!done) { await vi.advanceTimersByTimeAsync(5_000); await new Promise(r => setImmediate(r)); }
      await up;
      expect([changed, starts, notes()]).toEqual([true, 2, 0]);
      expect(s.list('').map(i => i.name)).toEqual(['two.txt']);
    });

  it('seals the file again for each key when people are taken out one after another', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1'), member('cleo'), member('dora')]);
    fake.keys.set('dora', keyOf('dora'));
    const s = await opened(await ready()), lists = [[member('ben', 'manager'), member('u1'), member('cleo')], [member('ben', 'manager'), member('u1')]];
    let starts = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (init?.method === 'POST' && url.endsWith('/uploads')) starts++;
      if (lists.length && url.startsWith('/api/vault-uploads/') && init?.method === 'PUT') {
        fake.sign(T, 'ben', lists.shift()!);
        for (const u of fake.uploads.values()) u.done = true;
      }
      return fake.fetch(input, init);
    });
    await s.upload(T, '', new File(['two'], 'two.txt'), 'two.txt', () => {});
    expect([starts, s.list('').map(i => i.name)]).toEqual([3, ['two.txt']]);
  });

  it('waits for the new key when it can\'t make one', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1'), member('cleo')]);
    const s = await opened(await ready());
    fake.folders.get(T)!.left.push('cleo');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    let done = false;
    const up = s.upload(T, '', new File(['two'], 'two.txt'), 'two.txt', () => {}).then(() => { done = true; });
    for (let i = 0; i < 20; i++) { await vi.advanceTimersByTimeAsync(5_000); await new Promise(r => setImmediate(r)); }
    expect(done).toBe(false);
    await expect(s.renamePeopleFolder('New')).rejects.toThrow(KeyChange);
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'New' })).rejects.toThrow(KeyChange);
    fake.sign(T, 'ben', [member('ben', 'manager'), member('u1')]);
    while (!done) { await vi.advanceTimersByTimeAsync(5_000); await new Promise(r => setImmediate(r)); }
    await up;
    expect(s.list('').map(i => i.name)).toEqual(['two.txt']);
  });

  // left: the person is not on the folder's page any more, where turn refuses.
  for (const [how, end, said] of [
    ['the person left the folder', () => { away = true; }, VaultChanged],
    ['nobody can make a key any more', () => { fake.gone = ['ben']; }, UNMANAGED],
    ['the folder is gone', () => { fake.folders.delete(T); answering(url => url.includes(`/vaults/${T}/`), () => Response.json({ error: 'Not found' }, { status: 404 })); }, 'does not open for you'],
    ['the list of folders fails', () => { answering(url => url.endsWith('/people-folders'), () => Response.json({ error: 'No' }, { status: 403 })); }, 'No'],
  ] as [string, () => void, never][]) it(`stops waiting for a key, and leaves no note, when ${how}`, async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1'), member('cleo')]);
    const s = await opened(await ready());
    fake.folders.get(T)!.left.push('cleo');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    away = false;
    const asks = () => posts('/people-folders', 'GET').length, before = asks();
    let error: unknown = null;
    const up = s.upload(T, '', new File(['two'], 'two.txt'), 'two.txt', () => {}, undefined, undefined, async work => { if (away) throw new VaultChanged(); await work(); }).catch(e => { error = e; });
    const on = async (n: number) => { for (let i = 0; i < n && !error; i++) { await vi.advanceTimersByTimeAsync(5_000); await new Promise(r => setImmediate(r)); } };
    while (!error && asks() === before) await on(1); // it waits once it looks if the folder has its new key
    await on(3);
    expect(error).toBeNull();
    end();
    await on(Infinity); // the test's own limit ends it
    await up;
    expect(() => { throw error; }).toThrow(said);
    expect([notes(), posts('/complete').length]).toEqual([0, 0]);
  });
  let away = false;

  it('names a file whose upload a closed page left unfinished, but not one that another page sends', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager')]);
    const s = await opened(await ready()), kept: Kept = {};
    let stop = () => {}, sending = () => {};
    const reached = new Promise<void>(r => { sending = r; });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) { sending(); await new Promise<void>(r => { stop = r; }); return Response.json({ error: 'gone' }, { status: 500 }); }
      return fake.fetch(input, init);
    });
    const up = s.upload(T, '', new File(['report'], 'report.pdf'), 'report.pdf', () => {}, undefined, undefined, undefined, kept).catch(() => {});
    await reached;
    await s.loadTree();
    expect(await s.finishUploads()).toEqual([]); // still being sent
    stop();
    await up;
    expect(await s.finishUploads()).toMatchObject([{ name: 'report.pdf', parent: '', again: true }]);
    const [u] = await s.finishUploads();
    s.forgetUpload(u);
    expect(await s.finishUploads()).toEqual([]);
  });

  it('a member checks a restored folder for reading, and does not make it writable', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    fake.feedFenced.add(T); fake.restored.add(T);
    const s = await opened(await ready());
    expect([fake.replays.length, fake.confirms.length]).toEqual([1, 1]);
    expect(s.restoreNotice()).toContain('You can read it');
  });

  it('writes nothing after a restore before a manager confirmed exactly the list of people they saw', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben'), member('cleo')]);
    fake.feedFenced.add(T); fake.restored.add(T);
    const s = await opened(await ready()), seen = s.unconfirmed();
    const file = (name: string) => s.upload(T, '', new File([name], name), name, () => {});
    expect([seen, s.restoreNotice(), fake.confirms.length]).toEqual(['h1', '', 1]);
    await expect(file('a.txt')).rejects.toThrow('This folder was restored from a backup');
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'New' })).rejects.toThrow('This folder was restored from a backup');
    expect([posts('/uploads').length, posts('/items/').length, fake.cancels.length]).toEqual([0, 0, 0]);
    // Taking somebody out makes another list, which has to be looked at in turn.
    await s.removePerson('ben');
    await expect(s.confirmPeople(seen)).rejects.toThrow('The people in this folder have changed. Check the list again.');
    // So does a change by somebody else, which only the server knows of yet.
    const next = s.unconfirmed();
    expect(next).toBe('h2');
    const inner = fake.fetch;
    let moved = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!moved && String(input).endsWith('/feed/confirm') && (await new Response(init?.body).text()).includes('members')) { moved = true; fake.sign(T, 'u1', [member('u1', 'manager')]); }
      return inner(input, init);
    });
    await expect(s.confirmPeople(next)).rejects.toThrow('The people in this folder have changed. Check the list again.');
    expect([s.unconfirmed(), s.members()]).toEqual(['h3', []]);
    expect(fake.feedFenced.has(T)).toBe(true);
    await s.confirmPeople('h3');
    expect([s.unconfirmed(), fake.feedFenced.has(T)]).toEqual(['', false]);
    await file('a.txt');
    expect(s.list('').map(i => i.name)).toEqual(['a.txt']);
    const before = fake.confirms.length;
    await s.confirmPeople('h3'); // another page was first
    expect(fake.confirms.length).toBe(before);
  });

  it('waits for the list also after a manager accepted that files are lost', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    const s = await opened(await ready());
    fake.feedFenced.add(T);
    fake.outcomes = [{ code: 'rolled_back' }];
    await expect(s.loadTree()).rejects.toThrow('older than');
    const offer = await s.discardOffer();
    await s.acceptRestart(offer!);
    expect([fake.restarts.length, s.unconfirmed()]).toEqual([1, 'h1']);
    await s.confirmPeople('h1');
    expect(s.unconfirmed()).toBe('');
  });

  it('forgets who was chosen when the user signs out, and never stores a name in the clear', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager')]);
    const s = await opened(await ready());
    s.invite([invite('ben', 'Ben'), invite('cleo', 'Cleo')]);
    const stored = Object.entries(localStorage).filter(([k]) => k.startsWith('kydrive-vault-invited:'));
    expect(stored.length).toBe(1);
    expect(stored[0][1]).not.toContain('Ben');
    await s.letIn(invite('ben', 'Ben'));
    expect(s.invited().map(i => i.user)).toEqual(['cleo']);
    await lockVaultSession();
    s.invite([invite('cleo', 'Cleo')], T); // what still ran keeps nothing either
    expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-invited:'))).toEqual([]);
  });
});

// Page is the drive page with the two things the app frame does for it: the list and the button.
function Page() {
  const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
  const [selected, setSelected] = useState('');
  const [people, setPeople] = useState<SharedFolders | null>(null);
  const [making, setMaking] = useState(false);
  return <>
    <UnsavedFiles user="u1" />
    <nav aria-label="Main">{people?.folders.map(f => <button key={f.id} onClick={() => setSelected(f.id)}>{(f.name || 'Shared folder') + (f.deleted ? ' (deleted)' : '')}</button>)}
      {people?.make && <button onClick={() => setMaking(true)}>New shared folder</button>}</nav>
    <Drive hosted admin={false} userId="u1" openInNewTab={false} workspaces={workspaces} onWorkspacesChange={setWorkspaces} selected={selected} onSelectWorkspace={setSelected}
      people={people} onPeopleChange={setPeople} makingFolder={making} onMakingFolder={setMaking} />
  </>;
}
const nav = () => within(screen.getByRole('navigation', { name: 'Main' }));
const button = (name: string | RegExp) => screen.findByRole('button', { name });
const click = async (name: string | RegExp) => fireEvent.click(await button(name));
const chooseMenu = async (item: string) => { await click('Folder'); fireEvent.click(await screen.findByRole('menuitem', { name: item })); };

let current: VaultSession;
async function page(folder?: string) {
  const s = current = await ready(), mine = await s.createWorkspaceVault('mine');
  s.close();
  fake.workspaces = [{ id: 'mine', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 30, keep_versions: 0, editors_share: false, items: 0, vault: mine }];
  render(<Page />);
  await screen.findByText('No files here yet');
  if (folder) { fireEvent.click(await nav().findByRole('button', { name: folder })); await screen.findByRole('heading', { name: folder, level: 1 }); await button('People'); }
  return s;
}

describe('people folders: the pages', () => {
  it('makes a folder with the people ticked: name, tick, create', async () => {
    fake.addFolder(T, 'Older', [member('u1', 'manager')]);
    await page('Older');
    fake.reduceUnfloored = true;
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    expect(box.getByText('Names and addresses come from our server. To be sure it is really them, compare safety numbers first.')).toBeTruthy();
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget 2027' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    expect((box.getByRole('checkbox', { name: 'Ben can also manage people' }) as HTMLInputElement).checked).toBe(true);
    // Who they are, how to reach them and which key they get.
    const f = fp.ben.toUpperCase();
    expect(box.getByText(`ben@acme.example · key ${f.slice(0, 4)} ${f.slice(4, 8)}`)).toBeTruthy();
    // Someone who never opened Drive has no key to get in with.
    expect(box.getByText('Dora needs to open Drive once first')).toBeTruthy();
    expect(box.queryByRole('checkbox', { name: 'Add Dora' })).toBeNull();
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText(/^Ben joined\. Compare safety numbers\./)).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Budget 2027', level: 1 })).toBeTruthy();
    const id = [...fake.folders.keys()][1];
    expect(who(id)).toEqual(['ben:manager', 'u1:manager']);
    expect(await nav().findByRole('button', { name: 'Budget 2027' })).toBeTruthy();
    // Said once, not each time the folder opens.
    fireEvent.click(nav().getByRole('button', { name: 'New shared folder' }));
    await click('Cancel');
    expect(screen.getByText(/^Ben joined/)).toBeTruthy();
    // It opened at once: this page made it, so there is nothing to ask.
    expect(screen.queryByText('Nothing earlier to compare with')).toBeNull();
    // A shared folder is no workspace: neither its page nor any request treats it as one.
    expect(document.querySelector('.drive-page')?.textContent).not.toMatch(/workspace/i);
    expect(fake.requests.filter(r => /workspace/.test(r.url) && r.url.includes(id))).toEqual([]);
  });

  it('gives nobody a place with another key than the one ticked, and takes the tick away', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    fireEvent.click(box.getByRole('checkbox', { name: 'Add Cleo' }));
    fireEvent.click(box.getByRole('checkbox', { name: 'Ben can also manage people' }));
    // Another key by the time somebody looks for them again.
    fake.keys.set('ben', keyOf('mallory'));
    const find = box.getByLabelText('Find a person');
    fireEvent.change(find, { target: { value: 'be' } });
    expect(await box.findByText('The key of Ben is not the one you ticked any more, so the tick is gone. Compare the new key before you tick again.')).toBeTruthy();
    const add = await box.findByRole('checkbox', { name: 'Add Ben' }) as HTMLInputElement;
    expect([add.checked, box.queryByRole('checkbox', { name: 'Ben can also manage people' })]).toEqual([false, null]);
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    await screen.findByRole('heading', { name: 'Budget', level: 1 });
    expect(who([...fake.folders.keys()][0])).toEqual(['cleo:manager', 'u1:manager']);
  });

  it('makes no folder when Enter is pressed in the search', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    // The browser sends the form unless the key's default is prevented.
    expect(fireEvent.keyDown(box.getByLabelText('Find a person'), { key: 'Enter' })).toBe(false);
    expect(fireEvent.keyDown(box.getByLabelText('Folder name'), { key: 'Enter' })).toBe(true);
  });

  it('still names who was chosen when the new folder did not open', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    const inner = fake.fetch;
    let failed = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => { if (!failed && /vaults\/.*\/records/.test(String(input))) { failed = true; throw new TypeError('network'); } return inner(input, init); });
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText('Not in this folder yet: Ben.')).toBeTruthy();
    expect([failed, who([...fake.folders.keys()][0])]).toEqual([true, ['u1:manager']]);
  });

  it('makes no folder while files are being uploaded', async () => {
    const s = await page();
    vi.spyOn(s, 'isSaving').mockReturnValue(true);
    await click('New shared folder');
    fireEvent.change(await screen.findByLabelText('Folder name'), { target: { value: 'Budget' } });
    await click('Create');
    expect(await screen.findByText('Wait until your uploads are finished, then create the folder.')).toBeTruthy();
    expect(fake.folders.size).toBe(0);
  });

  it('asks before it makes a folder that nobody else can manage', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    fireEvent.click(box.getByRole('checkbox', { name: 'Ben can also manage people' }));
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText('If you lose your account, nobody can add people and the folder may become read-only for good. Create anyway?')).toBeTruthy();
    expect(fake.folders.size).toBe(0);
    fireEvent.click(screen.getByRole('button', { name: 'Create anyway' }));
    expect(await screen.findByText(/You are the only one who can manage this folder/)).toBeTruthy();
    expect(who([...fake.folders.keys()][0])).toEqual(['ben:editor', 'u1:manager']);
    expect(await button('Choose a second manager')).toBeTruthy();
  });

  it.each(['manager', 'editor'])('shows who is missing when somebody could not be added, and adds them later as what they were chosen for: %s', async role => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Cleo' }));
    if (role === 'editor') fireEvent.click(box.getByRole('checkbox', { name: 'Cleo can also manage people' }));
    fake.keys.set('cleo', keyOf('mallory')); // between the click and the signature
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText('Not in this folder yet: Cleo.')).toBeTruthy();
    const [id] = [...fake.folders.keys()];
    expect(who(id)).toEqual(['ben:manager', 'u1:manager']);
    fake.keys.set('cleo', keyOf('cleo'));
    await click('Add people');
    expect((await screen.findByRole('checkbox', { name: 'Cleo can also manage people' }) as HTMLInputElement).checked).toBe(role === 'manager');
    fireEvent.click(await button('Add Cleo'));
    await waitFor(() => expect(who(id)).toEqual(['ben:manager', `cleo:${role}`, 'u1:manager']));
    await waitFor(() => expect(screen.queryByText('Not in this folder yet: Cleo.')).toBeNull());
  });

  it('asks before it adds somebody whose key is not the one they were chosen with', async () => {
    const s = await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Cleo' }));
    fake.keys.set('cleo', keyOf('mallory'));
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText('Not in this folder yet: Cleo.')).toBeTruthy();
    expect(await screen.findByText('The key of Cleo is not the one you saw. Check the key number and try again.')).toBeTruthy();
    const [id] = [...fake.folders.keys()], records = posts(`/vaults/${id}/records`).length, other = await fingerprint(keyOf('mallory'));
    await click('Add people');
    expect(await screen.findByText(notChosen('Cleo'))).toBeTruthy();
    expect([screen.queryByRole('button', { name: 'Add Cleo' }), screen.queryByRole('checkbox', { name: 'Cleo can also manage people' })]).toEqual([null, null]);
    // Not by another way either.
    await expect(s.letIn({ ...invite('cleo', 'Cleo'), fingerprint: other })).rejects.toThrow(notChosen('Cleo'));
    expect([posts(`/vaults/${id}/records`).length, who(id)]).toEqual([records, ['ben:manager', 'u1:manager']]);
    // After a yes it is an ordinary add, and what was chosen beside the old key is not carried over.
    await click('Use the new key of Cleo');
    expect((await screen.findByRole('checkbox', { name: 'Cleo can also manage people' }) as HTMLInputElement).checked).toBe(false);
    expect([screen.queryByText(notChosen('Cleo')), who(id)]).toEqual([null, ['ben:manager', 'u1:manager']]);
    fireEvent.click(await button('Add Cleo'));
    await waitFor(() => expect(who(id)).toEqual(['ben:manager', 'cleo:editor', 'u1:manager']));
  });

  it('does not take a role ticked beside another key', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Cleo' }));
    fireEvent.click(box.getByRole('checkbox', { name: 'Cleo can also manage people' }));
    fake.keys.set('cleo', keyOf('mallory'));
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    await screen.findByText('Not in this folder yet: Cleo.');
    fake.keys.set('cleo', keyOf('cleo'));
    await click('Add people');
    const manages = async () => await screen.findByRole('checkbox', { name: 'Cleo can also manage people' }) as HTMLInputElement;
    fireEvent.click(await manages());
    expect((await manages()).checked).toBe(true);
    // Another key while the dialog is open.
    fake.keys.set('cleo', keyOf('mallory'));
    fireEvent.change(screen.getByLabelText('Find a person'), { target: { value: 'cl' } });
    await click('Use the new key of Cleo');
    expect((await manages()).checked).toBe(false);
    fireEvent.click(await button('Add Cleo'));
    await waitFor(() => expect(who([...fake.folders.keys()][0])).toEqual(['ben:manager', 'cleo:editor', 'u1:manager']));
  });

  it('finds a person by the address the list shows', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    await box.findByRole('checkbox', { name: 'Add Ben' });
    fireEvent.change(box.getByLabelText('Find a person'), { target: { value: fake.directory.find(d => d.id === 'cleo')!.address } });
    await waitFor(() => expect(box.queryByRole('checkbox', { name: 'Add Ben' })).toBeNull());
    expect(box.getByRole('checkbox', { name: 'Add Cleo' })).toBeTruthy();
  });

  it('keeps a tick taken away when another key is shown', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    await page('Budget');
    await click('People');
    const manages = async () => await screen.findByRole('checkbox', { name: 'Cleo can also manage people' }) as HTMLInputElement;
    expect((await manages()).checked).toBe(true);
    fireEvent.click(await manages());
    const old = fp.cleo.slice(0, 4).toUpperCase(), other = await fingerprint(keyOf('mallory'));
    fake.keys.set('cleo', keyOf('mallory'));
    fireEvent.change(screen.getByLabelText('Find a person'), { target: { value: 'cl' } });
    await screen.findByText(new RegExp(`key ${other.slice(0, 4)}`, 'i'));
    expect([screen.queryByText(new RegExp(`key ${old}`, 'i')), (await manages()).checked]).toEqual([null, false]);
    fireEvent.click(await button('Add Cleo'));
    await waitFor(() => expect(who()).toEqual(['ben:manager', 'cleo:editor', 'u1:manager']));
  });

  it('is not offered where the server has it off, but folders are still listed', async () => {
    fake.peopleOn = false;
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const inner = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/vault/config' ? Response.json({ ...config, people_folders: false }) : inner(input, init));
    await page('Budget');
    expect(nav().queryByRole('button', { name: 'New shared folder' })).toBeNull();
  });

  it('never adds or raises anybody by itself, and offers no public link', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    fake.members = [{ user_id: 'cleo', name: 'Cleo', role: 'editor' }];
    const s = await page('Budget');
    await s.upload(T, '', new File(['x'], 'a.txt'), 'a.txt', () => {});
    await click('Refresh');
    fireEvent.click(await button('Actions for a.txt'));
    expect(screen.queryByRole('menuitem', { name: 'Public link' })).toBeNull();
    expect(screen.getByRole('menuitem', { name: 'Rename' })).toBeTruthy();
    expect(posts(`/vaults/${T}/records`)).toEqual([]);
    expect(posts('workspace-members', 'GET')).toEqual([]);
  });

  it('removes a person only after a question, and says what that means', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    await page('Budget');
    await click('People');
    // Only those who are not in it yet can be added.
    expect(await screen.findByText('Dora needs to open Drive once first')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add Cleo' })).toBeNull();
    fireEvent.click(await button('Remove Cleo from folder'));
    expect(await screen.findByText(/Cleo can open nothing that is added from then on/)).toBeTruthy();
    expect(who().length).toBe(3);
    await confirmRemoval();
    await waitFor(() => expect(who()).toEqual(['ben:manager', 'u1:manager']));
    expect(await screen.findByText(/Cleo was removed\./)).toBeTruthy();
    // With another key Cleo is shown, but can't be let in again.
    await click('Done');
    fake.keys.set('cleo', keyOf('mallory'));
    await click('People');
    expect(await screen.findByText(otherKey('Cleo'))).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add Cleo' })).toBeNull();
    fireEvent.click(await button('Stop Ben managing people'));
    await waitFor(() => expect(who()).toEqual(['ben:editor', 'u1:manager']));
  });
  const confirmRemoval = async () => { const all = await screen.findAllByRole('button', { name: 'Remove' }); fireEvent.click(all[all.length - 1]); };

  it('shows who is on the signed list, whatever the server leaves out or adds', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    const inner = fake.fetch;
    // Cleo is left out, Ben is called a reader, and somebody is made up.
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith(`/${T}/members`)
      ? Response.json({ members: [{ user_id: 'u1', name: 'Ann', address: '', role: 'manager', state: 'active' }, { user_id: 'ben', name: 'Ben', address: 'ben@acme.example', role: 'reader', state: 'active' }, { user_id: 'mallory', name: 'Mallory', address: '', role: 'editor', state: 'active' }] }) : inner(input, init));
    await page('Budget');
    expect(screen.getByText('End-to-end encrypted files, shared with 2 people')).toBeTruthy();
    await click('People');
    const list = within(await screen.findByRole('list', { name: 'People in this folder' }));
    expect(list.getAllByRole('listitem').map(li => li.querySelector('.item-title')!.textContent)).toEqual(['Ann (you)', 'Ben', 'Somebody without a name']);
    expect(list.getByText('Not verified, can manage people')).toBeTruthy();
    // Nobody who is in it already is offered again, even if the server doesn't say so.
    expect(await screen.findByText('Dora needs to open Drive once first')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add Cleo' })).toBeNull();
    fireEvent.click(await button('Remove Somebody without a name from folder'));
    await confirmRemoval();
    await waitFor(() => expect(who()).toEqual(['ben:manager', 'u1:manager']));
  });

  it('goes on with the people after a change that is saved but not confirmed', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    await page('Budget');
    await click('People');
    let stored = false;
    const inner = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (stored && String(input).includes('/vault-witness/')) throw new TypeError('network');
      const r = await inner(input, init);
      if (String(input).endsWith('/records') && init?.method === 'POST') stored = true;
      return r;
    });
    fireEvent.click(await button('Remove Cleo from folder'));
    await confirmRemoval();
    expect(await screen.findByText('This change is saved but not confirmed yet. Refresh to check it again.')).toBeTruthy();
    vi.stubGlobal('fetch', inner);
    fireEvent.click(await button('Stop Ben managing people'));
    await waitFor(() => expect(who()).toEqual(['ben:editor', 'u1:manager']));
    await waitFor(() => expect(screen.queryByText(/saved but not confirmed/)).toBeNull());
  });

  it('tries a removal once by itself, and again only on Refresh', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    fake.folders.get(T)!.left.push('cleo');
    let refused = 0, fails = true;
    const inner = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (fails && init?.method === 'POST' && String(input).endsWith(`/${T}/records`)) { refused++; return Response.json({ error: 'Not now' }, { status: 403 }); }
      return inner(input, init);
    });
    await page('Budget');
    expect(await screen.findByText('Not now')).toBeTruthy();
    expect(await screen.findByText('Cleo is gone. Changes wait for a new key. Refresh to try again.')).toBeTruthy();
    await new Promise(r => setTimeout(r, 200));
    expect(refused).toBe(1);
    expect(screen.queryByText(/^Removed:/)).toBeNull();
    fails = false;
    await click('Refresh');
    expect(await screen.findByText(/^Removed: Cleo\./)).toBeTruthy();
    expect(who()).toEqual(['ben:manager', 'u1:manager']);
  });

  it('never takes its own account out, and holds nothing back because the server calls it gone', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    const inner = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith(`/${T}/members`)
      ? Response.json({ members: [{ user_id: 'u1', name: '', address: '', role: 'manager', state: 'gone' }, { user_id: 'ben', name: 'Ben', address: '', role: 'manager', state: 'active' }] }) : inner(input, init));
    await page('Budget');
    expect(screen.getAllByRole('button', { name: 'Upload files' }).length).toBeGreaterThan(0);
    expect([posts(`/${T}/records`), who()]).toEqual([[], ['ben:manager', 'u1:manager']]);
  });

  it('names whom an upload took out, and counts those without a name', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo'), member('dora')]);
    fake.keys.set('dora', keyOf('dora'));
    await page('Budget');
    const inner = fake.fetch;
    let once = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!once && init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) { once = true; fake.folders.get(T)!.left.push('cleo'); fake.gone = ['dora']; }
      return inner(input, init);
    });
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['x'], 'a.txt')] } });
    expect(await screen.findByText('1 file uploaded')).toBeTruthy();
    expect(screen.getByText('Removed: Cleo and one person whose account was deleted. What is added from now on can’t be read by them.')).toBeTruthy();
    expect(who()).toEqual(['ben:manager', 'u1:manager']);
  });

  it('ends an upload that waits for a key when the person leaves the folder', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1'), member('cleo')]);
    await page('Budget');
    fake.folders.get(T)!.left.push('cleo');
    vi.useFakeTimers({ toFake: ['setTimeout'], shouldAdvanceTime: true });
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['x'], 'a.txt')] } });
    expect(await screen.findByText(KEY_CHANGE)).toBeTruthy();
    expect(vaultSaving()).toBe(true);
    cleanup(); // to another page of the app
    while (vaultSaving()) { await vi.advanceTimersByTimeAsync(5_000); await new Promise(r => setImmediate(r)); }
    expect(notes()).toBe(0);
  });
  const vaultSaving = () => current.isSaving();

  it('makes the new key by itself when a manager opens the folder', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    fake.folders.get(T)!.left.push('cleo');
    await page('Budget');
    expect(await screen.findByText(/^Removed: Cleo\./)).toBeTruthy();
    expect(who()).toEqual(['ben:manager', 'u1:manager']);
    expect(screen.getAllByRole('button', { name: 'Upload files' }).length).toBeGreaterThan(0);
  });

  it('shows everybody else that changes wait', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1'), member('cleo')]);
    fake.folders.get(T)!.left.push('cleo');
    await page('Budget');
    expect(await screen.findByText('Cleo is gone. Changes wait until a manager opens this folder.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    await click('People');
    expect(await screen.findByText('Access stopped. Key change pending.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Mark Cleo as verified' })).toBeNull();
    expect(await button('Mark Ben as verified')).toBeTruthy();
    expect([screen.queryByText(/^Removed:/), screen.queryByText(/There is a new key/)]).toEqual([null, null]);
    expect(screen.queryByRole('button', { name: /Remove .* from folder/ })).toBeNull();
  });

  it('says what is left to do in a folder that nobody can manage any more', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    fake.gone = ['ben'];
    await page('Budget');
    expect(await screen.findByText('No one can manage this folder any more.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    fireEvent.click(within(document.querySelector('.drive-page')!).getByRole('button', { name: 'New shared folder' }));
    expect(await screen.findByRole('dialog', { name: 'New shared folder' })).toBeTruthy();
  });

  it('shows a colleague whose account is switched off, who keeps their place', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    fake.directory.find(d => d.id === 'ben')!.state = 'off';
    await page('Budget');
    await click('People');
    expect(await screen.findByText('Ben’s account is switched off')).toBeTruthy();
    expect(await button('Remove Ben from folder')).toBeTruthy();
    expect(who()).toEqual(['ben:editor', 'u1:manager']);
  });

  it('leaves a folder, and asks the only manager to choose another first', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    await page('Budget');
    await chooseMenu('Leave folder');
    expect(await screen.findByText('Choose somebody else who can manage this folder first. Then you can leave it.')).toBeTruthy();
    expect(posts('/leave')).toEqual([]);
    fireEvent.click(await button('Let Ben manage people'));
    await waitFor(() => expect(who()).toEqual(['ben:manager', 'u1:manager']));
    await click('Done');
    await chooseMenu('Leave folder');
    const all = await screen.findAllByRole('button', { name: 'Leave folder' });
    fireEvent.click(all[all.length - 1]);
    expect(await screen.findByText(/You left “Budget”\./)).toBeTruthy();
    await screen.findByRole('heading', { name: 'My files', level: 1 });
    expect(fake.folders.get(T)!.left).toEqual(['u1']);
    await waitFor(() => expect(nav().queryByRole('button', { name: 'Budget' })).toBeNull());
  });

  it('asks for another manager too when the last other one stopped being one a moment ago', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    await page('Budget');
    await chooseMenu('Leave folder');
    fake.sign(T, 'ben', [member('u1', 'manager'), member('ben')], 'role');
    const all = await screen.findAllByRole('button', { name: 'Leave folder' });
    fireEvent.click(all[all.length - 1]);
    expect(await screen.findByText('Choose somebody else who can manage this folder first. Then you can leave it.')).toBeTruthy();
    expect(fake.folders.get(T)!.left).toEqual([]);
  });

  it('deletes a folder and brings it back', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    await page('Budget');
    await chooseMenu('Delete folder');
    const all = await screen.findAllByRole('button', { name: 'Delete folder' });
    fireEvent.click(all[all.length - 1]);
    expect(await screen.findByText(/“Budget” was deleted\./)).toBeTruthy();
    fireEvent.click(await nav().findByRole('button', { name: 'Budget (deleted)' }));
    expect(await screen.findByText('This folder was deleted')).toBeTruthy();
    expect(screen.queryByText(/“Budget” was deleted\./)).toBeNull();
    await click('Restore folder');
    expect(await button('People')).toBeTruthy();
    expect(screen.queryByText(/“Budget” was deleted\./)).toBeNull();
    expect(fake.folders.get(T)!.deleted).toBe(false);
  });

  it('renames a folder for everybody', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    await page('Budget');
    await chooseMenu('Rename folder');
    const box = within(await screen.findByRole('dialog', { name: 'Rename Budget' })), name = box.getByLabelText('Name') as HTMLInputElement;
    expect(name.maxLength).toBe(255);
    fireEvent.change(name, { target: { value: 'Budget 2028' } });
    // What is wrong shows where the person looks, and the name stays to be tried again.
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/name') ? Response.json({ error: 'Too many requests' }, { status: 429 }) : fake.fetch(input, init));
    fireEvent.click(box.getByRole('button', { name: 'Rename' }));
    expect(await box.findByText('Too many requests')).toBeTruthy();
    expect(screen.getAllByText('Too many requests').length).toBe(1);
    vi.stubGlobal('fetch', fake.fetch);
    fireEvent.click(box.getByRole('button', { name: 'Rename' }));
    expect(await screen.findByRole('heading', { name: 'Budget 2028', level: 1 })).toBeTruthy();
    expect(fake.folders.get(T)!.name).toMatchObject({ sealed: seal('Budget 2028') });
  });

  it('closes a folder that somebody took this account out of', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    await page('Budget');
    fake.sign(T, 'ben', [member('ben', 'manager')]);
    await click('Refresh');
    expect(await screen.findByText(/You are no longer in “Budget”\./)).toBeTruthy();
    expect(await screen.findByRole('heading', { name: 'My files', level: 1 })).toBeTruthy();
    expect(nav().queryByRole('button', { name: 'Budget' })).toBeNull();
  });

  // Every file somebody chose is saved, or named on the page with what became of it.
  describe('files chosen as the folder closes', () => {
    const choose = (...names: string[]) => fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: names.map(n => new File([n], n)) } });
    const out = () => fake.sign(T, 'ben', [member('ben', 'manager')]);
    const rows = () => within(screen.getByRole('region', { name: 'Uploads' })).getAllByRole('listitem').map(li => [li.firstElementChild!.textContent, !!within(li).queryByRole('alert')]);
    const told = async (...names: string[]) => {
      const alert = (await screen.findByText(names.length === 1 ? `“${names[0]}” was not saved in “Budget”.` : `${names.length} files you chose were not saved in “Budget”.`)).closest('[role=alert]') as HTMLElement;
      if (names.length > 1) expect(within(alert).getAllByRole('listitem').map(li => li.textContent)).toEqual(names);
    };
    const quiet = () => expect(screen.queryByText(/not saved in|may not have been saved/)).toBeNull();
    let poll: () => void;
    const budget = async () => {
      fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
      const every: (() => void)[] = [];
      vi.spyOn(window, 'setInterval').mockImplementation(((f: () => void, ms: number) => { if (ms === 60_000) every.push(f); return 0; }) as never);
      poll = () => every.at(-1)!();
      return page('Budget');
    };
    const mine = () => screen.findByRole('heading', { name: 'My files', level: 1 });
    // held answers what matches only once it is let go.
    const held = (which: (url: string, method: string) => boolean) => {
      let go = () => {}, asked = false;
      const wait = new Promise<void>(r => { go = r; });
      vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => { if (which(String(i), o?.method ?? 'GET')) { asked = true; await wait; } return fake.fetch(i, o); });
      return { go, asked: () => waitFor(() => expect(asked).toBe(true)) };
    };
    afterEach(() => { vi.restoreAllMocks(); });

    it('names those that were refused, also once the page has left the folder', async () => {
      await budget();
      out();
      choose('plan.txt', 'notes.txt');
      await mine(); // the refusal has the list read again, without the minute
      await told('plan.txt', 'notes.txt');
      expect(screen.getByText(/You are no longer in “Budget”/)).toBeTruthy();
      fireEvent.click(within(screen.getByText(/2 files you chose/).closest('[role=alert]') as HTMLElement).getByRole('button', { name: 'Close' }));
      quiet();
    });

    it('names the one being sent and those behind it when the folder closes meanwhile', async () => {
      await budget();
      const start = held(url => url.endsWith('/uploads'));
      choose('plan.txt', 'notes.txt');
      await start.asked();
      out(); poll();
      await mine();
      start.go();
      await told('plan.txt', 'notes.txt');
    });

    it('names files chosen in a file dialog that was open as the folder closed', async () => {
      await budget();
      const input = screen.getByLabelText<HTMLInputElement>('Choose files to upload');
      vi.spyOn(input, 'click').mockImplementation(() => {});
      fireEvent.click(screen.getAllByRole('button', { name: 'Upload files' })[0]);
      out(); poll();
      await mine();
      expect(input.isConnected).toBe(false);
      fireEvent.change(input, { target: { files: [new File(['x'], 'plan.txt')] } });
      await told('plan.txt');
    });

    it('names files that waited for an answer about a name that is taken', async () => {
      await budget();
      choose('plan.txt');
      expect(await screen.findByText('1 file uploaded')).toBeTruthy();
      choose('plan.txt', 'notes.txt');
      await screen.findByRole('dialog', { name: 'plan.txt already exists' });
      out(); poll();
      await mine();
      await told('plan.txt', 'notes.txt');
      expect(screen.queryByRole('dialog')).toBeNull();
    });

    it('names files that this computer\'s clock stopped, with and without a row', async () => {
      await budget();
      fake.clock = 180_000;
      choose('plan.txt');
      await waitFor(() => expect(rows()).toEqual([['plan.txt', true]]));
      choose('notes.txt'); // the folder is unchecked now, so this one waits for the clock without a row
      await waitFor(() => expect(screen.getAllByRole<HTMLButtonElement>('button', { name: 'Try again' })[0].disabled).toBe(false));
      expect(rows()).toHaveLength(1);
      out(); poll();
      await mine();
      await waitFor(() => expect(screen.getByText('2 files you chose were not saved in “Budget”.')).toBeTruthy());
      expect(screen.getAllByText(/^(plan|notes)\.txt$/).map(e => e.textContent).sort()).toEqual(['notes.txt', 'plan.txt']);
    });

    it('says of a file whose last answer was lost that it may not be saved', async () => {
      await budget();
      const later = window.setTimeout;
      vi.spyOn(window, 'setTimeout').mockImplementation(((f: () => void, ms?: number) => later(f, [2_000, 4_000, 5_000, 8_000, 15_000].includes(ms ?? 0) ? 1 : ms)) as never);
      let lost = false;
      answering(u => (lost ||= u.endsWith('/complete')) && u.startsWith('/api/vault'), () => { throw new TypeError('Failed to fetch'); });
      choose('plan.txt');
      expect(await screen.findByText(MAYBE_SAVED)).toBeTruthy();
      out(); poll();
      await mine();
      expect(await screen.findByText('“plan.txt” may not have been saved in “Budget”. The connection was lost before that could be checked.')).toBeTruthy();
    });

    it('asks about each choice of files whose names are taken, and names all of them when the folder closes', async () => {
      await budget();
      choose('plan.txt', 'notes.txt');
      expect(await screen.findByText('2 files uploaded')).toBeTruthy();
      choose('plan.txt'); choose('notes.txt'); choose('plan.txt', 'notes.txt');
      fireEvent.click(within(await screen.findByRole('dialog', { name: 'plan.txt already exists' })).getByRole('button', { name: 'Cancel' }));
      await screen.findByRole('dialog', { name: 'notes.txt already exists' });
      out(); poll();
      await mine();
      await told('notes.txt', 'plan.txt', 'notes.txt');
      expect(screen.queryByRole('dialog')).toBeNull();
    });

    it('names what cannot be read of a dropped folder and uploads the rest', async () => {
      await budget();
      const file = (name: string, reads: boolean) => ({ isFile: true, name, file: (ok: (f: File) => void, fail: (e: Error) => void) => reads ? ok(new File([name], name)) : fail(new Error('NotReadableError')) });
      const batches = [[file('a.txt', true), file('b.txt', false), file('c.txt', true)], []];
      const dir = { isFile: false, name: 'papers', createReader: () => ({ readEntries: (ok: (e: unknown[]) => void) => ok(batches.shift()!) }) };
      fireEvent.drop(document.querySelector('.drive-files-panel')!, { dataTransfer: { types: ['Files'], items: [{ kind: 'file', webkitGetAsEntry: () => dir, getAsFile: () => null }] } });
      expect(await screen.findByText('“papers/b.txt” was not saved in “Budget”.')).toBeTruthy();
      expect(await screen.findByText('2 files uploaded')).toBeTruthy();
      expect(rows()).toEqual([['a.txt', false], ['c.txt', false]]);
    });

    it('says when only a part of a dropped folder could be listed, and uploads that part', async () => {
      await budget();
      const a = { isFile: true, name: 'a.txt', file: (ok: (f: File) => void) => ok(new File(['a'], 'a.txt')) };
      let read = 0;
      const dir = { isFile: false, name: 'papers', createReader: () => ({ readEntries: (ok: (e: unknown[]) => void, fail: (e: Error) => void) => read++ ? fail(new Error('NotReadableError')) : ok([a]) }) };
      fireEvent.drop(document.querySelector('.drive-files-panel')!, { dataTransfer: { types: ['Files'], items: [{ kind: 'file', webkitGetAsEntry: () => dir, getAsFile: () => null }] } });
      expect((await screen.findByText(/could not be read completely/)).textContent).toBe('The folder “papers” could not be read completely. Files missing from it were not saved in “Budget”.');
      expect(await screen.findByText('1 file uploaded')).toBeTruthy();
      expect(rows()).toEqual([['a.txt', false]]);
    });

    it('counts folders inside the dropped one without saying they were chosen', async () => {
      await budget();
      const a = { isFile: true, name: 'a.txt', file: (ok: (f: File) => void) => ok(new File(['a'], 'a.txt')) };
      const cut = (name: string) => ({ isFile: false, name, createReader: () => ({ readEntries: (_: unknown, fail: (e: Error) => void) => fail(new Error('NotReadableError')) }) });
      const batches = [[a, cut('one'), cut('two')], []];
      const dir = { isFile: false, name: 'papers', createReader: () => ({ readEntries: (ok: (e: unknown[]) => void) => ok(batches.shift()!) }) };
      fireEvent.drop(document.querySelector('.drive-files-panel')!, { dataTransfer: { types: ['Files'], items: [{ kind: 'file', webkitGetAsEntry: () => dir, getAsFile: () => null }] } });
      expect((await screen.findByText(/could not be read completely/)).textContent).toBe('2 folders could not be read completely. Files missing from them were not saved in “Budget”.');
      expect(await screen.findByText('1 file uploaded')).toBeTruthy();
    });

    it('says nothing of files that were saved or left out', async () => {
      await budget();
      choose('plan.txt');
      expect(await screen.findByText('1 file uploaded')).toBeTruthy();
      choose('plan.txt');
      fireEvent.click(within(await screen.findByRole('dialog', { name: 'plan.txt already exists' })).getByRole('button', { name: 'Cancel' }));
      await waitFor(() => expect(screen.getAllByRole<HTMLButtonElement>('button', { name: 'Upload files' })[0].disabled).toBe(false));
      out(); poll();
      await mine();
      quiet();
    });

    it('keeps no name in a browser that was wiped', async () => {
      const s = await budget();
      s.useKeyring({} as never); // only a hosted server wipes
      choose('plan.txt');
      expect(await screen.findByText('1 file uploaded')).toBeTruthy();
      vi.stubGlobal('fetch', async (i: RequestInfo | URL, o?: RequestInit) => String(i).startsWith('/api/vault') ? Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }) : fake.fetch(i, o));
      choose('secret.txt', 'notes.txt');
      expect(await screen.findByText('2 files you chose were not saved.')).toBeTruthy();
      expect(document.body.textContent).not.toMatch(/secret|notes\.txt|plan\.txt/);
      // Nor in a new frame for the same account, for an upload that ends only then.
      cleanup();
      render(<UnsavedFiles user="u1" />);
      act(() => addUnsaved('u1', 'Budget', 'late.txt'));
      expect(screen.getByRole('alert').textContent).toBe('1 file you chose was not saved.Close');
    });

    for (const status of [401, 403, 404, 500, 503, 0]) for (const [where, which] of [['start', (u: string) => u.endsWith('/uploads')], ['part', (u: string) => u.startsWith('/api/vault-uploads/')], ['check', (u: string) => u.includes('/feed')]] as const)
      it(`names each file after ${status || 'no answer'} at the ${where}`, async () => {
        await budget();
        // The waits before another try are short here.
        const later = window.setTimeout;
        vi.spyOn(window, 'setTimeout').mockImplementation(((f: () => void, ms?: number) => later(f, [2_000, 4_000, 5_000, 8_000, 15_000].includes(ms ?? 0) ? 1 : ms)) as never);
        answering(which, () => { if (!status) throw new TypeError('Failed to fetch'); return Response.json({ error: 'refused' }, { status }); });
        choose('plan.txt', 'notes.txt');
        await waitFor(() => expect(rows()).toEqual([['plan.txt', true], ['notes.txt', true]]));
        // Refused before there was a row, as when the last check failed too: named all the same.
        if (where !== 'check') return;
        choose('late.txt', 'later.txt');
        await waitFor(() => expect(rows().slice(2)).toEqual([['late.txt', true], ['later.txt', true]]));
      });
  });

  it('notices within a minute, while the folder is open, that it is out or that somebody is gone', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('cleo'), member('u1')]);
    const every: (() => void)[] = [];
    vi.spyOn(window, 'setInterval').mockImplementation(((f: () => void, ms: number) => { if (ms === 60_000) every.push(f); return 0; }) as never);
    try {
      await page('Budget');
      fake.folders.get(T)!.left.push('cleo');
      every.at(-1)!();
      expect(await screen.findByText('Cleo is gone. Changes wait until a manager opens this folder.')).toBeTruthy();
      fake.sign(T, 'ben', [member('ben', 'manager')]);
      every.at(-1)!();
      expect(await screen.findByText(/You are no longer in “Budget”\./)).toBeTruthy();
      expect(await screen.findByRole('heading', { name: 'My files', level: 1 })).toBeTruthy();
    } finally { vi.restoreAllMocks(); }
  });

  it('asks a manager after a restore who is in the folder, and opens it for changes only then', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    fake.feedFenced.add(T);
    const s = await page('Budget');
    const box = within(await screen.findByRole('region', { name: 'This folder was restored from a backup' }));
    expect(box.getByText('People who left or were removed since then may be in it again. Check who is in it. Until then nobody can add or change files.')).toBeTruthy();
    expect(box.getAllByRole('listitem').map(li => li.querySelector('.item-title')!.textContent)).toEqual(['Ann (you)', 'Ben', 'Cleo']);
    expect(box.getByText(`cleo@acme.example · key ${fp.cleo.toUpperCase().slice(0, 4)} ${fp.cleo.toUpperCase().slice(4, 8)}`)).toBeTruthy();
    expect(box.getAllByRole('listitem').map(li => li.querySelector('.item-meta:not(:first-of-type)') && li.textContent)).toEqual([
      expect.stringContaining('Can manage people'), expect.stringContaining('Can manage people'), expect.stringContaining('Can add and change files')]);
    // Nothing but taking people out, before somebody said who is in it.
    await click('People');
    const people = within(await screen.findByRole('dialog', { name: 'People in Budget' }));
    expect(people.getByText('This folder was restored from a backup. Until you have confirmed who is in it, you can only remove people.')).toBeTruthy();
    expect([people.queryByLabelText('Find a person'), people.queryByRole('button', { name: 'Let Cleo manage people' }), people.queryByRole('button', { name: 'Stop Ben managing people' }), !!people.queryByRole('button', { name: 'Remove Cleo from folder' })]).toEqual([null, null, null, true]);
    fireEvent.click(people.getByRole('button', { name: 'Done' }));
    await click('Folder');
    expect((await screen.findByRole('menuitem', { name: 'Rename folder' })).getAttribute('aria-disabled')).toBe('true');
    fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' });
    const change = () => [screen.queryAllByRole('button', { name: 'Upload files' }), screen.queryAllByRole('button', { name: 'New' })].map(b => b.length > 0);
    expect(change()).toEqual([false, false]);
    fireEvent.click(box.getByRole('button', { name: 'Remove Cleo from folder' }));
    await click('Remove');
    await waitFor(() => expect(box.queryByText('Cleo')).toBeNull());
    expect([who(), fake.feedFenced.has(T)]).toEqual([['ben:manager', 'u1:manager'], true]);
    // Somebody else changed the people meanwhile: the list on the screen is not theirs any more.
    fake.sign(T, 'ben', [member('ben', 'manager'), member('u1', 'manager'), member('cleo')]);
    fireEvent.click(await box.findByRole('button', { name: 'These people are right' }));
    expect(await box.findByText('The people in this folder have changed. Check the list again.')).toBeTruthy();
    expect(await box.findByText('Cleo')).toBeTruthy();
    expect(fake.feedFenced.has(T)).toBe(true);
    fireEvent.click(box.getByRole('button', { name: 'These people are right' }));
    expect(await screen.findByText('Files can be added and changed again.')).toBeTruthy();
    expect([screen.queryByRole('button', { name: 'These people are right' }), s.unconfirmed(), fake.feedFenced.has(T)]).toEqual([null, '', false]);
    expect(change()).toEqual([true, true]);
  });

  it('takes who left out by itself after a restore, and lets nobody call a list right that still has them', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager'), member('cleo')]);
    fake.feedFenced.add(T); fake.folders.get(T)!.left.push('cleo');
    let go = () => {};
    const held = new Promise<void>(r => { go = r; }), inner = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).endsWith(`/${T}/records`)) await held;
      return inner(input, init);
    });
    await page('Budget');
    const right = () => screen.getByRole('button', { name: 'These people are right' }) as HTMLButtonElement;
    await waitFor(() => expect(right().disabled).toBe(true));
    expect([screen.queryByRole('button', { name: 'Remove Cleo from folder' }), !!screen.queryByRole('button', { name: 'Remove Ben from folder' })]).toEqual([null, true]);
    go();
    await waitFor(() => expect(right().disabled).toBe(false));
    expect(who()).toEqual(['ben:manager', 'u1:manager']);
    expect(await screen.findByText(/^Removed: Cleo\./)).toBeTruthy();
    expect(document.body.textContent).not.toContain('Changes go on');
    expect(fake.feedFenced.has(T)).toBe(true); // still the manager's word
  });

  it('offers nothing in the trash after a restore, until the people are confirmed', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager')]);
    const s = await opened(await ready()), item = crypto.randomUUID();
    await s.change({ Action: 'create', Kind: 'folder', Item: item, Parent: '', Name: 'Old' });
    await s.change({ Action: 'trash', Kind: 'folder', Item: item });
    await pageWith(s, () => { fake.feedFenced.add(T); });
    await screen.findByRole('button', { name: 'These people are right' });
    await click('Trash');
    await screen.findByText('Old');
    const offered = () => ['Restore', 'Delete permanently'].map(name => screen.queryAllByRole('button', { name }).length);
    expect(offered()).toEqual([0, 0]);
    await click('These people are right');
    await screen.findByText('Files can be added and changed again.');
    if (!screen.queryByText('Old')) await click('Trash');
    await waitFor(() => expect(offered()).toEqual([1, 1]));
  });

  it('shows the others after a restore what changes wait for, until a manager has checked', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    fake.feedFenced.add(T);
    await page('Budget');
    const waits = 'This folder was restored from a backup. You can read it; changes wait until somebody who manages it has checked who is in it.';
    expect(screen.getByText(waits)).toBeTruthy();
    expect([screen.queryByRole('button', { name: 'Upload files' }), screen.queryByRole('button', { name: 'These people are right' })]).toEqual([null, null]);
    fake.feedFenced.delete(T); // Ben did
    await click('Refresh');
    await waitFor(() => expect(screen.queryByText(waits)).toBeNull());
    expect(screen.getAllByRole('button', { name: 'Upload files' }).length).toBeGreaterThan(0);
  });

  it('promises nothing after a restore where nobody can manage the folder any more', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    fake.gone = ['ben']; fake.feedFenced.add(T);
    await page('Budget');
    expect(await screen.findByText('No one can manage this folder any more.')).toBeTruthy();
    expect(document.body.textContent).not.toContain('changes wait until');
  });

  it('says why a restored folder stays closed when nobody can confirm it', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    fake.gone = ['ben'];
    const s = await opened(await ready());
    s.close();
    await pageWith(s, () => { fake.outcomes = [{ code: 'rolled_back' }]; });
    expect(await screen.findByText(/^This folder was restored from a backup that is missing its newest changes\./)).toBeTruthy();
  });

  it('does not say that nobody can confirm it while somebody can', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    const s = await opened(await ready());
    s.close();
    await pageWith(s, () => { fake.outcomes = [{ code: 'rolled_back' }]; });
    expect(await screen.findByRole('heading', { name: 'These files are older than before' })).toBeTruthy();
    expect(screen.queryByText(/nobody can any more/)).toBeNull();
  });

  it('calls a folder a folder when it can\'t be checked', async () => {
    fake.addFolder(T, 'Budget', [member('ben', 'manager'), member('u1')]);
    await pageWith(await ready(), () => { fake.outcomes = [{ code: 'seen_refused' }]; });
    expect(await screen.findByRole('heading', { name: 'Can\'t check this folder' })).toBeTruthy();
    expect(document.querySelector('.drive-page')!.textContent).not.toMatch(/workspace/i);
  });

  for (const by of ['Refresh', 'People']) it(`takes every name off the screen when this device was wiped, noticed by ${by}`, async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    fake.addFolder('b1111111-1111-4111-8111-111111111111', 'Salaries', [member('u1', 'manager')]);
    const s = await page('Budget');
    expect(await nav().findByRole('button', { name: 'Salaries' })).toBeTruthy();
    const inner = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault') || String(input).startsWith('/api/drive/people-folders') ? Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }) : inner(input, init));
    s.useKeyring({} as never); // only a hosted server wipes
    await click(by);
    if (by === 'People') await click('Stop Ben managing people');
    await waitFor(() => expect(document.body.textContent).not.toMatch(/Budget|Salaries/));
    expect(await screen.findByText(/This browser was removed from your account/)).toBeTruthy();
  });

  const wipe = (s: VaultSession) => {
    const inner = fake.fetch;
    s.useKeyring({} as never); // only a hosted server wipes
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault') || String(input).startsWith('/api/drive/people-folders') ? Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }) : inner(input, init));
  };
  const nothingLeft = () => waitFor(() => expect(document.body.textContent).not.toMatch(/Budget|Salaries|Ben|Cleo|Older/));
  const REMOVED = /This browser was removed from your account/;
  for (const [by, go] of [
    ['a search for people', async () => { await click('New shared folder'); await screen.findByRole('checkbox', { name: 'Add Ben' }); wipe(current); fireEvent.change(screen.getByLabelText('Find a person'), { target: { value: 'cleo' } }); }],
    ['making a folder', async () => { await click('New shared folder'); fireEvent.click(await screen.findByRole('checkbox', { name: 'Add Ben' })); fireEvent.change(screen.getByLabelText('Folder name'), { target: { value: 'Older' } }); wipe(current); await click('Create'); }],
    ['the list of folders', async () => { await chooseMenu('Leave folder'); const all = await screen.findAllByRole('button', { name: 'Leave folder' }); fireEvent.click(all[all.length - 1]); await screen.findByText(/You left “Budget”/); wipe(current); fireEvent.click(await nav().findByRole('button', { name: 'Salaries' })); }],
  ] as [string, () => Promise<void>][]) it(`takes every name off the screen when this device was wiped, noticed by ${by}`, async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    fake.addFolder('b1111111-1111-4111-8111-111111111111', 'Salaries', [member('u1', 'manager')]);
    await page('Budget');
    await nav().findByRole('button', { name: 'Salaries' });
    await go();
    await nothingLeft();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect((await screen.findAllByText(REMOVED)).length).toBe(1);
  });

  it('takes every name off the screen when this device was wiped, noticed by a deleted folder', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    fake.addFolder('b1111111-1111-4111-8111-111111111111', 'Salaries', [member('u1', 'manager')]);
    fake.folders.get(T)!.deleted = true;
    const s = await ready();
    current = s;
    const mine = await s.createWorkspaceVault('mine');
    s.close();
    fake.workspaces = [{ id: 'mine', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 30, keep_versions: 0, editors_share: false, items: 0, vault: mine }];
    render(<Page />);
    await screen.findByText('No files here yet');
    // This browser holds no history of it, and the server gives none of a deleted folder.
    fireEvent.click(await nav().findByRole('button', { name: 'Shared folder (deleted)' }));
    await nav().findByRole('button', { name: 'Salaries' });
    await screen.findByText('This folder was deleted');
    wipe(s);
    await click('Restore folder');
    await nothingLeft();
    expect((await screen.findAllByText(REMOVED)).length).toBe(1);
  });

  it('asks for a file again that a closed page did not finish', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben', 'manager')]);
    const s = await opened(await ready());
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) return Response.json({ error: 'gone' }, { status: 500 });
      return fake.fetch(input, init);
    });
    await s.upload(T, '', new File(['report'], 'report.pdf'), 'report.pdf', () => {}).catch(() => {});
    vi.stubGlobal('fetch', fake.fetch);
    await pageWith(s);
    expect(await screen.findByText('Please choose report.pdf again. Its upload to Budget did not finish.')).toBeTruthy();
    await click('Choose report.pdf again');
    fireEvent.change(screen.getByLabelText('Choose the file again'), { target: { files: [new File(['report'], 'report.pdf')] } });
    expect(await screen.findByText('1 file uploaded')).toBeTruthy();
    expect(screen.queryByText(/Please choose/)).toBeNull();
    expect(s.list('').map(i => i.name)).toEqual(['report.pdf']);
  });
  async function pageWith(s: VaultSession, before = () => {}) {
    const mine = await s.createWorkspaceVault('mine');
    s.close();
    fake.workspaces = [{ id: 'mine', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 30, keep_versions: 0, editors_share: false, items: 0, vault: mine }];
    render(<Page />);
    const at = await nav().findByRole('button', { name: 'Budget' });
    await screen.findByText('No files here yet');
    before();
    fireEvent.click(at);
  }

  it('lists the folders in the sidebar, starts a new one from anywhere, and forgets them at sign-out', async () => {
    fake.addFolder(T, 'Budget', [member('u1', 'manager'), member('ben')]);
    const s = await ready(), mine = await s.createWorkspaceVault('mine');
    s.close();
    fake.workspaces = [{ id: 'mine', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 30, keep_versions: 0, editors_share: false, items: 0, vault: mine }];
    let signedIn = 'u1';
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/auth/me') return Response.json({ authenticated: true, user: { id: signedIn, username: signedIn, display_name: signedIn, role: 'member' } });
      if (url === '/api/auth/logout') { signedIn = 'u2'; return Response.json({}); }
      if (url.startsWith('/api/settings')) return Response.json({ e2e_only: true });
      if (url.startsWith('/api/suite/')) return Response.json({ apps: [] });
      return signedIn === 'u1' ? fake.fetch(input as string, init) : new Promise<Response>(() => {});
    }));
    render(<App />);
    fireEvent.click((await screen.findAllByRole('button', { name: 'Budget' }))[0]);
    expect(await screen.findByRole('heading', { name: 'Budget', level: 1 })).toBeTruthy();
    expect(screen.getAllByText('Shared folders').length).toBeGreaterThan(0);
    // What one can take home includes them.
    fireEvent.click(await screen.findByRole('button', { name: 'Download all my files' }));
    expect(await screen.findByRole('checkbox', { name: 'Budget' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    // The button works from another page too: the drive opens with the dialog on it.
    fireEvent.click(screen.getAllByRole('button', { name: 'Shared with me' })[0]);
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'Budget', level: 1 })).toBeNull());
    fireEvent.click(screen.getAllByRole('button', { name: 'New shared folder' })[0]);
    expect(await screen.findByRole('dialog', { name: 'New shared folder' })).toBeTruthy();
    await click('Cancel');
    fireEvent.click(screen.getAllByRole('button', { name: 'Sign out' })[0]);
    // The next person here sees nothing of it, not even until their own list arrives.
    await click('Sign in as Ben');
    await screen.findAllByRole('button', { name: 'Sign out' });
    expect(document.body.textContent).not.toContain('Budget');
    history.replaceState(null, '', '/');
  });
});
