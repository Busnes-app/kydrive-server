// The first setup of an account in two browsers at once, or in two tabs of one: whoever is second ends
// with the account's key, now and after a reload.
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { FakeLocks, FakeVault, RECOVERY } from './fake.test-support';
import { KeyHere, VaultSession, resetVaultSession } from './client';
import type { CachedKek } from '../ky-ui/keyring.js';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault, locks: FakeLocks;
vi.mock('./bridge', async original => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive } = await import('./EncryptedDrive');
const keyring = await import('./keyring');

const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const SCOPE = ['https://id.example', 'org-a', 'sub-1', 'client-1'];
const PASSPHRASE = 'correct horse battery staple', THEIR_PASSPHRASE = 'another horse battery staple';
const OURS = { recipient: 'age1pqours', signing: 'b3Vycw==' }, THEIRS = { recipient: 'age1pqtheirs', signing: 'dGhlaXJz' };
const KEY = 'kydrive-vault-key:u1', PENDING = 'kydrive-vault-recovery-pending:u1';
const SENTENCE = /^Another browser set up encryption for your account first/;
let kek: CachedKek;

beforeEach(async () => {
  fake = new FakeVault(); fake.nextKey = OURS;
  localStorage.clear(); resetVaultSession(); keyring.setKeyringScope(null); keyring.setLanding(null);
  vi.stubGlobal('fetch', fake.fetch);
  locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
  kek = { scope: SCOPE, keyring_version: 'r1', key_version: 1, kek: await crypto.subtle.importKey('raw', new Uint8Array(32).fill(7), 'HKDF', false, ['deriveKey', 'deriveBits']), cachedAt: Date.now() };
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

const hosted = () => { keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null }); };
const approve = (body: Record<string, string>) => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json());
const approvals = () => fake.requests.filter(r => r.url === '/api/devices/approve').length;
const archives = () => Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-archive:u1:')).map(k => JSON.parse(localStorage.getItem(k)!) as { key: string; pending: string });
const openKey = () => fake.bridge.call('publicKey');

// session is a page of its own: a tab, or the browser that wins.
function session(page: FakeVault, withKeyring: boolean) {
  const s = new VaultSession('u1', config, page.bridge);
  if (withKeyring) s.useKeyring(keyring.wrapFor(kek));
  return s;
}
// theirSetup is another browser's whole setup: its own storage and locks, the same server.
async function theirSetup(withKeyring: boolean) {
  const ours = { ...localStorage }, ourLocks = locks, ourFetch = fetch, asked = approvals();
  localStorage.clear(); locks = new FakeLocks(); vi.stubGlobal('fetch', fake.fetch);
  const page = fake.tab(); page.nextKey = THEIRS;
  const s = session(page, withKeyring);
  await s.link(approve);
  if (withKeyring) await s.createKeyHosted(); else await s.createKey(THEIR_PASSPHRASE);
  expect(fake.keys.get('u1')).toEqual(THEIRS);
  localStorage.clear(); for (const [k, v] of Object.entries(ours)) localStorage.setItem(k, v);
  locks = ourLocks; vi.stubGlobal('fetch', ourFetch);
  return approvals() - asked;
}
// quicker lets the other browser finish just before this one's registration arrives.
function quicker(withKeyring: boolean) {
  let done = false;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (!done && String(input) === '/api/vault-recovery' && init?.method === 'POST') { done = true; await theirSetup(withKeyring); }
    return fake.fetch(input, init);
  });
}
// page shows a workspace of its own each time: a vault is made for one at most once per page.
function page() {
  const bound = vi.fn();
  render(<EncryptedDrive workspace={{ id: crypto.randomUUID(), name: 'Mine', kind: 'personal', role: 'manager', quota: 1, used: 0, vault: '' } as unknown as Workspace} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
  return bound;
}
const reload = () => { cleanup(); resetVaultSession(); fake.newPage(); };
const type = (label: string, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const press = async (name: string) => fireEvent.click(await screen.findByRole('button', { name }));

it('hosted: the second of two browsers archives its key, opens the account\'s, and does so after a reload', async () => {
  hosted(); quicker(true);
  const bound = page();
  await waitFor(() => expect(bound).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);
  expect(fake.keys.get('u1')).toEqual(THEIRS);
  expect(approvals()).toBe(3); // theirs, and this browser once more
  expect(archives()).toHaveLength(1);
  expect(archives()[0].key).not.toBe(localStorage.getItem(KEY));
  expect(archives()[0].pending).toBeTruthy();
  expect(localStorage.getItem(PENDING)).toBeNull();

  reload();
  const again = page();
  await waitFor(() => expect(again).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);
  expect(approvals()).toBe(3);
  expect(archives()).toHaveLength(1);
});

it('hosted: a browser that was left with its own key opens the account\'s at the next visit', async () => {
  hosted();
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/vault-recovery' ? Response.json({ error: 'busy' }, { status: 503 }) : fake.fetch(input, init));
  page();
  await waitFor(() => expect(localStorage.getItem(PENDING)).toBeTruthy());
  await screen.findByText(/busy/);
  reload(); vi.stubGlobal('fetch', fake.fetch);
  await theirSetup(true);
  const bound = page();
  await waitFor(() => expect(bound).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);
  expect(archives()).toHaveLength(1);
});

it('hosted: keeps its archived key when the account\'s copy does not open, and tries only once for a page', async () => {
  hosted(); quicker(true);
  fake.badRecoveryCopy = true;
  const bound = page();
  expect(await screen.findByText(/Could not open the recovery copy/)).toBeTruthy();
  expect(bound).not.toHaveBeenCalled();
  expect(archives()).toHaveLength(1);
  expect(localStorage.getItem(KEY)).toBeNull();
  expect(approvals()).toBe(3);
  fake.badRecoveryCopy = false;
  reload();
  const again = page();
  await waitFor(() => expect(again).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);
  expect(archives()).toHaveLength(1);
});

it('self-hosted: the second of two browsers archives its key and asks for the recovery key', async () => {
  quicker(false);
  const bound = page();
  await press('Set up encryption');
  await screen.findByLabelText('Passphrase again');
  type('Passphrase', PASSPHRASE); type('Passphrase again', PASSPHRASE);
  await press('Create encryption key');
  expect(await screen.findByRole('heading', { name: 'Restore your encryption key' })).toBeTruthy();
  expect(screen.getByText(SENTENCE)).toBeTruthy();
  expect(archives()).toHaveLength(1);
  expect(localStorage.getItem(KEY)).toBeNull();
  type('Recovery key', RECOVERY); type('Passphrase', PASSPHRASE); type('Passphrase again', PASSPHRASE);
  await press('Restore key');
  await waitFor(() => expect(bound).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);

  reload();
  const again = page();
  type(await screen.findByLabelText('Passphrase').then(() => 'Passphrase'), PASSPHRASE);
  await press('Unlock');
  await waitFor(() => expect(again).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);
  expect(archives()).toHaveLength(1);
});

it('self-hosted: makes no key when another browser registered one while the passphrase was typed', async () => {
  page();
  await press('Set up encryption');
  await screen.findByLabelText('Passphrase again');
  await theirSetup(false);
  type('Passphrase', PASSPHRASE); type('Passphrase again', PASSPHRASE);
  await press('Create encryption key');
  expect(await screen.findByRole('heading', { name: 'Restore your encryption key' })).toBeTruthy();
  expect(screen.getByText(SENTENCE)).toBeTruthy();
  expect(archives()).toHaveLength(0);
  expect(approvals()).toBe(2); // this browser's link takes the account's key
  expect(localStorage.getItem(KEY)).toBeNull();
});

// A browser that an earlier version left with its own key is told at the next unlock.
it('self-hosted: a browser that was left with its own key asks for the recovery key at the next unlock', async () => {
  const s = session(fake, false);
  await s.link(approve);
  fake.failRecoveryPost = true;
  await expect(s.createKey(PASSPHRASE)).rejects.toThrow();
  reload();
  await theirSetup(false);
  page();
  await screen.findByLabelText('Passphrase');
  type('Passphrase', PASSPHRASE);
  await press('Unlock');
  expect(await screen.findByRole('heading', { name: 'Restore your encryption key' })).toBeTruthy();
  expect(screen.getByText(SENTENCE)).toBeTruthy();
  expect(archives()).toHaveLength(1);
});

// twoTabs has two tabs of one browser link and look before either makes a key.
async function twoTabs(withKeyring: boolean) {
  const second = fake.tab(); second.nextKey = THEIRS;
  const tabs = [session(fake, withKeyring), session(second, withKeyring)];
  for (const t of tabs) expect(await t.link(approve)).toBe('new');
  // The first registration is slow, so the second tab always comes while it is under way.
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input) === '/api/vault-recovery' && init?.method === 'POST') await new Promise(r => setTimeout(r, 30));
    return fake.fetch(input, init);
  });
  return { a: tabs[0], b: tabs[1], keyOf: () => second.bridge.call('publicKey') };
}

it('hosted: two tabs at the first visit make one key between them', async () => {
  const { a, b, keyOf } = await twoTabs(true);
  await Promise.all([a.createKeyHosted(), b.createKeyHosted()]);
  expect([openKey(), keyOf(), fake.keys.get('u1')]).toEqual([OURS, OURS, OURS]);
  expect(fake.recoveryPosts).toHaveLength(1);
  expect(archives()).toHaveLength(0);
  expect(localStorage.getItem(PENDING)).toBeNull();
  fake.newPage(); hosted();
  const bound = page();
  await waitFor(() => expect(bound).toHaveBeenCalled());
  expect(openKey()).toEqual(OURS);
});

it('self-hosted: two tabs at the first visit make one key and show the same recovery key', async () => {
  const { a, b, keyOf } = await twoTabs(false);
  expect(await Promise.all([a.createKey(PASSPHRASE), b.createKey(PASSPHRASE)])).toEqual([RECOVERY, RECOVERY]);
  expect([openKey(), keyOf(), fake.keys.get('u1')]).toEqual([OURS, OURS, OURS]);
  expect(new Set(fake.recoveryPosts).size).toBe(1);
  a.recoverySaved();
  expect(await b.finish()).toBeNull();
  fake.newPage();
  const next = session(fake, false);
  expect(await next.unlock(PASSPHRASE)).toBeNull();
  expect(openKey()).toEqual(OURS);
});

it('self-hosted: a second tab with another passphrase is asked for the first one\'s', async () => {
  const { a, b, keyOf } = await twoTabs(false);
  const [first, second] = await Promise.allSettled([a.createKey(PASSPHRASE), b.createKey(THEIR_PASSPHRASE)]);
  expect(first).toMatchObject({ status: 'fulfilled', value: RECOVERY });
  expect(second.status === 'rejected' && second.reason).toBeInstanceOf(KeyHere);
  expect(await b.unlock(PASSPHRASE)).toBe(RECOVERY);
  expect([openKey(), keyOf(), fake.keys.get('u1')]).toEqual([OURS, OURS, OURS]);
});

it('self-hosted: the page of the second tab shows the unlock form and opens with the first one\'s passphrase', async () => {
  const bound = page();
  await press('Set up encryption');
  await screen.findByLabelText('Passphrase again');
  const other = fake.tab(); other.nextKey = THEIRS;
  const s = session(other, false);
  await s.link(approve);
  await s.createKey(THEIR_PASSPHRASE); s.recoverySaved();
  type('Passphrase', PASSPHRASE); type('Passphrase again', PASSPHRASE);
  await press('Create encryption key');
  expect(await screen.findByRole('heading', { name: 'Unlock encrypted files' })).toBeTruthy();
  expect(screen.getByText('This browser already has an encryption key. Enter the passphrase you chose for it.')).toBeTruthy();
  type('Passphrase', THEIR_PASSPHRASE);
  await press('Unlock');
  await waitFor(() => expect(bound).toHaveBeenCalled());
  expect(openKey()).toEqual(THEIRS);
  expect(archives()).toHaveLength(0);
});

it.each([true, false])('two tabs left with a key that never became the account\'s both open the account\'s (hosted %s)', async withKeyring => {
  const first = session(fake, withKeyring);
  await first.link(approve);
  fake.failRecoveryPost = true;
  await expect(withKeyring ? first.createKeyHosted() : first.createKey(PASSPHRASE)).rejects.toThrow();
  fake.newPage();
  await theirSetup(withKeyring);
  const second = fake.tab(), tabs = [session(fake, withKeyring), session(second, withKeyring)];
  const open = async (s: VaultSession) => {
    try { await (withKeyring ? s.unlockHosted() : s.unlock(PASSPHRASE)); } catch (e) {
      expect(await s.giveWay(e)).toBe(true);
      expect(s.isUnlocked()).toBe(false);
      expect(await s.giveWay(e)).toBe(false); // once for a page
      if (s.hasKey()) await (withKeyring ? s.unlockHosted() : s.unlock(PASSPHRASE));
      else { await s.link(approve); await (withKeyring ? s.restoreHosted() : s.restore(RECOVERY, PASSPHRASE)); }
    }
  };
  await Promise.all(tabs.map(open));
  expect([openKey(), second.bridge.call('publicKey')]).toEqual([THEIRS, THEIRS]);
  expect(archives()).toHaveLength(1);
  fake.newPage();
  await open(session(fake, withKeyring));
  expect(openKey()).toEqual(THEIRS);
});

// The server took this browser's key, and another device replaced it before the reply.
it('never goes on with a key that was replaced while its recovery key was registered', async () => {
  const s = session(fake, false);
  await s.link(approve);
  await s.createKey(PASSPHRASE);
  reload();
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input) === '/api/vault-recovery' && init?.method === 'POST') fake.keys.set('u1', THEIRS);
    return fake.fetch(input, init);
  });
  const next = session(fake, false);
  await expect(next.unlock(PASSPHRASE)).rejects.toThrow('does not match this browser');
  expect(localStorage.getItem(PENDING)).toBeTruthy();
});

it('needs the browser\'s locks to set up encryption', async () => {
  const s = session(fake, false);
  await s.link(approve);
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => undefined });
  await expect(s.createKey(PASSPHRASE)).rejects.toThrow(/Use a current browser/);
  expect(localStorage.getItem(KEY)).toBeNull();
});

it.each([[503], [429]])('self-hosted: "Create encryption key" goes on with the same key after a %s, without a reload', async status => {
  const bound = page();
  await press('Set up encryption');
  await screen.findByLabelText('Passphrase again');
  let refuse = true;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) =>
    refuse && String(input) === '/api/vault-recovery' ? Response.json({ error: 'The server is busy' }, { status }) : fake.fetch(input, init));
  type('Passphrase', PASSPHRASE); type('Passphrase again', PASSPHRASE);
  await press('Create encryption key');
  expect(await screen.findByText('The server is busy')).toBeTruthy();
  const saved = localStorage.getItem(KEY);
  expect(saved).toBeTruthy();
  refuse = false;
  await press('Create encryption key');
  expect((await screen.findByLabelText('Recovery key')).textContent).toBe(RECOVERY);
  expect(localStorage.getItem(KEY)).toBe(saved);
  expect(fake.keys.get('u1')).toEqual(OURS);
  expect(approvals()).toBe(1);
  await press('I saved my recovery key');
  await waitFor(() => expect(bound).toHaveBeenCalled());
});

// The recovery key was registered without the keyring and never confirmed. The server adds nothing to a
// record it has, so the browser follows it with a rotated one, and another browser restores from that,
// also when an answer was lost or the server was busy in between.
it.each([
  ['at once', undefined], ['after the rotation\'s answer was lost', 'POST'], ['after the look for the envelope was refused', 'GET'],
] as const)('an unconfirmed recovery key goes under the account key when a browser with a passphrase moves to it, %s', async (_, cut) => {
  const s = session(fake, false);
  await s.link(approve);
  expect(await s.createKey(PASSPHRASE)).toBe(RECOVERY);
  expect(fake.recoveryBody!.keyring_envelope).toBeUndefined();
  fake.newPage();
  const moved = session(fake, true);
  expect(moved.needsPassphrase()).toBe(true);
  let posts = 0, over = false;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input) !== '/api/vault-recovery' || over) return fake.fetch(input, init);
    if (init?.method === 'POST') { const r = await fake.fetch(input, init); if (++posts === 2 && cut === 'POST') { over = true; throw new TypeError('network'); } return r; }
    if (cut !== 'GET') return fake.fetch(input, init);
    over = true;
    return Response.json({ error: 'Too many attempts' }, { status: 429 });
  });
  if (cut === 'POST') await expect(moved.adoptPassphrase(PASSPHRASE)).rejects.toThrow();
  else expect(await moved.adoptPassphrase(PASSPHRASE)).toBeNull();
  if (cut) {
    expect(localStorage.getItem(PENDING)).toBeTruthy();
    fake.newPage();
    await session(fake, true).unlockHosted();
  }
  expect(localStorage.getItem(PENDING)).toBeNull();
  expect(fake.recoveryBody!.keyring_envelope).toBeTruthy();
  const records = fake.recoveryPosts.map(r => (JSON.parse(r) as { record: { sequence: number } }).record.sequence);
  expect([...new Set(records)]).toEqual([1, 2]); // one rotation, however often it was asked
  localStorage.clear(); fake.newPage();
  const other = session(fake, true);
  expect(await other.link(approve)).toBe('existing');
  await other.restoreHosted();
  expect(openKey()).toEqual(OURS);
});

it('a registration whose answer was lost is not followed by a rotation when it carried the envelope', async () => {
  const s = session(fake, true);
  await s.link(approve);
  fake.loseRecoveryReply = true;
  await expect(s.createKeyHosted()).rejects.toThrow();
  fake.newPage();
  await session(fake, true).unlockHosted();
  expect(localStorage.getItem(PENDING)).toBeNull();
  expect(fake.recoveryPosts.map(r => (JSON.parse(r) as { record: { sequence: number } }).record.sequence)).toEqual([1, 1]);
});
