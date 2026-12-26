import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { FakeFolder, FakeVault, installLocks, sealedFor } from '../vault/fake.test-support';
import { fingerprint, lockVaultSession, resetVaultSession, vaultSession } from '../vault/client';
import { histories } from '../vault/history';
import { markSignedOut, signedOut } from '../signedOut';
import type { CachedKek, KeyringStore } from '../ky-ui/keyring.js';

let forgotten = 0;
const store: KeyringStore = { putSeed: async () => {}, getSeed: async () => undefined, deleteSeed: async () => {}, purgeSeeds: async () => {}, putKek: async () => {}, getKek: async () => undefined, deleteKek: async () => { forgotten++; } };
vi.mock('../ky-ui/keyring.js', async original => ({ ...await original<typeof import('../ky-ui/keyring.js')>(), openKeyringStore: () => store }));
let fake: FakeVault;
vi.mock('../vault/bridge', async original => ({ ...await original<typeof import('../vault/bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const keyring = await import('../vault/keyring');
const { signInAfresh } = await import('../vault/signin');
const { ExportOnly } = await import('./ExportOnly');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const place = (over: object) => ({ id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, ...over });
const KEY = 'kydrive-vault-key:u1', LOCAL = 'kydrive-vault-local:u1', PENDING = 'kydrive-vault-recovery-pending:u1';
const approve = (body: unknown) => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json());

let kek: CachedKek, places: object[], left: string[], configs = 0;
const server = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => String(input) === '/api/export/workspaces' ? Response.json(places) : String(input) === '/api/vault/config' ? (configs++, Response.json(config)) : fake.fetch(input, init);
beforeEach(async () => {
  installLocks();
  fake = new FakeVault();
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  const subkey = await crypto.subtle.importKey('raw', new Uint8Array(32).fill(7), 'HKDF', false, ['deriveKey', 'deriveBits']);
  kek = { scope: ['https://id.example', 'org-a', 'sub-1', 'client-1'], keyring_version: '0b6f2c6e-1d1a-4f5b-8f55-3d6d6b7d9a11', key_version: 1, kek: subkey, cachedAt: Date.now() };
  localStorage.clear(); resetVaultSession(); keyring.setKeyringScope(kek.scope); keyring.setLanding({ kek, error: null });
  places = []; left = []; configs = 0;
  vi.stubGlobal('fetch', server);
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); Reflect.deleteProperty(window, 'showDirectoryPicker'); });

// used is a browser that worked with an encrypted My files (a.txt) before the organization stopped;
// the page was loaded again since. It returns the vault.
async function used(): Promise<string> {
  const s = await vaultSession('u1', config);
  s.useKeyring(keyring.wrapFor(kek));
  await s.link(approve);
  await s.createKeyHosted();
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault); await s.loadTree();
  await s.upload(vault, '', new File(['content of a.txt'], 'a.txt'), 'a.txt', () => {});
  places = [place({ vault })];
  reload();
  return vault;
}
const reload = () => { cleanup(); resetVaultSession(); fake.locked = true; fake.requests.length = 0; fake.runs.length = 0; };
const page = (until?: string) => render(<ExportOnly user="u1" until={until} onLogout={() => left.push('out')} onSignedOut={() => left.push('elsewhere')} />);
const click = async (name: string | RegExp) => { const b = await screen.findByRole('button', { name }); await waitFor(() => expect((b as HTMLButtonElement).disabled).toBe(false)); fireEvent.click(b); };
async function download(include = false): Promise<Record<string, string>> {
  const root = new FakeFolder();
  Object.assign(window, { showDirectoryPicker: async () => root.handle });
  await click('Download all my files');
  await click('Continue');
  if (include) await click('Include it');
  await click('Choose a folder and download');
  await screen.findByText('1 of 1 file saved.');
  return Object.fromEntries(Object.entries(root.files()).filter(([p]) => !p.startsWith('Download list ')));
}
const sent = () => fake.requests.filter(r => r.method !== 'GET').map(r => `${r.method} ${r.url.replace(/[0-9a-f-]{36}/g, 'V')}`);
// refusing answers 401 to every signed request until this browser is linked again.
function refusing() {
  let linked = false;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (url === '/api/vault-browser/token') linked = true;
    return !linked && /^\/api\/(vaults|vault-keys|vault-recovery|vault-witness)/.test(url) ? Response.json({ error: 'Invalid device credential' }, { status: 401 }) : server(input, init);
  });
}

describe('the page of an export-only sign-in', () => {
  it('downloads the encrypted files after a reload, and asks the server to change nothing', async () => {
    await used();
    page();
    expect(await download()).toEqual({ 'My files/a.txt': 'content of a.txt' });
    expect(sent()).toEqual([]);
    expect(fake.runs.length).toBeGreaterThan(0);
    expect(fake.runs.every(r => r.action === 'rollbackOpen' && (r.input.Config as { read_only?: boolean }).read_only === true)).toBe(true);
    expect(screen.queryByRole('link', { name: 'Download My files as a zip' })).toBeNull();
  });

  it('downloads a folder that people share too, under its name, also when it is all there is', async () => {
    const vault = await used(), T = crypto.randomUUID();
    fake.peopleOn = true;
    fake.addFolder(T, 'Budget', [{ user: 'u1', fingerprint: fake.keyFP, role: 'editor' }]);
    const entry = place({ id: T, vault: T, name: '', kind: 'shared', role: 'editor' });
    places = [place({ vault }), entry];
    page();
    const root = new FakeFolder();
    Object.assign(window, { showDirectoryPicker: async () => root.handle });
    await click('Download all my files');
    expect(await screen.findByRole('checkbox', { name: 'Budget' })).toBeTruthy();
    await click('Continue'); await click('Choose a folder and download');
    await screen.findByText('1 of 1 file saved.');
    await root.handle.getDirectoryHandle('Budget'); // empty, and there
    expect(sent()).toEqual([]);
    cleanup();
    places = [entry];
    page();
    await click('Download all my files');
    expect(await screen.findByRole('checkbox', { name: 'Budget' })).toBeTruthy();
  });

  it('includes the shared folders also when their names can\'t be read, and says so', async () => {
    const vault = await used(), T = crypto.randomUUID();
    fake.addFolder(T, 'Budget', [{ user: 'u1', fingerprint: fake.keyFP, role: 'editor' }]);
    places = [place({ vault }), place({ id: T, vault: T, name: 'My files', kind: 'shared', role: 'editor' })];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/people-folders') ? Response.json({ error: 'busy' }, { status: 503 }) : server(input, init));
    page();
    expect(await screen.findByText(/^The names of your shared folders can’t be read right now/)).toBeTruthy();
    const root = new FakeFolder();
    Object.assign(window, { showDirectoryPicker: async () => root.handle });
    await click('Download all my files');
    // Never under the name of a workspace, whatever the server calls it.
    expect((await screen.findAllByRole('checkbox')).map(c => c.closest('label')!.textContent)).toEqual(['My files', 'Shared folder']);
    await click('Continue'); await click('Choose a folder and download');
    await screen.findByText('1 of 1 file saved.');
    await root.handle.getDirectoryHandle('Shared folder');
  });

  it('links this browser again when its link belongs to an ended sign-in, and keeps its own key', async () => {
    await used();
    // The server's copy does not open: only the key saved here can. A registration waits to be finished.
    localStorage.setItem(PENDING, '1');
    fake.badRecoveryCopy = true;
    refusing();
    page();
    expect(await download()).toEqual({ 'My files/a.txt': 'content of a.txt' });
    expect(sent()).toEqual(['POST /api/devices/approve', 'POST /api/vault-browser/token']);
  });

  it('opens the files in a browser that never held the key, with the copy on the server', async () => {
    await used();
    localStorage.clear();
    page();
    expect(await download()).toEqual({ 'My files/a.txt': 'content of a.txt' });
    expect(sent()).toEqual(['POST /api/devices/approve', 'POST /api/vault-browser/token']);
  });

  it('uses the server\'s copy when the key saved here is not the account\'s, and leaves the saved key until then', async () => {
    await used();
    localStorage.setItem(KEY, sealedFor('something else'));
    fake.badRecoveryCopy = true;
    page();
    expect(await screen.findByText('Could not open the recovery copy')).toBeTruthy();
    expect(localStorage.getItem(KEY)).toBe(sealedFor('something else'));
    fake.badRecoveryCopy = false;
    reload(); page();
    expect(await download()).toEqual({ 'My files/a.txt': 'content of a.txt' });
  });

  it('uses the server\'s copy when the account\'s key was replaced since this browser had it', async () => {
    await used();
    // This browser is linked again, and its saved key opens, but it is not the one the account has now.
    refusing();
    const real = fake.bridge.call.bind(fake.bridge), old = { recipient: 'age1pqold', signing: 'b2xk' };
    let kept = false;
    vi.spyOn(fake.bridge, 'call').mockImplementation(<T,>(action: string, input?: unknown): T => {
      if (action === 'keepKey') kept = true; else if (action === 'lock') kept = false;
      return action === 'publicKey' && kept ? old as T : real<T>(action, input);
    });
    page();
    expect(await download()).toEqual({ 'My files/a.txt': 'content of a.txt' });
  });

  it.each([[404, /^Your account has no encryption key on the server/], [500, /^Drive request failed/]] as const)('links nothing when the server answers %i for the account\'s key', async (status, want) => {
    await used();
    const kept = localStorage.getItem(KEY);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault-keys') ? new Response('', { status }) : server(input, init));
    page();
    expect(await screen.findByText(want)).toBeTruthy();
    expect(sent()).toEqual([]);
    expect(localStorage.getItem(KEY)).toBe(kept);
  });

  it.each(['feed', 'records'])('says that a folder is closed after a restore, before any of its files is asked for: %s', async what => {
    const vault = await used(), asked: string[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => { asked.push(String(input)); return String(input).includes(`/vaults/${vault}/${what}`) ? Response.json({ error: 'Vault restored from a backup; replay its log' }, { status: 409 }) : server(input, init); });
    page();
    await click('Download all my files');
    await click('Continue');
    expect(await screen.findByText('My files: This folder is closed after a restore. Write to us; your files are still there.')).toBeTruthy();
    expect(asked.filter(u => u.includes('/versions/'))).toEqual([]);
    expect(sent()).toEqual([]);
  });

  it('shows the day on which everything is deleted, when there is one', async () => {
    page();
    await screen.findByText('There are no files to download.');
    expect(screen.queryByText(/is deleted on/)).toBeNull();
    cleanup();
    page('2027-01-20T09:00:00Z');
    expect(await screen.findByText(/^Everything your organization stored here is deleted on .*2027/)).toBeTruthy();
  });

  it('names a wrong clock, and links nothing because of it', async () => {
    await used();
    const kept = localStorage.getItem(KEY);
    fake.clock = 600_000;
    page();
    expect(await screen.findByText(/Your computer's clock is wrong/)).toBeTruthy();
    expect(sent()).toEqual([]);
    expect(localStorage.getItem(KEY)).toBe(kept);
    fake.clock = 0;
    reload(); page();
    expect(Object.values(await download())).toEqual(['content of a.txt']);
  });

  it('makes no key and finishes no registration, and says so when the account has none', async () => {
    await used();
    localStorage.setItem(PENDING, '1');
    page();
    await screen.findByRole('button', { name: 'Download all my files' });
    await waitFor(() => expect((screen.getByRole('button', { name: 'Download all my files' }) as HTMLButtonElement).disabled).toBe(false));
    expect(sent()).toEqual([]);
    expect(localStorage.getItem(PENDING)).toBe('1');
    const before = localStorage.getItem(KEY);
    fake.keys.clear();
    for (const [stale, asks] of [[false, []], [true, ['POST /api/devices/approve', 'POST /api/vault-browser/token']]] as const) {
      reload();
      if (stale) refusing();
      page();
      expect(await screen.findByText(/^Your account has no encryption key on the server/)).toBeTruthy();
      expect(sent()).toEqual(asks);
    }
    expect(localStorage.getItem(KEY)).toBe(before);
    expect((screen.getByRole('button', { name: 'Download all my files' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it.each([
    ['whose wipe still waits', { error: 'device_wipe_pending' }],
    ['with a wipe', { error: 'device_revoked', wipe: true }],
    ['by a server that does not say how', { error: 'device_revoked' }],
  ])('never links a browser again that was removed %s', async (_how, answer) => {
    await used();
    const kept = localStorage.getItem(KEY);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => /^\/api\/(vaults|vault-keys|vault-recovery|vault-witness)/.test(String(input)) ? Response.json(answer, { status: 401 }) : server(input, init));
    page();
    expect(await screen.findByText('This browser was removed from your account, so it cannot open encrypted files.')).toBeTruthy();
    expect(sent()).toEqual([]);
    expect(localStorage.getItem(KEY)).toBe('wipe' in answer ? null : kept);
    expect((screen.getByRole('button', { name: 'Download all my files' }) as HTMLButtonElement).disabled).toBe(true);
  });

  it('keeps no file name in clear text for the next download, which still goes on after a new sign-in', async () => {
    const m = new Map<string, unknown>();
    vi.spyOn(histories, 'get').mockImplementation(async (u, v) => m.get(u + v));
    vi.spyOn(histories, 'put').mockImplementation(async (u, v, h) => { m.set(u + v, h); });
    await used();
    page();
    const root = new FakeFolder();
    Object.assign(window, { showDirectoryPicker: async () => root.handle });
    const go = async () => { await click('Download all my files'); await click('Continue'); };
    await go(); await click('Choose a folder and download');
    await screen.findByText('1 of 1 file saved.');
    await lockVaultSession();
    expect(m.get('u1export-folder')).toBeTruthy();
    expect(JSON.stringify([...m])).not.toContain('a.txt');
    reload(); refusing(); page();
    await go();
    expect(await screen.findByText(/This browser saved 1 of these files? before/)).toBeTruthy();
  });

  it('asks for the account key when the sign-in brought none, and links nothing before', async () => {
    await used();
    keyring.setLanding(null);
    page();
    expect(await screen.findByRole('button', { name: /^Unlock with / })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Download all my files' })).toBeNull();
    expect(fake.requests).toEqual([]);
    expect(localStorage.getItem(LOCAL)).toBeTruthy();
  });

  it('offers the zip file for a My files that is not encrypted, without a key', async () => {
    keyring.setLanding(null);
    places = [place({ items: 3 }), place({ id: 'w2', name: 'Team', kind: 'shared', items: 5 })];
    page();
    expect((await screen.findByRole('link', { name: 'Download My files as a zip' })).getAttribute('href')).toBe('/api/export');
    expect(screen.queryByRole('button', { name: 'Download all my files' })).toBeNull();
    expect(screen.queryByRole('button', { name: /^Unlock with / })).toBeNull();
    expect(screen.getByText(/^Not included, because their files are not end-to-end encrypted: Team\./)).toBeTruthy();
    expect(fake.requests).toEqual([]);
    expect(configs).toBe(0);
    cleanup();
    places = [places[1]]; // the zip holds My files alone
    page();
    expect(await screen.findByText(/^Not included, .*: Team\./)).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Download My files as a zip' })).toBeNull();
    expect(screen.queryByText('There are no files to download.')).toBeNull();
  });

  it('offers both when a shared workspace is encrypted and My files is not', async () => {
    await used();
    places = [place({ items: 3 }), place({ ...places[0], id: 'w2', name: 'Team', kind: 'shared' })];
    page();
    expect(await screen.findByRole('link', { name: 'Download My files as a zip' })).toBeTruthy();
    expect(await download()).toEqual({ 'Team/a.txt': 'content of a.txt' });
  });

  it('says that the server no longer shows the encrypted folder this browser knows, and offers no other files of it', async () => {
    localStorage.setItem('kydrive-vault-workspace:u1:w1', 'known'); localStorage.setItem('kydrive-vault-workspace:u1:w3', 'known');
    places = [place({ items: 2 }), place({ id: 'w3', name: 'Team', kind: 'shared', items: 1 })];
    page();
    expect(await screen.findByText(/no longer shows the encrypted folder this browser knows there: My files, Team\./)).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Download My files as a zip' })).toBeNull();
    expect(screen.queryByText(/not end-to-end encrypted|There are no files/)).toBeNull();
  });

  it('says when there is nothing to download, and when the list could not be read', async () => {
    // Encrypted, but not for this person; a shared workspace that is empty.
    places = [place({ id: 'w2', name: 'Theirs', kind: 'shared', role: '', vault: crypto.randomUUID(), items: 2 }), place({ id: 'w3', name: 'Empty', kind: 'shared' })];
    page();
    expect(await screen.findByText('There are no files to download.')).toBeTruthy();
    cleanup();
    vi.stubGlobal('fetch', async () => Response.json({ error: 'KyDrive is temporarily unavailable; try again' }, { status: 503 }));
    page();
    expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
    expect(screen.queryByText('There are no files to download.')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
    expect(left).toEqual(['out']);
  });

  it('includes a workspace this browser can\'t compare only after a yes', async () => {
    const vault = await used();
    localStorage.clear(); // a browser that never saw it
    fake.reduceUnfloored = true;
    page();
    await click('Download all my files');
    await click('Continue');
    expect(await screen.findByText('Not included unless you say so:')).toBeTruthy();
    expect(screen.getByText(/^My files: This device has nothing earlier to compare it with\./)).toBeTruthy();
    expect(screen.getByText(/^0 files, /)).toBeTruthy();
    await click('Include it');
    expect(await screen.findByText(/^1 file, /)).toBeTruthy();
    expect(screen.queryByText('Not included unless you say so:')).toBeNull();
    expect(sent().filter(r => !r.includes('/api/devices/approve') && !r.includes('/api/vault-browser/token'))).toEqual([]);
    expect(vault).toBeTruthy();
  });

  it('includes a workspace restored without some changes after a yes, which this browser does not keep', async () => {
    const vault = await used(), feed = fake.feed.get(vault)!, n = feed.length, log = 'feed-' + vault;
    const pin = localStorage.getItem('kydrive-vault-feed:u1:' + vault);
    fake.feed.set(vault, [...feed, { seq: n + 1, restart: { epoch: 1, from: { log, sequence: n }, lost: { log, sequence: n + 2 }, signer: 'u2', notice: 'r1' } }]);
    page();
    await click('Download all my files');
    await click('Continue');
    expect(await screen.findByText(/^My files: u2 accepted the loss of changes made to this workspace/)).toBeTruthy();
    await click('Include it');
    expect(await screen.findByText(/^1 file, /)).toBeTruthy();
    await click('Cancel');
    expect(await download(true)).toEqual({ 'My files/a.txt': 'content of a.txt' });
    expect(localStorage.getItem('kydrive-vault-feed:u1:' + vault)).toBe(pin);
  });

  it('signs in again by ending this sign-in first', async () => {
    forgotten = 0;
    const asked: string[] = [];
    let ok = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => { if (String(input) === '/api/auth/logout') { asked.push(init?.method ?? 'GET'); return new Response('{}', { status: ok ? 200 : 503 }); } return server(input, init); });
    const go = vi.fn();
    page();
    await click('Sign in again');
    expect(await screen.findByText('Sign out failed. Try again.')).toBeTruthy();
    expect(go).not.toHaveBeenCalled();
    ok = true;
    await signInAfresh(go);
    expect(go).toHaveBeenCalledWith('/');
    expect(asked).toEqual(['POST', 'POST']);
    expect(forgotten).toBeGreaterThan(0);
  });

  describe('once this sign-in is over', () => {
    const own = { authenticated: true, export_only: true, user: { id: 'u1' } };
    let me: unknown, asked: number;
    beforeEach(() => {
      me = own; asked = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) !== '/api/auth/me' ? server(input, init) : (asked++, me ? Response.json(me) : new Response('', { status: 503 })));
    });
    afterEach(() => { vi.useRealTimers(); });
    const shown = (go: (url: string) => void, elsewhere = () => {}) => render(<ExportOnly user="u1" onLogout={() => {}} onSignedOut={elsewhere} go={go} />);

    it.each([['the organization works again', { authenticated: false }], ['another tab signed in as usual', { authenticated: true, user: { id: 'u1' } }], ['another account signed in', { ...own, user: { id: 'u2' } }]])('goes to sign-in by itself: %s', async (_, next) => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
      const go = vi.fn();
      shown(go);
      await screen.findByText('There are no files to download.');
      await vi.advanceTimersByTimeAsync(15_000);
      await waitFor(() => expect(asked).toBe(1));
      me = null; // an outage says nothing
      await vi.advanceTimersByTimeAsync(15_000);
      await waitFor(() => expect(asked).toBe(2));
      expect(go).not.toHaveBeenCalled();
      me = next;
      await vi.advanceTimersByTimeAsync(15_000);
      await waitFor(() => expect(go).toHaveBeenCalledWith('/'));
      expect(screen.queryByRole('alert')).toBeNull();
    });

    it('looks when somebody comes back to the page, and stops looking by itself before the hour is over', async () => {
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
      const go = vi.fn();
      shown(go);
      await screen.findByText('There are no files to download.');
      await vi.advanceTimersByTimeAsync(55 * 60_000);
      const before = asked;
      expect(before).toBeGreaterThan(200);
      me = { authenticated: false };
      await vi.advanceTimersByTimeAsync(10 * 60_000);
      expect(asked).toBe(before);
      expect(go).not.toHaveBeenCalled();
      vi.useRealTimers(); // waitFor's own
      document.dispatchEvent(new Event('visibilitychange'));
      await waitFor(() => expect(go).toHaveBeenCalledWith('/'));
    });

    it('goes to sign-in and not to an error when the page is opened too late', async () => {
      me = { authenticated: false };
      vi.stubGlobal('fetch', async (input: RequestInfo | URL) => String(input) === '/api/auth/me' ? Response.json(me) : Response.json({ error: 'Authentication required' }, { status: 401 }));
      const go = vi.fn();
      shown(go);
      await waitFor(() => expect(go).toHaveBeenCalledWith('/'));
      expect(screen.queryByText('Authentication required')).toBeNull();
    });

    it('asks before the zip file, and gets it while the sign-in lasts', async () => {
      places = [place({ items: 2 })];
      const go = vi.fn();
      shown(go);
      const link = await screen.findByRole('link', { name: 'Download My files as a zip' });
      fireEvent.click(link);
      await waitFor(() => expect(go).toHaveBeenLastCalledWith('/api/export'));
      me = { authenticated: false };
      fireEvent.click(link);
      await waitFor(() => expect(go).toHaveBeenLastCalledWith('/'));
      expect(go).toHaveBeenCalledTimes(2);
    });

    it('goes on looking after a sign-out that failed', async () => {
      const go = vi.fn();
      shown(go);
      await screen.findByText('There are no files to download.');
      await click('Sign out');
      document.dispatchEvent(new Event('visibilitychange'));
      await waitFor(() => expect(asked).toBe(1));
    });

    it('does not look for longer because a download was open', async () => {
      await used();
      vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval', 'Date'] });
      shown(vi.fn());
      vi.setSystemTime(Date.now() + 56 * 60_000);
      await click('Download all my files');
      await screen.findByRole('button', { name: 'Continue' });
      await click('Cancel');
      await waitFor(() => expect(screen.queryByRole('button', { name: 'Continue' })).toBeNull());
      const before = asked;
      await vi.advanceTimersByTimeAsync(60_000);
      expect(asked).toBe(before);
    });

    it('stays while a download is open, and goes when it is closed', async () => {
      await used();
      const go = vi.fn();
      shown(go);
      await click('Download all my files');
      await screen.findByRole('button', { name: 'Continue' });
      me = { authenticated: false };
      const before = asked;
      document.dispatchEvent(new Event('visibilitychange'));
      expect(asked).toBe(before);
      expect(go).not.toHaveBeenCalled();
      await click('Cancel');
      await waitFor(() => expect(go).toHaveBeenCalledWith('/'));
    });

    it('does not sign in again somebody who signs out while it is looking', async () => {
      let answer = (_: Response) => {};
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/auth/me' ? new Promise<Response>(r => { answer = r; }) : server(input, init));
      const go = vi.fn(), out = vi.fn();
      render(<ExportOnly user="u1" onLogout={markSignedOut} onSignedOut={out} go={go} />);
      await screen.findByText('There are no files to download.');
      document.dispatchEvent(new Event('visibilitychange'));
      await click('Sign out');
      answer(Response.json({ authenticated: false }));
      await waitFor(() => expect(out).toHaveBeenCalled());
      expect(go).not.toHaveBeenCalled();
    });

    // Another tab's sign-out: the mark, and the event only other tabs get.
    const signedOutThere = (heard: boolean) => {
      markSignedOut();
      if (heard) window.dispatchEvent(new StorageEvent('storage', { key: 'kydrive-signed-out', newValue: signedOut() }));
    };
    const visible = (state: string) => Object.defineProperty(document, 'visibilityState', { value: state, configurable: true });

    it('stays signed out when another tab signs out while this one is hidden', async () => {
      const go = vi.fn(), elsewhere = vi.fn();
      shown(go, elsewhere);
      await screen.findByText('There are no files to download.');
      visible('hidden');
      try {
        signedOutThere(true); // written before the server is asked: nothing is over yet
        await waitFor(() => expect(asked).toBe(1));
        expect(elsewhere).not.toHaveBeenCalled();
        me = { authenticated: false };
        signedOutThere(true);
        await waitFor(() => expect(elsewhere).toHaveBeenCalledTimes(1));
      } finally { visible('visible'); }
      document.dispatchEvent(new Event('visibilitychange'));
      await new Promise(r => setTimeout(r, 20));
      expect(asked).toBe(2);
      expect(go).not.toHaveBeenCalled();
    });

    it('finds the sign-out of another tab when it was asleep then, also behind an open download', async () => {
      await used();
      const go = vi.fn(), elsewhere = vi.fn();
      shown(go, elsewhere);
      await click('Download all my files');
      await screen.findByRole('button', { name: 'Continue' });
      me = { authenticated: false };
      signedOutThere(false);
      document.dispatchEvent(new Event('visibilitychange'));
      expect(elsewhere).not.toHaveBeenCalled();
      await click('Cancel');
      await waitFor(() => expect(elsewhere).toHaveBeenCalledTimes(1));
      expect(go).not.toHaveBeenCalled();
    });

    it('opens no download any more', async () => {
      await used();
      const go = vi.fn();
      shown(go);
      const b = await screen.findByRole('button', { name: 'Download all my files' });
      await waitFor(() => expect((b as HTMLButtonElement).disabled).toBe(false));
      me = { authenticated: false };
      fireEvent.click(b);
      await waitFor(() => expect(go).toHaveBeenCalledWith('/'));
      expect(screen.queryByRole('button', { name: 'Continue' })).toBeNull();
    });
  });
});
