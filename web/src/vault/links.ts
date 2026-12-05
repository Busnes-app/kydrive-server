import { secureFetch } from '../api';
import { change, record, response } from '../pages/drive/client';
import { fromBase64 } from './bridge';
import type { Bridge } from './bridge';

// Public links (docs/PUBLIC-LINKS.md): the owner's browser encrypts a copy of one file, its
// name inside, to a fresh key that lives only in the link's fragment: /s/#<id>.<key>. The
// server gets the ciphertext and its size; the share page sends it only the id.

export type PublicLink = { id: string; status: string; size: number; received: number; created_at: number; expires_at: number; max_downloads: number; downloads: number; revoked_at?: number; revoke_reason?: string };
export type Strike = { id: string; notice: string; link?: string; step: number; created_at: number; acknowledged: boolean };
export type SharingStatus = { allowed: boolean; reason?: string; until?: number; warnings: Strike[] };

export const DEFAULT_DAYS = 7, MAX_DAYS = 30, MAX_DOWNLOADS = 100;
const SLICE = 1 << 20;
const CHUNK = 8 << 20;

const num = (v: unknown) => typeof v === 'number' && Number.isFinite(v);
export const isPublicLink = (v: unknown): v is PublicLink => record(v) && typeof v.id === 'string' && typeof v.status === 'string' &&
  ['size', 'received', 'created_at', 'expires_at', 'max_downloads', 'downloads'].every(k => num(v[k]));
const isStrike = (v: unknown): v is Strike => record(v) && typeof v.id === 'string' && typeof v.notice === 'string' && num(v.step) && num(v.created_at) && typeof v.acknowledged === 'boolean';
export const isStatus = (v: unknown): v is SharingStatus => record(v) && typeof v.allowed === 'boolean' && Array.isArray(v.warnings) && v.warnings.every(isStrike);

// linkURL puts both the id and the key in the fragment, so the page is always the fixed /s/.
export const linkURL = (id: string, key: string, origin = location.origin) => `${origin}/s/#${id}.${key}`;

// parseFragment reads <id>.<key>; the id is the server's 22 characters of base64url.
export function parseFragment(fragment: string): { id: string; key: string } | null {
  const dot = fragment.indexOf('.');
  const id = fragment.slice(0, dot), key = fragment.slice(dot + 1);
  return dot > 0 && /^[A-Za-z0-9_-]{22}$/.test(id) && /^[A-Za-z0-9-]{20,}$/.test(key) ? { id, key } : null;
}

// takeShareFragment reads the share page's fragment and removes it from the address bar and
// history, before the page makes any request.
export function takeShareFragment(): string {
  const fragment = location.hash.slice(1);
  history.replaceState(null, '', location.pathname + location.search);
  return fragment;
}

export async function sharingStatus(): Promise<SharingStatus> {
  const v = await response(await fetch('/api/public-links/status'));
  if (!isStatus(v)) throw new Error('Invalid server response');
  return v;
}

export async function publicLinks(): Promise<PublicLink[]> {
  const v = await response(await fetch('/api/public-links'));
  if (!Array.isArray(v) || !v.every(isPublicLink)) throw new Error('Invalid server response');
  return v;
}

// sealLink encrypts plain to a fresh link key in slices held as Blob parts. The key never
// leaves this browser except in the link the user copies.
export async function sealLink(b: Bridge, name: string, plain: Blob): Promise<{ sealed: Blob; key: string }> {
  const { handle, key } = b.call<{ handle: number; key: string }>('linkSealBegin', { Name: name });
  const parts: Blob[] = [];
  try {
    for (let at = 0; at < plain.size; at += SLICE)
      parts.push(new Blob([b.bytes('linkSealWrite', handle, new Uint8Array(await plain.slice(at, at + SLICE).arrayBuffer())) as Uint8Array<ArrayBuffer>]));
  } catch (e) { try { b.call('linkSealEnd', { Handle: handle }); } catch { /* freed */ } throw e; }
  const end = b.call<{ tail: string }>('linkSealEnd', { Handle: handle });
  parts.push(new Blob([fromBase64(end.tail ?? '')]));
  return { sealed: new Blob(parts), key };
}

const pause = (ms: number) => new Promise<void>(r => setTimeout(r, ms));

// uploadLink creates the link (the caller wraps it in step-up), sends the ciphertext in
// Content-Range chunks, resuming from the server's offset, and completes it. A failure revokes
// the half-made link.
export async function uploadLink(sealed: Blob, days: number, downloads: number, create: (body: unknown) => Promise<unknown>, progress: (fraction: number) => void = () => {}): Promise<PublicLink> {
  const made = await create({ size: sealed.size, expires_in_days: days, max_downloads: downloads });
  if (!record(made) || !isPublicLink(made.link) || typeof made.upload !== 'string' || !num(made.chunk_limit)) throw new Error('Invalid server response');
  const { link } = made, url = made.upload, chunk = Math.min(CHUNK, made.chunk_limit as number);
  try {
    let offset = 0, failures = 0;
    while (offset < sealed.size) {
      const end = Math.min(offset + chunk, sealed.size);
      const body = new Uint8Array(await sealed.slice(offset, end).arrayBuffer());
      let r: Response;
      try { r = await secureFetch(url, { method: 'PUT', headers: { 'Content-Range': `bytes ${offset}-${end - 1}/${sealed.size}`, 'Content-Type': 'application/octet-stream' }, body }); } catch (e) {
        if (++failures > 3) throw e;
        await pause(1000 * 2 ** failures);
        const s = await fetch(url).then(response).catch(() => null);
        if (isPublicLink(s)) offset = s.received;
        continue;
      }
      const resume = Number(r.headers.get('Upload-Offset'));
      if (r.status === 409 && r.headers.has('Upload-Offset') && Number.isSafeInteger(resume) && resume !== offset) { offset = resume; continue; }
      await response(r);
      offset = end; failures = 0;
      progress(offset / sealed.size);
    }
    const done = await response(await secureFetch(`/api/public-links/${link.id}/complete`, { method: 'POST' }));
    if (!isPublicLink(done)) throw new Error('Invalid server response');
    return done;
  } catch (e) {
    await secureFetch(`/api/public-links/${link.id}`, { method: 'DELETE' }).catch(() => null);
    throw e;
  }
}

export const createLink = (body: unknown) => change('/api/public-links', 'POST', body);

// openLink decrypts the share page's download and returns the file only once linkOpenEnd
// confirmed the whole stream; anything decrypted before a failure is dropped.
export async function openLink(b: Bridge, key: string, body: ReadableStream<Uint8Array> | null): Promise<{ name: string; file: Blob }> {
  const handle = b.call<number>('linkOpenBegin', { Key: key });
  const parts: Blob[] = [];
  try {
    const reader = body?.getReader();
    if (reader) for (;;) { const { done, value } = await reader.read(); if (done) break; parts.push(new Blob([b.bytes('linkOpenWrite', handle, value) as Uint8Array<ArrayBuffer>])); }
  } catch (e) { try { b.call('linkOpenEnd', { Handle: handle }); } catch { /* freed */ } throw e; }
  const end = b.call<{ name: string; tail: string }>('linkOpenEnd', { Handle: handle });
  if (!record(end) || typeof end.name !== 'string' || !end.name) throw new Error('Invalid file');
  parts.push(new Blob([fromBase64(end.tail ?? '')]));
  return { name: end.name, file: new Blob(parts) };
}
