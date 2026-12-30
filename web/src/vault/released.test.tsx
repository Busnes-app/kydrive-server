import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { FakeFolder, FakeVault, installLocks } from './fake.test-support';
import { MembersAhead, VaultSession, fingerprint, resetVaultSession, vaultSession } from './client';
import type { History, Histories } from './history';
import type { Workspace } from '../pages/drive/client';
import { listText, pageStore, plan, save } from './export';
import type { Options, Sink } from './export';
import { RELEASE_ENDED, ReleasedReader, releaseOf } from './released';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive } = await import('./EncryptedDrive');
const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const PASSPHRASE = 'correct horse battery staple', UNTIL = Date.UTC(2026, 11, 31, 12);
const AHEAD = /members changed after the backup/;

// kept is this browser's histories, which jsdom has no IndexedDB for.
let kept: Map<string, History<unknown, unknown>>, puts: number;
const histories: Histories = { get: async (_, v) => kept.get(v), put: async (_, v, h) => { puts++; kept.set(v, h as History<unknown, unknown>); }, forget: async () => {}, drop: async () => {}, allow: async () => {} };

beforeEach(async () => {
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  kept = new Map(); puts = 0;
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch); installLocks();
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); Reflect.deleteProperty(window, 'showDirectoryPicker'); });

const linked = (s: VaultSession) => s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));

// closed is a workspace with a.txt and Trip/b.txt whose witness knows a later member change than the
// restored server has. c.txt was added after the backup, and the witness knows that too.
async function closed(s = new VaultSession('u1', config, fake.bridge, location.origin, histories)) {
  await linked(s);
  await s.createKey(PASSPHRASE);
  s.recoverySaved();
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault); await s.loadTree();
  const trip = crypto.randomUUID();
  await s.upload(vault, '', new File(['content of a.txt'], 'a.txt'), 'a.txt', () => {});
  await s.change({ Action: 'create', Kind: 'folder', Item: trip, Parent: '', Name: 'Trip' }, vault);
  await s.upload(vault, trip, new File(['content of b.txt'], 'b.txt'), 'b.txt', () => {});
  await s.upload(vault, '', new File(['content of c.txt'], 'c.txt'), 'c.txt', () => {});
  fake.feed.get(vault)!.pop();
  fake.checkpoints.get('log-' + vault)!.head.sequence++;
  fake.restored.add(vault); fake.feedFenced.add(vault); fake.hosted = true;
  return { s, vault };
}
const release = (vault: string, user = 'u1') => fake.releases.set(vault, { until_ms: UNTIL, user });
const browser = () => JSON.stringify(Object.entries(localStorage).sort());
const place = (vault: string) => [{ workspace: 'w1', vault, name: 'My files' }];
const never = { stopped: () => false, waiting: () => {}, wait: async () => {} };
const options = (over: Partial<Options> = {}): Options => ({ each: true, done: {}, keep: async () => {}, stopped: () => false, on: () => {}, wait: async () => {}, ...over });
// into collects what was saved whole, by path.
const into = () => {
  const files: Record<string, string> = {};
  const sink: Sink = {
    folder: async () => {}, end: async () => {},
    file: async (f, read, saved) => { const parts: number[] = []; await read(async p => { parts.push(...p); }); files[f.path.join('/')] = new TextDecoder().decode(new Uint8Array(parts)); saved(f, f.path); },
  };
  return { files, sink };
};

describe('a released workspace', () => {
  it('is saved in its older state, asks with GET only, and leaves nothing in this browser', async () => {
    const { s, vault } = await closed();
    await expect(s.open(vault)).rejects.toThrow(MembersAhead);
    release(vault);
    const before = browser(), history = JSON.stringify([...kept]), written = puts, from = fake.requests.length;
    const reader = new ReleasedReader(s, vault, 'workspace'), { files, sink } = into();
    const p = await plan(reader, place(vault), Infinity, never);
    expect(p.closed).toEqual([]);
    const r = await save(reader, p, sink, options());
    expect(r).toMatchObject({ saved: 2, total: 2, problems: [], closed: [], stopped: '' });
    expect(files).toEqual({ 'My files/a.txt': 'content of a.txt', 'My files/Trip/b.txt': 'content of b.txt' });
    reader.close();
    expect(fake.requests.slice(from).filter(q => q.method !== 'GET')).toEqual([]);
    expect(fake.requests.slice(from).filter(q => /\/files\//.test(q.url) && !q.url.includes('/release/'))).toEqual([]);
    expect(browser()).toBe(before);
    expect(JSON.stringify([...kept])).toBe(history);
    expect(puts).toBe(written);
    expect(() => reader.list('')).toThrow('Open the released workspace first');
    // The ordinary way in refuses as before.
    await expect(s.open(vault)).rejects.toThrow(MembersAhead);
  });

  it('never gives the witness of the record a receipt it lacks', async () => {
    const { s, vault } = await closed(new VaultSession('u1', { ...config, seen_witness_key: 'd2l0bmVzcw==' } as typeof config, fake.bridge, location.origin, histories));
    release(vault);
    fake.seenHead += 2;
    const from = fake.requests.length;
    await new ReleasedReader(s, vault, 'workspace').open(vault);
    expect(fake.requests.slice(from).some(q => q.url.startsWith('/api/vault-seen-witness/'))).toBe(true);
    expect(fake.requests.slice(from).filter(q => q.method !== 'GET')).toEqual([]);
  });

  it('opens only with a release for this account, asked for each time before anything is read', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace');
    expect(await releaseOf(s, vault)).toBeNull();
    for (const user of ['', 'u2']) {
      if (user) release(vault, user);
      const from = fake.requests.length;
      await expect(reader.open(vault)).rejects.toThrow(RELEASE_ENDED);
      expect(fake.requests.slice(from).map(q => q.url)).toEqual([`/api/vaults/${vault}/release`]);
    }
    release(vault);
    await expect(reader.open('another')).rejects.toThrow('not the released workspace');
    await reader.open(vault);
    fake.releases.clear();
    await expect(reader.open(vault)).rejects.toThrow(RELEASE_ENDED);
    expect(() => reader.list('')).toThrow('Open the released workspace first');
  });

  it('is refused when its members or its first key are others than this browser knows', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace');
    release(vault);
    const real = kept.get(vault)!, first = real.records[0] as object;
    kept.set(vault, { ...real, records: [{ ...first, signer: 'someone' }] });
    await expect(reader.open(vault)).rejects.toThrow('not an earlier one');
    kept.set(vault, real);
    const key = 'kydrive-vault-pins:u1', pins = localStorage.getItem(key)!, other = JSON.parse(pins) as { vaults: Record<string, { fingerprint: string }> };
    other.vaults[vault].fingerprint = 'another';
    localStorage.setItem(key, JSON.stringify(other));
    await expect(reader.open(vault)).rejects.toThrow('does not start from the key this browser saw first');
    localStorage.setItem(key, pins);
    await reader.open(vault);
  });

  it('is refused when the witness is behind what the server gives', async () => {
    const { s, vault } = await closed();
    release(vault);
    fake.checkpoints.get('feed-' + vault)!.head.sequence = 2;
    await expect(new ReleasedReader(s, vault, 'workspace').open(vault)).rejects.toThrow('The witness does not know this state');
  });

  it('that ends in the middle of a file saves no part of it, and names every file that is missing', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace'), { files, sink } = into();
    release(vault);
    const p = await plan(reader, place(vault), Infinity, never), done = {};
    fake.cut = p.files[0].item.id;
    const first = p.files[0].shown, second = p.files[1].shown;
    const r = await save(reader, p, sink, options({ done }));
    expect(files).toEqual({});
    expect(r.saved).toBe(0);
    expect(r.closed).toEqual([{ path: 'My files', reason: RELEASE_ENDED }]);
    expect(r.problems.map(x => x.path).sort()).toEqual([first, second].sort());
    expect(listText(r, 'KyDrive')).toContain(`${second}: It was not reached.`);
    // A new release goes on with what is missing.
    fake.cut = ''; release(vault);
    expect(await save(reader, p, sink, options({ done }))).toMatchObject({ saved: 2, problems: [], closed: [] });
  });

  it('that ends between two files keeps the first and goes on with the second', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace'), { files, sink } = into();
    release(vault);
    const p = await plan(reader, place(vault), Infinity, never), done = {}, file = sink.file;
    const r = await save(reader, p, { ...sink, file: async (...a) => { await file(...a); fake.releases.clear(); } }, options({ done }));
    expect(r).toMatchObject({ saved: 1, closed: [{ reason: RELEASE_ENDED }], problems: [{ path: p.files[1].shown, reason: 'It was not reached.' }] });
    release(vault);
    expect(await save(reader, p, sink, options({ done }))).toMatchObject({ saved: 1, earlier: 1, problems: [] });
    expect(Object.keys(files)).toHaveLength(2);
  });

  it('waits while the release is paused, and goes on', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace'), { sink } = into(), server = fake.fetch;
    release(vault);
    const p = await plan(reader, place(vault), Infinity, never);
    let paused = 2;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/release/files/') && paused-- > 0 ? Response.json({ error: 'Try again', code: 'release_paused' }, { status: 503 }) : server(input, init));
    expect(await save(reader, p, sink, options())).toMatchObject({ saved: 2, problems: [], closed: [], stopped: '' });
  });

  it('stays closed when the page closed it while it opened', async () => {
    const { s, vault } = await closed();
    release(vault);
    const reader = new ReleasedReader(s, vault, 'workspace'), answer = fake.fetch;
    for (const at of [/\/release$/, /\/feed/]) {
      let once = true;
      vi.stubGlobal('fetch', async (...a: Parameters<typeof answer>) => { const r = await answer(...a); if (once && at.test(String(a[0]))) { once = false; reader.close(); } return r; });
      await expect(reader.open(vault)).rejects.toThrow(/closed/);
      expect(once).toBe(false);
      expect(() => reader.list('')).toThrow('Open the released workspace first');
    }
    vi.stubGlobal('fetch', answer);
    await reader.open(vault);
    expect(reader.all()).toHaveLength(3);
  });

  it('takes no confirmation that an ordinary workspace takes', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace');
    await expect(reader.acknowledge()).rejects.toThrow('takes no confirmation');
    await expect(reader.recheck()).rejects.toThrow('takes no confirmation');
    expect(() => reader.acceptKey()).toThrow('takes no confirmation');
  });

  it('lists each of two files with one path, when neither was reached', async () => {
    const { s, vault } = await closed(), reader = new ReleasedReader(s, vault, 'workspace'), { sink } = into();
    release(vault);
    const p = await plan(reader, place(vault), Infinity, never);
    for (const f of p.files) f.shown = 'My files/same';
    fake.cut = p.files[0].item.id;
    expect((await save(reader, p, sink, options())).problems).toHaveLength(2);
    // Nor is one listed twice when both failed.
    fake.cut = ''; release(vault);
    const server = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/release/files/') ? Response.json({ error: 'Vault unavailable', code: 'content_missing' }, { status: 503 }) : server(input, init));
    expect((await save(reader, p, sink, options())).problems).toHaveLength(2);
  });

  it('keeps the record of what was saved on the page only', async () => {
    const store = pageStore();
    await store.put({ 'v:f': { latest: 1, path: ['a'] } });
    expect(await store.get()).toEqual({ 'v:f': { latest: 1, path: ['a'] } });
    expect(await pageStore().get()).toEqual({});
  });
});

describe('the page of a closed workspace', () => {
  const ws = (vault: string): Workspace => ({ id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, vault });
  const button = () => screen.queryByRole('button', { name: 'Save the files…' });
  async function page(who = '') {
    const s = await vaultSession('u1', config), { vault } = await closed(s);
    if (who) release(vault, who);
    render(<EncryptedDrive workspace={ws(vault)} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await screen.findByText(AHEAD)).toBeTruthy();
    return { s, vault };
  }

  it('shows the refusal alone when nothing is released', async () => {
    const { vault } = await page();
    await waitFor(() => expect(fake.requests.at(-1)!.url).toBe(`/api/vaults/${vault}/release`));
    expect(screen.queryByRole('heading', { name: /save/ })).toBeNull();
  });

  it('asks for no release when the workspace is refused for another reason', async () => {
    const s = await vaultSession('u1', config), { vault } = await closed(s);
    release(vault);
    fake.checkpoints.get('log-' + vault)!.head.sequence--;
    fake.restored.clear(); fake.feedFenced.clear();
    fake.outcomes.push({ code: 'forked' });
    render(<EncryptedDrive workspace={ws(vault)} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    await waitFor(() => expect(fake.outcomes).toEqual([]));
    await new Promise(r => setTimeout(r, 50));
    expect(fake.requests.filter(q => q.url.endsWith('/release'))).toEqual([]);
    expect(button()).toBeNull();
    expect(screen.queryByText('a.txt')).toBeNull();
  });

  it('tells another manager that somebody can read it, and offers them nothing', async () => {
    await page('u2');
    expect(await screen.findByRole('heading', { name: 'Another manager can save these files' })).toBeTruthy();
    expect(button()).toBeNull();
  });

  it('opens the older copy only after the warning was confirmed, and stays closed afterwards', async () => {
    const root = new FakeFolder(); Object.assign(window, { showDirectoryPicker: async () => root.handle });
    await page('u1');
    const before = browser(), from = fake.requests.length;
    fireEvent.click(await screen.findByRole('button', { name: 'Save the files…' }));
    const dialog = await screen.findByRole('dialog'), go = within(dialog).getByRole('button', { name: 'Open the older copy' }) as HTMLButtonElement;
    for (const t of ['The files are saved without encryption.', 'Only the newest version', 'Old links to these files won’t work.', 'how much space the files need', 'stays stored and closed until your organization is deleted']) expect(dialog.textContent).toContain(t);
    expect(go.disabled).toBe(true);
    expect(fake.runs.some(r => r.action === 'releasedOpen')).toBe(false);
    fireEvent.click(within(dialog).getByRole('checkbox'));
    fireEvent.click(go);
    expect(await screen.findByText(/^2 files, /)).toBeTruthy();
    expect(screen.getByText(/^You need at least .* of free space/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Choose a folder and download' }));
    expect(await screen.findByText('2 of 2 files saved.')).toBeTruthy();
    expect(root.files()).toMatchObject({ 'My files/a.txt': 'content of a.txt', 'My files/Trip/b.txt': 'content of b.txt' });
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(await screen.findByText(AHEAD)).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    expect(browser()).toBe(before);
    expect(fake.requests.slice(from).filter(q => q.method !== 'GET')).toEqual([]);
    expect(() => fake.bridge.call('releasedList', { Parent: '' })).toThrow('Open the released workspace first');
  });
});
