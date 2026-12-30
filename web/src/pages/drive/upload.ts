import { secureFetch } from '../../api';
import { ORG_PAUSE, change, file, folder, orgStopped, record, response } from './client';
import type { DriveFile, Folder } from './client';

// Resumable uploads: the server counts what it has stored, so every resume starts from its count.
// A chunk must finish inside the proxy's 60 s timeout on a slow link, so the first is small and
// each next one is sized to about TARGET_MS of the measured rate, between MIN_CHUNK and CHUNK.
export const CHUNK = 32 << 20;
export const MIN_CHUNK = 256 << 10;
const TARGET_MS = 15_000;
// Answers that mean a proxy or restart was in the way, not a refusal: retry from the server's count.
const transient = (status: number) => status === 408 || status === 502 || status === 503 || status === 504;

export type Session = { id: string; size: number; received: number };
export function session(v: unknown): v is Session { return record(v) && typeof v.id === 'string' && typeof v.size === 'number' && typeof v.received === 'number'; }

// UploadInterrupted keeps the session so Retry resumes instead of starting over.
export class UploadInterrupted extends Error { constructor(readonly session: Session) { super('Upload interrupted; retry to resume'); } }

// before is asked before each request that writes, and stops the upload by throwing.
type Options = { chunk?: number; retries?: number; wait?: (ms: number) => Promise<void>; clock?: () => number; onPaused?: (paused: boolean) => void; before?: () => void };
const pause = (ms: number) => new Promise<void>(r => setTimeout(r, ms));

// whenActive sends a request again until the org is active. The refusal changed nothing.
async function whenActive(send: () => Promise<Response>, { wait = pause, onPaused, before }: Options): Promise<Response> {
  let paused = false;
  try {
    for (;;) {
      before?.();
      const r = await send();
      if (!await orgStopped(r)) return r;
      if (!paused) onPaused?.(paused = true);
      await wait(ORG_PAUSE);
    }
  } finally { if (paused) onPaused?.(false); }
}

// Target is where an upload lands: a new file called name, or a new version of an existing file.
export type Target = { name: string; replace?: { id: string; revision: number } };

export async function startUpload(workspace: string, parent: string, f: File, target: Target = { name: f.name }, options: Options = {}): Promise<Session> {
  const body = target.replace ? { file: target.replace.id, revision: target.replace.revision, size: f.size } : { parent, name: target.name, size: f.size };
  const v = await response(await whenActive(() => secureFetch(`/api/drive/workspaces/${workspace}/upload-sessions`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }), options));
  if (!session(v)) throw new Error('Invalid upload response');
  return v;
}

// chunk is the largest chunk sent (CHUNK by default); clock is for tests.
export async function sendUpload(s: Session, f: File, onProgress: (done: number) => void, { chunk = CHUNK, retries = 3, wait = pause, clock = Date.now, onPaused, before }: Options = {}): Promise<DriveFile> {
  const url = `/api/drive/upload-sessions/${s.id}`;
  const least = Math.min(MIN_CHUNK, chunk);
  let offset = s.received, failures = 0, size = least;
  onProgress(offset);
  while (offset < s.size) {
    before?.(); // out of the try below, which takes an error for a lost connection
    const end = Math.min(offset + size, s.size);
    const began = clock();
    let r: Response | undefined;
    try {
      const from = offset;
      r = await whenActive(() => secureFetch(url, { method: 'PUT', headers: { 'Content-Range': `bytes ${from}-${end - 1}/${s.size}`, 'Content-Type': 'application/octet-stream' }, body: f.slice(from, end) }), { wait, onPaused, before });
    } catch { /* no answer: retried below */ }
    if (!r || transient(r.status)) {
      // Too slow or cut off: start small again, from wherever the server got to.
      size = least;
      if (++failures > retries) throw new UploadInterrupted({ ...s, received: offset });
      await wait(1000 * 2 ** failures);
      try { const v = await response(await fetch(url)); if (session(v)) offset = v.received; } catch { /* retry from offset */ }
      continue;
    }
    const resume = Number(r.headers.get('Upload-Offset'));
    if (r.status === 409 && Number.isSafeInteger(resume) && resume !== offset) { offset = resume; onProgress(offset); continue; }
    if (!r.ok) await response(r); // throws the server's message
    size = Math.min(chunk, Math.max(least, Math.floor((end - offset) * TARGET_MS / Math.max(1, clock() - began))));
    offset = end; failures = 0;
    onProgress(offset);
  }
  const done = await response(await whenActive(() => secureFetch(`${url}/complete`, { method: 'POST' }), { wait, onPaused, before }));
  if (!file(done)) throw new Error('Invalid upload response');
  return done;
}

// A file to upload and the folder names leading to it from the upload target.
export type Entry = { dirs: string[]; file: File };
type Unread = (path: string, folder: boolean) => void;

// fromDataTransfer must run inside the drop handler: the items are gone once it returns.
// Without an entry (no directory support), a dropped item is taken as a plain file.
// unread hears the path of each file that can't be read, and of each folder whose list of files ends in an
// error (what was listed before is still taken), and the rest goes on; without it the first one ends the reading.
export async function fromDataTransfer(dt: DataTransfer, unread?: Unread): Promise<{ dirs: string[][]; files: Entry[] }> {
  const items = Array.from(dt.items).filter(i => i.kind === 'file').map(i => ({ entry: i.webkitGetAsEntry(), file: i.getAsFile() }));
  const tree = await walk(items.flatMap(i => i.entry ? [i.entry] : []), unread);
  for (const i of items) if (!i.entry && i.file) tree.files.push({ dirs: [], file: i.file });
  return tree;
}

export async function walk(roots: FileSystemEntry[], unread?: Unread): Promise<{ dirs: string[][]; files: Entry[] }> {
  const dirs: string[][] = [], files: Entry[] = [];
  const visit = async (entry: FileSystemEntry, path: string[]): Promise<void> => {
    try { await read(entry, path); } catch (e) { if (!unread) throw e; unread([...path, entry.name].join('/'), !entry.isFile); }
  };
  const read = async (entry: FileSystemEntry, path: string[]): Promise<void> => {
    if (entry.isFile) {
      files.push({ dirs: path, file: await new Promise<File>((ok, fail) => (entry as FileSystemFileEntry).file(ok, fail)) });
      return;
    }
    const here = [...path, entry.name];
    dirs.push(here);
    const reader = (entry as FileSystemDirectoryEntry).createReader();
    // readEntries returns at most ~100 entries per call; read until it returns none.
    for (;;) {
      const batch = await new Promise<FileSystemEntry[]>((ok, fail) => reader.readEntries(ok, fail));
      if (batch.length === 0) break;
      for (const child of batch) await visit(child, here);
    }
  };
  for (const root of roots) await visit(root, []);
  return { dirs, files };
}

// fromFolderInput reads <input webkitdirectory> files, whose relative paths name their folders.
export function fromFolderInput(list: FileList): { dirs: string[][]; files: Entry[] } {
  const files = Array.from(list).map(f => ({ dirs: f.webkitRelativePath.split('/').slice(0, -1), file: f }));
  const seen = new Set<string>(), dirs: string[][] = [];
  for (const { dirs: d } of files) for (let i = 1; i <= d.length; i++) { const key = d.slice(0, i).join('/'); if (!seen.has(key)) { seen.add(key); dirs.push(d.slice(0, i)); } }
  return { dirs, files };
}

// makeFolders creates the dropped folder tree under parent, parents first, reusing folders that
// already exist. It returns the folder id for each path ("" for the target itself).
export async function makeFolders(workspace: string, parent: string, dirs: string[][], existing: Folder[]): Promise<Map<string, string>> {
  const ids = new Map<string, string>([['', parent]]);
  const known = [...existing];
  for (const path of [...dirs].sort((a, b) => a.length - b.length)) {
    const key = path.join('/'), under = ids.get(path.slice(0, -1).join('/')) ?? parent, name = path[path.length - 1];
    if (ids.has(key)) continue;
    let found = known.find(d => !d.trashed && d.parent === under && d.name === name);
    if (!found) {
      const created = await change(`/api/drive/workspaces/${workspace}/folders`, 'POST', { parent: under, name });
      if (!folder(created)) throw new Error('Invalid folder response');
      known.push(created);
      found = created;
    }
    ids.set(key, found.id);
  }
  return ids;
}

// NAME_MAX is the longest name the drive takes, in bytes of UTF-8. fitName shortens name before its
// extension until it and end, put in between, fit.
const NAME_MAX = 255;
export function fitName(name: string, end = ''): string {
  const size = (s: string) => new TextEncoder().encode(s).length, dot = name.lastIndexOf('.');
  const ext = dot > 0 && size(name.slice(dot)) < NAME_MAX / 2 ? name.slice(dot) : '';
  let base = name.slice(0, name.length - ext.length);
  if (size(base + end + ext) > NAME_MAX) {
    const letters = Array.from(base);
    for (let over = size(base + end + ext) - NAME_MAX; over > 0;) over -= size(letters.pop()!);
    base = letters.join('');
  }
  return base + end + ext;
}

// numbered is name with " (n)" before its extension, as the server numbers guest uploads.
export function numbered(name: string, n: number): string { return fitName(name, ` (${n})`); }

// freeName is the first numbered form of name that no name in taken uses.
export function freeName(name: string, taken: Set<string>): string {
  for (let n = 2; ; n++) { const candidate = numbered(name, n); if (!taken.has(candidate)) return candidate; }
}
