import { HttpError, ORG_PAUSE, orgStopped, record, response } from '../pages/drive/client';
import { fromBase64, jsonHeader, loadBridge, toBase64 } from './bridge';
import type { Bridge, Transport } from './bridge';
import type { Wrap } from './keyring';
import { histories } from './history';
import type { Histories, History } from './history';
import { freeName } from '../pages/drive/upload';
import { SeenRecord } from './seen';
import { forget, forgetAll, store, stored } from './stored';
import type { SeenPin, SeenToken } from './seen';

// The browser's vault client: every vault request is signed by the browser's linked device key
// inside the WebAssembly, every name and byte is sealed or opened there, and every membership
// head is checked against a witness checkpoint the WebAssembly verifies with the witness key
// from /api/vault/config. Nothing here sends a plaintext name or byte, the passphrase, the
// recovery key or key material: the WebAssembly keeps those.

// The rollback trust (rollback protection spec §4.2, §5.1) comes from the page's own server too:
// the restore notice trust, KyIdentity's origin (the record, through KyDrive's relay) and the
// optional seen-heads witness key.
export type VaultConfig = { enabled: boolean; witness_key: string; origin: string; deployment?: string; notice_keys?: string[]; seen_witness_key?: string; identity_origin?: string; people_folders?: boolean };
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
export type Entitled = { user_id: string; name: string; role: string };
// Undecided is somebody whom a restored workspace lists with a role that a later change took away;
// now is their role in the vault, '' if they are not in it.
export type Undecided = Entitled & { now: string };
const RANK = ['', 'reader', 'editor', 'manager'];
export type TreeChange = { Action: 'create' | 'move' | 'trash' | 'restore' | 'purge'; Kind: 'file' | 'folder'; Item: string; Parent?: string; Name?: string; Revision?: number };
type Key = { recipient: string; signing: string };
type Pin = { user: string; fingerprint: string };
type Member = { user: string; fingerprint: string; role: string };
// Checked is a member with the shared safety number for their key and whether this user verified it.
export type Checked = Member & { safety: string; verified: boolean };
// PeopleFolder is a folder that people of one organization share, as the server lists it; name is null
// until it was read and '' when it can't be. managers counts those who can manage it today, and
// key_change says that somebody is gone and nobody can write until a manager made a new key.
export type PeopleFolder = { id: string; name: string | null; sealed: unknown; role: string; members: number; managers: number; key_change: boolean; deleted: boolean };
// FolderMember is a member in the folder's newest record; the names come from the server.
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
type Manifest = { number: number; size: number };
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
type Outcome = { code: string; shown?: Head; reduced?: boolean; not_recorded?: boolean; held?: boolean; ack?: string; restart?: unknown; acknowledge?: Restart };
type Intent = { id: string; key: string; intent: string; header: string };
type Notice = { restore_id: string; from: Head; lost: Head; epoch: number; checkpoint: Checkpoint; expires_ms: number };
// Assurance is what the view shows with the files (§4.4, §4.5).
// signIn: KyIdentity ended the sign-in KyDrive reads the seen-heads record with (sign_in_again),
// so writes wait until the user signs in again.
// accountCap: the account's lifetime cancellation cap is reached (ACCOUNT_TOO_MANY); the owner's
// way out is the record reset (recordResetURL).
export type Assurance = { notRecorded: boolean; held: boolean; reduced: boolean; warning: string; signIn: boolean; accountCap: boolean };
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
const ROLLBACK_PREFIXES = ['kydrive-vault-intent:', 'kydrive-vault-cancelled:', 'kydrive-vault-cancelled-recorded:', 'kydrive-vault-ack:'];
const UPLOADS = 'kydrive-vault-upload:';
const uploadName = (user: string, vault: string) => `${UPLOADS}${user}:${vault}:`;
const INVITED = 'kydrive-vault-invited:';
const invitedName = (user: string, vault: string) => `${INVITED}${user}:${vault}`;
const PEOPLE = '/api/drive/people-folders';
const lockName = (user: string, vault: string) => `kydrive-vault-write:${user}:${vault}`;
// recordLock serialises the account's seen record across vaults and tabs: one device run reads
// it, then saves and reports its pin, and another vault's run must not save an older pin over it.
const recordLock = (user: string) => `kydrive-vault-seen-lock:${user}`;
// archiveName holds a sealed key replaced while the server held no key for the account (relinkHosted):
// kept, never read by the app, in case it was the only copy.
export const archiveName = (user: string, at: number) => `kydrive-vault-archive:${user}:${at}`;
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

// Stale is an upload sealed against a head or generation the server no longer holds.
class Stale extends Error { constructor() { super('The encrypted workspace changed while this was prepared. Try again.'); } }

// Sessionless is an upload whose version is not saved and never will be, and whose session is gone
// with its content: it is sealed again.
class Sessionless extends Error {}

// Sending is a sealed upload and how far it came: its session, the bytes the server has, whether
// its version was sent and is not known to be saved or refused (asked), and is saved. sealed goes once
// the server has all of it: what is left needs the manifest only. counted is false while offset is what
// a refusal named, which confirms no part. note is where this browser remembers a new file's place (remind).
type Sending = { id: string; manifest: Manifest; sealed?: Blob; url: string; offset: number; counted: boolean; asked: boolean; saved: boolean; note?: string };
// Unplaced is a finished upload whose file is in no folder and can't go where it belongs (finishUploads).
// again: the page closed before the file was saved, and this browser no longer has it.
export type Unplaced = { note: string; id: string; parent: string; name: string; again?: boolean };
// Kept is what a retry of the same upload goes on with (upload). content is a digest of the file as it
// was read first: sealed again, it has to be the same.
export type Kept = { sending?: Sending; content?: string; note?: string };
// FILE_CHANGED: the browser holds a file by reference, so what is there can change or go.
export const FILE_CHANGED = 'The file on this computer was changed, moved or deleted, or can no longer be read, so it was not saved. Choose it again to upload it.';
// CHECKING is shown while an upload that may be saved is checked again, and MAYBE_SAVED once the
// page stops trying by itself.
export const CHECKING = 'This file may already be saved. Checking again…';
export const MAYBE_SAVED = 'This file may already be saved, but the connection was lost before that could be checked. Retry checks first and never saves it twice.';
// NOT_THERE: the answer said saved, and the checked history does not have it, as when a proxy answers by itself.
const NOT_THERE = 'The server said this was saved, but the workspace does not have it. Try again.';
const CHECK_AGAIN = [2_000, 5_000, 15_000];
// unanswered tells a request or check that got no answer from one that was refused.
const unanswered = (e: unknown) => e instanceof TypeError || e instanceof NotRecorded || e instanceof Held || e instanceof HttpError && e.status >= 500;

// KeyChange refuses a write to a folder that somebody left until a manager's browser made a new key,
// or an upload that was sealed for the old one.
export const KEY_CHANGE = 'Changes wait until a manager opens this folder.';
export class KeyChange extends Error { constructor() { super(KEY_CHANGE); } }
const KEY_PAUSE = 15_000;
const isKeyChange = async (r: Response) => { if (r.status !== 409) return false; const v: unknown = await r.clone().json().catch(() => null); return record(v) && v.code === 'key_change'; };
// Unconfirmed: the server has the change and the witness not yet.
export class Unconfirmed extends Error { constructor() { super('This change is saved but not confirmed yet. Refresh to check it again.'); } }
const NOT_MANAGER = 'You can no longer manage this folder.';
// otherKey: a person whose key this browser knows differently is never let in, not even with a click.
export const otherKey = (name: string) => `This browser has seen another key for ${name}. Someone may be trying to read these files, so ${name} can't be added. Ask them before you go on.`;
const CHANGING = 'Other people are changing this folder right now. Try again in a moment.';
export const FOLDER_LIMIT = (max: number) => `You can be in at most ${max} encrypted folders.`;
const RESTORE_READING = 'This folder was restored from a backup. You can read it; changes wait until somebody who manages it has checked who is in it.';
const LIST_CHANGED = 'The people in this folder have changed. Check the list again.';

// VaultChanged is work begun for one workspace's vault after another one was opened.
export class VaultChanged extends Error { constructor() { super('You switched workspaces, so this was not done. Open the workspace and try again.'); } }

// MEMBERS_CHANGED: the witness knows membership changes the restored server and this browser don't.
const MEMBERS_CHANGED = 'This workspace\'s members changed after the backup this server was restored from, and this browser has not seen all of those changes. Someone who opened the workspace after the last change must open it once more, in the same browser. Then it opens here too.';
// KEY_LOST: a member's key was made after the backup, so the restored server does not hold it.
const KEY_LOST = 'The server does not have the encryption key of someone in this workspace. After a restore from a backup, that person must open Drive once. Then this workspace opens here too.';
// NOT_LISTED: the vault's list of members does not hold this account: not yet, or not any more.
const NOT_LISTED = 'This workspace does not open for you. If you should have access, ask a manager of the workspace to open it once.';
const MEMBERS_OLDER = 'This workspace\'s list of members is older than this browser has seen. The server may have been changed. Do not add files; tell your administrator.';
const RESTORE_PENDING = 'This workspace was restored from a backup. It is read-only until a manager of the workspace opens it to finish the restore.';
// RESTORE_CLOSED: a hosted server gives out nothing of a restored vault before that (409).
export const RESTORE_CLOSED = 'This workspace was restored from a backup. It stays closed until a manager of the workspace opens it. Then it opens here too.';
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
// NotRecorded is a check that got no answer from the account's record (unrecorded; an older record
// than its witness signed, seen_behind, is a refusal). Like a lost connection it
// says nothing about the files: an earlier check's list may stay on the screen.
export class NotRecorded extends VaultRefused {}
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

// DeviceWiped is a hosted browser the server revoked with a wipe: VaultSession forgot everything it
// held for the account (wipeLocal) and refuses every request after it on this page.
// wipedAccounts are the accounts wiped on this page: terminal until the page reloads, whatever
// session, sign-out or remount comes after, so nothing links or signs for them again.
const wipedAccounts = new Set<string>();

export class DeviceWiped extends Error { constructor() { super('This browser was removed from your account, so it cannot open encrypted files.'); } }

// PinChanged is a key that differs from the one this browser saw first (trust on first use).
export class PinChanged extends Error { constructor(message: string, readonly kind: 'vault' | 'key', readonly id: string) { super(message); } }

// founderOf is who signed a history's first record, with the key it names.
const founderOf = (genesis: VaultRecord): Pin => ({ user: genesis.signer, fingerprint: genesis.state.members.find(m => m.user === genesis.signer)?.fingerprint ?? '' });

// fingerprint is the server's and the vault log's: hex SHA-256 of the key's JSON.
export async function fingerprint(k: Key): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(JSON.stringify({ recipient: k.recipient, signing: k.signing })));
  return Array.from(new Uint8Array(digest), b => b.toString(16).padStart(2, '0')).join('');
}

export class VaultSession {
  private unlocked = false;
  private active?: { vault: string; checkpoint: Checkpoint; state: State; records: VaultRecord[]; keys: Record<string, Key>; recovery: Record<string, unknown[]>; owner: Pin };
  // restore: what the server still holds back after a restore from a backup (GET .../feed): the
  // feed fence (confirmed or restarted) and the membership mark (an empty replay when unchanged).
  private pending: Pending = { feed: false, membership: false };
  private notice = '';
  // fed is the witness checkpoint of the feed that the last passed check used.
  private fed?: Checkpoint;
  // The rollback device's marks for the open vault, and what one check saw: the feed witness
  // checkpoints by log, the request error that failed it, the notice a restore signs with.
  private assured: Assurance = { notRecorded: false, held: false, reduced: false, warning: '', signIn: false, accountCap: false };
  private checkpoints = new Map<string, Checkpoint | null>();
  // newest is each feed log's witness checkpoint, asked for after this check read the feed (null: the
  // witness has none, as for the epoch after the newest). The device gets it instead of asking
  // again, until it publishes or cancels something (transport).
  private newest = new Map<string, Checkpoint | null>();
  // feedLogs are the logs of the feed last read: every epoch's, and the one after the newest.
  private feedLogs: string[] = [];
  // membersAt is when the last check asked the witness for the members' checkpoint.
  private membersAt = 0;
  private failure: unknown = null;
  // remembered is how far the history this browser stored of one vault goes, readWhole that the
  // feed was read from its start since; locks counts the times the session was locked.
  private remembered: { vault: string; after: number } | null = null;
  private readWhole = false;
  private remembering = false;
  private locks = 0;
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
  // saving: writes and uploads under way; onSaving's listeners hear when it starts and stops.
  private saving = 0;
  private readonly savingListeners = new Set<(saving: boolean) => void>();
  constructor(readonly user: string, private readonly config: VaultConfig, private readonly b: Bridge, private readonly origin = location.origin, private readonly held: Histories = histories) {}

  // keys is the keyring wrap of a hosted account: its recovery identity and the secret that seals
  // this browser's key are wrapped under it, so no passphrase or recovery key is typed.
  private keys?: Wrap;
  useKeyring(keys: Wrap) { this.keys = keys; }

  hasKey(): boolean { return localStorage.getItem(keyName(this.user)) !== null; }
  assurance(): Assurance { return this.assured; }
  // confirmReduced is the user's Open on the reduced-assurance prompt for the open vault: only
  // this ends it, on this device, for that vault.
  confirmReduced() {
    if (!this.active) return;
    localStorage.removeItem(reducedName(this.user, this.active.vault));
    this.assured = { ...this.assured, reduced: false };
  }
  isUnlocked(): boolean { return this.unlocked; }
  role(): string { return this.active?.state.members.find(m => m.user === this.user)?.role ?? ''; }

  // stops counts the answers of a stopped org (org_not_active): a paused upload tells by it that
  // its step failed for that reason, also where a check turned the answer into another refusal.
  private stops = 0;

  // request signs method, path and body with the device key and sends them without cookies.
  async request(method: string, path: string, body?: unknown, extra: Record<string, string> = {}, stop?: AbortSignal): Promise<Response> {
    const r = await this.requestOnce(method, path, body, extra, stop);
    if (await orgStopped(r)) this.stops++;
    return r;
  }
  // stop ends the request unless it has answered 401, which may be a wipe and is always read.
  private async requestOnce(method: string, path: string, body: unknown, extra: Record<string, string>, stop?: AbortSignal): Promise<Response> {
    if (this.isWiped()) throw new DeviceWiped();
    stop?.throwIfAborted();
    const binary = ArrayBuffer.isView(body);
    const bytes = body === undefined ? new Uint8Array() : binary ? body as Uint8Array : new TextEncoder().encode(JSON.stringify(body));
    const signed = Object.fromEntries(Object.entries(extra).filter(([name]) => ['content-range', 'if-match', 'kydrive-vault-intent'].includes(name.toLowerCase())));
    const headers = this.b.call<Record<string, string>>('sign', { Origin: this.origin, Method: method, Path: path, Body: toBase64(bytes), Headers: signed });
    if (body !== undefined) headers['Content-Type'] = binary ? 'application/octet-stream' : 'application/json';
    const own = stop && new AbortController(), end = () => own?.abort();
    stop?.addEventListener('abort', end);
    const r = await fetch(path, { method, headers: { ...headers, ...extra }, body: body === undefined ? undefined : bytes as Uint8Array<ArrayBuffer>, credentials: 'omit', cache: 'no-store', redirect: 'error', ...(own && { signal: own.signal }) });
    if (r.status === 401) stop?.removeEventListener('abort', end);
    // A hosted browser revoked with a wipe forgets everything it holds before the caller sees the
    // refusal. The keyring restores the key on a later approved link. Self-hosted keeps its key,
    // which may be the only copy, and device_wipe_pending waits for the wipe to be confirmed.
    if (r.status === 401 && this.keys) {
      const v: unknown = await r.clone().json().catch(() => null);
      if (record(v) && v.error === 'device_revoked' && v.wipe === true) { this.wipeLocal(); throw new DeviceWiped(); }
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
    void forgetAll();
    void this.held.forget(this.user).catch(() => {});
    const exact = [keyName, localName, pendingName, pinName, verifiedName, deviceName, counterName, seenName, generationName].map(name => name(this.user));
    const prefixes = [headName(this.user, ''), feedName(this.user, ''), reducedName(this.user, ''), archiveName(this.user, 0).replace(/0$/, ''), ...ROLLBACK_PREFIXES.map(p => `${p}${this.user}:`)];
    for (let i = localStorage.length - 1; i >= 0; i--) {
      const k = localStorage.key(i);
      if (k !== null && (exact.includes(k) || prefixes.some(p => k.startsWith(p)))) localStorage.removeItem(k);
    }
  }
  async api(method: string, path: string, body?: unknown, extra?: Record<string, string>, stop?: AbortSignal): Promise<unknown> { return response(await this.request(method, path, body, extra, stop)); }

  // link makes this browser a vault device of the signed-in account through the PKCE approval
  // (approve posts /api/devices/approve, with step-up) and reports whether a key is enrolled.
  async link(approve: (request: Record<string, string>) => Promise<unknown>): Promise<'new' | 'existing'> {
    // A wiped account never links again on this page: no approval, no device key in the WebAssembly.
    if (this.isWiped()) throw new DeviceWiped();
    const verifier = b64url(crypto.getRandomValues(new Uint8Array(32)));
    const challenge = b64url(new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier))));
    const state = crypto.randomUUID(), redirect = this.origin + '/';
    const v = await approve({ redirect, challenge, state, name: 'Web browser', platform: 'vault-browser' });
    if (!record(v) || typeof v.redirect !== 'string' || !v.redirect.startsWith(redirect + '?')) throw new Error('Unexpected server response.');
    const query = new URL(v.redirect).searchParams, code = query.get('code');
    if (!code || query.get('state') !== state) throw new Error('Unexpected server response.');
    const publicKey = this.b.call<string>('device');
    const account = await response(await fetch('/api/vault-browser/token', { method: 'POST', body: new URLSearchParams({ code, verifier, publicKey }), credentials: 'omit', redirect: 'error' }));
    if (this.b.call<string>('link', account) !== this.user) throw new Error('This browser was linked to another account.');
    await this.held.allow(this.user).catch(() => {});
    const existing = await this.request('GET', `/api/vault-keys/${encodeURIComponent(this.user)}`);
    if (existing.status === 404) return 'new';
    await response(existing);
    return 'existing';
  }

  // createKey makes the account's key, keeps it sealed under the passphrase in this browser,
  // enrolls its public half and registers a recovery key, which it returns to show once.
  async createKey(passphrase: string): Promise<string | null> {
    if (passphrase.length < 12) throw new Error('Choose a passphrase of at least 12 characters.');
    const sealed = this.b.call<string>('createKey', passphrase);
    localStorage.setItem(pendingName(this.user), '1'); // first: a key without it would never get a recovery key
    localStorage.setItem(keyName(this.user), sealed);
    this.unlocked = true;
    await this.enroll();
    return this.registerRecovery();
  }

  // enroll publishes the key's public half unless the server already holds it, so an
  // enrollment cut short is finished by the next unlock.
  private async enroll() {
    const key = this.b.call<Key>('publicKey');
    const current = await this.request('GET', `/api/vault-keys/${encodeURIComponent(this.user)}`);
    if (current.status === 404) await this.api('PUT', '/api/vault-keys', key);
    else await response(current);
    await this.checkEnrolled(key);
  }

  // registerRecovery keeps the new recovery key and its exact registration, sealed to the
  // account's key, until the server acknowledges it: a reply lost after the commit resumes with
  // the same key on the next unlock (the server takes the same registration again). Without a keyring,
  // which holds it, it stays here until the person confirms that they saved it (recoverySaved), so a
  // reload before that shows it again. null: another device has registered a newer one since,
  // or the server can't take it now and may not have it any more, so there is nothing to confirm yet.
  private async registerRecovery(): Promise<string | null> {
    const pending = localStorage.getItem(pendingName(this.user)), sent = pending?.startsWith(SENT) ?? false;
    const sealed = sent ? pending!.slice(SENT.length) : pending === '1' ? null : pending;
    const made = this.b.call<{ recovery: string; upload: unknown; sealed: string }>('recoveryCreate', { Sealed: sealed });
    if (typeof made.sealed !== 'string' || !made.sealed) throw invalid();
    if (!sent) localStorage.setItem(pendingName(this.user), made.sealed);
    const upload = this.keys ? { ...(made.upload as object), keyring_envelope: toBase64(await this.keys.seal('recovery', new TextEncoder().encode(made.recovery))) } : made.upload;
    try { await this.api('POST', '/api/vault-recovery', upload); } catch (e) {
      if (!sent || !(e instanceof HttpError)) throw e;
      if (e.status === 429) return await this.serverHasRecovery(made.upload) ? made.recovery : null; // too many reloads
      if (e.status !== 409) throw e;
      this.recoverySaved();
      return null;
    }
    if (this.keys) this.recoverySaved();
    else try { localStorage.setItem(pendingName(this.user), SENT + made.sealed); } catch { /* storage full: it stays as not sent */ }
    return made.recovery;
  }
  // serverHasRecovery is true only if the server holds exactly this registration: one that was
  // restored from a backup may have lost it.
  private async serverHasRecovery(upload: unknown): Promise<boolean> {
    const has = await this.api('GET', '/api/vault-recovery').catch(() => null);
    return record(has) && record(upload) && JSON.stringify([has.record, has.copy]) === JSON.stringify([upload.record, upload.copy]);
  }
  // recoverySaved forgets the recovery key here once the person has it.
  recoverySaved() { localStorage.removeItem(pendingName(this.user)); }

  private async checkEnrolled(key: Key) {
    const enrolled = await this.api('GET', `/api/vault-keys/${encodeURIComponent(this.user)}`);
    if (!isKey(enrolled) || enrolled.recipient !== key.recipient || enrolled.signing !== key.signing) throw new Error('The enrolled encryption key does not match this browser.');
  }

  // unlock opens the sealed key for this page; it returns a recovery key to show when registering one
  // failed earlier or the person has not confirmed it.
  async unlock(passphrase: string): Promise<string | null> {
    const sealed = localStorage.getItem(keyName(this.user));
    if (!sealed) throw new Error('This browser has no encryption key.');
    if (this.b.call<string>('unlock', { Passphrase: passphrase, Sealed: sealed }) !== this.user) throw new Error('This browser key belongs to another account.');
    this.unlocked = true;
    if (!localStorage.getItem(pendingName(this.user))) return null;
    return this.register();
  }
  // register enrols this browser's key, unless the server has it, and its recovery key.
  private async register(): Promise<string | null> { await this.enroll(); return this.registerRecovery(); }

  // restore opens the account's key on a newly linked browser with the recovery key.
  async restore(recovery: string, passphrase: string): Promise<void> {
    await this.restoreFrom(await this.api('GET', '/api/vault-recovery'), recovery, passphrase);
  }

  private async restoreFrom(copy: unknown, recovery: string, passphrase: string): Promise<void> {
    localStorage.setItem(keyName(this.user), await this.restoreSealed(copy, recovery, passphrase));
    this.recoverySaved(); // they just used it
    this.unlocked = true;
  }
  // restoreSealed opens the recovery copy, checks the account and the enrolled key, and returns the
  // sealed key without storing anything.
  private async restoreSealed(copy: unknown, recovery: string, passphrase: string): Promise<string> {
    if (passphrase.length < 12) throw new Error('Choose a passphrase of at least 12 characters.');
    const sealed = this.b.call<string>('recoveryRestore', { Recovery: recovery.trim(), Upload: copy, Passphrase: passphrase });
    if (this.b.call<string>('unlock', { Passphrase: passphrase, Sealed: sealed }) !== this.user) throw new Error('The recovery key belongs to another account.');
    await this.checkEnrolled(this.b.call<Key>('publicKey'));
    return sealed;
  }

  // The hosted key flows. This browser's sealed key still uses the WebAssembly's passphrase seal, but the
  // passphrase is 32 random bytes that only a keyring envelope holds, so the keyring key opens it.
  private async localSecret(): Promise<string> {
    const secret = b64url(crypto.getRandomValues(new Uint8Array(32)));
    localStorage.setItem(localName(this.user), toBase64(await this.wrap().seal('local', new TextEncoder().encode(secret))));
    return secret;
  }
  private wrap(): Wrap { if (!this.keys) throw new Error('The keyring key is not available.'); return this.keys; }

  // createKeyHosted makes the account's key and registers its recovery identity under the keyring key.
  async createKeyHosted(): Promise<void> { await this.createKey(await this.localSecret()); }

  // A browser set up before the keyring has a passphrase-sealed key and no envelope: it opens once
  // with that passphrase, which the keyring then keeps (adoptPassphrase) so it is asked for no more.
  needsPassphrase(): boolean { return this.hasKey() && localStorage.getItem(localName(this.user)) === null; }
  async adoptPassphrase(passphrase: string): Promise<string | null> {
    const recovery = await this.unlock(passphrase);
    localStorage.setItem(localName(this.user), toBase64(await this.wrap().seal('local', new TextEncoder().encode(passphrase))));
    return recovery;
  }

  // unlockHosted opens this browser's sealed key with the secret its keyring envelope holds.
  async unlockHosted(): Promise<void> {
    const env = localStorage.getItem(localName(this.user));
    if (!env) throw new Error('This browser has no encryption key.');
    await this.unlock(new TextDecoder().decode(await this.wrap().open('local', fromBase64(env))));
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
    this.unlocked = true;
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
    return new TextDecoder().decode(await this.wrap().open('recovery', env));
  }

  // relinkKept links this browser again after the server forgot it (a restore), and keeps the
  // account's key saved here. A server that lost the key too gets the same one, with a new recovery
  // key, which it returns to show once. Nothing saved here changes before the key opened and is
  // the one the server holds, if it holds one.
  async relinkKept(approve: (request: Record<string, string>) => Promise<unknown>, passphrase: string): Promise<string | null> {
    const sealed = localStorage.getItem(keyName(this.user));
    if (!sealed || this.b.call<string>('unlock', { Passphrase: passphrase, Sealed: sealed }) !== this.user) throw new Error('This browser has no encryption key.');
    this.lock();
    const enrolled = await this.link(approve);
    return this.keep(enrolled, this.b.call<string>('keepKey', { Passphrase: passphrase, Sealed: sealed }));
  }
  private async keep(enrolled: 'new' | 'existing', kept: string): Promise<string | null> {
    if (enrolled === 'existing') await this.checkEnrolled(this.b.call<Key>('publicKey'));
    // The mark first: with full storage, a key saved without it would never reach the server.
    if (enrolled === 'new' && !localStorage.getItem(pendingName(this.user))) localStorage.setItem(pendingName(this.user), '1');
    localStorage.setItem(keyName(this.user), kept);
    this.unlocked = true;
    return localStorage.getItem(pendingName(this.user)) ? this.register() : null;
  }

  // relinkOnce allows one relinkHosted per page, so a server that keeps refusing shows its error.
  private relinked = false;
  relinkOnce(): boolean { if (this.relinked) return false; this.relinked = true; return true; }

  // relinkHosted replaces a linked device the server no longer knows (a rebuilt server, a removed
  // device): it links this browser again, then restores the account key from the keyring-held
  // recovery copy. When the server holds no key, it gets the one saved here (keptHosted), or a new
  // one if that does not open. Hosted only. The old local key
  // is never deleted unless the server's copy has been restored: on restore it is replaced only
  // once the recovery copy opened, the account and the enrolled key matched and the new key is
  // stored (restoreStaged); before a new key is made it is archived (archiveDevice), so
  // a key whose only copy is this browser is kept either way.
  async relinkHosted(approve: (request: Record<string, string>) => Promise<unknown>): Promise<void> {
    this.wrap();
    this.lock();
    if (await this.link(approve) === 'new') {
      const kept = await this.keptHosted();
      if (kept) { await this.keep('new', kept); return; }
      this.archiveDevice();
      // The key this browser pinned for its own account is the one being replaced.
      const p = this.pins(); delete p.keys[this.user]; this.savePins(p);
      await this.createKeyHosted();
      return;
    }
    const copy = await this.api('GET', '/api/vault-recovery');
    await this.restoreStaged(copy, await this.keyringRecovery(copy));
  }
  // keptHosted is this browser's key sealed again for its new link, or null when it does not open.
  private async keptHosted(): Promise<string | null> {
    const sealed = localStorage.getItem(keyName(this.user)), env = localStorage.getItem(localName(this.user));
    if (!sealed || !env) return null;
    try {
      const secret = new TextDecoder().decode(await this.wrap().open('local', fromBase64(env)));
      return this.b.call<string>('keepKey', { Passphrase: secret, Sealed: sealed });
    } catch { return null; }
  }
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
    if (p.keys[user] && p.keys[user] !== fp) throw new PinChanged(`The encryption key of account ${user} is not the one this browser saw before. Someone may be trying to read these files. Continue only if that person told you they reset their key.`, 'key', user);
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

  // forgetPin drops a changed pin after the user confirmed the change out of band.
  forgetPin(kind: 'vault' | 'key', id: string) { const p = this.pins(); if (kind === 'vault') delete p.vaults[id]; else delete p.keys[id]; this.savePins(p); }

  private witnessPath(log: string) { return `/api/vault-witness/${encodeURIComponent(log)}`; }
  private async checkpoint(log: string, stop?: AbortSignal): Promise<Checkpoint> { const v = await this.api('GET', this.witnessPath(log), undefined, undefined, stop); if (!isCheckpoint(v)) throw invalid(); return v; }

  // known is the witness's checkpoint of log, null when it has none.
  private async known(log: string, stop?: AbortSignal): Promise<Checkpoint | null> {
    const r = await this.request('GET', this.witnessPath(log), undefined, undefined, stop);
    if (r.status === 404) return null;
    const cp = await response(r);
    if (!isCheckpoint(cp)) throw invalid();
    return cp;
  }

  // forward gives the witness the receipts it has not seen; another member may have sent them.
  private async forward(log: string, receipts: Receipt[]) {
    const current = await this.request('GET', this.witnessPath(log));
    const seen = current.status === 404 ? 0 : (await response(current) as Checkpoint).head.sequence;
    const needed = receipts.filter(r => r.link.sequence > seen);
    for (let i = 0; i < needed.length; i += 32) {
      const r = await this.request('POST', this.witnessPath(log), needed.slice(i, i + 32));
      if (r.status === 409) break;
      await response(r);
    }
  }

  private async commit(vault: string, rec: unknown) {
    const receipt = await this.api('POST', `/api/vaults/${vault}/records`, rec);
    if (!record(receipt) || typeof receipt.log !== 'string') throw invalid();
    await this.forward(receipt.log, [receipt as Receipt]);
  }

  // createWorkspaceVault creates a vault this account manages and binds it to the empty workspace.
  // Before anything is created it reads the account's record live: one already holding its limit
  // of vaults refuses, since the new vault could never be recorded or opened.
  async createWorkspaceVault(workspace: string): Promise<string> {
    this.close();
    const rec = this.b.call<VaultRecord>('createVault', { Kind: 'workspace' });
    const owner = this.b.call<Pin>('identity');
    await this.roomForVault(rec.vault, owner);
    await this.commit(rec.vault, rec);
    const p = this.pins();
    p.vaults[rec.vault] = owner;
    this.savePins(p);
    await this.api('PUT', `/api/vaults/${rec.vault}/workspace`, { workspace });
    return rec.vault;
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
  // the folder opens.
  async folderName(f: PeopleFolder): Promise<string> {
    const pin = this.headPin(f.id), pinned = this.pins().vaults[f.id];
    const read = (h: History<VaultRecord, Key>) => this.b.call<string>('folderName', { Invite: { vault: f.id, owner: pinned ?? founderOf(h.records[0]) },
      Records: h.records, Keys: h.keys, Recovery: h.recovery, Pin: pin, FirstOpen: pin === null, Name: f.sealed });
    let name = '';
    const held = await this.held.get(this.user, f.id).catch(() => null) as History<VaultRecord, Key> | null | undefined;
    try { if (held) name = read(held); } catch { /* it lacks the newest records */ }
    if (!name) try {
      const { records } = await this.readRecords(f.id);
      name = read({ records, ...await this.readKeys(records) });
    } catch (e) { if (e instanceof DeviceWiped || e instanceof HttpError && e.status === 401) throw e; }
    this.names.set(f.id, { sealed: JSON.stringify(f.sealed), name });
    return name;
  }

  // createPeopleFolder makes a folder that people share and returns its ID. kept is for asking again
  // after a try without an answer: it is sent as it was made, so there is never a second folder.
  async createPeopleFolder(name: string, kept: { made?: Made }): Promise<string> {
    const owner = this.b.call<Pin>('identity');
    const made = kept.made ??= this.b.call<Made>('createPeopleFolder', { Name: name }), vault = made.record.vault;
    try {
      await this.roomForVault(vault, owner, true);
      const receipt = await this.api('POST', PEOPLE, made);
      if (!record(receipt) || typeof receipt.log !== 'string') throw invalid();
      await this.forward(receipt.log, [receipt as Receipt]).catch(() => {}); // opening it does that again
    } catch (e) {
      if (!unanswered(e)) kept.made = undefined;
      throw e;
    }
    const p = this.pins();
    p.vaults[vault] = owner;
    this.savePins(p);
    return vault;
  }

  // renamePeopleFolder signs a new name for the open folder.
  async renamePeopleFolder(name: string): Promise<void> {
    const { vault } = this.need();
    for (let tries = 0; ; tries++) {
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

  // folderMembers are the open folder's members and whether each still has a place in it.
  async folderMembers(): Promise<FolderMember[]> {
    const { vault } = this.need(), v = await this.api('GET', `${PEOPLE}/${vault}/members`);
    if (!record(v) || !Array.isArray(v.members) || !v.members.every(m => record(m) && ['user_id', 'name', 'address', 'role', 'state'].every(k => typeof m[k] === 'string'))) throw invalid();
    return v.members as FolderMember[];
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
      const already = members.find(m => m.user === who.user);
      if (already) { if (already.fingerprint !== who.fingerprint) throw changed(); return null; }
      const now = await this.enrolled(who.user);
      if (now?.fp !== who.fingerprint) throw changed();
      if ((this.pins().keys[who.user] ?? now.fp) !== now.fp) throw new Error(otherKey(who.name));
      return { Action: 'add', Target: { user: who.user, fingerprint: now.fp }, Key: now.key, Role: who.role, Clicked: who.fingerprint };
    }, settled);
    this.invite(this.invited().filter(i => i.user !== who.user));
  }

  // setFolderRole changes what a member may do; shown is the member with the key the manager saw.
  async setFolderRole(shown: Member, role: string): Promise<void> {
    await this.changePeople(async members => {
      const now = members.find(m => m.user === shown.user);
      if (!now) throw new Error('This person is no longer in the folder.');
      if (now.role === role) return null;
      if (now.fingerprint !== shown.fingerprint || now.role !== shown.role) throw new Error('This person\'s key or role changed meanwhile. Look again and repeat it if you still want to.');
      return { Action: 'role', Target: { user: now.user, fingerprint: now.fingerprint }, Role: role, Clicked: shown.fingerprint };
    }, true);
  }

  // removePerson takes somebody out: the server stores the new key they don't get with it.
  async removePerson(user: string, settled = true): Promise<void> {
    await this.changePeople(async members => {
      const now = members.find(m => m.user === user);
      return now ? { Action: 'remove', Target: { user, fingerprint: now.fingerprint } } : null;
    }, settled);
  }

  // removeGone, run by a manager without a question, takes out everyone who left the folder or whose
  // account was erased, one record each. Writing goes on after the last one.
  async removeGone(): Promise<void> {
    if (!this.people() || this.role() !== 'manager') return;
    const { vault } = this.need(), gone = (await this.folderMembers()).filter(isGone);
    try { for (const m of gone) await this.removePerson(m.user_id, false); } finally { await this.openAgain(vault); }
  }

  // openAgain opens the folder again after changes of its members, with its files checked.
  async openAgain(vault: string): Promise<void> {
    if (this.active?.vault !== vault) await this.open(vault);
    if (this.checked !== vault) await this.loadTree();
  }

  // changePeople signs one change of the open folder's members, which next makes from the members
  // it holds now, or null when there is nothing left to do. When somebody else's change came first the
  // history is read again and next decides anew; what was signed before is never sent again.
  // It returns once the witness has signed the new list, with the files checked again.
  private async changePeople(next: (members: Member[]) => Promise<Record<string, unknown> | null>, settled: boolean): Promise<void> {
    const { vault } = this.need();
    const signed = async () => {
      for (let tries = 0; ; tries++) {
        if (!this.people()) throw new VaultRefused(REFUSED);
        if (this.role() !== 'manager') throw new Error(NOT_MANAGER);
        const change = await next(this.need(vault).state.members);
        if (!change) return;
        // A restored server takes no change of the members before it knows that it has the newest list.
        if (this.pending.membership) await this.replayUnchanged(await this.fresh());
        let stored = false;
        try { await this.api('POST', `/api/vaults/${vault}/records`, this.b.call('changeMembership', change)); stored = true; } catch (e) {
          if (!unanswered(e) && !(e instanceof HttpError && e.status === 409)) throw e;
          if (tries === 2) throw unanswered(e) ? e : new Error(CHANGING);
        }
        // Opening it gives the witness the new record and asks for its signature.
        try { await this.open(vault); } catch (e) { throw stored && unanswered(e) ? new Unconfirmed() : e; }
        if (stored) return;
      }
    };
    return this.saved(async () => {
      try { await signed(); } catch (e) {
        // A refused change leaves the page the folder as it is, unless that can't be shown either.
        try { if (settled) await this.openAgain(vault); } catch (at) { if (!unanswered(at)) throw at; }
        throw e;
      }
      if (settled) await this.openAgain(vault);
    });
  }

  // invite keeps who was chosen for the open folder and isn't in it yet, sealed; invited reads it.
  invite(list: Invite[]) {
    const { vault } = this.need(), name = invitedName(this.user, vault);
    if (!list.length) { localStorage.removeItem(name); return; }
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
  private async roomForVault(vault: string, owner: Pin, people = false) {
    this.identityOrigin();
    const seen = this.seenRecord();
    const config = { device: this.deviceId(), invite: { vault, owner }, keys: {}, recovery: {}, witness_key: this.config.witness_key,
      seen_witness_key: this.config.seen_witness_key ?? '', deployment: this.config.deployment ?? '', notice_keys: this.config.notice_keys ?? [] };
    this.failure = null;
    let u: { code: string; vaults: number; limits: Limits };
    try {
      u = await this.recordLocked(() => this.b.wait('rollbackUsage', { Config: config, Acknowledge: [] }, this.transport(vault, seen)));
    } catch (e) {
      if (this.isWiped()) throw new DeviceWiped();
      throw this.failure ?? e;
    }
    if (u.code === 'too_many_vaults') throw new VaultRefused((people ? FOLDER_LIMIT : tooManyVaults)(u.limits.max_vaults));
    if (u.code === 'seen_refused') throw new SeenRefused(REFUSALS.seen_refused);
    if (u.code !== 'ok') throw new VaultRefused(REFUSALS[u.code] ?? REFUSED);
  }

  close() { this.b.call('closeVault'); this.active = undefined; this.verified = this.checked = ''; }

  // open verifies the vault's whole signed history from its pinned founder, gets the witness
  // a checkpoint of its head and opens it at that checkpoint.
  // open reads and verifies the vault's history under the vault's Web Lock: it saves the
  // membership floor the device's checks save too, so another tab never lowers it.
  async open(vault: string): Promise<State> { this.identityOrigin(); return this.locked(vault, () => this.openHistory(vault)); }

  // Records only this browser still holds, because the server was restored from a backup, take the
  // place of the server's shorter history, and the server gets them back (giveBack). retried: the
  // history was read a second time, because another device may have changed it since the first.
  private async openHistory(vault: string, retried = false): Promise<State> {
    this.close();
    const read = await this.readRecords(vault), { receipts, head } = read;
    let records = read.records;
    this.pending.membership = read.restored;
    const held = await this.held.get(this.user, vault).catch(() => null) as History<VaultRecord, Key> | null | undefined;
    const lost = held && held.records.length > records.length ? held : null;
    if (lost) records = lost.records;
    const pins = this.pins(), founder = founderOf(records[0]);
    const owner = pins.vaults[vault] ?? founder;
    if (owner.user !== founder.user || owner.fingerprint !== founder.fingerprint) throw new PinChanged('This workspace\'s encrypted history no longer starts from the key this browser saw first. Someone may have replaced it. Do not add files here; tell your administrator.', 'vault', vault);
    const { keys, recovery } = lost ?? await this.readKeys(records, held);
    // Pin: the WebAssembly refuses a history without the head this browser saw last, whatever
    // a restored or dishonest witness signs (docs/superpowers/specs/2026-12-06-vault-witness-rollback.md).
    const pinned = () => { const pin = this.headPin(vault); return { Pin: pin, FirstOpen: pin === null }; };
    const input = { Invite: { vault, owner }, Records: records, Keys: keys, Recovery: recovery, WitnessKey: this.config.witness_key };
    const verified = this.b.call<Head>('verifyHistory', { ...input, ...pinned() });
    if (verified.log !== head.log || !lost && (verified.hash !== head.hash || verified.sequence !== head.sequence)) throw new Error('The vault head does not match its verified history.');
    await this.forward(head.log, receipts);
    const checkpoint = await this.checkpoint(head.log);
    // Members changed since the records were read, or in changes a restore lost: reading again tells.
    if (checkpoint.head.sequence > verified.sequence) {
      if (!retried) return this.openHistory(vault, true);
      throw new VaultRefused(MEMBERS_CHANGED);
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
    this.active = { vault, checkpoint, state, records, keys, recovery, owner };
    if (lost) {
      if (await this.giveBack(vault, head)) { this.pending.membership = false; return state; }
      if (!retried) return this.openHistory(vault, true);
      this.close();
      throw new VaultRefused(MEMBERS_OLDER);
    }
    if (records.length > (held?.records.length ?? 0)) await this.held.put(this.user, vault, { records, keys, recovery }).catch(() => {});
    return state;
  }

  // readRecords reads the vault's signed records and the server's receipts for them; restored is
  // what the server says of its list of members.
  private async readRecords(vault: string): Promise<{ records: VaultRecord[]; receipts: Receipt[]; head: Head; restored: boolean }> {
    const records: VaultRecord[] = [], receipts: Receipt[] = [];
    for (;;) {
      const page = await this.api('GET', `/api/vaults/${vault}/records${records.length ? `?after=${records.length}` : ''}`)
        .catch(e => { throw e instanceof HttpError && e.status === 404 ? new VaultRefused(NOT_LISTED) : e; });
      if (!record(page) || !Array.isArray(page.records) || !page.records.length || !Array.isArray(page.receipts) || page.receipts.length !== page.records.length || !record(page.head) || records.length > 4096) throw new Error('Invalid vault history page');
      records.push(...page.records as VaultRecord[]);
      receipts.push(...page.receipts as Receipt[]);
      const head = page.head as Head;
      if (records.length >= head.sequence) return { records, receipts, head, restored: page.restored === true };
    }
  }

  // readKeys reads the public key of everyone the records ever named, from held when the server
  // no longer has one, with the recovery chains that prove a replaced key.
  private async readKeys(records: VaultRecord[], held?: History<VaultRecord, Key> | null): Promise<{ keys: Record<string, Key>; recovery: Record<string, unknown[]> }> {
    const keys: Record<string, Key> = {}, recovery: Record<string, unknown[]> = {};
    for (const user of new Set(records.flatMap(r => r.state.members.map(m => m.user)))) {
      const r = await this.request('GET', `/api/vault-keys/${encodeURIComponent(user)}`);
      if (r.status === 404 && !held?.keys[user]) throw new VaultRefused(KEY_LOST);
      const k = r.status === 404 ? held!.keys[user] : await response(r);
      if (!isKey(k)) throw invalid();
      keys[user] = k;
      // A member whose key was replaced is pinned in older records by an earlier key: their
      // public recovery chain, from the first key the log pins, proves the replacement.
      const pinned = records.flatMap(r => r.state.members.filter(m => m.user === user).map(m => m.fingerprint));
      const current = await fingerprint(k);
      if (pinned.some(fp => fp !== current)) recovery[user] = await this.recoveryChain(user, pinned[0]);
    }
    return { keys, recovery };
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
  lock() { this.locks++; this.b.call('lock'); this.unlocked = false; this.active = undefined; this.verified = this.checked = ''; this.seenToken.tokenSHA256 = ''; this.seenToken.sub = ''; }

  // recall gives the WebAssembly the history this browser stored of the open vault, for the next
  // check to continue. One it can't use is dropped, and that check reads all of the feed.
  private async recall(vault: string) {
    const bytes = await stored(this.user, vault);
    this.remembered = null;
    if (!bytes || this.active?.vault !== vault) return;
    try {
      this.b.history(vault, this.deviceId(), bytes);
      this.remembered = { vault, after: this.b.call<FeedFrom>('treeKept').after };
    } catch { await forget(this.user, vault); }
  }

  // remember stores the history a passed check verified, once the page has shown its files, unless
  // the one stored lacks little of it: what it lacks is read and verified at the next opening.
  private remember(vault: string) {
    const lacking = () => {
      const kept = this.active?.vault === vault ? this.b.call<FeedFrom | null>('treeKept') : null;
      const had = this.remembered?.vault === vault && !this.readWhole ? this.remembered.after : -Infinity;
      return kept && kept.after - had >= Math.max(64, kept.after / 16) ? kept.after : null;
    };
    if (this.remembering || lacking() === null) return;
    this.remembering = true;
    setTimeout(() => {
      this.remembering = false;
      const after = lacking(), locks = this.locks;
      if (after === null) return;
      let bytes: Uint8Array;
      try { bytes = this.b.history(vault, this.deviceId(), null); } catch { return; } // a check is running: the next one stores it
      this.remembered = { vault, after };
      this.readWhole = false;
      void store(this.user, vault, bytes, () => this.locks === locks);
    }, REMEMBER_MS);
  }

  // isSaving is true while a write or an upload is under way: leaving the page then could lose it
  // (an upload whose item is not yet placed), so EncryptedDrive asks before the page unloads.
  isSaving(): boolean { return this.saving > 0; }
  onSaving(listener: (saving: boolean) => void): () => void { this.savingListeners.add(listener); return () => { this.savingListeners.delete(listener); }; }
  private async saved<T>(work: () => Promise<T>): Promise<T> {
    if (this.saving++ === 0) for (const l of this.savingListeners) l(true);
    try { return await work(); } finally { if (--this.saving === 0) for (const l of this.savingListeners) l(false); }
  }

  // fresh asks the witness for its newest checkpoint and has the WebAssembly verify it. A
  // checkpoint of a newer membership head (another manager changed the members) reopens the
  // vault, verifying the new records, and reloads the tree.
  private async fresh(): Promise<Checkpoint> {
    const active = this.need();
    const cp = await this.checkpoint(active.checkpoint.head.log);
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
    try { this.b.call('refreshCheckpoint', cp); } catch { this.uncheck(vault); throw new VaultRefused(REFUSED); }
  }

  // uncheck drops the verified tree: nothing is listed or signed until a check passes.
  private uncheck(vault: string) {
    this.verified = this.checked = '';
    this.b.call('treeReset', { Vault: vault });
  }

  // refresh picks up membership and tree changes made elsewhere.
  async refresh() { await this.fresh(); await this.sync(); }

  // reconcile, run by a manager, makes the vault's members match the workspace's: it removes
  // whoever is not entitled, changes roles (both rotate the key) and adds entitled people with
  // enrolled keys. Erased accounts come out first, one record each: until then the server takes no
  // other new key, since it would be wrapped for them too.
  // It returns the people still waiting to set up encryption. After a restore the workspace's list is
  // that of the backup: it gives nobody back what a record that the restore lost (replayed) took away.
  // Those are undecided until a manager confirms one (again), or the workspace's list no longer says so.
  async reconcile(again?: Entitled): Promise<{ waiting: Entitled[]; undecided: Undecided[] }> {
    const { vault } = this.need();
    if (this.role() !== 'manager') return { waiting: [], undecided: [] };
    // The founder's signature says what the vault is for, never the server: into a folder that people
    // share, nobody is ever added from a list.
    if (this.b.call('vaultKind') !== 'workspace') throw new VaultRefused('The members of this folder are only changed by hand.');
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
  private async reopen(vault: string) { await this.open(vault); await this.loadTree(); }

  // loadTree and sync check the whole feed against every floor (rollback spec §4.3, §4.4): nothing
  // is listed or signed on the tree until the device confirmed and published it.
  // Any member of a folder that people share may first confirm that a restore lost no member change;
  // in a workspace a manager's check does (finishRestore).
  async loadTree() {
    if (this.pending.membership && this.people()) await this.replayUnchanged(await this.fresh());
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
  private seenRecord(): SeenRecord {
    return new SeenRecord(this.b, this.identityOrigin(), (method, path, body, extra) => this.request(method, path, body, extra),
      this.config.seen_witness_key ? (method, log, body) => this.request(method, `/api/vault-seen-witness/${encodeURIComponent(log)}`, body) : null, this.seenToken);
  }

  // deviceConfig is the device's own configuration (pkg/vaultclient/vaulttest Config); the
  // WebAssembly adds the account and its keys.
  private deviceConfig(vault: string) {
    const a = this.need(vault);
    return { device: this.deviceId(), invite: { vault, owner: a.owner }, keys: a.keys, recovery: a.recovery, witness_key: this.config.witness_key,
      seen_witness_key: this.config.seen_witness_key ?? '', deployment: this.config.deployment ?? '', notice_keys: this.config.notice_keys ?? [] };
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
          for (const [i, cp] of (await together(logs.map(l => this.known(l)))).entries()) this.newest.set(logs[i], cp);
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
        } catch (e) { if (e instanceof DeviceWiped || e instanceof HttpError && e.status === 401) throw e; return {}; }
      }),
      seenHeads: arg => {
        if (run?.early && !run.asked.length) {
          first = { members: this.membership(vault, run.stop), feed: this.feed(vault, from, run) };
          run.asked.push(first.members!, first.feed!);
          void Promise.allSettled(run.asked); // a failure is the device's to meet, when it asks
        }
        return seen.heads(arg);
      },
      seenCheckpoint: arg => seen.checkpoint(arg),
      putSeen: arg => { this.newest.clear(); return seen.put(arg); },
      notice: async () => JSON.stringify({ notice: this.offered }),
    };
  }

  // membership asks the witness for the members' newest checkpoint, which must be at the head the
  // open vault was verified at.
  private async membership(vault: string, stop?: AbortSignal) {
    const a = this.need(vault), asked = Date.now();
    const cp = await this.checkpoint(a.checkpoint.head.log, stop);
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
    const [heads, ...same] = await together<unknown>([together(given.map(([log]) => this.known(log))), seen.unmoved(), members]) as [(Checkpoint | null)[], boolean, boolean];
    if (!same.every(Boolean) || !given.every(([, cp], i) => sameCheckpoint(cp, heads[i]))) return false;
    // The device asked for every epoch in turn, then for the next one, which has none.
    // The device answers one that does not verify the same way (REFUSED).
    try { this.b.call('treeCheckFeed', { Pin: shown, Checkpoints: heads.slice(0, -1), NextUnknown: heads[heads.length - 1] === null }); } catch { throw new VaultRefused(REFUSED); }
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
    this.readWhole = true;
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

  // feedPage reads one page; next is where the following one starts, null after the last.
  private async feedPage(vault: string, after: number, stop?: AbortSignal): Promise<{ entries: unknown[]; next: number | null; pending: Pending }> {
    const page = await this.api('GET', `/api/vaults/${vault}/feed?after=${after}`, undefined, undefined, stop)
      .catch(e => { throw e instanceof HttpError && e.status === 409 ? new VaultRefused(RESTORE_CLOSED) : e; });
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
    const logs = [...lengths, 0].map((_, Epoch) => this.b.call<string>('treeFeedLog', { Epoch })), next = logs[lengths.length];
    this.feedLogs = logs;
    await together([
      (async () => { for (const [e, length] of lengths.entries()) await this.forwardFeed(e, logs[e], length, stop); })(),
      // An epoch the feed does not hold but the witness knows is a restart the server hides.
      this.known(next, stop).then(cp => { this.newest.set(next, cp); }),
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
      if (this.active?.vault === vault) this.uncheck(vault);
      // Whatever a refused feed was compared with, the next check starts from nothing stored.
      if (e instanceof VaultRefused && !(e instanceof NotRecorded) || e instanceof FeedRolledBack || e instanceof AckRequired) {
        this.remembered = null;
        await forget(this.user, vault);
      }
      throw e;
    }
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
      this.failure = null;
      const seen = this.seenRecord(), asked: Promise<unknown>[] = [], unused = new AbortController();
      // The device has its answer: what it did not use is stopped, however long it would take. A
      // wipe one of those requests was answered with counts like any other.
      const settled = async () => { unused.abort(); await Promise.allSettled(asked); if (this.isWiped()) throw new DeviceWiped(); };
      let r: Outcome;
      try {
        r = await this.recordLocked(async () => {
          const r = await this.b.wait<Outcome>('rollbackOpen', { Config: this.deviceConfig(vault), Acknowledge: this.acked?.vault === vault ? this.acked.hashes : [], Whole: ordered }, this.transport(vault, seen, { asked, stop: unused.signal, early: !ordered }));
          if (SHOWN.has(r.code) && r.shown) this.reportPin(seen);
          return r;
        });
      } catch (e) {
        await settled();
        if (this.failure instanceof Error && this.failure.message === MEMBERS_MOVED && attempt < 2) { await this.open(vault); continue; }
        if (this.failure instanceof Error && this.failure.message === RESTORE_MOVED && ++moved <= 4) { attempt--; continue; }
        throw this.failure ?? e;
      }
      await settled();
      // Another device's write between two of the early answers can look like a rollback. Only
      // answers asked for in order, with the whole feed, are believed when they refuse or ask to
      // acknowledge a restart, also the last that is behind. An unrecorded vault is one whose record had no answer,
      // whatever the order.
      const refused = r.code === 'behind' ? attempt > 0 : r.code !== 'unrecorded' && !(SHOWN.has(r.code) && r.shown);
      if (refused && !ordered && asked.length) { ordered = true; attempt--; continue; }
      if (r.code === 'behind' && attempt < 2) continue;
      if (SHOWN.has(r.code) && r.shown) {
        if (!await this.unmoved(vault, seen, r.shown)) {
          // This run saved its floors, so the next one no longer sees that it opened with none.
          if (r.reduced === true) this.markReduced(vault, r, false);
          if (++moved > 4) throw new Error(BUSY);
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
      await this.settle(vault, r, seen.full, seen.signInAgain);
      this.markReduced(vault, r, first);
      this.remember(vault);
      return;
    }
  }

  // settle shows what the device answered: files only when it showed a head. A held vault (a
  // cap, a full record, or a sign-in that ended) shows them read-only with its warning, and every
  // write is refused. full is the scope of a 409 seen_heads_full this check met. signIn (the
  // record answered sign_in_again) holds a shown vault, and closes an unrecorded one with
  // SignInAgain instead of a refusal.
  private async settle(vault: string, r: Outcome, full = '', signIn = false) {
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
    throw new (r.code === 'unrecorded' ? NotRecorded : VaultRefused)(REFUSALS[r.code] ?? REFUSED);
  }

  // markReduced keeps reduced assurance until the user opens: a shown head the device called
  // reduced is marked; a first open's own mark goes only when that open shows a head without it
  // (§7.6 case 4); any other mark, from an unanswered prompt or a check that stopped, still asks.
  private markReduced(vault: string, r: Outcome, first: boolean) {
    const mark = reducedName(this.user, vault);
    if (!(SHOWN.has(r.code) && r.shown)) return;
    if (r.reduced === true) localStorage.setItem(mark, 'reduced');
    else if (first && localStorage.getItem(mark) === 'first') localStorage.removeItem(mark);
    if (localStorage.getItem(mark) !== null) this.assured = { ...this.assured, reduced: true };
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
  // pin, and a lost one leaves the older pin, which keeps more entries, never fewer.
  private reportPin(seen: SeenRecord) {
    const raw = localStorage.getItem(seenName(this.user));
    if (!raw) return;
    const counter = Number(localStorage.getItem(counterName(this.user)) ?? '0') + 1;
    localStorage.setItem(counterName(this.user), String(counter));
    void seen.reportPin(this.deviceId(), counter, JSON.parse(raw) as SeenPin).catch(() => {});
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
  // (unmoved), so this proves no less.
  private async write<T>(vault: string, entry: (members: () => Promise<Checkpoint>) => Promise<Record<string, unknown>>, send: (header: string, members: () => Promise<Checkpoint>) => Promise<T>): Promise<T> {
    return this.saved(() => this.locked(vault, async () => {
      if (this.verified !== vault) await this.check();
      this.verified = '';
      if (this.unconfirmed()) throw new Error(RESTORE_READING); // without an intent that would stay cancelled
      const members = async () => Date.now() - this.membersAt < 30_000 ? this.need(vault).checkpoint : this.fresh();
      this.settled();
      const intent = this.b.call<Intent>('intentCreate', { Vault: vault, ...await entry(members) });
      localStorage.setItem(intent.key, intent.intent);
      try { return await send(intent.header, members); } finally { await this.check(); }
    }));
  }

  // settled refuses while the last check left an intent of this browser without an answer.
  private settled() {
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
    let newest: unknown = await this.known(log, stop);
    let after = isCheckpoint(newest) ? newest.head.sequence : 0;
    // Until the receipts run out, however long the feed (a first open after the upgrade forwards
    // all of it); every page must move past the last, so a server cannot keep this looping.
    while (after < length) {
      const v = await this.api('GET', `/api/vaults/${vault}/feed/receipts?epoch=${epoch}&after=${after}`, undefined, undefined, stop);
      if (!record(v) || !Array.isArray(v.receipts) || v.log !== log) throw invalid();
      if (!v.receipts.length) break;
      const next = (v.receipts[v.receipts.length - 1] as Receipt).link?.sequence;
      if (typeof next !== 'number' || !(next > after)) throw invalid();
      const r = await this.request('POST', this.witnessPath(log), v.receipts, undefined, stop);
      if (r.status === 409) return; // the witness holds a different, newer head: the check refuses
      newest = await response(r);
      after = next;
    }
    if (isCheckpoint(newest)) this.newest.set(log, newest);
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
    if (!manager && !people) { this.notice = RESTORE_PENDING; return; }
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

  // restoreNotice is shown above the files while a restore waits for a manager ('' when none).
  restoreNotice(): string { return this.notice; }

  // offer has the device sign a manager's restart (§5.1, §5.3): bound to notice, or, with none,
  // the discard restart. null when the device refuses it. It keeps the feed witness checkpoint
  // the device used, which the server checks too.
  private async offer(notice: Notice | null): Promise<RestoreOffer | null> {
    const { vault } = this.need();
    this.uncheck(vault);
    this.checkpoints.clear();
    this.failure = null;
    this.offered = notice;
    let r: Outcome;
    try { r = await this.recordLocked(() => this.b.wait<Outcome>('rollbackRestore', { Config: this.deviceConfig(vault) }, this.transport(vault, this.seenRecord()))); }
    catch (e) { if (this.isWiped()) throw new DeviceWiped(); throw this.failure ?? e; }
    finally { this.offered = null; }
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

  list(parent: string): Item[] {
    if (!this.checked) throw new Error(UNCHECKED);
    const items = this.b.call<unknown[]>('treeList', { Parent: parent });
    if (!Array.isArray(items) || !items.every(isItem)) throw invalid();
    return items;
  }

  // all lists every item that is not purged, folders before what they hold.
  all(): Item[] {
    const out: Item[] = [], queue = [''], seen = new Set<string>();
    while (queue.length) for (const it of this.list(queue.shift()!)) if (!seen.has(it.id)) { seen.add(it.id); out.push(it); if (it.kind === 'folder') queue.push(it.id); }
    return out;
  }

  // change signs a tree statement on the verified head and posts it as a write with its intent
  // (write); a stale head is re-read. No answer decides that it is saved, and a lost one not that it
  // isn't: the check that ends the write does, by the very statement that was signed.
  async change(input: TreeChange, expect?: string): Promise<void> {
    const { vault } = this.need(expect);
    for (let attempt = 0; ; attempt++) {
      let checkpoint: Checkpoint | undefined, op: unknown, lost: unknown;
      // In one hold of the lock: another check must not run before this one's tree is asked.
      const r = await this.locked(vault, async () => {
        const r = await this.write<Response | null>(vault, async members => {
          // Sign on the newest verified checkpoint: the statement and the checkpoint sent match.
          checkpoint = await members();
          op = this.b.call('treeChange', input);
          return { Op: op };
        }, header => this.request('POST', `/api/vaults/${vault}/items/${input.Item}`, { op, checkpoint }, { 'KyDrive-Vault-Intent': header }).catch(e => { lost = e; return null; }));
        if (this.b.call<boolean>('treeHoldsOp', op)) return null;
        this.settled();
        if (!r) throw lost;
        if (r.ok) throw new TypeError(NOT_THERE);
        return r;
      });
      if (!r) return;
      if (await isKeyChange(r)) throw new KeyChange();
      if (r.status === 409 && attempt < 2) { await this.reopen(vault); continue; }
      await response(r);
      return;
    }
  }

  // upload seals the file in slices into ciphertext held as Blob parts, sends it through a
  // resumable session and places it (a new file) or adds it as the next version (replace).
  // A 409 when the upload starts reopens the vault and seals again, under the current generation.
  // A stopped org pauses it (paused hears): it asks again every ORG_PAUSE and goes on where it
  // was. turn runs its work among the page's other work; while it waits it holds neither a turn
  // nor a lock, so whatever else the user does gets the server's refusal at once.
  // Once its version was sent an upload may be saved, whatever the answer was: a proxy's can come in
  // place of the server's. Sealed again it would be another file, so it goes on with what it sealed
  // until a check tells: a few times by itself (paused hears why), then in the next call with the
  // same kept. A refusal before that point starts over.
  async upload(target: string, parent: string, file: File, name: string, progress: (fraction: number) => void, replace?: Item, paused: (paused: boolean, why?: string) => void = () => {}, turn: (work: () => Promise<void>) => Promise<void> = work => work(), kept: Kept = {}): Promise<void> {
    let resealed = false, reopen = false, waited = false, waiting = false, checks = 0, keys = 0;
    const went = () => { if (waiting) { waiting = false; paused(false); } };
    return this.noted(target, kept, () => this.saved(async () => {
      for (;;) {
        const stops = this.stops;
        try {
          return await turn(async () => {
            if (this.active) { this.need(target); if (this.unconfirmed()) throw new Error(RESTORE_READING); }
            // An open the stop cut short, here or by the user, leaves no vault open.
            if (reopen || waited && !this.active) { await this.reopen(target); reopen = false; }
            const sending = kept.sending ??= await this.seal(target, file, progress, replace, kept);
            await this.send(target, sending, done => { went(); progress(0.5 + done / sending.manifest.size / 2); }, replace ? undefined : { parent, name }, replace ?? { parent, name });
            kept.sending = undefined;
          });
        } catch (e) {
          const s = kept.sending, maybe = !!s && (s.asked || s.saved);
          // Sealed for a key that is going: once there is a new one the file is sealed again, from the
          // original. A version that was saved before stays, and only its place is still to come.
          if (e instanceof KeyChange && keys++ < 5) {
            if (!s?.saved) kept.sending = undefined;
            reopen = waiting = true;
            paused(true, KEY_CHANGE);
            await turn(async () => { if (this.active) { this.need(target); await this.removeGone(); } });
            await this.keyChanged(target);
            continue;
          }
          if (e instanceof Sessionless) { kept.sending = undefined; continue; }
          if (e instanceof Stale && !resealed) { resealed = reopen = true; kept.sending = undefined; continue; }
          if (e instanceof DeviceWiped || e instanceof VaultChanged || this.stops === stops) {
            if (!maybe) kept.sending = undefined;
            if (!maybe || !unanswered(e)) throw e;
            if (checks === CHECK_AGAIN.length) throw new Error(MAYBE_SAVED);
            waited = waiting = true;
            paused(true, CHECKING);
            await pause(CHECK_AGAIN[checks++]);
            continue;
          }
        }
        waited = waiting = true;
        paused(true);
        await pause(ORG_PAUSE);
      }
    })).finally(went);
  }

  // keyChanged waits until a manager's browser made the folder's new key.
  private async keyChanged(vault: string) {
    while ((await this.peopleFolders()).some(f => f.id === vault && f.key_change)) await pause(KEY_PAUSE);
  }

  // noted holds a lock while a file goes into a folder that people share, so another tab doesn't take
  // the note of its upload (remind) for one that a closed page left.
  private async noted<T>(vault: string, kept: Kept, work: () => Promise<T>): Promise<T> {
    if (this.active?.vault !== vault || !this.people()) return work();
    kept.note ??= uploadName(this.user, vault) + crypto.randomUUID();
    return navigator.locks.request(kept.note, { mode: 'exclusive' }, work);
  }

  private async seal(target: string, file: File, progress: (fraction: number) => void, replace: Item | undefined, kept: Kept): Promise<Sending> {
    this.need(target);
    // Nothing is signed after a check that did not pass, such as the one that closed the file before.
    if (this.checked !== target) await this.sync();
    const id = replace?.id ?? crypto.randomUUID();
    await this.fresh(); // the manifest names the head of the newest verified checkpoint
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
    return { id, manifest: end.manifest, sealed, url: '', offset: 0, counted: true, asked: false, saved: false, note: kept.note };
  }

  // send uploads the ciphertext through a resumable session and completes it as a feed write,
  // then places a new file (place). A new file is placed in the same hold of the vault's lock as
  // its version's completion, right after the check that published it: until the item lands, a
  // reload would leave the version with no file in the folder. Every chunk but the last goes
  // before the lock is taken, so another tab waits at most for one chunk; the last goes while the
  // completion's first check runs, which then serves as that write's check. s holds how far it
  // came: a paused upload is sent again from there.
  private async send(vault: string, s: Sending, progress: (done: number) => void, place?: { parent: string; name: string }, about = place) {
    const size = s.manifest.size;
    if (s.asked) {
      await this.sync();
      this.landed(s);
      if (!s.saved) {
        // The server may have dropped the session with the cancelled intent. Until it says so itself
        // the upload stays as it is (asked).
        s.asked = true;
        if (await this.sessionGone(s.url, size)) throw new Sessionless();
        s.asked = false;
      }
    }
    if (!s.url && !s.saved) {
      const begun = await this.request('POST', `/api/vaults/${vault}/files/${s.id}/uploads`, undefined, { 'KyDrive-Vault-Revision': jsonHeader(s.manifest), 'KyDrive-Vault-Checkpoint': jsonHeader(await this.fresh()) });
      if (await isKeyChange(begun)) throw new KeyChange();
      if (begun.status === 409) throw new Stale();
      const start = await response(begun);
      if (!record(start)) throw invalid();
      if (start.committed === true) s.saved = true; // the check below decides
      else {
        if (typeof start.id !== 'string' || typeof start.received !== 'number') throw invalid();
        s.url = `/api/vault-uploads/${start.id}`;
        s.offset = start.received;
        // In a folder that people share a key change ends uploads: a page that closed says which file to choose again.
        if (about && this.people()) this.remind(vault, s, about);
      }
      progress(s.offset);
    }
    let failures = 0;
    const put = async (until: number) => { while (s.offset < until) {
      if (!s.sealed) throw new Sessionless();
      const end = Math.min(s.offset + CHUNK, size);
      const chunk = new Uint8Array(await s.sealed.slice(s.offset, end).arrayBuffer());
      let r: Response;
      try { r = await this.request('PUT', s.url, chunk, { 'Content-Range': `bytes ${s.offset}-${end - 1}/${size}` }); } catch (e) {
        if (e instanceof DeviceWiped || ++failures > 3) throw e;
        await pause(1000 * 2 ** failures);
        const at = await this.api('GET', s.url).catch(() => null);
        if (record(at) && typeof at.received === 'number') { s.offset = at.received; s.counted = true; }
        continue;
      }
      const resume = Number(r.headers.get('Upload-Offset'));
      if (r.status === 409 && r.headers.has('Upload-Offset') && Number.isSafeInteger(resume) && resume !== s.offset) { s.offset = resume; s.counted = false; continue; }
      if (await isKeyChange(r) || r.status === 404 && this.people()) throw new KeyChange();
      await response(r);
      s.offset = end; s.counted = true; failures = 0;
      progress(s.offset);
    } };
    if (!s.saved) await put(size - CHUNK);
    await this.locked(vault, async () => {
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
        const done = await this.write(vault, async () => ({ Revision: s.manifest }), async (header, members) => {
          const checkpoint = jsonHeader(await members());
          s.asked = true;
          if (place) this.remind(vault, s, place);
          if (s.offset === size && s.counted) s.sealed = undefined; // the server confirmed every part
          return this.request('POST', `${s.url}/complete`, undefined, { 'KyDrive-Vault-Checkpoint': checkpoint, 'KyDrive-Vault-Intent': header });
        });
        // The check that ends the write has passed: only what it found makes the answer a success or a refusal.
        this.landed(s);
        if (!s.saved) {
          s.asked = done.ok || done.status >= 500; // asked again (upload)
          if (await isKeyChange(done) || done.status === 404 && this.people()) throw new KeyChange();
          await response(done);
          throw new TypeError(NOT_THERE);
        }
      }
      // An earlier try, or another tab by the note, may have placed it.
      if (place && !this.all().some(i => i.id === s.id)) await this.change({ Action: 'create', Kind: 'file', Item: s.id, Parent: place.parent, Name: place.name }, vault);
      if (s.note) localStorage.removeItem(s.note);
    });
  }

  // remind notes where a new file belongs, sealed, before its version is saved: a page that closes
  // between that and placing it would leave the file in no folder, where nobody finds it. An upload
  // does not depend on it: without the note it only is as it was before there were any.
  private remind(vault: string, s: Sending, place: { parent: string; name: string }) {
    const note = s.note ?? uploadName(this.user, vault) + crypto.randomUUID();
    try {
      localStorage.setItem(note, this.b.call<string>('localSeal', { Vault: vault, Device: this.deviceId(), Note: JSON.stringify({ manifest: s.manifest, ...place }) }));
      s.note = note;
    } catch { /* no room */ }
  }

  // finishUploads places the files whose upload an earlier page of this browser left before it placed
  // them, and returns those it can't. Only a check that passes says what is saved and not placed, in
  // one hold of the lock with placing it: no file is placed twice, or beside the page that uploads it.
  async finishUploads(): Promise<Unplaced[]> {
    const { vault } = this.need(), prefix = uploadName(this.user, vault);
    const notes = Object.keys(localStorage).filter(k => k.startsWith(prefix));
    if (!notes.length) return [];
    return this.saved(() => this.locked(vault, async () => {
      await this.check();
      const left: Unplaced[] = [];
      // Nothing is written before the user opened the workspace, or while a change is unsettled.
      if (this.assured.held || this.assured.reduced) return left;
      for (const note of notes) {
        const u = this.reminded(vault, note);
        if (!u) { localStorage.removeItem(note); continue; }
        if (u.again) { if (await this.abandoned(note)) left.push(u); continue; }
        const there = u.parent === '' || this.all().some(i => i.id === u.parent && i.kind === 'folder' && i.state === 'live');
        if (!there || !this.canWrite()) { left.push(u); continue; }
        try { await this.placeUpload(u, u.parent); } catch (e) {
          if (e instanceof DeviceWiped) throw e;
          // Refused, or no answer: the file is as it was, and the workspace opens without it.
          if (this.checked !== vault) await this.check();
          left.push(u);
          if (this.assured.held) break;
        }
      }
      return left;
    }));
  }

  private canWrite(): boolean { return this.role() === 'editor' || this.role() === 'manager'; }

  // reminded is the upload a note is about while its version is saved and its file not placed.
  private reminded(vault: string, note: string): Unplaced | null {
    const sealed = localStorage.getItem(note);
    if (sealed === null) return null;
    let v: unknown;
    try { v = JSON.parse(this.b.call<string>('localOpen', { Vault: vault, Device: this.deviceId(), Sealed: sealed })); } catch { return null; }
    if (!record(v) || !record(v.manifest) || typeof v.manifest.file !== 'string' || typeof v.parent !== 'string' || typeof v.name !== 'string') return null;
    const id = v.manifest.file;
    if (!this.b.call<boolean>('treeHolds', v.manifest)) return this.people() ? { note, id, parent: v.parent, name: v.name, again: true } : null;
    return this.all().some(i => i.id === id) ? null : { note, id, parent: v.parent, name: v.name };
  }

  // abandoned is true for the note of an upload that no open page is still sending (noted).
  private abandoned(note: string): Promise<boolean> { return navigator.locks.request(note, { ifAvailable: true }, async lock => lock !== null); }
  forgetUpload(u: Unplaced) { localStorage.removeItem(u.note); }

  // placeUpload puts a finished upload into a folder ('' is the top), under a free name.
  async placeUpload(u: Unplaced, parent: string): Promise<void> {
    const { vault } = this.need();
    const taken = new Set(this.list(parent).filter(i => i.state === 'live').map(i => i.name));
    await this.change({ Action: 'create', Kind: 'file', Item: u.id, Parent: parent, Name: taken.has(u.name) ? freeName(u.name, taken) : u.name }, vault);
    localStorage.removeItem(u.note);
  }

  // discardUpload moves a finished upload to the trash, or only forgets it if this user may not write.
  async discardUpload(u: Unplaced): Promise<void> {
    if (this.canWrite()) {
      await this.placeUpload(u, '');
      await this.change({ Action: 'trash', Kind: 'file', Item: u.id });
    } else localStorage.removeItem(u.note);
  }

  // sessionGone asks for an upload session that has every byte, and ends one that lost some of them.
  // Only KyDrive's own answer counts: one that can't be read, as a proxy's, is no answer.
  private async sessionGone(url: string, size: number): Promise<boolean> {
    const known = async (r: Response) => {
      if (await isKeyChange(r)) throw new KeyChange(); // it can't be saved any more
      const said: unknown = await r.clone().json().catch(() => null);
      if (r.status === 404 && record(said) && typeof said.error === 'string') return null;
      if (r.status === 404 || r.ok && r.status !== 204 && !(record(said) && typeof said.received === 'number')) throw new TypeError('No readable answer');
      await response(r);
      return said as { received: number } | null;
    };
    const at = await known(await this.request('GET', url));
    if (at && at.received !== size) await known(await this.request('DELETE', url));
    return !at || at.received !== size;
  }

  // landed tells from the tree of the check that just passed whether the version in s, whose
  // completion was sent, is saved. Once its intent is settled the version is in the feed or can never
  // be; until then it stays open (settled).
  private landed(s: Sending) {
    s.saved = this.b.call<boolean>('treeHolds', s.manifest);
    if (!s.saved) {
      this.settled();
      if (s.note && !this.people()) localStorage.removeItem(s.note); // else the upload starts again
    }
    s.asked = false;
  }

  // download streams the version the verified tree names through the WebAssembly, which opens
  // it only if its manifest is the one the tree verified, and returns the plaintext only once
  // the whole ciphertext matched that manifest; anything opened before is dropped.
  async download(target: string, item: Item): Promise<Blob> {
    const { vault } = this.need(target);
    if (!Number.isSafeInteger(item.latest) || item.latest < 1) throw new Error('This file has no version yet.');
    const r = await this.request('GET', `/api/vaults/${vault}/files/${item.id}/versions/${item.latest}`);
    if (!r.ok) await response(r);
    const header = r.headers.get('KyDrive-Vault-Revision');
    if (!header) throw invalid();
    const manifest: unknown = JSON.parse(new TextDecoder().decode(fromBase64(header)));
    if (!record(manifest) || manifest.number !== item.latest) throw new Error('The server sent another version of this file than the verified one.');
    const handle = this.b.call<number>('openBegin', { File: item.id, Number: item.latest, Manifest: manifest });
    const parts: Blob[] = [];
    const reader = r.body?.getReader();
    try {
      if (reader) for (;;) { const { done, value } = await reader.read(); if (done) break; parts.push(new Blob([this.b.bytes('openWrite', handle, value) as Uint8Array<ArrayBuffer>])); }
    } catch (e) { this.b.call('streamClose', { Handle: handle }); throw e; }
    const last = this.b.call<string | null>('openEnd', { Handle: handle });
    parts.push(new Blob([fromBase64(last ?? '')]));
    return new Blob(parts);
  }
}

let shared: { user: string; session: Promise<VaultSession> } | undefined;

// vaultSession is this page's one session: the WebAssembly holds one unlocked account.
export function vaultSession(user: string, config: VaultConfig, load: () => Promise<Bridge> = loadBridge): Promise<VaultSession> {
  if (shared && shared.user !== user) return Promise.reject(new Error('Reload the page to use encryption with this account.'));
  const session = shared?.session ?? load().then(b => new VaultSession(user, config, b));
  shared = { user, session: session.catch(e => { shared = undefined; throw e; }) };
  return shared.session;
}

// resetVaultSession is a page reload for tests: it also forgets which accounts were wiped.
export function resetVaultSession() { shared = undefined; wipedAccounts.clear(); }

// dropUploads forgets one account's notes of unfinished uploads and of people not let in yet, or every account's.
function dropUploads(user?: string) {
  for (const k of Object.keys(localStorage)) if ([UPLOADS, INVITED].some(p => k.startsWith(user === undefined ? p : `${p}${user}:`))) localStorage.removeItem(k);
}

// lockVaultSession locks this page's session at sign-out: the WebAssembly forgets the account,
// device key and identity, so nothing signs or decrypts until the passphrase unlocks it again.
export async function lockVaultSession(): Promise<void> {
  const current = shared;
  shared = undefined;
  if (current) await current.session.then(s => s.lock(), () => {});
  dropUploads();
  await forgetAll();
}
