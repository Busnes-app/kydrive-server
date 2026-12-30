import { KeyringError, assertAuthorizeUrl, beginHandoff, captureFragment, clearCachedKek, consumeHandoff, errorForStatus, loadCachedKek, openEnvelope, openKeyringStore, restoreReturnHash, sealEnvelope, stashReturnTo, wipeSeed } from '../ky-ui/keyring.js';
import type { CachedKek, HandoffBinding, KeyringErrorCode, KeyringStore, XWingAdapter } from '../ky-ui/keyring.js';
import { secureFetch } from '../api';
import { fromBase64, loadBridge, toBase64 } from './bridge';
import type { Bridge } from './bridge';

// The hosted sign-in carries the browser's X-Wing public key to KyIdentity, which answers with the
// app's own subkey in the URL fragment (#kh=). This page opens it with the seed it kept, caches it
// as a non-extractable CryptoKey, and wraps every key it keeps under it. The server sees only the
// public key and a single-use binding; nothing here logs, stores or sends the subkey, the seed or
// the fragment.

const APP = 'kydrive';
// The seed's public key, noted in this tab so a return without #kh= still claims its binding.
const PENDING = 'ky-keyring-pending';
const RETRIED = 'ky-keyring-retried';

let store: KeyringStore | undefined;
const keyringStore = () => store ??= openKeyringStore(APP);
// The key of a sign-in that ran out lies in a store of its own: nothing that asks for the account's
// key finds it there (earlierKey).
let earlier: KeyringStore | undefined;
const earlierStore = () => earlier ??= openKeyringStore('kydrive-old');

export type Scope = string[]; // [issuer, org_id, user_id, client_id], from /api/auth/me
export type Landing = { kek: CachedKek | null; error: KeyringErrorCode | null };
export type Wrap = { seal(purpose: string, plaintext: Uint8Array): Promise<Uint8Array>; open(purpose: string, envelope: Uint8Array): Promise<Uint8Array> };

let scope: Scope | null = null;
let landing: Landing | null = null;

export const keyringScope = () => scope;
export function setKeyringScope(next: Scope | null) { scope = next; }
export function setLanding(next: Landing | null) { landing = next; }

export const wasmAdapter = (b: Bridge): XWingAdapter => ({
  async generate() {
    const r = b.call<{ Seed: string; PublicKey: string }>('xwingGenerate');
    return { seed: fromBase64(r.Seed), publicKey: fromBase64(r.PublicKey) };
  },
  async open(seed, info, aad, packet) {
    return fromBase64(b.call<string>('xwingOpen', { Seed: toBase64(seed), Info: toBase64(info), AAD: toBase64(aad), Packet: toBase64(packet) }));
  },
});

// startSignIn begins a keyring sign-in: the key goes by POST, and the authorize URL it returns is
// checked (KyIdentity's origin, this page's own key) before the browser goes there.
export async function startSignIn(returnTo: string, issuer: string, retry = false, go: (url: string) => void = u => location.assign(u)): Promise<void> {
  const path = stashReturnTo(returnTo);
  const adapter = wasmAdapter(await loadBridge());
  const keyringPk = await beginHandoff({ adapter, store: keyringStore() });
  sessionStorage.setItem(PENDING, keyringPk);
  const r = await secureFetch('/api/sso/kysignon/start', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ keyring_pk: keyringPk, return: path, retry }), cache: 'no-store' });
  const body: unknown = r.ok ? await r.json() : null;
  if (typeof body !== 'object' || body === null || typeof (body as { url?: unknown }).url !== 'string') throw new KeyringError(r.status === 429 ? 'rate_limited' : 'invalid_authorize_url');
  go(assertAuthorizeUrl((body as { url: string }).url, { issuerOrigin: issuer, keyringPk }));
}

// landKeyring runs before the router mounts: it strips #kh= from the address bar, claims the
// session's single-use binding and opens the handoff. null means this load is not a keyring return.
export async function landKeyring(): Promise<Landing | null> {
  const fragment = captureFragment();
  const pending = sessionStorage.getItem(PENDING);
  if (!fragment && !pending) return null;
  sessionStorage.removeItem(PENDING);
  const keys = keyringStore();
  let binding: HandoffBinding | null = null;
  try {
    const claim = await secureFetch('/api/auth/sso/keyring-binding', { method: 'POST', cache: 'no-store' });
    const refused = errorForStatus(claim.status);
    if (refused) throw refused;
    binding = claim.ok ? await claim.json() as HandoffBinding : null;
    const me: unknown = await (await fetch('/api/auth/me')).json();
    const have = typeof me === 'object' && me !== null ? (me as { keyring_scope?: unknown }).keyring_scope : null;
    if (!Array.isArray(have) || have.length !== 4) throw new KeyringError('decrypt_failed');
    const kek = await consumeHandoff({ fragment, binding, expected: { issuer: have[0], clientId: have[3], redirectUri: `${location.origin}/api/sso/kysignon/callback` }, adapter: wasmAdapter(await loadBridge()), store: keys });
    restoreReturnHash();
    return { kek, error: null };
  } catch (e) {
    // consumeHandoff wipes its own seed; a failure before it (the claim, the scope) leaves it here.
    const pk = binding?.keyring_pk ?? pending;
    if (pk) await wipeSeed(keys, pk);
    restoreReturnHash();
    return { kek: null, error: e instanceof KeyringError ? e.code : 'storage_unavailable' };
  }
}

// An error that must never fall back to a cached key from an earlier sign-in.
const HARD: KeyringErrorCode[] = ['downgrade_refused', 'decrypt_failed'];

// currentKek is the key this page may use: the one just opened, else the cache for exactly this scope.
export async function currentKek(): Promise<{ kek: CachedKek | null; error: KeyringErrorCode | null }> {
  if (landing?.kek) return { kek: landing.kek, error: null };
  const error = landing?.error ?? null;
  if (!scope || (error && HARD.includes(error))) return { kek: null, error };
  try {
    return { kek: await loadCachedKek(keyringStore(), scope), error };
  } catch {
    return { kek: null, error: 'storage_unavailable' };
  }
}

export function wrapFor(record: CachedKek): Wrap {
  const ctx = (purpose: string) => ({ app: APP, orgId: record.scope[1], userId: record.scope[2], purpose, keyVersion: record.key_version });
  return {
    seal: (purpose, plaintext) => sealEnvelope(record.kek, ctx(purpose), plaintext),
    open: (purpose, envelope) => openEnvelope(record.kek, ctx(purpose), envelope),
  };
}

// clearKeyring forgets the cached key and the earlier one: at sign-out, on back-channel logout and when the account changes.
export async function clearKeyring(): Promise<void> {
  landing = null;
  sessionStorage.removeItem(PENDING);
  await clearCachedKek(keyringStore()).catch(() => {});
  await dropEarlierKey();
}

// The earlier key. KyIdentity may answer the next sign-in with another key than the one this
// account's copy was sealed under, when its own copy of that was lost. So a key whose sign-in ran out is
// kept for seven days from that end, and serves one purpose: after the same account signed in
// again, it opens the account's own envelopes, to seal them under the new key.
const KEEP = 7 * 24 * 60 * 60_000;
type Earlier = CachedKek & { until: number };
export type EarlierWrap = Pick<Wrap, 'open'> & { until: number };
const same = (a: Scope, b: Scope) => a.length === b.length && a.every((v, i) => v === b[i]);
// Only what a key opens tells it apart: an app key made again in the same keyring has the same version numbers.
async function sameKey(a: CachedKek, b: CachedKek): Promise<boolean> {
  const probe = await wrapFor(a).seal('compare', new Uint8Array(1));
  try { await wrapFor(b).open('compare', probe); return true; } catch (e) { if (isUndecryptable(e)) return false; throw e; }
}
// A clock that was set back makes the rest longer than it can be: that is over too.
const lasts = (until: number) => until > Date.now() && until - Date.now() <= KEEP;

export async function dropEarlierKey(): Promise<void> { await earlierStore().deleteKek().catch(() => {}); }

async function readEarlier(): Promise<Earlier | null> {
  const found = await earlierStore().getKek() as Earlier | undefined;
  if (!found) return null;
  if (lasts(found.until) && found.kek instanceof CryptoKey && !found.kek.extractable && (!scope || same(found.scope, scope))) return found;
  await earlierStore().deleteKek();
  return null;
}

// purgeEarlierKey removes one that is over, or another account's, at every page load.
export async function purgeEarlierKey(): Promise<void> { await readEarlier().catch(() => {}); }

// endKeyring takes the cached key out of use when the page is signed out. ended and until are the
// server's word that the sign-in ran out, or ended because KyIdentity was restored, and how long its key may stay; without both it is forgotten at once.
// The time is counted from that end and never starts again: a key kept before stays the one, with its own time.
export async function endKeyring(ended: unknown, until: unknown): Promise<void> {
  const end = typeof until === 'string' ? Math.min(Date.parse(until), Date.now() + KEEP) : NaN;
  if ((ended !== 'expired' && ended !== 'restored') || !lasts(end)) return clearKeyring();
  landing = null;
  sessionStorage.removeItem(PENDING);
  try {
    const key = await keyringStore().getKek(), had = await readEarlier();
    if (key && !(had && same(had.scope, key.scope) && !await sameKey(had, key))) await earlierStore().putKek({ ...key, until: end } as Earlier);
    await clearCachedKek(keyringStore());
  } catch { await clearKeyring(); }
}

// earlierKey is what is kept beside current, the key of this sign-in; null when that is the same one.
export async function earlierKey(current: CachedKek): Promise<EarlierWrap | null> {
  try {
    const found = scope && await readEarlier();
    if (!found) return null;
    if (!same(found.scope, current.scope) || await sameKey(found, current)) { await dropEarlierKey(); return null; }
    return { until: found.until, open: async (purpose, envelope) => { if (!lasts(found.until)) throw new KeyringError('decrypt_failed'); return wrapFor(found).open(purpose, envelope); } };
  } catch { return null; }
}

// isUndecryptable: the envelope was sealed under another key.
export const isUndecryptable = (e: unknown) => e instanceof KeyringError && e.code === 'decrypt_failed';

// restartOnce sends a failed first write back through sign-in a single time, then stays on the retry screen.
export function restartOnce(): boolean {
  if (sessionStorage.getItem(RETRIED)) return false;
  sessionStorage.setItem(RETRIED, '1');
  return true;
}

// restartDone forgets the restart once a hosted write succeeded, so a later failure may restart again.
export function restartDone(): void { sessionStorage.removeItem(RETRIED); }

// Test seams: the public key a started sign-in left in this tab, and a start that skips the browser redirect check.
export const pendingKeyForTest = () => sessionStorage.getItem(PENDING);
export const startSignInForTest = async () => {
  const keyringPk = await beginHandoff({ adapter: wasmAdapter(await loadBridge()), store: keyringStore() });
  sessionStorage.setItem(PENDING, keyringPk);
};
