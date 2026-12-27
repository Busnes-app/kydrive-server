import { useCallback, useEffect, useRef, useState } from 'react';
import type { Dispatch, SetStateAction } from 'react';
import { ArrowLeft, ChevronRight, Copy, Download, ExternalLink, FolderInput, FolderOpen, FolderPlus, FolderUp, History, PenLine, RefreshCw, RotateCcw, Share2, Trash2, Upload, X } from 'lucide-react';
import { HttpError, bytes, breadcrumb, change, ownFilesRefused, editorURL, file, folder, hasEditor, grant, group, list, record, remove, response, version, workspace } from './drive/client';
import { WorkspaceAdmin } from './drive/WorkspaceAdmin';
import { ServiceTokens } from './drive/ServiceTokens';
import { MoveDialog } from './drive/MoveDialog';
import { ShareDialog } from './drive/ShareDialog';
import { FileIcon, FolderIcon, iconFor } from './drive/FileIcon';
import { Versions } from './drive/Versions';
import { UploadList, useUploads } from './drive/Uploads';
import type { Choice } from './drive/Uploads';
import { fromDataTransfer, fromFolderInput } from './drive/upload';
import type { Entry } from './drive/upload';
import type { Item, Mode } from './drive/MoveDialog';
import type { DriveFile, Folder, Grant, Group, Version, Workspace } from './drive/client';
import { Alert } from '../components/Alert';
import { Dialog, useConfirm } from '../components/Dialog';
import { Menu } from '../components/Menu';
import { Tabs } from '@base-ui/react/tabs';
import { useStepUp } from '../components/StepUp';
import { useDraft } from '../components/draft';
import type { MenuEntry } from '../components/Menu';
import { When } from '../components/When';
import { names } from '../brand';
import { EncryptedDrive } from '../vault/EncryptedDrive';
import { OtherVault } from '../vault/OtherVault';
import { DeviceWiped, onDeviceWiped, vaultConfigFrom } from '../vault/client';
import { knownVault } from '../vault/known';
import type { FolderList } from '../vault/DownloadAll';
import { DeletedFolder, NewFolder, asWorkspace, loadFolders, titleOf } from '../vault/people';
import type { PeopleFolder, VaultConfig, VaultSession } from '../vault/client';

export type { Workspace } from './drive/client';

// SharedFolders are the folders people share with this account; make says if it can make one.
export type SharedFolders = { folders: PeopleFolder[]; make: boolean };

export type DocumentKind = 'whiteboard';
export const extensions: Record<DocumentKind, string> = { whiteboard: 'excalidraw' };
export const documentKinds: [DocumentKind, string][] = [['whiteboard', 'New whiteboard']];

// trashNotice tells what happens to trash. A workspace's trash_days of 0 follows the drive-wide
// setting (default 90 days), which only administrators can read, so it never promises forever.
export function trashNotice(days: number): string {
  return days > 0 ? `Items here are deleted permanently after ${days} days.` : 'Items here may be deleted permanently after the trash period your administrator sets.';
}

// parentsFirst orders chosen trashed folders so each comes after every trashed ancestor.
export function parentsFirst(chosen: Folder[], trashed: Folder[]): Folder[] {
  const parent = new Map(trashed.map(d => [d.id, d.parent]));
  const depth = (d: Folder) => { let n = 0; for (let p = parent.get(d.id); p !== undefined && parent.has(p) && n < parent.size; p = parent.get(p)) n++; return n; };
  return chosen.map(d => ({ d, n: depth(d) })).sort((a, b) => a.n - b.n).map(x => x.d);
}

// outermost drops chosen items inside a chosen folder: purging the folder already takes them,
// and a second purge of one would fail and stop the rest.
export function outermost<T extends { parent: string }>(items: T[], chosenFolders: Folder[], all: Folder[]): T[] {
  const chosen = new Set(chosenFolders.map(d => d.id));
  const parent = new Map(all.map(d => [d.id, d.parent]));
  const covered = (id: string | undefined) => { for (let n = 0; id && n <= parent.size; id = parent.get(id), n++) if (chosen.has(id)) return true; return false; };
  return items.filter(x => !covered(x.parent));
}

// setTrashBatch trashes or restores chosen items. Restore puts folders back parents first: one
// restored while its parent is still in the trash comes back at the top. An item its folder's
// restore already brought back answers 409 and is then done, not failed; one trashed on its own
// is restored after its folder. The trash is listed at most once between successful changes.
export async function setTrashBatch(workspace: string, folders: Folder[], files: DriveFile[], allTrashed: Folder[], trashed: boolean): Promise<void> {
  let inTrash: Set<string> | null = null;
  const put = async (kind: 'files' | 'folders', id: string, body: Record<string, unknown>) => {
    try { await change(`/api/drive/${kind}/${id}/trash`, 'PUT', { ...body, trashed }); inTrash = null; } catch (e) {
      if (trashed || !(e instanceof HttpError) || e.status !== 409) throw e;
      inTrash ??= new Set([...await list(`/api/drive/workspaces/${workspace}/files?trash=true`, file), ...await list(`/api/drive/workspaces/${workspace}/folders?trash=true`, folder)].filter(x => x.trashed).map(x => x.id));
      if (inTrash.has(id)) throw e;
    }
  };
  for (const d of trashed ? folders : parentsFirst(folders, allTrashed)) await put('folders', d.id, {});
  for (const f of files) await put('files', f.id, { revision: f.revision });
}

type Permission = { workspace: string; group: string; role: string };
const isPermission = (v: unknown): v is Permission => record(v) && ['workspace', 'group', 'role'].every(k => typeof v[k] === 'string');

// hosted: the server stores only end-to-end encrypted files (settings e2e_only) and refuses the
// plaintext upload, download, document and guest-link routes, so only the vault view is offered.
export function Drive({ admin, workspaces, onWorkspacesChange, selected, onSelectWorkspace, openInNewTab, userId, hosted = false, people = null, onPeopleChange, makingFolder = false, onMakingFolder }: { admin: boolean; workspaces: Workspace[]; onWorkspacesChange: (workspaces: Workspace[]) => void; selected: string; onSelectWorkspace: Dispatch<SetStateAction<string>>; openInNewTab: boolean; userId?: string; hosted?: boolean;
  people?: SharedFolders | null; onPeopleChange?: (people: SharedFolders) => void; makingFolder?: boolean; onMakingFolder?: (making: boolean) => void }) {
  const fileTarget = openInNewTab ? { target: '_blank', rel: 'noreferrer' } : {};
  const [newDocument, setNewDocument] = useState<{ kind: DocumentKind; name: string } | null>(null);
  const [newFolderOpen, setNewFolderOpen] = useState(false);
  const uploadInput = useRef<HTMLInputElement>(null);
  const folderInput = useRef<HTMLInputElement>(null);
  const [dragging, setDragging] = useState(false);
  const [view, setView] = useState<'files' | 'settings'>('files');
  const [files, setFiles] = useState<DriveFile[]>([]);
  const [folders, setFolders] = useState<Folder[]>([]);
  const [parent, setParent] = useState('');
  const [trash, setTrash] = useState(false);
  const [grants, setGrants] = useState<Grant[]>([]);
  const [groups, setGroups] = useState<Group[]>([]);
  const [identityURL, setIdentityURL] = useState('');
  const [quota, setQuota] = useState(1024);
  const [trashDays, setTrashDays] = useState(0);
  const [keepVersions, setKeepVersions] = useState(0);
  const [newFolder, setNewFolder] = useState('');
  const [groupID, setGroupID] = useState('');
  const [role, setRole] = useState('reader');
  const [history, setHistory] = useState<{ file: DriveFile; versions: Version[] } | null>(null);
  const [dialog, setDialog] = useState<{ mode: Mode; item: Item } | null>(null);
  const [sharing, setSharing] = useState<{ kind: 'file' | 'folder'; id: string; name: string } | null>(null);
  const [clash, setClash] = useState<{ names: string[]; answer: (c: Choice) => void } | null>(null);
  const [message, setMessage] = useState('');
  const [busy, setBusy] = useState(false);
  // Checked rows, keyed `file:<id>` or `folder:<id>`; cleared whenever the listing changes place.
  const [picked, setPicked] = useState<Set<string>>(new Set());
  const [confirm, confirmNode] = useConfirm();
  const [stepUp, stepUpNode] = useStepUp();
  const draft = useDraft('permission', isPermission);
  // The workspace whose settings a confirmation at KyIdentity left. The first load goes back to it.
  const [returned, setReturned] = useState('');
  const left = useRef('');
  useEffect(() => { const kept = draft.take(); if (kept) { left.current = kept.workspace; setGroupID(kept.group); setRole(kept.role); } }, []);
  // The web vault: undefined while loading, null when this server has it off.
  const [vaultConfig, setVaultConfig] = useState<VaultConfig | null | undefined>(undefined);
  // Workspaces whose vault binding was refused because they hold plaintext files (start empty).
  const [plaintext, setPlaintext] = useState<Set<string>>(new Set());
  const current = workspaces.find(w => w.id === selected);
  // The folders people share are listed once this browser's key is unlocked: every request is signed.
  const [vault, setVault] = useState<VaultSession | null>(null);
  const joined = useRef<{ id: string; names: string[]; missing: string } | null>(null); // who came in as a folder was made, said once
  const [farewell, setFarewell] = useState('');
  const shared = people?.folders.find(f => f.id === selected);
  const mounted = useRef(true);
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; }; }, []);
  const make = vaultConfig?.people_folders === true;
  const [wiped, setWiped] = useState(false);
  // A wiped device keeps no names on the screen, whichever request heard of it; the folder that is open
  // stays, to say what happened.
  const unlocked = (s: VaultSession | null) => {
    setVault(s); setWiped(!s);
    if (s) return;
    joined.current = null; setFarewell(''); onMakingFolder?.(false);
    if (people) onPeopleChange?.({ make: false, folders: people.folders.filter(f => f.id === selected).map(f => ({ ...f, name: '' })) });
  };
  const forgetAll = useRef(unlocked);
  forgetAll.current = unlocked;
  useEffect(() => onDeviceWiped(() => forgetAll.current(null)), []);
  const [folderList, setFolderList] = useState<FolderList>(hosted ? 'loading' : 'listed');
  // left: a person waits for the list, until then (loadFolders).
  const loadShared = useCallback(async (left?: () => boolean) => {
    if (!hosted || !vault) return;
    let listed = false;
    try { await loadFolders(vault, folders => { listed = true; if (mounted.current) onPeopleChange?.({ folders, make }); }, left); }
    finally { if (mounted.current && !left?.()) setFolderList(was => listed || was === 'listed' ? 'listed' : 'failed'); }
  }, [hosted, vault, make, onPeopleChange]);
  useEffect(() => { let live = true; void loadShared(() => !live).catch(() => {}); return () => { live = false; }; }, [loadShared, selected]);
  // A folder that is no longer listed was deleted, or somebody took this account out of it.
  const opened = useRef<PeopleFolder | null>(null);
  useEffect(() => {
    if (shared) { if (opened.current?.id !== shared.id) setFarewell(''); opened.current = shared; }
    else if (people && opened.current?.id === selected) { setFarewell(`You are no longer in “${titleOf(opened.current)}”.`); opened.current = null; onSelectWorkspace(''); }
  }, [people, selected]);
  const path = breadcrumb(folders, parent);
  const pageTitle = view === 'settings' ? 'Workspace settings' : trash ? 'Trash' : path.at(-1)?.name ?? current?.name ?? 'Workspaces';
  const visibleFolders = trash ? folders : folders.filter(d => d.parent === parent);
  const visibleFiles = files.filter(f => trash || f.parent === parent);
  const canEdit = current?.role === 'editor' || current?.role === 'manager';
  const canPurge = current?.role === 'manager';
  const canManage = current?.kind === 'shared' && (admin || current.role === 'manager');
  const canShare = canPurge || (canEdit && current?.editors_share === true);
  const generation = useRef(0);
  // Unmounted (say, an opened link switched to Shared with me): a reload in flight is stale and
  // must not pick My files.
  useEffect(() => () => { generation.current++; }, []);
  const shown = useRef({ selected, trash });
  shown.current = { selected, trash };
  const reload = useCallback(async () => {
    // Load the view on screen now, not the one an earlier action started from,
    // and let a newer reload win over an older one still in flight.
    const { selected, trash } = shown.current;
    const mine = ++generation.current;
    const stale = () => mine !== generation.current;
    // A dedicated installer administrator has no My files (403) but still manages shared workspaces.
    await change('/api/drive/personal-workspace', 'POST', {}).catch(e => { if (!ownFilesRefused(e)) throw e; });
    const listWorkspaces = await list(`/api/drive/workspaces${admin ? '?admin=true' : ''}`, workspace);
    if (stale()) return;
    onWorkspacesChange(listWorkspaces);
    if (!selected) {
      const back = listWorkspaces.find(w => w.id === left.current);
      if (back) setReturned(back.id);
      const personal = back || listWorkspaces.find(w => w.kind === 'personal') || listWorkspaces[0];
      // Only if still nothing is chosen: an opened link may have picked Shared with me in the same batch.
      if (personal) onSelectWorkspace(cur => cur || personal.id);
      return;
    }
    const currentWS = listWorkspaces.find(w => w.id === selected);
    const [fs, ds] = currentWS?.role ? await Promise.all([list(`/api/drive/workspaces/${selected}/files?trash=${trash}`, file), list(`/api/drive/workspaces/${selected}/folders?trash=${trash}`, folder)]) : [[], []];
    const gs = currentWS?.kind === 'shared' && (admin || currentWS.role === 'manager') ? await list(`/api/drive/workspaces/${selected}/grants`, grant) : [];
    if (stale()) return;
    setFiles(fs); setFolders(ds); setGrants(gs);
  }, [admin, selected, trash, onWorkspacesChange, onSelectWorkspace]);
  const uploads = useUploads(useCallback(() => { void reload().catch(e => setMessage(e instanceof Error ? e.message : 'Drive unavailable')); }, [reload]), userId ?? '');
  useEffect(() => { setTrashDays(current?.trash_days ?? 0); setKeepVersions(current?.keep_versions ?? 0); }, [current?.id, current?.trash_days, current?.keep_versions]);
  useEffect(() => { if (current) setQuota(Math.round(current.quota / 1048576)); }, [current?.id, current?.quota]);
  // A search result in another workspace opens its folder once that workspace is selected.
  // Rows of the previous workspace must not linger under the new one: Rename and Move would send them there.
  useEffect(() => { setFiles([]); setFolders([]); setGrants([]); setParent(''); setHistory(null); setView(selected && selected === returned ? 'settings' : 'files'); if (selected) setReturned(r => r === selected ? r : ''); }, [selected]);
  useEffect(() => setPicked(new Set()), [selected, parent, trash]);
  const canDrop = (dt: DataTransfer) => canEdit && !trash && view === 'files' && dt.types.includes('Files');
  useEffect(() => { void reload().catch(e => setMessage(e instanceof Error ? e.message : 'Drive unavailable')); }, [reload]);
  useEffect(() => { if (!canManage) return; let active = true; void (async () => { const v = await response(await fetch(admin ? '/api/drive/directory' : `/api/drive/workspaces/${selected}/directory`)); if (!active) return; if (!record(v) || !Array.isArray(v.groups) || !v.groups.every(group)) throw new Error('Invalid directory'); setGroups(v.groups); if (typeof v.identity_url === 'string' && v.identity_url.startsWith('https://')) setIdentityURL(v.identity_url); })().catch(e => { if (active) setMessage(e instanceof Error ? e.message : 'Directory unavailable'); }); return () => { active = false; }; }, [admin, selected, canManage]);
  useEffect(() => {
    let live = true;
    void fetch('/api/vault/config').then(response).then(v => {
      if (live) setVaultConfig(vaultConfigFrom(v));
    }).catch(() => { if (live) setVaultConfig(null); });
    return () => { live = false; };
  }, []);
  function startDocument(kind: DocumentKind) {
    const extension = extensions[kind];
    const base = `Untitled ${kind}`;
    let name = base;
    let suffix = 2;
    const names = new Set(files.filter(f => !f.trashed && f.parent === parent).map(f => f.name.toLowerCase()));
    while (names.has(`${name}.${extension}`.toLowerCase())) name = `${base} (${suffix++})`;
    setMessage('');
    setNewDocument({ kind, name });
  }
  // Every workspace is a vault (D14: one that still holds plaintext files stays as it is).
  const encrypted = current?.vault ? vaultConfig !== null : vaultConfig && current?.items === 0 && !plaintext.has(current.id);
  // A workspace this browser knows as encrypted never gets the plaintext view, whatever the server says.
  // Another tab may learn it at any time, so what the view offered asks shut again when it is used.
  const shut = () => !!current?.role && !!userId && !current.vault && !encrypted && knownVault(userId, current.id) !== null;
  const refused = shut();
  // The question goes with the view that asked it: it would keep the page busy.
  useEffect(() => { if (refused && clash) { clash.answer('cancel'); setClash(null); } }, [refused, clash]);
  // run changes nothing in a workspace that is shut by now: it only reads the list again, and the refusal shows.
  const run = (action: () => Promise<unknown>) => attempt(shut() ? async () => {} : action);
  async function attempt(action: () => Promise<unknown>) { setBusy(true); setMessage(''); try { await action(); await reload(); } catch (e) { setMessage(e instanceof Error ? e.message : 'Operation failed'); } finally { setBusy(false); } }
  // role '' takes the access away. Before a confirmation leaves the page, the choice in the form is kept.
  function setPermission(group: string, to: string) {
    void run(async () => {
      await stepUp(() => change(`/api/drive/workspaces/${selected}/grants/${group}`, 'PUT', { role: to }), () => draft.keep({ workspace: selected, group: groupID, role }));
      draft.done();
    });
  }
  // Purges can fail partway; reload either way so the list shows what is really left.
  function runPurge(action: () => Promise<unknown>) { void run(async () => { try { await action(); } catch (e) { await reload().catch(() => {}); throw e; } }); }
  async function purge(url: string, label: string) { if (await confirm({ title: `Delete ${label} permanently?`, body: 'It is removed from the drive at once and cannot be restored here; only a backup can bring it back.', confirm: 'Delete permanently', danger: true })) runPurge(() => remove(url)); }
  async function emptyTrash() {
    if (!await confirm({ title: 'Empty the trash?', body: `Everything in the trash of ${current?.name ?? 'this workspace'} is deleted permanently. Only a backup can bring it back.`, confirm: 'Empty trash', danger: true })) return;
    const trashedFolders = new Set(folders.map(d => d.id));
    runPurge(async () => {
      for (const d of folders.filter(d => !trashedFolders.has(d.parent))) await remove(`/api/drive/folders/${d.id}`);
      for (const f of files.filter(f => !trashedFolders.has(f.parent))) await remove(`/api/drive/files/${f.id}`);
    });
  }
  const decide = (names: string[]) => new Promise<Choice>(answer => setClash({ names, answer }));
  const upload = (tree: Promise<{ dirs: string[][]; files: Entry[] }> | { dirs: string[][]; files: Entry[] }) => void run(async () => uploads.add(selected, parent, await tree, folders, decide));
  const showHistory = (f: DriveFile) => void run(async () => setHistory({ file: f, versions: await list(`/api/drive/files/${f.id}/versions`, version) }));

  const folderActions = (d: Folder): MenuEntry[] => [
    { label: 'Open', icon: <FolderOpen size={16} />, onSelect: () => setParent(d.id) },
    ...(canShare ? [{ label: 'Share', icon: <Share2 size={16} />, onSelect: () => setSharing({ kind: 'folder', id: d.id, name: d.name }) }] : []),
    ...(canEdit ? ['separator' as const,
      { label: 'Rename', icon: <PenLine size={16} />, onSelect: () => setDialog({ mode: 'rename', item: { kind: 'folder', folder: d } }) },
      { label: 'Move', icon: <FolderInput size={16} />, onSelect: () => setDialog({ mode: 'move', item: { kind: 'folder', folder: d } }) },
      'separator' as const,
      { label: 'Move to trash', icon: <Trash2 size={16} />, danger: true, onSelect: () => void run(() => change(`/api/drive/folders/${d.id}/trash`, 'PUT', { trashed: true })) }] : []),
  ];
  const fileActions = (f: DriveFile): MenuEntry[] => [
    ...(hasEditor(f.name) ? [{ label: 'Open editor', icon: <ExternalLink size={16} />, href: editorURL(f), newTab: openInNewTab }] : []),
    { label: 'Download', icon: <Download size={16} />, href: `/api/drive/files/${f.id}/download` },
    ...(canShare ? [{ label: 'Share', icon: <Share2 size={16} />, onSelect: () => setSharing({ kind: 'file', id: f.id, name: f.name }) }] : []),
    'separator',
    ...(canEdit ? [{ label: 'Rename', icon: <PenLine size={16} />, onSelect: () => setDialog({ mode: 'rename', item: { kind: 'file', file: f } }) },
      { label: 'Move', icon: <FolderInput size={16} />, onSelect: () => setDialog({ mode: 'move', item: { kind: 'file', file: f } }) }] : []),
    { label: 'Copy', icon: <Copy size={16} />, onSelect: () => setDialog({ mode: 'copy', item: { kind: 'file', file: f } }) },
    { label: 'Version history', icon: <History size={16} />, onSelect: () => showHistory(f) },
    ...(canEdit ? ['separator' as const, { label: 'Move to trash', icon: <Trash2 size={16} />, danger: true, onSelect: () => void run(() => change(`/api/drive/files/${f.id}/trash`, 'PUT', { revision: f.revision, trashed: true })) }] : []),
  ];
  const enterTrash = () => { setFiles([]); setFolders([]); setTrash(true); };
  const leaveTrash = () => { if (!trash) return; setFiles([]); setFolders([]); setTrash(false); };
  const restoreButton = (onClick: () => void) => canEdit && <button className="btn-secondary" disabled={busy} onClick={onClick}>Restore</button>;
  const purgeButton = (onClick: () => void) => canPurge && <button className="btn-danger-quiet" disabled={busy} onClick={onClick}>Delete permanently</button>;

  const newMenu: MenuEntry[] = [
    { label: 'New folder', icon: <FolderPlus size={16} />, onSelect: () => { setNewFolder(''); setNewFolderOpen(true); } },
    'separator',
    ...documentKinds.map(([kind, label]) => { const Icon = iconFor(`x.${extensions[kind]}`); return { label, icon: <Icon size={16} />, onSelect: () => startDocument(kind) }; }),
    'separator',
    { label: 'Upload folder', icon: <FolderUp size={16} />, onSelect: () => folderInput.current?.click() },
  ];

  const keyOf = (kind: 'file' | 'folder', id: string) => `${kind}:${id}`;
  const visibleKeys = [...visibleFolders.map(d => keyOf('folder', d.id)), ...visibleFiles.map(f => keyOf('file', f.id))];
  const chosen = visibleKeys.filter(k => picked.has(k));
  const chosenFolders = visibleFolders.filter(d => picked.has(keyOf('folder', d.id)));
  const chosenFiles = visibleFiles.filter(f => picked.has(keyOf('file', f.id)));
  // Rows are selectable only where a bulk action exists.
  const selectable = trash ? canEdit || canPurge : canEdit;
  const toggle = (key: string, on: boolean) => setPicked(p => { const next = new Set(p); if (on) next.add(key); else next.delete(key); return next; });
  const allBox = useRef<HTMLInputElement>(null);
  useEffect(() => { if (allBox.current) allBox.current.indeterminate = chosen.length > 0 && chosen.length < visibleKeys.length; });
  const bulk = (action: () => Promise<unknown>) => void run(async () => { await action(); setPicked(new Set()); });
  const setTrashed = (trashed: boolean) => bulk(() => setTrashBatch(selected, chosenFolders, chosenFiles, folders, trashed));
  async function purgeChosen() {
    const n = chosen.length;
    if (!await confirm({ title: `Delete ${n} ${n === 1 ? 'item' : 'items'} permanently?`, body: 'They are removed from the drive at once and cannot be restored here; only a backup can bring them back.', confirm: 'Delete permanently', danger: true })) return;
    runPurge(async () => {
      for (const d of outermost(chosenFolders, chosenFolders, folders)) await remove(`/api/drive/folders/${d.id}`);
      for (const f of outermost(chosenFiles, chosenFolders, folders)) await remove(`/api/drive/files/${f.id}`);
      setPicked(new Set());
    });
  }

  const filesPanel = current && current.role && <div className={dragging ? 'panel drive-files-panel drive-drop-active' : 'panel drive-files-panel'}
    onDragOver={e => { if (canDrop(e.dataTransfer)) { e.preventDefault(); setDragging(true); } }}
    onDragLeave={e => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false); }}
    onDrop={e => { setDragging(false); if (!canDrop(e.dataTransfer)) return; e.preventDefault(); upload(fromDataTransfer(e.dataTransfer)); }}>
    {chosen.length > 0 ? <div className="drive-bulk" role="region" aria-label="Selected items">
      <span className="drive-bulk-count">{chosen.length} selected</span>
      <div className="drive-toolbar-actions">
        {trash ? <>
          {canEdit && <button className="btn-secondary" disabled={busy} onClick={() => setTrashed(false)}><RotateCcw size={16} aria-hidden="true" />Restore</button>}
          {canPurge && <button className="btn-danger-quiet" disabled={busy} onClick={() => void purgeChosen()}><Trash2 size={16} aria-hidden="true" />Delete permanently</button>}
        </> : <button className="btn-secondary" disabled={busy} onClick={() => setTrashed(true)}><Trash2 size={16} aria-hidden="true" />Move to trash</button>}
        <button className="btn-ghost" onClick={() => setPicked(new Set())}><X size={16} aria-hidden="true" />Clear selection</button>
      </div>
    </div> : trash && <div className="drive-trash-banner">
      <p>{trashNotice(current.trash_days)}</p>
      <div className="drive-toolbar-actions">
        <button className="btn-secondary" onClick={leaveTrash}><ArrowLeft size={16} aria-hidden="true" />Back to files</button>
        {canPurge && <button className="btn-danger-quiet" disabled={busy || visibleFiles.length + visibleFolders.length === 0} onClick={() => void emptyTrash()}>Empty trash</button>}
      </div>
    </div>}
    <UploadList {...uploads} />
    {visibleFiles.length + visibleFolders.length > 0 && <div className="drive-table"><table>
      <thead><tr>
        {selectable && <th className="col-select"><input ref={allBox} type="checkbox" aria-label="Select all" checked={chosen.length > 0 && chosen.length === visibleKeys.length} onChange={e => setPicked(e.target.checked ? new Set(visibleKeys) : new Set())} /></th>}
        <th>Name</th><th className="col-modified">Modified</th><th className="num">Size</th><th className="col-actions"><span className="sr-only">Actions</span></th>
      </tr></thead>
      <tbody>
        {visibleFolders.map(d => { const key = keyOf('folder', d.id); return <tr key={key} className={picked.has(key) ? 'is-selected' : undefined}>
          {selectable && <td className="col-select"><input type="checkbox" aria-label={`Select folder ${d.name}`} checked={picked.has(key)} onChange={e => toggle(key, e.target.checked)} /></td>}
          <td><span className="drive-name-cell"><FolderIcon /><span className="drive-name-text">{trash ? <span className="drive-file-name">{d.name}</span> : <button className="drive-file-name btn-link" onClick={() => setParent(d.id)}>{d.name}</button>}<span className="drive-row-meta">Folder</span></span></span></td>
          <td className="col-modified">—</td><td className="num">—</td>
          <td className="col-actions">{trash ? <div className="button-row">{restoreButton(() => void run(() => change(`/api/drive/folders/${d.id}/trash`, 'PUT', { trashed: false })))}{purgeButton(() => void purge(`/api/drive/folders/${d.id}`, d.name))}</div>
            : <Menu className="row-menu" label={`Actions for folder ${d.name}`} items={folderActions(d)} />}</td>
        </tr>; })}
        {visibleFiles.map(f => { const key = keyOf('file', f.id); return <tr key={key} className={picked.has(key) ? 'is-selected' : undefined}>
          {selectable && <td className="col-select"><input type="checkbox" aria-label={`Select ${f.name}`} checked={picked.has(key)} onChange={e => toggle(key, e.target.checked)} /></td>}
          <td><span className="drive-name-cell"><FileIcon file={f} /><span className="drive-name-text">{f.trashed ? <span className="drive-file-name">{f.name}</span> : hasEditor(f.name) ? <a className="drive-file-name" href={editorURL(f)} {...fileTarget}>{f.name}</a> : <a className="drive-file-name" href={`/api/drive/files/${encodeURIComponent(f.id)}/download`}>{f.name}</a>}<span className="drive-row-meta">{f.modified && <><When value={f.modified} relativeOnly /> · </>}{bytes(f.size)}</span></span></span></td>
          <td className="col-modified">{f.modified ? <When value={f.modified} relativeOnly /> : '—'}</td><td className="num">{bytes(f.size)}</td>
          <td className="col-actions">{f.trashed ? <div className="button-row">{restoreButton(() => void run(() => change(`/api/drive/files/${f.id}/trash`, 'PUT', { revision: f.revision, trashed: false })))}{purgeButton(() => void purge(`/api/drive/files/${f.id}`, f.name))}</div>
            : <Menu className="row-menu" label={`Actions for ${f.name}`} items={fileActions(f)} />}</td>
        </tr>; })}
      </tbody>
    </table></div>}
    {visibleFiles.length + visibleFolders.length === 0 && <div className="drive-empty">
      {trash ? <Trash2 size={32} aria-hidden="true" /> : <FolderOpen size={32} aria-hidden="true" />}
      <h3>{trash ? 'Trash is empty' : parent ? 'This folder is empty' : 'No files here yet'}</h3>
      <p>{trash ? 'Deleted items appear here until restored or deleted permanently.' : canEdit ? 'Drop files here, upload them, or create a document from New.' : 'Files shared with this workspace will appear here.'}</p>
      {!trash && canEdit && <div className="button-row"><button className="btn-secondary" disabled={busy} onClick={() => uploadInput.current?.click()}><Upload size={16} aria-hidden="true" />Upload files</button></div>}
    </div>}
  </div>;

  const settingsPanel = canManage && current && <div className="drive-settings-grid">
    <section className="panel" aria-labelledby="grants-heading">
      <h2 id="grants-heading">Group permissions</h2>
      {stepUpNode}
      <p>Choose which groups can open this workspace and what they can do. Manage group members in {names.account}.</p>
      {grants.length === 0 ? <p className="empty-note">No group has access yet.</p> : <ul className="item-list" aria-label="Group permissions">{grants.map(g => <li key={g.group_id}>
        <div className="item-main"><span className="item-title">{g.name} <span className="badge">{g.role[0].toUpperCase() + g.role.slice(1)}</span></span></div>
        <div className="item-actions"><button className="btn-danger-quiet btn-sm" disabled={busy} onClick={() => setPermission(g.group_id, '')}>Remove access</button></div>
      </li>)}</ul>}
      {groupID && draft.note}
      <form className="form-row" style={{ marginTop: '1rem' }} onSubmit={e => { e.preventDefault(); setPermission(groupID, role); }}>
        <label className="field">Group<select required value={groupID} onChange={e => setGroupID(e.target.value)}><option value="">Choose group</option>{groups.map(g => <option key={g.id} value={g.id}>{g.display_name}</option>)}</select></label>
        <label className="field">Access<select value={role} onChange={e => setRole(e.target.value)}><option value="reader">Reader</option><option value="editor">Editor</option><option value="manager">Manager</option></select></label>
        <button disabled={busy || !groupID}>Apply permission</button>
      </form>
      {current.role === 'manager' && <div className="panel-section"><label className="check"><input type="checkbox" checked={current.editors_share} disabled={busy} onChange={e => { const on = e.target.checked; void run(() => change(`/api/drive/workspaces/${selected}/sharing`, 'PUT', { editors_share: on })); }} /><span>Editors may share files and folders, up to editor access</span></label></div>}
    </section>
    {admin && <section className="panel" aria-labelledby="quota-heading">
      <h2 id="quota-heading">Storage</h2>
      <p>{bytes(current.used)} of {bytes(current.quota)} used.</p>
      <form className="form-row" onSubmit={e => { e.preventDefault(); void run(() => change(`/api/drive/workspaces/${selected}/quota`, 'PUT', { quota: quota * 1048576 })); }}>
        <label className="field">Quota (MiB)<input type="number" min="1" required value={quota} onChange={e => setQuota(e.target.valueAsNumber)} /></label>
        <button className="btn-secondary" disabled={busy}>Set quota</button>
      </form>
    </section>}
    {admin && <section className="panel" aria-labelledby="retention-heading">
      <h2 id="retention-heading">Retention</h2>
      <p>Empty trash at 0 follows the drive-wide trash setting; keep versions at 0 keeps every version. Deleted items cannot be recovered from the drive, only from backups.</p>
      <form className="form-row" onSubmit={e => { e.preventDefault(); void run(() => change(`/api/drive/workspaces/${selected}/retention`, 'PUT', { trash_days: trashDays, keep_versions: keepVersions })); }}>
        <label className="field">Empty trash after (days)<input type="number" min="0" max="3650" required value={trashDays} onChange={e => setTrashDays(e.target.valueAsNumber)} /></label>
        <label className="field">Keep newest versions<input type="number" min="0" max="1000" required value={keepVersions} onChange={e => setKeepVersions(e.target.valueAsNumber)} /></label>
        <button className="btn-secondary" disabled={busy}>Save retention</button>
      </form>
    </section>}
    {current.role === 'manager' && <ServiceTokens key={current.id} workspace={current} />}
    {/* Deleting clears the selection; the next load picks My files. */}
    {admin && <WorkspaceAdmin workspace={current} onRenamed={() => void run(reload)} onDeleted={() => onSelectWorkspace('')} />}
  </div>;

  // The breadcrumb is the title: ancestors are buttons, the current place is the h1.
  const crumbs: { key: string; name: string; go: () => void }[] = !current ? [] : view === 'settings' || trash
    ? [{ key: 'root', name: current.name, go: () => { setView('files'); leaveTrash(); setParent(''); } }]
    : parent ? [{ key: 'root', name: current.name, go: () => setParent('') }, ...path.slice(0, -1).map(f => ({ key: f.id, name: f.name, go: () => setParent(f.id) }))] : [];
  const lede = trash ? 'Restore deleted items or delete them permanently.' : view === 'settings' ? 'Group permissions, storage and retention for this workspace.' : current?.kind === 'personal' ? 'Private files for your account' : current ? 'Shared files for your team' : 'Your files and shared workspaces';
  const commands = current?.role && view === 'files' && !trash;

  const filesView = current && <>
    <div className="drive-commands">
      {current.role && !trash && <button className="btn-ghost" onClick={enterTrash}><Trash2 size={16} aria-hidden="true" />Trash</button>}
      {current.role && <button className="icon-btn" aria-label="Refresh" title="Refresh" disabled={busy} onClick={() => void run(reload)}><RefreshCw size={16} aria-hidden="true" /></button>}
    </div>
    {(current.role ? filesPanel : <div className="panel drive-empty"><FolderOpen size={32} aria-hidden="true" /><h3>No access to files yet</h3><p>Assign a group permission in Workspace settings to open this workspace's files.</p></div>)}
  </>;
  if (refused && current) {
    return <section className="page drive-page"><header className="ky-page-head drive-head"><div><h1 className="ky-page-title">{current.name}</h1></div></header>
      {vaultConfig === undefined ? <p role="status">Loading…</p> : <OtherVault now="readable" name={current.name} busy={busy} onCheck={() => void attempt(async () => {
        setVaultConfig(vaultConfigFrom(await response(await fetch('/api/vault/config'))));
        setPlaintext(p => { const next = new Set(p); next.delete(current.id); return next; });
      })} />}{message && <Alert>{message}</Alert>}</section>;
  }
  // Hosted never shows the plaintext view of a workspace with files: only a state saying why.
  if (hosted && current?.role && vaultConfig !== undefined && !(userId && encrypted)) {
    const [title, body] = vaultConfig ? ['Encrypted files only', 'This workspace holds files that are not end-to-end encrypted, and this server stores only encrypted files.'] : ['Encrypted files are unavailable on this server right now', 'Try again later.'];
    return <section className="page drive-page"><header className="ky-page-head drive-head"><div><h1 className="ky-page-title">{current.name}</h1></div></header>
      <div className="panel drive-empty"><FolderOpen size={32} aria-hidden="true" /><h3>{title}</h3><p>{body}</p></div></section>;
  }
  const shownWorkspace: Workspace | undefined = shared ? asWorkspace(shared)
    : current?.role && (hosted || userId && encrypted) ? current : undefined;
  if (shownWorkspace) {
    if (!vaultConfig || !userId) return <section className="page drive-page"><p role="status">Loading…</p></section>;
    return <>
      {farewell && <div style={{ marginBottom: '1rem' }}><Alert tone="info">{farewell} <button className="btn-link" onClick={() => setFarewell('')}>Close</button></Alert></div>}
      {shared?.deleted && wiped ? <section className="page drive-page"><Alert>{new DeviceWiped().message}</Alert></section>
        : shared?.deleted && vault ? <DeletedFolder session={vault} folder={shared} onRestored={() => { setFarewell(''); void loadShared().catch(() => {}); }} />
        : <EncryptedDrive workspace={shownWorkspace} workspaces={[...workspaces, ...(people?.folders ?? []).filter(f => !f.deleted).map(asWorkspace)]} user={userId} config={vaultConfig} settings={canManage ? <>{message && <Alert>{message}</Alert>}{settingsPanel}</> : undefined} openSettings={returned === shownWorkspace.id} folderList={folderList} onUnlocked={unlocked}
          shared={shared && { folder: shared, joined: () => { const at = joined.current; joined.current = null; return at?.id === shared.id ? at : null; }, reload: () => loadShared(), onNewFolder: make ? () => onMakingFolder?.(true) : undefined,
            onOut: note => { opened.current = null; setFarewell(note); onSelectWorkspace(''); void loadShared().catch(() => {}); } }}
          onBound={reload}
          onPlaintext={() => { setPlaintext(p => new Set(p).add(shownWorkspace.id)); void reload().catch(() => {}); }} />}
      {makingFolder && vault && <NewFolder session={vault} onClose={() => onMakingFolder?.(false)}
        onMade={(id, names, missing) => { joined.current = { id, names, missing }; onMakingFolder?.(false); setFarewell(''); void loadShared().catch(() => {}).then(() => onSelectWorkspace(id)); }} />}
    </>;
  }
  const vaultNote = vaultConfig && current?.role && !current.vault ? 'This workspace already holds files that are not end-to-end encrypted, so it stays as it is.' : '';
  if (current?.vault && vaultConfig === null) return <section className="page drive-page"><header className="ky-page-head drive-head"><div><h1 className="ky-page-title">{current.name}</h1></div></header>
    <div className="panel drive-empty"><FolderOpen size={32} aria-hidden="true" /><h3>Encrypted files are unavailable</h3><p>This workspace is end-to-end encrypted, and this server has its browser encryption turned off.</p></div></section>;
  return <section className="page drive-page">
    <header className="ky-page-head drive-head">
      <div>
        <nav className="drive-crumbs" aria-label="Folder path">
          {crumbs.map(c => <span key={c.key} className="drive-crumb"><button className="btn-link" onClick={c.go}>{c.name}</button><ChevronRight size={18} aria-hidden="true" /></span>)}
          <h1 className="ky-page-title">{pageTitle}</h1>
        </nav>
        <p className="ky-page-lede">{lede}</p>
      </div>
      {(canEdit && commands || identityURL) && <div className="page-actions">
        {identityURL && <a className="btn btn-secondary" href={identityURL} target="_blank" rel="noreferrer">Manage people &amp; groups in {names.account}<ExternalLink size={14} aria-hidden="true" /></a>}
        {canEdit && commands && <>
          <button className="btn-secondary drive-upload-button" disabled={busy} onClick={() => uploadInput.current?.click()}><Upload size={16} aria-hidden="true" />Upload files</button>
          <Menu label="New" trigger="primary" items={newMenu} />
        </>}
      </div>}
      {canEdit && <>
        <input ref={uploadInput} type="file" multiple hidden aria-label="Choose files to upload" onChange={e => { const chosen = Array.from(e.target.files ?? []); e.target.value = ''; upload({ dirs: [], files: chosen.map(file => ({ dirs: [], file })) }); }} />
        <input ref={folderInput} type="file" hidden aria-label="Choose folder to upload" {...{ webkitdirectory: '' }} onChange={e => { const chosen = e.target.files; if (chosen) { const tree = fromFolderInput(chosen); e.target.value = ''; upload(tree); } }} />
      </>}
    </header>
    {message && !newDocument && !newFolderOpen && <div style={{ marginBottom: '1rem' }}><Alert>{message}</Alert></div>}
    {vaultNote && view === 'files' && <div style={{ marginBottom: '1rem' }}><Alert tone="info">{vaultNote}</Alert></div>}
    {current ? <>
      {canManage ? <Tabs.Root value={view} onValueChange={v => setView(v as typeof view)}>
        <Tabs.List className="tabs" aria-label="Workspace views">
          <Tabs.Tab value="files" className="tab">Files</Tabs.Tab>
          <Tabs.Tab value="settings" className="tab">Workspace settings</Tabs.Tab>
        </Tabs.List>
        <Tabs.Panel value="files">{filesView}</Tabs.Panel>
        <Tabs.Panel value="settings">{settingsPanel}</Tabs.Panel>
      </Tabs.Root> : view === 'files' ? filesView : settingsPanel}
    </> : <div className="panel drive-empty"><FolderOpen size={32} aria-hidden="true" /><h3>Your shared drive</h3><p>Create a workspace and assign a {names.account} group to start.</p></div>}

    {newDocument && <Dialog title={`New ${documentKinds.find(([k]) => k === newDocument.kind)?.[1].slice(4) ?? newDocument.kind}`} description={`Create in ${current?.name ?? 'this workspace'}`} onClose={() => setNewDocument(null)}
      onSubmit={() => {
        if (shut()) { setNewDocument(null); void run(reload); return; }
        // Open the tab inside the submit so pop-up blockers allow it; point it at the editor once the file exists.
        const tab = openInNewTab ? window.open('about:blank', '_blank') : null;
        if (tab) tab.opener = null;
        void run(async () => {
          try {
            const created = await change(`/api/drive/workspaces/${selected}/documents`, 'POST', { name: newDocument.name, kind: newDocument.kind, parent }); if (!file(created)) throw new Error('Invalid document response'); const target = editorURL(created); setNewDocument(null);
            if (tab) tab.location.href = target; else window.location.assign(target);
          } catch (err) { tab?.close(); throw err; }
        });
      }}
      footer={<><button type="button" className="btn-secondary" onClick={() => setNewDocument(null)}>Cancel</button><button disabled={busy || !newDocument.name.trim()}>Create &amp; open</button></>}>
      <label className="field">File name<input autoFocus required value={newDocument.name} onChange={e => setNewDocument({ ...newDocument, name: e.target.value })} /></label>
      {message && <Alert>{message}</Alert>}
    </Dialog>}
    {newFolderOpen && <Dialog title="New folder" description={`Create in ${[current?.name, ...breadcrumb(folders, parent).map(f => f.name)].filter(Boolean).join(' / ')}`} onClose={() => setNewFolderOpen(false)}
      onSubmit={() => void run(async () => { await change(`/api/drive/workspaces/${selected}/folders`, 'POST', { parent, name: newFolder }); setNewFolder(''); setNewFolderOpen(false); })}
      footer={<><button type="button" className="btn-secondary" onClick={() => setNewFolderOpen(false)}>Cancel</button><button disabled={busy || !newFolder.trim()}>Create</button></>}>
      <label className="field">Folder name<input autoFocus required value={newFolder} onChange={e => setNewFolder(e.target.value)} /></label>
      {message && <Alert>{message}</Alert>}
    </Dialog>}
    {clash && <Dialog title={clash.names.length === 1 ? `${clash.names[0]} already exists` : `${clash.names.length} files already exist`}
      onClose={() => { clash.answer('cancel'); setClash(null); }}
      footer={<>
        <button type="button" className="btn-ghost" onClick={() => { clash.answer('cancel'); setClash(null); }}>Cancel</button>
        <button type="button" className="btn-secondary" onClick={() => { clash.answer('keep'); setClash(null); }}>Keep both</button>
        <button type="button" autoFocus onClick={() => { clash.answer('replace'); setClash(null); }}>Replace (new version)</button>
      </>}>
      <p>{clash.names.length === 1 ? 'A file with this name is already in the folder.' : 'Files with these names are already in their folders.'} Replace uploads {clash.names.length === 1 ? 'it' : 'each'} as a new version; earlier versions stay in Version history. Keep both uploads {clash.names.length === 1 ? 'it' : 'them'} under a numbered name. Cancel skips {clash.names.length === 1 ? 'it' : 'these files'}; other files still upload.</p>
      {clash.names.length > 1 && <ul className="drive-conflict-list" aria-label="Files that already exist">{clash.names.map((n, i) => <li key={i}>{n}</li>)}</ul>}
    </Dialog>}
    {dialog && current && <MoveDialog {...dialog} user={userId} workspaceID={current.id} workspaces={workspaces} onClose={() => setDialog(null)} onDone={() => { setDialog(null); void run(reload); }} />}
    {sharing && <ShareDialog {...sharing} hosted={hosted} groups={canManage ? groups : []} maxRole={canPurge ? 'manager' : 'editor'} onClose={() => setSharing(null)} />}
    {history && <Versions file={history.file} versions={history.versions} busy={busy} canRestore={canEdit && !history.file.trashed} canDelete={canPurge}
      onClose={() => setHistory(null)}
      onRestore={v => void run(async () => { await change(`/api/drive/files/${history.file.id}/restore`, 'POST', { revision: v.revision, expected: history.file.revision }); setHistory(null); })}
      onDelete={async v => { if (await confirm({ title: `Delete version ${v.revision} permanently?`, body: `${history.file.name} keeps its other versions. Only a backup can bring this one back.`, confirm: 'Delete version', danger: true })) runPurge(async () => { await remove(`/api/drive/files/${history.file.id}/versions/${v.revision}`); setHistory({ ...history, versions: history.versions.filter(x => x.revision !== v.revision) }); }); }} />}
    {confirmNode}
  </section>;
}
