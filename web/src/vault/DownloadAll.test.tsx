import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { FakeFolder, FakeVault, installLocks } from './fake.test-support';
import { VaultSession, fingerprint, resetVaultSession, vaultSession } from './client';
import type { Workspace } from '../pages/drive/client';
import type { Report } from './export';

let fake: FakeVault;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
vi.mock('./export', { spy: true });
const exporting = await import('./export');
const { EncryptedDrive } = await import('./EncryptedDrive');
const { DownloadAll } = await import('./DownloadAll');
const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const ws = (over: Partial<Workspace>): Workspace => ({ id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, ...over });

let downloads: { name: string; blob: Blob }[];
let phone: boolean;
beforeEach(async () => {
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch); installLocks();
  downloads = []; phone = false;
  const blobs = new Map<string, Blob>();
  vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: (b: Blob) => { const u = 'blob:' + blobs.size; blobs.set(u, b); return u; }, revokeObjectURL: () => {} }));
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) { downloads.push({ name: this.download, blob: blobs.get(this.getAttribute('href')!)! }); });
  vi.stubGlobal('matchMedia', (q: string) => ({ matches: q === '(hover: none)' && phone, addEventListener() {}, removeEventListener() {} }));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); Reflect.deleteProperty(window, 'showDirectoryPicker'); });

// drive shows My files (a.txt, Trip/b.txt) with a second workspace, Team (c.txt), beside it.
async function drive(first = 'My files', second = 'Team') {
  const s = await vaultSession('u1', config);
  await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
  await s.createKey('correct horse battery staple');
  s.recoverySaved();
  const vaults: string[] = [];
  for (const [w, names] of [['w1', ['a.txt', 'b.txt']], ['w2', ['c.txt']]] as const) {
    const vault = await s.createWorkspaceVault(w);
    await s.open(vault); await s.loadTree();
    let parent = '';
    for (const n of names) {
      if (n === 'b.txt') { parent = crypto.randomUUID(); await s.change({ Action: 'create', Kind: 'folder', Item: parent, Parent: '', Name: 'Trip' }, vault); }
      await s.upload(vault, parent, new File(['content of ' + n], n), n, () => {});
    }
    vaults.push(vault);
  }
  const workspaces = [ws({ name: first, vault: vaults[0] }), ws({ id: 'w2', name: second, kind: 'shared', vault: vaults[1] }), ws({ id: 'w3', name: 'Old papers', kind: 'shared', items: 3 }), ws({ id: 'w4', name: 'No access', role: '', vault: 'x' })];
  render(<EncryptedDrive workspace={workspaces[0]} workspaces={workspaces} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
  fireEvent.click(await screen.findByRole('button', { name: 'Download all my files' }));
  return { s, vaults, dialog: screen.getByRole('dialog') };
}
const text = (b: Blob) => new Promise<string>((resolve, reject) => { const r = new FileReader(); r.onload = () => resolve(r.result as string); r.onerror = () => reject(r.error); r.readAsText(b); });
// dirs are the folders in a zip's directory.
const dirs = (zip: string) => [...new Set([...zip.matchAll(/([\w ]+\/)(?=PK)/g)].map(m => m[1]))];
const click = async (name: string | RegExp) => fireEvent.click(await screen.findByRole('button', { name }));
const picks = (root: FakeFolder) => Object.assign(window, { showDirectoryPicker: async () => root.handle });
const mine = { 'My files/a.txt': 'content of a.txt', 'My files/Trip/b.txt': 'content of b.txt' };

describe('Download all my files', () => {
  it('saves every workspace into the chosen folder, then shows the page\'s own workspace again', async () => {
    const root = new FakeFolder(); picks(root);
    const { dialog } = await drive();
    expect(within(dialog).getAllByRole('checkbox')).toHaveLength(2); // only what this account can open
    expect(dialog.textContent).toContain('Not included, because their files are not end-to-end encrypted: Old papers.');
    expect(dialog.textContent).toContain('The files are saved without encryption. Anyone who can use this computer or phone can read them.');
    expect(dialog.textContent).not.toContain('zip');
    await click('Continue');
    expect(await screen.findByText(/^3 files, /)).toBeTruthy();
    await click('Choose a folder and download');
    expect(await screen.findByText('3 of 3 files saved.')).toBeTruthy();
    const files = root.files(), list = Object.keys(files).filter(f => f.startsWith('Download list '));
    expect(list).toHaveLength(1);
    delete files[list[0]];
    expect(files).toEqual({ ...mine, 'Team/c.txt': 'content of c.txt' });
    await click('Close');
    expect(await screen.findByText('a.txt')).toBeTruthy();
    expect(screen.queryByText('c.txt')).toBeNull();
    fireEvent.click(await screen.findByRole('button', { name: 'a.txt' })); // it is open again, not only shown
    await waitFor(() => expect(downloads.map(d => d.name)).toEqual(['a.txt']));
  });

  it('downloads only what is ticked, and nothing at all after Cancel', async () => {
    const root = new FakeFolder(); picks(root);
    await drive();
    const before = fake.requests.length;
    await click('Cancel');
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(fake.requests).toHaveLength(before);
    await click('Download all my files');
    fireEvent.click(screen.getByRole('checkbox', { name: 'Team' }));
    await click('Continue');
    await click('Choose a folder and download');
    expect(await screen.findByText('2 of 2 files saved.')).toBeTruthy();
    expect(Object.keys(root.files())).not.toContain('Team/c.txt');
  });

  it('starts nothing when the person closes the browser\'s folder window', async () => {
    Object.assign(window, { showDirectoryPicker: async () => { throw new DOMException('closed', 'AbortError'); } });
    await drive();
    await click('Continue');
    await click('Choose a folder and download');
    expect(await screen.findByRole('button', { name: 'Choose a folder and download' })).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('gives a browser that can\'t write into a folder one zip file to save, and waits for it', async () => {
    const { dialog } = await drive();
    expect(dialog.textContent).toContain('use Chrome or Edge on a computer');
    await click('Continue');
    await click('Start download');
    const save = await screen.findByRole('button', { name: /^Save .* 1\.zip$/ });
    expect(screen.queryByText('3 of 3 files saved.')).toBeNull();
    fireEvent.click(save);
    expect(await screen.findByText('3 of 3 files saved.')).toBeTruthy();
    expect(downloads.map(d => d.name)).toEqual([expect.stringMatching(/ \d{4}-\d\d-\d\d 1\.zip$/)]);
    expect(downloads[0].blob.type).toBe('application/zip');
    await click('Save this list');
    expect(downloads[1].name).toMatch(/^Download list .*\.txt$/);
  });

  it('counts nothing as saved when the person stops before saving the zip file', async () => {
    await drive();
    await click('Continue');
    await click('Start download');
    await screen.findByRole('button', { name: /^Save .* 1\.zip$/ });
    await click('Stop without saving it');
    expect(await screen.findByText(/0 of 3 files saved\. You stopped it\./)).toBeTruthy();
    expect(downloads).toEqual([]);
    await click('Go on');
    expect(await screen.findByText(/^3 files, /)).toBeTruthy();
  });

  it('offers what is ready when the person stops, and what the server refused is there for the next time', async () => {
    const { vaults } = await drive(), server = fake.fetch;
    await click('Continue');
    await screen.findByText(/^3 files, /);
    let go = () => {};
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).includes(`/vaults/${vaults[1]}/files/`)) await new Promise<void>(r => { go = r; });
      return server(input, init);
    });
    await click('Start download');
    expect(await screen.findByText('Team/c.txt')).toBeTruthy();
    await click('Stop');
    go();
    expect(await screen.findByText(/ is ready\. Save it to keep what was downloaded so far\./)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Don’t save it' })).toBeTruthy();
    await click(/^Save .* 1\.zip$/);
    expect(await screen.findByText('2 of 3 files saved. You stopped it.')).toBeTruthy();
    expect(downloads).toHaveLength(1);
  });

  it('downloads in one tab at a time', async () => {
    const root = new FakeFolder(); picks(root);
    await drive();
    let free = () => {};
    void navigator.locks.request('kydrive-download:u1', {}, () => new Promise<void>(r => { free = r; }));
    await click('Continue');
    expect(await screen.findByText(/^Another tab of this browser is already downloading your files\./)).toBeTruthy();
    free();
    await click('Continue');
    await screen.findByText(/^3 files, /);
    void navigator.locks.request('kydrive-download:u1', {}, () => new Promise<void>(r => { free = r; }));
    await click('Choose a folder and download');
    expect(await screen.findByText(/^Another tab of this browser is already downloading your files\./)).toBeTruthy();
    expect(root.files()).toEqual({});
    free();
    await click('Choose a folder and download');
    expect(await screen.findByText('3 of 3 files saved.')).toBeTruthy();
  });

  it('offers a new sign-in when this one ended, while it lists and while it saves', async () => {
    const root = new FakeFolder(); picks(root);
    const { vaults } = await drive(), server = fake.fetch;
    const ended = (path: string) => vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes(path) ? Response.json({ error: 'Invalid device credential' }, { status: 401 }) : server(input, init));
    ended(`/vaults/${vaults[0]}/records`);
    await click('Continue');
    expect(await screen.findByText(/^Your sign-in ended\./)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Sign in again' })).toBeTruthy();
    vi.stubGlobal('fetch', server);
    await click('Continue');
    await screen.findByText(/^3 files, /);
    expect(screen.queryByRole('button', { name: 'Sign in again' })).toBeNull();
    ended(`/vaults/${vaults[1]}/`);
    await click('Choose a folder and download');
    expect(await screen.findByText(/^2 of 3 files saved\. Your sign-in ended\./)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Go on' })).toBeNull();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/auth/logout' ? new Response('{}', { status: 503 }) : server(input, init));
    await click('Sign in again');
    expect(await screen.findByText('Sign out failed. Try again.')).toBeTruthy();
  });

  it('asks about a colleague\'s new key and a refused device record in the words of the files view', async () => {
    await drive();
    const pins = JSON.parse(localStorage.getItem('kydrive-vault-pins:u1')!) as { keys: Record<string, string> };
    localStorage.setItem('kydrive-vault-pins:u1', JSON.stringify({ ...pins, keys: { ...pins.keys, u1: 'another' } }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Team' }));
    await click('Continue');
    expect(await screen.findByText('Not included, because an encryption key changed:')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Include it' })).toBeNull();
    fake.outcomes.push({ code: 'seen_refused' });
    await click('Trust the new key');
    expect(await screen.findByText('Not included, because your device record refuses this browser:')).toBeTruthy();
    fake.outcomes.push({ code: 'seen_refused' });
    await click('Check this browser again');
    expect(await screen.findByText(/^2 files, /)).toBeTruthy();
  });

  it('says before the start which files a phone can\'t save', async () => {
    phone = true;
    const s = await (async () => { const real = fake.bridge.call; fake.bridge.call = <T,>(a: string, i?: unknown): T => { const v = real<T>(a, i); return a === 'treeList' ? (v as { kind: string; size: number }[]).map(x => x.kind === 'file' ? { ...x, size: 6e8 } : x) as T : v; }; return drive(); })();
    expect(s.dialog.textContent).toContain('single files up to');
    await click('Continue');
    expect(await screen.findByText('Can\'t be saved (3)')).toBeTruthy();
    expect(screen.getByText(/^My files\/a\.txt: It is .* and this browser can save files up to/)).toBeTruthy();
    expect(screen.getByText('Chrome or Edge on a computer can save larger files.')).toBeTruthy();
  });

  it('names a file whose content the server lost, and offers another try', async () => {
    const root = new FakeFolder(); picks(root);
    await drive();
    await click('Continue');
    await screen.findByText(/^3 files, /);
    const server = fake.fetch;
    let first = '';
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const m = String(input).match(/\/files\/([^/]+)\/versions\//);
      if (m && !first) first = m[1];
      return m && m[1] === first ? Response.json({ error: 'Vault unavailable', code: 'content_missing' }, { status: 503 }) : server(input, init);
    });
    await click('Choose a folder and download');
    expect(await screen.findByText('2 of 3 files saved.')).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Download finished, with files missing' })).toBeTruthy();
    expect(screen.getByText('My files/Trip/b.txt: The server could not send its content.')).toBeTruthy();
    vi.stubGlobal('fetch', server);
    await click('Try the missing files again');
    expect(await screen.findByText(/^3 files, /)).toBeTruthy();
  });

  it('ends the download when the page\'s view goes away', async () => {
    const root = new FakeFolder(); picks(root);
    await drive();
    await click('Continue');
    await screen.findByText(/^3 files, /);
    const server = fake.fetch, asked: string[] = [];
    let go = () => {};
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).includes('/versions/')) { asked.push(String(input)); await new Promise<void>(r => { go = r; }); }
      return server(input, init);
    });
    const saving = vi.spyOn(exporting, 'save');
    await click('Choose a folder and download');
    await waitFor(() => expect(asked).toHaveLength(1));
    cleanup();
    go();
    await waitFor(async () => expect((await saving.mock.results[0].value as Report).stopped).toBe('You stopped it.'));
    expect(asked).toHaveLength(1);
    expect(Object.keys(root.files()).filter(f => !f.startsWith('Download list '))).toEqual([]);
  });

  it('goes on after the zip files that were saved, and starts afresh after a complete set', async () => {
    const kept = new Map<string, unknown>(), puts: Record<string, unknown>[] = [];
    // What is sealed is ExportOnly.test.tsx's; here the record is written by hand.
    vi.spyOn(VaultSession.prototype, 'sealNote').mockImplementation(n => n); vi.spyOn(VaultSession.prototype, 'openNote').mockImplementation(n => n);
    vi.spyOn(VaultSession.prototype, 'kept', 'get').mockReturnValue({ get: async (_u, v) => kept.get(v), put: async (_u, v, h) => { kept.set(v, h); puts.push(JSON.parse(String(h)) as Record<string, unknown>); }, forget: async () => {}, drop: async () => {}, allow: async () => {} });
    await drive();
    await click('Continue');
    expect(screen.queryByText(/^Go on where/)).toBeNull();
    await click('Start download');
    await click(/^Save .* 1\.zip$/);
    await screen.findByText('3 of 3 files saved.');
    expect(kept.get('export-zip')).toBe('{}');
    await click('Close');
    // As if the first two files' zip was saved, and then the download stopped.
    kept.set('export-zip', JSON.stringify(Object.fromEntries(Object.entries(puts.find(p => Object.keys(p).length === 3)!).slice(0, 2))));
    await click('Download all my files');
    await click('Continue');
    expect(await screen.findByText(/^Go on where the last download stopped: 2 files are in the zip files you saved\./)).toBeTruthy();
    await click('Start download');
    await click(/^Save .* continued 1\.zip$/);
    expect(await screen.findByText('3 of 3 files saved.')).toBeTruthy();
    expect(downloads[1].blob.size).toBeLessThan(downloads[0].blob.size / 2);
    // Going on, a workspace nothing was saved of before brings its folders, the empty ones too.
    expect(dirs(await text(downloads[1].blob))).toEqual(['Team/']);
  });

  // record keeps the page's record of what is saved in kept, readable.
  const record = () => {
    const kept = new Map<string, unknown>(), r = { most: '' };
    vi.spyOn(VaultSession.prototype, 'sealNote').mockImplementation(n => n); vi.spyOn(VaultSession.prototype, 'openNote').mockImplementation(n => n);
    vi.spyOn(VaultSession.prototype, 'kept', 'get').mockReturnValue({ get: async (_u, v) => kept.get(v), put: async (_u, v, h) => { kept.set(v, h); if (String(h).length > r.most.length) r.most = String(h); }, forget: async () => {}, drop: async () => {}, allow: async () => {} });
    return Object.assign(r, { kept, files: (how: string) => Object.keys(JSON.parse(String(kept.get(how) ?? '{}')) as object).length });
  };

  it('goes on from what another tab saved since the lists were read', async () => {
    const r = record();
    await drive();
    await click('Continue'); await click('Start download'); await click(/^Save .* 1\.zip$/);
    await screen.findByText('3 of 3 files saved.');
    await click('Close');
    await click('Download all my files'); await click('Continue');
    await screen.findByText(/^3 files, /);
    r.kept.set('export-zip', r.most); // the other tab, before this one starts
    await click('Start download');
    expect(await screen.findByText('3 of 3 files saved.')).toBeTruthy();
    expect(downloads).toHaveLength(1);
  });

  it('keeps what is saved of a workspace that is not chosen this time', async () => {
    const r = record(), root = new FakeFolder(); picks(root);
    await drive();
    await click('Continue'); await click('Choose a folder and download');
    await screen.findByText('3 of 3 files saved.');
    await click('Close');
    await click('Download all my files');
    fireEvent.click(screen.getByLabelText('My files'));
    await click('Continue'); await click('Choose a folder and download');
    expect(await screen.findByText('1 of 1 file saved.')).toBeTruthy();
    expect(r.files('export-folder')).toBe(3);
  });

  it('gives two workspaces whose names clean to the same a folder each, also when they are saved one by one', async () => {
    const r = record(), { vaults } = await drive('A:B', 'A?B');
    const first = JSON.stringify({ [`${vaults[0]}:x`]: { latest: 1, path: ['A_B', 'a.txt'] } });
    r.kept.set('export-zip', first); // of the first one, saved before
    fireEvent.click(screen.getByLabelText('A:B'));
    await click('Continue');
    expect(await screen.findByText('A?B → A_B (2)')).toBeTruthy();
    await click('Start download'); await click(/^Save .* 1\.zip$/);
    await screen.findByText('1 of 1 file saved.');
    const zip = await text(downloads[0].blob);
    expect([zip.includes('A_B (2)/PK'), zip.includes('A_B (2)/c.txt')]).toEqual([true, true]);
    expect(r.kept.get('export-zip')).toBe(first); // this set is complete, the other is still what it was
  });

  it('keeps the record of what was saved while files are missing', async () => {
    const kept = new Map<string, unknown>();
    vi.spyOn(VaultSession.prototype, 'sealNote').mockImplementation(n => n); vi.spyOn(VaultSession.prototype, 'openNote').mockImplementation(n => n);
    vi.spyOn(VaultSession.prototype, 'kept', 'get').mockReturnValue({ get: async (_u, v) => kept.get(v), put: async (_u, v, h) => { kept.set(v, h); }, forget: async () => {}, drop: async () => {}, allow: async () => {} });
    const { vaults } = await drive(), server = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes(`/vaults/${vaults[1]}/files/`) ? Response.json({ error: 'Vault unavailable', code: 'content_missing' }, { status: 503 }) : server(input, init));
    await click('Continue');
    await click('Start download');
    await click(/^Save .* 1\.zip$/);
    expect(await screen.findByText('2 of 3 files saved.')).toBeTruthy();
    expect(Object.keys(JSON.parse(String(kept.get('export-zip'))) as object)).toHaveLength(2);
  });

  it('asks about a workspace restored without some changes, and includes it past that restart alone', async () => {
    const root = new FakeFolder(); picks(root);
    const { vaults } = await drive();
    const restart = (ack: string, sequence: number) => ({ code: 'ack_required', ack, acknowledge: { from: { log: `feed-${vaults[0]}`, sequence: 3 }, lost: { log: `feed-${vaults[0]}`, sequence }, epoch: 1, signer: 'u2', notice: 'r1' } });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Team' }));
    fake.outcomes.push(restart('h1', 5));
    await click('Continue');
    expect(await screen.findByText(/^My files: u2 accepted the loss of changes made to this workspace, sequences 4 to 5/)).toBeTruthy();
    expect(screen.queryByText(/^Workspaces that did not open/)).toBeNull();
    // The server serves another restart after the yes: it is asked about again.
    fake.outcomes.push(restart('h1', 5), restart('h2', 9));
    await click('Include it');
    expect(await screen.findByText(/^My files: .* sequences 4 to 9/)).toBeTruthy();
    expect(fake.runs.at(-1)!.input.Acknowledge).toEqual(['h1']);
    fake.outcomes.push(restart('h1', 5), restart('h2', 9));
    await click('Include it');
    expect(await screen.findByText(/^2 files, /)).toBeTruthy();
    await click('Choose a folder and download');
    expect(await screen.findByText('2 of 2 files saved.')).toBeTruthy();
    expect(root.files()).toMatchObject(mine);
  });

  it('says which workspaces the server no longer shows as the encrypted ones this browser knows', async () => {
    localStorage.setItem('kydrive-vault-workspace:u1:w8', 'known');
    render(<DownloadAll session={{ kept: {} } as unknown as VaultSession} user="u1" busy={w => w()} saveAs={() => {}} onClose={() => {}}
      workspaces={[ws({ id: 'w8', name: 'Lost', items: 1 }), ws({ id: 'w9', name: 'Readable', items: 1 })]} />);
    expect(screen.getByText(/this browser knows there: Lost\./)).toBeTruthy();
    expect(screen.getByText(/not end-to-end encrypted: Readable\./)).toBeTruthy();
  });

  it('waits for the list of shared folders, and says so when it can\'t be had', async () => {
    const { s, vaults } = await drive(), props = { session: s, user: 'u1', busy: <T,>(work: () => Promise<T>) => work(), saveAs: () => {}, onClose: () => {} };
    cleanup();
    const places = [ws({ vault: vaults[0] })], next = () => screen.getByRole('button', { name: 'Continue' }) as HTMLButtonElement;
    const page = render(<DownloadAll {...props} workspaces={places} folders="loading" />);
    expect([!!screen.getByText('Looking for your shared folders…'), next().disabled]).toEqual([true, true]);
    // What the list brings is included too.
    page.rerender(<DownloadAll {...props} workspaces={[...places, ws({ id: 'v9', vault: 'v9', name: 'Budget', kind: 'shared' })]} folders="listed" />);
    expect((screen.getByRole('checkbox', { name: 'Budget' }) as HTMLInputElement).checked).toBe(true);
    expect([screen.queryByText('Looking for your shared folders…'), next().disabled]).toEqual([null, false]);
    page.rerender(<DownloadAll {...props} workspaces={places} folders="failed" />);
    expect([!!screen.getByText(/^Your shared folders are not included, because they can’t be listed right now\./), next().disabled]).toEqual([true, false]);
  });

  it('says so when a workspace did not open', async () => {
    const root = new FakeFolder(); picks(root);
    const { vaults } = await drive(), server = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes(`/vaults/${vaults[1]}/records`) ? Response.json({ error: 'Not found' }, { status: 404 }) : server(input, init));
    await click('Continue');
    expect(await screen.findByText('Workspaces that did not open (1)')).toBeTruthy();
    await click('Choose a folder and download');
    expect(await screen.findByRole('heading', { name: 'Download finished, with files missing' })).toBeTruthy();
    expect(screen.getByText('2 of 2 files saved.')).toBeTruthy();
    expect(screen.getByText(/^Team: /)).toBeTruthy();
  });
});
