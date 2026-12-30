import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { ArrowLeft, ChevronRight, Copy, Download, FolderInput, FolderOpen, FolderPlus, FolderUp, History, Link2, Lock, LogOut, PenLine, RefreshCw, RotateCcw, Trash2, Upload, Users } from 'lucide-react';
import { Tabs } from '@base-ui/react/tabs';
import { HttpError, PAUSED, bytes, change } from '../pages/drive/client';
import type { Workspace } from '../pages/drive/client';
import { FileIcon, FolderIcon } from '../pages/drive/FileIcon';
import { freeName, fromDataTransfer, fromFolderInput } from '../pages/drive/upload';
import type { Entry } from '../pages/drive/upload';
import { Alert } from '../components/Alert';
import { askForHelp, names } from '../brand';
import { Dialog, useConfirm } from '../components/Dialog';
import { Menu } from '../components/Menu';
import type { MenuEntry } from '../components/Menu';
import { useStepUp } from '../components/StepUp';
import { ClockWrong, loadBridge } from './bridge';
import { AckRequired, DeviceWiped, FeedRolledBack, KEY_CHANGE, KeyHere, MembersAhead, NotRecorded, OtherVaultShown, PinChanged, REMOVED, SIGN_IN_AGAIN, SeenRefused, SignInAgain, VaultChanged, VaultRefused, bindingKey, bindings, onDeviceWiped, openFolders, removedDevice, vaultSession } from './client';
import { knownVault } from './known';
import type { Assurance, Checked, RestoreOffer } from './client';
import { sealLink, sharingStatus } from './links';
import { currentKek, dropEarlierKey, earlierKey, isUndecryptable, keyringScope, restartDone, restartOnce, startSignIn, wrapFor } from './keyring';
import type { KeyringErrorCode } from '../ky-ui/keyring.js';
import { OtherVault } from './OtherVault';
import { DownloadAll } from './DownloadAll';
import { ReleasedFiles } from './ReleasedFiles';
import type { FolderList } from './DownloadAll';
import { signInAfresh } from './signin';
import { PublicLinkDialog } from './PublicLinkDialog';
import { Notices, People, Restored, isLastManager, removedNews } from './people';
import { serial } from './serial';
import { addUnsaved } from './unsaved';
import { VersionList } from './VersionList';
import { isGone } from './client';
import type { Entitled, FolderMember, Invite, Item, Kept, PeopleFolder, Undecided, Unplaced, VaultConfig, VaultKind, VaultSession, Version } from './client';

// The notice every page that handles encrypted files shows (D13 as amended on 29 Nov).

// RESEAL is set while KyIdentity confirms that the account's copy is sealed again (resealCopy).
const RESEAL = 'ky-keyring-reseal';

type Phase = 'loading' | 'locked' | 'needs-manager' | 'link' | 'new-key' | 'restore' | 'unlock' | 'relink' | 'recovery' | 'opening' | 'reduced' | 'declined' | 'ready';
type Upload = { key: number; name: string; fraction: number; done: boolean; error: string; waiting?: string; run: () => Promise<boolean> };
// Chosen is a file somebody chose, until it is saved or they leave it out. active: something works on it.
// off: its row is no longer on the screen, so if it is not saved, the notice above the page says so (unsaved.tsx).
type Chosen = { name: string; where: string; active: boolean; off: boolean; maybe: boolean };
type Choice = 'replace' | 'keep' | 'cancel' | 'left'; // left: the page went away before the person chose
type Clash = { key: number; names: string[]; answer: (c: Choice) => void };
type Edit = { mode: 'rename' | 'move'; item: Item; name: string; parent: string };
type Visit = { workspace: string; vault?: string | null; visit: number };
type Tree = { dirs: string[][]; files: Entry[] };

const FOLDER_THERE = 'A folder here has this name, so the file was not saved.';

const title = (role: string) => role[0].toUpperCase() + role.slice(1);

// staleDevice is a refused device a hosted browser links again (internal/api devicePrincipal): an
// unknown token or bad signature, a device linked before request signing, or one revoked without
// a wipe (sign-out, back-channel logout, a session ended). A device revoked with a wipe
// (wipe:true, device_wipe_pending) is never linked again.
const refused = (e: unknown): e is HttpError => e instanceof HttpError && e.status === 401;
const revokedDevice = (e: unknown) => refused(e) && (e.message === 'device_revoked' || e.message === 'device_wipe_pending');
const staleDevice = (e: unknown) => refused(e) && (e.message === 'Invalid device credential' || e.message === 'device_key_required' || (e.message === 'device_revoked' && e.wipe === false));

// deviceMessage says what a refused device means instead of the server's bare code.
function deviceMessage(e: unknown): string | null {
  if (!refused(e)) return null;
  if (keyringScope() && staleDevice(e)) return 'This browser could not be linked to your drive again. Reload the page; if this keeps happening, tell your administrator.';
  if (removedDevice(e)) return REMOVED;
  if (e.message === 'device_revoked') return 'The link between this browser and your drive has ended (signing out or removing the browser ends it).';
  if (!staleDevice(e)) return null;
  return 'The server no longer recognises this browser (it was removed, or the server was restored).';
}

const joinedNews = (names: string[]) => `${names.join(', ')} joined. Compare safety numbers.`;
const label = (item: Item) => item.name_error ? 'Name could not be verified' : item.name;
// size is the latest version's, from its verified manifest; '' for a folder or a file without a version.
const size = (item: Item) => item.size === undefined ? '' : bytes(item.size);
const NONE: Assurance = { notRecorded: false, held: false, reduced: false, warning: '', signIn: false, accountCap: false };
// range is what a restart loses, for the manager's confirmation and the acknowledgement.
const range = (o: RestoreOffer) => `changes after sequence ${o.restart.from.sequence}, up to sequence ${o.restart.lost.sequence}`;

export function saveAs(blob: Blob, name: string) {
  const a = document.createElement('a');
  a.href = URL.createObjectURL(blob);
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(a.href), 60000);
}

// closes: the error takes the workspace's files off the screen (fail).
const closes = (e: unknown) => [DeviceWiped, FeedRolledBack, SignInAgain, AckRequired, PinChanged].some(c => e instanceof c) || e instanceof VaultRefused && !(e instanceof NotRecorded);

// Shared is a folder that people share (people.tsx): how the server lists it, who joined as it was
// made and why somebody did not (asked once), and what the page around it does when it changes or this account is out of it.
export type Shared = { folder: PeopleFolder; joined: () => { names: string[]; missing: string } | null; reload: () => Promise<void>; onOut: (note: string) => void; onNewFolder?: () => void };
// counts is what the list says about a folder, worked out from its members.
const counts = (who: FolderMember[]) => [who.some(isGone), who.filter(m => m.state !== 'left').length, who.filter(m => m.role === 'manager' && m.state === 'active').length].join();
const LOST = 'This folder was restored from a backup that is missing its newest changes. Only someone who manages it could confirm that, and nobody can any more.';

// Opening says what the page is doing until files show, and after 5 seconds that it still is: a
// busy server can hold an open for a minute (VaultSession.again).
function Opening({ children }: { children: string }) {
  const [slow, setSlow] = useState(false);
  useEffect(() => { const t = setTimeout(() => setSlow(true), 5000); return () => clearTimeout(t); }, []);
  return <p role="status">{slow ? 'Still connecting…' : children}</p>;
}

// EncryptedDrive is the drive page of a workspace whose files live in a vault: names and bytes
// are sealed and opened in this browser, and the tree is the verified feed's. onBound reads the list of
// workspaces again, and fails when that did.
export function EncryptedDrive({ workspace, workspaces = [workspace], user, config, settings, openSettings = false, shared, folderList, onUnlocked, onBound, onPlaintext }: {
  workspace: Workspace; workspaces?: Workspace[]; user: string; config: VaultConfig; settings?: ReactNode; openSettings?: boolean; shared?: Shared; folderList?: FolderList; onUnlocked?: (session: VaultSession | null) => void; onBound: () => void | Promise<void>; onPlaintext: () => void;
}) {
  // A shared folder is no workspace to the people in it, and most texts here are for both.
  const say = (text: string) => shared ? text.replaceAll('workspace', 'folder') : text;
  // Only what the page shows as a shared folder is opened as one, whatever the server says it is.
  const kind: VaultKind = shared ? 'people' : 'workspace';
  const [session, setSession] = useState<VaultSession | null>(null);
  const [phase, setPhase] = useState<Phase>('loading');
  const [message, setMessage] = useState('');
  const [pin, setPin] = useState<PinChanged | null>(null);
  const [rolled, setRolled] = useState<FeedRolledBack | null>(null);
  // refused: the account's record refused this device in an existing workspace; the user may
  // re-check the device (KyIdentity #473 §7.5).
  const [refused, setRefused] = useState<SeenRefused | null>(null);
  // other: the server shows another vault than this browser knows in the workspace, or none.
  const [other, setOther] = useState<OtherVaultShown | null>(null);
  // offer: the notice-bound restart a manager may accept ('none': no restore was announced);
  // discard: the discard restart awaiting the typed workspace name; ack: a restart this device
  // must acknowledge before it opens.
  const [offer, setOffer] = useState<RestoreOffer | 'none' | null>(null);
  const [discard, setDiscard] = useState<{ offer: RestoreOffer; typed: string } | null>(null);
  const [ack, setAck] = useState<AckRequired | null>(null);
  // signIn: the vault is held closed until the user signs in again (SignInAgain).
  const [signIn, setSignIn] = useState(false);
  // clock: this device's clock is wrong. That says nothing about the files, so what is open stays,
  // with uploads and dialogs, until something worked. Try again checks once more, or opens the
  // workspace anew (tries) if it did not open. stopped is what the clock kept from beginning: it
  // waits, however often that fails, for a check that passes (goOn).
  const [clock, setClock] = useState('');
  const [tries, setTries] = useState(0);
  const tried = useRef(0);
  const visited = useRef('');
  const stopped = useRef<{ go: () => Promise<unknown>; giveUp: () => void }[]>([]);
  const [assurance, setAssurance] = useState<Assurance>(NONE);
  const [notice, setNotice] = useState('');
  const [late, setLate] = useState(''); // a change that is saved after all (VaultSession.takeLate)
  // resetLink: KyIdentity's reset page with the record reset this browser signed (account cap).
  const [resetLink, setResetLink] = useState('');
  const [lockedBy, setLockedBy] = useState<KeyringErrorCode | null>(null);
  const [busy, setBusy] = useState(false);
  const [passphrase, setPassphrase] = useState('');
  const [again, setAgain] = useState('');
  const [recoveryInput, setRecoveryInput] = useState('');
  const [outrun, setOutrun] = useState(false); // another browser set up the account first
  const [recovery, setRecovery] = useState('');
  const [copied, setCopied] = useState(false);
  const [waiting, setWaiting] = useState<Entitled[]>([]);
  // unplaced: finished uploads whose files are in no folder; placeIn is the choice of one for one of them.
  const [unplaced, setUnplaced] = useState<Unplaced[]>([]);
  // chooseFor is the upload whose file is chosen once more.
  const chooseFor = useRef<Unplaced | null>(null);
  const [placeIn, setPlaceIn] = useState<{ upload: Unplaced; parent: string } | null>(null);
  const [undecided, setUndecided] = useState<Undecided[]>([]);
  const [people, setPeople] = useState<Checked[]>([]);
  const [parent, setParent] = useState('');
  const [path, setPath] = useState<{ id: string; name: string }[]>([]);
  const [trash, setTrash] = useState(false);
  const [items, setItems] = useState<Item[]>([]);
  const [folders, setFolders] = useState<Item[]>([]);
  const [view, setView] = useState<'files' | 'settings'>('files');
  const [newFolder, setNewFolder] = useState<string | null>(null);
  const [edit, setEdit] = useState<Edit | null>(null);
  const [uploads, setUploads] = useState<Upload[]>([]);
  // saving: the session has a write or an upload under way (VaultSession.isSaving).
  // ahead: how many others save before it, once it has waited a while for its turn.
  const [saving, setSaving] = useState(false);
  const [ahead, setAhead] = useState(0);
  const [clash, setClash] = useState<Clash | null>(null);
  const clashes = useRef<Clash[]>([]); // that one and those behind it: files can be dropped while others wait
  const chosen = useRef(new Set<Chosen>());
  const [dragging, setDragging] = useState(false);
  const [everything, setEverything] = useState(false);
  // shut: the workspace is closed because the witness knows later member changes (MembersAhead).
  const [shut, setShut] = useState(false);
  const [sharing, setSharing] = useState<{ item: Item; vault: string } | null>(null);
  const [history, setHistory] = useState<{ item: Item; versions: Version[] } | null>(null);
  const historyNow = useRef(history);
  historyNow.current = history;
  const [linksAllowed, setLinksAllowed] = useState(false);
  const [stepUp, stepUpNode] = useStepUp();
  const [reseal, setReseal] = useState(false);
  const [confirm, confirmNode, withdraw] = useConfirm();
  const uploadInput = useRef<HTMLInputElement>(null);
  const folderInput = useRef<HTMLInputElement>(null);
  const shown = useRef({ workspace: workspace.id, vault: workspace.vault });
  shown.current = { workspace: workspace.id, vault: workspace.vault };
  // Of a shared folder: who is in it, who was chosen and isn't yet, and the last thing that changed.
  // The members carry their folder's ID: right after a switch the last ones are still another folder's.
  const [inside, setInside] = useState<{ folder?: string; members: FolderMember[] }>({ members: [] });
  const who = useMemo(() => inside.folder === workspace.vault ? inside.members : [], [inside, workspace.vault]);
  const [invited, setInvited] = useState<Invite[]>([]);
  const [news, setNews] = useState('');
  const [takenOut, setTakenOut] = useState<FolderMember[]>([]); // whom this page removed by itself (removeGone)
  const [peopleOpen, setPeopleOpen] = useState(false);
  const [renaming, setRenaming] = useState<string | null>(null);
  const [tidying, setTidying] = useState(false);
  const someGone = who.some(m => isGone(m) && m.user_id !== user);
  // The list of people a manager has to look through first, after a restore (VaultSession.unconfirmed).
  // It stays on the screen while a change closes the folder for a moment and opens it again.
  const [unconfirmed, setUnconfirmed] = useState<{ list: string; mine: boolean } | null>(null);
  const managed = !who.length || who.some(m => m.role === 'manager' && !isGone(m));
  // visit counts how often the workspace on the screen changed: back in the same one is another visit.
  const visit = useRef(0);
  const mounted = useRef(true);
  // settle ends the work on a chosen file. One that is not saved stays in its row, or in the notice.
  const settle = useCallback((c: Chosen, saved: boolean) => {
    c.active = false;
    if (saved) chosen.current.delete(c);
    else if ((c.off || !mounted.current) && chosen.current.delete(c)) addUnsaved(user, c.where, c.name, c.maybe ? 'maybe' : 'file');
  }, [user]);
  const giveUpStopped = useCallback(() => { for (const s of stopped.current.splice(0)) s.giveUp(); }, []);
  // dropUploads takes the rows off the screen. What is still under way is told of once it ends.
  const dropUploads = useCallback(() => {
    for (const c of [...chosen.current]) { c.off = true; if (!c.active) settle(c, false); }
    giveUpStopped();
    for (const c of clashes.current.splice(0)) c.answer('left');
    setClash(null); setUploads([]);
  }, [settle, giveUpStopped]);
  useEffect(() => { mounted.current = true; return () => { mounted.current = false; dropUploads(); }; }, [dropUploads]);
  // now is the visit on the screen, for what is begun in it; gone says that it was left since.
  const now = () => ({ ...shown.current, visit: visit.current });
  const gone = useCallback((at: Visit) => at.workspace !== shown.current.workspace || at.vault !== shown.current.vault || at.visit !== visit.current, []);
  const role = session && phase === 'ready' ? session.role(workspace.vault ?? undefined) : '';
  // A change of the people that is saved but not confirmed closes the folder until the next one, which
  // opens it again (changePeople): meanwhile the last signed list says who manages it.
  const manager = phase === 'ready' && (role || who.find(m => m.user_id === user)?.role) === 'manager';
  // Nothing is written while a change is not yet recorded, or in a browser without Web Locks.
  const mayWrite = role === 'editor' || role === 'manager', canEdit = mayWrite && !assurance.held && !someGone && !unconfirmed;
  const canPurge = role === 'manager' && !someGone && !unconfirmed;

  // While a write or an upload is under way, leaving or reloading the page asks first: an upload
  // whose version is saved but whose file is not yet placed in its folder would be lost.
  useEffect(() => {
    if (!session) return;
    setSaving(session.isSaving()); setAhead(0);
    return session.onSaving((on, before) => { setSaving(on); setAhead(before); });
  }, [session]);
  useEffect(() => {
    if (!saving) return;
    const warn = (e: BeforeUnloadEvent) => { e.preventDefault(); e.returnValue = ''; };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [saving]);

  // Public link is offered only while the server allows this account to make links.
  useEffect(() => {
    if (!canEdit) return;
    let live = true;
    sharingStatus().then(s => { if (live) setLinksAllowed(s.allowed); }, () => { if (live) setLinksAllowed(false); });
    return () => { live = false; };
  }, [canEdit]);

  // unlocked tells the page around this one whether the session has its key; null: it was wiped.
  const unlocked = useRef(onUnlocked);
  unlocked.current = onUnlocked;
  const listAgain = useRef(shared?.reload);
  listAgain.current = shared?.reload;
  // at is the visit it went wrong in. What was wrong with a workspace that was left says nothing about the
  // one on the screen, and its way out would act on that one. Only a wipe is about all of them, and
  // VaultChanged says itself that something was left.
  const fail = useCallback((e: unknown, at: Visit) => {
    if (gone(at) && !(e instanceof DeviceWiped || e instanceof VaultChanged)) return;
    if (!(e instanceof DeviceWiped)) void listAgain.current?.().catch(() => {}); // is this account still in the folder?
    if (e instanceof ClockWrong) { setClock(e.message); return; }
    // Something else is wrong, and the server looks at a device only once its clock is right.
    if (closes(e) || deviceMessage(e)) { setClock(''); giveUpStopped(); }
    // What closes the workspace (on open, or on a later refresh or write) takes it off the screen:
    // its files are no longer vouched for, so the view drops them, the folder's name with them, and
    // shows only why. A check that got no answer (a lost connection, NotRecorded, a workspace that
    // keeps moving) says nothing about them: the list the last passed check verified stays, with
    // the message.
    if (closes(e) && !(e instanceof DeviceWiped)) {
      setItems([]); setFolders([]); setPeople([]); setWaiting([]); setUnplaced([]);
      setParent(''); setPath([]); setTrash(false); dropUploads();
      setNewFolder(null); setEdit(null); setPlaceIn(null); setSharing(null); setHistory(null); withdraw();
      setPeopleOpen(false); setRenaming(null); setNews('');
      setPhase('opening'); setShut(e instanceof MembersAhead);
      if (e instanceof PinChanged) setPin(e);
      else if (e instanceof FeedRolledBack) setRolled(e);
      else if (e instanceof SignInAgain) setSignIn(true);
      else if (e instanceof AckRequired) setAck(e);
      else if (e instanceof OtherVaultShown) setOther(e);
      else if (e instanceof SeenRefused && shown.current.vault) setRefused(e);
      else setMessage((e as Error).message);
      return;
    }
    // Every confirmed hosted wipe lands here: VaultSession already forgot the key and the open vault,
    // so the view drops everything it showed or was doing (files, folder path, uploads, dialogs).
    if (e instanceof DeviceWiped) {
      unlocked.current?.(null);
      setInside({ members: [] }); setInvited([]); setNews(''); setTakenOut([]); setPeopleOpen(false); setRenaming(null);
      setItems([]); setFolders([]); setPeople([]); setWaiting([]); setUnplaced([]);
      setParent(''); setPath([]); setTrash(false); setView('files'); dropUploads();
      setNewFolder(null); setEdit(null); setPlaceIn(null); setSharing(null); setHistory(null); withdraw(); setPin(null);
      setRolled(null); setRefused(null); setOther(null); setNotice(''); setLate('');
      setOffer(null); setDiscard(null); setAck(null); setAssurance(NONE);
      setPhase('loading'); setMessage(e.message);
      return;
    }
    // Self-hosted: the user links the browser again with the passphrase (hosted accounts: relink).
    if (staleDevice(e) && !keyringScope()) {
      setItems([]); setFolders([]); setPeople([]); setWaiting([]);
      setNewFolder(null); setEdit(null); setPlaceIn(null); setSharing(null); setHistory(null); withdraw();
      setPhase('relink');
    }
    // What was left behind never takes the place of what is wrong with the workspace on the screen.
    if (e instanceof VaultChanged) { setMessage(m => m || e.message); return; }
    setMessage(deviceMessage(e) ?? (e instanceof Error ? e.message : 'Encrypted files are unavailable'));
  }, [gone, withdraw, dropUploads, giveUpStopped]);
  // Whatever asked, on this page or beside it: a wipe takes everything off the screen.
  useEffect(() => onDeviceWiped(() => fail(new DeviceWiped(), now())), [fail]);

  const purged = useRef(new Set<string>());
  const show = useCallback((s: VaultSession, place = parent, inTrash = trash) => {
    const all = s.all();
    setFolders(openFolders(all));
    setItems(inTrash ? all.filter(i => i.state === 'trashed' && !purged.current.has(i.id)) : s.list(place).filter(i => i.state === 'live'));
    setPeople(s.members());
    setUnconfirmed(s.unconfirmed() ? { list: s.unconfirmed(), mine: s.role() === 'manager' } : null);
    setNotice(s.restoreNotice());
    const out = s.takeRemoved();
    if (out.length) setTakenOut(was => [...was, ...out]);
    const l = s.takeLate();
    if (l) setLate(was => was ? `${was} ${l}` : l);
    const a = s.assurance();
    setAssurance(a);
    // Reduced assurance is asked before use on every path: a refresh or a write whose check
    // reports it (or finds it still unanswered) takes the files off the screen until Open.
    if (a.reduced) { setPhase(p => p === 'ready' ? 'reduced' : p); withdraw(); }
    // The open version list is of the file as it is now; one that is gone or in the trash has none.
    const of = historyNow.current?.item.id, item = a.reduced ? undefined : all.find(i => i.id === of && i.state === 'live');
    if (of) { const next = item ? { item, versions: s.versions(of) } : null; setHistory(h => h?.item.id === of ? next : h); }
  }, [parent, trash]);
  // A batch shows each file in whatever folder is open by then.
  const showNow = useRef(show);
  showNow.current = show;

  // open creates and binds the vault (a manager, for an empty workspace) or verifies and opens it.
  // again is somebody a manager lets in once more after a restore (reconcile).
  const open = useCallback(async (s: VaultSession, again?: Entitled) => {
    const { workspace: id, vault } = shown.current;
    purged.current = new Set();
    if (!vault) {
      setPhase('opening');
      s.expectKnown(id, '');
      // React may run an effect twice, and the list may lag behind.
      const key = bindingKey(user, id);
      let made = bindings.get(key);
      if (!made) { made = serial(() => s.createWorkspaceVault(id)); bindings.set(key, made); }
      try { await made; } catch (e) { if (bindings.get(key) === made) bindings.delete(key); if (e instanceof HttpError && e.status === 409) { onPlaintext(); return; } throw e; }
      await onBound();
      return;
    }
    bindings.delete(bindingKey(user, id));
    setPhase('opening');
    // Whoever left it meanwhile changes nothing in it any more, and holds up no other workspace.
    const at = now(), away = () => gone(at) || !mounted.current;
    const left = await s.again(() => serial(async () => {
      if (away()) return null;
      s.expectVault(id, vault, kind);
      await s.open(vault);
      if (away()) return null;
      if (shared) { const members = await s.folderMembers(); if (away()) return null; setInside({ folder: vault, members }); setInvited(s.invited()); }
      const w = workspace.kind === 'shared' && !shared ? await s.reconcile(again) : { waiting: [], undecided: [] };
      if (away()) return null;
      await s.loadTree();
      if (away()) return null;
      return { ...w, unplaced: await s.finishUploads() };
    }), away);
    if (!left || away()) return;
    setWaiting(left.waiting); setUndecided(left.undecided); setUnplaced(left.unplaced); setParent(''); setPath([]); setTrash(false);
    show(s, '', false);
    // Reduced assurance (§4.5): nothing earlier to compare with, so the user chooses.
    setPhase(s.assurance().reduced ? 'reduced' : 'ready');
  }, [user, workspace.kind, !shared, onBound, onPlaintext, show]);

  useEffect(() => {
    let live = true;
    setMessage(''); setShut(false); setPin(null); setRolled(null); setRefused(null); setOther(null); setSignIn(false); setClock(''); setNotice(''); setLate(''); setResetLink(''); setOffer(null); setDiscard(null); setAck(null); setAssurance(NONE); setItems([]); setFolders([]); setWaiting([]); setUndecided([]); setUnplaced([]); setPlaceIn(null); chooseFor.current = null; setPeople([]); setView(openSettings ? 'settings' : 'files'); setHistory(null); withdraw();
    setInside({ members: [] }); setInvited([]); setPeopleOpen(false); setRenaming(null); setTakenOut([]); tidied.current = ''; const joined = shared?.joined(); setNews(joined?.names.length ? joinedNews(joined.names) : ''); if (joined?.missing) setMessage(joined.missing);
    // Try again keeps the uploads; another workspace does not.
    const place = `${workspace.id}/${workspace.vault ?? ''}`;
    if (tried.current === tries || visited.current !== place) { visit.current++; dropUploads(); }
    tried.current = tries; visited.current = place;
    const at = now();
    if (!workspace.vault && workspace.role !== 'manager') {
      if (knownVault(user, workspace.id) !== null) setOther(new OtherVaultShown(workspace.id, ''));
      setPhase('needs-manager');
      return;
    }
    setPhase('loading');
    vaultSession(user, config).then(async s => {
      if (!live) return;
      setSession(s);
      // openAll finishes a setup that was cut short, which may have a recovery key to show first (a
      // keyring holds it for a hosted account), and opens the workspace.
      const openAll = async () => {
        if (s.isUnfinished()) {
          const key = await s.finish();
          if (!live) return;
          setPassphrase(''); setAgain(''); setRecoveryInput('');
          if (typeof key === 'string' && !keyringScope()) { setRecovery(key); setPhase('recovery'); return; }
        }
        await open(s);
        if (live) goOn(s);
      };
      if (keyringScope()) {
        // A hosted account has no passphrase and no recovery key: the keyring key opens everything,
        // and without it nothing is created, opened or written.
        const { kek, error } = await currentKek();
        if (!live) return;
        if (!kek) { setLockedBy(error ?? 'continued_without_key'); setPhase('locked'); return; }
        s.useKeyring(wrapFor(kek), await earlierKey(kek));
        const approve = (body: Record<string, string>) => stepUp(() => change('/api/devices/approve', 'POST', body));
        // A device the server no longer knows or revoked without a wipe (a rebuilt server, expiry,
        // sign-out) is linked again once per page; the keyring restores the key, so nothing only
        // this browser held is lost.
        const relink = async (e: unknown) => { if (!staleDevice(e) || !s.relinkOnce()) throw e; await orTheirs(() => s.relinkHosted(approve)); };
        const openKey = async () => {
          if (s.hasKey()) try { await s.unlockHosted(); } catch (e) {
            // Sealed under a key that is gone. The account's copy may be under this one since: link again and take that.
            if (!isUndecryptable(e) || !s.relinkOnce()) throw e;
            await s.relinkHosted(approve);
          }
          else if (await s.link(approve) === 'new') await s.createKeyHosted();
          else await s.restoreHosted();
        };
        // orTheirs opens the account's key if another browser set it up while this one did.
        const orTheirs = async (work: () => Promise<void>) => { try { await work(); } catch (e) { if (!await s.giveWay(e)) throw e; await openKey(); } };
        if (!s.isUnlocked()) {
          try {
            const cut = () => s.isLinking() && s.hasKey(); // short after it linked
            if (!cut() && s.needsPassphrase()) { setPhase('unlock'); return; }
            await s.again(() => orTheirs(() => cut() ? s.relinkHosted(approve) : openKey()), () => !live);
          } catch (e) {
            if (staleDevice(e)) await relink(e);
            // A revoked or wiped device is told so: signing in again cannot bring it back.
            else if (revokedDevice(e)) throw e;
            // A refused first write may only mean the 60-second window passed: sign in once more, then stop.
            // An unavailable server (503) is not a refusal: it shows its message and keeps everything.
            else if (e instanceof HttpError && e.status !== 503 && restartOnce()) { await unlockWithAccount(); return; }
            else throw e;
          }
          restartDone();
        }
        if (!live) return;
        try { await openAll(); } catch (e) { if (await s.giveWay(e)) await openKey(); else await relink(e); if (live) await openAll(); }
        if (live) await lookAtCopy(s, () => live);
        return;
      } else if (!s.isUnlocked()) { setPhase(s.hasKey() ? 'unlock' : 'link'); return; }
      try { await openAll(); } catch (e) { if (!await s.giveWay(e)) throw e; if (live) await takeTheirs(s); }
    }).catch(e => { if (live || e instanceof DeviceWiped) fail(e, at); }).finally(() => { void vaultSession(user, config).then(s => { if (live && s.isUnlocked()) unlocked.current?.(s); }, () => {}); });
    return () => { live = false; };
    // Only a change of workspace or vault, or Try again, reopens; open reads the rest when it runs.
  }, [user, config, workspace.id, workspace.vault, workspace.role, tries]);

  // The account's copy on the server may be sealed under the key of an earlier sign-in, which this
  // browser alone still has (earlierKey): then the page offers to seal it under the present one.
  const lookAtCopy = async (s: VaultSession, here: () => boolean) => {
    let under: boolean;
    try { under = await s.isUnderEarlierKey(); } catch { return; } // the next opening asks again
    if (!under) await dropEarlierKey();
    if (!here()) return;
    setReseal(under);
    const begun = sessionStorage.getItem(RESEAL) === user; // back from KyIdentity, which confirmed it
    sessionStorage.removeItem(RESEAL);
    if (under && begun) await resealCopy(s);
  };
  const resealCopy = async (s: VaultSession) => {
    setBusy(true); setMessage('');
    try {
      // Another tab or browser may have done it.
      if (await s.isUnderEarlierKey()) await stepUp(() => s.resealRecovery(), () => sessionStorage.setItem(RESEAL, user));
      await dropEarlierKey();
      setReseal(false);
    } catch (e) { fail(e, now()); } finally { setBusy(false); }
  };

  const signInAgain = () => signInAfresh().catch(e => setMessage(e instanceof Error ? e.message : 'Sign out failed. Try again.'));
  const signInPrompt = <div className="button-row"><button onClick={() => void signInAgain()}>Sign in again</button></div>;
  const unlockWithAccount = () => startSignIn(location.pathname + location.search + location.hash, keyringScope()?.[0] ?? '', true).catch(e => setMessage(e instanceof Error ? e.message : 'Could not start sign-in'));
  // run does what was begun in the visit on the screen, and says whether it was done. After a wait the
  // action asks left before it touches the page again: another workspace may be on it.
  async function run(action: (left: () => boolean) => Promise<unknown>): Promise<boolean> {
    const at = now();
    setBusy(true); setMessage('');
    try { await action(() => gone(at)); } catch (e) { fail(e, at); return false; } finally { setBusy(false); }
    if (gone(at)) return true;
    // In an open workspace only a check that passed tells that the clock is right.
    if (phase !== 'ready' || !session) setClock('');
    if (session) goOn(session);
    return true;
  }
  // asked is a confirmation that still means the workspace on the screen.
  const asked = async (question: Parameters<typeof confirm>[0]) => { const at = now(); return await confirm(question) && !gone(at); };
  // goOn does what the clock stopped, one after the other, once a check has passed and the person
  // chose Open, if they are asked (reduced).
  function goOn(s: VaultSession) {
    if (!s.isChecked(shown.current.vault)) return;
    setClock('');
    if (s.assurance().reduced) return;
    void stopped.current.splice(0).reduce<Promise<unknown>>((before, s) => before.then(s.go), Promise.resolve());
  }
  // The list of workspaces may be older than what another tab kept: it is read once more, and only
  // once until another workspace is chosen, or a server that alternates would keep the page reading.
  const readAgain = useRef('');
  useEffect(() => { readAgain.current = ''; }, [workspace.id]);
  useEffect(() => { if (other && readAgain.current !== other.workspace) { readAgain.current = other.workspace; const at = now(); (async () => onBound())().catch(e => fail(e, at)); } }, [other]);
  // checkAgain reads the list too, and then opens the workspace anew even if the list says the same: what
  // this browser knows may have changed, in another tab.
  const checkAgain = () => void run(async left => { await onBound(); if (!left()) setTries(n => n + 1); });
  // A manager facing older files sees Accept the restored copy only with an operator notice the
  // device accepts (rollback spec §5.1).
  useEffect(() => {
    if (!rolled?.canAccept || !session) return;
    let live = true;
    const at = now();
    session.again(() => serial(() => session.restoreOffer()), () => !live).then(o => { if (live) setOffer(o ?? 'none'); }, e => { if (live) { setOffer('none'); fail(e, at); } });
    return () => { live = false; };
  }, [rolled, session, fail]);
  // accept posts a restart the manager confirmed; the panel, and its button, stay until it is
  // accepted, so a refusal can be retried.
  const accept = (o: RestoreOffer) => session && run(async left => {
    await serial(() => session.acceptRestart(o));
    if (left()) return;
    setRolled(null); setOffer(null); setDiscard(null); await open(session);
  });
  // replace opens what the manager saw the server show (seen) in place of the vault this browser
  // knows, after they typed the workspace's name. The choice is for that one: if the server shows
  // something else by now, open refuses it again.
  const replace = (seen: OtherVaultShown) => session && seen.workspace === shown.current.workspace && run(async () => {
    bindings.delete(bindingKey(user, seen.workspace));
    session.giveVault(seen.workspace, seen.now); setOther(null); await open(session);
  });
  const acceptRestored = async (o: RestoreOffer) => {
    if (o.notice && await asked({ title: 'Accept the restored copy?', confirm: 'Accept the restored copy', danger: true, body: <>
      <p>Your administrator announced this restore from a backup. Everyone will see this copy, and {range(o)} are lost for everyone.</p>
      <p>The backup was checked at {new Date(o.notice.checkpoint.issued_ms).toLocaleString()}. Restore ID: <code>{o.notice.restore_id}</code></p></> })) void accept(o);
  };
  // start is Open or Start on the question before a first opening.
  const start = () => {
    if (!session) return;
    try { session.confirmReduced(); } catch (e) { fail(e, now()); return; }
    setAssurance(session.assurance()); setPhase('ready'); goOn(session);
  };
  // recheck drops this device's record pin only, after the user confirms, and opens again: it keeps
  // what this device saw of each workspace, so older files are still refused.
  const recheck = async () => {
    const vault = shown.current.vault;
    if (!session || !vault || !await asked({ title: 'Re-check this device?', confirm: 'Re-check this device', body: <>
      <p>Do this only if your administrator told you they restored or reset your device record. This device then checks the record again from its current start.</p>
      <p>It keeps what it saw of each workspace, so files older than that are still refused. Workspaces it never opened may ask you to confirm before they open.</p></> })) return;
    void run(async left => { await serial(() => session.recheck(vault)); if (left()) return; setRefused(null); await open(session); });
  };
  // resetRecord is the owner's way out of the account's cancellation cap (docs/VAULT-INTEGRATION.md,
  // "Recovering from the account cap"): after they confirm what it costs, this browser signs the
  // record reset that keeps its key and shows a link to KyIdentity, which asks them to sign in and
  // confirm it is them before it resets anything.
  const resetRecord = async () => {
    if (!session || !await confirm({ title: 'Reset your device record?', confirm: 'Sign the reset', danger: true, body: <>
      <p>Your device record is how your devices check each other's encrypted workspaces. Resetting it clears its history so cancelled changes fit again.</p>
      <p>What you lose: every device must re-check, and every workspace then opens once on each device with "Nothing earlier to compare with" until that device has opened it again. Changes only another device knew to refuse are no longer shared. Each device still refuses files older than it saw itself. You will sign in to {names.drive} again.</p>
      <p>Next, {names.account} asks you to sign in and confirm it is you.</p></> })) return;
    void run(async () => setResetLink(await serial(() => session.recordResetURL())));
  };
  // Discard newer changes… is in the manager's menu, never on the refusal screen (§5.2).
  const startDiscard = () => session && run(async left => { const offer = await serial(() => session.discardOffer()); if (!left()) setDiscard({ offer, typed: '' }); });
  // openRestored is this device's acknowledgement of the restart it showed (§5.2).
  const openRestored = (shown: AckRequired) => session && run(async left => {
    setAck(null); setPhase('opening');
    await serial(() => session.acknowledge(shown.ack));
    if (left()) return;
    show(session, '', false); setPhase(session.assurance().reduced ? 'reduced' : 'ready');
  });
  // act runs a tree change in the vault on the screen, which it names, and shows the verified result.
  const act = (action: (s: VaultSession, vault: string, workspace: string) => Promise<unknown>) => {
    const { workspace: id, vault } = shown.current;
    return session && vault && run(left => serial(async () => { if (left()) throw new VaultChanged(); if (!session.role(vault)) await session.renew(id, vault, kind); await action(session, vault, id); if (!left()) show(session); }));
  };

  // changePeople runs a change of who is in the folder and shows the folder as it is afterwards. Its
  // caller shows why it failed, unless that closes the folder.
  const changePeople = async (work: () => Promise<unknown>, done = '') => {
    const { workspace: id, vault } = shown.current, at = now();
    if (!session || !shared || !vault) return;
    setBusy(true); setMessage(''); setNews('');
    const look = async () => { setInside({ folder: vault, members: await session.folderMembers() }); setInvited(session.invited()); show(session); };
    try {
      await serial(async () => {
        if (shown.current.vault !== vault) throw new VaultChanged();
        // The last change may have closed it: it is saved, and only the witness did not answer.
        if (!session.role(vault)) await session.renew(id, vault, kind);
        try { await work(); } catch (e) { if (!closes(e)) await look().catch(() => {}); throw e; }
        await look();
      });
      if (shown.current.vault === vault) setNews(done);
      void shared.reload().catch(() => {});
    } catch (e) {
      if (!closes(e) && !(e instanceof DeviceWiped)) throw e;
      fail(e, at);
    } finally { setBusy(false); }
  };
  // Whoever is gone comes out as soon as a manager has the folder open, without a question: show says
  // who. It is tried once for one list (tidied), then again when the list is another or on Refresh.
  const tidied = useRef('');
  useEffect(() => {
    if (!session || !shared || phase !== 'ready' || !someGone || session.role() !== 'manager' || assurance.held || tidying) return;
    const list = who.map(m => `${m.user_id}:${m.state}`).join();
    if (tidied.current === list) return;
    tidied.current = list;
    setTidying(true);
    void changePeople(() => session.removeGone())
      .catch(e => setMessage(e instanceof Error ? e.message : 'The key could not be changed.')).finally(() => setTidying(false));
  }, [who, phase, assurance.held]);
  // The list is asked once a minute while the folder is on the screen, and what it says differently
  // from the page is read again.
  useEffect(() => {
    if (!shared || phase !== 'ready') return;
    const timer = setInterval(() => { if (document.visibilityState === 'visible') void shared.reload().catch(e => { if (e instanceof DeviceWiped) fail(e, now()); }); }, 60_000);
    return () => clearInterval(timer);
  }, [shared?.folder.id, phase]);
  const listed = shared && [shared.folder.key_change, shared.folder.members, shared.folder.managers].join();
  useEffect(() => {
    if (!session || !shared || phase !== 'ready' || !who.length || listed === counts(who)) return;
    void changePeople(() => session.refresh()).catch(e => setMessage(e instanceof Error ? e.message : 'Encrypted files are unavailable'));
  }, [listed]);

  const leave = async () => {
    const vault = shown.current.vault;
    if (!session || !shared || !vault) return;
    const others = who.filter(m => m.user_id !== user && !isGone(m));
    const first = () => { setNews(unconfirmed ? 'Confirm who is in this folder first. Then choose somebody else who can manage it, and you can leave it.' : 'Choose somebody else who can manage this folder first. Then you can leave it.'); setPeopleOpen(true); };
    if (role === 'manager' && others.length && !others.some(m => m.role === 'manager' && m.state === 'active')) { first(); return; }
    if (!await asked({ title: `Leave ${workspace.name}?`, confirm: others.length ? 'Leave folder' : 'Leave and delete', danger: true,
      body: others.length ? 'You can’t open it any more. To come back, somebody who manages it has to add you again.' : 'You are the only person in this folder. Leaving deletes it with everything in it.' })) return;
    void run(async left => {
      try { await serial(() => session.leavePeopleFolder(vault)); } catch (e) { if (isLastManager(e) && !left()) { first(); return; } throw e; }
      if (left()) await shared.reload(); else shared.onOut(`You left “${workspace.name}”.`);
    });
  };
  const deleteFolder = async () => {
    const vault = shown.current.vault;
    if (!session || !shared || !vault || !await asked({ title: `Delete ${workspace.name}?`, confirm: 'Delete folder', danger: true,
      body: 'Nobody can open it any more. People who manage it can restore it until deleted items are removed for good.' })) return;
    void run(async left => { await serial(() => session.deletePeopleFolder(vault)); if (left()) await shared.reload(); else shared.onOut(`“${workspace.name}” was deleted.`); });
  };

  // The key is the account's: what it opens is the workspace on the screen by then, a run of its own.
  const keyStep = async (work: (s: VaultSession) => Promise<string | null | void>) => {
    if (!session) return;
    let key: string | null | void = null, other = false;
    if (!await run(async () => {
      try { key = await work(session); } catch (e) {
        if (e instanceof KeyHere) setPhase('unlock');
        if (!await session.giveWay(e)) throw e;
        other = true;
      }
      setPassphrase(''); setAgain(''); setRecoveryInput('');
      if (!other) onUnlocked?.(session);
    })) return;
    if (other) { if (keyringScope()) setTries(n => n + 1); else await run(() => takeTheirs(session)); return; }
    if (typeof key === 'string') { setRecovery(key); setPhase('recovery'); } else await run(() => open(session));
  };
  const approve = (body: Record<string, string>) => stepUp(() => change('/api/devices/approve', 'POST', body));
  const linkTo = async (s: VaultSession, left: () => boolean) => {
    const kind = await s.link(approve);
    if (!left()) setPhase(kind === 'new' ? 'new-key' : 'restore');
  };
  const link = () => session && run(left => linkTo(session, left));
  // takeTheirs goes on without this browser's key once it gave way to the account's (giveWay): the
  // person opens the one another tab saved here, or restores it.
  async function takeTheirs(s: VaultSession) {
    const at = now();
    if (s.hasKey()) { setPhase('unlock'); return; }
    setOutrun(true); setPhase('link');
    await linkTo(s, () => gone(at));
  }

  const go = (id: string, name?: string) => {
    if (!session) return;
    const next = id === '' ? [] : path.some(p => p.id === id) ? path.slice(0, path.findIndex(p => p.id === id) + 1) : [...path, { id, name: name ?? '' }];
    if (look(id, false)) setPath(next);
  };
  // look lists a folder or the trash. Without a verified tree the view stays where it is.
  const look = (id: string, inTrash: boolean): boolean => {
    if (!session) return false;
    try { show(session, id, inTrash); } catch (e) { fail(e, now()); return false; }
    setParent(id); setTrash(inTrash);
    return true;
  };
  const enterTrash = () => {
    const s = session, { vault } = shown.current;
    if (!look(parent, true) || !s || !vault) return;
    // Without an answer the list is only longer than it should be. A wipe counts wherever the page is by then.
    void s.purged(vault).then(ids => { if (shown.current.vault === vault) { purged.current = ids; showNow.current(s); } }).catch(e => { if (e instanceof DeviceWiped) fail(e, now()); });
  };
  const leaveTrash = () => { look(parent, false); };

  const saveFile = (item: Item) => {
    const vault = shown.current.vault;
    return session && vault && run(async left => saveAs(await session.again(() => serial(() => session.download(vault, item)), left), item.name_error ? 'download' : item.name));
  };

  // pick opens the browser's file dialog. The page may go away while it is open, and nothing here
  // hears of the files chosen then but the input itself.
  const pick = (input: HTMLInputElement | null) => {
    if (!input) return;
    const where = workspace.name;
    input.onchange = () => { if (!input.isConnected) for (const f of Array.from(input.files ?? [])) addUnsaved(user, where, f.webkitRelativePath || f.name); };
    input.click();
  };

  // Uploads run one file at a time, each sealed in this browser before any byte is sent. A
  // batch belongs to the vault shown when it started: every queued step and retry names that
  // vault, the session refuses it once another is open, and a batch stops when its workspace
  // is left, also if somebody comes back to it. One the clock stopped waits, and begins again in
  // that visit only.
  function upload(tree: Tree | Promise<Tree>, target = parent, at = shown.current, during = visit.current): Promise<unknown> {
    const s = session, { workspace: id, vault: dest } = at, here = () => shown.current.workspace === id && shown.current.vault === dest, left = () => !here() || visit.current !== during;
    const where = workspace.name, nameOf = (e: Entry) => [...e.dirs, e.file.name].join('/');
    if (!s || !dest || left()) return Promise.resolve(tree).then(({ files }) => { for (const e of files) addUnsaved(user, where, nameOf(e)); }, () => {});
    // keyless: a file waits for a key that only a manager can make. That ends with the page it is on.
    let keyless = false;
    // Listed in the session's turn: during another's check the tree is empty.
    const list = () => { if (here()) showNow.current(s); };
    return run(async () => {
      const { dirs, files } = await tree;
      const mine = new Map(files.map(e => [e, { name: nameOf(e), where, active: true, off: left(), maybe: false } as Chosen]));
      for (const c of mine.values()) chosen.current.add(c);
      // rest are those without a row yet: whatever ends the batch gives them one, or the notice.
      const rest = new Map(mine);
      const failed = (e: Entry, error: string) => {
        const c = rest.get(e)!, key = Math.random();
        rest.delete(e);
        settle(c, false);
        // Retry is an upload of this file alone, from its folders on.
        setUploads(us => [...us, { key, name: e.file.name, fraction: 0, done: false, error, run: async () => {
          chosen.current.delete(c);
          setUploads(us => us.filter(u => u.key !== key));
          await upload({ dirs: e.dirs.map((_, i) => e.dirs.slice(0, i + 1)), files: [e] }, target, at, during);
          return false;
        } }]);
      };
      let waits = false; // the clock stopped it before it began: goOn begins it again
      try {
        if (left()) return;
        const ids = new Map<string, string>([['', target]]), names = new Map<string, Set<string>>();
        const taken = await serial(async () => {
          if (left()) return [];
          // A list needs a check that passed.
          if (!s.isChecked(dest)) await s.renew(id, dest, kind);
          for (const dir of [...dirs].sort((a, b) => a.length - b.length)) {
            const under = ids.get(dir.slice(0, -1).join('/')) ?? target, name = dir[dir.length - 1];
            let found = s.list(under).find(i => i.kind === 'folder' && i.state === 'live' && i.name === name)?.id;
            if (!found) { found = crypto.randomUUID(); await s.change({ Action: 'create', Kind: 'folder', Item: found, Parent: under, Name: name }, dest); }
            ids.set(dir.join('/'), found);
          }
          if (dirs.length) list();
          return files.map(e => {
            const under = ids.get(e.dirs.join('/')) ?? target, there = s.list(under);
            names.set(under, new Set(there.map(i => i.name)));
            return { e, under, existing: there.find(i => i.state === 'live' && i.name === e.file.name) };
          });
        }).catch(e => {
          if (e instanceof ClockWrong && !left() && mounted.current) {
            waits = true;
            stopped.current.push({ go: () => { for (const c of mine.values()) chosen.current.delete(c); return upload(tree, target, at, during); }, giveUp: () => { for (const c of mine.values()) { c.off = true; settle(c, false); } } });
          }
          throw e;
        });
        const taking = taken.filter(x => x.existing);
        const choice = taking.length ? await new Promise<Choice>(done => {
          if (!mounted.current || left()) { done('left'); return; }
          const asks: Clash = { key: Math.random(), names: taking.map(x => x.e.file.name), answer: c => {
            clashes.current = clashes.current.filter(x => x !== asks);
            setClash(clashes.current[0] ?? null);
            done(c);
          } };
          clashes.current.push(asks);
          setClash(clashes.current[0]);
        }) : 'keep';
        if (choice === 'left') throw new VaultChanged();
        // The batch's own names are taken before the first file is sent, so none that is numbered gets
        // one that a later file brings. twice: an earlier file of the batch brought the same one.
        const plan = taken.map((x, i) => ({ ...x, twice: taken.slice(0, i).some(y => y.under === x.under && y.e.file.name === x.e.file.name) }));
        for (const { e, under } of taken) names.get(under)!.add(e.file.name);
        // clocked: this device's clock stopped one file, so the rest wait for Retry with it.
        let clocked: ClockWrong | null = null;
        for (const { e, under, existing, twice } of plan) {
          const file = mine.get(e)!;
          if (existing && choice === 'cancel') { rest.delete(e); settle(file, true); continue; }
          if (existing?.kind === 'folder' && choice === 'replace') { failed(e, FOLDER_THERE); continue; }
          if (left()) throw new VaultChanged();
          const replace = existing && choice === 'replace' && !twice ? existing : undefined, number = twice || existing && !replace;
          // names are those the folder had, and those given since: after a file that failed there may be
          // no list to ask.
          const used = names.get(under)!;
          if (number && s.isChecked(dest)) for (const i of s.list(under)) used.add(i.name);
          const name = number ? freeName(e.file.name, used) : e.file.name;
          used.add(name);
          const key = Math.random(), kept: Kept = {}; // what Retry goes on with
          const work = async () => {
            file.active = true; file.maybe = false;
            setUploads(us => us.map(u => u.key === key ? { ...u, error: '', fraction: 0 } : u));
            try {
              if (left()) throw new VaultChanged();
              await s.upload(dest, under, e.file, name, fraction => setUploads(us => us.map(u => u.key === key ? { ...u, fraction } : u)), replace, (paused, why = PAUSED) => {
                // Paused, it holds nothing up: the page's other actions are free.
                if (paused) setBusy(false);
                keyless = paused && why === KEY_CHANGE;
                setUploads(us => us.map(u => u.key === key ? { ...u, waiting: paused ? why : '' } : u));
              }, work => serial(async () => { if (!here() || keyless && !mounted.current) throw new VaultChanged(); await work(); list(); }), kept);
              setUploads(us => us.map(u => u.key === key ? { ...u, done: true, fraction: 1 } : u));
              settle(file, true);
              return true;
            } catch (err) {
              file.maybe = !!(kept.sending?.asked || kept.sending?.saved);
              settle(file, false);
              // A wipe or a refusal stops the whole batch: fail takes the vault off the screen. So does
              // leaving the workspace, which took the row away too.
              if (closes(err)) throw err;
              setUploads(us => us.map(u => u.key === key ? { ...u, error: err instanceof Error ? err.message : 'Upload failed' } : u));
              if (err instanceof ClockWrong || err instanceof VaultChanged) throw err;
              // Refused, it may be that this account is no longer in the folder.
              if (err instanceof HttpError) void listAgain.current?.().catch(() => {});
              return false;
            }
          };
          const held: string = clocked ? (clocked as ClockWrong).message : '';
          setUploads(us => [...us, { key, name, fraction: 0, done: false, error: held, run: work }]);
          rest.delete(e);
          if (held) settle(file, false);
          else await work().catch(err => { if (!(err instanceof ClockWrong)) throw err; clocked = err; });
        }
        if (clocked) throw clocked as ClockWrong;
        await serial(async () => { if (s.isChecked(dest)) list(); });
      } catch (err) {
        if (!waits && !closes(err)) for (const e of [...rest.keys()]) if (!rest.get(e)!.off && mounted.current) failed(e, err instanceof Error ? err.message : 'Upload failed');
        throw err;
      } finally { for (const c of rest.values()) settle(c, false); }
    });
  }

  // tryAgain checks the open workspace once more, or opens it anew if it did not open. A form whose
  // key did not open comes back as it was filled in.
  const tryAgain = () => {
    if (!session?.isUnlocked() && ['link', 'new-key', 'restore', 'unlock', 'relink'].includes(phase)) setClock('');
    else if (phase === 'ready') void refresh();
    else setTries(n => n + 1);
  };
  const refresh = () => {
    tidied.current = '';
    return act(async (s, vault, id) => { await s.renew(id, vault, kind); if (shared) setInside({ folder: vault, members: await s.folderMembers() }); });
  };
  // retry is one file again. Its row says what is wrong; the clock is also told where Try again is.
  const retry = (u: Upload) => { const at = now(); void u.run().then(done => { if (session?.isChecked(shown.current.vault)) { show(session); if (done) goOn(session); } }).catch(e => fail(e, at)); };
  const clockAlert = clock && <section className="panel" role="alert" aria-labelledby="vault-clock-heading" style={{ marginBottom: '1rem' }}>
    <h2 id="vault-clock-heading">Check your computer&apos;s clock</h2>
    <p>{clock}</p>
    <div className="button-row"><button disabled={busy} onClick={tryAgain}>Try again</button></div>
  </section>;

  const folderPath = (id: string): string => {
    const names: string[] = [];
    for (let at = folders.find(f => f.id === id), n = 0; at && n < 64; at = folders.find(f => f.id === at!.parent), n++) names.unshift(at.name);
    return [workspace.name, ...names].join(' / ');
  };
  const within = (id: string, folder: string): boolean => {
    for (let at: string | undefined = id, n = 0; at && n < 64; at = folders.find(f => f.id === at)?.parent, n++) if (at === folder) return true;
    return false;
  };

  const showVersions = (item: Item) => { try { if (session) { setMessage(''); setHistory({ item, versions: session.versions(item.id) }); } } catch (e) { fail(e, now()); } };
  const deleteVersion = async ({ item }: { item: Item }, v: Version) => {
    if (!await asked({ title: `Delete version ${v.number} permanently?`, body: `${label(item)} keeps its other versions. Only a backup can bring this one back.`, confirm: 'Delete version', danger: true })) return;
    const at = now();
    void act(async (s, vault, id) => {
      try { await s.change({ Action: 'purge', Kind: 'file', Item: item.id, Revision: v.number }, vault); } catch (e) {
        // The list says what is left, unless the check that reads it finds something worse.
        if (closes(e) || deviceMessage(e)) throw e;
        try { if (!s.isChecked(vault)) await s.renew(id, vault, kind); if (!gone(at)) show(s); } catch (worse) { if (closes(worse) || deviceMessage(worse)) throw worse; }
        throw e;
      }
    });
  };
  const actions = (item: Item): MenuEntry[] => [
    ...(item.kind === 'folder' ? [{ label: 'Open', icon: <FolderOpen size={16} />, onSelect: () => go(item.id, item.name) }] : [{ label: 'Download', icon: <Download size={16} />, onSelect: () => void saveFile(item) },
      { label: 'Version history', icon: <History size={16} />, onSelect: () => showVersions(item) }]),
    ...(canEdit ? ['separator' as const,
      { label: 'Rename', icon: <PenLine size={16} />, onSelect: () => setEdit({ mode: 'rename', item, name: item.name, parent: item.parent }) },
      { label: 'Move', icon: <FolderInput size={16} />, onSelect: () => setEdit({ mode: 'move', item, name: item.name, parent: item.parent }) },
      ...(linksAllowed && !shared && item.kind === 'file' && !item.name_error && shown.current.vault ? [{ label: 'Public link', icon: <Link2 size={16} />, onSelect: () => setSharing({ item, vault: shown.current.vault! }) }] : []),
      'separator' as const,
      { label: 'Move to trash', icon: <Trash2 size={16} />, danger: true, onSelect: () => void act((s, vault) => s.change({ Action: 'trash', Kind: item.kind, Item: item.id }, vault)) }] : []),
  ];
  const letIn = async (p: Undecided) => {
    const name = p.name || p.user_id;
    if (session && await asked(p.now
      ? { title: `Make ${name} ${title(p.role)} again?`, confirm: 'Change the role', danger: true, body: `After the backup, ${name} was made ${title(p.now)}. This undoes it.` }
      : { title: `Add ${name} again?`, confirm: 'Add again', danger: true, body: `${name} was removed after the backup. They get a key again and can open every file in this workspace.` }))
      void run(() => open(session, p));
  };
  const purge = async (item: Item) => {
    if (await asked({ title: `Delete ${item.name} permanently?`, body: 'It is removed from the drive at once and cannot be restored here; only a backup can bring it back.', confirm: 'Delete permanently', danger: true }))
      void act((s, vault) => s.change({ Action: 'purge', Kind: item.kind, Item: item.id, Revision: 0 }, vault));
  };

  const againInput = useRef<HTMLInputElement>(null);
  const folderGone = (u: Unplaced) => u.parent !== '' && !folders.some(f => f.id === u.parent);
  const forget = (u: Unplaced) => { session?.forgetUpload(u); setUnplaced(us => us.filter(x => x !== u)); };
  const discardUpload = async (u: Unplaced) => {
    if (u.gone || await asked({ title: `Discard ${u.name}?`, body: mayWrite ? 'It goes to the trash, where you can restore it.' : 'It is in no folder, so nobody can open it. This browser then forgets it.', confirm: 'Discard', danger: true }))
      void act(async s => { await s.discardUpload(u); setUnplaced(us => us.filter(x => x !== u)); });
  };

  const ready = phase === 'ready';
  const pageTitle = view === 'settings' ? 'Workspace settings' : trash ? 'Trash' : path.at(-1)?.name ?? workspace.name;
  const crumbs = view === 'settings' || trash ? [{ key: 'root', name: workspace.name, go: () => { setView('files'); go(''); } }]
    : path.length ? [{ key: 'root', name: workspace.name, go: () => go('') }, ...path.slice(0, -1).map(p => ({ key: p.id, name: p.name, go: () => go(p.id) }))] : [];
  const newMenu: MenuEntry[] = [
    { label: 'New folder', icon: <FolderPlus size={16} />, onSelect: () => setNewFolder('') },
    'separator',
    { label: 'Upload folder', icon: <FolderUp size={16} />, onSelect: () => pick(folderInput.current) },
  ];
  const finished = uploads.filter(u => u.done).length;
  const canDrop = (dt: DataTransfer) => ready && canEdit && !trash && view === 'files' && dt.types.includes('Files');

  const keyPanel = (title: string, body: ReactNode) => <section className="panel" aria-labelledby="vault-key-heading" style={{ maxWidth: '36rem' }}>
    <h2 id="vault-key-heading"><Lock size={18} aria-hidden="true" /> {title}</h2>{body}</section>;
  const passphraseFields = (confirmIt: boolean) => <>
    <label className="field">Passphrase<input type="password" autoFocus required minLength={12} autoComplete={confirmIt ? 'new-password' : 'current-password'} value={passphrase} onChange={e => setPassphrase(e.target.value)} /></label>
    {confirmIt && <label className="field">Passphrase again<input type="password" required autoComplete="new-password" value={again} onChange={e => setAgain(e.target.value)} /></label>}
  </>;
  const newOk = passphrase.length >= 12 && passphrase === again;

  // refusal is what is wrong with the workspace or this sign-in: the clock never takes its place.
  const refusal: ReactNode = pin ? <section className="panel" role="alert" aria-labelledby="vault-pin-heading">
    <h2 id="vault-pin-heading">Warning: an encryption key changed</h2>
    <p className="alert alert-error">{say(pin.message)}</p>
    {pin.kind === 'key' && <div className="button-row"><button className="btn-danger" onClick={() => { session?.acceptKey(pin.id, pin.fingerprint); setPin(null); if (session) void run(() => open(session)); }}>Trust the new key</button></div>}
  </section>
    : ack ? <section className="panel" role="alert" aria-labelledby="vault-ack-heading">
      <h2 id="vault-ack-heading">{say('This workspace was restored')}</h2>
      <p>{say(ack.message)}</p>
      <p>Changes this device saw after that are not in this copy. Your choice is kept on this device only.</p>
      <div className="button-row"><button className="btn-secondary" onClick={() => { setAck(null); setPhase('declined'); }}>Not now</button><button className="btn-danger" disabled={busy} onClick={() => void openRestored(ack)}>Open the restored copy</button></div>
    </section>
    : signIn ? <section className="panel" role="alert" aria-labelledby="vault-sign-in-heading">
      <h2 id="vault-sign-in-heading">Sign in again</h2>
      <p>{SIGN_IN_AGAIN}</p>
      {signInPrompt}
    </section>
    : rolled ? <section className="panel" role="alert" aria-labelledby="vault-rolled-heading">
      <h2 id="vault-rolled-heading">These files are older than before</h2>
      <p className="alert alert-error">{shared && !managed ? LOST : say(rolled.message)}</p>
      {rolled.canAccept && offer === 'none' && <p>No restore was announced for this drive. Contact your administrator.</p>}
      {rolled.canAccept && offer && offer !== 'none' && <>
        <p>Your administrator announced a restore from a backup. If you accept the restored copy, {range(offer)} are lost for everyone.</p>
        <div className="button-row"><button className="btn-danger" disabled={busy} onClick={() => void acceptRestored(offer)}>Accept the restored copy</button></div>
      </>}
    </section>
    : other ? <OtherVault now={other.now ? 'other' : 'none'} name={workspace.name} busy={busy} onCheck={checkAgain} onReplace={workspace.role === 'manager' ? () => void replace(other) : undefined} />
    : refused ? <section className="panel" role="alert" aria-labelledby="vault-refused-heading">
      <h2 id="vault-refused-heading">{say("Can't check this workspace")}</h2>
      <p className="alert alert-error">{say(refused.message)}</p>
      <p>If your administrator restored or reset your device record, re-check this device. If it is still refused after that, don't re-check again; tell your administrator.</p>
      <div className="button-row"><button disabled={busy} onClick={() => void recheck()}>Re-check this device</button></div>
    </section>
    : null;
  const stage: ReactNode = refusal ? <>{refusal}{clockAlert}</>
    : clockAlert ? clockAlert
    : phase === 'reduced' ? <section className="panel" role="alert" aria-labelledby="vault-reduced-heading">
      {assurance.fresh ? <>
        <h2 id="vault-reduced-heading">{say('Your new encrypted workspace is ready')}</h2>
        <p>It is empty. If you expected files here, don't continue and {askForHelp}.</p>
      </> : <>
        <h2 id="vault-reduced-heading">Nothing earlier to compare with</h2>
        <p>{say("There is no earlier record of this workspace to compare with yet, so we can't check whether these are the newest files. From now on this browser will notice if older ones are shown.")}</p>
        <p>{say('This is normal the first time you open a workspace in this browser, or after its data was cleared.')}</p>
      </>}
      <div className="button-row"><button className="btn-secondary" onClick={() => { giveUpStopped(); setPhase('declined'); }}>Cancel</button><button onClick={start}>{assurance.fresh ? 'Start' : 'Open'}</button></div>
    </section>
    : phase === 'declined' ? <div className="panel drive-empty"><Lock size={32} aria-hidden="true" /><h3>Not opened</h3><p>{say('This workspace was not opened on this device. Open it again from the workspace list when you are ready.')}</p></div>
    : phase === 'loading' || phase === 'opening' ? (message ? shut && session && workspace.vault ? <ReleasedFiles key={workspace.vault} session={session} user={user} workspace={workspace} kind={kind} busy={serial} saveAs={saveAs} /> : null : <Opening key={workspace.id}>{phase === 'opening' ? 'Opening encrypted files…' : 'Loading encryption…'}</Opening>)
    : phase === 'locked' ? keyPanel(`Unlock with ${names.account}`, <>
      <p>{lockedBy === 'downgrade_refused' || lockedBy === 'decrypt_failed'
        ? `${names.account} did not deliver a valid key, so nothing was opened. Sign in again to retry.`
        : lockedBy === 'storage_unavailable' ? 'This browser blocks site storage. Allow it for this site, then sign in again.'
        : `Encrypted files open with the key ${names.account} holds for you. Nothing is saved or shown until you unlock.`}</p>
      <div className="button-row"><button onClick={() => void unlockWithAccount()}>Unlock with {names.account}</button></div></>)
    : phase === 'needs-manager' ? <div className="panel drive-empty"><Lock size={32} aria-hidden="true" /><h3>Encryption is not set up yet</h3><p>A manager of this workspace must open it once to turn on end-to-end encryption. Then its files open here.</p></div>
    : phase === 'link' ? keyPanel('Set up encryption on this browser', <>
      <p>Files in this workspace are end-to-end encrypted: this browser seals and opens them, and the server never sees their names or contents. First link this browser to your account and protect its key with a passphrase.</p>
      <div className="button-row"><button disabled={busy} onClick={() => void link()}>Set up encryption</button></div></>)
    : phase === 'new-key' ? keyPanel('Choose a passphrase', <form className="form" onSubmit={e => { e.preventDefault(); if (newOk) void keyStep(s => s.createKey(passphrase)); }}>
      <p>The passphrase protects your encryption key on this browser. It never leaves this browser, and you enter it each time you open encrypted files. Use at least 12 characters.</p>
      {passphraseFields(true)}
      <div className="button-row"><button disabled={busy || !newOk}>Create encryption key</button></div></form>)
    : phase === 'restore' ? keyPanel('Restore your encryption key', <form className="form" onSubmit={e => { e.preventDefault(); if (newOk && recoveryInput.trim()) void keyStep(s => s.restore(recoveryInput, passphrase)); }}>
      <p>{outrun ? 'Another browser set up encryption for your account first, so this one uses the same key.' : 'Your account already has an encryption key.'} Enter the recovery key you saved when you set it up, then choose a passphrase for this browser.</p>
      <label className="field">Recovery key<input autoFocus required autoComplete="off" spellCheck={false} value={recoveryInput} onChange={e => setRecoveryInput(e.target.value)} /></label>
      {passphraseFields(true)}
      <div className="button-row"><button disabled={busy || !newOk || !recoveryInput.trim()}>Restore key</button></div></form>)
    : phase === 'unlock' ? keyPanel('Unlock encrypted files', <form className="form" onSubmit={e => { e.preventDefault(); if (passphrase) void keyStep(s => keyringScope() ? s.adoptPassphrase(passphrase) : s.unlock(passphrase)); }}>
      <p>Enter the passphrase that protects your encryption key on this browser.</p>
      {passphraseFields(false)}
      <div className="button-row"><button disabled={busy || !passphrase}>Unlock</button></div></form>)
    : phase === 'relink' ? keyPanel('Link this browser again', <form className="form" onSubmit={e => { e.preventDefault(); if (passphrase) void keyStep(s => s.relinkKept(approve, passphrase)); }}>
      <p>Your encryption key is still saved in this browser, so do not clear its site data. Enter its passphrase to link the browser to your account again. If the server lost your key, it gets the same one back, and you get a new recovery key in place of the old one.</p>
      {passphraseFields(false)}
      <div className="button-row"><button disabled={busy || !passphrase}>Link this browser again</button></div></form>)
    : phase === 'recovery' ? keyPanel('Save your recovery key', <>
      <p>Store your recovery key somewhere safe, away from this device: on paper or in a password manager. Once you confirm below, it is not shown again.</p>
      <p className="alert alert-warn">If you lose every device with your encryption key and this recovery key, nobody can open your personal files again, not even your administrator.</p>
      <pre className="font-mono" style={{ whiteSpace: 'pre-wrap', wordBreak: 'break-all' }} aria-label="Recovery key">{recovery}</pre>
      <div className="button-row">
        <button className="btn-secondary" onClick={() => void navigator.clipboard.writeText(recovery).then(() => setCopied(true), () => setMessage('Copy failed; select the key and copy it.'))}><Copy size={16} aria-hidden="true" />{copied ? 'Copied' : 'Copy'}</button>
        <button onClick={() => { session?.recoverySaved(); setRecovery(''); setCopied(false); if (session) void run(() => open(session)); }}>I saved my recovery key</button>
      </div></>)
    : null;

  const filesPanel = <div className={dragging ? 'panel drive-files-panel drive-drop-active' : 'panel drive-files-panel'}
    onDragOver={e => { if (canDrop(e.dataTransfer)) { e.preventDefault(); setDragging(true); } }}
    onDragLeave={e => { if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragging(false); }}
    onDrop={e => { setDragging(false); if (!canDrop(e.dataTransfer)) return; e.preventDefault(); const where = workspace.name; void upload(fromDataTransfer(e.dataTransfer, (path, folder) => addUnsaved(user, where, path, folder ? 'folder' : 'file'))); }}>
    {trash && <div className="drive-trash-banner"><p>Restore deleted items or delete them permanently.</p>
      <div className="drive-toolbar-actions"><button className="btn-secondary" onClick={leaveTrash}><ArrowLeft size={16} aria-hidden="true" />Back to files</button></div></div>}
    {saving && <p className="drive-saving" role="status">{ahead === 0 ? 'Still saving.' : ahead === 1 ? 'Someone else is saving in this folder. Yours is next in line.' : `Others are saving in this folder. ${ahead} come before you.`} Keep this page open until it finishes.</p>}
    {uploads.length > 0 && <section className="drive-uploads" aria-label="Uploads">
      <div className="drive-uploads-head"><span role="status">{finished === uploads.length ? `${finished} ${finished === 1 ? 'file' : 'files'} uploaded` : `Uploading ${finished} of ${uploads.length}`}</span>
        {finished > 0 && <button className="btn-ghost btn-sm" onClick={() => setUploads(us => us.filter(u => !u.done))}>Clear finished</button>}</div>
      <ul>{uploads.map(u => <li key={u.key}>
        <span title={u.name}>{u.name}</span>
        <progress max={1} value={u.fraction} aria-label={`Upload progress for ${u.name}`} />
        <span>{u.done ? 'Done' : u.error ? '' : u.fraction >= 1 ? 'Saving…' : `${Math.round(u.fraction * 100)}%`}</span>
        {u.waiting && <span role="status">{u.waiting}</span>}
        {u.error && <div className="drive-upload-problem"><span role="alert">{say(u.error)}</span><button className="btn-secondary btn-sm" onClick={() => retry(u)}>Retry</button></div>}
      </li>)}</ul></section>}
    {items.length > 0 ? <div className="drive-table"><table>
      <thead><tr><th>Name</th><th className="num">Size</th><th className="col-actions"><span className="sr-only">Actions</span></th></tr></thead>
      <tbody>{[...items].sort((a, b) => a.kind === b.kind ? a.name.localeCompare(b.name) : a.kind === 'folder' ? -1 : 1).map(item => <tr key={item.id}>
        <td><span className="drive-name-cell">{item.kind === 'folder' ? <FolderIcon /> : <FileIcon file={item} />}<span className="drive-name-text">
          {trash ? <span className="drive-file-name">{label(item)}</span>
            : <button className="drive-file-name btn-link" onClick={() => item.kind === 'folder' ? go(item.id, item.name) : void saveFile(item)}>{label(item)}</button>}
          <span className="drive-row-meta">{item.kind === 'folder' ? 'Folder' : `Encrypted file${size(item) ? ` · ${size(item)}` : ''}`}</span></span></span></td>
        <td className="num">{size(item) || '—'}</td>
        <td className="col-actions">{trash ? <div className="button-row">
          {canEdit && <button className="btn-secondary" disabled={busy} onClick={() => void act((s, vault) => s.change({ Action: 'restore', Kind: item.kind, Item: item.id }, vault))}><RotateCcw size={16} aria-hidden="true" />Restore</button>}
          {canPurge && <button className="btn-danger-quiet" disabled={busy} onClick={() => void purge(item)}>Delete permanently</button>}</div>
          : <Menu className="row-menu" label={`Actions for ${item.kind === 'folder' ? 'folder ' : ''}${label(item)}`} items={actions(item)} />}</td>
      </tr>)}</tbody></table></div>
      : <div className="drive-empty">{trash ? <Trash2 size={32} aria-hidden="true" /> : <FolderOpen size={32} aria-hidden="true" />}
        <h3>{trash ? 'Trash is empty' : parent ? 'This folder is empty' : 'No files here yet'}</h3>
        <p>{trash ? 'Deleted items appear here until restored or deleted permanently.' : canEdit ? 'Drop files here or upload them. They are encrypted in this browser first.' : say('Files shared with this workspace will appear here.')}</p>
        {!trash && canEdit && <div className="button-row"><button className="btn-secondary" disabled={busy} onClick={() => pick(uploadInput.current)}><Upload size={16} aria-hidden="true" />Upload files</button></div>}</div>}
  </div>;

  // verify marks a member verified once the user says they compared the number shown.
  const verify = async (p: Checked, name = p.user) => {
    if (await asked({ title: `Mark ${name} as verified?`, body: <><p>Only if {name} read you exactly this safety number, in person or on a call you trust:</p><p><code>{p.safety}</code></p></>, confirm: 'Mark as verified' }))
      void act(async s => s.markVerified(p));
  };

  // Somebody who was added again since is not named any more.
  const out = takenOut.filter(m => !people.some(p => p.user === m.user_id));
  const filesView = ready ? <>
    {clockAlert}
    {shared && <Notices members={who} user={user} manager={manager} unconfirmed={!!unconfirmed} tidying={tidying} invited={invited} onPeople={() => setPeopleOpen(true)} onForgetInvited={() => { session?.invite([]); setInvited([]); }} onNewFolder={shared.onNewFolder} />}
    {shared && session && unconfirmed?.mine && <Restored session={session} list={unconfirmed.list} members={who} checked={people} user={user} act={changePeople} />}
    {!shared && people.length > 0 && <details className="panel" style={{ marginBottom: '1rem' }}>
      <summary>People in this workspace ({people.filter(p => p.verified).length} of {people.length} verified)</summary>
      <p>Compare a person's safety number with them in person or on a call you trust; they see the same number for you. It changes if either key changes.</p>
      <ul>{people.map(p => <li key={p.user} className="vault-person">
        <strong>{p.user}</strong> {p.verified ? 'Verified' : 'Not verified'}
        <div>Safety number: {p.safety ? <code data-testid="safety-number">{p.safety}</code> : 'unavailable for this key'}</div>
        {!p.verified && p.safety && <button className="btn-secondary" disabled={busy} onClick={() => void verify(p)}>Mark {p.user} as verified</button>}
      </li>)}</ul>
    </details>}
    {assurance.notRecorded && <p className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}>{say('Not yet recorded for your other devices. Your latest change is saved here; it is recorded for your other devices when this workspace opens again, and further changes wait until then.')}</p>}
    {assurance.signIn && <div className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}><p>{SIGN_IN_AGAIN}</p>{signInPrompt}</div>}
    {assurance.held && !assurance.notRecorded && !assurance.warning && !assurance.signIn && <p className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}>An earlier change from this browser is still being checked, so changes wait. Refresh to check again.</p>}
    {assurance.warning && <div style={{ marginBottom: '1rem' }}><Alert>{say(assurance.warning)}</Alert></div>}
    {reseal && session && <section className="panel" aria-labelledby="vault-reseal-heading" style={{ marginBottom: '1rem' }}>
      <h2 id="vault-reseal-heading">Save your encryption key again</h2>
      <p>The key that {names.account} keeps for you has changed since you last signed in here. Save your encryption key under the new one, or your other browsers and devices can't open your files. Your files and your encryption key stay the same. This browser can do it for 7 days after your last sign-in ended.</p>
      <div className="button-row"><button disabled={busy} onClick={() => void resealCopy(session)}>Save key again</button></div>
    </section>}
    {assurance.accountCap && <section className="panel" aria-labelledby="vault-reset-heading" style={{ marginBottom: '1rem' }}>
      <h2 id="vault-reset-heading">Reset your device record</h2>
      {resetLink ? <>
        <p>Signed by this browser. Continue to {names.account} to confirm it is you; nothing changes until you do. Then sign in to {names.drive} again and re-check each device.</p>
        <div className="button-row"><a className="btn" href={resetLink} target="_blank" rel="noopener noreferrer" onClick={() => setResetLink('')}>Continue to {names.account}</a></div>
      </> : <>
        <p>Only the owner of this account can do this, with their own {names.account} sign-in.</p>
        <div className="button-row"><button className="btn-secondary" disabled={busy} onClick={() => void resetRecord()}>Reset device record…</button></div>
      </>}
    </section>}
    {undecided.length > 0 && <section className="panel" aria-labelledby="vault-undecided-heading" style={{ marginBottom: '1rem' }}>
      <h2 id="vault-undecided-heading">Check who may open this workspace</h2>
      <p>This server was restored from a backup, so its groups are older than the changes below. The changes stay in force. If one is right, correct the group in {names.account}, or the group permissions here. If not, undo it.</p>
      <ul>{undecided.map(p => { const name = p.name || p.user_id; return <li key={p.user_id} className="vault-person">
        <strong>{name}</strong> {p.now ? `Made ${title(p.now)} after the backup, was ${title(p.role)}` : 'Removed after the backup'}
        <div><button className="btn-secondary" disabled={busy} onClick={() => void letIn(p)}>{p.now ? `Make ${name} ${title(p.role)} again` : `Add ${name} again`}</button></div>
      </li>; })}</ul>
    </section>}
    {waiting.length > 0 && <div style={{ marginBottom: '1rem' }}><Alert tone="info">Waiting to set up encryption: {waiting.map(w => w.name || w.user_id).join(', ')}. They can open these files once they set up encryption and a manager opens this workspace again.</Alert></div>}
    {unplaced.filter(u => u.again).map(u => <div key={u.note} className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}>
      <p>{folderGone(u) ? `Please choose ${u.name} again. Its upload did not finish, and its folder is gone, so it goes to ${workspace.name}.` : `Please choose ${u.name} again. Its upload to ${u.parent ? folderPath(u.parent) : workspace.name} did not finish.`}</p>
      <div className="button-row">{canEdit && <button className="btn-secondary" disabled={busy} aria-label={`Choose ${u.name} again`} onClick={() => { chooseFor.current = u; pick(againInput.current); }}>Choose file</button>}<button className="btn-ghost" aria-label={`Forget ${u.name}`} onClick={() => forget(u)}>Leave it</button></div>
    </div>)}
    {unplaced.filter(u => !u.again).map(u => <div key={u.note} className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}>
      <p>{u.gone ? `${u.name} was uploaded, but the server no longer has it. Upload it again if you still need it.`
        : `${u.name} was uploaded, but ${!mayWrite ? 'you can\'t add files here any more' : folderGone(u) ? 'its folder is gone' : 'it couldn\'t be put in its folder'}. A file in no folder is deleted after 30 days.${canEdit ? ' Choose another folder for it, or discard it.' : ''}`}</p>
      <div className="button-row">{canEdit && !u.gone && <button className="btn-secondary" disabled={busy} onClick={() => setPlaceIn({ upload: u, parent: '' })}>Choose another folder</button>}<button className={u.gone ? 'btn-secondary' : 'btn-danger-quiet'} disabled={busy || mayWrite && !canEdit} onClick={() => void discardUpload(u)}>{u.gone ? 'OK' : 'Discard'}</button></div>
    </div>)}
    <div className="drive-commands">
      {!trash && <button className="btn-ghost" disabled={busy || saving} onClick={() => setEverything(true)}><Download size={16} aria-hidden="true" />Download all my files</button>}
      {!trash && <button className="btn-ghost" onClick={enterTrash}><Trash2 size={16} aria-hidden="true" />Trash</button>}
      <button className="icon-btn" aria-label="Refresh" title="Refresh" disabled={busy} onClick={() => void refresh()}><RefreshCw size={16} aria-hidden="true" /></button>
    </div>
    {filesPanel}
  </> : stage;

  // data-folder and data-uploads expose the open folder and the upload rows, which nothing shows
  // outside the ready view, so a reset (a wipe) is checked directly.
  return <section className="page drive-page" data-folder={parent || undefined} data-uploads={uploads.length || undefined}>
    <header className="ky-page-head drive-head">
      <div>
        <nav className="drive-crumbs" aria-label="Folder path">
          {crumbs.map(c => <span key={c.key} className="drive-crumb"><button className="btn-link" onClick={c.go}>{c.name}</button><ChevronRight size={18} aria-hidden="true" /></span>)}
          <h1 className="ky-page-title">{pageTitle}</h1>
        </nav>
        <p className="ky-page-lede">{trash ? 'Restore deleted items or delete them permanently.' : view === 'settings' ? 'Group permissions, storage and retention for this workspace.' : shared && people.length ? `End-to-end encrypted files, shared with ${people.length === 1 ? 'one person' : `${people.length} people`}` : 'End-to-end encrypted files'}</p>
      </div>
      {shared && ready && <div className="page-actions">
        <button className="btn-secondary" onClick={() => setPeopleOpen(true)}><Users size={16} aria-hidden="true" />People</button>
        <Menu label="Folder" trigger="text" items={[
          ...(role === 'manager' ? [{ label: 'Rename folder', icon: <PenLine size={16} />, disabled: busy || someGone || !!unconfirmed, onSelect: () => { setMessage(''); setRenaming(workspace.name); } }] : []),
          { label: 'Leave folder', icon: <LogOut size={16} />, danger: true, disabled: busy, onSelect: () => void leave() },
          ...(role === 'manager' ? [{ label: 'Delete folder', icon: <Trash2 size={16} />, danger: true, disabled: busy, onSelect: () => void deleteFolder() }] : [])]} />
      </div>}
      {ready && canEdit && !trash && view === 'files' && <div className="page-actions">
        <button className="btn-secondary drive-upload-button" disabled={busy} onClick={() => pick(uploadInput.current)}><Upload size={16} aria-hidden="true" />Upload files</button>
        <Menu label="New" trigger="primary" items={newMenu} />
      </div>}
      {rolled?.canAccept && <div className="page-actions"><Menu label="Manage" trigger="primary" items={[{ label: 'Discard newer changes…', icon: <Trash2 size={16} />, danger: true, onSelect: () => void startDiscard() }]} /></div>}
      {ready && canEdit && <>
        <input ref={uploadInput} type="file" multiple hidden aria-label="Choose files to upload" onChange={e => { const chosen = Array.from(e.target.files ?? []); e.target.value = ''; void upload({ dirs: [], files: chosen.map(file => ({ dirs: [], file })) }); }} />
        <input ref={againInput} type="file" hidden aria-label="Choose the file again" onChange={e => { const file = e.target.files?.[0], u = chooseFor.current; e.target.value = ''; if (!file || !u) return; forget(u); void upload({ dirs: [], files: [{ dirs: [], file }] }, folderGone(u) ? '' : u.parent); }} />
        <input ref={folderInput} type="file" hidden aria-label="Choose folder to upload" {...{ webkitdirectory: '' }} onChange={e => { const chosen = e.target.files; if (chosen) { const tree = fromFolderInput(chosen); e.target.value = ''; void upload(tree); } }} />
      </>}
    </header>
    {message && !history && renaming === null && <div style={{ marginBottom: '1rem' }}><Alert>{say(message)}</Alert></div>}
    {news && <div style={{ marginBottom: '1rem' }}><Alert tone="info">{news}{news.includes('joined') && <> <button className="btn-link" onClick={() => setPeopleOpen(true)}>Show safety numbers</button></>}</Alert></div>}
    {out.length > 0 && <div style={{ marginBottom: '1rem' }}><Alert tone="info">{removedNews(out)}</Alert></div>}
    {notice && managed && <p className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}>{say(notice)}</p>}
    {late && <p className="alert alert-warn" role="status" style={{ marginBottom: '1rem' }}>{say(late)}</p>}
    {settings ? <Tabs.Root value={view} onValueChange={v => setView(v as typeof view)}>
      <Tabs.List className="tabs" aria-label="Workspace views">
        <Tabs.Tab value="files" className="tab">Files</Tabs.Tab>
        <Tabs.Tab value="settings" className="tab">Workspace settings</Tabs.Tab>
      </Tabs.List>
      <Tabs.Panel value="files">{filesView}</Tabs.Panel>
      <Tabs.Panel value="settings">{settings}</Tabs.Panel>
    </Tabs.Root> : filesView}

    {newFolder !== null && <Dialog title="New folder" description={`Create in ${parent ? folderPath(parent) : workspace.name}`} onClose={() => setNewFolder(null)}
      onSubmit={() => void act(async (s, vault) => { await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: parent, Name: newFolder.trim() }, vault); setNewFolder(null); })}
      footer={<><button type="button" className="btn-secondary" onClick={() => setNewFolder(null)}>Cancel</button><button disabled={busy || !newFolder.trim()}>Create</button></>}>
      {clock && <Alert>{clock}</Alert>}
      <label className="field">Folder name<input autoFocus required value={newFolder} onChange={e => setNewFolder(e.target.value)} /></label>
    </Dialog>}
    {edit && <Dialog title={edit.mode === 'rename' ? `Rename ${edit.item.name}` : `Move ${edit.item.name}`} onClose={() => setEdit(null)}
      onSubmit={() => void act(async (s, vault) => { await s.change({ Action: 'move', Kind: edit.item.kind, Item: edit.item.id, Parent: edit.parent, Name: edit.name.trim() }, vault); setEdit(null); })}
      footer={<><button type="button" className="btn-secondary" onClick={() => setEdit(null)}>Cancel</button><button disabled={busy || !edit.name.trim()}>{edit.mode === 'rename' ? 'Rename' : 'Move'}</button></>}>
      {clock && <Alert>{clock}</Alert>}
      {edit.mode === 'rename' ? <label className="field">Name<input autoFocus required value={edit.name} onChange={e => setEdit({ ...edit, name: e.target.value })} /></label>
        : <label className="field">Move to<select value={edit.parent} onChange={e => setEdit({ ...edit, parent: e.target.value })}>
          <option value="">{workspace.name}</option>
          {folders.filter(f => !(edit.item.kind === 'folder' && within(f.id, edit.item.id))).map(f => <option key={f.id} value={f.id}>{folderPath(f.id)}</option>)}
        </select></label>}
    </Dialog>}
    {placeIn && <Dialog title={`Place ${placeIn.upload.name}`} onClose={() => setPlaceIn(null)}
      onSubmit={() => void act(async s => { await s.placeUpload(placeIn.upload, placeIn.parent); setUnplaced(us => us.filter(x => x !== placeIn.upload)); setPlaceIn(null); })}
      footer={<><button type="button" className="btn-secondary" onClick={() => setPlaceIn(null)}>Cancel</button><button disabled={busy}>Place here</button></>}>
      <label className="field">Folder<select value={placeIn.parent} onChange={e => setPlaceIn({ ...placeIn, parent: e.target.value })}>
        <option value="">{workspace.name}</option>
        {folders.map(f => <option key={f.id} value={f.id}>{folderPath(f.id)}</option>)}
      </select></label>
    </Dialog>}
    {clash && <Dialog key={clash.key} title={clash.names.length === 1 ? `${clash.names[0]} already exists` : `${clash.names.length} files already exist`}
      onClose={() => { clash.answer('cancel'); }}
      footer={<>
        <button type="button" className="btn-ghost" onClick={() => { clash.answer('cancel'); }}>Cancel</button>
        <button type="button" className="btn-secondary" onClick={() => { clash.answer('keep'); }}>Keep both</button>
        <button type="button" autoFocus onClick={() => { clash.answer('replace'); }}>Replace (new version)</button>
      </>}>
      <p>{clash.names.length === 1 ? 'A file with this name is already in the folder.' : 'Files with these names are already in their folders.'} Replace uploads {clash.names.length === 1 ? 'it' : 'each'} as a new version. Keep both uploads {clash.names.length === 1 ? 'it' : 'them'} under a numbered name. Cancel skips {clash.names.length === 1 ? 'it' : 'these files'}.</p>
    </Dialog>}
    {history && <VersionList item={history.item} name={label(history.item)} versions={history.versions} busy={busy} error={message || clock} canDelete={canPurge && canEdit}
      note={!canPurge ? 'Only a manager can delete them.' : canEdit ? '' : 'They can be deleted once an earlier change from this browser is checked.'} onClose={() => setHistory(null)}
      onDownload={v => void saveFile({ ...history.item, latest: v.number })} onDelete={v => void deleteVersion(history, v)} />}
    {sharing && session && <PublicLinkDialog name={sharing.item.name} onClose={() => setSharing(null)} onWiped={e => fail(e, now())}
      seal={() => session.again(() => serial(async () => sealLink(await loadBridge(), sharing.item.name, await session.download(sharing.vault, sharing.item))))} />}
    {peopleOpen && session && shared && ready && <People session={session} folder={workspace.name} members={who} checked={people} user={user} manager={manager} unconfirmed={!!unconfirmed} invited={invited}
      act={changePeople} onVerify={p => void verify(p, who.find(m => m.user_id === p.user)?.name)} onClose={() => setPeopleOpen(false)} />}
    {renaming !== null && shared && <Dialog title={`Rename ${workspace.name}`} onClose={() => setRenaming(null)}
      onSubmit={() => void act(async s => { await s.renamePeopleFolder(renaming.trim()); setRenaming(null); await shared.reload(); })}
      footer={<><button type="button" className="btn-secondary" onClick={() => setRenaming(null)}>Cancel</button><button disabled={busy || !renaming.trim()}>Rename</button></>}>
      {(message || clock) && <Alert>{say(message || clock)}</Alert>}
      <label className="field">Name<input autoFocus required maxLength={255} value={renaming} onChange={e => setRenaming(e.target.value)} /></label>
    </Dialog>}
    {discard && <Dialog title="Discard newer changes?" onClose={() => setDiscard(null)}
      onSubmit={() => { if (discard.typed.trim() === workspace.name) void accept(discard.offer); }}
      footer={<><button type="button" className="btn-secondary" onClick={() => setDiscard(null)}>Cancel</button><button className="btn-danger" disabled={busy || discard.typed.trim() !== workspace.name}>Discard newer changes</button></>}>
      {clock && <Alert>{clock}</Alert>}
      <p>No restore was announced for this drive. Discarding keeps the files this server holds now: {range(discard.offer)} are lost for everyone, and every member sees that you discarded them.</p>
      <label className="field">{say('Type the workspace name')}, {workspace.name}, to confirm<input autoFocus required autoComplete="off" value={discard.typed} onChange={e => setDiscard({ ...discard, typed: e.target.value })} /></label>
    </Dialog>}
    {stepUpNode}
    {/* The download opened other workspaces, so this one is opened again after it. */}
    {/* serial: the session holds one open workspace, and the download has it until it ends. */}
    {everything && session && <DownloadAll session={session} user={user} workspaces={workspaces} folders={folderList} busy={serial} saveAs={saveAs} onClose={moved => { setEverything(false); if (moved) void run(() => open(session)); }} />}
    {confirmNode}
  </section>;
}
