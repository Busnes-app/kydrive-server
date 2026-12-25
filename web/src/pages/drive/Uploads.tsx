import { useCallback, useRef, useState } from 'react';
import { secureFetch } from '../../api';
import { HttpError, PAUSED, bytes, file, folder, list } from './client';
import type { DriveFile, Folder } from './client';
import { UploadInterrupted, freeName, makeFolders, sendUpload, startUpload } from './upload';
import type { Entry, Session, Target } from './upload';
import { names } from '../../brand';
import { KnownEncrypted, refuseReadable } from '../../vault/known';

type Upload = { key: number; file: File; workspace: string; parent: string; target: Target; done: number; finished: boolean; error: string; conflict: boolean; paused?: boolean; session?: Session };

// Choice is what to do with files whose name is already taken in their folder.
export type Choice = 'replace' | 'keep' | 'cancel';
// Decide asks the user once per batch, naming the files that clash.
export type Decide = (names: string[]) => Promise<Choice>;

// Listing loads what an upload's folder holds now, so a choice uses fresh revisions. The default
// lists the whole workspace; Shared with me, which cannot, lists the one shared folder.
export type Listing = (workspace: string, parent: string) => Promise<{ files: DriveFile[]; folders: Folder[] }>;
const workspaceListing: Listing = async workspace => {
  const [files, folders] = await Promise.all([list(`/api/drive/workspaces/${workspace}/files?trash=false`, file), list(`/api/drive/workspaces/${workspace}/folders?trash=false`, folder)]);
  return { files: files.filter(f => !f.trashed), folders: folders.filter(d => !d.trashed) };
};

// targetFor applies a choice to one clashing upload: a new version of the existing file, or a
// numbered name nothing in the folder uses yet (taken grows so a batch never picks one twice).
function targetFor(choice: 'replace' | 'keep', name: string, existing: DriveFile, taken: Set<string>): Target {
  if (choice === 'replace') return { name, replace: { id: existing.id, revision: existing.revision } };
  const free = freeName(name, taken);
  taken.add(free);
  return { name: free };
}

// useUploads runs uploads one at a time and calls onIdle when the queue drains. Nothing is sent, not even
// what was begun before, into a workspace that this browser knows as encrypted for user.
export function useUploads(onIdle: () => void, user: string, listing: Listing = workspaceListing) {
  const listed = useRef(listing);
  listed.current = listing;
  const [items, setItems] = useState<Upload[]>([]);
  const queue = useRef(Promise.resolve());
  const pending = useRef(0);
  const nextKey = useRef(0);
  const update = (key: number, patch: Partial<Upload>) => setItems(xs => xs.map(x => x.key === key ? { ...x, ...patch } : x));

  const enqueue = useCallback((u: Upload) => {
    pending.current++;
    queue.current = queue.current.then(async () => {
      let session = u.session, acked = 0;
      try {
        const onPaused = (paused: boolean) => update(u.key, { paused });
        const before = () => refuseReadable(user, u.workspace);
        session ??= await startUpload(u.workspace, u.parent, u.file, u.target, { onPaused, before });
        update(u.key, { session, error: '', conflict: false });
        await sendUpload(session, u.file, done => { acked = done; update(u.key, { done }); }, { onPaused, before });
        update(u.key, { finished: true, done: u.file.size, session: undefined });
      } catch (e) {
        if (e instanceof UploadInterrupted) {
          update(u.key, { error: e.message, session: e.session });
        } else if (!session && e instanceof HttpError && e.status === 409) {
          // The name was taken (or the file changed) after the batch was checked: ask again.
          update(u.key, { conflict: true, error: '' });
        } else if (session && !(e instanceof KnownEncrypted) && (!(e instanceof HttpError) || [502, 503, 504].includes(e.status) || (e.status === 409 && e.message.includes('already completing')))) {
          // Not refused: no answer, a proxy or restart in the way, or a completion still running
          // (the server will not cancel that either). Any other 409, such as a file changed since
          // the start, never clears and is freed below. The bytes stay staged, so Retry resumes
          // from what the server acknowledged and completes without resending.
          update(u.key, { error: e instanceof Error ? e.message : 'Upload failed', session: { ...session, received: acked } });
        } else if (u.session && acked === u.file.size && e instanceof HttpError && e.status === 403) {
          // A retry of a completion whose answer was lost (a proxy timeout) is refused because
          // that completion may have published the file and dropped its session. Only the user
          // can tell, so say so instead of inviting a second copy.
          update(u.key, { error: `The connection dropped while ${names.drive} was saving this file, so it may already be in the folder. Check there before uploading it again.`, session: undefined });
        } else {
          // A refused upload, here or by the server, cannot be resumed; free its session now rather than at expiry.
          if (session) void secureFetch(`/api/drive/upload-sessions/${session.id}`, { method: 'DELETE' }).catch(() => {});
          update(u.key, { error: e instanceof Error ? e.message : 'Upload failed', session: undefined });
        }
      } finally {
        if (--pending.current === 0) onIdle();
      }
    });
  }, [onIdle, user]);

  const add = useCallback(async (workspace: string, parent: string, tree: { dirs: string[][]; files: Entry[] }, folders: Folder[], decide: Decide) => {
    refuseReadable(user, workspace);
    const ids = await makeFolders(workspace, parent, tree.dirs, folders);
    if (tree.files.length === 0) { onIdle(); return; }
    const existing = (await listed.current(workspace, parent)).files;
    const placed = tree.files.map(e => ({ file: e.file, parent: ids.get(e.dirs.join('/')) ?? parent }));
    const clash = (p: { file: File; parent: string }) => existing.find(f => f.parent === p.parent && f.name === p.file.name);
    const clashing = placed.filter(clash);
    const choice = clashing.length ? await decide(clashing.map(p => p.file.name)) : 'cancel';
    refuseReadable(user, workspace);
    const taken = new Map<string, Set<string>>();
    const namesIn = (folder: string) => { let s = taken.get(folder); if (!s) taken.set(folder, s = new Set(existing.filter(f => f.parent === folder).map(f => f.name))); return s; };
    const fresh: Upload[] = [];
    for (const p of placed) {
      const found = clash(p);
      if (found && choice === 'cancel') continue;
      const target = found ? targetFor(choice as 'replace' | 'keep', p.file.name, found, namesIn(p.parent)) : { name: p.file.name };
      if (!found) namesIn(p.parent).add(p.file.name);
      fresh.push({ key: nextKey.current++, file: p.file, workspace, parent: p.parent, target, done: 0, finished: false, error: '', conflict: false });
    }
    if (fresh.length === 0) { onIdle(); return; }
    setItems(xs => [...xs, ...fresh]);
    fresh.forEach(enqueue);
  }, [enqueue, onIdle, user]);

  const retry = useCallback((u: Upload) => { update(u.key, { error: '' }); enqueue(u); }, [enqueue]);
  // resolve answers a clash found by the server for one upload.
  const resolve = useCallback(async (u: Upload, choice: Choice) => {
    if (choice === 'cancel') { setItems(xs => xs.filter(x => x.key !== u.key)); return; }
    try {
      refuseReadable(user, u.workspace);
      const { files: existing, folders } = await listed.current(u.workspace, u.parent);
      const found = existing.find(f => f.parent === u.parent && f.name === u.target.name);
      const siblings = [...existing, ...folders].filter(x => x.parent === u.parent);
      const taken = new Set([u.target.name, ...siblings.map(x => x.name)]);
      // Keep both always picks a new name; Replace with nothing left to replace uploads it as new,
      // and a name a folder holds cannot be replaced, so it takes a new name too.
      const held = !found && siblings.some(x => x.name === u.target.name);
      const target = choice === 'keep' || held ? { name: freeName(u.target.name, taken) } : found ? targetFor('replace', u.target.name, found, taken) : { name: u.target.name };
      const next = { ...u, target, conflict: false, error: '' };
      update(u.key, next);
      enqueue(next);
    } catch (e) { update(u.key, { error: e instanceof Error ? e.message : 'Upload failed' }); }
  }, [enqueue, user]);
  const clear = useCallback(() => setItems(xs => xs.filter(x => !x.finished)), []);
  return { items, add, retry, resolve, clear };
}

export function UploadList({ items, retry, resolve, clear }: Pick<ReturnType<typeof useUploads>, 'items' | 'retry' | 'resolve' | 'clear'>) {
  if (items.length === 0) return null;
  const finished = items.filter(item => item.finished).length;
  return <section className="drive-uploads" aria-label="Uploads">
    <div className="drive-uploads-head">
      <span role="status">{finished === items.length ? `${finished} ${finished === 1 ? 'file' : 'files'} uploaded` : `Uploading ${finished} of ${items.length}`}</span>
      {finished > 0 && <button className="btn-ghost btn-sm" onClick={clear}>Clear finished</button>}
    </div>
    <ul>{items.map(u => <li key={u.key}>
      <span title={u.target.name}>{u.target.name}{u.target.replace ? ' · new version' : ''}</span>
      <progress max={u.file.size || 1} value={u.finished ? u.file.size || 1 : u.done} aria-label={`Upload progress for ${u.target.name}`} />
      <span>{u.finished ? 'Done' : u.error || u.conflict ? '' : `${bytes(u.done)} of ${bytes(u.file.size)}`}</span>
      {u.paused && <span role="status">{PAUSED}</span>}
      {u.conflict && <div className="drive-upload-problem"><span role="alert">A file named {u.target.name} already exists here.</span>
        <button className="btn-sm" onClick={() => void resolve(u, 'replace')}>Replace (new version)</button>
        <button className="btn-secondary btn-sm" onClick={() => void resolve(u, 'keep')}>Keep both</button>
        <button className="btn-ghost btn-sm" onClick={() => void resolve(u, 'cancel')}>Cancel</button></div>}
      {u.error && <div className="drive-upload-problem"><span role="alert">{u.error}</span><button className="btn-secondary btn-sm" onClick={() => retry(u)}>Retry</button></div>}
    </li>)}</ul>
  </section>;
}
