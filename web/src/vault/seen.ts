import { record, response } from '../pages/drive/client';
import { fromBase64, toBase64 } from './bridge';
import type { Bridge } from './bridge';

// The account's seen-heads record at KyIdentity (KyIdentity docs/SEEN-HEADS.md; rollback spec
// §4.2) as the rollback device's record transport (cmd/vault-browser jsTransport). Every request
// goes through KyDrive's relay (/api/vault-seen-heads), which attaches the KyIdentity access token
// this page never sees; the page signs each request with its device key over the token's SHA-256
// (seenSign), and every append and pin with the account's record key, its vault signing key
// (seenOp), which KyDrive never holds. The optional seen-heads witness is reached through
// KyDrive's other relay; its checkpoints are verified in the WebAssembly. Nothing here logs a
// body, an entry or its size.

// Request is VaultSession.request: a device-signed request to KyDrive.
export type Request = (method: string, path: string, body?: unknown, extra?: Record<string, string>) => Promise<Response>;
// Witness relays to the seen-heads witness (GET or POST /api/vault-seen-witness/{log}).
export type Witness = (method: 'GET' | 'POST', log: string, body?: unknown) => Promise<Response>;
type Head = { log: string; sequence: number; hash: string };
export type SeenPin = { log: number; head: Head };
type Link = { sequence: number; previous: string; record: string };
type Entry = { link: Link; sealed: string; receipt_signature?: string };
type ServedHead = { log_index: number; log: string; sequence: number; hash: string };
type RecordKey = { fingerprint: string; generation: number; new_log_required: boolean };
type Page = { log_index: number; log: string; entries: Entry[]; more: boolean; head: ServedHead | null; record_key: RecordKey; reserve?: unknown };
// Gone is KyIdentity's 410 seen_heads_gap or 404 log_not_found (KyIdentity #473 S1): the account's
// head and record key, and no entries. Without them (a KyIdentity before S1) it is a gap no device
// can route: the answer has no reserve, so the device opens nothing. An account with no record
// answers 200 with a null head, not 404.
type Gone = { gone: true; head: ServedHead | null; record_key: RecordKey | null };
type Receipt = { log: string; link: Link; signature: string };
type SeenLinkJSON = { link: Link; sealed: string };
type Reserve = 'evidence' | 'hold';
// SeenToken is the hex SHA-256 of the access token KyDrive's relay attaches and the account's
// KyIdentity subject (GET /api/vault-seen-heads/token). It is not record state: VaultSession keeps
// one for every SeenRecord of the page, so each check does not ask again. A 401 reads it again
// and sign_in_again forgets it.
export type SeenToken = { tokenSHA256: string; sub: string };
// Write is vaultclient.SeenWrite with the generation this open signs with: anchor is sequence 1 of
// a log the write starts (KyIdentity starts a log only there). reserve is KyIdentity's
// cancellation reserve tier the append claims (vaulttest.ReserveEvidence or ReserveHold), absent
// for an ordinary append.
type Write = { log: number; link: SeenLinkJSON; anchor?: SeenLinkJSON; generation: number; reserve?: Reserve };

// What a reset that could not be signed says (resetOp).
export const RESET_UNREADABLE = 'Your device record could not be read just now, so nothing was signed. Try again in a moment.';
export const RESET_NOTHING = 'Your device record is empty, so there is nothing to reset.';
export const RESET_OTHER_KEY = 'Your device record is held by an encryption key this browser does not have, so it cannot reset it. Tell your administrator.';

const API = '/api/v1/drive/seen-heads';
const RELAY = '/api/vault-seen-heads';
const EMPTY = '0'.repeat(64);
// MAX_LOGS bounds the logs one read walks: a log rolls over at 512 entries.
const MAX_LOGS = 4096;
const unavailable = JSON.stringify({ available: false });
// FLOOR is the header carrying this device's generation floor on every read (KyIdentity #473
// §7.2, K3): detection only, KyIdentity alerts its operator when the floor is above what it serves.
const FLOOR = 'KyDrive-Seen-Generation-Floor';
// WAITS are the seconds to wait, in turn, before a refused request is sent again. The limit may be shared
// with everyone on this KyDrive, so each wait is spread. PATIENCE is when the last repeat is sent, after
// the first such answer: a limit counts for a minute, so that one meets the next.
const WAITS = [1, 2, 4, 8, 15];
const PATIENCE = 60_000;

// Patience is how long requests are repeated while active says so: WAITS and PATIENCE for all that share
// it, and anew after each answer that is no refusal. gaveUp hears that they ran out.
export class Patience {
  private waited = 0;
  private until = 0;
  constructor(private readonly refused = [429, 503], private readonly active: () => boolean = () => true, private readonly gaveUp: () => void = () => {}) {}

  // apart is a Patience like this one with its own waits.
  apart(): Patience { return new Patience(this.refused, this.active, this.gaveUp); }

  // paused waits when r is a refusal the request should be repeated after; false otherwise, and when
  // that was done enough. stop ends the wait as it ends a request.
  async paused(r: Response, stop?: AbortSignal): Promise<boolean> {
    if (!this.refused.includes(r.status)) { this.waited = this.until = 0; return false; }
    if (!this.active()) return false;
    this.until ||= Date.now() + PATIENCE;
    if (this.waited >= WAITS.length || Date.now() >= this.until) { this.gaveUp(); return false; }
    const seconds = Math.max(WAITS[this.waited++], Math.min(Number(r.headers.get('Retry-After')) || 0, 15));
    const wait = Math.min(seconds * 1000 * (1 + Math.random() / 2), this.until - Date.now());
    await new Promise<void>((done, fail) => {
      const end = () => { clearTimeout(timer); fail(stop!.reason); };
      const timer = setTimeout(() => { stop?.removeEventListener('abort', end); done(); }, wait);
      if (stop?.aborted) end(); else stop?.addEventListener('abort', end, { once: true });
    });
    return true;
  }
}
const isHead = (v: unknown): v is ServedHead => record(v) && typeof v.log_index === 'number' && typeof v.log === 'string' && typeof v.sequence === 'number' && typeof v.hash === 'string';
const isKey = (v: unknown): v is RecordKey => record(v) && typeof v.fingerprint === 'string' && typeof v.generation === 'number';
const isPage = (v: unknown): v is Page => record(v) && typeof v.log_index === 'number' && Array.isArray(v.entries) && typeof v.more === 'boolean' &&
  (v.head === null || isHead(v.head)) && isKey(v.record_key);
// hasReserve: the page names both cancellation reserve tiers (KyIdentity's reserve field). A
// KyIdentity without them would refuse the claim that records a cancellation in a full record,
// so the device opens no vault against it (vaulttest.ReserveMissing).
const hasReserve = (p: Page) => Array.isArray(p.reserve) && p.reserve.includes('evidence') && p.reserve.includes('hold');

export class SeenRecord {
  private generation = 0;
  private pinned = false;
  // at is the head this device last read or appended (null: none, or an empty record).
  private at: ServedHead | null = null;
  // floor is the generation floor of the current read, sent again by a re-read in put.
  private floor = 0;
  private receipts: Receipt[] = [];
  // signInAgain: KyDrive answered sign_in_again (403). KyIdentity ended this sign-in's refresh
  // family, so the record stays unreadable until the user signs in again; nothing here retries it.
  signInAgain = false;
  // reserve: every page of the current read named both reserve tiers.
  private reserve = false;
  // read: the current read got at least one page (a 410 or 404 is none).
  private read = false;
  // given is the witness's head the device was last given (checkpoint), hash '' when it had none.
  private given: { log: string; sequence: number; hash: string; restored: number } | null = null;
  // full is the scope of KyIdentity's last 409 seen_heads_full ('account', 'org' or 'instance';
  // 'account' when it names none), or '' when no append was refused for space.
  full = '';

  // limited is the last answer that refused this record's requests for their rate (VaultSession.seenRecord).
  limited: Response | null = null;

  // naming is identify's: KyDrive's answer about the token says nothing about KyIdentity's record.
  private readonly naming: Patience;

  // witness is null without a seen-heads witness: the record is then read live on every open.
  constructor(private readonly b: Bridge, private readonly origin: string, private readonly request: Request, private readonly witness: Witness | null,
    private readonly token: SeenToken = { tokenSHA256: '', sub: '' }, private patience = new Patience()) { this.naming = patience.apart(); }

  private get tokenSHA256() { return this.token.tokenSHA256; }
  private set tokenSHA256(v: string) { this.token.tokenSHA256 = v; }
  private get sub() { return this.token.sub; }
  private set sub(v: string) { this.token.sub = v; }

  // identify asks KyDrive for the hex SHA-256 of the access token its relay attaches and the
  // account's KyIdentity subject; false when this sign-in has none, a failure when KyDrive takes
  // nothing from this page any more.
  private async identify(): Promise<boolean> {
    if (this.signInAgain) return false;
    let r: Response | null;
    do r = await this.request('GET', `${RELAY}/token`).catch(() => null); while (r && await this.naming.paused(r));
    if (r) await this.ended(r);
    if (r?.status === 400) await response(r); // KyDrive's own word to a page older than itself: the page says it
    const v: unknown = r?.ok ? await r.json().catch(() => null) : null;
    const ok = record(v) && typeof v.token_sha256 === 'string' && typeof v.sub === 'string' && v.sub !== '';
    this.tokenSHA256 = ok ? v.token_sha256 as string : '';
    this.sub = ok ? v.sub as string : '';
    return ok;
  }

  // send signs path (KyIdentity's URI) and relays it. A 401 means the relay's token changed (a
  // refresh) since this page hashed it, so it hashes the token again and retries once. A repeat after
  // a refusal keeps the token it has.
  private async send(method: string, path: string, body?: unknown, ifMatch?: string, extra: Record<string, string> = {}): Promise<Response | null> {
    if (this.signInAgain) return null;
    const bytes = body === undefined ? undefined : new TextEncoder().encode(JSON.stringify(body));
    for (let stale = false, renewed = false; ;) {
      if ((!this.tokenSHA256 || stale) && !await this.identify()) return null;
      stale = false;
      const headers = this.b.call<Record<string, string>>('seenSign', { Origin: this.origin, Method: method, Path: path, IfMatch: ifMatch ?? '',
        TokenSHA256: this.tokenSHA256, Body: toBase64(bytes ?? new Uint8Array()) });
      let r: Response;
      try { r = await this.request(method, RELAY + path.slice(API.length), bytes, { ...extra, ...headers, ...(ifMatch && { 'If-Match': ifMatch }) }); } catch { return null; }
      if (await this.ended(r)) return null;
      if (await this.patience.paused(r)) continue;
      if (r.status === 400) await this.identify(); // KyIdentity's, unless KyDrive refuses this page itself
      if (r.status !== 401) return r;
      if (renewed) return null;
      stale = renewed = true;
    }
  }

  // ended notes KyDrive's sign_in_again answer (internal/api seenUnavailable): true when r is one.
  // It forgets everything an earlier read cached (receipts, head, key state, token hash), so no
  // later call in this check answers from a record this sign-in can no longer read.
  private async ended(r: Response): Promise<boolean> {
    if (r.status !== 403) return false;
    const v: unknown = await r.clone().json().catch(() => null);
    if (record(v) && v.code === 'sign_in_again') {
      this.signInAgain = true;
      this.receipts = [];
      this.at = null;
      this.generation = 0;
      this.pinned = false;
      this.tokenSHA256 = '';
      this.sub = '';
    }
    return this.signInAgain;
  }

  // page reads one page with the device's generation floor; a 410 or 404 is Gone, with the head
  // and key S1's body carries, and null is no answer.
  private async page(log: number, after: number, floor: number): Promise<Page | Gone | null> {
    const r = await this.send('GET', `${API}?log=${log}&after=${after}`, undefined, undefined, { [FLOOR]: String(floor) });
    if (r && (r.status === 404 || r.status === 410)) {
      const v: unknown = await r.json().catch(() => null);
      const head = record(v) && isHead(v.head) ? v.head : null, key = record(v) && isKey(v.record_key) ? v.record_key : null;
      if (head && key) this.learn(head, key);
      return { gone: true, head, record_key: head && key };
    }
    if (!r?.ok) return null;
    const v: unknown = await r.json().catch(() => null);
    if (!isPage(v)) return null;
    this.learn(v.head, v.record_key);
    this.reserve &&= hasReserve(v);
    this.read = true;
    return v;
  }

  // learn keeps what the next request names: the served head (If-Match), whether a record key is
  // pinned, and the served generation a pin report signs with.
  private learn(head: ServedHead | null, key: RecordKey) {
    this.pinned = key.fingerprint !== '';
    this.generation = key.generation;
    this.at = head;
  }

  // heads is the device's read (vaulttest.Transport.SeenHeads): every entry from the pin's entry
  // in its log, or from the start of the head's log, through the head, with the served head and
  // record key. Sequence 1 of every log is its anchor, not an entry: a read from a log's start
  // asks from sequence 0 so the anchor's receipt reaches the witness (checkpoint), whose log
  // starts there, but the anchor is not among the links the device verifies.
  // Gone is the pin's log, or the head's, answering 410 or 404 (S1); the device routes it
  // (KyIdentity #473 §7.5 step 3).
  async heads(arg: string): Promise<string> {
    if (this.signInAgain) return unavailable;
    const { pin, floor } = JSON.parse(arg) as { pin: SeenPin | null; floor: number };
    this.floor = floor;
    let index = pin ? pin.log : 0, after = pin && pin.head.sequence > 2 ? pin.head.sequence - 1 : 0;
    // reserve is true only when a page was read and every page read named both tiers.
    this.reserve = true;
    this.read = false;
    const answer = (v: Record<string, unknown>) => JSON.stringify({ available: true, ...v, reserve: this.read && this.reserve });
    let first = await this.page(index, after, floor);
    // Without a pin the read starts at the head's log, which any answer names.
    const named = first?.head;
    if (!pin && named && named.log_index !== index) { index = named.log_index; first = await this.page(index, 0, floor); }
    if (first === null) return unavailable;
    if ('gone' in first) {
      // No head: a KyIdentity before S1. No page was read, so the answer reports no reserve and
      // the device refuses (errReserveMissing); KyIdentity answers an empty record with 200.
      if (!first.head || !first.record_key) return answer({ logs: [] });
      return answer({ logs: [], gone: true, head: first.head, record_key: first.record_key });
    }
    const key = first.record_key;
    if (first.head === null) return answer({ logs: [], record_key: key });
    let head: ServedHead = first.head;
    const logs: { log: number; links: SeenLinkJSON[] }[] = [];
    this.receipts = [];
    for (let page: Page | Gone | null = first; ;) {
      if (page === null) return unavailable;
      // A later page gone mid-read: the device refuses it as a page that does not reach the head.
      if ('gone' in page) return answer({ logs: [], gone: true, head: page.head ?? head, record_key: page.record_key ?? key });
      if (page.head) head = page.head;
      if (!logs.length || logs[logs.length - 1].log !== index) logs.push({ log: index, links: [] });
      for (const e of page.entries) {
        if (e.receipt_signature) this.receipts.push({ log: page.log, link: e.link, signature: e.receipt_signature });
        after = e.link.sequence;
        if (e.link.sequence > 1) logs[logs.length - 1].links.push({ link: e.link, sealed: e.sealed });
      }
      if (page.more) page = await this.page(index, after, floor);
      else if (page.head && page.head.log_index > index && logs.length < MAX_LOGS) { index++; after = 0; page = await this.page(index, 0, floor); }
      else break;
    }
    return answer({ logs, head, record_key: key });
  }

  // checkpoint forwards the receipts of log the witness lacks (another device's, or one whose
  // response was lost), then returns the witness's checkpoint of it.
  async checkpoint(arg: string): Promise<string> {
    const log = JSON.parse(arg) as string;
    // After sign_in_again the record is unreadable: no checkpoint vouches for what it last showed.
    if (!this.witness || this.signInAgain) return unavailable;
    this.given = null;
    try {
      let current = await this.witness('GET', log);
      const seen = current.ok ? (await current.clone().json() as { head?: { sequence?: number } }).head?.sequence ?? 0 : 0;
      const needed = this.receipts.filter(r => r.log === log && r.link.sequence > seen);
      if (needed.length && (current.ok || current.status === 404)) {
        // The witness answers a POST with its newest checkpoint, signed as a GET's.
        for (let i = 0; i < needed.length; i += 32) {
          current = await this.witness('POST', log, needed.slice(i, i + 32));
          if (!current.ok) { current = await this.witness('GET', log); break; }
        }
      }
      if (current.status === 404) { this.given = { log, sequence: 0, hash: '', restored: 0 }; return JSON.stringify({ available: true }); }
      if (!current.ok) return unavailable;
      const cp = await current.json() as { head?: { sequence?: number; hash?: string }; restored_ms?: number };
      this.given = { log, sequence: cp.head?.sequence ?? 0, hash: cp.head?.hash ?? '', restored: cp.restored_ms ?? 0 };
      return JSON.stringify({ available: true, checkpoint: cp });
    } catch { return unavailable; }
  }

  // unmoved asks the witness whether the head the device was last given is still the newest, and
  // the witness not restored since (VaultSession.unmoved). No answer is no: the device then runs
  // again and says what that means.
  async unmoved(): Promise<boolean> {
    if (this.signInAgain) return true; // the vault is held or closed for it (VaultSession.settle)
    if (!this.witness || !this.given) return true; // the device compared none
    try {
      const { log, sequence, hash, restored } = this.given, r = await this.witness('GET', log);
      if (r.status === 404) return hash === '';
      const cp = r.ok ? await r.json() as { head?: { sequence?: number; hash?: string }; restored_ms?: number } : null;
      return cp?.head?.sequence === sequence && cp.head.hash === hash && (cp.restored_ms ?? 0) === restored;
    } catch { return false; }
  }

  // put appends one entry with If-Match on the head this device read, signed with the record key
  // at the generation this open was served (offered as record_key while KyIdentity has none
  // pinned), and forwards its receipt. A write that starts a log appends its anchor first, unless
  // the head is already exactly that anchor (an earlier start stopped after it): the write's log,
  // sequence 1, and the anchor's hash as both log ID and hash. An anchor append refused with 412
  // re-reads the log once: at exactly the anchor the entry follows, otherwise the 412 stands and
  // the device reconciles. 403 is KyIdentity refusing the record key's signature, here a
  // generation it no longer serves. An append
  // claiming the cancellation reserve sends its tier as reserve, and the record key signs it as
  // the fifth field; the anchor of a log it starts claims the same tier. A KyIdentity without the
  // reserve refuses the field (400): no answer.
  async put(arg: string): Promise<string> {
    const w = JSON.parse(arg) as Write;
    if (this.signInAgain) return JSON.stringify({ answer: '' });
    const reserve = w.reserve === 'evidence' || w.reserve === 'hold' ? w.reserve : undefined;
    if (!this.sub && !await this.identify()) return JSON.stringify({ answer: '' });
    const id = w.link.link.previous;
    const anchored = () => this.at?.log_index === w.log && this.at.sequence === 1 && this.at.log === id && this.at.hash === id;
    if (w.anchor && !anchored()) {
      let a = await this.append(w.log, w.anchor, w.generation, reserve);
      if (a === 'precondition_failed') {
        const p = await this.page(w.log, 0, this.floor);
        if (p === null) return JSON.stringify({ answer: '' });
        if (anchored()) a = 'ok';
      }
      if (a !== 'ok') return JSON.stringify({ answer: a });
    }
    return JSON.stringify({ answer: await this.append(w.log, w.link, w.generation, reserve) });
  }

  private async append(log: number, link: SeenLinkJSON, generation: number, reserve: Reserve | undefined): Promise<string> {
    const l = link.link;
    const op = this.b.call<{ signature: string; record_key: string }>('seenOp', { Op: 'append', Origin: this.origin, Sub: this.sub, Generation: generation,
      Fields: [String(log), String(l.sequence), l.previous || '-', l.record, ...(reserve ? [reserve] : [])] });
    const r = await this.send('PUT', API, { log_index: log, link: l, sealed: link.sealed, signature: op.signature, ...(!this.pinned && { record_key: op.record_key }),
      ...(reserve && { reserve }) }, this.at?.hash ?? EMPTY);
    if (r?.status === 412) return 'precondition_failed';
    if (r?.status === 403) {
      const v: unknown = await r.json().catch(() => null);
      return record(v) && v.error === 'record_key_refused' ? 'refused' : '';
    }
    // 409 seen_heads_full: the account's retained bytes (and a claim's tier) are used up, so
    // nothing was appended and retrying will not help until space is freed. KyIdentity's live-pin
    // and device-row limits never refuse an append. The device holds the vault (cmd/vault-browser
    // jsTransport, vaulttest.PutFull).
    if (r?.status === 409) {
      const v: unknown = await r.json().catch(() => null);
      if (record(v) && v.error === 'seen_heads_full') {
        this.full = v.scope === 'org' || v.scope === 'instance' ? v.scope : 'account';
        return 'full';
      }
    }
    const v: unknown = r?.ok ? await r.json().catch(() => null) : null;
    if (!record(v) || !record(v.receipt) || !isHead(v.head)) return '';
    this.at = v.head;
    this.pinned = true;
    await this.witness?.('POST', v.receipt.log as string, [v.receipt]).catch(() => null);
    return 'ok';
  }

  // resetOp signs the record reset that keeps this device's key (KyIdentity docs/SEEN-HEADS.md,
  // "Reset"; the account-cap recovery in docs/VAULT-INTEGRATION.md) after a live read: "reset" at
  // the served generation plus one over the key's own fingerprint (the WebAssembly names it, so
  // no other key's reset can be signed here). It refuses a record it cannot read, one with no key
  // pinned (nothing to reset), one pinned to another key (not this page's reset to sign) and a
  // served generation below this device's floor (§7.5 step 2). KyIdentity's reset page submits
  // the result only under the owner's own KyIdentity session and step-up.
  async resetOp(floor: number): Promise<{ new_key: string; signature: string }> {
    if (!this.sub && !await this.identify()) throw new Error(RESET_UNREADABLE);
    const p = await this.page(0, 0, floor);
    const key = p?.record_key ?? null;
    if (!key) throw new Error(RESET_UNREADABLE);
    if (key.fingerprint === '') throw new Error(RESET_NOTHING);
    if (key.generation < floor) throw new Error(RESET_UNREADABLE);
    const op = this.b.call<{ signature: string; record_key: string }>('seenOp', { Op: 'reset', Origin: this.origin, Sub: this.sub, Generation: key.generation + 1, Fields: [] });
    const digest = new Uint8Array(await crypto.subtle.digest('SHA-256', fromBase64(op.record_key)));
    if ([...digest].map(b => b.toString(16).padStart(2, '0')).join('') !== key.fingerprint) throw new Error(RESET_OTHER_KEY);
    return { new_key: op.record_key, signature: op.signature };
  }

  // reportPin tells KyIdentity this device's saved record pin (after it is stored locally), so
  // compaction keeps every entry from it. A failure keeps the server's older pin, which keeps
  // more entries, never fewer. It has a patience of its own: nothing waits for it.
  async reportPin(device: string, counter: number, pin: SeenPin): Promise<void> {
    this.patience = new Patience();
    if (!this.sub && !await this.identify()) return;
    const id = device.replace(/-/g, '');
    const op = this.b.call<{ signature: string }>('seenOp', { Op: 'pin', Origin: this.origin, Sub: this.sub, Generation: this.generation,
      Fields: [id, String(counter), String(pin.log), String(pin.head.sequence)] });
    await this.send('PUT', `${API}/pins/${id}`, { counter, log_index: pin.log, sequence: pin.head.sequence, signature: op.signature });
  }
}
