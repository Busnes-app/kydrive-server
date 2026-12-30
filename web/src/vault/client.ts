import { HttpError, ORG_PAUSE, orgStopped, record, response } from '../pages/drive/client';
import { knownVault, placeName } from './known';
import { ClockWrong, clockError, fromBase64, heardDate, jsonHeader, loadBridge, toBase64 } from './bridge';
import type { Bridge, Transport } from './bridge';
import { secureFetch } from '../api';
import type { EarlierWrap, Wrap } from './keyring';
import { histories } from './history';
import type { Histories, History } from './history';
import { fitName, freeName } from '../pages/drive/upload';
import { Patience, SeenRecord } from './seen';
import { forget, forgetAll, isMark, mark, store, stored } from './stored';
import type { SeenPin, SeenToken } from './seen';

// The browser's vault client: every vault request is signed by the browser's linked device key
// inside the WebAssembly, every name and byte is sealed or opened there, and every membership
// head is checked against a witness checkpoint the WebAssembly verifies with the witness key
// from /api/vault/config. Nothing here sends a plaintext name or byte, the passphrase, the
// recovery key or key material: the WebAssembly keeps those.

// The rollback trust (rollback protection spec §4.2, §5.1) comes from the page's own server too:
// the restore notice trust, KyIdentity's origin (the record, through KyDrive's relay) and the
// optional seen-heads witness key.
export type VaultConfig = { enabled: boolean; witness_key: string; origin: string; deployment?: string; notice_keys?: string[]; seen_witness_key?: string; identity_origin?: string; people_folders?: boolean; read_only?: boolean };
// read_only is set by the page of an export-only sign-in (ExportOnly): the session checks as always and
// sends nothing that changes the account, its record or a workspace.
// vaultConfigFrom reads GET /api/vault/config: null unless the web vault is on; each rollback trust
// field is kept only when well formed.
export function vaultConfigFrom(v: unknown): VaultConfig | null {
  if (!record(v) || v.enabled !== true || typeof v.witness_key !== 'string' || !v.witness_key || typeof v.origin !== 'string') return null;
  const text = (x: unknown) => typeof x === 'string' && x ? x : undefined;
  const keys = Array.isArray(v.notice_keys) && v.notice_keys.every(k => typeof k === 'string') ? v.notice_keys as string[] : undefined;
  return { enabled: true, witness_key: v.witness_key, origin: v.origin, deployment: text(v.deployment), notice_keys: keys,
    seen_witness_key: text(v.seen_witness_key), identity_origin: text(v.identity_origin), people_folders: v.people_folders === true };
}
// name_error marks an item whose sealed name did not verify; it lists without a usable name.
export type Item = { id: string; kind: 'file' | 'folder'; parent: string; state: string; latest: number; size?: number; name: string; name_error?: boolean };
// openFolders are the folders that show in Files: not in the trash, nor inside a folder that is.
export function openFolders(items: Item[]): Item[] {
  const live = new Map(items.filter(i => i.kind === 'folder' && i.state === 'live').map(f => [f.id, f.parent]));
  const open = (id: string, n: number): boolean => id === '' || n <= live.size && live.has(id) && open(live.get(id)!, n + 1);
  return items.filter(i => live.has(i.id) && open(i.parent, 1));
}
export type Version = { number: number; size: number };
export type Entitled = { user_id: string; name: string; role: string };
// Undecided is somebody whom a restored workspace lists with a role that a later change took away;
// now is their role in the vault, '' if they are not in it.
export type Undecided = Entitled & { now: string };
const RANK = ['', 'reader', 'editor', 'manager'];
export type TreeChange = { Action: 'create' | 'move' | 'trash' | 'restore' | 'purge'; Kind: 'file' | 'folder'; Item: string; Parent?: string; Name?: string; Revision?: number };
type Key = { recipient: string; signing: string };
type Pin = { user: string; fingerprint: string };
type Member = { user: string; fingerprint: string; role: string };
// VaultKind is what the page opens a vault as. A vault of the other kind is refused before anything is
// kept of it, so a folder that people share never opens in a workspace's place.
export type VaultKind = 'workspace' | 'people';
// Checked is a member with the shared safety number for their key and whether this user verified it.
export type Checked = Member & { safety: string; verified: boolean };
// PeopleFolder is a folder that people of one organization share, as the server lists it; name is null
// until it was read and '' when it can't be. managers counts those who can manage it today, and
// key_change says that somebody is gone and nobody can write until a manager made a new key.
export type PeopleFolder = { id: string; name: string | null; sealed: unknown; role: string; members: number; managers: number; key_change: boolean; deleted: boolean };
// FolderMember is a member of the folder's signed list. The server only adds the name ('' when it gives
// none), the address and the state.
export type FolderMember = { user_id: string; name: string; address: string; role: string; state: string };
export const isGone = (m: FolderMember) => m.state === 'left' || m.state === 'gone';
// Candidate is somebody a manager can let in, with the key the page shows beside them. other: this
// browser has seen another key for them, so they are never let in.
export type Candidate = { user: string; name: string; address: string; fingerprint: string; safety: string; other: boolean };
// Invite is somebody chosen for a new folder; those not let in yet are kept in this browser, sealed.
export type Invite = { user: string; name: string; fingerprint: string; role: string };
type Made = { record: VaultRecord; name: unknown };
type Head = { log: string; sequence: number; hash: string };
type Checkpoint = { head: Head; issued_ms: number; restored_ms?: number; signature: string };
type VaultRecord = { vault: string; sequence: number; signer: string; state: { members: Member[] } };
type Receipt = { log: string; link: { sequence: number } };
type State = { generation: number; members: Member[] };
type Manifest = { number: number; generation: number; size: number; digest: string };
type Pins = { vaults: Record<string, Pin>; keys: Record<string, string> };
// FeedFrom is where the device continues a feed it verified (cmd/vault-browser feedFrom).
type FeedFrom = { after: number; lengths: number[] };
// Pending is what the server says about a restore from a backup that is not finished.
type Pending = { feed: boolean; membership: boolean };
type Restart = { signer: string; from: Head; lost: Head; epoch: number; notice?: string };
// noticed is internal/vault FeedRestart.Noticed: a discard restart names no notice, or NoNotice.
const NO_NOTICE = '0'.repeat(64);
const noticed = (r: Restart | undefined) => !!r?.notice && r.notice !== NO_NOTICE;
// Outcome is the rollback device's answer (pkg/vaultclient/vaulttest Result): a code, the feed
// head it shows, and the marks the view shows with it.
type Outcome = { code: string; shown?: Head; reduced?: boolean; not_recorded?: boolean; held?: boolean; ack?: string; restart?: unknown; acknowledge?: Restart; late?: string; late_intent?: string };
type Intent = { id: string; key: string; intent: string; header: string };
type Notice = { restore_id: string; from: Head; lost: Head; epoch: number; checkpoint: Checkpoint; expires_ms: number };
// Assurance is what the view shows with the files (§4.4, §4.5).
// signIn: KyIdentity ended the sign-in KyDrive reads the seen-heads record with (sign_in_again),
// so writes wait until the user signs in again.
// accountCap: the account's lifetime cancellation cap is reached (ACCOUNT_TOO_MANY); the owner's
// way out is the record reset (recordResetURL).
export type Assurance = { notRecorded: boolean; held: boolean; reduced: boolean; fresh?: boolean; warning: string; signIn: boolean; accountCap: boolean };
// RestoreOffer is a restart the device signed for a manager: bound to an operator notice (the
// routine Accept the restored copy), or the discard restart (notice null). It is posted only
// after the manager confirms what it shows.
export type RestoreOffer = { restart: Restart; notice: Notice | null; checkpoint: Checkpoint };

export const CHUNK = 8 << 20; // each chunk is signed whole, so keep it well under the 64 MiB limit
const SLICE = 1 << 20;
const keyName = (user: string) => `kydrive-vault-key:${user}`;
const pinName = (user: string) => `kydrive-vault-pins:${user}`;
// headName holds the newest head this browser verified for one vault; a shorter or forked log is
// refused. One key per vault, so tabs opening different vaults never overwrite each other's.
const headName = (user: string, vault: string) => `kydrive-vault-head:${user}:${vault}`;
// feedName holds the newest feed head this browser confirmed for one vault: a feed (files and
// versions) older than it, or than the witness's, is refused (rollback spec, the feed log).
const feedName = (user: string, vault: string) => `kydrive-vault-feed:${user}:${vault}`;
// reducedName marks a vault whose reduced assurance (§4.5) the user has not yet answered with
// Open. The device saves its feed floor during the very check that reports reduced assurance, so
// the next check, with that floor, no longer reports it: without this mark, Cancel, a reload, a
// crash or leaving the workspace before Open would let the next open show the files unasked.
// 'first' is set before a check of a vault with no floor (so a crash after the device's save
// still asks), 'reduced' once a check reported it; only confirmReduced removes it.
const reducedName = (user: string, vault: string) => `kydrive-vault-reduced:${user}:${vault}`;
// placeWasName keeps a vault that a manager gave up for another (known.ts); nothing in the app reads it.
const placeWasName = (user: string, workspace: string, at: number | '') => `kydrive-vault-workspace-was:${user}:${workspace}:${at}`;
const damaged = () => new Error('This browser\'s saved encryption state is damaged, so nothing it opens can be checked. Do not add files; tell your administrator.');
const localName = (user: string) => `kydrive-vault-local:${user}`;
const pendingName = (user: string) => `kydrive-vault-recovery-pending:${user}`;
// SENT marks a pending recovery key that the server has, and the person has not confirmed yet.
const SENT = 'sent:';
const verifiedName = (user: string) => `kydrive-vault-verified:${user}`;
// Rollback protection state (spec §4.4, §5.2), written by the WebAssembly's device over this
// storage: intents, the cancelled list and its count, acknowledgements and the record pin.
// deviceName is this browser's random device ID in record entries and KyIdentity pins.
const deviceName = (user: string) => `kydrive-vault-device:${user}`;
const counterName = (user: string) => `kydrive-vault-seen-counter:${user}`;
const seenName = (user: string) => `kydrive-vault-seen:${user}`;
// generationName is the account's seen-heads generation floor (KyIdentity #473 §7.5, K3).
const generationName = (user: string) => `kydrive-vault-seen-generation:${user}`;
const ROLLBACK_PREFIXES = ['kydrive-vault-intent:', 'kydrive-vault-cancelled:', 'kydrive-vault-cancelled-recorded:', 'kydrive-vault-refused:', 'kydrive-vault-ack:'];
const UPLOADS = 'kydrive-vault-upload:';
const uploadName = (user: string, vault: string) => `${UPLOADS}${user}:${vault}:`;
const INVITED = 'kydrive-vault-invited:';
const invitedName = (user: string, vault: string) => `${INVITED}${user}:${vault}`;
const PEOPLE = '/api/drive/people-folders';
const lockName = (user: string, vault: string) => `kydrive-vault-write:${user}:${vault}`;
// recordLock serialises the account's seen record across vaults and tabs: one device run reads
// it, then saves and reports its pin, and another vault's run must not save an older pin over it.
const recordLock = (user: string) => `kydrive-vault-seen-lock:${user}`;
// setupLock lets one tab at a time make the account's key and register it (setUpLocked).
const setupLock = (user: string) => `kydrive-vault-setup:${user}`;
// archiveName holds a sealed key replaced while the server held no key for the account (relinkHosted):
// kept, never read by the app, in case it was the only copy.
const archives = (user: string) => `kydrive-vault-archive:${user}:`;
export const archiveName = (user: string, at: number) => archives(user) + at;
// Run is one run of the device: asked collects the requests that may be going when it answers, so
// check can stop them (stop) and wait for them. early asks for several things before it does.
type Run = { asked: Promise<unknown>[]; stop: AbortSignal; early: boolean };
const REMEMBER_MS = 500; // after a check passed: the files are on the screen by then
const FEED_PART = 64; // entries the device verifies before the page takes a turn, some 30 ms
// turn lets the page receive data and answer the user between two parts.
const turn = () => new Promise<void>(done => { const { port1, port2 } = new MessageChannel(); port1.onmessage = () => { port1.close(); done(); }; port2.postMessage(0); });
// countFeed adds entries to the lengths of the epochs' logs: each is its anchor and its entries, and
// a restart is the first entry of the next epoch.
function countFeed(lengths: number[], entries: unknown[]): number[] {
  for (const e of entries) {
    const epoch = record(e) && record(e.restart) ? e.restart.epoch : 0;
    // Nothing of the feed is verified yet: its number must not decide how long this runs.
    if (typeof epoch !== 'number' || !Number.isInteger(epoch) || epoch < 0 || epoch >= MAX_FEED_EPOCHS) throw invalid();
    while (lengths.length <= epoch) lengths.push(1);
    lengths[lengths.length - 1]++;
  }
  return lengths;
}
const pause = (ms: number) => new Promise<void>(r => setTimeout(r, ms));
const b64url = (bytes: Uint8Array) => toBase64(bytes).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
const isMember = (v: unknown): v is Member => record(v) && typeof v.user === 'string' && typeof v.fingerprint === 'string' && typeof v.role === 'string';
const isKey = (v: unknown): v is Key => record(v) && typeof v.recipient === 'string' && typeof v.signing === 'string';
export const isItem = (v: unknown): v is Item => record(v) && typeof v.id === 'string' && (v.kind === 'file' || v.kind === 'folder') && typeof v.parent === 'string' &&
  typeof v.state === 'string' && typeof v.latest === 'number' && (v.size === undefined || typeof v.size === 'number') && typeof v.name === 'string' && (v.name_error === undefined || typeof v.name_error === 'boolean');
const isCheckpoint = (v: unknown): v is Checkpoint => record(v) && record(v.head) && typeof v.head.log === 'string' && typeof v.head.sequence === 'number';
// sameCheckpoint: the same head (or none in both; a hash covers its sequence), from a witness not
// restored in between.
const sameCheckpoint = (a: Checkpoint | null, b: Checkpoint | null) => a?.head.hash === b?.head.hash && (a?.restored_ms ?? 0) === (b?.restored_ms ?? 0);
const invalid = () => new Error('Invalid vault response');
const digest = async (data: string | ArrayBuffer) => toBase64(new Uint8Array(await crypto.subtle.digest('SHA-256', typeof data === 'string' ? new TextEncoder().encode(data) : data)));

// OtherKey: the account has another key by now than this browser. made: this page made or opened one, so
// its link takes no other (giveWay).
export class OtherKey extends Error { constructor(readonly made = true) { super('The enrolled encryption key does not match this browser.'); } }
// KeyHere: a key made in another tab, or before, is saved here under another passphrase than the typed one.
export class KeyHere extends Error { constructor() { super('This browser already has an encryption key. Enter the passphrase you chose for it.'); } }
// Anew is an upload that has to be sealed and sent again: the workspace has another key by now, or the
// server's session with the parts is gone (why is its answer).
class Anew extends Error { constructor(readonly why?: unknown) { super('The encrypted workspace changed while this was prepared. Try again.'); } }
// Raced is a version refused for its place alone: somebody else's change took it.
class Raced extends Error { constructor() { super('This file is not saved yet, because the workspace keeps changing on other devices. Try again.'); } }
// Already ends a repeat before it is signed: the check found an earlier one saved.
class Already extends Error {}

// Sending is a sealed upload and how far it came: its session, the bytes the server has, whether its
// version was ever sent, was sent and is not known to be saved or not (asked), or is saved. sealed goes
// once the server has all of it: what is left needs the manifest only, which is signed for the feed's
// head anew each time it is sent. counted is false while offset is not what the server confirmed.
// note is where this browser remembers a new file's place, and reminded that it does (remind).
type Sending = { id: string; manifest: Manifest; sealed?: Blob; url: string; offset: number; counted: boolean; sent: boolean; asked: boolean; saved: boolean; looked: boolean; intents: Set<string>; note?: string; reminded?: boolean };
// Unplaced is a finished upload whose file is in no folder of its vault and can't go where it belongs
// (finishUploads). gone: the server no longer has it. again: the page closed before the
// file was saved, and this browser no longer has it.
export type Unplaced = { note: string; vault: string; id: string; parent: string; name: string; gone?: boolean; again?: boolean };
// Kept is what a retry of the same upload goes on with (upload). content is a digest of the file as it
// was read first: sealed again, it has to be the same.
export type Kept = { sending?: Sending; content?: string; note?: string };
// FILE_CHANGED: the browser holds a file by reference, so what is there can change or go.
export const FILE_CHANGED = 'The file on this computer was changed, moved or deleted, or can no longer be read, so it was not saved. Choose it again to upload it.';
// CHECKING is shown while an upload that may be saved is checked again, and MAYBE_SAVED once the
// page stops trying by itself.
export const CHECKING = 'This file may already be saved. Checking again…';
export const MAYBE_SAVED = 'This file may already be saved, but the connection was lost before that could be checked. Retry checks first and never saves it twice.';
// AGAIN is shown while a file that is known not to be saved waits to be sent again, and NOT_SAVED once
// the page stops trying by itself. Neither encrypts nor uploads it again.
export const AGAIN = 'This file is not saved yet. Trying again…';
// CROWDED is shown while a server that has too much to do takes nothing more of a file.
export const CROWDED = 'Not safely saved yet: the server is busy. It goes on by itself; keep this page open.';
export const NOT_SAVED = 'The connection was lost while this file was being saved, so it is not saved. Try again.';
// NOT_THERE: the answer said saved, and the checked history does not have it, as when a proxy answers by itself.
const NOT_THERE = 'The server said this was saved, but the workspace does not have it. Try again.';
const CHECK_AGAIN = [2_000, 5_000, 15_000];
// RACES is how often a version or a change is sent before the person is asked, after a random wait of up to RACE_MS
// more each time, so that two devices do not meet again.
const RACES = 8, RACE_MS = 500;
// A page waiting for its turn (inLine) asks again after LINE_MS, growing to LINE_MOST, tells the person after
// LINE_SHOWN and saves without one after LINE_WAIT. One that has it renews it every LINE_RENEW.
const LINE_MS = 200, LINE_MOST = 1_000, LINE_SHOWN = 5_000, LINE_WAIT = 60_000, LINE_RENEW = 5_000, LINE_ANSWER = 10_000;
// PIN_ANSWER is how long a report of the record pin may take, its own waits included, before a newer one is sent.
const PIN_ANSWER = 120_000;
// TAIL is the most of an upload that is sent while the vault is held for its completion: more would
// make everybody else wait for this browser's connection.
const TAIL = 256 << 10;
// FORMAT names the form of the feed this page reads and writes. A server refuses a page without it.
const FORMAT = { 'KyDrive-Vault-Format': '2' };
const LATE = 'A change you were told wasn\'t saved is there after all';
// unanswered tells a request or check that got no answer from one that was refused.
const unanswered = (e: unknown) => e instanceof TypeError || e instanceof NotRecorded || e instanceof Held || e instanceof HttpError && e.status >= 500;

// KeyChange refuses a write to a folder that somebody left until a manager's browser made a new key,
// or an upload that was sealed for the old one.
export const KEY_CHANGE = 'Changes wait until a manager opens this folder.';
export const UNMANAGED = 'Nobody can manage this folder right now, so nothing can be added.';
export class KeyChange extends Error { constructor() { super(KEY_CHANGE); } }
const KEY_PAUSE = 15_000;
const isKeyChange = async (r: Response) => { if (r.status !== 409) return false; const v: unknown = await r.clone().json().catch(() => null); return record(v) && v.code === 'key_change'; };
// Unconfirmed: the server has the change and the witness not yet.
export class Unconfirmed extends Error { constructor() { super('This change is saved but not confirmed yet. Refresh to check it again.'); } }
const NOT_MANAGER = 'You can no longer manage this folder.';
// otherKey: a person whose key this browser knows differently is never let in, not even with a click.
export const otherKey = (name: string) => `This browser has seen another key for ${name}. Someone may be trying to read these files, so ${name} can't be added. Ask them before you go on.`;
export const notChosen = (name: string) => `This is not the key you chose ${name} with for this folder. Someone may be trying to read these files. Compare safety numbers with ${name} first.`;
const CHANGING = 'Other people are changing this folder right now. Try again in a moment.';
export const FOLDER_LIMIT = (max: number) => `You can be in at most ${max} encrypted folders.`;
const RESTORE_READING = 'This folder was restored from a backup. You can read it; changes wait until somebody who manages it has checked who is in it.';
const CHECK_FIRST = 'This folder was restored from a backup. Check first who is in it.';
const LIST_CHANGED = 'The people in this folder have changed. Check the list again.';

// VaultChanged is work begun for one workspace's vault after another one was opened.
export class VaultChanged extends Error { constructor() { super('You switched workspaces, so this was not done. Open the workspace and try again.'); } }

// MEMBERS_CHANGED: the witness knows membership changes the restored server and this browser don't.
const MEMBERS_CHANGED = 'This workspace\'s members changed after the backup this server was restored from, and this browser has not seen all of those changes. Someone who opened the workspace after the last change must open it once more, in the same browser. Then it opens here too.';
// GIVEN_KEYS and GIVEN_BYTES bound one giveKeys request (drive.MaxGivenKeys, vault.MaxReplayBytes).
const GIVEN_KEYS = 64, GIVEN_BYTES = 1_000_000;
// KEY_LOST: a member's key was made after the backup, so the restored server does not hold it.
const KEY_LOST = 'The server does not have the encryption key of someone in this workspace. After a restore from a backup, that person must open Drive once or, if their account is gone, someone who opened this workspace here before. Then it opens here too.';
// NOT_LISTED: the vault's list of members does not hold this account: not yet, or not any more.
const NOT_LISTED = 'This workspace does not open for you. If you should have access, ask a manager of the workspace to open it once.';
// NOT_MADE: the server names another vault for a workspace than the one this page created for it.
const NOT_MADE = 'The server shows another encrypted workspace than the one this browser has just created here. Do not add files; tell your administrator.';
const ELSEWHERE = 'This browser knows this encrypted folder in another workspace. The server may have been changed. Do not add files; tell your administrator.';
// NO_KEY: an export-only sign-in found no encryption key for the account, so it can't open anything.
const NO_KEY = 'Your account has no encryption key on the server, so its encrypted files can\'t be opened here. Write to support.';
const MEMBERS_OLDER = 'This workspace\'s list of members is older than this browser has seen. The server may have been changed. Do not add files; tell your administrator.';
const RESTORE_PENDING = 'This workspace was restored from a backup. It is read-only until a manager of the workspace opens it to finish the restore.';
// RELEASED_FOUNDER: as PinChanged's, for a released workspace, which no confirmation opens.
const RELEASED_FOUNDER = 'This workspace\'s encrypted history does not start from the key this browser saw first. Someone may have replaced it. It is not opened; tell your administrator.';
// RESTORE_CLOSED: a hosted server gives out nothing of a restored vault before that (409).
export const RESTORE_CLOSED = 'This workspace was restored from a backup. It stays closed until a manager of the workspace opens it. Then it opens here too.';
// EXPORT_CLOSED is the same to an export-only sign-in: nobody can open it again while the organization is stopped.
export const EXPORT_CLOSED = 'This folder is closed after a restore. Write to us; your files are still there.';
const ROLLED_BACK_MESSAGE = 'This workspace\'s files are older than this device or the witness has seen. The server may have been restored from a backup or changed. Do not add files; tell your administrator.';

// TOO_MANY: the cancelled list or the record's evidence for this vault is full (rollback spec
// §4.4 caps). The files still show, read-only, so a manager can move them to a new workspace
// (reseed, §5.3); the stored intent, the list and the evidence are kept, as the old vault stays.
// The reseed works once per account: the full vault keeps its 4096 items of the account's 5632
// for the account's lifetime, so every workspace then shares the other 1536, about 768 refused
// writes, and past the account's cap the way out is the record reset (ACCOUNT_TOO_MANY).
export const RESEED_ONCE = 'Moving a workspace\'s files for this reason works only once per account: afterwards all its workspaces share about 768 more cancelled changes.';
export const TOO_MANY = `This workspace has too many cancelled changes, so it is read-only. To keep working, a manager must move its files to a new workspace; this one stays read-only. ${RESEED_ONCE} Keep this browser's data until then.`;
// ACCOUNT_TOO_MANY: the record's evidence is full for the whole account (5632 items for its
// lifetime, §4.4 caps). Held as TOO_MANY, but moving the files to a new workspace does not help:
// the new one's first cancellation is refused too (docs/VAULT-INTEGRATION.md, "Record caps").
export const ACCOUNT_TOO_MANY = 'This account has too many cancelled changes across its encrypted workspaces, so this workspace is read-only. Moving its files to a new workspace won\'t help. Keep this browser\'s data. You can reset your device record to keep working.';
// VAULT_HELD: the account's record holds this vault (a device's cancellation met a cap, or a full
// record, §4.4), so every device shows its files only at the held point, read-only. PAST_HOLD: the
// files changed after that point, so nothing is shown. A reseed or the record reset ends the hold;
// a hold from the vault's cap carries TOO_MANY's once-per-account caveat.
const HOLD_RESEED = 'If it reached its limit of cancelled changes, that works only once per account.';
export const VAULT_HELD = `This workspace is read-only on all your devices, because one of them could not record a cancelled change. To keep working, a manager must move its files to a new workspace. ${HOLD_RESEED}`;
const PAST_HOLD = `This workspace is read-only on all your devices because one of them could not record a cancelled change, and its files have changed since then, so they are not shown. To keep working, a manager must move its files to a new workspace. ${HOLD_RESEED} Tell your administrator.`;
// tooManyVaults: the account's record holds its limit of vaults (MaxSeenVaults, from the
// WebAssembly), so another can't be recorded: none is created, and one past it never opens.
export const tooManyVaults = (max: number) => `This account has reached its limit of ${max} encrypted workspaces.`;
// recordFull: KyIdentity refused an append with 409 seen_heads_full (KyIdentity #473 §8.6). The
// vault is held, not broken: the intent and the cancelled list stay, and once space is freed (a
// device you no longer use is removed, another device moves its pin on, or the 90-day idle unlink)
// the next open records what is held. shown: the record already held the head, so the files show
// read-only; otherwise nothing is shown.
export const recordFull = (scope: string, shown: boolean) => (scope === 'org' || scope === 'instance'
  ? 'Your organisation\'s device records are full. '
  : 'This account\'s device record is full. ') +
  (shown ? 'This workspace is read-only and changes are paused until there is room; nothing is lost. ' : 'This workspace can\'t be checked against your other devices until there is room, so it stays closed; nothing is lost. ') +
  (scope === 'org' || scope === 'instance' ? 'Tell your administrator.' : 'Remove devices you no longer use, or ask your administrator.');
// CANCELLED_DAMAGED: the list is kept as it is; another device, or a reseed, is the way back.
export const CANCELLED_DAMAGED = 'This device\'s record of cancelled changes for this workspace is damaged, so the workspace stays closed here. Open it on another of your devices, or ask a manager to move its files to a new workspace. Keep this browser\'s data and tell your administrator.';
// NO_RECORD_CONFIG: the server's /api/vault/config names no identity_origin (no KySignOn), so
// no device can check a workspace against the account's other devices (rollback spec §4.4).
// It names no product, so it reads the same in every brand build.
export const NO_RECORD_CONFIG = 'Encrypted workspaces can\'t open on this server: single sign-on is not configured (identity_origin is missing from /api/vault/config), so workspaces can\'t be checked against your other devices. Tell your administrator to set up single sign-on (KY_KYSIGNON_ISSUER).';
// NO_RESERVE_CONFIG: the sign-on server's device records name no cancellation reserve
// (reserve_missing), so a change cancelled while an account's record is full could be accepted
// by another device. No workspace opens; the administrator updates the sign-on server.
export const NO_RESERVE_CONFIG = 'Encrypted workspaces can\'t open on this server: its single sign-on server is too old to record cancelled changes when an account\'s device record is full, so workspaces can\'t be checked safely against your other devices. Tell your administrator to update single sign-on.';

// SHOWN are the outcomes that show the head they name: 'ok', and the held ones, read-only.
const SHOWN = new Set(['ok', 'too_many_cancelled', 'account_too_many_cancelled', 'record_full', 'vault_held']);
// Limits are the record's caps and buckets (pkg/vaultclient SeenLimits).
export type Limits = { max_vaults: number; max_vault_evidence: number; max_evidence: number; max_cancelled: number; slot_buckets: number[]; evidence_buckets: number[] };

// The device's refusals, by outcome code (pkg/vaultclient/vaulttest).
const UNRECORDED = 'Can\'t record this workspace for your other devices right now. Try again shortly.';
const REFUSALS: Record<string, string> = {
  forked: 'This workspace\'s files differ from what this device or your other devices saw. The server may have been changed. Do not add files; tell your administrator.',
  cancelled_saved: 'A change this device cancelled was saved anyway. Tell your administrator.',
  past_hold: PAST_HOLD,
  cancelled_damaged: CANCELLED_DAMAGED,
  intent_damaged: 'A change this device stored for this workspace is damaged. The workspace stays closed; tell your administrator.',
  seen_refused: 'Can\'t check this workspace against your other devices. Tell your administrator.',
  seen_behind: 'Your account\'s record of this workspace is older than its witness says. Try again shortly. If this stays, tell your administrator.',
  unrecorded: UNRECORDED,
  reserve_missing: NO_RESERVE_CONFIG,
};
const REFUSED = 'This workspace\'s encrypted history could not be checked. Do not add files; tell your administrator.';
class Held extends Error { constructor() { super('An earlier change to this workspace is not yet recorded for your other devices. Try again shortly.'); } }
const NO_LOCKS = 'This browser can\'t keep two tabs from changing this workspace\'s records at once, so encrypted files don\'t open here. Use a current browser.';
// MEMBERS_MOVED: the membership head moved during a check; the vault is opened again first.
const MEMBERS_MOVED = 'The workspace\'s members changed while it was checked.';
// RESTORE_MOVED: the server said something else about a restore on one page of the feed than on
// another; the check runs again from the first.
const RESTORE_MOVED = 'What the server says about a restore of this workspace changed while it was read. Try again in a moment.';
// BUSY: other devices wrote during every run of a check, so no run ended at the heads it began with.
const BUSY = 'This workspace keeps changing on another device right now. Try again in a moment.';
// UNCHECKED: no check has passed since the last one began, so there is no verified tree to list.
const UNCHECKED = 'This workspace is being checked, or its last check did not finish, so its files can\'t be listed right now. Refresh to try again.';
// MAX_FEED_EPOCHS is internal/vault MaxFeedEpochs: no restart names this epoch or a later one.
const MAX_FEED_EPOCHS = 256;

// together waits for all of work before it passes on a failure, so no request is left going.
async function together<T>(work: Promise<T>[]): Promise<T[]> {
  const done = await Promise.allSettled(work);
  return done.map(d => { if (d.status === 'rejected') throw d.reason; return d.value; });
}

// VaultRefused is a vault the rollback check closed: nothing is shown, and what was goes.
export class VaultRefused extends Error {}
// MembersAhead: the witness knows later member changes than this server and this browser do. For such a
// workspace alone the page asks whether staff released it (ReleasedFiles.tsx).
export class MembersAhead extends VaultRefused {}
// OtherVaultShown: the server gives workspace another vault than the one this browser knows there,
// or none (now is '').
export class OtherVaultShown extends VaultRefused {
  constructor(readonly workspace: string, readonly now: string) { super('This is not the encrypted folder this browser knows in this workspace. Do not add files here; tell your administrator.'); }
}
// NotRecorded is a check that got no answer from the account's record (unrecorded; an older record
// than its witness signed, seen_behind, is a refusal). Like a lost connection it
// says nothing about the files: an earlier check's list may stay on the screen.
export class NotRecorded extends VaultRefused {}
// limitOf is the answer of a server's limit that is behind a failure, if one is: the failure's own, or the one
// that kept a check from its answer (behind). One that lasts longer, as after too many tries of a recovery
// key, says no time to come back and is none, nor is one that a save waited out in vain (spent).
const behind = new WeakMap<Error, Response>(), spent = new WeakSet<Response>();
const by = <E extends Error>(e: E, limit: Response | null): E => { if (limit) behind.set(e, limit); return e; };
const limitOf = (e: unknown): Response | null => {
  if (e instanceof HttpError) return e.status === 429 && e.from?.headers.has('Retry-After') && !spent.has(e.from) ? e.from : null;
  return e instanceof Error ? behind.get(e) ?? null : null;
};
// SeenRefused is the account's record refusing this device (seen_refused): a restore or a reset
// of the record at the identity provider, or a changed server. The user may re-check the device
// (VaultSession.recheck), which reads the record again from its current log.
export class SeenRefused extends VaultRefused {}

// AckRequired is a restart that covers this device's floor: the user chooses before it opens (§5.2).
export class AckRequired extends Error {
  // ack is the restart's hash, which acknowledge passes back: only this restart opens.
  constructor(readonly restart: Restart | undefined, readonly ack: string) {
    const lost = restart ? `, sequences ${restart.from.sequence + 1} to ${restart.lost.sequence}` : '';
    super(`${restart?.signer ?? 'A manager'} accepted the loss of changes made to this workspace${lost} (${noticed(restart) ? 'restored from a backup' : 'no restore was announced'}).`);
  }
}

// FeedRolledBack is a workspace whose files are older than this browser or the witness has seen.
// canAccept: this user manages the vault, so they may accept the restored copy once an operator
// notice announces the restore (restoreOffer, acceptRestart), or discard newer changes.
export class FeedRolledBack extends Error { constructor(message: string, readonly canAccept: boolean) { super(message); } }

// SignInAgain is a vault held closed because its seen-heads record is unreadable until the user
// signs in again (KyDrive's sign_in_again): KyIdentity ended the sign-in's refresh family. It is
// not a refusal of the vault's history; nothing retries until the user signs in again.
export const SIGN_IN_AGAIN = 'Your sign-in ended, so this workspace can\'t be checked against your other devices. Sign in again to open it and make changes.';
export class SignInAgain extends Error { constructor() { super(SIGN_IN_AGAIN); } }

// NO_VAULT stands where a note names its workspace.
const NO_VAULT = '00000000-0000-4000-8000-000000000000';

// DeviceWiped is a hosted browser the server revoked with a wipe: VaultSession forgot everything it
// held for the account (wipeLocal) and refuses every request after it on this page.
// wipedAccounts are the accounts wiped on this page: terminal until the page reloads, whatever
// session, sign-out or remount comes after, so nothing links or signs for them again.
const wipedAccounts = new Set<string>();
export const isWipedAccount = (user: string): boolean => wipedAccounts.has(user);

export const REMOVED = 'This browser was removed from your account, so it cannot open encrypted files.';
export class DeviceWiped extends Error { constructor() { super(REMOVED); } }
// onDeviceWiped tells every page that shows something of the account, whichever request heard of the
// wipe, so that no name stays on the screen. It returns the way to stop.
const wipeHeard = new Set<() => void>();
export function onDeviceWiped(hear: () => void): () => void { wipeHeard.add(hear); return () => { wipeHeard.delete(hear); }; }
const wiped = () => { for (const hear of [...wipeHeard]) hear(); return new DeviceWiped(); };
// removedDevice is a browser that was removed with a wipe, done or still to be confirmed: it is never
// linked again.
export const removedDevice = (e: unknown): boolean => e instanceof DeviceWiped || e instanceof HttpError && e.status === 401
  && (e.message === 'device_wipe_pending' || e.message === 'device_revoked' && e.wipe !== false);

// PinChanged is a key that differs from the one this browser saw first (trust on first use).
export class PinChanged extends Error { constructor(message: string, readonly kind: 'vault' | 'key', readonly id: string, readonly fingerprint = '') { super(message); } }

// founderOf is who signed a history's first record, with the key it names.
const founderOf = (genesis: VaultRecord): Pin => ({ user: genesis.signer, fingerprint: genesis.state.members.find(m => m.user === genesis.signer)?.fingerprint ?? '' });
// refuses is an answer of the device that names something wrong other than this device's clock, and
// refusal the same of an error that ended its run: every one but an answer that did not come, or a
// run to be made again. ended: the record asked to sign in again.
const refuses = (r: { code: string; shown?: Head }, ended = false) =>
  !(SHOWN.has(r.code) && r.shown || ['ok', 'clock'].includes(r.code) || r.code === 'unrecorded' && !ended);
const refusal = (e: unknown) => !(e instanceof ClockWrong || unanswered(e) || e instanceof Error && [MEMBERS_MOVED, RESTORE_MOVED].includes(e.message));

// fingerprint is the server's and the vault log's: hex SHA-256 of the key's JSON.
export async function fingerprint(k: Key): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(JSON.stringify({ recipient: k.recipient, signing: k.signing })));
  return Array.from(new Uint8Array(digest), b => b.toString(16).padStart(2, '0')).join('');
}

export class VaultSession {
  private unlocked = false;
  private active?: { vault: string; kind: VaultKind; checkpoint: Checkpoint; state: State; records: VaultRecord[]; keys: Record<string, Key>; recovery: Record<string, unknown[]>; owner: Pin };
  // restore: what the server still holds back after a restore from a backup (GET .../feed): the
  // feed fence (confirmed or restarted) and the membership mark (an empty replay when unchanged).
  // It is about pendingOf.
  private pending: Pending = { feed: false, membership: false };
  private pendingOf = '';
  private notice = '';
  // fed is the witness checkpoint of the feed that the last passed check used.
  private fed?: Checkpoint;
  // The rollback device's marks for the open vault, and what one check saw: the feed witness
  // checkpoints by log, the request error that failed it, the notice a restore signs with.
  // made is the vault this page created for each workspace, until its first check passed (expectVault).
  // mine are all the vaults it created: the question before the first use of one that is still as it was
  // made (assurance.fresh) has words of its own. The page forgets both when it is locked.
  private made = new Map<string, string>();
  private mine = new Set<string>();
  // place is the workspace the open vault was asked for in; given is the vault ('' for none, until it
  // is made) a manager accepted in place of the known one, per workspace, until its check passed.
  private place: { workspace: string; vault: string; kind: VaultKind } | null = null;
  private given = new Map<string, string>();
  // making are the workspaces a vault is being created for: none is what the server still shows there.
  private making = new Set<string>();
  private assured: Assurance = { notRecorded: false, held: false, reduced: false, warning: '', signIn: false, accountCap: false };
  private checkpoints = new Map<string, Checkpoint | null>();
  // newest is each feed log's witness checkpoint, asked for after this check read the feed (null: the
  // witness has none, as for the epoch after the newest). The device gets it instead of asking
  // again, until it publishes or cancels something (transport).
  private newest = new Map<string, Checkpoint | null>();
  // forwarded is where the witness's log of a feed epoch stood when this page last gave it receipts: only a
  // guess that saves a wait (forwardFeed).
  private forwarded = new Map<string, number>();
  // feedLogs are the logs of the feed last read: every epoch's, and the one after the newest.
  private feedLogs: string[] = [];
  // membersAt is when the last check asked the witness for the members' checkpoint.
  private membersAt = 0;
  private failure: unknown = null;
  // clock: the server refused a request of this check for this device's clock (device_clock). Kept,
  // since the seen-heads record tells the device only that it got no answer.
  private clock: ClockWrong | null = null;
  // remembered is how far the history this browser stored of one vault goes, null also once the feed
  // was read from its start since. remembering is the vault whose history is stored in a moment;
  // tooLarge are those whose history is too large for that, which it stays. mark is what this
  // session stores them with (stored.ts), from its unlock on.
  private remembered: { vault: string; after: number } | null = null;
  private remembering: { vault: string; timer: ReturnType<typeof setTimeout> } | null = null;
  private readonly tooLarge = new Set<string>();
  private mark = '';
  private offered: Notice | null = null;
  // acked: the covering restarts (hashes) the user chose to open in a row of prompts, for one
  // vault; posted: the restart this manager just posted, which opens without asking only if the
  // device names that very restart. holding: the vault whose Web Lock this page holds, so a
  // check or open inside a write does not ask for it again. It trusts that this page makes one
  // session call at a time (EncryptedDrive's serial queue); a second concurrent call would skip it.
  private acked: { vault: string; hashes: string[] } | null = null;
  private posted: { vault: string; restart: string } | null = null;
  private holding = '';
  // verified: the vault whose check passed in the current hold of its Web Lock, with nothing sent
  // since. A write made in that same hold uses that check as its first one (write); releasing the
  // lock, closing the vault or starting another check clears it.
  private verified = '';
  // checked is the vault whose tree the last check confirmed, '' from the moment another begins.
  private checked = '';
  // seenToken: the hash of the KyIdentity access token KyDrive's relay attaches and the account's
  // subject, kept for every check of this page until a 401 (re-read) or sign_in_again (forgotten).
  private readonly seenToken: SeenToken = { tokenSHA256: '', sub: '' };
  // saving: writes and uploads under way; onSaving's listeners hear when it starts and stops, and
  // while it waits long for its turn (inLine), how many others save before it.
  private saving = 0;
  // writing is saving without the uploads that are paused or wait among the page's other work: only what
  // really saves waits out a refusal by itself, holding what it holds.
  private writing = 0;
  private readonly savingListeners = new Set<(saving: boolean, ahead: number) => void>();
  constructor(readonly user: string, private readonly config: VaultConfig, private readonly b: Bridge, private readonly origin = location.origin, private readonly held: Histories = histories) {}

  // keys is the keyring wrap of a hosted account: its recovery identity and the secret that seals
  // this browser's key are wrapped under it, so no passphrase or recovery key is typed.
  private keys?: Wrap;
  // earlier opens what was sealed under the key of the sign-in before, if that was another one.
  private earlier: EarlierWrap | null = null;
  useKeyring(keys: Wrap, earlier: EarlierWrap | null = null) { this.keys = keys; this.earlier = earlier; }

  hasKey(): boolean { return localStorage.getItem(keyName(this.user)) !== null; }
  assurance(): Assurance { return this.assured; }
  // confirmReduced is the user's Open on the reduced-assurance prompt for the open vault: only
  // this ends it, on this device, for that vault.
  confirmReduced() {
    if (!this.active) return;
    this.keepPlace(this.active.vault);
    localStorage.removeItem(reducedName(this.user, this.active.vault));
    this.assured = { ...this.assured, reduced: false };
  }
  isUnlocked(): boolean { return this.unlocked; }
  // role is this account's in the open vault, or in none while another than vault is open.
  role(vault = this.active?.vault): string { return this.active?.vault !== vault ? '' : this.active?.state.members.find(m => m.user === this.user)?.role ?? ''; }

  // stops counts the answers of a stopped org (org_not_active): a paused upload tells by it that
  // its step failed for that reason, also where a check turned the answer into another refusal.
  private stops = 0;
  // busy counts the answers of a KyDrive or KyIdentity that is away or has too much to do, and those
  // that never came, whatever a check made of them: the download of all files (export.ts) waits and goes on after one.
  busy = 0;
  // crowded counts the requests given up after they were refused for their rate, or by a KyIdentity
  // that is not available, for as long as a Patience lasts.
  private crowded = 0;

  // request signs method, path and body with the device key and sends them without cookies. A 429
  // refused it before anything was done: while something is being saved (waits), whatever it is, it is
  // signed and sent again after a wait. What else a person waits for starts over instead (again). The
  // download of all files waits by itself, and says so (export.ts).
  async request(method: string, path: string, body?: unknown, extra: Record<string, string> = {}, stop?: AbortSignal, waits = () => this.writing > 0): Promise<Response> {
    let vain = false;
    const patience = new Patience([429], waits, () => { this.crowded++; vain = true; });
    let r: Response;
    do r = await this.ask(method, path, body, extra, stop); while (await patience.paused(r, stop));
    if (vain) spent.add(r);
    return r;
  }
  private async ask(method: string, path: string, body?: unknown, extra: Record<string, string> = {}, stop?: AbortSignal): Promise<Response> {
    const r = await this.requestOnce(method, path, body, extra, stop).catch(e => { if (e instanceof TypeError) this.busy++; throw e; });
    if (await orgStopped(r)) this.stops++;
    if (r.status === 429 || r.status >= 500) this.busy++;
    return r;
  }
  // stop ends the request unless it has answered 401, which may be a wipe and is always read.
  private async requestOnce(method: string, path: string, body: unknown, extra: Record<string, string>, stop?: AbortSignal): Promise<Response> {
    if (this.isWiped()) throw wiped();
    stop?.throwIfAborted();
    const binary = ArrayBuffer.isView(body);
    const bytes = body === undefined ? new Uint8Array() : binary ? body as Uint8Array : new TextEncoder().encode(JSON.stringify(body));
    const signed = Object.fromEntries(Object.entries(extra).filter(([name]) => ['content-range', 'if-match', 'kydrive-vault-intent'].includes(name.toLowerCase())));
    const headers = this.b.call<Record<string, string>>('sign', { Origin: this.origin, Method: method, Path: path, Body: toBase64(bytes), Headers: signed });
    if (body !== undefined) headers['Content-Type'] = binary ? 'application/octet-stream' : 'application/json';
    const own = stop && new AbortController(), end = () => own?.abort();
    stop?.addEventListener('abort', end);
    const r = await fetch(path, { method, headers: { ...headers, ...FORMAT, ...extra }, body: body === undefined ? undefined : bytes as Uint8Array<ArrayBuffer>, credentials: 'omit', cache: 'no-store', redirect: 'error', ...(method === 'DELETE' && { keepalive: true }), ...(own && { signal: own.signal }) });
    if (r.status === 401) stop?.removeEventListener('abort', end);
    heardDate(r.headers.get('Date'));
    // A hosted browser revoked with a wipe forgets everything it holds before the caller sees the
    // refusal. The keyring restores the key on a later approved link. Self-hosted keeps its key,
    // which may be the only copy, and device_wipe_pending waits for the wipe to be confirmed.
    // Whatever ended this browser's link for good (signed out, removed, a wipe) ends what it stored of
    // the workspaces; a sign-in that only ran out answers otherwise and keeps it.
    if (r.status === 401) {
      const v: unknown = await r.clone().json().catch(() => null);
      if (record(v) && v.error === 'device_clock') {
        // The link and the keys stay. No check counts as passed until the clock is right.
        this.verified = this.checked = '';
        throw this.clock = new ClockWrong();
      }
      if (record(v) && (v.error === 'device_revoked' || v.error === 'device_wipe_pending')) {
        void forgetAll();
        dropUploads(this.user);
        if (this.keys && v.error === 'device_revoked' && v.wipe === true) { this.wipeLocal(); throw wiped(); }
      }
    }
    return r;
  }

  // wipeLocal forgets this account's device key, its envelope, any pending recovery, the pins,
  // the verified marks, the newest membership and feed heads and every archived key (a wipe removes everything this
  // browser holds for the account), and locks the WebAssembly (the open vault and tree).
  isWiped(): boolean { return wipedAccounts.has(this.user); }
  private wipeLocal() {
    wipedAccounts.add(this.user);
    this.lock();
    dropUploads(this.user);
    void this.held.forget(this.user).catch(() => {});
    const exact = [keyName, localName, pendingName, pinName, verifiedName, deviceName, counterName, seenName, generationName].map(name => name(this.user));
    const prefixes = [headName(this.user, ''), feedName(this.user, ''), reducedName(this.user, ''), placeName(this.user, ''), placeWasName(this.user, '', '').replace(/:$/, ''), archives(this.user), ...ROLLBACK_PREFIXES.map(p => `${p}${this.user}:`)];
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const k = localStorage.key(i);
      if (k !== null && (exact.includes(k) || prefixes.some(p => k.startsWith(p)))) localStorage.removeItem(k);
    }
  }
  async api(method: string, path: string, body?: unknown, extra?: Record<string, string>, stop?: AbortSignal): Promise<unknown> { return response(await this.request(method, path, body, extra, stop)); }

  // isLinking: this browser was linked, but no key was opened with that link yet. What the link was for
  // goes on with it: another one would only add a device to the account.
  private linking = false;
  isLinking(): boolean { return this.linking; }

  // link makes this browser a vault device of the signed-in account, unless it isLinking, and
  // reports whether a key is enrolled.
  async link(approve: (request: Record<string, string>) => Promise<unknown>): Promise<'new' | 'existing'> {
    // A wiped account never links again on this page: no approval, no device key in the WebAssembly.
    if (this.isWiped()) throw wiped();
    if (!this.linking) await this.linkDevice(approve);
    return await this.hasEnrolled() ? 'existing' : 'new';
  }
  // linkDevice links it through the PKCE approval (approve posts /api/devices/approve, with step-up).
  private async linkDevice(approve: (request: Record<string, string>) => Promise<unknown>) {
    const verifier = b64url(crypto.getRandomValues(new Uint8Array(32)));
    const challenge = b64url(new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier))));
    const state = crypto.randomUUID(), redirect = this.origin + '/';
    const v = await approve({ redirect, challenge, state, name: 'Web browser', platform: 'vault-browser' });
    if (!record(v) || typeof v.redirect !== 'string' || !v.redirect.startsWith(redirect + '?')) throw new Error('Unexpected server response.');
    const query = new URL(v.redirect).searchParams, code = query.get('code');
    if (!code || query.get('state') !== state) throw new Error('Unexpected server response.');
    const publicKey = this.b.call<string>('device');
    // With its date the server refuses to link a browser whose clock is off (device_clock): none of
    // its requests would count, and each try would add another device to the account.
    const account = await response(await fetch('/api/vault-browser/token', { method: 'POST', headers: { 'KyDrive-Date': String(Date.now()) }, body: new URLSearchParams({ code, verifier, publicKey }), credentials: 'omit', redirect: 'error' }))
      .catch(e => { throw e instanceof HttpError && e.status === 401 && e.message === 'device_clock' ? new ClockWrong() : e; });
    if (this.b.call<string>('link', account) !== this.user) throw new Error('This browser was linked to another account.');
    this.linking = true;
    await this.held.allow(this.user).catch(() => {});
  }

  // setUpLocked runs one step of the account's setup, while no other tab of this browser runs one: they
  // save one key between them. Only requests are made under it: no other lock is taken inside, and
  // it is never asked for inside one.
  private setUpLocked<T>(work: () => Promise<T>): Promise<T> {
    if (!navigator.locks) return Promise.reject(new VaultRefused(NO_LOCKS));
    return navigator.locks.request(setupLock(this.user), { mode: 'exclusive' }, async () => {
      if (this.isWiped()) throw wiped();
      return work();
    });
  }

  // createKey makes the account's key, keeps it sealed under the passphrase in this browser,
  // and registers it with a recovery key, which it returns to show once. A key that another tab saved
  // here meanwhile is opened instead, and one that another browser registered is an OtherKey.
  async createKey(passphrase: string): Promise<string | null> {
    if (passphrase.length < 12) throw new Error('Choose a passphrase of at least 12 characters.');
    return this.setUpLocked(async () => {
      if (this.hasKey()) {
        try { this.openKey(passphrase); } catch { throw new KeyHere(); }
        return this.register();
      }
      if (await this.hasEnrolled()) throw new OtherKey(false);
      return this.makeKey(passphrase);
    });
  }
  // makeKey runs under the setup lock, once nothing is saved here and the server has no key.
  private makeKey(passphrase: string): Promise<string | null> {
    const sealed = this.b.call<string>('createKey', passphrase);
    localStorage.setItem(pendingName(this.user), '1'); // first: a key without it would never get a recovery key
    localStorage.setItem(keyName(this.user), sealed);
    this.enter(sealed);
    return this.register();
  }
  // register finishes the setup of the key this page has open, under the setup lock. Another tab may
  // have done it by now, or have put another key in this one's place.
  private async register(): Promise<string | null> {
    if (localStorage.getItem(keyName(this.user)) !== this.opened) throw new OtherKey();
    return localStorage.getItem(pendingName(this.user)) === null ? null : this.registerRecovery();
  }

  // giveWay lets go of this page's key after e, once per page, and says whether it did: another browser
  // set up the account first, or another tab has put the account's key in its place. A key whose
  // setup never finished is archived, never deleted. The page then opens the key saved here,
  // or links and restores the account's.
  private gaveWay = false;
  async giveWay(e: unknown): Promise<boolean> {
    if (!(e instanceof OtherKey) || this.gaveWay) return false;
    return this.setUpLocked(async () => {
      if (e.made && localStorage.getItem(keyName(this.user)) === this.opened) {
        if (localStorage.getItem(pendingName(this.user)) === null) return false;
        this.archiveDevice();
      }
      this.gaveWay = true;
      if (e.made) this.lock(); // the WebAssembly takes another key only on a new link
      return true;
    });
  }

  // hasEnrolled: the server has a key for this account.
  private async hasEnrolled(): Promise<boolean> {
    const current = await this.request('GET', `/api/vault-keys/${encodeURIComponent(this.user)}`);
    if (current.status === 404) return false;
    await response(current);
    return true;
  }
  // isEnrolled: the server has this browser's key; it throws for another one.
  private async isEnrolled(): Promise<boolean> {
    const current = await this.request('GET', `/api/vault-keys/${encodeURIComponent(this.user)}`);
    if (current.status === 404) return false;
    this.matches(await response(current), this.b.call<Key>('publicKey'));
    return true;
  }

  // registerRecovery sends the account's key and its recovery key in one request, so the server has
  // both or neither; a key that an earlier version enrolled alone gets its recovery key. It keeps the
  // new recovery key and its exact registration, sealed to the account's key, until the server
  // acknowledges it: a reply lost after the commit resumes with the same key on the next unlock (the
  // server takes the same registration again). Without a keyring, which holds it, it stays here until
  // the person confirms that they saved it (recoverySaved), so a reload before that shows it again.
  // null: another device has registered a newer one since, or the server can't take it now and may not
  // have it any more, so there is nothing to confirm yet. Also null with a keyring: it holds the key,
  // so there is nothing to save. It runs under the setup lock (register). rotated: the pending one was
  // just made to carry the keyring's envelope.
  private async registerRecovery(rotated = false): Promise<string | null> {
    const enrolled = await this.isEnrolled();
    const pending = localStorage.getItem(pendingName(this.user)), sent = pending?.startsWith(SENT) ?? false;
    const sealed = sent ? pending!.slice(SENT.length) : pending === '1' ? null : pending;
    const made = this.b.call<{ recovery: string; upload: unknown; sealed: string }>('recoveryCreate', { Sealed: sealed });
    if (typeof made.sealed !== 'string' || !made.sealed) throw invalid();
    if (!sent) localStorage.setItem(pendingName(this.user), made.sealed);
    const upload = this.keys ? { ...(made.upload as object), keyring_envelope: toBase64(await this.keys.seal('recovery', new TextEncoder().encode(made.recovery))) } : made.upload;
    try { await this.api('POST', '/api/vault-recovery', upload); } catch (e) {
      // Refused: the account's key may be another one by now, also if it was this one a moment ago.
      if (e instanceof HttpError && e.status === 409) await this.checkEnrolled(this.b.call<Key>('publicKey'));
      if (!sent || !(e instanceof HttpError)) throw e;
      if (e.status === 429 && enrolled) return !this.keys && await this.serverHasRecovery(made.upload) ? made.recovery : null; // too many reloads
      if (e.status !== 409) throw e;
      this.recoverySaved();
      return null;
    }
    if (this.keys) {
      // A record that the server had before keeps no envelope sent with it again: the server could not
      // tell who made it. So a rotation, which only the account's key signs, brings the envelope.
      try { if (sealed && !rotated && !await this.hasEnvelope()) return await this.rotateRecovery(sealed); } catch (e) {
        if (e instanceof HttpError && e.status === 429) return null; // the next opening goes on
        throw e;
      }
      this.recoverySaved();
      return null;
    }
    try { localStorage.setItem(pendingName(this.user), SENT + made.sealed); } catch { /* storage full: it stays as not sent */ }
    return made.recovery;
  }
  private async hasEnvelope(): Promise<boolean> {
    const has = await this.api('GET', '/api/vault-recovery');
    return record(has) && typeof has.keyring_envelope === 'string';
  }
  // rotateRecovery puts a new recovery key in place of the pending one, kept as that was until the
  // server has it.
  private rotateRecovery(sealed: string): Promise<string | null> {
    const next = this.b.call<{ sealed: string }>('recoveryCreate', { Sealed: sealed, Rotate: true });
    if (typeof next.sealed !== 'string' || !next.sealed) throw invalid();
    localStorage.setItem(pendingName(this.user), SENT + next.sealed);
    return this.registerRecovery(true);
  }
  // serverHasRecovery is true only if the server holds exactly this registration: one that was
  // restored from a backup may have lost it.
  private async serverHasRecovery(upload: unknown): Promise<boolean> {
    const has = await this.api('GET', '/api/vault-recovery').catch(() => null);
    return record(has) && record(upload) && JSON.stringify([has.record, has.copy]) === JSON.stringify([upload.record, upload.copy]);
  }
  // recoverySaved forgets the recovery key here once the person has it.
  recoverySaved() { localStorage.removeItem(pendingName(this.user)); }

  private async checkEnrolled(key: Key) { this.matches(await this.api('GET', `/api/vault-keys/${encodeURIComponent(this.user)}`), key); }
  private matches(enrolled: unknown, key: Key) {
    if (!isKey(enrolled) || enrolled.recipient !== key.recipient || enrolled.signing !== key.signing) throw new OtherKey();
  }

  // unlock opens the sealed key for this page; it returns a recovery key to show when registering one
  // failed earlier or the person has not confirmed it.
  async unlock(passphrase: string): Promise<string | null> {
    this.openKey(passphrase);
    return this.isUnfinished() ? this.finish() : null;
  }
  private openKey(passphrase: string, sealed = localStorage.getItem(keyName(this.user))) {
    if (!sealed) throw new Error('This browser has no encryption key.');
    if (this.b.call<string>('unlock', { Passphrase: passphrase, Sealed: sealed }) !== this.user) throw new Error('This browser key belongs to another account.');
    this.enter(sealed);
  }
  // isUnfinished: the key is open here, but its setup was cut short, or the person has not confirmed
  // the recovery key yet.
  isUnfinished(): boolean { return !this.config.read_only && this.unlocked && localStorage.getItem(pendingName(this.user)) !== null; }
  // finish enrols this browser's key, unless the server has it, and its recovery key, which it returns
  // to show without a keyring (registerRecovery). Asked twice at once, it runs once; tabs take turns.
  private finishing?: Promise<string | null>;
  finish(): Promise<string | null> {
    return this.finishing ??= this.setUpLocked(() => this.register()).finally(() => { this.finishing = undefined; });
  }

  // unlockReading opens the account's key for an export-only sign-in. This browser's link belongs to
  // an earlier sign-in unless the page was reloaded, so it is linked again when the server refuses it,
  // but never once it was removed (removedDevice).
  // The key saved here is tried before the server's copy: it may be the only one.
  // Each step waits out a busy server by itself (again): all of it once more would link another device.
  async unlockReading(approve: (request: Record<string, string>) => Promise<unknown>): Promise<void> {
    if (this.hasKey() && !this.needsPassphrase()) try {
      await this.again(async () => { await this.unlockHosted(); await this.checkEnrolled(this.b.call<Key>('publicKey')); });
      return;
    } catch (e) {
      if (e instanceof HttpError && e.status === 404) throw new VaultRefused(NO_KEY);
      if (removedDevice(e)) throw e instanceof DeviceWiped ? e : new VaultRefused(REMOVED);
      if (e instanceof ClockWrong || e instanceof HttpError && e.status !== 401 && e.status !== 403) throw e;
    }
    this.lock();
    if (await this.again(() => this.link(approve)) === 'new') throw new VaultRefused(NO_KEY);
    const kept = await this.keptHosted();
    if (kept) try { await this.keep('existing', kept); return; } catch (e) {
      if (!(e instanceof OtherKey)) throw e;
      // The key was replaced since. The WebAssembly holds the old one now and takes another only on a new link.
      this.lock();
      if (await this.again(() => this.link(approve)) === 'new') throw new VaultRefused(NO_KEY);
    }
    await this.again(() => this.restoreHosted());
  }

  // restore opens the account's key on a newly linked browser with the recovery key.
  async restore(recovery: string, passphrase: string): Promise<void> {
    await this.restoreFrom(await this.api('GET', '/api/vault-recovery'), recovery, passphrase);
  }

  private async restoreFrom(copy: unknown, recovery: string, passphrase: string): Promise<void> {
    const sealed = await this.restoreSealed(copy, recovery, passphrase);
    localStorage.setItem(keyName(this.user), sealed);
    this.recoverySaved(); // they just used it
    this.enter(sealed);
  }
  // restoreSealed opens the recovery copy, checks the account and the enrolled key, and returns the
  // sealed key without storing anything.
  private async restoreSealed(copy: unknown, recovery: string, passphrase: string): Promise<string> {
    if (passphrase.length < 12) throw new Error('Choose a passphrase of at least 12 characters.');
    const sealed = this.b.call<string>('recoveryRestore', { Recovery: recovery.trim(), Upload: copy, Passphrase: passphrase });
    if (this.b.call<string>('unlock', { Passphrase: passphrase, Sealed: sealed }) !== this.user) throw new Error('The recovery key belongs to another account.');
    // Not this browser's own key: nothing saved here gives way to it (giveWay).
    await this.checkEnrolled(this.b.call<Key>('publicKey')).catch(e => { throw e instanceof OtherKey ? new Error(e.message) : e; });
    return sealed;
  }

  // The hosted key flows. This browser's sealed key still uses the WebAssembly's passphrase seal, but the
  // passphrase is 32 random bytes that only a keyring envelope holds, so the keyring key opens it.
  private async localSecret(): Promise<string> {
    const secret = b64url(crypto.getRandomValues(new Uint8Array(32)));
    localStorage.setItem(localName(this.user), toBase64(await this.wrap().seal('local', new TextEncoder().encode(secret))));
    return secret;
  }
  // unseal opens an envelope of this account with the keyring key, or else with the earlier one.
  private async unseal(purpose: string, envelope: Uint8Array): Promise<{ text: string; earlier: boolean }> {
    const read = (b: Uint8Array) => new TextDecoder().decode(b);
    try { return { text: read(await this.wrap().open(purpose, envelope)), earlier: false }; } catch (e) {
      if (!this.earlier) throw e;
      try { return { text: read(await this.earlier.open(purpose, envelope)), earlier: true }; } catch { throw e; }
    }
  }
  // sealLocal puts the secret of this browser's key under the keyring key, unless another tab replaced it.
  private async sealLocal(secret: string, was: string) {
    const envelope = toBase64(await this.wrap().seal('local', new TextEncoder().encode(secret)));
    if (localStorage.getItem(localName(this.user)) === was) localStorage.setItem(localName(this.user), envelope);
  }

  // isUnderEarlierKey: the account's copy on the server opens only with the earlier key, so another
  // browser could not open it. false: the earlier key has no use any more. It throws when the server can't say.
  async isUnderEarlierKey(): Promise<boolean> {
    if (!this.earlier) return false;
    const copy = await this.api('GET', '/api/vault-recovery').catch(e => { if (e instanceof HttpError && e.status === 404) return null; throw e; });
    const under = record(copy) && typeof copy.keyring_envelope === 'string' && await this.unseal('recovery', fromBase64(copy.keyring_envelope)).then(o => o.earlier, () => false);
    if (!under) this.earlier = null;
    return under;
  }
  // resealRecovery seals the account's recovery identity under the keyring key and puts it in the
  // place of the envelope on the server. Nothing else changes there. The server takes it from this page's sign-in and
  // this linked browser together, after a confirmation (step-up). Its record's hash says which copy it is for.
  async resealRecovery(): Promise<void> {
    const path = '/api/vault-keyring-envelope', copy = await this.api('GET', '/api/vault-recovery');
    const secret = await this.keyringRecovery(copy);
    const head = new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(JSON.stringify((copy as { record: unknown }).record))));
    const body = JSON.stringify({ head: Array.from(head, b => b.toString(16).padStart(2, '0')).join(''), keyring_envelope: toBase64(await this.wrap().seal('recovery', new TextEncoder().encode(secret))) });
    const signed = this.b.call<Record<string, string>>('sign', { Origin: this.origin, Method: 'PUT', Path: path, Body: toBase64(new TextEncoder().encode(body)), Headers: {} });
    await response(await secureFetch(path, { method: 'PUT', headers: { ...signed, ...FORMAT, 'Content-Type': 'application/json' }, body, cache: 'no-store', redirect: 'error' }));
    this.earlier = null;
  }
  private wrap(): Wrap { if (!this.keys) throw new Error('The keyring key is not available.'); return this.keys; }

  // createKeyHosted makes the account's key and registers its recovery identity under the keyring key,
  // or opens the one that another tab saved here, or another browser registered, meanwhile.
  async createKeyHosted(): Promise<void> {
    await this.setUpLocked(async () => {
      if (this.hasKey()) {
        // Opening it again would close what this page has open.
        if (!this.unlocked || localStorage.getItem(keyName(this.user)) !== this.opened) await this.openHosted();
        await this.register();
      } else if (await this.hasEnrolled()) await this.restoreHosted();
      else await this.makeKey(await this.localSecret());
    });
  }

  // A browser set up before the keyring has a passphrase-sealed key and no envelope: it opens once
  // with that passphrase, which the keyring then keeps (adoptPassphrase) so it is asked for no more.
  needsPassphrase(): boolean { return this.hasKey() && localStorage.getItem(localName(this.user)) === null; }
  async adoptPassphrase(passphrase: string): Promise<string | null> {
    this.openKey(passphrase);
    localStorage.setItem(localName(this.user), toBase64(await this.wrap().seal('local', new TextEncoder().encode(passphrase))));
    return this.isUnfinished() ? this.finish() : null;
  }

  // unlockHosted opens this browser's sealed key with the secret its keyring envelope holds.
  async unlockHosted(): Promise<void> {
    await this.openHosted();
    // Another tab may have put another key in its place while it opened (register).
    if (this.isUnfinished() || localStorage.getItem(keyName(this.user)) !== this.opened) await this.finish();
  }
  private async openHosted(): Promise<void> {
    // Read together: another tab may put a new pair in their place (replaceDevice).
    const env = localStorage.getItem(localName(this.user)), sealed = localStorage.getItem(keyName(this.user));
    if (!env) throw new Error('This browser has no encryption key.');
    const secret = await this.unseal('local', fromBase64(env));
    this.openKey(secret.text, sealed);
    if (secret.earlier) await this.sealLocal(secret.text, env);
  }

  // restoreHosted opens the recovery identity from the server's copy with the keyring key alone.
  async restoreHosted(): Promise<void> {
    const copy = await this.api('GET', '/api/vault-recovery');
    await this.restoreStaged(copy, await this.keyringRecovery(copy));
  }

  // restoreStaged restores under a new keyring-held secret, keeping the new sealed key and its
  // envelope in memory until the recovery copy opened, the account and the enrolled key matched;
  // only then does it replace this browser's key, envelope and pending recovery (replaceDevice).
  private async restoreStaged(copy: unknown, recovery: string): Promise<void> {
    const secret = b64url(crypto.getRandomValues(new Uint8Array(32)));
    const envelope = toBase64(await this.wrap().seal('local', new TextEncoder().encode(secret)));
    const sealed = await this.restoreSealed(copy, recovery, secret);
    this.replaceDevice(sealed, envelope);
    this.enter(sealed);
  }

  // replaceDevice stores a new key and envelope and drops the pending recovery, all or none: a
  // failed write (storage full) puts back what was there.
  private replaceDevice(sealed: string, envelope: string) {
    const names = [keyName, localName, pendingName].map(name => name(this.user));
    const old = names.map(name => localStorage.getItem(name));
    try {
      localStorage.setItem(names[1], envelope);
      localStorage.setItem(names[0], sealed);
      localStorage.removeItem(names[2]);
    } catch (e) {
      names.forEach((name, i) => { const v = old[i]; if (v === null) localStorage.removeItem(name); else localStorage.setItem(name, v); });
      throw e;
    }
  }
  private async keyringRecovery(copy: unknown): Promise<string> {
    const env = record(copy) && typeof copy.keyring_envelope === 'string' ? fromBase64(copy.keyring_envelope) : null;
    if (!env) throw new Error('This account\'s recovery key was not saved under your account key, so it cannot be restored here.');
    return (await this.unseal('recovery', env)).text;
  }

  // relinkKept links this browser again after the server forgot it (a restore), and keeps the
  // account's key saved here. A server that lost the key too gets the same one, with a new recovery
  // key, which it returns to show once. Nothing saved here changes before the key opened and is
  // the one the server holds, if it holds one.
  async relinkKept(approve: (request: Record<string, string>) => Promise<unknown>, passphrase: string): Promise<string | null> {
    const sealed = localStorage.getItem(keyName(this.user));
    if (!sealed || this.b.call<string>('unlock', { Passphrase: passphrase, Sealed: sealed }) !== this.user) throw new Error('This browser has no encryption key.');
    this.opened = sealed;
    this.lock();
    const enrolled = await this.link(approve);
    return this.keep(enrolled, this.b.call<string>('keepKey', { Passphrase: passphrase, Sealed: sealed }));
  }
  // keep stores this browser's key, sealed for its new link. register: the server has no recovery key for it.
  private async keep(enrolled: 'new' | 'existing', kept: string, register = enrolled === 'new'): Promise<string | null> {
    if (enrolled === 'existing') await this.checkEnrolled(this.b.call<Key>('publicKey'));
    // The mark first: with full storage, a key saved without it would never reach the server.
    if (register && !localStorage.getItem(pendingName(this.user))) localStorage.setItem(pendingName(this.user), '1');
    localStorage.setItem(keyName(this.user), kept);
    this.enter(kept);
    return this.isUnfinished() ? this.finish() : null;
  }

  // relinkOnce allows one relinkHosted per page, so a server that keeps refusing shows its error.
  private relinked = false;
  relinkOnce(): boolean { if (this.relinked) return false; this.relinked = true; return true; }

  // relinkHosted replaces a linked device the server no longer knows (a rebuilt server, a removed
  // device): it links this browser again, then restores the account key from the keyring-held
  // recovery copy. When the server holds no copy that the keyring opens, the key saved here stays
  // (keptHosted). When it holds no key, it gets that one, or a new one if that does not open. Hosted only. The old local key
  // is never deleted unless the server's copy has been restored: on restore it is replaced only
  // once the recovery copy opened, the account and the enrolled key matched and the new key is
  // stored (restoreStaged); before a new key is made it is archived (archiveDevice), so
  // a key whose only copy is this browser is kept either way.
  async relinkHosted(approve: (request: Record<string, string>) => Promise<unknown>): Promise<void> {
    this.wrap();
    if (!this.linking) this.lock();
    // Refused for the clock before it linked anything, it is allowed once more (relinkOnce).
    const linked = await this.link(approve).catch(e => { if (e instanceof ClockWrong && !this.linking) this.relinked = false; throw e; });
    if (linked === 'new') {
      const kept = await this.keptHosted();
      if (kept) { await this.keep('new', kept); return; }
      this.archiveDevice();
      // The key this browser pinned for its own account is the one being replaced.
      const p = this.pins(); delete p.keys[this.user]; this.savePins(p);
      await this.createKeyHosted();
      return;
    }
    const copy = await this.api('GET', '/api/vault-recovery').catch(e => { if (e instanceof HttpError && e.status === 404) return null; throw e; });
    if (!record(copy) || typeof copy.keyring_envelope !== 'string') {
      // The keyring opens no copy of the account's key, so this browser's own may be the only one.
      const kept = await this.keptHosted();
      if (kept) { await this.keep('existing', kept, copy === null); return; }
    }
    let recovery: string;
    try { recovery = await this.keyringRecovery(copy); } catch (e) {
      // It is sealed under a key KyIdentity no longer has. This browser's own opens and is the same key (keep).
      const kept = await this.keptHosted();
      if (!kept) throw e;
      await this.keep('existing', kept);
      return;
    }
    await this.restoreStaged(copy, recovery);
  }
  // keptHosted is this browser's key sealed again for its new link, or null when it does not open.
  private async keptHosted(): Promise<string | null> {
    const sealed = localStorage.getItem(keyName(this.user)), env = localStorage.getItem(localName(this.user));
    if (!sealed || !env) return null;
    try {
      const secret = await this.unseal('local', fromBase64(env));
      const kept = this.b.call<string>('keepKey', { Passphrase: secret.text, Sealed: sealed });
      if (secret.earlier) await this.sealLocal(secret.text, env);
      return kept;
    } catch { return null; }
  }
  private hasArchive(): boolean { return Object.keys(localStorage).some(k => k.startsWith(archives(this.user))); }
  private forgetDevice() { for (const name of [keyName, localName, pendingName]) localStorage.removeItem(name(this.user)); }
  // archiveDevice moves the sealed key, its envelope and any pending recovery to a timestamped
  // archive entry that nothing in the app reads, then forgets them. A failed write (storage full)
  // throws before anything is removed.
  private archiveDevice() {
    const key = localStorage.getItem(keyName(this.user));
    if (key !== null) {
      const now = Date.now();
      localStorage.setItem(archiveName(this.user, now), JSON.stringify({ archived_at: new Date(now).toISOString(), key, local: localStorage.getItem(localName(this.user)), pending: localStorage.getItem(pendingName(this.user)) }));
    }
    this.forgetDevice();
  }

  // pins fails closed: damaged pins are never read as none.
  private pins(): Pins {
    const raw = localStorage.getItem(pinName(this.user));
    if (raw === null) return { vaults: {}, keys: {} };
    let v: unknown;
    try { v = JSON.parse(raw); } catch { throw damaged(); }
    if (record(v) && record(v.vaults) && record(v.keys)) return v as Pins;
    throw damaged();
  }
  // headPin is the newest head this browser verified for the vault, null before its first open.
  private headPin(vault: string): Head | null {
    const raw = localStorage.getItem(headName(this.user, vault));
    if (raw === null) return null;
    let v: unknown;
    try { v = JSON.parse(raw); } catch { throw damaged(); }
    if (record(v) && typeof v.log === 'string' && typeof v.sequence === 'number' && typeof v.hash === 'string') return v as Head;
    throw damaged();
  }
  private savePins(p: Pins) { localStorage.setItem(pinName(this.user), JSON.stringify(p)); }
  private pinKey(user: string, fp: string) {
    const p = this.pins();
    if (p.keys[user] && p.keys[user] !== fp) throw new PinChanged(`The encryption key of account ${user} is not the one this browser saw before. Someone may be trying to read these files. Continue only if that person told you they reset their key.`, 'key', user, fp);
    p.keys[user] = fp;
    this.savePins(p);
  }
  // verifiedKeys are the keys (user → fingerprint) this browser's user compared out of band.
  private verifiedKeys(): Record<string, string> {
    try {
      const v: unknown = JSON.parse(localStorage.getItem(verifiedName(this.user)) ?? '{}');
      return record(v) && Object.values(v).every(fp => typeof fp === 'string') ? v as Record<string, string> : {};
    } catch { return {}; }
  }

  // members are the open vault's other members, each with ky-primitives' shared v1 safety number
  // (computed in the WebAssembly from both vault key fingerprints) and whether this user verified
  // exactly that key: a member whose key changed reads as not verified.
  members(): Checked[] {
    const own = this.b.call<Pin>('identity').fingerprint, verified = this.verifiedKeys();
    return this.need().state.members.filter(m => m.user !== this.user).map(m => ({ ...m, safety: this.safety(own, m.fingerprint), verified: verified[m.user] === m.fingerprint }));
  }

  // safety is '' for a key the shared encoding refuses (never shown as a number to compare).
  private safety(own: string, theirs: string): string { try { return this.b.call<string>('safetyNumber', { A: own, B: theirs }); } catch { return ''; } }

  // markVerified records that the user compared the safety number for this member's current key.
  markVerified(m: Member) {
    if (!this.need().state.members.some(x => x.user === m.user && x.fingerprint === m.fingerprint)) throw new Error('This person\'s key changed. Compare the safety number shown now.');
    localStorage.setItem(verifiedName(this.user), JSON.stringify({ ...this.verifiedKeys(), [m.user]: m.fingerprint }));
  }

  // acceptKey pins the one key of an account that the user confirmed out of band (PinChanged): any
  // other key is asked about again, also when the next opening fails.
  acceptKey(id: string, fingerprint: string) { const p = this.pins(); p.keys[id] = fingerprint; this.savePins(p); }

  private witnessPath(log: string) { return `/api/vault-witness/${encodeURIComponent(log)}`; }
  // about names the vault a witness request is for: the server passes on only its logs.
  private about(vault: string) { return { 'KyDrive-Vault': vault }; }
  private async checkpoint(vault: string, log: string, stop?: AbortSignal): Promise<Checkpoint> { const v = await this.api('GET', this.witnessPath(log), undefined, this.about(vault), stop); if (!isCheckpoint(v)) throw invalid(); return v; }

  // known is the witness's checkpoint of log, null when it has none.
  private async known(vault: string, log: string, stop?: AbortSignal): Promise<Checkpoint | null> {
    const r = await this.request('GET', this.witnessPath(log), undefined, this.about(vault), stop);
    if (r.status === 404) return null;
    const cp = await response(r);
    if (!isCheckpoint(cp)) throw invalid();
    return cp;
  }

  // forward gives the witness the receipts it has not seen; another member may have sent them.
  private async forward(vault: string, log: string, receipts: Receipt[]) {
    const current = await this.request('GET', this.witnessPath(log), undefined, this.about(vault));
    const seen = current.status === 404 ? 0 : (await response(current) as Checkpoint).head.sequence;
    const needed = receipts.filter(r => r.link.sequence > seen);
    for (let i = 0; i < needed.length; i += 32) {
      const r = await this.request('POST', this.witnessPath(log), needed.slice(i, i + 32), this.about(vault));
      if (r.status === 409) break;
      await response(r);
    }
  }

  private async commit(vault: string, rec: unknown) {
    const receipt = await this.api('POST', `/api/vaults/${vault}/records`, rec);
    if (!record(receipt) || typeof receipt.log !== 'string') throw invalid();
    await this.forward(vault, receipt.log, [receipt as Receipt]);
  }

  // createWorkspaceVault creates a vault this account manages and binds it to the empty workspace.
  // Before anything is created it reads the account's record live: one already holding its limit
  // of vaults refuses, since the new vault could never be recorded or opened.
  async createWorkspaceVault(workspace: string): Promise<string> {
    this.expectKnown(workspace, '');
    // A choice of none is used up by this one attempt: a failed one needs another choice.
    const chosen = this.given.delete(workspace);
    this.making.add(workspace);
    try {
      this.close();
      const rec = this.b.call<VaultRecord>('createVault', { Kind: 'workspace' });
      const owner = this.b.call<Pin>('identity');
      await this.roomForVault(rec.vault, owner, 'workspace');
      await this.commit(rec.vault, rec);
      const p = this.pins();
      p.vaults[rec.vault] = owner;
      this.savePins(p);
      await this.api('PUT', `/api/vaults/${rec.vault}/workspace`, { workspace });
      this.made.set(workspace, rec.vault);
      this.mine.add(rec.vault);
      if (chosen) this.given.set(workspace, rec.vault);
      return rec.vault;
    } finally { this.making.delete(workspace); }
  }

  // expectVault refuses another vault than the one this page has just created for the workspace or
  // this browser knows there, and that one in another workspace. The vault opened next is kept as
  // the workspace's once its files are shown (keepPlace). kind is what the page shows it as; for a
  // folder that people share, workspace is its vault's ID too.
  expectVault(workspace: string, vault: string, kind: VaultKind = 'workspace') {
    for (const [w, v] of this.made) if ((w === workspace) !== (v === vault)) throw new VaultRefused(NOT_MADE);
    this.expectKnown(workspace, vault);
    this.place = { workspace, vault, kind };
  }
  // expectKnown is the part of it that outlives the page; vault is '' for none.
  expectKnown(workspace: string, vault: string) {
    // First what no choice gets past, so that nobody is asked for one.
    const mine = placeName(this.user, '');
    for (let i = 0; vault && i < localStorage.length; i++) {
      const k = localStorage.key(i)!;
      if (k.startsWith(mine) && k !== mine + workspace && localStorage.getItem(k) === vault) throw new VaultRefused(ELSEWHERE);
    }
    const known = knownVault(this.user, workspace);
    if (known === null || known === vault || this.given.get(workspace) === vault || !vault && this.making.has(workspace)) return;
    throw new OtherVaultShown(workspace, vault);
  }
  // giveVault is a manager's confirmed choice of what the server shows now. The known vault stays the
  // workspace's until the other one's files are shown, so nothing else gets past it meanwhile.
  giveVault(workspace: string, vault: string) { this.given.set(workspace, vault); }
  // keepPlace keeps the open vault as its workspace's. Another tab may have kept one since the
  // opening began, so it looks again. One given up goes to an entry of its own first.
  private keepPlace(vault: string) {
    // Another tab was told to forget everything: this page does too, for good. With an archived key it
    // is another tab replacing the key (relinkHosted), and what that one keeps must stay.
    if (!this.hasKey()) { if (this.hasArchive()) this.lock(); else this.wipeLocal(); throw wiped(); }
    if (this.place?.vault !== vault) return;
    const { workspace } = this.place;
    this.expectKnown(workspace, vault);
    const known = knownVault(this.user, workspace);
    if (known !== null && known !== vault) localStorage.setItem(placeWasName(this.user, workspace, Date.now()), known);
    localStorage.setItem(placeName(this.user, workspace), vault);
    this.given.delete(workspace);
  }

  // people is true while the open vault is a folder that people share, as its founder signed.
  people(): boolean { return !!this.active && this.b.call('vaultKind') === 'people'; }

  // peopleFolders lists the folders people share with this account, with the names read so far.
  async peopleFolders(): Promise<PeopleFolder[]> {
    const v = await this.api('GET', PEOPLE);
    if (!record(v) || !Array.isArray(v.folders)) throw invalid();
    return v.folders.map((f: unknown) => {
      if (!record(f) || typeof f.id !== 'string' || typeof f.role !== 'string' || typeof f.members !== 'number' || typeof f.managers !== 'number') throw invalid();
      const read = this.names.get(f.id);
      return { id: f.id, name: read?.sealed === JSON.stringify(f.name) ? read.name : null, sealed: f.name, role: f.role, members: f.members, managers: f.managers, key_change: f.key_change === true, deleted: typeof f.deleted === 'number' && f.deleted > 0 };
    });
  }
  private readonly names = new Map<string, { sealed: string; name: string }>();

  // folderName reads a folder's sealed name without opening it, from the history this browser keeps
  // of it if that is new enough, and '' when there is no name to trust. The witness is asked when
  // the folder opens. told: whoever asks hears of a server's limit (again).
  async folderName(f: PeopleFolder, told = false): Promise<string> {
    const pin = this.headPin(f.id), pinned = this.pins().vaults[f.id];
    const read = (h: History<VaultRecord, Key>) => this.b.call<string>('folderName', { Kind: 'people', Invite: { vault: f.id, owner: pinned ?? founderOf(h.records[0]) },
      Records: h.records, Keys: h.keys, Recovery: h.recovery, Pin: pin, FirstOpen: pin === null, Name: f.sealed });
    let name = '';
    const held = await this.held.get(this.user, f.id).catch(() => null) as History<VaultRecord, Key> | null | undefined;
    try { if (held) name = read(held); } catch { /* it lacks the newest records */ }
    if (!name) try {
      const { records } = await this.readRecords(f.id);
      name = read({ records, ...await this.readKeys(records, held) });
    } catch (e) {
      if (e instanceof DeviceWiped || e instanceof HttpError && e.status === 401 || told && limitOf(e)) throw e;
      // That passes, and says nothing about the name: it is read again with the next list.
      if (unanswered(e) || e instanceof HttpError || e instanceof ClockWrong) return '';
    }
    this.names.set(f.id, { sealed: JSON.stringify(f.sealed), name });
    return name;
  }

  // createPeopleFolder makes a folder that people share and returns its ID. kept is for asking again
  // after a try without an answer: it is sent as it was made, so there is never a second folder.
  async createPeopleFolder(name: string, kept: { made?: Made }): Promise<string> {
    const owner = this.b.call<Pin>('identity');
    const made = kept.made ??= this.b.call<Made>('createPeopleFolder', { Name: name }), vault = made.record.vault;
    try {
      await this.roomForVault(vault, owner, 'people');
      const receipt = await this.api('POST', PEOPLE, made);
      if (!record(receipt) || typeof receipt.log !== 'string') throw invalid();
      await this.forward(vault, receipt.log, [receipt as Receipt]).catch(() => {}); // opening it does that again
    } catch (e) {
      if (!unanswered(e)) kept.made = undefined;
      throw e;
    }
    const p = this.pins();
    p.vaults[vault] = owner;
    this.savePins(p);
    this.mine.add(vault);
    return vault;
  }

  // sure refuses a change of the open folder while nobody has said, after a restore, who is in it.
  private sure() { if (this.unconfirmed()) throw new Error(CHECK_FIRST); }

  // renamePeopleFolder signs a new name for the open folder.
  async renamePeopleFolder(name: string): Promise<void> {
    const { vault } = this.need();
    for (let tries = 0; ; tries++) {
      this.sure();
      const r = await this.request('PUT', `${PEOPLE}/${vault}/name`, this.b.call('renamePeopleFolder', { Name: name }));
      if (await isKeyChange(r)) throw new KeyChange();
      if (r.status !== 409 || tries === 2) { await response(r); return; }
      await this.reopen(vault);
    }
  }

  // leavePeopleFolder ends this account's access at once; true when that deleted the folder.
  async leavePeopleFolder(vault: string): Promise<boolean> {
    const v = await this.api('POST', `${PEOPLE}/${vault}/leave`);
    if (this.active?.vault === vault) this.close();
    localStorage.removeItem(invitedName(this.user, vault));
    await forget(this.user, vault);
    return record(v) && v.deleted === true;
  }
  async deletePeopleFolder(vault: string): Promise<void> { await this.api('DELETE', `${PEOPLE}/${vault}`); if (this.active?.vault === vault) this.close(); }
  async restorePeopleFolder(vault: string): Promise<void> { await this.api('POST', `${PEOPLE}/${vault}/restore`); }

  // folderMembers are the people on the open folder's signed list, with what the server says of each:
  // one it leaves out is listed without a name, and one it adds is not listed.
  async folderMembers(): Promise<FolderMember[]> {
    const { vault } = this.need(), v = await this.api('GET', `${PEOPLE}/${vault}/members`);
    if (!record(v) || !Array.isArray(v.members) || !v.members.every(m => record(m) && ['user_id', 'name', 'address', 'role', 'state'].every(k => typeof m[k] === 'string'))) throw invalid();
    const said = v.members as FolderMember[];
    return this.need(vault).state.members.map(({ user, role }) => {
      const { name = '', address = '', state = 'active' } = said.find(m => m.user_id === user) ?? {};
      return { user_id: user, name, address, role, state };
    });
  }

  // candidates adds to each person with a key what a manager compares before the click.
  async candidates(people: { id: string; name: string; address?: string }[]): Promise<Candidate[]> {
    const own = this.b.call<Pin>('identity').fingerprint, seen = this.pins().keys;
    const found = await together(people.map(async p => {
      const key = await this.enrolled(p.id);
      return key && { user: p.id, name: p.name, address: p.address ?? '', fingerprint: key.fp, safety: this.safety(own, key.fp), other: (seen[p.id] ?? key.fp) !== key.fp };
    }));
    return found.filter(c => c !== null);
  }
  private async enrolled(user: string): Promise<{ key: Key; fp: string } | null> {
    const r = await this.request('GET', `/api/vault-keys/${encodeURIComponent(user)}`);
    if (r.status === 404) return null;
    const key = await response(r);
    if (!isKey(key)) throw invalid();
    return { key, fp: await fingerprint(key) };
  }

  // letIn signs in the person the manager clicked on, for exactly the key shown beside them, and
  // nobody for whom this browser has seen another key. Between several, settled is false: openAgain once.
  async letIn(who: Invite, settled = true): Promise<void> {
    const changed = () => new Error(`The key of ${who.name} is not the one you saw. Check the key number and try again.`);
    await this.changePeople(async members => {
      this.sure();
      const already = members.find(m => m.user === who.user), chosen = this.invited().find(i => i.user === who.user);
      if (!already && chosen && chosen.fingerprint !== who.fingerprint) throw new Error(notChosen(who.name));
      if (already) { if (already.fingerprint !== who.fingerprint) throw changed(); return null; }
      const now = await this.enrolled(who.user);
      if (now?.fp !== who.fingerprint) throw changed();
      if ((this.pins().keys[who.user] ?? now.fp) !== now.fp) throw new Error(otherKey(who.name));
      return { Action: 'add', Target: { user: who.user, fingerprint: now.fp }, Key: now.key, Role: who.role, Clicked: who.fingerprint };
    }, settled);
    this.invite(this.invited().filter(i => i.user !== who.user));
  }

  // chooseAgain takes the key shown now for somebody who was chosen for this folder with another one. The
  // role chosen beside the old key does not come along.
  chooseAgain(who: Candidate): void {
    this.invite(this.invited().map(i => i.user === who.user ? { ...i, fingerprint: who.fingerprint, role: 'editor' } : i));
  }

  // setFolderRole changes what a member may do; shown is the member with the key the manager saw.
  async setFolderRole(shown: Member, role: string): Promise<void> {
    await this.changePeople(async members => {
      this.sure();
      const now = members.find(m => m.user === shown.user);
      if (!now) throw new Error('This person is no longer in the folder.');
      if (now.role === role) return null;
      if (now.fingerprint !== shown.fingerprint || now.role !== shown.role) throw new Error('This person\'s key or role changed meanwhile. Look again and repeat it if you still want to.');
      return { Action: 'role', Target: { user: now.user, fingerprint: now.fingerprint }, Role: role, Clicked: shown.fingerprint };
    }, true);
  }

  // removePerson takes somebody out: the server stores the new key they don't get with it. It says
  // whether this page did it, and not somebody else before it.
  async removePerson(user: string, settled = true): Promise<boolean> {
    return this.changePeople(async members => {
      const now = members.find(m => m.user === user);
      return now ? { Action: 'remove', Target: { user, fingerprint: now.fingerprint } } : null;
    }, settled);
  }

  // removeGone, run by a manager without a question, takes out everyone who left the folder or whose
  // account was erased, one record each, but never this account. Writing goes on after the last one.
  // It returns exactly whom it took out; takeRemoved tells the page also of those before a failure.
  async removeGone(): Promise<FolderMember[]> {
    if (!this.people() || this.role() !== 'manager') return [];
    const { vault } = this.need(), gone = (await this.folderMembers()).filter(m => isGone(m) && m.user_id !== this.user), out: FolderMember[] = [];
    const taken = (m: FolderMember) => { out.push(m); this.removed.push({ vault, member: m }); };
    try {
      for (const m of gone) if (await this.removePerson(m.user_id, false).catch(e => { if (e instanceof Unconfirmed) taken(m); throw e; })) taken(m);
    } finally { await this.openAgain(vault); }
    return out;
  }
  // removed are those whom removeGone took out of a folder and the page has not named yet.
  private removed: { vault: string; member: FolderMember }[] = [];
  // takeRemoved returns those of the open folder, once.
  takeRemoved(): FolderMember[] {
    const vault = this.active?.vault, mine = this.removed.filter(r => r.vault === vault);
    if (mine.length) this.removed = this.removed.filter(r => r.vault !== vault);
    return mine.map(r => r.member);
  }

  // openAgain opens the folder again after changes of its members, with its files checked.
  async openAgain(vault: string): Promise<void> {
    if (this.active?.vault !== vault) await this.open(vault);
    if (this.checked !== vault) await this.loadTree();
  }

  // changePeople signs one change of the open folder's members, which next makes from the members
  // it holds now, or null when there is nothing left to do. When somebody else's change came first the
  // history is read again and next decides anew; what was signed before is never sent again.
  // It returns once the witness has signed the new list, with the files checked again, and says whether
  // the change is this page's.
  private async changePeople(next: (members: Member[]) => Promise<Record<string, unknown> | null>, settled: boolean): Promise<boolean> {
    const { vault } = this.need();
    const signed = async () => {
      // sent: one without an answer, which may be what the list holds afterwards.
      for (let tries = 0, sent = false; ; tries++) {
        if (!this.people()) throw new VaultRefused(REFUSED);
        if (this.role() !== 'manager') throw new Error(NOT_MANAGER);
        // A restored server takes no change of the members before it knows that it has the newest list,
        // and what is changed is decided from that one.
        if (this.pending.membership) await this.replayUnchanged(await this.fresh());
        const change = await next(this.need(vault).state.members);
        if (!change) return sent;
        let stored = false;
        try { await this.api('POST', `/api/vaults/${vault}/records`, this.b.call('changeMembership', change)); stored = true; } catch (e) {
          if (!unanswered(e) && !(e instanceof HttpError && e.status === 409)) throw e;
          if (tries === 2) throw unanswered(e) ? e : new Error(CHANGING);
          sent ||= unanswered(e);
        }
        // Opening it gives the witness the new record and asks for its signature.
        try { await this.open(vault); } catch (e) { throw stored && unanswered(e) ? new Unconfirmed() : e; }
        if (stored) return true;
      }
    };
    return this.saved(async () => {
      let mine: boolean;
      try { mine = await signed(); } catch (e) {
        // A refused change leaves the page the folder as it is, unless that can't be shown either.
        try { if (settled) await this.openAgain(vault); } catch (at) { if (!unanswered(at)) throw at; }
        throw e;
      }
      if (settled) await this.openAgain(vault);
      return mine;
    });
  }

  // invite keeps who was chosen for a folder and isn't in it yet, sealed; invited reads it. After a
  // sign-out, in any tab, nothing is kept.
  invite(list: Invite[], vault = this.need().vault) {
    const name = invitedName(this.user, vault);
    if (!list.length) { localStorage.removeItem(name); return; }
    if (!isMark(this.mark)) return;
    try { localStorage.setItem(name, this.b.call<string>('localSeal', { Vault: vault, Device: this.deviceId(), Note: JSON.stringify(list) })); } catch { /* no room */ }
  }
  invited(): Invite[] {
    const { vault, state } = this.need(), sealed = localStorage.getItem(invitedName(this.user, vault));
    if (sealed === null) return [];
    try {
      const v: unknown = JSON.parse(this.b.call<string>('localOpen', { Vault: vault, Device: this.deviceId(), Sealed: sealed }));
      return (v as Invite[]).filter(i => typeof i.name === 'string' && !state.members.some(m => m.user === i.user));
    } catch { return []; }
  }

  // limits are the record's caps and buckets (pkg/vaultclient Limits) from the WebAssembly.
  limits(): Limits { return this.b.call<Limits>('seenLimits'); }

  // roomForVault refuses a new vault when the account's record cannot take another (rollback spec
  // §4.2, MaxSeenVaults) or cannot be read; it stores nothing. Two tabs creating at once can both
  // pass, and the device then refuses to open the one past the limit (too_many_vaults).
  private async roomForVault(vault: string, owner: Pin, kind: VaultKind) {
    this.identityOrigin();
    const seen = this.seenRecord();
    const config = { device: this.deviceId(), kind, invite: { vault, owner }, keys: {}, recovery: {}, witness_key: this.config.witness_key,
      seen_witness_key: this.config.seen_witness_key ?? '', deployment: this.config.deployment ?? '', notice_keys: this.config.notice_keys ?? [] };
    this.failure = this.clock = null;
    let u: { code: string; vaults: number; limits: Limits };
    try {
      u = await this.recordLocked(() => this.b.wait('rollbackUsage', { Config: config, Acknowledge: [] }, this.transport(vault, seen)));
    } catch (e) {
      throw this.ended(e);
    }
    this.stopped(refuses(u));
    if (u.code === 'clock') throw clockError(new VaultRefused(REFUSED));
    if (u.code === 'too_many_vaults') throw new VaultRefused((kind === 'people' ? FOLDER_LIMIT : tooManyVaults)(u.limits.max_vaults));
    if (u.code === 'seen_refused') throw new SeenRefused(REFUSALS.seen_refused);
    if (u.code !== 'ok') throw new VaultRefused(REFUSALS[u.code] ?? REFUSED);
  }

  // keep is the vault that is opened again at once: what was verified of its feed is continued.
  close(keep = '') { this.b.call('closeVault', { Keep: keep }); this.active = undefined; this.verified = this.checked = ''; }

  // open verifies the vault's whole signed history from its pinned founder, gets the witness
  // a checkpoint of its head and opens it at that checkpoint.
  // open reads and verifies the vault's history under the vault's Web Lock: it saves the
  // membership floor the device's checks save too, so another tab never lowers it.
  // keep: it is opened again, so its feed need not be read again from the start (close).
  async open(vault: string, keep = false): Promise<State> { this.identityOrigin(); return this.locked(vault, () => this.openHistory(vault, false, keep)); }

  // Records only this browser still holds, because the server was restored from a backup, take the
  // place of the server's shorter history, and the server gets them back (giveBack). retried: the
  // history was read a second time, because another device may have changed it since the first.
  private async openHistory(vault: string, retried = false, keep = false): Promise<State> {
    this.close(keep ? vault : '');
    const kind = this.place?.vault === vault ? this.place.kind : 'workspace';
    // What the last check said of another vault's restore says nothing about this one.
    if (this.pendingOf !== vault) { this.pendingOf = vault; this.pending.feed = false; }
    const read = await this.readRecords(vault), { receipts, head } = read;
    let records = read.records;
    this.pending.membership = read.restored;
    const held = await this.held.get(this.user, vault).catch(() => null) as History<VaultRecord, Key> | null | undefined;
    const lost = held && held.records.length > records.length ? held : null;
    if (lost) records = lost.records;
    const pins = this.pins(), founder = founderOf(records[0]);
    const owner = pins.vaults[vault] ?? founder;
    if (owner.user !== founder.user || owner.fingerprint !== founder.fingerprint) throw new PinChanged('This workspace\'s encrypted history no longer starts from the key this browser saw first. Someone may have replaced it. Do not add files here; tell your administrator.', 'vault', vault);
    const { keys, recovery, chains, lost: keysLost } = lost ? { ...lost, chains: { ...lost.recovery, ...lost.chains }, lost: [] } : await this.readKeys(records, held);
    // Pin: the WebAssembly refuses a history without the head this browser saw last, whatever
    // a restored or dishonest witness signs (docs/superpowers/specs/2026-12-06-vault-witness-rollback.md).
    const pinned = () => { const pin = this.headPin(vault); return { Pin: pin, FirstOpen: pin === null }; };
    // Kind: one served in the place of the other kind is refused before anything is kept of it.
    const input = { Kind: kind, Invite: { vault, owner }, Records: records, Keys: keys, Recovery: recovery, WitnessKey: this.config.witness_key };
    const verified = this.b.call<Head>('verifyHistory', { ...input, ...pinned() });
    if (verified.log !== head.log || !lost && (verified.hash !== head.hash || verified.sequence !== head.sequence)) throw new Error('The vault head does not match its verified history.');
    await this.forward(vault, head.log, receipts);
    const checkpoint = await this.checkpoint(vault, head.log);
    // Members changed since the records were read, or in changes a restore lost: reading again tells.
    if (checkpoint.head.sequence > verified.sequence) {
      if (!retried) return this.openHistory(vault, true);
      throw new MembersAhead(MEMBERS_CHANGED);
    }
    // From here to the save nothing awaits: the pin is read again (another tab may have opened a
    // newer head meanwhile), the WebAssembly refuses a history without it, and the head saved
    // is never below the one stored.
    const state = this.b.call<State>('openVault', { ...input, ...pinned(), Checkpoint: checkpoint });
    if (!record(state) || !Array.isArray(state.members) || !state.members.every(isMember)) throw invalid();
    try { for (const m of state.members) this.pinKey(m.user, m.fingerprint); } catch (e) { this.close(); throw e; }
    const saved = this.pins();
    saved.vaults[vault] = owner;
    this.savePins(saved);
    if ((this.headPin(vault)?.sequence ?? 0) <= verified.sequence) localStorage.setItem(headName(this.user, vault), JSON.stringify(verified));
    this.active = { vault, kind, checkpoint, state, records, keys, recovery, owner };
    if (lost) {
      if (this.config.read_only) return state;
      // A vault whose replay failed is not left open.
      if (await this.giveBack(vault, head).catch(e => { this.close(); throw e; })) {
        this.pending.membership = false;
        await this.giveKeys(vault, Object.keys(keys), keys, chains);
        return state;
      }
      if (!retried) return this.openHistory(vault, true);
      this.close();
      throw new MembersAhead(MEMBERS_OLDER);
    }
    // A key can be replaced, and its chain grow, without a new record.
    const moved = Object.keys(chains).some(user => chains[user].length !== held?.chains?.[user]?.length);
    if (moved || records.length > (held?.records.length ?? 0)) await this.held.put(this.user, vault, { records, keys, recovery, chains }).catch(() => {});
    if (keysLost.length) await this.giveKeys(vault, keysLost, keys, chains);
    return state;
  }

  // readRecords reads the vault's signed records and the server's receipts for them; restored is
  // what the server says of its list of members.
  private async readRecords(vault: string): Promise<{ records: VaultRecord[]; receipts: Receipt[]; head: Head; restored: boolean }> {
    const records: VaultRecord[] = [], receipts: Receipt[] = [];
    for (;;) {
      const page = await this.api('GET', `/api/vaults/${vault}/records${records.length ? `?after=${records.length}` : ''}`)
        .catch(e => { throw e instanceof HttpError && e.status === 404 ? new VaultRefused(NOT_LISTED) : this.config.read_only && e instanceof HttpError && e.status === 409 ? this.closedByRestore() : e; });
      if (!record(page) || !Array.isArray(page.records) || !page.records.length || !Array.isArray(page.receipts) || page.receipts.length !== page.records.length || !record(page.head) || records.length > 4096) throw new Error('Invalid vault history page');
      records.push(...page.records as VaultRecord[]);
      receipts.push(...page.receipts as Receipt[]);
      const head = page.head as Head;
      if (records.length >= head.sequence) return { records, receipts, head, restored: page.restored === true };
    }
  }

  // readKeys reads the public key of everyone the records ever named, with the recovery chains that
  // prove a replaced key. A restored server may have lost either: then they come from held, and lost
  // names whose they are. chains are everybody's from their first record, for giveKeys: a restored
  // server may hold a key from before the one that the records name.
  private async readKeys(records: VaultRecord[], held?: History<VaultRecord, Key> | null): Promise<{ keys: Record<string, Key>; recovery: Record<string, unknown[]>; chains: Record<string, unknown[]>; lost: string[] }> {
    const keys: Record<string, Key> = {}, recovery: Record<string, unknown[]> = {}, chains: Record<string, unknown[]> = {}, lost: string[] = [];
    for (const user of new Set(records.flatMap(r => r.state.members.map(m => m.user)))) {
      const kept = held?.keys[user], pinned = records.flatMap(r => r.state.members.filter(m => m.user === user).map(m => m.fingerprint));
      const r = await this.request('GET', `/api/vault-keys/${encodeURIComponent(user)}`);
      if (r.status === 404 && !kept) throw new VaultRefused(KEY_LOST);
      let k: unknown, chain: unknown[] | undefined, ok = r.status !== 404;
      if (ok) {
        k = await response(r);
        if (!isKey(k)) throw invalid();
        const current = await fingerprint(k);
        // A member whose key was replaced is pinned in older records by an earlier key: their
        // public recovery chain, from the first key the log pins, proves the replacement.
        if (pinned.some(fp => fp !== current)) {
          chain = await this.recoveryChain(user, pinned[0]).catch(e => { if (kept && e instanceof HttpError && e.status === 404) return []; throw e; });
          const proved = await Promise.all(chain.map(c => record(c) && isKey(c.key) ? fingerprint(c.key) : ''));
          ok = !kept || pinned.every(fp => proved.includes(fp));
        }
        if (ok && !this.config.read_only) {
          let all: unknown[] | undefined;
          for (const c of [chain, held?.chains?.[user]]) {
            const first = c?.[0], last = c?.[c.length - 1];
            if (record(first) && first.sequence === 1 && record(last) && isKey(last.key) && await fingerprint(last.key) === current) { all = c; break; }
          }
          all ??= await this.firstRecords(user);
          if (all.length) chains[user] = all;
        }
      }
      if (!ok) {
        k = kept; chain = held!.recovery[user]; lost.push(user);
        const all = held!.chains?.[user] ?? chain;
        if (all) chains[user] = all;
      }
      if (!isKey(k)) throw invalid();
      keys[user] = k;
      if (chain) recovery[user] = chain;
    }
    return { keys, recovery, chains, lost };
  }

  // firstRecords are the public recovery records of user from the first on, for giveKeys. None is no
  // failure, and a chain of more than a page is too long to give.
  private async firstRecords(user: string): Promise<unknown[]> {
    const v = await this.api('GET', `/api/vault-recovery/${encodeURIComponent(user)}/records?after=0`).catch(e => { if (e instanceof DeviceWiped) throw e; return null; });
    return record(v) && Array.isArray(v.records) && v.more !== true ? v.records : [];
  }

  // giveKeys gives a restored server back the public keys it lost, with their chains. It takes only
  // those of accounts that are gone: everybody else's own device enrolls theirs again. The vault opens
  // here either way.
  private async giveKeys(vault: string, users: string[], keys: Record<string, Key>, chains: Record<string, unknown[]>) {
    if (this.config.read_only) return;
    let batch: unknown[] = [], size = 0;
    const send = async () => {
      if (batch.length) await this.api('POST', `/api/vaults/${vault}/keys`, { keys: batch }).catch(e => { if (e instanceof DeviceWiped) throw e; });
      batch = []; size = 0;
    };
    for (const user of users) {
      const one = { user, key: keys[user], ...(chains[user]?.length ? { chain: chains[user] } : {}) }, length = JSON.stringify(one).length;
      if (length > GIVEN_BYTES) continue; // the server takes none so long; the others still count
      if (batch.length === GIVEN_KEYS || size + length > GIVEN_BYTES) await send();
      batch.push(one); size += length;
    }
    await send();
  }

  // giveBack sends a restored server the verified records past its head, in the batches the
  // WebAssembly makes; false when they do not extend the server's log or it refuses them, as a
  // server that was not restored does. The server takes them only up to the witness's head.
  private async giveBack(vault: string, server: Head): Promise<boolean> {
    let batches: unknown[], restored = true;
    try { batches = this.b.call<unknown[]>('replay', server); } catch { return false; }
    for (const batch of batches) {
      const v = await this.api('POST', `/api/vaults/${vault}/replay`, batch).catch(e => { if (e instanceof HttpError && e.status < 500) return null; throw e; });
      if (!record(v)) return false;
      restored = v.restored !== false;
    }
    return !restored;
  }

  // need returns the open vault; given one, it refuses any other, so work begun for one
  // workspace never lands in the vault opened after it.
  // recoveryChain reads a member's public recovery chain from the record holding key, all pages.
  private async recoveryChain(user: string, key: string): Promise<unknown[]> {
    const out: unknown[] = [];
    let query = `key=${encodeURIComponent(key)}`;
    for (let page = 0; page < 64; page++) {
      const v = await this.api('GET', `/api/vault-recovery/${encodeURIComponent(user)}/records?${query}`);
      if (!record(v) || !Array.isArray(v.records)) throw invalid();
      out.push(...v.records);
      if (v.more !== true || !v.records.length) return out;
      const last: unknown = v.records[v.records.length - 1];
      if (!record(last) || typeof last.sequence !== 'number') throw invalid();
      query = `after=${last.sequence}`;
    }
    throw invalid();
  }

  private need(vault?: string) {
    if (!this.active) throw new Error('Open the encrypted workspace first.');
    if (vault !== undefined && this.active.vault !== vault) throw new VaultChanged();
    return this.active;
  }

  // lock forgets the account, its keys and the open vault on this page (sign-out).
  lock() { this.linking = false; this.names.clear(); this.removed = []; this.made.clear(); this.mine.clear(); this.given.clear(); this.place = null; this.mark = ''; this.unlocked = false; this.active = undefined; this.verified = this.checked = ''; this.seenToken.tokenSHA256 = ''; this.seenToken.sub = ''; this.b.call('lock'); }

  // opened is the sealed key this page has open, as it was saved here.
  private opened = '';
  private enter(sealed: string) { this.opened = sealed; this.unlocked = true; this.linking = false; this.mark = mark(); }

  // recall gives the WebAssembly the history this browser stored of the open vault, for the next
  // check to continue. One it can't use is dropped, and that check reads all of the feed.
  private async recall(vault: string) {
    const bytes = await stored(this.user, vault, this.mark);
    if (!bytes || this.active?.vault !== vault) return;
    try {
      this.b.history(vault, this.deviceId(), bytes);
      this.remembered = { vault, after: this.b.call<FeedFrom>('treeKept').after };
    } catch { await forget(this.user, vault); }
  }

  // remember stores the history of the vault whose check just passed, once the page has shown its
  // files, unless the one stored lacks little of it: what it lacks is read and verified at the next
  // opening. After a restore it waits until a manager's browser confirmed the feed: until then every
  // check reads all of it.
  private remember(vault: string) {
    const lacking = () => {
      if (this.checked !== vault || this.pending.feed || this.pending.membership || this.tooLarge.has(vault)) return null;
      const kept = this.b.call<FeedFrom | null>('treeKept'), had = this.remembered?.vault === vault ? this.remembered.after : -Infinity;
      return kept && kept.after - had >= Math.max(64, kept.after / 16) ? kept.after : null;
    };
    if (this.remembering?.vault === vault || lacking() === null) return;
    if (this.remembering) clearTimeout(this.remembering.timer); // another vault's, which is closed by now
    const timer = setTimeout(() => {
      this.remembering = null;
      const after = lacking();
      if (after === null) return; // a check that runs now remembers when it has passed
      let bytes: Uint8Array;
      try { bytes = this.b.history(vault, this.deviceId(), null); } catch { return; }
      if (!bytes.length) { this.tooLarge.add(vault); return; }
      this.remembered = { vault, after };
      void store(this.user, vault, bytes, this.mark);
    }, REMEMBER_MS);
    this.remembering = { vault, timer };
  }

  // isSaving is true while a write or an upload is under way: leaving the page then could lose it
  // (an upload whose item is not yet placed), so EncryptedDrive asks before the page unloads.
  isSaving(): boolean { return this.saving > 0; }
  onSaving(listener: (saving: boolean, ahead: number) => void): () => void { this.savingListeners.add(listener); return () => { this.savingListeners.delete(listener); }; }
  private async saved<T>(work: () => Promise<T>, writes = true): Promise<T> {
    if (this.saving++ === 0) this.tell(0);
    try { return await (writes ? this.writes(work) : work()); } finally { if (--this.saving === 0) { this.tell(0); void this.sendPins(); } }
  }
  private async writes<T>(work: () => Promise<T>): Promise<T> {
    this.writing++;
    try { return await work(); } finally { this.writing--; }
  }
  // again does work that a person waits for, such as opening a workspace or a file. If a server's limit
  // cut it short (limitOf), it waits and does all of it again, as Try again would, for a minute at most:
  // so nothing is locked or in line while it waits, and what a check found is said at once. What it saves
  // waits by itself (request), and once that gave up, so does again. left ends it, for whoever went elsewhere.
  async again<T>(work: () => Promise<T>, left: () => boolean = () => false): Promise<T> {
    for (const patience = new Patience([429]); ;) {
      try { return await work(); } catch (e) {
        const limit = limitOf(e);
        if (!limit || left() || !await patience.paused(limit) || left()) throw e;
      }
    }
  }
  private tell(ahead: number) { for (const l of this.savingListeners) l(this.saving > 0, ahead); }

  // inLine runs a save in this page's turn among everybody who saves in the vault, so that nobody
  // else moves the head between its check and its save. A turn gives no right, and no save depends on
  // it: with an older server, a lost answer or after a long wait it goes ahead without one, and may
  // then meet another's. The turn is asked for before the vault's lock, so waiting holds up no other tab.
  private async inLine<T>(vault: string, work: () => Promise<T>): Promise<T> {
    if (this.holding === vault) return work(); // part of a save that asked already
    const path = `/api/vaults/${vault}/turns/${crypto.randomUUID()}`, since = Date.now();
    // given: it has the turn. placed: the server has it in the line; undefined while nobody can say,
    // as after a lost answer. A server that refused the first request has nothing to give back.
    let given = false, placed: boolean | undefined;
    // ahead is how many save before this page: 0 once it is its turn, or nobody can say. A refused
    // renewal is not repeated: the next one comes soon.
    const ask = async (renewal = false) => {
      try {
        const stop = AbortSignal.timeout(LINE_ANSWER);
        const r = await (renewal ? this.ask('PUT', path, undefined, {}, stop) : this.request('PUT', path, undefined, {}, stop));
        if (!r.ok) { placed ??= false; return 0; }
        const v: unknown = await r.json();
        placed = true;
        given = record(v) && v.yours === true;
        return record(v) && v.yours === false && typeof v.ahead === 'number' ? Math.max(1, v.ahead) : 0;
      } catch { return 0; }
    };
    const back = () => placed === false ? undefined : this.request('DELETE', path, undefined, {}, undefined, () => true).catch(() => {});
    // A page that is closed gives it back too; only after a crash do the others wait until it ends.
    addEventListener('pagehide', back);
    let shown = false, asking: Promise<unknown> | undefined, renew: ReturnType<typeof setInterval> | undefined;
    try {
      for (let ahead = await ask(), wait = LINE_MS; ahead && Date.now() - since < LINE_WAIT; ahead = await ask()) {
        if (Date.now() - since >= LINE_SHOWN) { shown = true; this.tell(ahead); }
        await pause(wait * (0.75 + Math.random() / 4));
        wait = Math.min(wait * 1.5, LINE_MOST);
        this.need(vault); // the person left the workspace: nothing is saved, and others go on
      }
      if (shown) { shown = false; this.tell(0); }
      if (this.isWiped()) throw wiped();
      this.need(vault);
      if (given) renew = setInterval(() => { asking = Promise.all([asking, ask(true)]); }, LINE_RENEW);
      return await work();
    } finally {
      if (shown) this.tell(0);
      clearInterval(renew);
      // Not before every renewal is answered: one that comes later would take the turn again. Nobody waits for it.
      void Promise.resolve(asking).then(back);
      removeEventListener('pagehide', back);
    }
  }

  // fresh asks the witness for its newest checkpoint and has the WebAssembly verify it. A
  // checkpoint of a newer membership head (another manager changed the members) reopens the
  // vault, verifying the new records, and reloads the tree.
  private async fresh(): Promise<Checkpoint> {
    const active = this.need();
    const cp = await this.checkpoint(active.vault, active.checkpoint.head.log);
    if (cp.head.sequence !== active.checkpoint.head.sequence || cp.head.hash !== active.checkpoint.head.hash) {
      await this.open(active.vault);
      await this.loadTree();
      return this.need(active.vault).checkpoint;
    }
    this.renewed(active.vault, cp);
    active.checkpoint = cp;
    return cp;
  }

  // renewed has the WebAssembly verify the witness's newest checkpoint of the members.
  private renewed(vault: string, cp: Checkpoint) {
    try { this.b.call('refreshCheckpoint', cp); } catch (e) { this.uncheck(vault); throw e instanceof ClockWrong ? e : new VaultRefused(REFUSED); }
  }

  // uncheck drops the verified tree: nothing is listed or signed until a check passes.
  // With whole the WebAssembly drops the feed it would continue too, and the next check reads all.
  private uncheck(vault: string, whole = false) {
    this.verified = this.checked = '';
    this.b.call('treeReset', { Vault: vault, Whole: whole });
  }

  // refresh picks up membership and tree changes made elsewhere.
  async refresh() { await this.fresh(); await this.sync(); }

  // renew does the same after a check that did not pass, also one that left no vault open. The
  // caller names the workspace on the screen and its vault: another one that is open gives way to it.
  async renew(workspace: string, vault: string, kind: VaultKind = 'workspace') {
    this.expectVault(workspace, vault, kind);
    return this.active?.vault === vault ? this.refresh() : this.reopen(vault);
  }

  // reconcile, run by a manager, makes the vault's members match the workspace's: it removes
  // whoever is not entitled, changes roles (both rotate the key) and adds entitled people with
  // enrolled keys. Erased accounts come out first, one record each: until then the server takes no
  // other new key, since it would be wrapped for them too.
  // It returns the people still waiting to set up encryption. After a restore the workspace's list is
  // that of the backup: it gives nobody back what a record that the restore lost (replayed) took away.
  // Those are undecided until a manager confirms one (again), or the workspace's list no longer says so.
  async reconcile(again?: Entitled): Promise<{ waiting: Entitled[]; undecided: Undecided[] }> {
    const { vault } = this.need();
    // The founder's signature says what the vault is for, never the server: into a folder that people
    // share, nobody is ever added from a list.
    if (this.b.call('vaultKind') !== 'workspace') throw new VaultRefused('The members of this folder are only changed by hand.');
    if (this.role() !== 'manager') return { waiting: [], undecided: [] };
    const v = await this.api('GET', `/api/vaults/${vault}/workspace-members`);
    if (!record(v) || !Array.isArray(v.members) || !v.members.every(m => record(m) && typeof m.user_id === 'string' && typeof m.role === 'string')) throw invalid();
    // A restored server takes no change of the members before it knows that it has the newest list.
    if (this.pending.membership) await this.replayUnchanged(await this.fresh());
    const entitled = v.members as Entitled[], waiting: Entitled[] = [], undecided: Undecided[] = [];
    const replayed = new Set(Array.isArray(v.replayed) ? v.replayed : []);
    const older = (m: Entitled, role: string) => {
      if (!replayed.size || RANK.indexOf(m.role) <= RANK.indexOf(role) || again?.user_id === m.user_id && again.role === m.role) return false;
      let was = '', changed = 0; // the last record that changed their role
      for (const r of this.need().records) {
        const now = r.state.members.find(x => x.user === m.user_id)?.role ?? '';
        if (now !== was) { was = now; changed = r.sequence; }
      }
      if (!replayed.has(changed)) return false;
      undecided.push({ ...m, now: role });
      return true;
    };
    const change = async (input: Record<string, unknown>) => { await this.commit(vault, this.b.call('changeMembership', input)); await this.open(vault); };
    const keep = new Set(entitled.map(m => m.user_id)), gone = new Set(Array.isArray(v.gone) ? v.gone : []);
    const out = this.need().state.members.filter(m => m.user !== this.user && !keep.has(m.user));
    for (const m of [...out.filter(m => gone.has(m.user)), ...out.filter(m => !gone.has(m.user))]) await change({ Action: 'remove', Target: { user: m.user, fingerprint: m.fingerprint } });
    for (const m of entitled) {
      if (m.user_id === this.user) continue;
      const current = this.need().state.members.find(x => x.user === m.user_id);
      if (current) {
        if (current.role !== m.role && !older(m, current.role)) await change({ Action: 'role', Target: { user: current.user, fingerprint: current.fingerprint }, Role: m.role });
        continue;
      }
      if (older(m, '')) continue;
      const r = await this.request('GET', `/api/vault-keys/${encodeURIComponent(m.user_id)}`);
      if (r.status === 404) { waiting.push(m); continue; }
      const key = await response(r);
      if (!isKey(key)) throw invalid();
      const fp = await fingerprint(key);
      this.pinKey(m.user_id, fp);
      await change({ Action: 'add', Target: { user: m.user_id, fingerprint: fp }, Key: key, Role: m.role });
    }
    return { waiting, undecided };
  }

  // reopen reads the vault and its tree again: after a 409 the server's head may be one the
  // witness has not seen (a restored witness), which open forwards, or a newer generation.
  private async reopen(vault: string) { await this.open(vault, true); await this.loadTree(); }

  // loadTree and sync check the whole feed against every floor (rollback spec §4.3, §4.4): nothing
  // is listed or signed on the tree until the device confirmed and published it.
  // Any member of a folder that people share may first confirm that a restore lost no member change;
  // in a workspace a manager's check does (finishRestore).
  async loadTree() {
    if (this.pending.membership && this.people() && !this.config.read_only) await this.replayUnchanged(await this.fresh());
    await this.sync();
  }
  async sync() { const { vault } = this.need(); await this.locked(vault, () => this.check()); }

  // locked runs work inside the vault's Web Lock, which the browser gives one tab at a time and
  // releases when that tab closes or crashes (§4.4). Without Web Locks nothing opens.
  private async locked<T>(vault: string, work: () => Promise<T>): Promise<T> {
    if (this.holding === vault) return work();
    // Even a read saves floors, and two tabs saving them at once could lower one: no Web Locks,
    // no encrypted files.
    if (!navigator.locks) throw new VaultRefused(NO_LOCKS);
    return navigator.locks.request(lockName(this.user, vault), { mode: 'exclusive' }, async () => {
      const held = this.holding;
      this.holding = vault;
      this.verified = '';
      // A check passed in this hold vouches for nothing once another tab may take the lock.
      try { return await work(); } finally { this.holding = held; this.verified = ''; }
    });
  }

  // recordLocked runs one device run, from reading the seen record to saving and reporting its pin,
  // under the account's record lock. It is taken inside a vault's lock, never the other way round.
  private recordLocked<T>(work: () => Promise<T>): Promise<T> {
    if (!navigator.locks) throw new VaultRefused(NO_LOCKS);
    return navigator.locks.request(recordLock(this.user), { mode: 'exclusive' }, work);
  }

  // deviceId is this browser's random ID in the record's entries and KyIdentity's pins.
  private deviceId(): string {
    let id = localStorage.getItem(deviceName(this.user));
    if (!id) { id = crypto.randomUUID(); localStorage.setItem(deviceName(this.user), id); }
    return id;
  }

  // identityOrigin is KyIdentity's origin from the page's own server. Without it no record can be
  // read, so the vault never opens, even at an equal pin: a configuration error the
  // administrator fixes (KySignOn), not a state the device works around.
  private identityOrigin(): string {
    if (!this.config.identity_origin) throw new VaultRefused(NO_RECORD_CONFIG);
    return this.config.identity_origin;
  }

  // seenRecord is the account's record through KyDrive's relay. The seen-heads witness is optional.
  // While something is being saved it waits out a 429 or 503 itself, so its requests go through ask.
  // Else its limited says that a limit is why it has no answer (again).
  // tells: it may give that witness the receipts it lacks; a page that only asks gets a refusal instead.
  private seenRecord(tells = true): SeenRecord {
    const noted = async (asked: Promise<Response>) => { const r = await asked; if (r.status === 429 && !spent.has(r)) seen.limited = r; return r; };
    const seen: SeenRecord = new SeenRecord(this.b, this.identityOrigin(), (method, path, body, extra) => noted(this.ask(method, path, body, extra)),
      this.config.seen_witness_key ? (method, log, body) => method === 'POST' && !tells ? Promise.resolve(new Response(null, { status: 403 })) : noted(this.request(method, `/api/vault-seen-witness/${encodeURIComponent(log)}`, body)) : null, this.seenToken,
      new Patience(undefined, () => this.writing > 0, () => { this.crowded++; seen.limited = null; }));
    return seen;
  }

  // openReleased checks and opens the older state of a workspace that stays closed after a restore
  // (rollback spec §5.4), for released.ts, which asked the server for the release first. It reads by the
  // ordinary routes and the WebAssembly compares what it gets with all that this browser, its record and
  // the witnesses know. Unlike an open it only asks: no receipt, record entry, pin, kept history or
  // floor is written, and the workspace is not the open one afterwards, so nothing of this page can
  // write to it.
  // wanted throws once the page closed it: it is asked right before the WebAssembly begins.
  openReleased(vault: string, kind: VaultKind, wanted: () => void): Promise<void> {
    this.identityOrigin();
    return this.locked(vault, async () => {
      this.failure = this.clock = null;
      const { records, head } = await this.readRecords(vault);
      const held = await this.held.get(this.user, vault).catch(() => null) as History<VaultRecord, Key> | null | undefined;
      const founder = founderOf(records[0]), owner = this.pins().vaults[vault] ?? founder;
      if (owner.user !== founder.user || owner.fingerprint !== founder.fingerprint) throw new VaultRefused(RELEASED_FOUNDER);
      const { keys, recovery } = await this.readKeys(records, held);
      // The keys of members who came after the served records, too: they may have signed what this browser kept.
      const Config = { device: this.deviceId(), kind, invite: { vault, owner }, keys: { ...held?.keys, ...keys }, recovery: { ...held?.recovery, ...recovery }, witness_key: this.config.witness_key,
        seen_witness_key: this.config.seen_witness_key ?? '', deployment: this.config.deployment ?? '', notice_keys: this.config.notice_keys ?? [] };
      const seen = this.seenRecord(false);
      try {
        await this.recordLocked(() => { wanted(); return this.b.wait('releasedOpen', { Config, Held: held?.records ?? [] }, this.releasedTransport(vault, records, head.log, seen)); });
      } catch (e) {
        const why = this.ended(e);
        if (seen.signInAgain) throw new SignInAgain();
        // Words of the WebAssembly: what it found wrong with this one workspace.
        throw why === e && !(e instanceof ClockWrong) ? new VaultRefused((e as Error).message) : why;
      }
    });
  }

  // releasedTransport answers the device with GET requests only.
  private releasedTransport(vault: string, records: VaultRecord[], log: string, seen: SeenRecord): Transport {
    const kept = <T,>(work: (arg: string) => Promise<T>) => async (arg: string) => {
      try { return JSON.stringify(await work(arg)); } catch (e) { this.failure = e; throw e; }
    };
    const never = async () => { throw new Error('A released workspace is only read.'); };
    let entries: unknown[] = [], next: number | null = 0;
    const part = async () => {
      while (!entries.length && next !== null) ({ entries, next } = await this.feedPage(vault, next));
      await turn();
      const out = entries.slice(0, FEED_PART);
      entries = entries.slice(FEED_PART);
      return out;
    };
    return {
      membership: kept(async () => ({ records, checkpoint: await this.checkpoint(vault, log) })),
      feed: kept(async () => ({ entries: await part(), whole: true })),
      moreFeed: kept(async () => ({ entries: await part() })),
      checkpoint: kept(async arg => { const cp = await this.known(vault, JSON.parse(arg) as string); return cp ? { checkpoint: cp } : {}; }),
      seenHeads: arg => seen.heads(arg),
      seenCheckpoint: arg => seen.checkpoint(arg),
      notice: async () => JSON.stringify({ notice: null }),
      // The feed this browser stored at an earlier open, sealed. It is bytes, not JSON.
      knownFeed: (async () => await stored(this.user, vault, this.mark)) as unknown as Transport[string],
      cancel: never, putSeen: never,
    };
  }

  // released is all else that released.ts may do: ask, and use the WebAssembly's actions for a released
  // workspace.
  readonly released = {
    get: (path: string): Promise<Response> => this.request('GET', path),
    call: <T,>(action: 'releasedList' | 'releasedOpenBegin' | 'releasedClose' | 'openEnd' | 'streamClose', input: unknown = null): T => this.b.call<T>(action, input),
    open: (handle: number, piece: Uint8Array): Uint8Array => this.b.bytes('openWrite', handle, piece),
  };

  // deviceConfig is the device's own configuration (pkg/vaultclient/vaulttest Config); the
  // WebAssembly adds the account and its keys.
  private deviceConfig(vault: string) {
    const a = this.need(vault);
    return { device: this.deviceId(), kind: a.kind, invite: { vault, owner: a.owner }, keys: a.keys, recovery: a.recovery, witness_key: this.config.witness_key,
      seen_witness_key: this.config.seen_witness_key ?? '', deployment: this.config.deployment ?? '', notice_keys: this.config.notice_keys ?? [], ...(this.config.read_only && { read_only: true }) };
  }

  // transport is the device's request layer (cmd/vault-browser jsTransport). A request error is
  // kept, so the check passes it on as it is (a wipe, a device the server no longer knows).
  // The device reads the record, then the members, then the feed. With run.early, the last two are asked
  // for together with the record; check runs the device again, in order, before it believes a
  // refusal of that.
  private transport(vault: string, seen: SeenRecord, run?: Run): Transport {
    const kept = <T,>(work: (arg: string) => Promise<T>) => async (arg: string) => {
      try { return JSON.stringify(await work(arg)); } catch (e) { this.failure = e; throw e; }
    };
    // The record's own answers are never failures, but for a page that KyDrive takes nothing from.
    const noted = <A extends unknown[],>(work: (...arg: A) => Promise<string>) => (...arg: A) => work(...arg).catch(e => { this.failure = e; throw e; });
    let rest: AsyncGenerator<unknown[]> | undefined, first: { members?: ReturnType<VaultSession['membership']>; feed?: ReturnType<VaultSession['feed']> } = {};
    // Asked before the run: during it the device has the kept feed.
    const from = run?.early ? this.b.call<FeedFrom | null>('treeKept') : null;
    const take = <K extends 'members' | 'feed'>(k: K) => { const p = first[k]; first[k] = undefined; return p; };
    return {
      membership: kept(async () => take('members') ?? this.membership(vault)),
      feed: kept(async arg => { const { entries, whole, rest: r } = await (take('feed') ?? this.feed(vault, JSON.parse(arg) as FeedFrom | null, run)); rest = r; return { entries, whole }; }),
      moreFeed: kept(async () => ({ entries: (await rest?.next())?.value ?? [] })),
      checkpoint: kept(async arg => {
        const log = JSON.parse(arg) as string;
        if (!this.newest.has(log)) { // the device asks for each of the feed's logs in turn
          const logs = [log, ...this.feedLogs.filter(l => l !== log && !this.newest.has(l))];
          for (const [i, cp] of (await together(logs.map(l => this.known(vault, l)))).entries()) this.newest.set(logs[i], cp);
        }
        const cp = this.newest.get(log) ?? null;
        this.checkpoints.set(log, cp);
        return cp ? { checkpoint: cp } : {};
      }),
      // No answer keeps the intent (§4.4); only a refused device is passed on.
      cancel: kept(async arg => {
        this.newest.clear();
        try {
          const v = await this.api('POST', `/api/vaults/${vault}/intents/${JSON.parse(arg) as string}/cancel`);
          return record(v) && typeof v.state === 'string' ? { state: v.state } : {};
        } catch (e) { if (e instanceof DeviceWiped || e instanceof ClockWrong || e instanceof HttpError && e.status === 401) throw e; return {}; }
      }),
      seenHeads: noted(arg => {
        if (run?.early && !run.asked.length) {
          first = { members: this.membership(vault, run.stop), feed: this.feed(vault, from, run) };
          run.asked.push(first.members!, first.feed!);
          void Promise.allSettled(run.asked); // a failure is the device's to meet, when it asks
        }
        return seen.heads(arg);
      }),
      seenCheckpoint: noted(arg => seen.checkpoint(arg)),
      putSeen: noted(arg => { this.newest.clear(); return seen.put(arg); }),
      notice: async () => JSON.stringify({ notice: this.offered }),
    };
  }

  // membership asks the witness for the members' newest checkpoint, which must be at the head the
  // open vault was verified at.
  private async membership(vault: string, stop?: AbortSignal) {
    const a = this.need(vault), asked = Date.now();
    const cp = await this.checkpoint(vault, a.checkpoint.head.log, stop);
    if (cp.head.sequence !== a.checkpoint.head.sequence || cp.head.hash !== a.checkpoint.head.hash) throw new Error(MEMBERS_MOVED);
    this.renewed(vault, cp);
    a.checkpoint = cp;
    this.membersAt = asked;
    return { records: a.records, checkpoint: cp };
  }

  // unmoved asks each witness once more, all at once, after the device's run: for the members, for
  // every feed log the device compared (the epoch after the newest included) and for the seen-heads
  // record. A witness's log only grows, so if each still names the head the device was given, the
  // members, the feed, the record and the witnesses all stood as the device compared them, as far
  // as the witnesses' signed answers tell. If not, the check runs again.
  // That is what signed checkpoints less than five minutes old can prove, no more. The server
  // relays them, and nothing ties one to the question: it may give a genuine one again while the
  // witness is further. So a change it holds back shows five minutes later at the latest, and a
  // check never proves that nothing moved at this very moment.
  // A witness restored meanwhile (restored_ms) counts as moved: the device judges that stamp.
  // The WebAssembly verifies the members' and the feed's last checkpoints like the first ones. It
  // has no call for the seen-heads witness's alone, and a 404 is never signed: those two are only
  // compared with what the device was given.
  private async unmoved(vault: string, seen: SeenRecord, shown: Head): Promise<boolean> {
    const given = [...this.checkpoints], before = this.need(vault).checkpoint;
    // Members that moved are found again, and opened, by the next run.
    const members = this.membership(vault).then(m => sameCheckpoint(before, m.checkpoint), e => { if (e instanceof Error && e.message === MEMBERS_MOVED) return false; throw e; });
    const [heads, ...same] = await together<unknown>([together(given.map(([log]) => this.known(vault, log))), seen.unmoved(), members]) as [(Checkpoint | null)[], boolean, boolean];
    if (!same.every(Boolean) || !given.every(([, cp], i) => sameCheckpoint(cp, heads[i]))) return false;
    // The device asked for every epoch in turn, then for the next one, which has none.
    // The device answers one that does not verify the same way (REFUSED).
    try { this.b.call('treeCheckFeed', { Pin: shown, Checkpoints: heads.slice(0, -1), NextUnknown: heads[heads.length - 1] === null }); } catch (e) { throw e instanceof ClockWrong ? e : new VaultRefused(REFUSED); }
    return true;
  }

  // feed reads the vault's feed for the device. With from it reads only what follows the feed the
  // last check verified, that feed's last entry first: the device refuses an answer that does not
  // start with it, and asks for the whole feed. A restore the server reports is read whole too.
  // The whole feed comes in parts: this answers with the first, and rest gives the others.
  // What the first page says about a restore (pending) holds for the whole read: a page that says
  // something else ends it (RESTORE_MOVED), as its pages would be of two states.
  private async feed(vault: string, from?: FeedFrom | null, run?: Run): Promise<{ entries: unknown[]; whole: boolean; rest?: AsyncGenerator<unknown[]> }> {
    if (from) {
      const entries: unknown[] = [];
      for (let after = from.after; ;) {
        const page = await this.feedPage(vault, after, run?.stop);
        if (page.pending.feed || page.pending.membership) return this.restored(vault, page.pending, run);
        this.pending = page.pending;
        entries.push(...page.entries);
        if (page.next === null) break;
        after = page.next;
      }
      const lengths = [...from.lengths];
      if (entries.length) lengths[lengths.length - 1]--; // it counts the last entry verified, which comes first here
      await this.receipts(countFeed(lengths, entries), run?.stop);
      return { entries, whole: false };
    }
    return this.restored(vault, null, run);
  }

  // restored reads the whole feed, of which an answer before may have said that it was restored.
  private async restored(vault: string, said: Pending | null, run?: Run) {
    this.remembered = null;
    const rest = this.wholeFeed(vault, said, run);
    return { entries: (await rest.next()).value ?? [], whole: true, rest };
  }

  // wholeFeed gives the feed from its start in parts small enough that the page goes on receiving
  // while the device verifies one. Of the pages it reads only one ahead, and none that nothing
  // could stop (run). The witness has its receipts before the last page's parts.
  private async *wholeFeed(vault: string, said: Pending | null, run?: Run): AsyncGenerator<unknown[]> {
    const lengths = [1];
    let page = await this.feedPage(vault, 0, run?.stop);
    this.pending = said ?? page.pending;
    for (;;) {
      if (page.pending.feed !== this.pending.feed || page.pending.membership !== this.pending.membership) throw new Error(RESTORE_MOVED);
      const { entries, next } = page, ahead = next !== null && run ? this.feedPage(vault, next, run.stop) : null;
      if (ahead) { run!.asked.push(ahead); ahead.catch(() => {}); } // a failure counts when the device gets there
      countFeed(lengths, entries);
      if (next === null) await this.receipts(lengths, run?.stop);
      for (let at = 0; at < entries.length; at += FEED_PART) {
        yield entries.slice(at, at + FEED_PART);
        if (ahead) await turn();
      }
      if (next === null) return;
      page = await (ahead ?? this.feedPage(vault, next, run?.stop));
    }
  }

  private closedByRestore() { return new VaultRefused(this.config.read_only ? EXPORT_CLOSED : RESTORE_CLOSED); }

  // feedPage reads one page; next is where the following one starts, null after the last.
  private async feedPage(vault: string, after: number, stop?: AbortSignal): Promise<{ entries: unknown[]; next: number | null; pending: Pending }> {
    const page = await this.api('GET', `/api/vaults/${vault}/feed?after=${after}`, undefined, undefined, stop)
      .catch(e => { throw e instanceof HttpError && e.status === 409 ? this.closedByRestore() : e; });
    if (!record(page) || !Array.isArray(page.entries)) throw invalid();
    const pending = { feed: page.restored === true, membership: page.membership_restored === true };
    if (!page.entries.length || page.more !== true) return { entries: page.entries, next: null, pending };
    const next = Number(page.next);
    if (!(next > after)) throw invalid();
    return { entries: page.entries, next, pending };
  }

  // receipts gives the witness the receipts it lacks for every epoch up to the newest restart's,
  // skipped ones included. lengths are the epochs' logs' (countFeed).
  private async receipts(lengths: number[], stop?: AbortSignal): Promise<void> {
    this.newest.clear();
    const { vault } = this.need();
    const logs = [...lengths, 0].map((_, Epoch) => this.b.call<string>('treeFeedLog', { Epoch })), next = logs[lengths.length];
    this.feedLogs = logs;
    await together([
      (async () => { for (const [e, length] of lengths.entries()) await this.forwardFeed(e, logs[e], length, stop); })(),
      // An epoch the feed does not hold but the witness knows is a restart the server hides.
      this.known(vault, next, stop).then(cp => { this.newest.set(next, cp); }),
    ]);
  }

  // check runs the WebAssembly's device (rollback spec §4.3–§5.2): every floor, the cancelled list,
  // reconciliation of every stored intent, publish before display and acknowledgements, over this
  // browser's storage. A witness ahead may be another device's write: the feed is read again, twice
  // at most. A passing run counts only if nothing it compared has moved by its end (unmoved); else
  // the device runs again, four times at most. Run it holding the vault's lock.
  // Until it has passed there is no verified tree, and one that fails leaves none, whatever
  // stopped it: a refusal, a lost connection or a workspace that kept moving. A list an earlier
  // check verified may stay on the screen for the last two (EncryptedDrive fail).
  private async check(): Promise<void> {
    const { vault } = this.need();
    try {
      await this.checkOnce(vault);
      // Set last: a write in this hold that skips its first check relies on everything this one set.
      this.verified = this.checked = vault;
    } catch (e) {
      // Whatever a refused feed was compared with, the next check starts from nothing kept or stored.
      const refused = e instanceof VaultRefused && !(e instanceof NotRecorded) || e instanceof FeedRolledBack || e instanceof AckRequired;
      if (this.active?.vault === vault) this.uncheck(vault, refused);
      if (refused) {
        this.remembered = null;
        await forget(this.user, vault);
      }
      throw e;
    }
    this.remember(vault);
  }

  private async checkOnce(vault: string): Promise<void> {
    // A vault this device holds no feed floor for is a first open: mark it before the device
    // saves one, so the prompt survives a crash between that save and the answer.
    const mark = reducedName(this.user, vault), first = localStorage.getItem(feedName(this.user, vault)) === null;
    if (first && localStorage.getItem(mark) === null) localStorage.setItem(mark, 'first');
    let ordered = false, moved = 0;
    if (this.b.call('treeKept') === null) await this.recall(vault);
    for (let attempt = 0; ; attempt++) {
      this.uncheck(vault);
      this.checkpoints.clear();
      this.failure = this.clock = null;
      const seen = this.seenRecord(), asked: Promise<unknown>[] = [], unused = new AbortController();
      // The device has its answer: what it did not use is stopped, however long it would take. A
      // wipe one of those requests was answered with counts like any other.
      const settled = async () => { unused.abort(); await Promise.allSettled(asked); if (this.isWiped()) throw wiped(); };
      let r: Outcome;
      try {
        r = await this.recordLocked(async () => {
          const r = await this.b.wait<Outcome>('rollbackOpen', { Config: this.deviceConfig(vault), Acknowledge: this.acked?.vault === vault ? this.acked.hashes : [], Whole: ordered }, this.transport(vault, seen, { asked, stop: unused.signal, early: !ordered }));
          if (SHOWN.has(r.code) && r.shown && !this.config.read_only) this.reportPin(seen);
          return r;
        });
      } catch (e) {
        await settled();
        const why = this.ended(e);
        if (why instanceof Error && why.message === MEMBERS_MOVED && attempt < 2) { await this.open(vault); continue; }
        if (why instanceof Error && why.message === RESTORE_MOVED && ++moved <= 4) { attempt--; continue; }
        throw why;
      }
      await settled();
      // This run saved that it is over, so no later one names it again, whatever comes now.
      if (r.late && r.late_intent && !this.told.has(r.late_intent)) { this.told.add(r.late_intent); this.late.set(r.late_intent, { vault, item: r.late }); }
      // Another device's write between two of the early answers can look like a rollback. Only
      // answers asked for in order, with the whole feed, are believed when they refuse or ask to
      // acknowledge a restart, also the last that is behind. An unrecorded vault is one whose record had no answer,
      // whatever the order.
      const refused = r.code === 'behind' ? attempt > 0 : r.code !== 'unrecorded' && !(SHOWN.has(r.code) && r.shown);
      if (refused && !ordered && asked.length) { ordered = true; attempt--; continue; }
      if (r.code === 'behind' && attempt < 2) continue;
      this.stopped(refuses(r, seen.signInAgain));
      if (SHOWN.has(r.code) && r.shown) {
        if (!await this.unmoved(vault, seen, r.shown)) {
          // This run saved its floors, so the next one no longer sees that it opened with none.
          if (r.reduced === true) this.markReduced(vault, r, false);
          this.stopped();
          if (++moved > 4) throw by(new Error(BUSY), seen.limited);
          attempt--;
          continue;
        }
      }
      const posted = this.posted?.vault === vault ? this.posted.restart : '';
      this.posted = null;
      if (r.code === 'ack_required' && r.ack && posted && JSON.stringify(r.acknowledge) === posted) {
        this.acked = { vault, hashes: [...this.acked?.vault === vault ? this.acked.hashes : [], r.ack] };
        continue;
      }
      if (r.code !== 'ack_required') this.acked = null;
      await this.settle(vault, r, seen.full, seen.signInAgain, seen.limited);
      this.markReduced(vault, r, first);
      for (const [w, v] of this.made) if (v === vault) this.made.delete(w);
      return;
    }
  }

  // stopped ends a run of the device that a wipe cut short, whatever it answered, or this device's
  // clock, unless the run found something else wrong (refused): the clock never hides that.
  private stopped(refused = false) {
    if (this.isWiped()) throw wiped();
    if (this.clock && !refused) throw this.clock;
  }
  // ended is why a run threw: the error of the request that ended it, else its own, unless a wipe or
  // the clock comes first.
  private ended(e: unknown): unknown {
    const why = this.failure ?? e;
    this.stopped(refusal(why));
    return why;
  }

  // settle shows what the device answered: files only when it showed a head. A held vault (a
  // cap, a full record, or a sign-in that ended) shows them read-only with its warning, and every
  // write is refused. full is the scope of a 409 seen_heads_full this check met. signIn (the
  // record answered sign_in_again) holds a shown vault, and closes an unrecorded one with
  // SignInAgain instead of a refusal. limit is the refusal for its rate that the record met (limitOf).
  private async settle(vault: string, r: Outcome, full = '', signIn = false, limit: Response | null = null) {
    this.assured = { notRecorded: false, held: false, reduced: false, warning: '', signIn: false, accountCap: false };
    if (SHOWN.has(r.code) && r.shown) {
      const warning = r.code === 'too_many_cancelled' ? TOO_MANY : r.code === 'account_too_many_cancelled' ? ACCOUNT_TOO_MANY : r.code === 'record_full' ? recordFull(full, true) : r.code === 'vault_held' ? VAULT_HELD : '';
      this.assured = { notRecorded: r.not_recorded === true, held: r.held === true || r.code !== 'ok' || signIn, reduced: r.reduced === true, warning, signIn, accountCap: r.code === 'account_too_many_cancelled' };
      const cp = this.checkpoints.get(r.shown.log);
      if (cp) await this.finishRestore(cp);
      return;
    }
    if (r.code === 'ack_required') throw new AckRequired(r.acknowledge, r.ack ?? '');
    if (r.code === 'rolled_back' || r.code === 'behind') throw new FeedRolledBack(ROLLED_BACK_MESSAGE, this.role() === 'manager');
    if (signIn && (r.code === 'unrecorded' || r.code === 'seen_behind')) throw new SignInAgain();
    if (r.code === 'record_full') throw new VaultRefused(recordFull(full, false));
    if (r.code === 'too_many_vaults') throw new VaultRefused((this.people() ? FOLDER_LIMIT : tooManyVaults)(this.limits().max_vaults));
    void vault;
    if (r.code === 'seen_refused') throw new SeenRefused(REFUSALS.seen_refused);
    if (r.code === 'clock') throw clockError(new VaultRefused(REFUSED));
    if (r.code === 'unrecorded') throw by(new NotRecorded(REFUSALS[r.code] ?? REFUSED), limit);
    throw new VaultRefused(REFUSALS[r.code] ?? REFUSED);
  }

  // markReduced keeps reduced assurance until the user opens: a shown head the device called
  // reduced is marked; a first open's own mark goes only when that open shows a head without it
  // (§7.6 case 4); any other mark, from an unanswered prompt or a check that stopped, still asks.
  // fresh only picks the words of the question: this page made the vault, and it is as it was made, with
  // one membership record, this account's, no entry in the feed (a restart is one), and nothing held
  // (any warning holds) or unrecorded.
  private markReduced(vault: string, r: Outcome, first: boolean) {
    const mark = reducedName(this.user, vault);
    if (!(SHOWN.has(r.code) && r.shown)) return;
    if (r.reduced === true) localStorage.setItem(mark, 'reduced');
    else if (first && localStorage.getItem(mark) === 'first') localStorage.removeItem(mark);
    if (localStorage.getItem(mark) === null) return this.keepPlace(vault);
    const fresh = this.mine.has(vault) && r.shown.sequence === 1 && !this.assured.held && !this.assured.notRecorded &&
      this.active?.vault === vault && this.active.records.length === 1;
    this.assured = { ...this.assured, reduced: true, fresh };
  }

  // recordResetURL signs the record reset that keeps this account's key (SeenRecord.resetOp, under
  // the record lock) and returns KyIdentity's reset page with it in the fragment, which no server
  // receives. That page needs the owner's own KyIdentity session and step-up before it submits
  // anything; this page never calls KyIdentity's reset itself, and a KyDrive token cannot.
  async recordResetURL(): Promise<string> {
    const origin = this.identityOrigin();
    const floor = Number(localStorage.getItem(generationName(this.user)) ?? '0') || 0;
    const op = await this.recordLocked(() => this.seenRecord().resetOp(floor));
    return `${origin}/seen-heads-reset#key=${b64url(fromBase64(op.new_key))}&sig=${b64url(fromBase64(op.signature))}`;
  }

  // recheck is the user's re-check after a record refusal (KyIdentity #473 §7.5, K4): this device
  // forgets its record pin only, under the record lock, and keeps its floors, its cancelled lists
  // and its generation floor, so the next open reads the record from its current log and still
  // refuses anything older than this device saw. Open the vault again afterwards.
  async recheck(vault: string): Promise<void> {
    this.verified = ''; // the record pin it forgets is state the last check vouched for
    await this.recordLocked(() => this.b.wait('rollbackRecheck', { Config: this.deviceConfig(vault) }, this.transport(vault, this.seenRecord())));
  }

  // reportPin tells KyIdentity the record pin the device just saved (KyIdentity docs/SEEN-HEADS.md,
  // pins): the pin and its counter are read and the counter saved under the record lock, before
  // it is sent, so it only rises. The report goes on without holding up the check: KyIdentity
  // refuses a counter that does not rise (412), so a late or reordered report never lowers the
  // pin, and a lost one leaves the older pin, which keeps more entries, never fewer. Only the
  // newest is sent, once what is being saved is, and one at a time, though none waits longer than
  // PIN_ANSWER for the one before.
  private pinning = false;
  private nextPin: (() => Promise<void>) | null = null;
  private reportPin(seen: SeenRecord) {
    const raw = localStorage.getItem(seenName(this.user));
    if (!raw) return;
    const counter = Number(localStorage.getItem(counterName(this.user)) ?? '0') + 1;
    localStorage.setItem(counterName(this.user), String(counter));
    const device = this.deviceId(), pin = JSON.parse(raw) as SeenPin;
    this.nextPin = () => seen.reportPin(device, counter, pin);
    void this.sendPins();
  }
  private async sendPins() {
    if (this.pinning || this.saving) return;
    this.pinning = true;
    for (let next; (next = this.nextPin);) {
      this.nextPin = null;
      let late: ReturnType<typeof setTimeout>;
      await Promise.race([next().catch(() => {}), new Promise<void>(done => { late = setTimeout(done, PIN_ANSWER); })]);
      clearTimeout(late!);
    }
    this.pinning = false;
  }

  // acknowledge opens the vault after the user chose to open the restored copy they were shown
  // (§5.2), named by its hash (AckRequired.ack): the choice is stored on this device only, for that
  // restart. Another restart, even one served in its place, asks again.
  async acknowledge(ack: string) {
    const { vault } = this.need();
    this.acked = { vault, hashes: [...this.acked?.vault === vault ? this.acked.hashes : [], ack] };
    await this.sync();
  }

  // write sends one feed write under the vault's lock (§4.4): reconcile every stored intent first
  // (an intent left over holds the write), store this write's intent under its own key (a failed
  // save sends nothing), send it with the intent, then reconcile again, which publishes its head
  // or records its cancellation. A check that passed in this same hold of the lock, with nothing
  // sent since (verified: an upload's check, or the check that published the write before), is
  // that first reconcile: nothing could change this vault's intents or floors in between, so it
  // is not run twice.
  // members gives the members' checkpoint to sign and send with: that check's own if it asked for it
  // in the last 30 seconds, else a new one. The server could give an older one again anyway
  // (unmoved), so this proves no less. Only entry asks for it: a new one can open the vault again, and
  // that check would cancel an intent already stored.
  private async write<T>(vault: string, entry: (members: () => Promise<Checkpoint>) => Promise<Record<string, unknown>>, send: (header: string) => Promise<T>, sent: Set<string>): Promise<T> {
    return this.saved(() => this.locked(vault, async () => {
      if (this.verified !== vault) await this.check();
      this.verified = '';
      if (this.unconfirmed()) throw new Error(RESTORE_READING); // without an intent that would stay cancelled
      const members = async () => Date.now() - this.membersAt < 30_000 ? this.need(vault).checkpoint : this.fresh();
      this.settled();
      const signed = await entry(members);
      this.settled(); // members may have checked again
      const intent = this.b.call<Intent>('intentCreate', { Vault: vault, ...signed });
      localStorage.setItem(intent.key, intent.intent);
      sent.add(intent.id);
      try { return await send(intent.header); } finally { await this.check(); }
    }));
  }

  // settled refuses while the last check left an intent of this browser without an answer.
  // The server takes nothing either from a workspace that waits for its manager after a restore.
  private settled() {
    if (this.notice) throw new Error(this.notice);
    if (!this.assured.held) return;
    const why = this.assured.warning || this.assured.signIn && SIGN_IN_AGAIN;
    throw why ? new Error(why) : new Held();
  }

  // forwardFeed gives the witness the receipts it lacks of one feed epoch, whose log is length long
  // in the feed just read, and keeps the witness's newest checkpoint. The witness answers a POST
  // with the checkpoint a GET would then return: signed, and compared by the device with the feed,
  // this browser's floors and the time in the same way.
  private async forwardFeed(epoch: number, log: string, length: number, stop?: AbortSignal): Promise<void> {
    const { vault } = this.need();
    const receipts = (after: number) => this.api('GET', `/api/vaults/${vault}/feed/receipts?epoch=${epoch}&after=${after}`, undefined, undefined, stop);
    // Most often the witness stands where it last did: what follows that is asked for at the same time.
    const last = this.forwarded.get(log) ?? length, early = last < length ? receipts(last) : undefined;
    early?.catch(() => {}); // counts only if it is used
    let newest: unknown = await this.known(vault, log, stop);
    let after = isCheckpoint(newest) ? newest.head.sequence : 0;
    // Until the receipts run out, however long the feed (a first open after the upgrade forwards
    // all of it); every page must move past the last, so a server cannot keep this looping.
    while (after < length) {
      const v = await (early && after === last ? early : receipts(after));
      if (!record(v) || !Array.isArray(v.receipts) || v.log !== log) throw invalid();
      if (!v.receipts.length) break;
      const next = (v.receipts[v.receipts.length - 1] as Receipt).link?.sequence;
      if (typeof next !== 'number' || !(next > after)) throw invalid();
      const r = await this.request('POST', this.witnessPath(log), v.receipts, this.about(vault), stop);
      if (r.status === 409) return; // the witness holds a different, newer head: the check refuses
      newest = await response(r);
      after = next;
    }
    if (isCheckpoint(newest)) { this.newest.set(log, newest); this.forwarded.set(log, newest.head.sequence); }
  }

  // finishRestore lifts what a restore that lost nothing the witness saw still holds back, once
  // this browser's check passed: the membership mark by an empty replay at the witness's head
  // (refused if members changed since the backup), then the feed fence with the checkpoint that
  // check used. Only a manager may; anyone else sees that the workspace is read-only until one does.
  // (A hosted server does not even give them the feed: feedPage.) A folder that people share is
  // opened for reading by whoever comes first, and for writing by confirmPeople alone.
  private async finishRestore(feedCheckpoint: Checkpoint) {
    this.notice = '';
    this.fed = feedCheckpoint;
    if (!this.pending.feed && !this.pending.membership) return;
    const { vault } = this.need(), people = this.people(), manager = this.role() === 'manager';
    if (this.config.read_only || !manager && !people) { this.notice = RESTORE_PENDING; return; }
    if (this.pending.membership) await this.replayUnchanged(await this.fresh());
    if (this.pending.feed) await this.api('POST', `/api/vaults/${vault}/feed/confirm`, { checkpoint: feedCheckpoint });
    if (!people) this.pending.feed = false;
    else if (this.pending.feed && !manager) this.notice = RESTORE_READING;
  }

  // unconfirmed is the hash of the open folder's signed list of people while the folder is read-only
  // after a restore, '' otherwise. Whoever left after the backup may be in that list again.
  unconfirmed(): string { return this.pending.feed && this.people() ? this.need().checkpoint.head.hash : ''; }

  // confirmPeople opens the folder for writing again, once a manager who saw the list with this hash
  // says that it is right. The server refuses a list that has changed since.
  async confirmPeople(list: string): Promise<void> {
    const { vault } = this.need();
    return this.saved(() => this.locked(vault, async () => {
      await this.check();
      if (!this.unconfirmed()) return; // another page did
      try { await this.api('POST', `/api/vaults/${vault}/feed/confirm`, { checkpoint: this.fed, members: list }); } catch (e) {
        if (!(e instanceof HttpError && e.status === 409)) throw e;
        await this.reopen(vault);
        throw new Error(LIST_CHANGED);
      }
      this.pending.feed = false;
    }));
  }

  // replayUnchanged clears a restored vault's membership mark with an empty replay at the witness's
  // head; the server takes it only when the members did not change after the backup.
  private async replayUnchanged(membership: Checkpoint) {
    const { vault } = this.need();
    const replay = await this.request('POST', `/api/vaults/${vault}/replay`, { records: [], keys: [], checkpoint: membership });
    const replayed: unknown = replay.ok ? await replay.json().catch(() => null) : null;
    if (!record(replayed) || replayed.restored !== false) throw new Error(MEMBERS_CHANGED);
    this.pending.membership = false;
  }

  // late are the changes that the server called cancelled and kept, by their intents; told are all this
  // page ever had. asking holds the intents each running change sent: whoever asked for that very change
  // is told that it is saved (saidSaved), or else, once it has failed, that it is there after all.
  private readonly late = new Map<string, { vault: string; item: string }>();
  private readonly told = new Set<string>();
  private readonly asking = new Set<Set<string>>();
  private saidSaved(sent: Set<string>) { for (const id of sent) this.late.delete(id); }
  // takeLate is the sentence about them, once ('' for none).
  takeLate(): string {
    const names: string[] = [];
    let any = false;
    for (const [id, { vault, item }] of this.late) {
      if (!this.isChecked(vault) || [...this.asking].some(sent => sent.has(id))) continue;
      this.late.delete(id);
      any = true;
      const name = this.b.call<string>('treeName', { Item: item });
      if (name) names.push(name);
    }
    return !any ? '' : names.length ? `${LATE}: ${names.join(', ')}` : `${LATE}.`;
  }

  // restoreNotice is shown above the files while a restore waits for a manager ('' when none).
  restoreNotice(): string { return this.notice; }

  // offer has the device sign a manager's restart (§5.1, §5.3): bound to notice, or, with none,
  // the discard restart. null when the device refuses it. It keeps the feed witness checkpoint
  // the device used, which the server checks too.
  private async offer(notice: Notice | null): Promise<RestoreOffer | null> {
    const { vault } = this.need();
    this.uncheck(vault);
    this.checkpoints.clear();
    this.failure = this.clock = null;
    this.offered = notice;
    let r: Outcome;
    try { r = await this.recordLocked(() => this.b.wait<Outcome>('rollbackRestore', { Config: this.deviceConfig(vault) }, this.transport(vault, this.seenRecord()))); }
    catch (e) { throw this.ended(e); }
    finally { this.offered = null; }
    this.stopped(refuses(r));
    if (r.code === 'clock') throw clockError(new VaultRefused(REFUSED));
    const restart = r.restart as Restart | undefined;
    const checkpoint = restart && this.checkpoints.get(restart.from.log);
    return r.code === 'ok' && restart && checkpoint ? { restart, notice, checkpoint } : null;
  }

  // restoreOffer is the routine acceptance a manager sees only with an operator notice the device
  // accepts for this vault (§5.1); null shows "No restore was announced".
  async restoreOffer(): Promise<RestoreOffer | null> {
    const { vault } = this.need();
    if (this.role() !== 'manager') return null;
    const v = await this.api('GET', `/api/vaults/${vault}/notices`);
    const notices = record(v) && Array.isArray(v.notices) ? v.notices as Notice[] : [];
    for (const notice of [...notices].reverse()) {
      const signed = await this.offer(notice);
      if (signed) return signed;
    }
    return null;
  }

  // discardOffer is the restart that discards newer changes without a notice (§5.2), for a
  // manager to confirm with the range it loses.
  async discardOffer(): Promise<RestoreOffer> {
    const signed = this.role() === 'manager' ? await this.offer(null) : null;
    if (!signed) throw new Error('This device can\'t discard newer changes in this workspace. Tell your administrator.');
    return signed;
  }

  // acceptRestart posts a restart the manager confirmed. The restore reset leaves the vault
  // read-only until its members are replayed: when they did not change since the backup, an
  // empty replay at the witness's head clears that here; otherwise a device holding the lost
  // membership records must replay them first. The manager's own floor is covered by the restart
  // they chose, so this device opens it without asking again, if it is exactly that restart.
  async acceptRestart(offer: RestoreOffer): Promise<void> {
    const { vault } = this.need();
    const membership = await this.fresh();
    if (this.pending.membership) await this.replayUnchanged(membership);
    await this.api('POST', `/api/vaults/${vault}/feed/restart`, { restart: offer.restart, checkpoint: membership, feed_checkpoint: offer.checkpoint });
    this.posted = { vault, restart: JSON.stringify(offer.restart) };
    await this.sync();
  }

  // isChecked: vault, or the open one, has a verified tree to list.
  isChecked(vault: string | null | undefined = this.active?.vault): boolean { return this.checked !== '' && this.checked === vault && this.active?.vault === vault; }
  list(parent: string): Item[] {
    if (!this.checked) throw new Error(UNCHECKED);
    const items = this.b.call<unknown[]>('treeList', { Parent: parent });
    if (!Array.isArray(items) || !items.every(isItem)) throw invalid();
    return items;
  }

  // purged names what the server's trash age deleted: the signed history still has it in the trash.
  // It only shortens the trash's list, so a wrong answer hides nothing that a refusal could not.
  async purged(vault: string): Promise<Set<string>> {
    const out = new Set<string>();
    for (let after = '', more = true; more;) {
      const v = await this.api('GET', `/api/vaults/${vault}/purged?after=${encodeURIComponent(after)}`);
      const items = record(v) && Array.isArray(v.items) ? v.items as string[] : [];
      for (const id of items) out.add(id);
      const last = items.at(-1);
      more = record(v) && v.more === true && typeof last === 'string' && last > after; // each page moves on
      if (more) after = last!;
    }
    return out;
  }

  // all lists every item that is not purged, folders before what they hold.
  all(): Item[] {
    const out: Item[] = [], queue = [''], seen = new Set<string>();
    while (queue.length) for (const it of this.list(queue.shift()!)) if (!seen.has(it.id)) { seen.add(it.id); out.push(it); if (it.kind === 'folder') queue.push(it.id); }
    return out;
  }

  // versions lists a file's versions that are still kept, newest first, as the signed history has them.
  versions(file: string): Version[] {
    if (!this.checked) throw new Error(UNCHECKED);
    const v = this.b.call<unknown>('treeVersions', { File: file });
    if (!Array.isArray(v) || !v.every(x => record(x) && typeof x.number === 'number' && typeof x.size === 'number')) throw invalid();
    return v as Version[];
  }

  // change signs a tree statement for the verified head and posts it as a write with its intent
  // (write); a stale head is re-read and the change signed again. No answer decides that it is saved,
  // and a lost one not that it isn't: the check that ends the write does, by the very statements
  // that were signed. One that is not there can be sent again: each fits only one place. After a
  // refusal it is sent again as a version is (RACES).
  // sent takes the intents it sends: an upload's belong to the upload.
  async change(input: TreeChange, expect?: string, sent = new Set<string>()): Promise<void> {
    const { vault } = this.need(expect);
    return this.saved(() => this.inLine(vault, () => this.changeNow(vault, input, sent)));
  }
  private async changeNow(vault: string, input: TreeChange, sent: Set<string>, name?: () => string): Promise<void> {
    const signed: unknown[] = [], own = !this.asking.has(sent);
    const held = () => signed.some(op => this.b.call<boolean>('treeHoldsOp', op));
    this.asking.add(sent);
    try {
      for (let attempt = 0; ; attempt++) {
        let checkpoint: Checkpoint | undefined, op: unknown, lost: unknown;
        // In one hold of the lock: another check must not run before this one's tree is asked.
        const r = await this.locked(vault, async () => {
          const r = await this.write<Response | null>(vault, async members => {
            // Sign on the newest verified checkpoint: the statement and the checkpoint sent match.
            checkpoint = await members();
            if (held()) throw new Already();
            signed.push(op = this.b.call('treeChange', name ? { ...input, Name: name() } : input));
            return { Op: op };
          }, header => this.request('POST', `/api/vaults/${vault}/items/${input.Item}`, { op, checkpoint }, { 'KyDrive-Vault-Intent': header }).catch(e => { lost = e; return null; }), sent);
          if (held()) return null;
          this.settled();
          if (!r) throw lost;
          if (r.ok) throw new TypeError(NOT_THERE);
          return r;
        }).catch(e => { if (e instanceof Already) return null; throw e; });
        if (!r) { this.saidSaved(sent); return; }
        if (await isKeyChange(r)) throw new KeyChange();
        if (r.status === 409 && attempt + 1 < RACES) {
          if (attempt) await pause(Math.random() * RACE_MS * attempt);
          await this.reopen(vault);
          continue;
        }
        await response(r);
        return;
      }
    } finally { if (own) this.asking.delete(sent); }
  }

  // upload seals the file in slices into ciphertext held as Blob parts, sends it through a
  // resumable session and places it (a new file) or adds it as the next version (replace).
  // A stopped org pauses it (paused hears): it asks again every ORG_PAUSE and goes on where it
  // was. So does a server too busy for longer than a request waits (CROWDED); the upload is not done
  // either while that left its last write unrecorded for the user's other devices.
  // take runs its work among the page's other work; while it waits it holds neither a turn
  // nor a lock, and whatever else the user does gets the server's refusal at once (writing).
  // Its version is signed for the one place it can stand at, so once sent it may be saved, whatever
  // the answer was: a proxy's can come in place of the server's. A check tells. Not saved, the same
  // sealed content is signed for the head there is then and sent again: at once after somebody
  // else's change (Raced), a few times by itself after a lost answer (paused hears why), then in the
  // next call with the same kept. Only another key, or a session that is gone, has the file sealed
  // and uploaded anew, once by itself (Anew). A refusal starts over.
  async upload(target: string, parent: string, file: File, name: string, progress: (fraction: number) => void, replace?: Item, paused: (paused: boolean, why?: string) => void = () => {}, take: (work: () => Promise<void>) => Promise<void> = work => work(), kept: Kept = {}): Promise<void> {
    const turn = (work: () => Promise<void>) => take(() => this.writes(work));
    let resealed = -1, reopen = false, waiting = false, checks = 0, races = 0, keys = 0, asking: Set<string> | undefined;
    const went = () => { if (waiting) { waiting = false; paused(false); } };
    // drop forgets what was sealed, and frees the room of its session.
    const drop = async () => {
      const url = kept.sending?.url;
      kept.sending = undefined;
      this.asking.delete(asking!);
      if (url) await this.endSession(url);
    };
    // told: the person hears that it is not saved, so the next opening has nothing to ask. A retry of
    // it is noted again.
    const told = () => { localStorage.removeItem(kept.note!); if (kept.sending) kept.sending.reminded = false; };
    return this.saved(() => this.noted(target, kept, async () => {
      for (;;) {
        const stops = this.stops, crowded = this.crowded;
        try {
          return await turn(async () => {
            if (this.active) { this.need(target); if (this.unconfirmed()) throw new Error(RESTORE_READING); }
            // An open that was cut short, by a stop, the clock or a lost connection, leaves no vault open.
            if (reopen || !this.active) { await this.reopen(target); reopen = false; }
            const sending = kept.sending ??= await this.seal(target, file, progress, replace, kept);
            this.asking.add(asking = sending.intents);
            await this.send(target, sending, done => { went(); progress(0.5 + done / sending.manifest.size / 2); }, replace ? undefined : { parent, name }, replace ?? { parent, name });
            if (this.crowded !== crowded && this.assured.notRecorded) throw new Held();
            this.saidSaved(sending.intents);
            kept.sending = undefined;
          });
        } catch (caught) {
          let e: unknown = caught;
          const s = kept.sending, maybe = !!s && (s.asked || s.saved);
          // Sealed for a key that is going: once there is a new one the file is sealed again, from the
          // original. A version that was saved before stays, and only its place is still to come; one that
          // may be saved is looked for first.
          if (e instanceof KeyChange && keys++ < 5) {
            if (!maybe) await drop();
            reopen = waiting = true;
            paused(true, KEY_CHANGE);
            // What goes wrong meanwhile ends it like anything else.
            try {
              await turn(async () => { if (this.active) { this.need(target); await this.removeGone(); } });
              await this.keyChanged(target, turn);
              continue;
            } catch (why) { e = why; }
          }
          // Sealed again once by itself for each key: people taken out one after another are as many new keys.
          // Opening it again tells the witness of a new list of members that nobody told it of yet: without
          // that every check here goes on with the old one, and the server refuses what is signed for it.
          // A session that is gone may have gone into the very version it was for, after the last look at the
          // feed: that is read once more before anything is made anew.
          if (e instanceof Anew && s?.sent && !s.saved && !s.looked) { s.looked = s.asked = true; continue; }
          if (e instanceof Anew) { const key = s!.manifest.generation; await drop(); if (resealed === key) { told(); throw e.why ?? e; } resealed = key; reopen = !!e.why; continue; }
          if (e instanceof Raced) {
            if (++races === RACES) { told(); throw e; }
            if (races > 1) { s!.counted = false; reopen = true; }
            await pause(Math.random() * RACE_MS * races);
            continue;
          }
          if (e instanceof DeviceWiped || e instanceof VaultChanged || this.stops === stops && this.crowded === crowded) {
            // What was sent and is known not to be saved is kept too: it only needs another place.
            if (!unanswered(e) || !maybe && !s?.sent) {
              if (!maybe) await drop();
              // Told and refused: nothing is left to ask for at the next opening.
              if (!maybe && !unanswered(e)) told();
              throw e;
            }
            if (checks === CHECK_AGAIN.length && !maybe) told();
            if (checks === CHECK_AGAIN.length) throw new Error(maybe ? MAYBE_SAVED : (e as Error).message === NOT_THERE ? NOT_THERE : NOT_SAVED);
            if (!maybe) s!.counted = false;
            waiting = true;
            paused(true, maybe ? CHECKING : AGAIN);
            await pause(CHECK_AGAIN[checks++]);
            continue;
          }
        }
        waiting = true;
        paused(true, this.stops === stops ? CROWDED : undefined);
        await pause(ORG_PAUSE);
      }
    }), false).finally(() => { this.asking.delete(asking!); went(); });
  }

  // keyChanged waits until a manager's browser made the folder's new key: not for a folder that is gone
  // or that the person left on the page (turn refuses), nor where nobody can make one.
  private async keyChanged(vault: string, turn: (work: () => Promise<void>) => Promise<void>) {
    for (;;) {
      // Refused for its rate, it asks again with the next turn.
      const folders = await this.peopleFolders().catch(e => { if (limitOf(e)) return null; throw e; }), folder = folders?.find(f => f.id === vault);
      if (folders && (!folder?.key_change || folder.deleted)) return;
      if (folder && !folder.managers) throw new Error(UNMANAGED);
      await pause(KEY_PAUSE);
      await turn(async () => { if (this.active) this.need(vault); });
    }
  }

  // noted holds a lock while a file is uploaded, so another tab doesn't take the note of it (remind) for
  // one that a closed page left.
  private async noted<T>(vault: string, kept: Kept, work: () => Promise<T>): Promise<T> {
    kept.note ??= uploadName(this.user, vault) + crypto.randomUUID();
    return navigator.locks.request(kept.note, { mode: 'exclusive' }, work);
  }

  private async seal(target: string, file: File, progress: (fraction: number) => void, replace: Item | undefined, kept: Kept): Promise<Sending> {
    this.need(target);
    // Nothing is signed after a check that did not pass, such as the one that closed the file before.
    if (this.checked !== target) await this.sync();
    const id = replace?.id ?? crypto.randomUUID();
    await this.fresh(); // under the newest key: another one means all of it again
    const handle = this.b.call<number>('sealBegin', { File: id, Number: replace ? replace.latest + 1 : 1 });
    const parts: Blob[] = [];
    let content = '';
    try {
      for (let at = 0; at < file.size; at += SLICE) {
        const slice = await file.slice(at, at + SLICE).arrayBuffer().catch(() => { throw new Error(FILE_CHANGED); });
        content = await digest(content + await digest(slice));
        parts.push(new Blob([this.b.bytes('sealWrite', handle, new Uint8Array(slice)) as Uint8Array<ArrayBuffer>]));
        progress(Math.min(at + SLICE, file.size) / file.size / 2);
      }
      if ((kept.content ??= content) !== content) throw new Error(FILE_CHANGED);
    } catch (e) { this.b.call('streamClose', { Handle: handle }); throw e; }
    const end = this.b.call<{ manifest: Manifest; tail: string }>('sealEnd', { Handle: handle });
    parts.push(new Blob([fromBase64(end.tail ?? '')]));
    const sealed = new Blob(parts);
    if (!record(end.manifest) || sealed.size !== end.manifest.size) throw new Error('The encrypted file does not match its signed size.');
    return { id, manifest: end.manifest, sealed, url: '', offset: 0, counted: true, sent: false, asked: false, saved: false, looked: false, intents: new Set(), note: kept.note };
  }

  // sign signs a sealed version for the verified head. A tree that has it needs no other.
  private sign(manifest: Manifest): unknown {
    if (this.b.call<boolean>('treeHolds', manifest)) throw new Already();
    const r = this.b.call<{ manifest?: unknown; rekeyed?: boolean }>('signRevision', manifest);
    if (r.rekeyed) throw new Anew();
    return r.manifest;
  }

  // send uploads the ciphertext through a resumable session and completes it as a feed write,
  // then places a new file (place). A new file is placed in the same hold of the vault's lock as
  // its version's completion, right after the check that published it: until the item lands, a
  // reload would leave the version with no file in the folder. All but the last TAIL goes before the
  // page asks for its turn and takes the lock, so nobody waits for more than that; the tail goes while
  // the completion's first check runs, which then serves as that write's check. s holds how far it
  // came: a paused upload is sent again from there.
  private async send(vault: string, s: Sending, progress: (done: number) => void, place: { parent: string; name: string } | undefined, about: { parent: string; name: string }) {
    const { number, size, digest } = s.manifest;
    if (s.asked || s.sent && !s.saved && !s.counted) { await this.sync(); this.landed(s); }
    if (!s.url && !s.saved) {
      // Nothing is signed yet: the version takes its place only when all of it is there.
      const begun = await this.request('POST', `/api/vaults/${vault}/files/${s.id}/uploads`, { number, size, digest });
      if (await isKeyChange(begun)) throw new KeyChange();
      if (begun.status === 409) { await this.sync(); this.settled(); this.sign(s.manifest); throw new Raced(); } // sign says what is wrong, if this file is
      const start = await response(begun);
      if (!record(start) || typeof start.id !== 'string' || typeof start.received !== 'number') throw invalid();
      s.url = `/api/vault-uploads/${start.id}`;
      s.offset = start.received;
      progress(s.offset);
    } else if (!s.saved && !s.counted) {
      const at = await this.session(s);
      if (!record(at) || typeof at.received !== 'number') throw invalid();
      if (at.received < size && !s.sealed) throw new Anew(); // the server lost parts, and they are gone here
      s.offset = at.received; s.counted = true;
      progress(s.offset);
    }
    if (!s.saved) this.remind(vault, s, about); // a page that closes from here on says which file to choose again
    let failures = 0;
    const put = async (until: number) => { while (s.offset < until) {
      const end = Math.min(s.offset + CHUNK, size);
      const chunk = new Uint8Array(await s.sealed!.slice(s.offset, end).arrayBuffer());
      let r: Response;
      try { r = await this.request('PUT', s.url, chunk, { 'Content-Range': `bytes ${s.offset}-${end - 1}/${size}` }); } catch (e) {
        if (e instanceof DeviceWiped || e instanceof ClockWrong || ++failures > 3) throw e;
        await pause(1000 * 2 ** failures);
        const at = await this.api('GET', s.url).catch(() => null);
        if (record(at) && typeof at.received === 'number') { s.offset = at.received; s.counted = true; }
        continue;
      }
      const resume = Number(r.headers.get('Upload-Offset'));
      if (r.status === 409 && r.headers.has('Upload-Offset') && Number.isSafeInteger(resume) && resume !== s.offset) { s.offset = resume; s.counted = false; continue; }
      await this.there(r);
      s.offset = end; s.counted = true; failures = 0;
      progress(s.offset);
    } };
    if (!s.saved) await put(size - TAIL);
    await this.inLine(vault, () => this.locked(vault, async () => {
      if (s.saved) {
        // Saved before a pause or a lost answer, which may have cut short the check that follows a
        // write, and the server may have taken the item too. Someone may have moved it since.
        await this.check();
        this.landed(s);
        if (!s.saved) throw invalid();
      } else {
        // Both settle before either's failure is passed on, so no request or device run is left going.
        const [checked, sent] = await Promise.allSettled([this.check(), put(size)]);
        if (checked.status === 'rejected') throw checked.reason;
        if (sent.status === 'rejected') throw sent.reason;
        // The completion is the version's feed write: it carries the version's intent.
        let checkpoint = '', signed: unknown, lost: unknown;
        const done = await this.write<Response | null>(vault, async members => {
          checkpoint = jsonHeader(await members());
          return { Revision: signed = this.sign(s.manifest) };
        }, header => {
          s.sent = s.asked = true;
          if (s.offset === size && s.counted) s.sealed = undefined; // the server confirmed every part
          return this.request('POST', `${s.url}/complete`, undefined, { 'KyDrive-Vault-Revision': jsonHeader(signed), 'KyDrive-Vault-Checkpoint': checkpoint, 'KyDrive-Vault-Intent': header }).catch(e => { lost = e; return null; });
        }, s.intents).catch(e => { if (e instanceof Already) return null; throw e; });
        // The check that ends the write has passed: only what it found makes the answer a success or a refusal.
        this.landed(s);
        if (!s.saved) {
          if (!done) throw unanswered(lost) ? new TypeError(NOT_SAVED) : lost;
          if (done.status === 409 && !await isKeyChange(done)) throw new Raced();
          await this.there(done);
          throw new TypeError(NOT_THERE);
        }
      }
      // An earlier try, or another tab by the note, may have placed it.
      if (place && !this.all().some(i => i.id === s.id)) await this.change({ Action: 'create', Kind: 'file', Item: s.id, Parent: place.parent, Name: place.name }, vault, s.intents);
      if (s.note) localStorage.removeItem(s.note);
    }));
  }

  // remind notes where a file belongs, sealed, before its bytes are sent: a page that closes before they
  // all are leaves only that, and one that closes between saving the version and placing a new file would
  // leave it in no folder, where nobody finds it. An upload does not depend on the note. After a sign-out,
  // in any tab, there is none.
  private remind(vault: string, s: Sending, place: { parent: string; name: string }) {
    if (s.reminded || !isMark(this.mark)) return;
    const note = s.note ?? uploadName(this.user, vault) + crypto.randomUUID();
    try {
      localStorage.setItem(note, this.b.call<string>('localSeal', { Vault: vault, Device: this.deviceId(), Note: JSON.stringify({ manifest: s.manifest, ...place }) }));
      s.note = note;
      s.reminded = true;
    } catch { /* no room */ }
  }

  // finishUploads places the files whose upload an earlier page of this browser left before it placed
  // them, and returns those it can't. Only a check that passes says what is saved and not placed, in
  // one hold of the lock with placing it: no file is placed twice, or beside the page that uploads it.
  async finishUploads(): Promise<Unplaced[]> {
    const { vault } = this.need(), prefix = uploadName(this.user, vault);
    const notes = Object.keys(localStorage).filter(k => k.startsWith(prefix));
    if (!notes.length) return [];
    return this.saved(() => this.inLine(vault, () => this.locked(vault, async () => {
      await this.check();
      const left: Unplaced[] = [];
      // Nothing is written before the user opened the workspace, or while a change is unsettled.
      if (this.assured.held || this.assured.reduced) return left;
      for (const note of notes) {
        const u = this.reminded(vault, note);
        if (!u) { localStorage.removeItem(note); continue; }
        if (u.again) { if (await this.abandoned(note)) left.push(u); continue; }
        if (!this.isOpen(u.parent) || !this.canWrite()) { left.push(await this.cleared(vault, u)); continue; }
        try { await this.placeUpload(u, u.parent); } catch (e) {
          if (e instanceof DeviceWiped) throw e;
          // Refused, or no answer: the file is as it was, and the workspace opens without it.
          if (this.checked !== vault) await this.check();
          left.push(await this.cleared(vault, u));
          if (this.assured.held) break;
        }
      }
      return left;
    })));
  }

  // isOpen is false for a folder that is in the trash, or in a folder that is.
  private isOpen(folder: string): boolean { return folder === '' || openFolders(this.all()).some(f => f.id === folder); }

  // cleared marks an upload whose version the server has no more. The signed history can't tell: nobody
  // signs that deletion. One byte is enough to ask.
  private async cleared(vault: string, u: Unplaced): Promise<Unplaced> {
    try {
      const r = await this.request('GET', `/api/vaults/${vault}/files/${u.id}/versions/1`, undefined, { Range: 'bytes=0-0' });
      void r.body?.cancel().catch(() => {});
      return { ...u, gone: r.status === 404 };
    } catch (e) { if (e instanceof DeviceWiped) throw e; return u; }
  }

  private canWrite(): boolean { return this.role() === 'editor' || this.role() === 'manager'; }

  // reminded is the upload a note is about until its version is saved and its file placed. One that was
  // ever in a folder is done, also when it was deleted for good since.
  private reminded(vault: string, note: string): Unplaced | null {
    const sealed = localStorage.getItem(note);
    if (sealed === null) return null;
    let v: unknown;
    try { v = JSON.parse(this.b.call<string>('localOpen', { Vault: vault, Device: this.deviceId(), Sealed: sealed })); } catch { return null; }
    if (!record(v) || !record(v.manifest) || typeof v.manifest.file !== 'string' || typeof v.parent !== 'string' || typeof v.name !== 'string') return null;
    const id = v.manifest.file;
    if (!this.b.call<boolean>('treeHolds', v.manifest)) return { note, vault, id, parent: v.parent, name: v.name, again: true };
    return this.wasPlaced(id) ? null : { note, vault, id, parent: v.parent, name: v.name };
  }

  private wasPlaced(id: string): boolean { return this.all().some(i => i.id === id) || this.b.call<string>('treeName', { Item: id }) !== ''; }

  // abandoned is true for the note of an upload that no open page is still sending (noted).
  private abandoned(note: string): Promise<boolean> { return navigator.locks.request(note, { ifAvailable: true }, async lock => lock !== null); }
  forgetUpload(u: Unplaced) { localStorage.removeItem(u.note); }

  // placeUpload puts a finished upload into a folder of its vault ('' is the top), under a free name.
  async placeUpload(u: Unplaced, parent: string): Promise<void> {
    await this.decide(u, async () => {
      if (!this.isOpen(parent)) throw new Error('This folder is gone. Choose another one.');
      await this.create(u, parent);
    });
  }

  // discardUpload moves a finished upload to the trash, or only forgets it if it is gone or this user
  // may not write. The trash takes only what is in a folder.
  async discardUpload(u: Unplaced): Promise<void> {
    await this.decide(u, async () => {
      if (u.gone || !this.canWrite()) return;
      await this.create(u, '');
      if (this.all().some(i => i.id === u.id && i.state === 'live')) await this.changeNow(u.vault, { Action: 'trash', Kind: 'file', Item: u.id }, new Set());
    });
  }

  // decide settles one upload in one hold of its vault's lock. The note goes last: what was cut
  // short is asked again.
  private async decide(u: Unplaced, work: () => Promise<void>): Promise<void> {
    const { vault } = this.need(u.vault);
    await this.saved(() => this.inLine(vault, () => this.locked(vault, async () => {
      if (this.verified !== vault) await this.check();
      await work();
      this.forgetUpload(u);
    })));
  }

  // create places it unless something did since. The name is picked for each try, on the tree it is
  // signed for.
  private async create(u: Unplaced, parent: string): Promise<void> {
    if (this.wasPlaced(u.id)) return;
    await this.changeNow(u.vault, { Action: 'create', Kind: 'file', Item: u.id, Parent: parent }, new Set(), () => {
      const taken = new Set(this.list(parent).filter(i => i.state === 'live').map(i => i.name)), name = fitName(u.name);
      return taken.has(name) ? freeName(name, taken) : name;
    });
  }

  // session is what the server has of an upload, and there the same of an answer about it: with a 404
  // it has nothing any more, and the file is uploaded anew.
  private async session(s: Sending): Promise<unknown> { return this.there(await this.request('GET', s.url)); }
  private async there(r: Response): Promise<unknown> { if (await isKeyChange(r)) throw new KeyChange(); return response(r).catch(e => { throw r.status === 404 ? new Anew(e) : e; }); }

  // endSession frees the room of an upload session that nothing uses any more. Nothing depends on its
  // answer: the server may have ended the session already, or be about to with the completion it refuses,
  // and one left over expires after a day.
  private async endSession(url: string) {
    try { await this.request('DELETE', url, undefined, {}, undefined, () => true); } catch (e) { if (e instanceof DeviceWiped) throw e; }
  }

  // landed tells from the tree of the check that just passed whether the version in s, whose
  // completion was sent, is saved. Once its intent is settled the version is in the feed, or can
  // only still come at the head it was signed for; until then it stays open (settled).
  private landed(s: Sending) {
    s.saved = this.b.call<boolean>('treeHolds', s.manifest);
    if (!s.saved) this.settled();
    s.asked = false;
  }

  // download streams the version the verified tree names through the WebAssembly, which opens
  // it only if its manifest is the one the tree verified, and returns the plaintext only once
  // the whole ciphertext matched that manifest; anything opened before is dropped.
  async download(target: string, item: Item): Promise<Blob> {
    const parts: Blob[] = [];
    await this.read(target, item, async piece => { parts.push(new Blob([piece as Uint8Array<ArrayBuffer>])); });
    return new Blob(parts);
  }

  // read hands the file's plaintext to write piece by piece. Nothing written counts until read
  // resolves: only then has the whole content passed its check.
  async read(target: string, item: Item, write: (piece: Uint8Array) => Promise<void>): Promise<void> {
    const { vault } = this.need(target);
    if (!Number.isSafeInteger(item.latest) || item.latest < 1) throw new Error('This file has no version yet.');
    const r = await this.request('GET', `/api/vaults/${vault}/files/${item.id}/versions/${item.latest}`);
    if (r.status === 409) throw this.closedByRestore();
    if (!r.ok) await response(r);
    const header = r.headers.get('KyDrive-Vault-Revision');
    if (!header) throw invalid();
    const manifest: unknown = JSON.parse(new TextDecoder().decode(fromBase64(header)));
    if (!record(manifest) || manifest.number !== item.latest) throw new Error('The server sent another version of this file than the verified one.');
    let handle: number;
    try { handle = this.b.call<number>('openBegin', { File: item.id, Number: item.latest, Manifest: manifest }); } catch (e) { if (e instanceof ClockWrong) this.uncheck(vault); throw e; }
    const reader = r.body?.getReader();
    try {
      if (reader) for (;;) { const { done, value } = await reader.read(); if (done) break; await write(this.b.bytes('openWrite', handle, value)); }
    } catch (e) { void reader?.cancel().catch(() => {}); this.b.call('streamClose', { Handle: handle }); throw e; }
    const last = this.b.call<string | null>('openEnd', { Handle: handle });
    if (last) await write(fromBase64(last));
  }

  // reachable asks for the open vault's records past its end: an answer means that the server and
  // this browser's link to it still work.
  async reachable(target: string): Promise<void> {
    const { vault, records } = this.need(target);
    await this.api('GET', `/api/vaults/${vault}/records?after=${records.length}`);
  }
  // kept is where this browser keeps what it saw of its vaults and saved of their files.
  get kept(): Histories { return this.held; }
  // sealNote and openNote keep something of the account's that belongs to no one workspace (export.ts)
  // in this browser: only the account's key opens it, and only here.
  sealNote(note: string): string { return this.b.call<string>('localSeal', { Vault: NO_VAULT, Device: this.deviceId(), Note: note }); }
  openNote(sealed: string): string { return this.b.call<string>('localOpen', { Vault: NO_VAULT, Device: this.deviceId(), Sealed: sealed }); }
}

let shared: { user: string; session: Promise<VaultSession> } | undefined;

// bindings are the new vaults this page is making, or made and has not seen the server show yet, by
// account and workspace (bindingKey): one is made at most once, however often the page asks.
export const bindings = new Map<string, Promise<string>>();
export const bindingKey = (user: string, workspace: string) => `${user}/${workspace}`;

// vaultSession is this page's one session: the WebAssembly holds one unlocked account.
export function vaultSession(user: string, config: VaultConfig, load: () => Promise<Bridge> = loadBridge): Promise<VaultSession> {
  if (shared && shared.user !== user) return Promise.reject(new Error('Reload the page to use encryption with this account.'));
  const session = shared?.session ?? load().then(b => new VaultSession(user, config, b));
  shared = { user, session: session.catch(e => { shared = undefined; throw e; }) };
  return shared.session;
}

// resetVaultSession is a page reload for tests: it also forgets which accounts were wiped.
export function resetVaultSession() { shared = undefined; wipedAccounts.clear(); bindings.clear(); }

// dropUploads forgets the places of one account's unfinished uploads and the notes of
// people not let in yet, or every account's.
export function dropUploads(user?: string) {
  try {
    for (const k of Object.keys(localStorage)) if ([UPLOADS, INVITED].some(p => k.startsWith(user === undefined ? p : `${p}${user}:`))) localStorage.removeItem(k);
  } catch { /* no storage, so none is in it */ }
}

// lockVaultSession locks this page's session at sign-out: the WebAssembly forgets the account,
// device key and identity, so nothing signs or decrypts until the passphrase unlocks it again.
// Nothing here stops the sign-out.
export async function lockVaultSession(): Promise<void> {
  const current = shared;
  shared = undefined;
  bindings.clear();
  if (current) await current.session.then(s => s.lock()).catch(() => {});
  const swept = forgetAll(); // first: from here on no tab notes another upload (remind)
  dropUploads();
  await swept.catch(() => {});
}
