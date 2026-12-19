import { record } from '../pages/drive/client';
import { toBase64 } from './bridge';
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
// At is KyIdentity's head: the newest entry's log index, log ID, sequence and hash.
type At = { log_index: number; log: string; sequence: number; hash: string };
type Page = { log_index: number; log: string; entries: Entry[]; more: boolean; head: At | null; record_key: { fingerprint: string; generation: number }; reserve?: unknown };
type Receipt = { log: string; link: Link; signature: string };
type SeenLinkJSON = { link: Link; sealed: string };
type Reserve = 'evidence' | 'hold';
// SeenToken is the hex SHA-256 of the access token KyDrive's relay attaches and the account's
// KyIdentity subject (GET /api/vault-seen-heads/token). It is not record state: VaultSession keeps
// one for every SeenRecord of the page, so each check does not ask again. A 401 reads it again
// and sign_in_again forgets it.
export type SeenToken = { tokenSHA256: string; sub: string };
// Write is vaultclient.SeenWrite: anchor is sequence 1 of a log the write starts (KyIdentity starts
// a log only there). reserve is KyIdentity's cancellation reserve tier the append claims
// (vaulttest.ReserveEvidence or ReserveHold), absent for an ordinary append.
type Write = { log: number; link: SeenLinkJSON; anchor?: SeenLinkJSON; reserve?: Reserve };

const API = '/api/v1/drive/seen-heads';
const RELAY = '/api/vault-seen-heads';
const EMPTY = '0'.repeat(64);
// MAX_LOGS bounds the logs one read walks: a log rolls over at 512 entries.
const MAX_LOGS = 4096;
const unavailable = JSON.stringify({ available: false });
const isAt = (v: unknown): v is At => record(v) && typeof v.log_index === 'number' && typeof v.log === 'string' && typeof v.sequence === 'number' && typeof v.hash === 'string';
const isPage = (v: unknown): v is Page => record(v) && typeof v.log_index === 'number' && Array.isArray(v.entries) && typeof v.more === 'boolean' &&
  (v.head === null || isAt(v.head)) && record(v.record_key) && typeof v.record_key.generation === 'number';
// hasReserve: the page names both cancellation reserve tiers (KyIdentity's reserve field). A
// KyIdentity without them would refuse the claim that records a cancellation in a full record,
// so the device opens no vault against it (vaulttest.ReserveMissing).
const hasReserve = (p: Page) => Array.isArray(p.reserve) && p.reserve.includes('evidence') && p.reserve.includes('hold');

export class SeenRecord {
  private generation = 0;
  private pinned = false;
  // at is the head this device last read or appended (null: none, or an empty record).
  private at: At | null = null;
  private receipts: Receipt[] = [];
  // signInAgain: KyDrive answered sign_in_again (403). KyIdentity ended this sign-in's refresh
  // family, so the record stays unreadable until the user signs in again; nothing here retries it.
  signInAgain = false;
  // reserve: every page of the current read named both reserve tiers.
  private reserve = false;
  // full is the scope of KyIdentity's last 409 seen_heads_full ('account', 'org' or 'instance';
  // 'account' when it names none), or '' when no append was refused for space.
  full = '';

  // witness is null without a seen-heads witness: the record is then read live on every open.
  constructor(private readonly b: Bridge, private readonly origin: string, private readonly request: Request, private readonly witness: Witness | null,
    private readonly token: SeenToken = { tokenSHA256: '', sub: '' }) {}

  private get tokenSHA256() { return this.token.tokenSHA256; }
  private set tokenSHA256(v: string) { this.token.tokenSHA256 = v; }
  private get sub() { return this.token.sub; }
  private set sub(v: string) { this.token.sub = v; }

  // identify asks KyDrive for the hex SHA-256 of the access token its relay attaches and the
  // account's KyIdentity subject; false when this sign-in has none.
  private async identify(): Promise<boolean> {
    if (this.signInAgain) return false;
    const r = await this.request('GET', `${RELAY}/token`).catch(() => null);
    if (r) await this.ended(r);
    const v: unknown = r?.ok ? await r.json().catch(() => null) : null;
    const ok = record(v) && typeof v.token_sha256 === 'string' && typeof v.sub === 'string' && v.sub !== '';
    this.tokenSHA256 = ok ? v.token_sha256 as string : '';
    this.sub = ok ? v.sub as string : '';
    return ok;
  }

  // send signs path (KyIdentity's URI) and relays it. A 401 means the relay's token changed (a
  // refresh) since this page hashed it, so it hashes the token again and retries once.
  private async send(method: string, path: string, body?: unknown, ifMatch?: string): Promise<Response | null> {
    if (this.signInAgain) return null;
    const bytes = body === undefined ? undefined : new TextEncoder().encode(JSON.stringify(body));
    for (let attempt = 0; attempt < 2; attempt++) {
      if ((!this.tokenSHA256 || attempt) && !await this.identify()) return null;
      const headers = this.b.call<Record<string, string>>('seenSign', { Origin: this.origin, Method: method, Path: path, IfMatch: ifMatch ?? '',
        TokenSHA256: this.tokenSHA256, Body: toBase64(bytes ?? new Uint8Array()) });
      let r: Response;
      try { r = await this.request(method, RELAY + path.slice(API.length), bytes, { ...headers, ...(ifMatch && { 'If-Match': ifMatch }) }); } catch { return null; }
      if (await this.ended(r)) return null;
      if (r.status !== 401) return r;
    }
    return null;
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

  // page reads one page; 'gap' is a compacted or missing log, null no answer.
  private async page(log: number, after: number): Promise<Page | 'gap' | null> {
    const r = await this.send('GET', `${API}?log=${log}&after=${after}`);
    if (r && (r.status === 404 || r.status === 410)) return 'gap';
    if (!r?.ok) return null;
    const v: unknown = await r.json().catch(() => null);
    if (!isPage(v)) return null;
    this.generation = v.record_key.generation;
    this.pinned = v.record_key.fingerprint !== '';
    this.at = v.head;
    this.reserve &&= hasReserve(v);
    return v;
  }

  // heads is the device's read (vaulttest.Transport.SeenHeads): every entry from the pin's entry
  // in its log, or from the start of the newest log, through the head. Sequence 1 of every log is
  // its anchor, not an entry: its receipt reaches the witness (whose log starts there), but the
  // device does not verify it as a link. A pinned device served a gap gets no logs, which it
  // refuses.
  async heads(arg: string): Promise<string> {
    if (this.signInAgain) return unavailable;
    const pin = JSON.parse(arg) as SeenPin | null;
    let index = pin ? pin.log : 0, after = pin ? pin.head.sequence - 1 : 0;
    this.reserve = true;
    let read = false;
    const done = (logs: unknown[]) => JSON.stringify({ available: true, logs, reserve: read && this.reserve });
    let first = await this.page(index, after);
    // Without a pin the newest log is found from the head any page names; compacted logs are skipped.
    while (!pin && first === 'gap' && index < MAX_LOGS) first = await this.page(++index, 0);
    if (first === null) return unavailable;
    if (first !== 'gap') read = true;
    if (first === 'gap' || first.head === null) return done([]);
    if (!pin && first.head.log_index !== index) { index = first.head.log_index; after = 0; first = await this.page(index, 0); }
    const logs: { log: number; links: { link: Link; sealed: string }[] }[] = [];
    this.receipts = [];
    for (let page: Page | 'gap' | null = first; ;) {
      if (page === null) return unavailable;
      if (page === 'gap') return done([]);
      if (!logs.length || logs[logs.length - 1].log !== index) logs.push({ log: index, links: [] });
      for (const e of page.entries) {
        if (e.link.sequence > 1) logs[logs.length - 1].links.push({ link: e.link, sealed: e.sealed });
        if (e.receipt_signature) this.receipts.push({ log: page.log, link: e.link, signature: e.receipt_signature });
        after = e.link.sequence;
      }
      const head = page.head;
      if (page.more) page = await this.page(index, after);
      else if (head && head.log_index > index && logs.length < MAX_LOGS) { index++; after = 0; page = await this.page(index, 0); }
      else break;
    }
    // A log holding its anchor alone (a start that stopped there) has no entries.
    return done(logs.filter(l => l.links.length));
  }

  // checkpoint forwards the receipts of log the witness lacks (another device's, or one whose
  // response was lost), then returns the witness's checkpoint of it.
  async checkpoint(arg: string): Promise<string> {
    const log = JSON.parse(arg) as string;
    // After sign_in_again the record is unreadable: no checkpoint vouches for what it last showed.
    if (!this.witness || this.signInAgain) return unavailable;
    try {
      let current = await this.witness('GET', log);
      const seen = current.ok ? (await current.clone().json() as { head?: { sequence?: number } }).head?.sequence ?? 0 : 0;
      const needed = this.receipts.filter(r => r.log === log && r.link.sequence > seen);
      if (needed.length && (current.ok || current.status === 404)) {
        for (let i = 0; i < needed.length; i += 32) if ((await this.witness('POST', log, needed.slice(i, i + 32))).status === 409) break;
        current = await this.witness('GET', log);
      }
      if (current.status === 404) return JSON.stringify({ available: true });
      if (!current.ok) return unavailable;
      return JSON.stringify({ available: true, checkpoint: await current.json() });
    } catch { return unavailable; }
  }

  // put appends one entry with If-Match on the head this device read, signed with the record key
  // (offered as record_key while KyIdentity has none pinned), and forwards its receipt. A write
  // that starts a log appends its anchor first, unless the head is already exactly that anchor
  // (an earlier start stopped after it): the write's log, sequence 1, and the anchor's hash as
  // both log ID and hash. An anchor append refused with 412 re-reads the log once: at exactly the
  // anchor the entry follows, otherwise the 412 stands and the device reconciles. An append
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
      let a = await this.append(w.log, w.anchor, reserve);
      if (a === 'precondition_failed') {
        const p = await this.page(w.log, 0);
        if (p === null) return JSON.stringify({ answer: '' });
        if (anchored()) a = 'ok';
      }
      if (a !== 'ok') return JSON.stringify({ answer: a });
    }
    return JSON.stringify({ answer: await this.append(w.log, w.link, reserve) });
  }

  private async append(log: number, link: SeenLinkJSON, reserve: Reserve | undefined): Promise<string> {
    const l = link.link;
    const op = this.b.call<{ signature: string; record_key: string }>('seenOp', { Op: 'append', Origin: this.origin, Sub: this.sub, Generation: this.generation,
      Fields: [String(log), String(l.sequence), l.previous || '-', l.record, ...(reserve ? [reserve] : [])] });
    const r = await this.send('PUT', API, { log_index: log, link: l, sealed: link.sealed, signature: op.signature, ...(!this.pinned && { record_key: op.record_key }),
      ...(reserve && { reserve }) }, this.at?.hash ?? EMPTY);
    if (r?.status === 412) return 'precondition_failed';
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
    if (!record(v) || !record(v.receipt) || !isAt(v.head)) return '';
    this.at = v.head;
    this.pinned = true;
    await this.witness?.('POST', v.receipt.log as string, [v.receipt]).catch(() => null);
    return 'ok';
  }

  // reportPin tells KyIdentity this device's saved record pin (after it is stored locally), so
  // compaction keeps every entry from it. A failure keeps the server's older pin, which keeps
  // more entries, never fewer.
  async reportPin(device: string, counter: number, pin: SeenPin): Promise<void> {
    if (!this.sub && !await this.identify()) return;
    const id = device.replace(/-/g, '');
    const op = this.b.call<{ signature: string }>('seenOp', { Op: 'pin', Origin: this.origin, Sub: this.sub, Generation: this.generation,
      Fields: [id, String(counter), String(pin.log), String(pin.head.sequence)] });
    await this.send('PUT', `${API}/pins/${id}`, { counter, log_index: pin.log, sequence: pin.head.sequence, signature: op.signature });
  }
}
