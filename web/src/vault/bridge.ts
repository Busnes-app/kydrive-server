import { integrity, url } from 'virtual:vault-wasm';
import { askForHelp } from '../brand';

// Bridge is the vault WebAssembly's surface (cmd/vault-browser): JSON actions through
// kyDriveVault and byte streams through kyDriveVaultBytes. Tests pass a fake.
export type Bridge = {
  call<T = unknown>(action: string, input?: unknown): T;
  bytes(action: string, handle: number, data: Uint8Array): Uint8Array;
  // wait runs an action that makes requests through transport (cmd/vault-browser rollback_js.go):
  // each method takes a JSON string and resolves to one.
  wait<T = unknown>(action: string, input: unknown, transport: Transport): Promise<T>;
  // history seals the feed the last check verified, for this browser to store (empty: it is too large), or with sealed
  // opens one for the next check to continue (cmd/vault-browser stored_js.go).
  history(vault: string, device: string, sealed: Uint8Array | null): Uint8Array;
};

export type Transport = Record<string, (arg: string) => Promise<string>>;

type Exports = {
  kyDriveVault(action: string, json: string): string;
  kyDriveVaultBytes(action: string, handle: number, data: Uint8Array): unknown;
  kyDriveVaultAsync(action: string, json: string, transport: Transport): Promise<string>;
  kyDriveVaultFeed(vault: string, device: string, sealed: Uint8Array | null): unknown;
};

// ClockWrong: this device's clock is the only reason that something was refused. It names the time the
// clock shows and its zone, so the user can compare both: with the zone wrong and the time set by hand
// the time alone looks right. The server says it itself (device_clock); the
// WebAssembly's word for it (pkg/vaultclient ErrClock) counts only with clockError.
export class ClockWrong extends Error {
  constructor() {
    const shows = new Date().toLocaleString([], { year: 'numeric', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit', timeZoneName: 'short' });
    super(`Your computer's clock is wrong. It shows ${shows}. Set the time and the time zone to automatic and try again. If the time and the time zone shown are right, ${askForHelp}.`);
  }
}

// off is how far this device's clock was from the server's Date header in its last answer, in ms.
let off = 0;
export function heardDate(date: string | null) {
  const at = Date.parse(date ?? '');
  off = Number.isNaN(at) ? 0 : Date.now() - at;
}
// clockError is what a checkpoint whose date alone does not fit this clock means: the clock is wrong
// if the server's Date header is over a minute from it too, else it stays refused. The header opens
// nothing. It chooses the words and, as they do, whether an open workspace keeps the list its last
// passed check verified on the screen: a refusal takes it off, a wrong clock leaves it, as an answer
// that did not come (5xx) does (EncryptedDrive fail).
export const clockError = (refused: Error): Error => Math.abs(off) > 60_000 ? new ClockWrong() : refused;

const unwrap = (raw: string): unknown => {
  const result = JSON.parse(raw) as { value?: unknown; error?: string; clock?: boolean };
  if (result.clock) throw clockError(new Error('The vault witness checkpoint did not verify'));
  if (result.error) throw new Error(result.error);
  return result.value;
};

// bytesOf is what a call that passes bytes without JSON answers: {bytes} or {error}.
function bytesOf(answer: unknown): Uint8Array {
  const out = answer as { bytes?: unknown; error?: string } | null;
  if (out?.error) throw new Error(out.error);
  if (!(out?.bytes instanceof Uint8Array)) throw new Error('Invalid vault stream response');
  return out.bytes;
}

export function wrap(g: Exports): Bridge {
  return {
    call: <T,>(action: string, input: unknown = null) => unwrap(g.kyDriveVault(action, JSON.stringify(input))) as T,
    wait: async <T,>(action: string, input: unknown, transport: Transport) => unwrap(await g.kyDriveVaultAsync(action, JSON.stringify(input), transport)) as T,
    bytes: (action, handle, data) => bytesOf(g.kyDriveVaultBytes(action, handle, data)),
    history: (vault, device, sealed) => bytesOf(g.kyDriveVaultFeed(vault, device, sealed)),
  };
}

// OTHER_RELEASE: the page names its release's module, and the server now has another release's.
export const OTHER_RELEASE = 'The server was updated after this page was opened. Reload the page to open encrypted files.';

let loading: Promise<Bridge> | undefined;

// loadBridge fetches the WebAssembly with the integrity the entry script carries, so the
// browser refuses any other bytes, and runs it once per page.
export function loadBridge(): Promise<Bridge> {
  loading ??= (async () => {
    if (!url || !integrity) throw new Error('This build has no vault WebAssembly');
    const response = await fetch(url, { integrity, credentials: 'omit', redirect: 'error' });
    if (response.status === 404) throw new Error(OTHER_RELEASE);
    if (!response.ok) throw new Error('Could not load the encryption module');
    const go = new Go();
    const { instance } = await WebAssembly.instantiateStreaming(response, go.importObject);
    void go.run(instance);
    return wrap(globalThis as unknown as Exports);
  })().catch(e => { loading = undefined; throw e; });
  return loading;
}

export function toBase64(bytes: Uint8Array): string {
  let s = '';
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

export function fromBase64(text: string): Uint8Array<ArrayBuffer> {
  const s = atob(text.replace(/-/g, '+').replace(/_/g, '/'));
  const out = new Uint8Array(s.length);
  for (let i = 0; i < s.length; i++) out[i] = s.charCodeAt(i);
  return out;
}

// jsonHeader is a vault header value: URL-safe unpadded base64 of the JSON.
export const jsonHeader = (value: unknown) => toBase64(new TextEncoder().encode(JSON.stringify(value))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
