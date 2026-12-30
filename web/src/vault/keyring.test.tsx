import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { FakeVault, RECOVERY, installLocks, seal, sealedFor } from './fake.test-support';
import { lockVaultSession, resetVaultSession } from './client';
import { toBase64 } from './bridge';
import { signInAfresh } from './signin';
import { askForHelp } from '../brand';
import { encodeBytes, handoffTranscript, openEnvelope } from '../ky-ui/keyring.js';
import type { CachedKek, HandoffBinding, KeyringStore, SeedRow } from '../ky-ui/keyring.js';
import type { Workspace } from '../pages/drive/client';
import type { ReactNode } from 'react';

// The in-memory store stands in for IndexedDB; every other keyring function is the real one.
type Kept = CachedKek & { until: number };
const mem = { seeds: new Map<string, SeedRow>(), kek: undefined as CachedKek | undefined, old: undefined as Kept | undefined };
const store: KeyringStore = {
  putSeed: async row => { mem.seeds.set(row.keyring_pk, row); },
  getSeed: async pk => mem.seeds.get(pk),
  deleteSeed: async pk => { mem.seeds.delete(pk); },
  purgeSeeds: async now => { for (const [pk, row] of mem.seeds) if (row.expiresAt <= now) mem.seeds.delete(pk); },
  putKek: async record => { mem.kek = record; },
  getKek: async () => mem.kek,
  deleteKek: async () => { mem.kek = undefined; },
};
// The key of a sign-in that ran out has a store of its own.
const oldStore: KeyringStore = { ...store, putKek: async record => { mem.old = record as Kept; }, getKek: async () => mem.old, deleteKek: async () => { mem.old = undefined; } };
vi.mock('../ky-ui/keyring.js', async original => ({ ...await original<typeof import('../ky-ui/keyring.js')>(), openKeyringStore: (app: string) => app === 'kydrive' ? store : oldStore }));

let fake: FakeVault;
vi.mock('./bridge', async original => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive } = await import('./EncryptedDrive');
const keyring = await import('./keyring');

const ISSUER = 'https://id.example.test';
const SCOPE = [ISSUER, 'org-a', 'sub-1', 'client-1'];
const RING = '0b6f2c6e-1d1a-4f5b-8f55-3d6d6b7d9a11';
const SUBKEY = Uint8Array.from({ length: 32 }, (_, i) => 0xa0 + i);
const config = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const ws = (): Workspace => ({ id: 'w1', name: 'Mine', kind: 'personal', role: 'manager', quota: 1, used: 0, vault: '' } as unknown as Workspace);
const hex = (b: Uint8Array) => Array.from(b, x => x.toString(16).padStart(2, '0')).join('');
const encodings = (b: Uint8Array) => [toBase64(b), toBase64(b).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, ''), hex(b)];

type Spy = { url: string; method: string; headers: string; body: string };
let spy: Spy[];
let sealed: Uint8Array;
let expected: { info: Uint8Array; aad: Uint8Array } | null;

function bridgeWithXWing() {
  const real = fake.bridge.call;
  fake.bridge.call = <T,>(action: string, input?: unknown): T => {
    if (action === 'xwingGenerate') return { Seed: toBase64(crypto.getRandomValues(new Uint8Array(32))), PublicKey: toBase64(crypto.getRandomValues(new Uint8Array(1216))) } as T;
    if (action === 'xwingOpen') {
      const i = input as { Seed: string; Info: string; AAD: string; Packet: string };
      // As AEAD: only the packet sealed for this transcript opens.
      if (!expected || i.Info !== toBase64(expected.info) || i.AAD !== toBase64(expected.aad) || i.Packet !== toBase64(sealed)) throw new Error('open failed');
      return toBase64(SUBKEY) as T;
    }
    return real<T>(action, input);
  };
}

const binding = (over: Partial<HandoffBinding> = {}): HandoffBinding => ({ issuer: ISSUER, org_id: 'org-a', user_id: 'sub-1', client_id: 'client-1', redirect_uri: `${location.origin}/api/sso/kysignon/callback`, code: 'code-1', nonce: 'nonce-1', keyring_pk: keyring.pendingKeyForTest() ?? '', ...over });

// beginReturn plays KyIdentity: a started handoff, a claimable binding, and a fragment on the address bar.
async function beginReturn(opts: { fragment?: boolean; kh_pk?: string; claim?: number; noScope?: boolean; tamper?: Partial<HandoffBinding> } = {}) {
  await keyring.startSignInForTest();
  const pk = sessionStorage.getItem('ky-keyring-pending')!;
  const real = binding({ keyring_pk: pk });
  sealed = new Uint8Array(1169).fill(7); sealed[0] = 1;
  expected = handoffTranscript(real, { kh_kv: 1, kh_rv: RING });
  const served = { ...real, ...opts.tamper };
  const claim = vi.fn(async () => opts.claim === 404 ? new Response('{}', { status: 404 }) : new Response(JSON.stringify(served), { status: 200 }));
  const inner = fake.fetch;
  vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    spy.push({ url, method: init?.method ?? 'GET', headers: JSON.stringify(init?.headers ?? {}), body: typeof init?.body === 'string' ? init.body : '' });
    if (url === '/api/auth/sso/keyring-binding') return claim();
    if (url === '/api/auth/me') return new Response(JSON.stringify(opts.noScope ? {} : { keyring_scope: SCOPE }), { status: 200 });
    if (url === '/api/sso/kysignon/start') return new Response(JSON.stringify({ url: `${ISSUER}/authorize?keyring_pk=${pk}&x=1` }), { status: 200 });
    return inner(input, init);
  });
  if (opts.fragment !== false) history.replaceState(null, '', `/#kh=${encodeBytes(sealed)}&kh_pk=${encodeURIComponent(opts.kh_pk ?? 'xwing:1')}&kh_kv=1&kh_rv=${RING}`);
  return { pk, claim };
}

beforeEach(() => {
  installLocks();
  fake = new FakeVault(); bridgeWithXWing();
  spy = []; mem.seeds.clear(); mem.kek = undefined; mem.old = undefined;
  localStorage.clear(); sessionStorage.clear(); resetVaultSession(); keyring.setKeyringScope(null); keyring.setLanding(null);
  history.replaceState(null, '', '/');
  vi.stubGlobal('fetch', fake.fetch);
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe('keyring sign-in', () => {
  it('starts by POST with the public key, and checks the authorize URL before leaving', async () => {
    const fetched: string[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => { fetched.push(`${init?.method ?? 'GET'} ${String(input)}`); return new Response(JSON.stringify({ url: `${ISSUER}/authorize?keyring_pk=${[...mem.seeds.keys()][0]}` }), { status: 200 }); });
    const go = vi.fn();
    await keyring.startSignIn('/?view=files#/settings/devices', ISSUER, false, go);
    expect(fetched).toEqual(['POST /api/sso/kysignon/start']);
    expect(sessionStorage.getItem('ky-keyring-return-hash')).toBe('#/settings/devices');
    expect(go).toHaveBeenCalledWith(expect.stringMatching(/^https:\/\/id\.example\.test\/authorize\?keyring_pk=/));
    expect(fetched[0]).not.toContain('keyring_pk');
  });

  it.each([
    ['another origin', () => `https://evil.example.test/authorize?keyring_pk=${[...mem.seeds.keys()][0]}`],
    ['another keyring_pk', () => `${ISSUER}/authorize?keyring_pk=${'A'.repeat(1622)}`],
    ['no keyring_pk', () => `${ISSUER}/authorize`],
  ])('aborts on an authorize URL with %s', async (_name, url) => {
    vi.stubGlobal('fetch', async () => new Response(JSON.stringify({ url: url() }), { status: 200 }));
    const go = vi.fn();
    await expect(keyring.startSignIn('/', ISSUER, false, go)).rejects.toMatchObject({ code: 'invalid_authorize_url' });
    expect(go).not.toHaveBeenCalled();
  });

  it.each(['https://evil.example.test/', '//evil.example.test/', '/\\evil.example.test'])('refuses returnTo %s before any request', async back => {
    const fetched = vi.fn();
    vi.stubGlobal('fetch', fetched);
    await expect(keyring.startSignIn(back, ISSUER)).rejects.toMatchObject({ code: 'invalid_return_to' });
    expect(fetched).not.toHaveBeenCalled();
  });

  it('restores the return fragment once the handoff landed, and never a #kh= look-alike', async () => {
    sessionStorage.setItem('ky-keyring-return-hash', '#/settings/devices');
    await beginReturn();
    await keyring.landKeyring();
    expect(location.hash).toBe('#/settings/devices');
    expect(sessionStorage.getItem('ky-keyring-return-hash')).toBeNull();
  });

  it('opens the handoff, strips #kh=, caches a non-extractable key and keeps the subkey off the network and out of storage', async () => {
    const { pk } = await beginReturn();
    const landing = await keyring.landKeyring();
    expect(landing?.error).toBeNull();
    expect(location.hash).toBe('');
    expect(landing?.kek?.kek.extractable).toBe(false);
    expect(mem.kek).toBe(landing?.kek);
    expect(mem.seeds.has(pk)).toBe(false);
    expect(sessionStorage.getItem('ky-keyring-pending')).toBeNull();
    const everything = JSON.stringify(spy) + JSON.stringify({ ...localStorage }) + JSON.stringify({ ...sessionStorage });
    for (const e of encodings(SUBKEY)) expect(everything).not.toContain(e);
    expect(everything).not.toContain('kh=');
  });

  it('landing from a restarted sign-in keeps the one-restart limit', async () => {
    sessionStorage.setItem('ky-keyring-retried', '1');
    await beginReturn();
    expect((await keyring.landKeyring())?.error).toBeNull();
    expect(keyring.restartOnce()).toBe(false);
    keyring.restartDone();
    expect(keyring.restartOnce()).toBe(true);
  });

  it('reads a handoff only for the exact scope, and drops a cache of another account', async () => {
    await beginReturn();
    keyring.setKeyringScope(SCOPE);
    keyring.setLanding(await keyring.landKeyring());
    keyring.setLanding(null); // a reload: no fragment, so the cache serves
    expect((await keyring.currentKek()).kek).toBe(mem.kek);
    keyring.setKeyringScope([ISSUER, 'org-a', 'someone-else', 'client-1']);
    expect((await keyring.currentKek()).kek).toBeNull();
    expect(mem.kek).toBeUndefined();
  });

  it.each([
    ['a downgraded kh_pk', { kh_pk: 'xwing:0' }, 'downgrade_refused'],
    ['a replayed binding', { claim: 404 }, 'binding_expired'],
    ['an altered coordinate', { tamper: { code: 'code-2' } }, 'decrypt_failed'],
    ['another client', { tamper: { client_id: 'client-2' } }, 'decrypt_failed'],
    ['a session with no keyring scope', { noScope: true }, 'decrypt_failed'],
    ['no fragment (continue without a key)', { fragment: false }, 'continued_without_key'],
  ] as const)('refuses %s, wipes the seed and never unlocks', async (_name, opts, code) => {
    const { pk } = await beginReturn(opts);
    const landing = await keyring.landKeyring();
    expect(landing).toEqual({ kek: null, error: code });
    expect(mem.kek).toBeUndefined();
    expect(mem.seeds.has(pk)).toBe(false);
  });

  it('never replaces the cache of an earlier sign-in with a failed handoff', async () => {
    await beginReturn();
    const first = await keyring.landKeyring();
    await beginReturn({ tamper: { code: 'code-2' } });
    expect((await keyring.landKeyring())?.error).toBe('decrypt_failed');
    expect(mem.kek).toBe(first?.kek);
  });

  it('is not a keyring return without a fragment or a started sign-in', async () => {
    expect(await keyring.landKeyring()).toBeNull();
    expect(spy).toEqual([]);
  });
});

async function hostedKek(): Promise<CachedKek> {
  const kek = await crypto.subtle.importKey('raw', SUBKEY, 'HKDF', false, ['deriveKey', 'deriveBits']);
  return { scope: SCOPE, keyring_version: RING, key_version: 1, kek, cachedAt: Date.now() };
}

describe('hosted EncryptedDrive', () => {
  const open = () => render(<EncryptedDrive workspace={ws()} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
  const noPassphrase = () => {
    expect(screen.queryByLabelText(/Passphrase/)).toBeNull();
    expect(screen.queryByLabelText('Recovery key')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Set up encryption' })).toBeNull();
  };

  it('on first open creates the key and the recovery envelope with no prompt, and wraps both under the keyring key', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const created: unknown[] = [];
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'createKey' || action === 'unlock') created.push(input); return real<T>(action, input); };
    const bound = vi.fn();
    render(<EncryptedDrive workspace={ws()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    await waitFor(() => expect(bound).toHaveBeenCalled());
    noPassphrase();
    // The sealed key is under a random 32-byte secret that only a keyring envelope holds.
    const secret = created[0] as string;
    expect(secret).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(JSON.stringify({ ...localStorage })).not.toContain(secret);
    const ctx = (purpose: string) => ({ app: 'kydrive', orgId: 'org-a', userId: 'sub-1', purpose, keyVersion: 1 });
    const local = Uint8Array.from(atob(localStorage.getItem('kydrive-vault-local:u1')!), c => c.charCodeAt(0));
    expect(new TextDecoder().decode(await openEnvelope(kek.kek, ctx('local'), local))).toBe(secret);
    // The recovery identity travels as an envelope, and opens only under the right key, org, user and version.
    const envelope = Uint8Array.from(atob(fake.recoveryBody!.keyring_envelope!), c => c.charCodeAt(0));
    expect(new TextDecoder().decode(await openEnvelope(kek.kek, ctx('recovery'), envelope))).toBe(RECOVERY);
    const other = await crypto.subtle.importKey('raw', crypto.getRandomValues(new Uint8Array(32)), 'HKDF', false, ['deriveKey']);
    for (const [name, key, c] of [['key', other, ctx('recovery')], ['org', kek.kek, { ...ctx('recovery'), orgId: 'org-b' }], ['user', kek.kek, { ...ctx('recovery'), userId: 'sub-2' }], ['version', kek.kek, { ...ctx('recovery'), keyVersion: 2 }], ['purpose', kek.kek, ctx('local')]] as const) {
      await expect(openEnvelope(key, c, envelope), name).rejects.toMatchObject({ code: 'decrypt_failed' });
    }
    // Nothing the server sees holds the subkey, the secret or the recovery identity.
    const sent = JSON.stringify(fake.requests.map(r => ({ u: r.url, h: r.headers, b: new TextDecoder().decode(r.body) })));
    for (const e of [...encodings(SUBKEY), secret]) expect(sent).not.toContain(e);
    expect(sent).not.toContain(RECOVERY);
    expect(kek.kek.extractable).toBe(false);
  });

  it('opens again after a reload from the cached key alone, and on a new browser from the server envelope', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const bound = vi.fn();
    render(<EncryptedDrive workspace={ws()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    await waitFor(() => expect(bound).toHaveBeenCalled());
    cleanup(); resetVaultSession(); fake.locked = true;

    // Reload: no fragment, the cache is all there is.
    keyring.setLanding(null); mem.kek = kek;
    const unlocked: unknown[] = [];
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'unlock') unlocked.push(input); return real<T>(action, input); };
    open();
    await waitFor(() => expect(unlocked.length).toBe(1));
    noPassphrase();

    // A new browser: empty storage, the account's key already enrolled, and the recovery key is not typed.
    cleanup(); resetVaultSession(); localStorage.clear(); fake.locked = true;
    const restored: unknown[] = [];
    fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'recoveryRestore') restored.push(input); return real<T>(action, input); };
    open();
    await waitFor(() => expect(restored.length).toBe(1));
    expect((restored[0] as { Recovery: string }).Recovery).toBe(RECOVERY);
    noPassphrase();
    await waitFor(() => expect(localStorage.getItem('kydrive-vault-key:u1')).toBeTruthy());
  });

  it('a browser set up with a passphrase before the keyring asks for it once, then keeps it under the keyring key', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    localStorage.setItem('kydrive-vault-key:u1', sealedFor('the old passphrase')); fake.locked = true;
    const unlocked: unknown[] = [];
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'unlock') unlocked.push(input); return real<T>(action, input); };
    const bound = vi.fn();
    render(<EncryptedDrive workspace={ws()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    const field = await screen.findByLabelText(/Passphrase/);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBeNull();
    fireEvent.change(field, { target: { value: 'the old passphrase' } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect((unlocked[0] as { Passphrase: string }).Passphrase).toBe('the old passphrase');
    // The passphrase is now held by a keyring envelope, not stored in the clear.
    const env = Uint8Array.from(atob(localStorage.getItem('kydrive-vault-local:u1')!), c => c.charCodeAt(0));
    expect(new TextDecoder().decode(await openEnvelope(kek.kek, { app: 'kydrive', orgId: 'org-a', userId: 'sub-1', purpose: 'local', keyVersion: 1 }, env))).toBe('the old passphrase');
    expect(JSON.stringify({ ...localStorage })).not.toContain('the old passphrase');
  });

  // Each render gets its own workspace: a vault is created for a workspace at most once per page.
  const fresh = () => ({ ...ws(), id: crypto.randomUUID() });
  // clockWrongAt answers the requests that match as the server does while this computer's clock is off.
  const clockWrongAt = (at: (url: string, method: string) => boolean) => vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) =>
    at(String(input), init?.method ?? 'GET') ? Response.json({ error: 'device_clock' }, { status: 401 }) : fake.fetch(input, init));
  const tryAgain = async () => fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));

  it.each([
    ['looking up its key', (url: string, method: string) => method === 'GET' && url === '/api/vault-keys/u1'],
    ['registering the recovery key', (url: string, method: string) => method === 'POST' && url === '/api/vault-recovery'],
  ])('finishes a setup that the clock stopped at %s, with the same key and no prompt', async (_, at) => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const made = vi.spyOn(fake.bridge, 'call'), bound = vi.fn();
    clockWrongAt(at);
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    await tryAgain();
    expect(await screen.findByText(/Your computer's clock is wrong/)).toBeTruthy();
    expect(bound).not.toHaveBeenCalled();
    vi.stubGlobal('fetch', fake.fetch);
    await tryAgain();
    await waitFor(() => expect(bound).toHaveBeenCalled());
    noPassphrase();
    expect(made.mock.calls.filter(([action]) => action === 'createKey')).toHaveLength(1);
    expect(fake.requests.filter(r => r.url === '/api/devices/approve')).toHaveLength(1);
    expect(fake.keys.has('u1')).toBe(true);
    expect(fake.recoveryBody!.keyring_envelope).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-recovery-pending:u1')).toBeNull();
  });

  it('keeps an old passphrase under the keyring key although the clock stopped the rest of its setup', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    localStorage.setItem('kydrive-vault-key:u1', sealedFor('the old passphrase')); localStorage.setItem('kydrive-vault-recovery-pending:u1', '1'); fake.locked = true;
    const bound = vi.fn();
    clockWrongAt(url => url.startsWith('/api/vault-keys'));
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: 'the old passphrase' } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/Your computer's clock is wrong/)).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBeTruthy();
    vi.stubGlobal('fetch', fake.fetch);
    await tryAgain();
    await waitFor(() => expect(bound).toHaveBeenCalled());
    noPassphrase();
    expect(fake.recoveryBody!.keyring_envelope).toBeTruthy();
  });

  it('opens the drive after an old passphrase, with no recovery key to save', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    localStorage.setItem('kydrive-vault-key:u1', sealedFor('the old passphrase')); localStorage.setItem('kydrive-vault-recovery-pending:u1', '1'); fake.locked = true;
    const bound = vi.fn();
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: 'the old passphrase' } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(screen.queryByText(/recovery key/i)).toBeNull();
    expect(fake.recoveryBody!.keyring_envelope).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-recovery-pending:u1')).toBeNull();
  });

  it('stays locked, writing nothing, without a key (continue without encryption key, failed or expired handoffs)', async () => {
    for (const error of ['continued_without_key', 'binding_expired', 'seed_missing', 'decrypt_failed', 'downgrade_refused', 'storage_unavailable'] as const) {
      cleanup(); resetVaultSession(); fake.requests.length = 0; mem.kek = undefined;
      // A refused key is never replaced by an older cache; any other failure with no cache has no key at all.
      if (error === 'decrypt_failed') mem.kek = await hostedKek();
      keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek: null, error });
      open();
      expect(await screen.findByRole('button', { name: /^Unlock with / })).toBeTruthy();
      noPassphrase();
      expect(fake.requests.filter(r => r.method !== 'GET')).toEqual([]);
      expect(localStorage.getItem('kydrive-vault-key:u1')).toBeNull();
    }
  });

  it('runs no hosted flow without a keyring scope: the passphrase screens are unchanged', async () => {
    open();
    expect(await screen.findByRole('button', { name: 'Set up encryption' })).toBeTruthy();
  });

  it('signs in again once when the first write is refused, then stops on a message', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const starts = vi.fn(async () => new Response(JSON.stringify({ url: `${ISSUER}/authorize?keyring_pk=${[...mem.seeds.keys()][0]}` }), { status: 200 }));
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/sso/kysignon/start') return starts();
      if (String(input) === '/api/devices/approve') return new Response(JSON.stringify({ error: 'no' }), { status: 500, headers: { 'Content-Type': 'application/json' } });
      return fake.fetch(input, init);
    });
    open();
    await waitFor(() => expect(starts).toHaveBeenCalledTimes(1));
    cleanup(); resetVaultSession();
    open();
    expect(await screen.findByText(/no/)).toBeTruthy();
    expect(starts).toHaveBeenCalledTimes(1);
    // Landing from the restart must not forget it: only a successful write does.
    expect(sessionStorage.getItem('ky-keyring-retried')).toBe('1');
    expect(fake.requests.filter(r => r.method !== 'GET' && r.url !== '/api/devices/approve')).toEqual([]);
  });

  it('forgets the cached key when the session is gone (back-channel logout) and at sign-out', async () => {
    mem.kek = await hostedKek();
    localStorage.setItem('kydrive-vault-upload:u1:v:x', 'y');
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL) => Response.json(
      String(input) === '/api/settings?sso_route=1' ? { sso_required: true, sso_enabled: true, keyring_issuer: ISSUER } : { authenticated: false },
    )));
    const { App } = await import('../App');
    render(<App />);
    await waitFor(() => expect(mem.kek).toBeUndefined());
    expect(localStorage.getItem('kydrive-vault-upload:u1:v:x')).toBeNull(); // where an unfinished upload belongs
  });

  it('keeps the cached key, the keyring scope and the session when the server cannot check it, and offers a retry', async () => {
    mem.kek = await hostedKek();
    const kept = mem.kek;
    keyring.setKeyringScope(SCOPE);
    const fetcher = vi.fn(async (input: RequestInfo | URL) => String(input) === '/api/auth/me'
      ? Response.json({ error: 'unavailable', code: 'unavailable' }, { status: 503 })
      : Response.json({ sso_required: true, sso_enabled: true, keyring_issuer: ISSUER }));
    vi.stubGlobal('fetch', fetcher);
    const { App } = await import('../App');
    render(<App />);
    expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Try again' })).toBeTruthy();
    expect(mem.kek).toBe(kept);
    expect(keyring.keyringScope()).toEqual(SCOPE);
    expect(fetcher.mock.calls.map(([u]) => String(u))).not.toContain('/api/auth/logout');
  });

  it('does not send an unavailable first write back through sign-in', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const starts = vi.fn(async () => new Response('{}', { status: 200 }));
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/sso/kysignon/start') return starts();
      if (String(input) === '/api/devices/approve') return new Response(JSON.stringify({ error: 'KyDrive is temporarily unavailable; try again', code: 'unavailable' }), { status: 503, headers: { 'Content-Type': 'application/json' } });
      return fake.fetch(input, init);
    });
    open();
    expect(await screen.findByText(/temporarily unavailable/)).toBeTruthy();
    expect(starts).not.toHaveBeenCalled();
  });

  // A browser set up on this server, then reloaded after the server stopped knowing its device:
  // refuse answers signed vault requests (not the approval or token routes) until it returns null.
  async function staleBrowser(refuse: (url: string, relinked: number) => Response | null, setup: () => unknown = () => {}) {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const first = vi.fn();
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={first} onPlaintext={() => {}} />);
    await waitFor(() => expect(first).toHaveBeenCalled());
    cleanup(); resetVaultSession(); fake.locked = true; fake.requests.length = 0;
    let token = 0;
    const before = { key: localStorage.getItem('kydrive-vault-key:u1'), local: localStorage.getItem('kydrive-vault-local:u1') };
    expect(before.key).toBeTruthy(); expect(before.local).toBeTruthy();
    const calls = { approve: 0, restore: 0, create: 0, refused: 0, signIn: 0 };
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown): T => {
      if (action === 'recoveryRestore') calls.restore++;
      if (action === 'createKey') calls.create++;
      return real<T>(action, input);
    };
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/devices/approve') calls.approve++;
      if (url === '/api/sso/kysignon/start') { calls.signIn++; return new Response('{}', { status: 500 }); }
      if (url === '/api/vault-browser/token') { const r = await fake.fetch(input, init); token++; return r; }
      const refused = /^\/api\/(vaults|vault-keys|vault-recovery|vault-witness)/.test(url) ? refuse(url, token) : null;
      if (refused) { calls.refused++; fake.requests.push({ method: init?.method ?? 'GET', url, headers: {}, body: new Uint8Array() }); return refused; }
      return fake.fetch(input, init);
    });
    await setup();
    const bound = vi.fn();
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    return { calls, bound, before, relinked: () => token };
  }
  const invalid = () => new Response(JSON.stringify({ error: 'Invalid device credential' }), { status: 401, headers: { 'Content-Type': 'application/json' } });
  // A pending recovery registration: unlock finishes it, so its first signed request is at unlock.
  const PENDING = 'kydrive-vault-recovery-pending:u1', PENDING_VALUE = toBase64(new TextEncoder().encode('pending-1'));
  const seedPending = () => { localStorage.setItem(PENDING, PENDING_VALUE); };
  // untilRelinked refuses only the device this browser held before linking again.
  const untilRelinked = (answer: () => Response) => (_url: string, relinked: number) => relinked ? null : answer();

  it('links again once and restores from the keyring when the server no longer knows this browser', async () => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 1, create: 0 });
    expect(calls.refused).toBeGreaterThan(0);
    // The old device and its sealed key are replaced: the new key and its keyring-held secret exist.
    const key = localStorage.getItem('kydrive-vault-key:u1'), local = localStorage.getItem('kydrive-vault-local:u1');
    expect(key).toBeTruthy(); expect(local).toBeTruthy();
    expect(key).not.toBe(before.key); expect(local).not.toBe(before.local);
    expect(screen.queryByText(/Invalid device credential/)).toBeNull();
    noPassphrase();
    // A fresh page opens the restored drive from what was saved, with no second link.
    const vault = [...fake.records.keys()].at(-1)!;
    cleanup(); resetVaultSession(); fake.locked = true;
    const unlocked: { Sealed: string }[] = [];
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'unlock') unlocked.push(input as { Sealed: string }); return real<T>(action, input); };
    render(<EncryptedDrive workspace={{ ...fresh(), vault }} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await screen.findByRole('button', { name: 'Refresh' })).toBeTruthy();
    expect(unlocked.map(u => u.Sealed)).toEqual([key]);
    expect(calls.approve).toBe(1);
  });

  it('still links again after the clock stopped the first try', async () => {
    const { calls, bound } = await staleBrowser(untilRelinked(invalid), () => {
      const server = globalThis.fetch;
      let wrong = true;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => wrong && String(input) === '/api/vault-browser/token' ? (wrong = false, Response.json({ error: 'device_clock' }, { status: 401 })) : server(input, init));
    });
    await tryAgain();
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 2, restore: 1, create: 0, signIn: 0 });
    noPassphrase();
  });

  // Linked again already, it goes on with that link: another would add a device to the account.
  it.each([['the key is looked up', '/api/vault-keys/'], ['the recovery copy is read', '/api/vault-recovery']])('goes on with the new link when the clock stops it before %s', async (_, at) => {
    let wrong = true;
    const { calls, bound } = await staleBrowser((url, relinked) => !relinked ? invalid() : wrong && url.startsWith(at) ? Response.json({ error: 'device_clock' }, { status: 401 }) : null);
    await tryAgain();
    expect(await screen.findByText(/Your computer's clock is wrong/)).toBeTruthy();
    wrong = false;
    await tryAgain();
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 1, create: 0, signIn: 0 });
    noPassphrase();
  });

  it('links no further time when the drive then refuses the new link, although the clock stopped it before', async () => {
    let wrong = true;
    const { calls } = await staleBrowser((url, relinked) => !relinked || url.startsWith('/api/vaults') ? invalid() : wrong ? Response.json({ error: 'device_clock' }, { status: 401 }) : null);
    expect(await screen.findByText(/Your computer's clock is wrong/)).toBeTruthy();
    wrong = false;
    await tryAgain();
    expect(await screen.findByText(/could not be linked to your drive again/)).toBeTruthy();
    expect(calls).toMatchObject({ approve: 1, restore: 1, create: 0 });
  });

  it.each([['at unlock', seedPending], ['on open', () => {}]])('neither links again nor drops a key for a wrong clock, however often it tries (%s)', async (_, setup) => {
    const clock = () => Response.json({ error: 'device_clock' }, { status: 401 });
    let wrong = true;
    const { calls, bound, before } = await staleBrowser(() => wrong ? clock() : null, setup);
    for (let i = 0; i < 3; i++) {
      expect(await screen.findByText(/Your computer's clock is wrong/)).toBeTruthy();
      const asked = calls.refused;
      fireEvent.click(screen.getByRole('button', { name: 'Try again' }));
      await waitFor(() => expect(calls.refused).toBeGreaterThan(asked));
    }
    expect(calls).toMatchObject({ approve: 0, restore: 0, create: 0, signIn: 0 });
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    wrong = false;
    fireEvent.click(await screen.findByRole('button', { name: 'Try again' }));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls.approve).toBe(0);
  });

  it('gives a server that holds no key the one saved in this browser', async () => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => { fake.keys.clear(); fake.recoveryBody = null; });
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 0, create: 0, signIn: 0 });
    expect(fake.keys.get('u1')).toEqual({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
    // Its new recovery copy is under the keyring key, so another browser can restore it.
    expect(fake.recoveryBody!.keyring_envelope).toBeTruthy();
    expect(localStorage.getItem(PENDING)).toBeNull();
    expect(atob(localStorage.getItem('kydrive-vault-key:u1')!)).toBe(atob(before.key!).replace('sealed-under:', 'kept-under:'));
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-archive:u1:'))).toEqual([]);
    noPassphrase();
  });

  it('keeps the key saved here when registering it again fails', async () => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => { fake.keys.clear(); fake.recoveryBody = null; fake.failRecoveryPost = true; });
    expect(await screen.findByText('network')).toBeTruthy();
    expect(calls).toMatchObject({ approve: 1, create: 0 });
    expect(atob(localStorage.getItem('kydrive-vault-key:u1')!)).toBe(atob(before.key!).replace('sealed-under:', 'kept-under:'));
    expect(localStorage.getItem(PENDING)).toBeTruthy(); // the next unlock registers it
    expect(bound).not.toHaveBeenCalled();
  });

  it('makes a new key when the rebuilt server holds none and the saved one does not open', async () => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => {
      fake.keys.clear(); fake.recoveryBody = null; seedPending();
      const real = fake.bridge.call;
      fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'keepKey') throw new Error('Could not unlock the browser vault key'); return real<T>(action, input); };
    });
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 0, create: 1, signIn: 0 });
    expect(fake.keys.has('u1')).toBe(true);
    // The old key is never deleted on this path: it is archived, out of use, with its envelope,
    // its pending recovery registration and a timestamp.
    const archives = Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-archive:u1:'));
    expect(archives).toHaveLength(1);
    const archived = JSON.parse(localStorage.getItem(archives[0])!) as { archived_at: string; key: string; local: string; pending: string };
    expect(archived).toEqual({ archived_at: expect.any(String), key: before.key, local: before.local, pending: PENDING_VALUE });
    expect(Date.parse(archived.archived_at)).toBeGreaterThan(0);
    // The new key is in use and opens under its own keyring-held secret.
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-key:u1')).not.toBe(before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).not.toBe(before.local);
  });

  it.each([
    ['a recovery copy the recovery key does not open', () => { fake.badRecoveryCopy = true; }, 'Could not open the recovery copy'],
    ['an enrolled key other than the restored one', () => { fake.keys.set('u1', { recipient: 'age1other', signing: 'b3RoZXI=' }); }, 'The enrolled encryption key does not match this browser.'],
  ])('keeps the old key, envelope and pending recovery when restoring fails on %s', async (_name, setup, error) => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => { setup(); seedPending(); });
    expect(await screen.findByText(error)).toBeTruthy();
    expect(calls).toMatchObject({ approve: 1, restore: 1, create: 0, signIn: 0 });
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    expect(localStorage.getItem(PENDING)).toBe(PENDING_VALUE);
    expect(bound).not.toHaveBeenCalled();
  });

  it('keeps the old key, envelope and pending recovery when the restored key belongs to another account', async () => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => { fake.restoreAs = 'u2'; seedPending(); });
    expect(await screen.findByText('The recovery key belongs to another account.')).toBeTruthy();
    expect(calls).toMatchObject({ approve: 1, restore: 1, create: 0, signIn: 0 });
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    expect(localStorage.getItem(PENDING)).toBe(PENDING_VALUE);
    expect(bound).not.toHaveBeenCalled();
  });

  it('puts back the old key, envelope and pending recovery when storing the restored key fails', async () => {
    let before: { key: string | null } = { key: null };
    const write = Storage.prototype.setItem;
    // Storage fills up at the second write of the replacement (the sealed key); putting the old one back still fits.
    const full = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, k: string, v: string) {
      if (before.key !== null && k === 'kydrive-vault-key:u1' && v !== before.key) throw Object.assign(new Error('The quota has been exceeded.'), { name: 'QuotaExceededError' }); // jsdom's DOMException is no Error
      return write.call(this, k, v);
    });
    const stale = await staleBrowser(untilRelinked(invalid), () => { seedPending(); before = { key: localStorage.getItem('kydrive-vault-key:u1') }; });
    expect(await screen.findByText('The quota has been exceeded.')).toBeTruthy();
    expect(stale.calls).toMatchObject({ approve: 1, restore: 1, create: 0, signIn: 0 });
    full.mockRestore();
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(stale.before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(stale.before.local);
    expect(localStorage.getItem(PENDING)).toBe(PENDING_VALUE);
    expect(stale.bound).not.toHaveBeenCalled();
  });

  it('links again once for two refusals on one page load (at unlock, then at open)', async () => {
    // Unlock finishes the pending registration (refused); after linking again the vault is refused too.
    const { calls, bound, relinked } = await staleBrowser((url, again) => !again || url.startsWith('/api/vaults/') ? invalid() : null, seedPending);
    expect(await screen.findByText(/could not be linked to your drive again/)).toBeTruthy();
    expect(calls).toEqual({ approve: 1, restore: 1, create: 0, refused: 2, signIn: 0 });
    expect(relinked()).toBe(1);
    expect(bound).not.toHaveBeenCalled();
  });

  it.each([
    ['device_revoked with wipe:true', { error: 'device_revoked', wipe: true }],
    ['device_wipe_pending', { error: 'device_wipe_pending' }],
  ])('starts no sign-in and no link for %s at unlock (pending recovery)', async (_name, answer) => {
    const { calls, bound } = await staleBrowser(() => new Response(JSON.stringify(answer), { status: 401 }), seedPending);
    expect(await screen.findByText('This browser was removed from your account, so it cannot open encrypted files.')).toBeTruthy();
    expect(calls).toMatchObject({ approve: 0, restore: 0, create: 0, signIn: 0, refused: 1 });
    expect(sessionStorage.getItem('ky-keyring-retried')).toBeNull();
    expect(bound).not.toHaveBeenCalled();
  });

  it('links again for a device linked before request signing (device_key_required)', async () => {
    const { calls, bound } = await staleBrowser(untilRelinked(() => new Response(JSON.stringify({ error: 'device_key_required' }), { status: 401 })));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 1 });
  });

  it('shows an error, without looping, when the server refuses the new device too', async () => {
    // Every signed vault request is refused, before linking again and, for the vault, after.
    const { calls, bound, relinked } = await staleBrowser((url, again) => !again || url.startsWith('/api/vaults/') ? invalid() : null);
    // The message is set by the last catch of the whole flow, so once it shows nothing else runs.
    expect(await screen.findByText(/could not be linked to your drive again/)).toBeTruthy();
    // One refused open before linking again and one after: no third attempt, no second link.
    expect(calls).toEqual({ approve: 1, restore: 1, create: 0, refused: 2, signIn: 0 });
    expect(relinked()).toBe(1);
    expect(bound).not.toHaveBeenCalled();
  });

  // A recovery copy registered before the keyring has no envelope; an account whose key an earlier
  // version enrolled alone has no copy at all.
  it.each([['no copy under the account key', false], ['no copy', true]])('goes on with the key saved here when the server has %s', async (_, lost) => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => { fake.recoveryBody = null; fake.lostRecovery = lost; fake.recoveryPosts.length = 0; });
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 0, create: 0 });
    expect(localStorage.getItem('kydrive-vault-key:u1')).not.toBe(before.key); // the same one, sealed for the new link
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    // Only an account without a recovery key gets one, which the keyring opens.
    expect(fake.recoveryPosts).toHaveLength(lost ? 1 : 0);
    expect(!!(fake.recoveryBody as { keyring_envelope?: string } | null)?.keyring_envelope).toBe(lost);
    expect(localStorage.getItem(PENDING)).toBeNull();
    noPassphrase();
  });

  it.each([[false], [true]])('keeps the local key when neither it nor a server copy opens with the keyring key (no copy: %s)', async lost => {
    const { calls, bound, before } = await staleBrowser(untilRelinked(invalid), () => {
      fake.recoveryBody = null; fake.lostRecovery = lost;
      const real = fake.bridge.call;
      fake.bridge.call = <T,>(action: string, input?: unknown): T => { if (action === 'keepKey') throw new Error('Could not unlock the browser vault key'); return real<T>(action, input); };
    });
    expect(await screen.findByText(/not saved under your account key/)).toBeTruthy();
    expect(calls).toMatchObject({ approve: 1, restore: 0, create: 0 });
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    expect(bound).not.toHaveBeenCalled();
  });

  it('links again once after a hosted sign-out and sign-in (device_revoked, wipe:false)', async () => {
    const revoked = () => new Response(JSON.stringify({ error: 'device_revoked', wipe: false }), { status: 401 });
    // Sign-out locks the page and forgets the cached key; signing in again lands a key from the keyring.
    const { calls, bound, before } = await staleBrowser(untilRelinked(revoked), async () => {
      await lockVaultSession(); await keyring.clearKeyring();
      keyring.setLanding({ kek: await hostedKek(), error: null });
    });
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(calls).toMatchObject({ approve: 1, restore: 1, create: 0 });
    expect(calls.refused).toBeGreaterThan(0);
    expect(localStorage.getItem('kydrive-vault-key:u1')).not.toBe(before.key);
    expect(screen.queryByText(/has ended|removed from your account/)).toBeNull();
  });

  // Everything this browser keeps for u1, beside the key and envelope a set-up leaves, plus another account's.
  const VAULT_STATE = { 'kydrive-vault-pins:u1': '{"vaults":{},"keys":{"u2":"ab"}}', 'kydrive-vault-verified:u1': '{"u2":"ab"}', 'kydrive-vault-head:u1:v1': '{"log":"l","sequence":3,"hash":"h"}', 'kydrive-vault-feed:u1:v1': '{"log":"f","sequence":4,"hash":"g"}', 'kydrive-vault-feed:u1:v2': '{"log":"f2","sequence":1,"hash":"g2"}', 'kydrive-vault-refused:u1:v1': '[]', 'kydrive-vault-seen:u1': '{"log":0}', 'kydrive-vault-seen-generation:u1': '3', 'kydrive-vault-archive:u1:1765800000000': '{"archived_at":"2025-12-15T12:00:00.000Z","key":"old","local":"old","pending":null}' };
  const OTHER = { 'kydrive-vault-key:u9': 'theirs', 'kydrive-vault-seen-generation:u9': '2', 'kydrive-vault-head:u9:v1': '{}', 'kydrive-vault-feed:u9:v1': '{}', 'kydrive-vault-feed:u10:v1': '{}', 'kydrive-vault-archive:u9:1765800000000': '{}', 'kydrive-vault-archive:u10:1765800000000': '{}', 'ky_theme': 'system' };
  const seedState = () => { for (const [k, v] of Object.entries({ ...VAULT_STATE, ...OTHER })) localStorage.setItem(k, v); };
  const removed = 'This browser was removed from your account, so it cannot open encrypted files.';

  it('wipes a hosted browser revoked with wipe:true, and never links it again', async () => {
    const { calls, bound } = await staleBrowser(() => new Response(JSON.stringify({ error: 'device_revoked', wipe: true }), { status: 401 }), seedState);
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(calls).toMatchObject({ approve: 0, restore: 0, create: 0 });
    for (const k of ['kydrive-vault-key:u1', 'kydrive-vault-local:u1', ...Object.keys(VAULT_STATE)]) expect(localStorage.getItem(k), k).toBeNull();
    for (const [k, v] of Object.entries(OTHER)) expect(localStorage.getItem(k), k).toBe(v);
    // The WebAssembly forgot the account and its device key: nothing signs any more.
    expect(() => fake.bridge.call('sign', {})).toThrow('Link this browser first');
    expect(bound).not.toHaveBeenCalled();
  });

  // Nothing is typed here, so the question is the first thing a new customer sees of encryption.
  it('tells a new hosted account that its first workspace is ready, and opens it with Start only', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    fake.reduceUnfloored = true;
    const bound = vi.fn(), w = fresh();
    const page = (vault?: string) => <EncryptedDrive workspace={{ ...w, vault }} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />;
    const { rerender } = render(page());
    await waitFor(() => expect(bound).toHaveBeenCalled());
    rerender(page([...fake.records.keys()][0]));
    expect(await screen.findByRole('heading', { name: 'Your new encrypted workspace is ready' })).toBeTruthy();
    expect(screen.getByText(`It is empty. If you expected files here, don't continue and ${askForHelp}.`)).toBeTruthy();
    expect(screen.queryByText('No files here yet')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    expect(await screen.findByText('No files here yet')).toBeTruthy();
  });

  it('wipes a hosted browser revoked with wipe:true while its files are open, and shows none of them', async () => {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const bound = vi.fn(), w = fresh();
    render(<EncryptedDrive workspace={w} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    await waitFor(() => expect(bound).toHaveBeenCalled());
    const vault = [...fake.records.keys()][0];
    fake.feed.set(vault, [{ seq: 1, op: { vault, file: 'f1', action: 'create', kind: 'file', parent: '', name: btoa(String.fromCharCode(...new TextEncoder().encode('report.pdf').map(x => x ^ 0x5a).reverse())) } }]);
    cleanup();
    let wipe = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => wipe && String(input).startsWith('/api/vault') ? new Response(JSON.stringify({ error: 'device_revoked', wipe: true }), { status: 401 }) : fake.fetch(input, init));
    render(<EncryptedDrive workspace={{ ...w, vault }} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await screen.findByText('report.pdf')).toBeTruthy();
    seedState(); localStorage.setItem(PENDING, 'cGVuZGluZw=='); wipe = true;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(screen.queryByText('report.pdf')).toBeNull();
    for (const k of ['kydrive-vault-key:u1', 'kydrive-vault-local:u1', PENDING, ...Object.keys(VAULT_STATE)]) expect(localStorage.getItem(k), k).toBeNull();
    expect(localStorage.getItem('kydrive-vault-key:u9')).toBe('theirs');
  });

  // openDrive opens a hosted vault workspace whose feed holds ops; answer(url, method) may replace
  // the server's answer for any vault request (null passes it through).
  async function openDrive(ops: { file: string; kind: string; parent: string; name: string; action?: string }[], answer: (url: string, method: string) => Response | null | Promise<Response | null>, settings?: ReactNode) {
    const kek = await hostedKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek, error: null });
    const bound = vi.fn(), w = fresh();
    render(<EncryptedDrive workspace={w} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    await waitFor(() => expect(bound).toHaveBeenCalled());
    const vault = [...fake.records.keys()][0];
    fake.feed.set(vault, ops.map((o, i) => ({ seq: i + 1, op: { vault, action: 'create', ...o, name: seal(o.name) } })));
    cleanup();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => (String(input).startsWith('/api/vault') ? await answer(String(input), init?.method ?? 'GET') : null) ?? fake.fetch(input, init));
    render(<EncryptedDrive workspace={{ ...w, name: 'Mine', vault }} user="u1" config={config} settings={settings} onBound={() => {}} onPlaintext={() => {}} />);
    return vault;
  }
  const wiped = () => new Response(JSON.stringify({ error: 'device_revoked', wipe: true }), { status: 401 });
  const isStart = (url: string, method: string) => method === 'POST' && /\/files\/[^/]+\/uploads$/.test(url);
  const expectWiped = () => {
    for (const k of ['kydrive-vault-key:u1', 'kydrive-vault-local:u1', ...Object.keys(VAULT_STATE)]) expect(localStorage.getItem(k), k).toBeNull();
    for (const [k, v] of Object.entries(OTHER)) expect(localStorage.getItem(k), k).toBe(v);
  };

  it.each([
    ['its first request', () => true],
    ['an uploaded chunk (no retry backoff)', (url: string, method: string) => method === 'PUT' && url.startsWith('/api/vault-uploads/')],
  ])('stops the whole upload batch on a wipe at %s, and clears its state', async (_name, at) => {
    let wipe = false, afterWipe = 0;
    await openDrive([{ file: 'f1', kind: 'file', parent: '', name: 'report.pdf' }], (url, method) => wipe && at(url, method) ? (afterWipe++, wiped()) : null);
    expect(await screen.findByText('report.pdf')).toBeTruthy();
    seedState(); wipe = true;
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['one'], 'one.txt'), new File(['two'], 'two.txt')] } });
    expect(await screen.findByText(removed)).toBeTruthy();
    // The first upload's first request met the wipe; nothing else reached the server (the second
    // file never started), and no row offers a retry.
    expect(afterWipe).toBe(1);
    expect(screen.queryByRole('region', { name: 'Uploads' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
    expect(screen.queryByText('report.pdf')).toBeNull();
    expectWiped();
  });

  it('stops on a wipe when a failed upload is retried, and clears its state', async () => {
    let wipe = false, starts = 0, afterWipe = 0;
    await openDrive([], (url, method) => {
      if (wipe) { afterWipe++; return wiped(); }
      if (isStart(url, method) && ++starts === 1) return new Response(JSON.stringify({ error: 'Storage is busy' }), { status: 503 });
      return null;
    });
    fireEvent.change(await screen.findByLabelText('Choose files to upload'), { target: { files: [new File(['one'], 'one.txt')] } });
    expect(await screen.findByText('Storage is busy')).toBeTruthy();
    seedState(); wipe = true;
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(starts).toBe(1);
    expect(afterWipe).toBe(1);
    expect(screen.queryByRole('region', { name: 'Uploads' })).toBeNull();
    expect(screen.queryByText('Storage is busy')).toBeNull();
    expectWiped();
  });

  it('shows the size of a file, and a dash for a folder and a file without a version', async () => {
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown): T => {
      const out = real<T>(action, input);
      return action === 'treeList' ? (out as { name: string }[]).map(i => i.name === 'new.txt' ? { ...i, latest: 0, size: undefined } : i) as T : out;
    };
    await openDrive([
      { file: 'a', kind: 'folder', parent: '', name: 'Accounts' },
      { file: 'b', kind: 'file', parent: '', name: 'q1.txt' },
      { file: 'c', kind: 'file', parent: '', name: 'new.txt' },
    ], () => null);
    const cell = async (name: string) => (await screen.findByRole('row', { name: new RegExp(name) })).querySelector('td.num')!.textContent;
    expect([await cell('Accounts'), await cell('q1.txt'), await cell('new.txt')]).toEqual(['—', '1.5 KiB', '—']);
    expect(screen.getByText('Encrypted file · 1.5 KiB')).toBeTruthy();
  });

  it('resets the folder path and closes open dialogs on a wipe inside a nested folder', async () => {
    let wipe = false;
    await openDrive([
      { file: 'a', kind: 'folder', parent: '', name: 'Accounts' },
      { file: 'b', kind: 'folder', parent: 'a', name: 'Budgets' },
      { file: 'c', kind: 'file', parent: 'b', name: 'q1.txt' },
    ], () => wipe ? wiped() : null);
    fireEvent.click(await screen.findByRole('button', { name: 'Accounts' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
    expect(await screen.findByText('q1.txt')).toBeTruthy();
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe('Budgets');
    fireEvent.click(screen.getByRole('button', { name: 'New' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'New folder' }));
    const dialog = await screen.findByRole('dialog', { name: 'New folder' });
    expect(dialog.textContent).toContain('Mine / Accounts / Budgets');
    seedState(); wipe = true;
    fireEvent.change(within(dialog).getByLabelText('Folder name'), { target: { value: 'Q2' } });
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create' }));
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe('Mine');
    expect(within(screen.getByRole('navigation', { name: 'Folder path' })).queryAllByRole('button')).toEqual([]);
    expect(screen.queryByText('q1.txt')).toBeNull();
    expectWiped();
  });

  it.each([false, true])('stays wiped for the page: a remount (after sign-out and in: %s) links nothing and leaves the bridge locked', async signOut => {
    const { calls } = await staleBrowser(() => wiped(), seedState);
    expect(await screen.findByText(removed)).toBeTruthy();
    cleanup();
    if (signOut) { await lockVaultSession(); await keyring.clearKeyring(); keyring.setLanding({ kek: await hostedKek(), error: null }); }
    const bound = vi.fn();
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(calls).toMatchObject({ approve: 0, restore: 0, create: 0, signIn: 0 });
    expect(() => fake.bridge.call('sign', {})).toThrow('Link this browser first');
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBeNull();
    expect(bound).not.toHaveBeenCalled();
  });

  it('routes a wipe while making a public link to the drive: the dialog and the listing go', async () => {
    let wipe = false;
    await openDrive([{ file: 'f1', kind: 'file', parent: '', name: 'report.pdf' }], () => wipe ? wiped() : null);
    expect(await screen.findByText('report.pdf')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Actions for report.pdf' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Public link' }));
    const dialog = await screen.findByRole('dialog', { name: 'Public link to report.pdf' });
    await waitFor(() => expect((within(dialog).getByRole('button', { name: 'Create link' }) as HTMLButtonElement).disabled).toBe(false));
    seedState(); wipe = true;
    fireEvent.click(within(dialog).getByRole('button', { name: 'Create link' }));
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.queryByText('report.pdf')).toBeNull();
    expectWiped();
  });

  // gate holds the first vault request after arm() until release(), then answers it with a wipe,
  // so the view can change (trash, settings) while an upload waits.
  const gates: (() => void)[] = [];
  afterEach(() => { for (const release of gates.splice(0)) release(); });
  function gate() {
    let armed = false, release = () => {};
    const held = new Promise<void>(r => { release = r; });
    gates.push(() => release());
    return { arm: () => { armed = true; }, release: () => release(), answer: async () => armed ? (await held, wiped()) : null };
  }
  const page = () => document.querySelector('section.drive-page')!;
  const title = () => screen.getByRole('heading', { level: 1 }).textContent;

  it('resets the open folder, the trash view and the upload rows on a wipe during an upload', async () => {
    const g = gate();
    await openDrive([
      { file: 'a', kind: 'folder', parent: '', name: 'Accounts' },
      { file: 'b', kind: 'folder', parent: 'a', name: 'Budgets' },
    ], g.answer);
    fireEvent.click(await screen.findByRole('button', { name: 'Accounts' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Budgets' }));
    await waitFor(() => expect(page().getAttribute('data-folder')).toBe('b'));
    seedState(); g.arm();
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['one'], 'one.txt')] } });
    await waitFor(() => expect(page().getAttribute('data-uploads')).toBe('1'));
    fireEvent.click(screen.getByRole('button', { name: 'Trash' }));
    expect(title()).toBe('Trash');
    g.release();
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(title()).toBe('Mine');
    expect(page().hasAttribute('data-folder')).toBe(false);
    expect(page().hasAttribute('data-uploads')).toBe(false);
    expectWiped();
  });

  it('lists a file\'s versions, saves an older one and deletes it for good', async () => {
    const asked: string[] = [];
    const vault = await openDrive([{ file: 'f1', kind: 'file', parent: '', name: 'report.pdf' }], url => {
      if (!/\/versions\/1$/.test(url)) return null;
      asked.push(url);
      return new Response(new Uint8Array([1]), { headers: { 'KyDrive-Vault-Revision': btoa(JSON.stringify({ file: 'f1', number: 1 })) } });
    });
    fake.feed.set(vault, [...fake.feed.get(vault)!, { seq: 2, version: { file: 'f1', number: 2 } }]);
    fireEvent.click(await screen.findByRole('button', { name: 'Refresh' }));
    await screen.findByText('report.pdf');
    fireEvent.click(screen.getByRole('button', { name: 'Actions for report.pdf' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Version history' }));
    const dialog = await screen.findByRole('dialog', { name: 'Version history' });
    await waitFor(() => expect(within(dialog).getAllByRole('row').slice(1).map(r => r.querySelector('td')!.textContent)).toEqual(['Version 2 Current', 'Version 1']));
    // The version everybody opens goes only with the file.
    expect(within(dialog).queryByRole('button', { name: 'Delete version 2' })).toBeNull();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Download version 1' }));
    await waitFor(() => expect(asked).toHaveLength(1));
    await waitFor(() => expect((within(dialog).getByRole('button', { name: 'Delete version 1' }) as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete version 1' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Delete version' }));
    await waitFor(() => expect(within(dialog).queryByText('Version 1')).toBeNull());
    expect(fake.feed.get(vault)!.at(-1)!.op).toMatchObject({ action: 'purge', file: 'f1', revision: 1 });
    expect(screen.getAllByText('report.pdf').length).toBeGreaterThan(0);
  });

  // openHistory opens the version list of the file name, which has versions 1 and 2 by then.
  const openHistory = async (vault: string, file: string, name: string) => {
    fake.feed.set(vault, [...fake.feed.get(vault)!, { seq: fake.feed.get(vault)!.length + 1, version: { file, number: 2 } }]);
    fireEvent.click(await screen.findByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect((screen.getByRole('button', { name: 'Refresh' }) as HTMLButtonElement).disabled).toBe(false));
    fireEvent.click(await screen.findByRole('button', { name: `Actions for ${name}` }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Version history' }));
    const dialog = await screen.findByRole('dialog', { name: 'Version history' });
    await within(dialog).findByText('Version 1');
    return dialog;
  };
  const create = (file: string, name: string) => ({ file, kind: 'file', parent: '', name });

  it('keeps one file\'s versions out of the list of another', async () => {
    const g = gate();
    const vault = await openDrive([create('f1', 'one.pdf'), create('f2', 'two.pdf')], async (url, method) => { if (method === 'POST' && url.includes('/items/f1')) await g.answer(); return null; });
    let dialog = await openHistory(vault, 'f1', 'one.pdf');
    g.arm();
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete version 1' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Delete version' }));
    fireEvent.click(within(dialog).getAllByRole('button', { name: 'Close' })[0]);
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    fireEvent.click(screen.getByRole('button', { name: 'Actions for two.pdf' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Version history' }));
    dialog = await screen.findByRole('dialog', { name: 'Version history' });
    g.release();
    await waitFor(() => expect(fake.feed.get(vault)!.at(-1)!.op).toMatchObject({ action: 'purge', file: 'f1' }));
    await waitFor(() => expect((within(dialog).getByRole('button', { name: 'Download version 1' }) as HTMLButtonElement).disabled).toBe(false));
    expect(within(dialog).getByText('two.pdf')).toBeTruthy();
    expect(within(dialog).getAllByRole('row').slice(1).map(r => r.querySelector('td')!.textContent)).toEqual(['Version 1 Current']);
  });

  it('shows a refused deletion in the version list, with what is left', async () => {
    let vault = '';
    vault = await openDrive([create('f1', 'one.pdf')], (url, method) => {
      if (method !== 'POST' || !url.includes('/items/f1')) return null;
      // Somebody else saved a third version meanwhile.
      fake.feed.set(vault, [...fake.feed.get(vault)!, { seq: fake.feed.get(vault)!.length + 1, version: { file: 'f1', number: 3 } }]);
      return Response.json({ error: 'The store is unavailable' }, { status: 503 });
    });
    const dialog = await openHistory(vault, 'f1', 'one.pdf');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete version 1' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Delete version' }));
    expect(await within(dialog).findByRole('alert')).toBeTruthy();
    await waitFor(() => expect(within(dialog).getAllByRole('row').slice(1).map(r => r.querySelector('td')!.textContent)).toEqual(['Version 3 Current', 'Version 2', 'Version 1']));
  });

  it('closes the version list, and the question in front of it, once the file is in the trash', async () => {
    const vault = await openDrive([create('f1', 'one.pdf')], () => null);
    const dialog = await openHistory(vault, 'f1', 'one.pdf');
    fake.feed.set(vault, [...fake.feed.get(vault)!, { seq: fake.feed.get(vault)!.length + 1, op: { vault, file: 'f1', kind: 'file', action: 'trash' } }]);
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete version 1' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Delete version' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('withdraws the question and the version list on a wipe', async () => {
    const g = gate();
    const vault = await openDrive([create('f1', 'one.pdf')], g.answer);
    const dialog = await openHistory(vault, 'f1', 'one.pdf');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Delete version 1' }));
    await screen.findByRole('button', { name: 'Delete version' });
    g.arm();
    fireEvent.click(screen.getByRole('button', { name: 'Refresh', hidden: true }));
    g.release();
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('says that the check did not finish, not that files are older, when versions are asked for after a lost connection', async () => {
    let lost = false;
    await openDrive([{ file: 'f1', kind: 'file', parent: '', name: 'report.pdf' }], url => { if (lost && url.includes('/vault-witness/feed-')) throw new TypeError('Failed to fetch'); return null; });
    await screen.findByText('report.pdf');
    lost = true;
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await screen.findByText('Failed to fetch');
    fireEvent.click(screen.getByRole('button', { name: 'Actions for report.pdf' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Version history' }));
    expect(await screen.findByText(/its last check did not finish/)).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(screen.getByText('report.pdf')).toBeTruthy();
  });

  // Without an answer the trash lists too much, never too little.
  it.each([['leaves out', 200, ['new.txt']], ['still lists, without an answer,', 503, ['old.txt', 'new.txt']]] as const)('%s what the server deleted at the trash age', async (_what, status, left) => {
    const file = (file: string, name: string) => ['create', 'trash'].map(action => ({ file, kind: 'file', parent: '', name, action }));
    let asked = 0;
    await openDrive([...file('f1', 'old.txt'), ...file('f2', 'new.txt')], url => url.includes('/purged?after=') ? (asked++, Response.json({ items: ['f1'] }, { status })) : null);
    fireEvent.click(await screen.findByRole('button', { name: 'Trash' }));
    await waitFor(() => expect([asked, ['old.txt', 'new.txt'].filter(name => screen.queryByText(name))]).toEqual([1, left]));
    expect(title()).toBe('Trash');
  });

  it('drops everything when the trash is the first to learn of a wipe', async () => {
    let asked = 0;
    await openDrive(['create', 'trash'].map(action => ({ file: 'f1', kind: 'file', parent: '', name: 'old.txt', action })), url => url.includes('/purged?after=') ? (asked++, wiped()) : null);
    const trash = await screen.findByRole('button', { name: 'Trash' });
    seedState();
    fireEvent.click(trash);
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(asked).toBe(1);
    expect(screen.queryByText('old.txt')).toBeNull();
    expectWiped();
  });

  it('returns from workspace settings to the files view on a wipe during an upload', async () => {
    const g = gate();
    await openDrive([], g.answer, <p>Workspace settings body</p>);
    await screen.findByRole('button', { name: 'Refresh' }, { timeout: 5000 });
    seedState(); g.arm();
    fireEvent.change(await screen.findByLabelText('Choose files to upload'), { target: { files: [new File(['one'], 'one.txt')] } });
    await waitFor(() => expect(page().getAttribute('data-uploads')).toBe('1'));
    fireEvent.click(screen.getByRole('tab', { name: 'Workspace settings' }));
    await waitFor(() => expect(title()).toBe('Workspace settings'));
    g.release();
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(title()).toBe('Mine');
    expect(screen.getByRole('tab', { name: 'Files' }).getAttribute('aria-selected')).toBe('true');
    expectWiped();
  });

  it('keeps everything on device_wipe_pending, and never links it again', async () => {
    const { calls, bound, before } = await staleBrowser(() => new Response(JSON.stringify({ error: 'device_wipe_pending' }), { status: 401 }), seedState);
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(calls).toMatchObject({ approve: 0, restore: 0, create: 0 });
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before.key);
    expect(localStorage.getItem('kydrive-vault-local:u1')).toBe(before.local);
    for (const [k, v] of Object.entries(VAULT_STATE)) expect(localStorage.getItem(k), k).toBe(v);
    expect(bound).not.toHaveBeenCalled();
  });

  it('keeps a self-hosted browser\'s key on wipe:true (it may be the only copy)', async () => {
    localStorage.setItem('kydrive-vault-key:u1', sealedFor('a long passphrase')); seedState();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => /^\/api\/vaults\//.test(String(input)) ? new Response(JSON.stringify({ error: 'device_revoked', wipe: true }), { status: 401 }) : fake.fetch(input, init));
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: 'a long passphrase' } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(removed)).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(sealedFor('a long passphrase'));
    for (const [k, v] of Object.entries(VAULT_STATE)) expect(localStorage.getItem(k), k).toBe(v);
  });

  it('never links a self-hosted (passphrase) browser again, and says what happened', async () => {
    localStorage.setItem('kydrive-vault-key:u1', sealedFor('a long passphrase'));
    const approve = vi.fn();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/devices/approve') approve();
      return /^\/api\/vaults\//.test(url) ? invalid() : fake.fetch(input, init);
    });
    render(<EncryptedDrive workspace={fresh()} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: 'a long passphrase' } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/no longer recognises this browser/)).toBeTruthy();
    expect(approve).not.toHaveBeenCalled();
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(sealedFor('a long passphrase'));
  });

  it('forgets the cached key at sign-out', async () => {
    mem.kek = await hostedKek();
    await keyring.clearKeyring();
    expect(mem.kek).toBeUndefined();
  });
});

describe('test fake', () => {
  it('opens a sealed key only under the passphrase it was sealed with', () => {
    const f = new FakeVault();
    expect(f.bridge.call('unlock', { Passphrase: 'the right secret', Sealed: sealedFor('the right secret') })).toBe('u1');
    expect(() => f.bridge.call('unlock', { Passphrase: 'a wrong secret', Sealed: sealedFor('the right secret') })).toThrow('Could not unlock the browser vault key');
    expect(() => f.bridge.call('unlock', { Passphrase: 'the right secret', Sealed: 'c29tZXRoaW5nIGVsc2U=' })).toThrow('Could not unlock the browser vault key');
  });
});

// A sign-in that ran out leaves its key for seven days, to open the account's own copy with (keyring.ts endKeyring).
describe('the key of a sign-in that ran out', () => {
  const DAY = 86_400_000;
  const in7 = () => new Date(Date.now() + 7 * DAY - 60_000).toISOString();
  // The keyring came back and only this app's key was made again: the version numbers are the old ones.
  const newKek = async (scope = SCOPE): Promise<CachedKek> => ({ scope, keyring_version: RING, key_version: 1, cachedAt: Date.now(),
    kek: await crypto.subtle.importKey('raw', new Uint8Array(32).fill(9), 'HKDF', false, ['deriveKey', 'deriveBits']) });
  const kept = async (until = Date.now() + DAY, over: Partial<CachedKek> = {}): Promise<Kept> => ({ ...await hostedKek(), ...over, until });
  const envelope = async (kek: CachedKek, purpose: string, text: string) => toBase64(await keyring.wrapFor(kek).seal(purpose, new TextEncoder().encode(text)));
  const opened = async (kek: CachedKek, purpose: string, b64: string) => new TextDecoder().decode(await keyring.wrapFor(kek).open(purpose, Uint8Array.from(atob(b64), c => c.charCodeAt(0))));
  const show = async (me: Record<string, unknown>, settings: Record<string, unknown> = { keyring_issuer: ISSUER }) => {
    const asked = vi.fn(async (input: RequestInfo | URL) => Response.json(String(input).startsWith('/api/settings') ? { sso_required: true, sso_enabled: true, ...settings } : String(input) === '/api/auth/me' ? me : {}));
    vi.stubGlobal('fetch', asked);
    const { App } = await import('../App');
    render(<App />);
    await waitFor(() => expect(asked.mock.calls.some(([u]) => String(u).startsWith('/api/settings'))).toBe(true));
  };
  const signedOut = { authenticated: false };

  it.each(['expired', 'restored'])('stays when the server says %s, until the server\'s time, and nothing takes the page for signed in', async ended => {
    mem.kek = await hostedKek();
    const was = mem.kek.kek, until = in7();
    await show({ ...signedOut, ended, key_until: until });
    await waitFor(() => expect(mem.kek).toBeUndefined());
    expect(mem.old).toMatchObject({ scope: SCOPE, until: Date.parse(until) });
    expect(mem.old!.kek).toBe(was);
    expect(was.extractable).toBe(false);
    keyring.setKeyringScope(SCOPE);
    expect((await keyring.currentKek()).kek).toBeNull();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
  });

  it.each<[string, Record<string, unknown>]>([
    ['no reason', {}],
    ['no time', { ended: 'expired' }],
    ['a time that is over', { ended: 'expired', key_until: new Date(Date.now() - 1000).toISOString() }],
    ['a time that is none', { ended: 'expired', key_until: 'soon' }],
    ['an unknown reason', { ended: 'something_new', key_until: in7() }],
    ['a reason that is no text', { ended: ['expired'], key_until: in7() }],
    ...['sign_in_again', 'access_revoked', 'device_revoked', 'signed_out'].map((ended): [string, Record<string, unknown>] => [ended, { ended, key_until: in7() }]),
  ])('is forgotten at once with %s, and one kept before too', async (_, answer) => {
    mem.kek = await hostedKek(); mem.old = await kept();
    await show({ ...signedOut, ...answer });
    await waitFor(() => expect([mem.kek, mem.old]).toEqual([undefined, undefined]));
  });

  it('never stays longer than seven days, whatever the server says, and a second end does not renew it', async () => {
    mem.kek = await hostedKek();
    await keyring.endKeyring('expired', new Date(Date.now() + 90 * DAY).toISOString());
    expect(mem.old!.until).toBeLessThanOrEqual(Date.now() + 7 * DAY);
    mem.old = await kept(Date.now() + DAY);
    const first = mem.old;
    // The next sign-in had another key, and ran out as well: the older key is the one still needed.
    mem.kek = await newKek();
    await keyring.endKeyring('expired', in7());
    expect(mem.old).toBe(first);
    expect(mem.kek).toBeUndefined();
    // Asked again, with nothing cached, nothing changes.
    await keyring.endKeyring('expired', in7());
    expect(mem.old).toBe(first);
  });

  it.each([
    ['is over', async () => kept(Date.now() - 1)],
    ['would last longer than it can, after the clock was set back', async () => kept(Date.now() + 8 * DAY)],
    ['is another account\'s', async () => kept(undefined, { scope: [ISSUER, 'org-a', 'someone-else', 'client-1'] })],
  ])('is removed at the next page load when it %s', async (_, make) => {
    mem.kek = await newKek(); mem.old = await make();
    await show({ authenticated: true, user: { id: 'u1', username: 'u1', display_name: 'U', role: 'user' }, keyring_scope: SCOPE });
    await waitFor(() => expect(mem.old).toBeUndefined());
    expect(mem.kek).toBeTruthy();
  });

  it('is removed when it is over although the page is signed out or the server is not there', async () => {
    mem.old = await kept(Date.now() - 1);
    await show({ ...signedOut, ended: 'expired', key_until: in7() });
    await waitFor(() => expect(mem.old).toBeUndefined());
    cleanup();
    mem.old = await kept(Date.now() - 1); mem.kek = await hostedKek();
    vi.stubGlobal('fetch', async () => Response.json({ error: 'unavailable' }, { status: 503 }));
    const { App } = await import('../App');
    render(<App />);
    await waitFor(() => expect(mem.old).toBeUndefined());
    expect(mem.kek).toBeTruthy();
  });

  it('is never made or used on a self-hosted server', async () => {
    const put = vi.spyOn(oldStore, 'putKek'), get = vi.spyOn(oldStore, 'getKek');
    await show({ ...signedOut, ended: 'expired', key_until: in7() }, {});
    await new Promise(r => setTimeout(r, 50));
    cleanup();
    get.mockClear();
    await show({ authenticated: true, user: { id: 'u1', username: 'u1', display_name: 'U', role: 'user' } }, {});
    await new Promise(r => setTimeout(r, 50));
    expect(get).not.toHaveBeenCalled();
    expect(put).not.toHaveBeenCalled();
  });

  it.each([
    ['at sign-out', async () => { keyring.setKeyringScope(SCOPE); await signInAfresh(() => {}); }],
    ['when the account changes or signs out in the menu', async () => keyring.clearKeyring()],
  ])('goes %s', async (_, end) => {
    mem.kek = await newKek(); mem.old = await kept();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => Response.json(String(input) === '/api/auth/me' ? { authenticated: true } : {}));
    await end();
    expect([mem.kek, mem.old]).toEqual([undefined, undefined]);
  });

  it('stays when the page offers to sign in again after the sign-in ran out', async () => {
    mem.kek = await hostedKek(); keyring.setKeyringScope(SCOPE);
    const asked: string[] = [], go = vi.fn();
    let ended = 'expired';
    vi.stubGlobal('fetch', async (input: RequestInfo | URL) => { asked.push(String(input)); return Response.json(String(input) === '/api/auth/me' ? { ...signedOut, ended, key_until: in7() } : {}); });
    await signInAfresh(go);
    expect(mem.kek).toBeUndefined();
    expect(mem.old).toBeTruthy();
    // A sign-out now would delete the server's note, and the next page load the key.
    expect(asked).toEqual(['/api/auth/me']);
    expect(go).toHaveBeenCalledWith('/');
    ended = 'sign_in_again';
    await signInAfresh(go);
    expect(mem.old).toBeUndefined();
  });

  it.each<[string, () => Promise<Response>]>([
    ['are refused', async () => Response.json({ error: 'unavailable' }, { status: 503 })],
    ['do not come', async () => { throw new TypeError('network'); }],
    ['are empty', async () => Response.json({})],
    ['are no object', async () => Response.json('ok')],
    ['name no keyring', async () => Response.json({ app_name: 'Drive', sso_enabled: true, sso_required: true })],
    ['are no JSON', async () => new Response('<html>')],
    ['never come', () => new Promise<Response>(() => {})],
  ])('goes by the same rule when the settings %s', async (_, settings) => {
    const { App } = await import('../App');
    for (const [answer, stays] of [[{}, false], [{ ended: 'expired', key_until: in7() }, true]] as const) {
      mem.kek = await hostedKek(); mem.old = undefined;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL) => String(input) === '/api/auth/me' ? Response.json({ ...signedOut, ...answer }) : settings());
      render(<App />);
      await waitFor(() => expect(mem.kek).toBeUndefined());
      expect(!!mem.old).toBe(stays);
      cleanup();
    }
  });

  it('goes when the server orders this browser wiped', async () => {
    const { view } = await ready();
    const { App } = await import('../App');
    const page = vi.fn(async (input: RequestInfo | URL) => Response.json(String(input) === '/api/auth/me' ? { authenticated: true, user: { id: 'u1', username: 'u1', display_name: 'U', role: 'user' }, keyring_scope: SCOPE } : {}));
    vi.stubGlobal('fetch', page);
    render(<App />);
    await screen.findAllByRole('button');
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => /^\/api\/(vaults|vault-keys|vault-recovery|vault-witness)/.test(String(input)) ? Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }) : fake.fetch(input, init));
    view();
    await waitFor(() => expect([mem.kek, mem.old]).toEqual([undefined, undefined]));
  });

  it('serves only the account that is signed in, beside another key, and not once it is over', async () => {
    const now = await newKek();
    mem.old = await kept();
    expect(await keyring.earlierKey(now)).toBeNull(); // nobody is signed in
    expect(mem.old).toBeTruthy();
    keyring.setKeyringScope(SCOPE);
    const old = (await keyring.earlierKey(now))!;
    expect(Object.keys(old).sort()).toEqual(['open', 'until']); // it seals nothing
    const text = Uint8Array.from(atob(await envelope(mem.old, 'recovery', 'x')), c => c.charCodeAt(0));
    expect(new TextDecoder().decode(await old.open('recovery', text))).toBe('x');
    vi.spyOn(Date, 'now').mockReturnValue(old.until);
    await expect(old.open('recovery', text)).rejects.toMatchObject({ code: 'decrypt_failed' });
    vi.restoreAllMocks();
    // The same key again, as after most sign-ins: there is nothing to do with it.
    expect(await keyring.earlierKey(await hostedKek())).toBeNull();
    expect(mem.old).toBeUndefined();
  });

  // ready is a browser and a server whose envelopes are under the key before, and a sign-in with a new one.
  const ready = async () => {
    const first = await hostedKek(), next = await newKek();
    keyring.setKeyringScope(SCOPE); keyring.setLanding({ kek: first, error: null });
    const w: Workspace = { ...ws(), id: crypto.randomUUID() };
    const view = () => render(<EncryptedDrive workspace={w} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    const bound = vi.fn();
    render(<EncryptedDrive workspace={w} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    await waitFor(() => expect(bound).toHaveBeenCalled());
    w.vault = [...fake.records.keys()].at(-1)!;
    cleanup(); resetVaultSession(); fake.locked = true;
    keyring.setLanding(null); mem.kek = next; mem.old = { ...first, until: Date.now() + DAY };
    return { first, next, view };
  };
  const button = () => screen.findByRole('button', { name: 'Save key again' });

  it('opens the files, seals this browser\'s secret anew at once, and offers to replace the account\'s copy', async () => {
    const { next, view } = await ready();
    const before = fake.recoveryBody!;
    view();
    const save = await button();
    const secret = await opened(next, 'local', localStorage.getItem('kydrive-vault-local:u1')!);
    expect(secret).toMatch(/^[A-Za-z0-9_-]{43}$/);
    expect(fake.recoveryBody).toBe(before); // nothing on the server changes unasked
    fireEvent.click(save);
    // It takes a confirmation at KyIdentity for this alone.
    expect(await screen.findByRole('button', { name: /Continue to/ })).toBeTruthy();
    expect(fake.recoveryBody).toBe(before);
    expect(mem.old).toBeTruthy();
    cleanup(); resetVaultSession(); fake.locked = true;
    // Back from there the page finishes by itself, once.
    sessionStorage.setItem('ky-keyring-reseal', 'u1'); fake.confirmedReseal = true;
    view();
    await waitFor(() => expect(mem.old).toBeUndefined());
    expect(sessionStorage.getItem('ky-keyring-reseal')).toBeNull();
    expect(await opened(next, 'recovery', fake.recoveryBody!.keyring_envelope!)).toBe(RECOVERY);
    const { keyring_envelope: _a, ...rest } = fake.recoveryBody!, { keyring_envelope: _b, ...was } = before;
    expect(rest).toEqual(was); // only the wrapped key
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Save key again' })).toBeNull());
    const put = fake.requests.filter(r => r.url === '/api/vault-keyring-envelope');
    expect(put.length).toBeGreaterThan(0);
    for (const r of put) expect(new Headers(r.headers).get('KyDrive-Signature')).toBe('sig');
    expect(JSON.stringify(fake.requests.map(r => new TextDecoder().decode(r.body)))).not.toContain(RECOVERY);
  });

  it('is dropped without a word when the account\'s copy opens with the present key', async () => {
    const { next, view } = await ready();
    fake.recoveryBody!.keyring_envelope = await envelope(next, 'recovery', RECOVERY);
    view();
    await waitFor(() => expect(mem.old).toBeUndefined());
    expect(screen.queryByRole('button', { name: 'Save key again' })).toBeNull();
    expect(await opened(next, 'local', localStorage.getItem('kydrive-vault-local:u1')!)).toBeTruthy();
  });

  it('is dropped when the copy opens with neither, and stays when the server cannot say', async () => {
    const { view } = await ready();
    const real = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/vault-recovery' ? Response.json({ error: 'unavailable' }, { status: 500 }) : real(input, init));
    view();
    await screen.findByRole('button', { name: 'Refresh' });
    expect(mem.old).toBeTruthy();
    cleanup(); resetVaultSession(); fake.locked = true; vi.stubGlobal('fetch', real);
    fake.recoveryBody!.keyring_envelope = await envelope({ ...await newKek(), kek: await crypto.subtle.importKey('raw', new Uint8Array(32).fill(3), 'HKDF', false, ['deriveKey']) }, 'recovery', RECOVERY);
    view();
    await waitFor(() => expect(mem.old).toBeUndefined());
    expect(screen.queryByRole('button', { name: 'Save key again' })).toBeNull();
  });

  it('a second tab that still offers it finds it done and asks for nothing', async () => {
    const { next, view } = await ready();
    view();
    const save = await button();
    fake.recoveryBody!.keyring_envelope = await envelope(next, 'recovery', RECOVERY); mem.old = undefined; // the first tab
    fireEvent.click(save);
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Save key again' })).toBeNull());
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(fake.requests.some(r => r.url === '/api/vault-keyring-envelope')).toBe(false);
  });

  it('another browser, whose key is gone, opens the account again from the copy sealed anew', async () => {
    const { next, view } = await ready();
    mem.old = undefined;
    fake.recoveryBody!.keyring_envelope = await envelope(next, 'recovery', RECOVERY);
    view();
    await screen.findByRole('button', { name: 'Refresh' });
    expect(await opened(next, 'local', localStorage.getItem('kydrive-vault-local:u1')!)).toBeTruthy();
  });

  it('without the earlier key a browser whose own envelope is under the present one still opens its files', async () => {
    const { next, view } = await ready();
    view();
    await button();
    cleanup(); resetVaultSession(); fake.locked = true; mem.old = undefined;
    // The browser's link ended with the sign-in, and the account's copy opens with no key KyIdentity has.
    let linked = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/vault-browser/token') linked = true;
      return !linked && /^\/api\/(vaults|vault-keys|vault-recovery|vault-witness)/.test(String(input)) ? Response.json({ error: 'Invalid device credential' }, { status: 401 }) : fake.fetch(input, init);
    });
    view();
    await screen.findByRole('button', { name: 'Refresh' });
    expect(await opened(next, 'local', localStorage.getItem('kydrive-vault-local:u1')!)).toBeTruthy();
  });
});
