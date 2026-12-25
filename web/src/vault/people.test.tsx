import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { useState } from 'react';
import { FakeVault, installLocks, seal } from './fake.test-support';
import { FOLDER_LIMIT, KEY_CHANGE, KeyChange, Unconfirmed, fingerprint, lockVaultSession, otherKey, resetVaultSession, vaultSession } from './client';
import type { Kept, VaultSession } from './client';
import { toBase64 } from './bridge';
import type { SharedFolders } from '../pages/Drive';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
vi.mock('../pages/Login', () => ({
  Login: ({ onSuccess }: { onSuccess: () => void }) => <button onClick={onSuccess}>Sign in as Ben</button>,
}));
const { Drive } = await import('../pages/Drive');
const { App } = await import('../App');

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
const opened = async (s: VaultSession, id = T) => { await s.open(id); await s.loadTree(); return s; };
const posts = (part: string, method = 'POST') => fake.requests.filter(r => r.method === method && r.url.includes(part));
const bodyOf = (r: { body: Uint8Array }) => JSON.parse(new TextDecoder().decode(r.body));
const who = (id = T) => fake.inFolder(id).map(m => `${m.user}:${m.role}`).sort();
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
    // Signed out meanwhile: that says nothing about the name.
    const [again] = await s.peopleFolders();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/api/vaults/') ? Response.json({ error: 'Sign in' }, { status: 401 }) : fake.fetch(input, init));
    await expect(s.folderName({ ...again, id: 'c1111111-1111-4111-8111-111111111111' })).rejects.toThrow();
    vi.stubGlobal('fetch', fake.fetch);
    // No name to trust: the folder is shown without one.
    fake.records.set(T, []);
    expect(await s.folderName((await s.peopleFolders())[0] ?? f)).toBe('');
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
    await s.letIn(invite('ben', 'Ben'));
    expect(fake.replays.length).toBe(1);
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

async function page(folder?: string) {
  const s = await ready(), mine = await s.createWorkspaceVault('mine');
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

  it('shows who is missing when somebody could not be added, and adds them later', async () => {
    await page();
    await click('New shared folder');
    const box = within(await screen.findByRole('dialog', { name: 'New shared folder' }));
    fireEvent.change(box.getByLabelText('Folder name'), { target: { value: 'Budget' } });
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Ben' }));
    fireEvent.click(await box.findByRole('checkbox', { name: 'Add Cleo' }));
    fake.keys.set('cleo', keyOf('mallory')); // between the click and the signature
    fireEvent.click(box.getByRole('button', { name: 'Create' }));
    expect(await screen.findByText('Not in this folder yet: Cleo.')).toBeTruthy();
    const [id] = [...fake.folders.keys()];
    expect(who(id)).toEqual(['ben:manager', 'u1:manager']);
    fake.keys.set('cleo', keyOf('cleo'));
    await click('Add people');
    fireEvent.click(await button('Add Cleo'));
    await waitFor(() => expect(who(id)).toEqual(['ben:manager', 'cleo:manager', 'u1:manager']));
    await waitFor(() => expect(screen.queryByText('Not in this folder yet: Cleo.')).toBeNull());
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
    expect(screen.queryByText(/^Removed:|There is a new key/)).toBeNull();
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
    fireEvent.change(await screen.findByLabelText('Name'), { target: { value: 'Budget 2028' } });
    await click('Rename');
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
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault') || String(input).startsWith('/api/drive/people') ? Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }) : inner(input, init));
    s.useKeyring({} as never); // only a hosted server wipes
    await click(by);
    if (by === 'People') await click('Stop Ben managing people');
    await waitFor(() => expect(document.body.textContent).not.toMatch(/Budget|Salaries/));
    expect(await screen.findByText(/This browser was removed from your account/)).toBeTruthy();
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
