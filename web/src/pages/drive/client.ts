import { secureFetch } from '../../api';

// items counts files and folders, trashed ones included (absent from older servers).
// vault names the workspace's vault once its files are end-to-end encrypted.
export type Workspace = { id: string; name: string; role: string; kind: 'personal' | 'shared'; quota: number; used: number; trash_days: number; keep_versions: number; editors_share: boolean; items?: number; vault?: string | null };
export type DriveFile = { id: string; name: string; parent: string; revision: number; size: number; trashed: boolean; modified?: string };
export type Folder = { id: string; name: string; parent: string; trashed: boolean };
export type Grant = { group_id: string; name: string; role: string };
export type Group = { id: string; display_name: string };
export type Version = { revision: number; size: number; created: string };
export function record(v: unknown): v is Record<string, unknown> { return typeof v === 'object' && v !== null && !Array.isArray(v); }
export function workspace(v: unknown): v is Workspace { return record(v) && typeof v.id === 'string' && typeof v.name === 'string' && typeof v.role === 'string' && (v.kind === 'personal' || v.kind === 'shared') && typeof v.quota === 'number' && typeof v.used === 'number' && typeof v.trash_days === 'number' && typeof v.keep_versions === 'number' && typeof v.editors_share === 'boolean' && (v.items === undefined || typeof v.items === 'number') && (v.vault === undefined || v.vault === null || typeof v.vault === 'string'); }
export function file(v: unknown): v is DriveFile { return record(v) && typeof v.id === 'string' && typeof v.name === 'string' && typeof v.parent === 'string' && typeof v.revision === 'number' && typeof v.size === 'number' && typeof v.trashed === 'boolean' && (v.modified === undefined || typeof v.modified === 'string'); }
export function folder(v: unknown): v is Folder { return record(v) && typeof v.id === 'string' && typeof v.name === 'string' && typeof v.parent === 'string' && typeof v.trashed === 'boolean'; }
export function grant(v: unknown): v is Grant { return record(v) && typeof v.group_id === 'string' && typeof v.name === 'string' && typeof v.role === 'string'; }
export function group(v: unknown): v is Group { return record(v) && typeof v.id === 'string' && typeof v.display_name === 'string'; }
export function version(v: unknown): v is Version { return record(v) && typeof v.revision === 'number' && typeof v.size === 'number' && typeof v.created === 'string'; }
// HttpError keeps the status, and the server's code, step-up method and step-up action when it sends them, so
// callers can react to a conflict (409) or step_up_required without reading the message.
// wipe is a revoked device's wipe answer (device_revoked), null when the server sent none.
// from is the answer it was made of, for its headers.
export class HttpError extends Error { from: Response | null = null; constructor(message: string, readonly status: number, readonly code = '', readonly method = '', readonly action = '', readonly wipe: boolean | null = null) { super(message); } }
// ownFilesRefused is the server's refusal of My files to a dedicated installer administrator
// (internal/api allowInstallerActor); any other failure still counts.
export const ownFilesRefused = (e: unknown) => e instanceof HttpError && e.status === 403 && e.message.startsWith('Use your everyday identity');
const text = (v: unknown, k: string) => record(v) && typeof v[k] === 'string' ? v[k] : '';
export async function response(r: Response): Promise<unknown> { const v: unknown = await r.json().catch(() => null); if (!r.ok) throw Object.assign(new HttpError(text(v, 'error') || 'Drive request failed', r.status, text(v, 'code'), text(v, 'method'), text(v, 'action'), record(v) && typeof v.wipe === 'boolean' ? v.wipe : null), { from: r }); return v; }
// A stopped org (org_not_active) refuses every request for now and ends nothing: an upload under
// way waits, asking every ORG_PAUSE, and goes on where it was. PAUSED is what its row says.
export const ORG_PAUSE = 30_000;
export const PAUSED = 'Paused while your organization is not active. It goes on by itself; keep this page open.';
export async function orgStopped(r: Response): Promise<boolean> { return r.status === 403 && text(await r.clone().json().catch(() => null), 'code') === 'org_not_active'; }
export async function list<T>(url: string, guard: (v: unknown) => v is T): Promise<T[]> { const v = await response(await fetch(url)); if (!Array.isArray(v) || !v.every(guard)) throw new Error('Invalid server response'); return v; }
export async function change(url: string, method: string, body: unknown): Promise<unknown> { return response(await secureFetch(url, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })); }
export const bytes = (n: number) => n < 1024 ? `${n} B` : n < 1048576 ? `${(n / 1024).toFixed(1)} KiB` : n < 1073741824 ? `${(n / 1048576).toFixed(1)} MiB` : `${(n / 1073741824).toFixed(1)} GiB`;

export async function remove(url: string, body?: unknown): Promise<unknown> { return response(await secureFetch(url, body === undefined ? { method: 'DELETE' } : { method: 'DELETE', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })); }

export function breadcrumb(folders: Folder[], id: string): Folder[] {
  const byID = new Map(folders.map(f => [f.id, f]));
  const out: Folder[] = [];
  const seen = new Set<string>();
  for (let at = byID.get(id); at && !seen.has(at.id); at = byID.get(at.parent)) { seen.add(at.id); out.unshift(at); }
  return out;
}

// SHARED_WITH_ME is the sidebar selection for items shared with the user; never a workspace ID.
export const SHARED_WITH_ME = 'shared-with-me';

export const extension = (name: string) => { const dot = name.lastIndexOf('.'); return dot > 0 ? name.slice(dot + 1).toLowerCase() : ''; };

// hasEditor reports whether the whiteboard can open a file. Euro-Office is removed (D10), so
// every other file downloads.
export function hasEditor(name: string): boolean { return extension(name) === 'excalidraw'; }

export function editorURL(f: { id: string }): string {
  return `/whiteboard.html?file=${encodeURIComponent(f.id)}`;
}

export type Share = { id: string; principal_kind: 'user' | 'group'; principal_id: string; name: string; role: string };
export type SharedItem = { kind: 'file' | 'folder'; id: string; workspace: string; workspace_name: string; parent: string; name: string; role: string };
// key: they have opened Drive, so files can be encrypted for them. address comes with people folders.
export type Person = { id: string; name: string; username: string; address?: string; key?: boolean };
export function share(v: unknown): v is Share { return record(v) && typeof v.id === 'string' && (v.principal_kind === 'user' || v.principal_kind === 'group') && typeof v.principal_id === 'string' && typeof v.name === 'string' && typeof v.role === 'string'; }
export function sharedItem(v: unknown): v is SharedItem { return record(v) && (v.kind === 'file' || v.kind === 'folder') && ['id', 'workspace', 'workspace_name', 'parent', 'name', 'role'].every(k => typeof v[k] === 'string'); }
export function person(v: unknown): v is Person { return record(v) && typeof v.id === 'string' && typeof v.name === 'string' && typeof v.username === 'string'; }
