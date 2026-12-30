// A stand-in for the vault WebAssembly and the server's vault routes, for the vault tests.
// "Sealing" XORs bytes and reverses names, so a plaintext leak shows up in a request.
import { clockError, fromBase64, toBase64 } from './bridge';
import { fingerprint } from './client';
import type { Bridge, Transport } from './bridge';

export const SECRET_KEY = 'SECRET-KEY-MATERIAL';
export const RECOVERY = 'KYDRIVE-RECOVERY-1-ABCDEFGHIJKLMNOP';
export const LINK_KEY = 'AGE-SECRET-KEY-PQ-1FAKELINKKEYMATERIAL0123456789';
export const LINK_ID = 'AbCdEfGhIjKlMnOpQrStUv';
const enc = new TextEncoder(), dec = new TextDecoder();
const xor = (b: Uint8Array) => b.map(x => x ^ 0x5a);
export const seal = (name: string) => toBase64(xor(enc.encode(name)).reverse());
const open = (sealed: string) => dec.decode(xor(fromBase64(sealed).reverse()));
// sealedFor is the fake's sealed key under a passphrase: unlock opens only the matching pair.
export const sealedFor = (passphrase: string) => toBase64(enc.encode('sealed-under:' + passphrase));
// keptFor is the same key sealed again for a new link (keepKey).
export const keptFor = (passphrase: string) => toBase64(enc.encode('kept-under:' + passphrase));
const opens = (sealed: unknown, passphrase: unknown) => sealed === sealedFor(String(passphrase)) || sealed === keptFor(String(passphrase)) || made.get(String(sealed))?.passphrase === passphrase;
type PublicKey = { recipient: string; signing: string };
const KEY: PublicKey = { recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' };
// made are the sealed keys other than KEY, which every key is unless a test names another (nextKey).
const made = new Map<string, { passphrase: string; key: PublicKey }>();
const sealedKey = (key: PublicKey, passphrase: string, plain: string) => {
  if (JSON.stringify(key) === JSON.stringify(KEY)) return plain;
  const sealed = toBase64(enc.encode(`sealed-${key.recipient}-${crypto.randomUUID()}`));
  made.set(sealed, { passphrase, key });
  return sealed;
};
// LIMITS are pkg/vaultclient Limits at the owner's option C caps.
export const LIMITS = { max_vaults: 256, max_vault_evidence: 4096, max_evidence: 5632, max_cancelled: 4096, slot_buckets: [16, 64, 256], evidence_buckets: [64, 256, 1024, 4096, 5632] };
const json = (v: unknown, status = 200, headers: Record<string, string> = {}) => new Response(v === null ? null : JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json', ...headers } });

type Member = { user: string; fingerprint: string; role: string };
type Rec = { vault: string; sequence: number; signer: string; change?: string; state: { members: Member[] } };
type Op = { vault: string; file: string; action: string; revision?: number; kind: string; parent?: string; name?: string };
// A feed entry is a tree statement or a manager's restart into a later epoch.
// intent is the write's intent ID, which the fake server keeps with the entry it committed.
type FeedEntry = { seq: number; op?: Op; version?: { file: string; number: number }; restart?: { epoch: number } & Record<string, unknown>; intent?: string };
type Head = { log: string; sequence: number };
// place names the head of a feed with so many entries: a change is signed for one.
const place = (entries: number) => 'after-' + entries;
export const feedLog = (vault: string, epoch: number) => epoch === 0 ? 'feed-' + vault : `feed-${vault}-${epoch}`;
type Node = { id: string; kind: string; parent: string; state: string; latest: number; sealed: string };

export class FakeVault {
  user = 'u1';
  keyFP = 'f'.repeat(64);
  keys = new Map<string, { recipient: string; signing: string }>();
  records = new Map<string, Rec[]>();
  checkpoints = new Map<string, { head: { log: string; sequence: number; hash: string }; issued_ms: number; restored_ms?: number; signature: string }>();
  feed = new Map<string, FeedEntry[]>();
  // seq is the version's place in the feed: a tree holds it from there on.
  versions = new Map<string, { manifest: Record<string, unknown>; bytes: Uint8Array; seq?: number }>();
  turns: number[] | null = [];
  turnAsks: string[] = [];
  uploads = new Map<string, { vault: string; file: string; manifest: Record<string, unknown>; parts: Uint8Array[]; done?: boolean }>();
  members: { user_id: string; name: string; role: string }[] = [];
  gone: string[] = []; // erased accounts
  bound = new Map<string, string>();
  bindStatus = 204;
  requests: { method: string; url: string; headers: Record<string, string>; body: Uint8Array }[] = [];
  // locked: the WebAssembly holds no link and no key, as after a reload or a sign-out.
  private isLocked = false;
  get locked() { return this.isLocked; }
  set locked(on: boolean) { this.isLocked = on; if (on) this.identity = false; }
  recoveries = 0;
  recoveryPosts: string[] = [];
  recoveryBody: { keyring_envelope?: string } | null = null;
  // confirmedReseal: KyIdentity confirmed that the account's envelope may be replaced; used up by it.
  confirmedReseal = false;
  // loseRecoveryReply commits the next registration, then drops its reply.
  loseRecoveryReply = false;
  // failRecoveryPost drops the next registration before the server has it.
  failRecoveryPost = false;
  // lostRecovery: the server has no recovery record of the account.
  lostRecovery = false;
  // badRecoveryCopy makes recoveryRestore refuse, as a copy the recovery key does not open.
  badRecoveryCopy = false;
  // restoreAs makes recoveryRestore yield a key of that account (a recovery copy of someone else).
  restoreAs: string | null = null;
  private foreign = new Map<string, string>();
  private identity = false; // it holds a key, so it takes no other before it is locked and linked again
  // nextKey is the key that createKey makes; publicKey is the open one.
  nextKey = KEY;
  private publicKey = KEY;
  // recoveryChains are the public chains GET /api/vault-recovery/{user}/records pages through.
  recoveryChains = new Map<string, { sequence: number; key: { recipient: string; signing: string } }[]>();
  histories: { action: string; recovery: unknown; keys?: unknown; pin?: unknown }[] = [];
  // conflicts answers that many tree changes and completions 409, as a server whose head moved.
  conflicts = 0;
  closed: number[] = [];
  private tree = new Map<string, Node>();
  private purgedVersions = new Set<string>();
  private named = new Map<string, string>(); // the last sealed name of every item, deleted ones too
  private cursor = 0;
  private said = new Set<string>(); // every statement in the verified feed
  // confirmed: as the adapter, nothing is listed or signed until the device showed the feed.
  private confirmed = false;
  // The feed's epochs as the adapter tracks them: restarts move to a later epoch's log.
  private epoch = 0;
  private epochStart = 0;
  private epochs = [0];
  restarts: Record<string, unknown>[] = [];
  // restored: vaults the restore reset marked; a restart is refused until a replay clears it.
  restored = new Set<string>();
  replays: unknown[] = [];
  // givenKeys are the bodies of POST /api/vaults/{id}/keys; those of the people who are gone are kept.
  givenKeys: { keys: { user: string; key: { recipient: string; signing: string }; chain?: { sequence: number; key: { recipient: string; signing: string } }[] }[] }[] = [];
  // given: the sequences of the records a replay gave back, by vault.
  given = new Map<string, number[]>();
  // feedFenced: vaults whose feed the restore reset fenced; confirms are the checkpoints posted.
  feedFenced = new Set<string>();
  // releases: the workspaces that staff released, and to whom (rollback spec §5.4); cut ends the answer
  // for that file halfway, as the server does when a release ends.
  releases = new Map<string, { until_ms: number; user: string }>();
  cut = '';
  // released: the older state the adapter holds apart from the open vault.
  private released: { vault: string; tree: Map<string, Node> } | null = null;
  // hosted: a restored vault is closed for reading too; only a manager gets its feed.
  hosted = false;
  confirms: unknown[] = [];
  refuseReplay = false;
  // replayStaged answers a replay as staged (restored: true), as for records the server still lacks.
  replayStaged = false;
  // receiptPage is how many receipts a page of GET .../feed/receipts holds (the server's is 32).
  receiptPage = 32;
  private handles = new Map<number, { file: string; number: number; size: number; held?: number; key?: string; want?: number }>();
  // Public links: the fake keeps each link's name by key (the real one seals it inside).
  linkNames = new Map<string, string>();
  linkFailEnd = false;
  sharing: Record<string, unknown> = { allowed: true, warnings: [] };
  stepUp = false;
  links = new Map<string, { link: Record<string, unknown>; parts: Uint8Array[] }>();
  private nextHandle = 1;
  private opened: Rec[] = [];
  // kinds is what the founder's signature says each vault is for (createVault).
  kinds = new Map<string, string>();
  // As the adapter: the page says what it opens a vault as, and only that opens.
  private isKind(vault: string, kind: unknown) {
    if (kind !== 'workspace' && kind !== 'people') throw new Error('Pass the kind of vault this is');
    return kind === (this.kinds.get(vault) ?? 'workspace');
  }
  private active?: { vault: string; members: Member[]; sequence: number };
  // Folders that people share (internal/api/people_folders.go): peopleOn is the server's switch,
  // directory everybody in the organization, left who left a folder and still holds its key.
  peopleOn = false;
  folders = new Map<string, { name: unknown; left: string[]; deleted: boolean }>();
  directory: { id: string; name: string; username: string; address: string; key: boolean; state?: string }[] = [];
  // meanwhile runs once just before the server takes the next member change, as another manager would.
  meanwhile: (() => void) | null = null;
  workspaces: unknown[] = [];
  sealName = (name: string, by = this.user) => ({ generation: 1, sealed: seal(name), signer: by });
  // addFolder makes a folder with these members, the first of them its maker.
  addFolder(id: string, name: string, members: Member[]) {
    this.kinds.set(id, 'people');
    this.records.set(id, [{ vault: id, sequence: 1, signer: members[0].user, state: { members } }]);
    this.checkpoints.set('log-' + id, { head: { log: 'log-' + id, sequence: 1, hash: 'h1' }, issued_ms: Date.now(), signature: 'c2ln' });
    this.checkpoints.set('feed-' + id, { head: { log: 'feed-' + id, sequence: 1, hash: 'f1' }, issued_ms: Date.now(), signature: 'c2ln' });
    this.folders.set(id, { name: this.sealName(name, members[0].user), left: [], deleted: false });
  }
  // sign appends a member change that somebody else signed.
  sign(id: string, signer: string, members: Member[], change = 'remove') {
    const recs = this.records.get(id)!;
    this.records.set(id, [...recs, { vault: id, sequence: recs.length + 1, signer, change, state: { members } }]);
    const f = this.folders.get(id)!;
    f.left = f.left.filter(u => members.some(m => m.user === u));
  }
  inFolder = (id: string) => this.records.get(id)?.at(-1)?.state.members ?? [];
  private goneFrom = (id: string) => this.folders.has(id) ? this.inFolder(id).filter(m => this.folders.get(id)!.left.includes(m.user) || this.gone.includes(m.user)) : [];

  private peopleRoutes(method: string, path: string, text: () => Record<string, unknown>): Response {
    const refuse = (error: string, code?: string, status = 409) => json({ error, code }, status);
    const [id = '', what = ''] = path.slice('/api/drive/people-folders'.length + 1).split('/');
    if (!id && method === 'GET') return json({ folders: [...this.folders].flatMap(([id, f]) => {
      const members = this.inFolder(id), me = members.find(m => m.user === this.user), gone = this.goneFrom(id);
      if (!me || gone.includes(me) || f.deleted && me.role !== 'manager') return [];
      const managers = members.filter(m => m.role === 'manager' && !gone.includes(m) && !this.directory.find(d => d.id === m.user)?.state);
      return [{ id, role: me.role, members: members.length - f.left.length, managers: managers.length, key_change: gone.length > 0, created: 1, deleted: f.deleted ? 2 : 0, name: f.name }];
    }) });
    if (!id) {
      const { record, name } = text() as { record: Rec; name: unknown };
      if (!this.peopleOn) return refuse('Not found', undefined, 404);
      if (this.records.has(record.vault) && JSON.stringify(this.records.get(record.vault)![0]) !== JSON.stringify(record)) return refuse('Vault state changed');
      if (!this.records.has(record.vault)) { this.records.set(record.vault, [record]); this.folders.set(record.vault, { name, left: [], deleted: false }); }
      if (this.loseReply) { this.loseReply = false; throw new TypeError('network'); }
      return json({ log: 'log-' + record.vault, link: { sequence: 1 }, signature: 'c2ln' }, 201);
    }
    const f = this.folders.get(id), members = this.inFolder(id), me = members.find(m => m.user === this.user);
    if (!f || !me || f.left.includes(this.user)) return refuse('Not found', undefined, 404);
    if (what === 'members') return json({ members: members.map(m => {
      const who = this.directory.find(d => d.id === m.user);
      return this.gone.includes(m.user) ? { user_id: m.user, name: '', address: '', role: m.role, state: 'gone' }
        : { user_id: m.user, name: who?.name ?? m.user, address: who?.address ?? '', role: m.role, state: f.left.includes(m.user) ? 'left' : who?.state ?? 'active' };
    }) });
    if (what === 'name') { if (this.goneFrom(id).length) return refuse('Vault state changed', 'key_change'); f.name = text(); return json(null, 204); }
    if (what === 'leave') {
      const others = members.filter(m => m !== me && !this.goneFrom(id).includes(m));
      if (!others.length) { f.deleted = true; return json({ deleted: true }); }
      if (me.role === 'manager' && !others.some(m => m.role === 'manager')) return refuse('Vault state changed', 'last_manager');
      f.left.push(this.user);
      return json({ deleted: false });
    }
    f.deleted = what !== 'restore';
    return json(null, 204);
  }

  bridge: Bridge = {
    call: <T,>(action: string, input: unknown = null): T => this.call(action, input as Record<string, unknown>) as T,
    wait: async <T,>(action: string, input: unknown, t: Transport): Promise<T> => await this.device(action, input as Record<string, unknown>, t) as T,
    bytes: (action, handle, data) => {
      const h = this.handles.get(handle);
      if (!h) throw new Error('bad handle');
      if (action === 'linkSealWrite' || action === 'linkOpenWrite') return xor(data);
      if (action === 'sealWrite') {
        // Holds the last byte back until the next write or the end, as the real adapter may.
        h.size += data.length;
        const all = new Uint8Array((h.held === undefined ? 0 : 1) + data.length);
        if (h.held !== undefined) all[0] = h.held;
        all.set(data, h.held === undefined ? 0 : 1);
        h.held = all.length ? all[all.length - 1] : h.held;
        return xor(all.slice(0, Math.max(0, all.length - 1)));
      }
      h.size += data.length;
      return xor(data);
    },
    // As the adapter: it seals the feed its last check left, and opens one of this vault, browser
    // and member list.
    history: (vault, device, sealed) => {
      if (sealed === null) {
        this.sealing++;
        if (!this.kept || this.locked || this.busy || !this.kept.confirmed || this.kept.vault !== vault) throw new Error('The stored vault history cannot be used');
        return this.tooLarge ? new Uint8Array() : xor(new TextEncoder().encode(JSON.stringify({ device, ...this.kept })));
      }
      let kept: { device?: string; vault?: string; sequence?: number; entries: FeedEntry[] };
      try { kept = JSON.parse(new TextDecoder().decode(xor(sealed))) as typeof kept; } catch { kept = { entries: [] }; }
      if (kept.device !== device || kept.vault !== vault || kept.sequence !== this.active?.sequence) throw new Error('The stored vault history cannot be used');
      this.kept = { vault, sequence: kept.sequence, entries: kept.entries };
      return new Uint8Array();
    },
  };

  // clock is how far the servers' clocks are ahead of this browser's, in ms: the witnesses date their
  // checkpoints by it, the server its answers, and it refuses a signed request more than 5 minutes off.
  // date: what the server's answers say instead.
  clock = 0;
  date: string | null | undefined = undefined;
  private witnessed = 0;
  // newPage is a reload: the WebAssembly forgets the link, the key, the open vault and what it accepted.
  newPage() { this.locked = true; this.active = undefined; this.kept = null; this.witnessed = 0; }
  // dated is vaultclient's rule for a genuine checkpoint's date (Session.verifyCheckpoint): up to 2
  // minutes ahead of this browser's clock and less than 5 minutes old, else the clock is wrong. One
  // older than another this page accepted is an old answer.
  private dated(cp: { issued_ms: number }): void {
    const age = Date.now() - cp.issued_ms;
    if (age >= 300_000 && cp.issued_ms < this.witnessed - 60_000) throw new Error('The vault witness checkpoint did not verify');
    if (age < -120_000 || age >= 300_000) throw clockError(new Error('The vault witness checkpoint did not verify'));
    this.witnessed = Math.max(this.witnessed, cp.issued_ms);
  }

  // As the adapter: a pinned head the history no longer reaches is a rollback, and no pin must be
  // an explicit first open.
  private pinned(action: string, input: Record<string, unknown>): Rec[] {
    const recs = input.Records as Rec[], pin = input.Pin as { sequence: number } | null;
    if (!this.isKind(recs[0].vault, input.Kind)) throw new Error('The vault membership records did not verify');
    this.histories.push({ action, recovery: input.Recovery, keys: input.Keys, pin });
    if (!pin && input.FirstOpen !== true) throw new Error('Pass the vault head this device saw last, or FirstOpen if it never opened the vault');
    if (pin && pin.sequence > recs.length) throw new Error('The vault log is older than one this device has seen: it was rolled back or forked');
    return recs;
  }

  // outcomes script the device's next answers (pkg/vaultclient/vaulttest Result), in order; with
  // none the fake device below answers.
  outcomes: Record<string, unknown>[] = [];
  runs: { action: string; input: Record<string, unknown> }[] = [];
  // cancelAnswer is the server's answer to an intent cancel; null is no answer.
  cancelAnswer: string | null = 'cancelled';
  cancels: string[] = [];
  notices: Record<string, unknown>[] = [];
  notRecorded = false;
  // readSeen: the device reads the seen-heads record through the transport before it answers.
  readSeen = false;
  // account is the account's record at KyIdentity: with one, the device keeps every shown head in it,
  // as vaulttest.Reference does, and pins it.
  account: FakeRecord | null = null;
  // resigned: the witness signs its checkpoints anew for each answer, as a real one, for a test of many minutes.
  resigned = false;
  // record: the device keeps the account's record too, and asks for everything in the order of
  // vaulttest.Reference: the record and its witness, the members, the feed, the feed's witness for
  // each of its two checks; then, for a head the record lacks, the append, both again, and a check.
  // seenHead is the record's head, recorded the feed heads it holds.
  record = false;
  // recordCode is the answer the device gives right after the record, before it asks for more.
  recordCode: string | null = null;
  seenHead = 2;
  private seenWitness = 2;
  seenRestored = 0; // the seen-heads witness's restored_ms
  private recorded = new Map<string, number>();
  // reduceUnfloored: as the device with a record that has no slot for the vault (§4.5), a check
  // of a vault this browser holds no feed floor for answers reduced assurance, after saving the
  // floor (vaulttest.Reference saves it in the same run). crashAfterFloor: the next such check
  // stops right after that save, as a page that closes or crashes would.
  reduceUnfloored = false;
  crashAfterFloor = false;
  // recordedVaults is how many vaults the account's record holds, for rollbackUsage; usageCode
  // overrides its answer (a record that can't be read).
  recordedVaults = 0;
  usageCode: string | null = null;
  // swapRestart is the restart the server keeps for one posted (a dishonest server's swap).
  swapRestart = <T,>(r: T): T => r;

  // busy: a device run is going on; tooLarge: the adapter finds every history too large to store,
  // and sealing counts how often it was asked to seal one.
  private busy = false;
  tooLarge = false;
  sealing = 0;

  // device stands in for cmd/vault-browser's rollbackOpen and rollbackRestore (the real one,
  // vaulttest.Reference, runs the conformance suite): it reads through the page's transport,
  // reconciles this browser's stored intents with the feed and the cancel route, keeps the feed
  // floor and asks before opening past a restart.
  private async device(action: string, input: Record<string, unknown>, t: Transport): Promise<unknown> {
    this.busy = true;
    try { return await this.deviceRun(action, input, t); } finally { this.busy = false; }
  }
  private async deviceRun(action: string, input: Record<string, unknown>, t: Transport): Promise<unknown> {
    this.runs.push({ action, input });
    const v = (input.Config as { invite: { vault: string } }).invite.vault;
    // As the adapter's rollbackUsage (vaulttest.Reference.Usage, which TestUsageBeforeCreatingAVault
    // covers): the record's vaults against the limit, or usageCode when the record can't be read.
    // As the adapter's rollbackRecheck (vaulttest.Reference.Recheck, which the conformance suite
    // covers): only the record pin goes.
    if (action === 'rollbackRecheck') { localStorage.removeItem(`kydrive-vault-seen:${this.user}`); return {}; }
    if (action === 'rollbackUsage') {
      if (this.record) await t.seenHeads('{"pin":null,"floor":0}');
      const code = this.usageCode ?? (this.recordedVaults >= LIMITS.max_vaults ? 'too_many_vaults' : 'ok');
      return { code, vaults: this.recordedVaults, evidence: 0, limits: LIMITS };
    }
    if (action === 'releasedOpen') return this.releasedRun(v, input.Held as Rec[], t);
    const seenLog = JSON.stringify('seen-0');
    if (this.record) { await t.seenHeads('{"pin":null,"floor":0}'); await t.seenCheckpoint(seenLog); }
    if (this.recordCode) return { code: this.recordCode };
    await t.membership('');
    if (!this.isKind(v, (input.Config as { kind?: string }).kind)) return { code: 'refused' };
    // As the adapter: it continues the feed its last check left, if the answer starts with that
    // feed's last entry, else it asks once more for all of it.
    const kept = input.Whole ? [] : this.keptOf(v), at0 = this.from(kept);
    this.kept = null;
    type Answer = { entries: FeedEntry[]; whole?: boolean };
    let answer = JSON.parse(await t.feed(JSON.stringify(at0)).catch(e => { this.kept = { vault: v, sequence: this.active?.sequence, entries: kept }; throw e; })) as Answer;
    if (at0 && !answer.whole) {
      if (JSON.stringify(answer.entries[0]) === JSON.stringify(kept.at(-1))) answer.entries.unshift(...kept.slice(0, -1));
      else answer = JSON.parse(await t.feed('null')) as Answer;
    }
    // Each part is verified before the next is asked for: here only that its entries follow each other.
    for (let part = answer.entries, at = 0; part.length; answer.entries.push(...part)) {
      if (part.some(e => e.seq !== ++at)) return { code: 'forked' };
      part = (JSON.parse(await t.moreFeed('null')) as Answer).entries;
    }
    const entries = answer.entries, r = await this.compare(action, input, t, v, seenLog, entries);
    if (action === 'rollbackOpen' && (r.shown || r.code === 'behind')) this.kept = { vault: v, sequence: this.active?.sequence, entries, confirmed: !!r.shown };
    return r;
  }

  // releasedRun stands in for vaulttest.Reference.Released, in its order: the record and its witness, the
  // members, the feed, and the feed's witness for every epoch it holds. What the witness or this browser
  // knows may be later than what is served, never something else.
  private releasedCloses = 0;
  private async releasedRun(v: string, held: Rec[], t: Transport): Promise<unknown> {
    this.released = null;
    const closes = this.releasedCloses;
    const sealed = await (t.knownFeed as unknown as () => Promise<Uint8Array | null>)();
    await t.seenHeads('{"pin":null,"floor":0}'); await t.seenCheckpoint(JSON.stringify('seen-0'));
    const m = JSON.parse(await t.membership('')) as { records: Rec[]; checkpoint: { head: Head } };
    const same = (a: unknown[], b: unknown[]) => a.slice(0, b.length).every((x, i) => JSON.stringify(x) === JSON.stringify(b[i]));
    if (!same(m.records, held) || m.checkpoint.head.sequence < m.records.length) throw new Error('The list of members is not an earlier one');
    const entries: FeedEntry[] = [];
    for (let part = (JSON.parse(await t.feed('null')) as { entries: FeedEntry[] }).entries; part.length; part = (JSON.parse(await t.moreFeed('null')) as { entries: FeedEntry[] }).entries) entries.push(...part);
    const known = sealed && (JSON.parse(dec.decode(xor(sealed))) as { entries: FeedEntry[] }).entries;
    if (known && !same(entries, known)) throw new Error('The files are not an earlier state of this workspace');
    // The tree is worked out by treeVerify, and the open vault's is put back.
    const open = [this.tree, this.said, this.cursor, this.confirmed, this.epoch, this.epochStart, this.epochs] as const;
    [this.tree, this.said] = [new Map(), new Set()];
    let tree: Map<string, Node>, at: number, epoch: number;
    try {
      this.call('treeReset', {}); this.call('treeVerify', { Entries: entries });
      [tree, at, epoch] = [this.tree, this.cursor - this.epochStart + 1, this.epoch];
    } finally { [this.tree, this.said, this.cursor, this.confirmed, this.epoch, this.epochStart, this.epochs] = open; }
    for (let e = 0; e <= epoch; e++) {
      const cp = (JSON.parse(await t.checkpoint(JSON.stringify(feedLog(v, e)))) as { checkpoint?: { head: Head } }).checkpoint;
      if (!cp || e === epoch && cp.head.sequence < at) throw new Error('The witness does not know this state of the workspace');
    }
    if (closes !== this.releasedCloses) throw new Error('The vault was closed during the check');
    this.released = { vault: v, tree };
    return {};
  }

  // confirmed: the feed's check passed. As in the adapter it stays with the feed, whatever happens to the tree.
  private kept: { vault: string; sequence?: number; entries: FeedEntry[]; confirmed?: boolean } | null = null;
  private keptOf = (v?: string) => this.kept && this.kept.vault === v && this.kept.sequence === this.active?.sequence ? this.kept.entries : [];
  private from(entries: FeedEntry[]) {
    const lengths = [1];
    for (const e of entries) { while (e.restart && lengths.length <= e.restart.epoch) lengths.push(1); lengths[lengths.length - 1]++; }
    return entries.length ? { after: entries.at(-1)!.seq - 1, lengths } : null;
  }

  private async compare(action: string, input: Record<string, unknown>, t: Transport, v: string, seenLog: string, entries: FeedEntry[]): Promise<Record<string, unknown>> {
    this.call('treeReset', {});
    this.call('treeVerify', { Entries: entries });
    const at = this.cursor - this.epochStart + 1, log = feedLog(v, this.epoch);
    for (let e = 0; e < this.epoch; e++) await t.checkpoint(JSON.stringify(feedLog(v, e))); // every epoch, in turn
    const cp = (JSON.parse(await t.checkpoint(JSON.stringify(log))) as { checkpoint?: { head: Head } }).checkpoint;
    if (!this.record) await t.checkpoint(JSON.stringify(feedLog(v, this.epoch + 1)));
    if (this.record) {
      if (cp && cp.head.sequence < at) return { code: 'rolled_back' }; // it takes the feed's own head only
      const next = JSON.stringify(feedLog(v, this.epoch + 1)); // the device asks that no later epoch exists
      const hidden = async () => 'checkpoint' in (JSON.parse(await t.checkpoint(next)) as object);
      if (await hidden()) return { code: 'rolled_back' };
      await t.checkpoint(JSON.stringify(log)); await t.checkpoint(next);
      if (this.recorded.get(log) !== at) {
        await t.putSeen(JSON.stringify({ log: 0, link: { link: { sequence: this.seenHead + 1, previous: 'h' + this.seenHead, record: 'r' }, sealed: 's' }, generation: 1 }));
        await t.seenHeads('{"pin":null,"floor":0}'); await t.seenCheckpoint(seenLog);
        await t.checkpoint(JSON.stringify(log));
        if (await hidden()) return { code: 'rolled_back' };
        this.recorded.set(log, at);
      }
    }
    const pinKey = `kydrive-vault-feed:${this.user}:${v}`, pin = JSON.parse(localStorage.getItem(pinKey) ?? 'null') as Head | null;
    if (action === 'rollbackRestore') {
      const notice = (JSON.parse(await t.notice('')) as { notice: { restore_id: string } | null }).notice;
      if (notice?.restore_id === 'refused') return { code: 'restore_notice' };
      return { code: 'ok', restart: { from: { log, sequence: at }, lost: pin ?? cp?.head, epoch: this.epoch + 1, signer: this.user, ...notice ? { notice: notice.restore_id } : {} } };
    }
    // As a read-only device: it asks for no cancellation and pins and records nothing.
    const reading = (input.Config as { read_only?: boolean }).read_only === true;
    if (this.readSeen) await t.seenHeads('{"pin":null,"floor":0}');
    const scripted = this.outcomes.shift();
    // As the adapter: the tree is installed whenever a head is shown, a held one's too.
    if (scripted) { this.confirmed = scripted.code === 'ok' || ['too_many_cancelled', 'account_too_many_cancelled', 'record_full', 'vault_held'].includes(String(scripted.code)) && !!scripted.shown; return scripted; }
    // As the device: a write called cancelled at the feed's head is kept aside, and told of (late) if the
    // feed holds it after all.
    type Aside = { intent_id: string; item: string; base: string };
    const asideKey = `kydrive-vault-refused:${this.user}:${v}`, here = place(entries.length), holds = (id: string) => entries.some(e => e.intent === id);
    const before = JSON.parse(localStorage.getItem(asideKey) ?? '[]') as Aside[], aside = before.filter(a => a.base === here);
    const late = before.find(a => holds(a.intent_id));
    let held = false;
    const own: Record<string, string> = {};
    for (const key of reading ? [] : Object.keys(localStorage).filter(k => k.startsWith(`kydrive-vault-intent:${this.user}:${v}:`))) {
      const id = key.split(':').at(-1)!;
      let intent: Aside;
      try { intent = JSON.parse(localStorage.getItem(key)!) as Aside; if (intent.intent_id !== id) throw new Error(); } catch { return { code: 'intent_damaged' }; }
      if (holds(id)) { own[key] = localStorage.getItem(key)!; localStorage.removeItem(key); continue; }
      // Another head: no feed can hold it any more, so the server is not asked.
      if (intent.base === here) {
        if ((JSON.parse(await t.cancel(JSON.stringify(id))) as { state?: string }).state !== 'cancelled') { held = true; continue; }
        aside.push(intent);
      }
      localStorage.removeItem(key);
      if (this.record) await t.checkpoint(JSON.stringify(log)); // the feed again, against the new list
    }
    if (!cp || cp.head.sequence > at) return { code: 'behind' };
    if (pin && pin.log === log && pin.sequence > at) return { code: 'rolled_back' };
    // As the device: a restart past this browser's floor opens only with its own hash acknowledged.
    const restart = entries.filter(e => e.restart).at(-1)?.restart, ack = 'restart-' + this.epoch;
    if (pin && pin.log !== log && !(input.Acknowledge as string[]).includes(ack)) return { code: 'ack_required', ack, acknowledge: restart };
    if (this.account && !reading && !await this.keep(t, `${log}:${at}`)) {
      // Its own write shows, not recorded; any other head does not. Either way the intent stays.
      for (const [key, intent] of Object.entries(own)) localStorage.setItem(key, intent);
      if (!Object.keys(own).length) return { code: 'unrecorded' };
      this.confirmed = true;
      return { code: 'ok', shown: { log, sequence: at, hash: 'f' + at }, held: true, not_recorded: true };
    }
    if (!reading) { if (aside.length) localStorage.setItem(asideKey, JSON.stringify(aside)); else localStorage.removeItem(asideKey); }
    if (!reading) localStorage.setItem(pinKey, JSON.stringify({ log, sequence: at }));
    if (this.crashAfterFloor && !pin) { this.crashAfterFloor = false; throw new Error('the page stopped'); }
    this.confirmed = true;
    return { code: 'ok', shown: { log, sequence: at, hash: 'f' + at }, held, not_recorded: this.notRecorded, ...late && { late: late.item, late_intent: late.intent_id }, ...this.reduceUnfloored && !pin && { reduced: true } };
  }

  // keep appends head to the record unless it is its newest entry, reads it back and saves its pin.
  // Only an append another device's came before (412) is made again.
  private async keep(t: Transport, head: string): Promise<boolean> {
    for (let again = true; ;) {
      const read = JSON.parse(await t.seenHeads('{"pin":null,"floor":0}')) as { available: boolean; head?: { sequence: number; hash: string } | null };
      if (!read.available) return false;
      if (read.head?.hash === head) { localStorage.setItem(`kydrive-vault-seen:${this.user}`, JSON.stringify({ log: 0, head: read.head })); return true; }
      if (!again) return false;
      const put = JSON.parse(await t.putSeen(JSON.stringify({ log: 0, generation: 1, link: { link: { sequence: (read.head?.sequence ?? 1) + 1, previous: read.head?.hash ?? '', record: head }, sealed: 's' } }))) as { answer: string };
      again = put.answer === 'precondition_failed';
    }
  }

  // held is the version the verified tree has of a file; generation counts the vault's keys, which all
  // but adding somebody change.
  private held(file: string) { const v = this.versions.get(file); return v && (v.seq ?? 0) <= this.cursor ? v.manifest : undefined; }
  private generation() { return this.opened.filter(r => r.change && r.change !== 'add').length; }

  private call(action: string, input: Record<string, unknown>): unknown {
    switch (action) {
      case 'lock': this.locked = true; this.released = null; this.active = undefined; this.kept = null; this.handles.clear(); return null;
      case 'sign': if (this.locked) throw new Error('Link this browser first'); return { Authorization: 'Bearer kyd_token', 'KyDrive-Date': '1', 'KyDrive-Nonce': 'n', 'KyDrive-Content-SHA256': 'd', 'KyDrive-Signature': 'sig' };
      case 'seenSign': return {};
      case 'seenOp': return { signature: 'op', record_key: 'rk' };
      case 'device': return 'REVWSUNFLVBVQg==';
      case 'link': this.locked = false; return (input as { user_id: string }).user_id;
      // As the adapter: only while it holds no key.
      case 'createKey':
        if (this.locked || this.identity) throw new Error('Link your browser and choose a passphrase of at least 12 characters');
        this.identity = true; this.publicKey = this.nextKey;
        return sealedKey(this.publicKey, input as unknown as string, sealedFor(input as unknown as string));
      // As the adapter: a sealed key opens only under the passphrase it was sealed with.
      case 'unlock': if (!opens(input.Sealed, input.Passphrase)) throw new Error('Could not unlock the browser vault key'); this.locked = false; this.identity = true; this.publicKey = made.get(String(input.Sealed))?.key ?? KEY; return this.foreign.get(String(input.Sealed)) ?? this.user;
      // As the adapter: only between a new link and its key.
      case 'keepKey': if (!opens(input.Sealed, input.Passphrase)) throw new Error('Could not unlock the browser vault key'); this.identity = true; this.publicKey = made.get(String(input.Sealed))?.key ?? KEY; return sealedKey(this.publicKey, String(input.Passphrase), keptFor(String(input.Passphrase)));
      // As the adapter: the open history's records past the server's head, which it must extend.
      case 'replay': {
        const head = input as unknown as { log: string; sequence: number; hash: string };
        if (head.hash !== 'h' + head.sequence) throw new Error('The server\'s vault head is not in the verified history');
        return [{ records: this.opened.slice(head.sequence), keys: [], checkpoint: {} }];
      }
      case 'publicKey': return this.publicKey;
      case 'identity': return { user: this.user, fingerprint: this.keyFP };
      // The real number is ky-primitives' (cmd/vault-browser tests run its vectors); here, both inputs in order.
      case 'safetyNumber': return `sn:${[String(input.A), String(input.B)].sort().join(':')}`;
      case 'recoveryCreate': {
        // A sealed pending copy gives back the same key and registration; else a new one.
        const n = input?.Sealed && !input.Rotate ? Number(dec.decode(fromBase64(String(input.Sealed))).replace('pending-', '')) : ++this.recoveries;
        return { recovery: n === 1 ? RECOVERY : `${RECOVERY}-${n}`, upload: { record: { user: this.user, sequence: n, key: this.bridge.call('publicKey') }, copy: toBase64(enc.encode('age-ciphertext')) }, sealed: toBase64(enc.encode(`pending-${n}`)) };
      }
      // As the adapter: only while it holds no key.
      case 'recoveryRestore': {
        if (this.identity) throw new Error('Link this browser before restoring its vault key');
        if (this.badRecoveryCopy) throw new Error('Could not open the recovery copy');
        const key = (input.Upload as { record?: { key?: PublicKey } }).record?.key ?? KEY;
        const sealed = sealedKey(key, String(input.Passphrase), sealedFor(String(input.Passphrase)));
        this.identity = true;
        if (this.restoreAs) this.foreign.set(sealed, this.restoreAs);
        return sealed;
      }
      case 'closeVault': this.released = null; this.active = undefined; if (!input?.Keep || this.kept?.vault !== input.Keep) this.kept = null; return null;
      case 'treeKept': return this.from(this.keptOf(this.active?.vault));
      case 'seenLimits': return LIMITS;
      case 'vaultKind': return this.active ? this.kinds.get(this.active.vault) ?? 'workspace' : '';
      case 'createPeopleFolder': { const vault = crypto.randomUUID(); this.kinds.set(vault, 'people'); return { record: { vault, sequence: 1, signer: this.user, state: { members: [{ user: this.user, fingerprint: this.keyFP, role: 'manager' }] } }, name: this.sealName(String(input.Name)) }; }
      case 'renamePeopleFolder': return this.sealName(String(input.Name));
      case 'folderName': this.pinned(action, input); return open((input.Name as { sealed: string }).sealed);
      case 'createVault': { const vault = crypto.randomUUID(); this.isKind(vault, input?.Kind); this.kinds.set(vault, String(input!.Kind)); return { vault, sequence: 1, signer: this.user, state: { members: [{ user: this.user, fingerprint: this.keyFP, role: 'manager' }] } }; }
      case 'verifyHistory': { const recs = this.pinned(action, input); return { log: 'log-' + recs[0].vault, sequence: recs.length, hash: 'h' + recs.length }; }
      case 'openVault': { const recs = this.pinned(action, input); this.dated(input.Checkpoint as { issued_ms: number }); this.opened = recs; this.active = { vault: recs[0].vault, members: recs[recs.length - 1].state.members, sequence: recs.length }; return { generation: recs.length, members: this.active.members }; }
      // As the adapter: only a checkpoint of the head that was verified and opened.
      case 'refreshCheckpoint': if ((input as unknown as { signature: string }).signature !== 'c2ln') throw new Error('The vault witness checkpoint did not verify'); this.dated(input as unknown as { issued_ms: number }); if ((input as unknown as { head: { sequence: number } }).head.sequence !== this.active?.sequence) throw new Error('The checkpoint names another membership head'); return null;
      case 'streamClose': this.closed.push(Number(input.Handle)); this.handles.delete(Number(input.Handle)); return null;
      case 'changeMembership': {
        const last = this.opened[this.opened.length - 1];
        const target = (input.Target as Member).user;
        if (this.folders.has(last.vault) && (input.Action === 'add' || input.Action === 'role' && input.Role === 'manager') && input.Clicked !== (input.Target as Member).fingerprint) throw new Error('A manager must choose this person first');
        let members = last.state.members.filter(m => m.user !== target);
        if (input.Action === 'add') members = [...members, { user: target, fingerprint: (input.Target as Member).fingerprint, role: String(input.Role) }];
        if (input.Action === 'role') members = [...members, { ...last.state.members.find(m => m.user === target)!, role: String(input.Role) }];
        return { vault: last.vault, sequence: last.sequence + 1, signer: this.user, change: input.Action, state: { members } };
      }
      case 'treeReset': if (input.Whole === true) this.kept = null; this.tree.clear(); this.said.clear(); this.cursor = 0; this.confirmed = false; this.epoch = 0; this.epochStart = 0; this.epochs = [0]; return null;
      // As the adapter: an intent only on a confirmed tree, and none while one is stored.
      case 'intentCreate': {
        if (!this.confirmed) throw new Error('unconfirmed tree');
        const v = String(input.Vault), id = Date.now().toString(16).padStart(12, '0') + crypto.randomUUID().replaceAll('-', '').slice(0, 20);
        if (Object.keys(localStorage).some(k => k.startsWith(`kydrive-vault-intent:${this.user}:${v}:`))) throw new Error('An earlier change is still being checked. Try again shortly.');
        const e = (input.Revision ?? input.Op) as { file: string; after?: string };
        if (e.after !== place(this.cursor)) throw new Error('The change was signed for another place in the vault feed');
        return { id, key: `kydrive-vault-intent:${this.user}:${v}:${id}`, intent: JSON.stringify({ intent_id: id, vault: v, item: e.file, base: e.after }), header: toBase64(enc.encode(JSON.stringify({ id }))) };
      }
      // As the adapter (Session.CheckFeed): a genuine, fresh checkpoint of every epoch, the last one
      // naming the feed's own head, and none of the next epoch.
      case 'treeCheckFeed': {
        const cps = input.Checkpoints as { head: Head; issued_ms: number; signature: string }[], v = this.active!.vault, at = this.cursor - this.epochStart + 1;
        if (cps.length !== this.epoch + 1) throw new Error('Ask the witness about every epoch of the feed');
        if (cps.some((cp, e) => cp.signature !== 'c2ln' || cp.head.log !== feedLog(v, e))) throw new Error('The vault witness checkpoint did not verify');
        if ((input.Pin as Head).sequence !== at || cps[this.epoch].head.sequence !== at || input.NextUnknown !== true) throw new Error('The vault feed is older than one the device or the witness has seen');
        for (const cp of cps) this.dated(cp);
        return input.Pin;
      }
      case 'treeFeedLog': return feedLog(this.active!.vault, Number(input.Epoch));
      case 'treeVerify': {
        for (const e of input.Entries as FeedEntry[]) {
          this.cursor = e.seq;
          this.confirmed = false;
          if (e.restart) { this.epoch = e.restart.epoch; this.epochStart = e.seq - 1; this.epochs.push(this.epoch); continue; }
          if (e.version) this.tree.get(e.version.file)!.latest = e.version.number;
          if (!e.op) continue; // a version's revision entry
          this.said.add(JSON.stringify(e.op));
          const op = e.op, node = this.tree.get(op.file);
          if (op.action === 'create') this.tree.set(op.file, { id: op.file, kind: op.kind, parent: op.parent ?? '', state: 'live', latest: 1, sealed: op.name! });
          else if (op.action === 'move' && node) Object.assign(node, { parent: op.parent ?? '', sealed: op.name });
          else if (op.action === 'trash' && node) node.state = 'trashed';
          else if (op.action === 'restore' && node) node.state = 'live';
          else if (op.action === 'purge' && op.revision) this.purgedVersions.add(`${op.file}:${op.revision}`);
          else if (op.action === 'purge') this.tree.delete(op.file);
          if (op.name) this.named.set(op.file, op.name);
        }
        return { head: { sequence: this.cursor, hash: 'x' }, cursor: this.cursor };
      }
      case 'localSeal': if (this.locked) throw new Error('locked'); return toBase64(xor(enc.encode(JSON.stringify(input))));
      case 'localOpen': {
        const n = JSON.parse(dec.decode(xor(fromBase64(String(input.Sealed))))) as Record<string, unknown>;
        if (this.locked || n.Vault !== input.Vault || n.Device !== input.Device) throw new Error('The note cannot be opened');
        return n.Note;
      }
      // As the adapter: the same sealed content under its number, however often it was signed.
      case 'treeHolds': { if (!this.confirmed) throw new Error('unconfirmed tree'); const held = this.held(String(input.file)); return held?.number === input.number && held?.digest === input.digest; }
      case 'signRevision': {
        if (!this.confirmed) throw new Error('unconfirmed tree');
        if (input.generation !== this.generation()) return { rekeyed: true };
        if (Number(this.held(String(input.file))?.number ?? 0) >= Number(input.number)) throw new Error('This file was changed, moved to the trash or deleted while it was being saved. Look at it before you save it again.');
        return { manifest: { ...input, after: place(this.cursor), signature: crypto.randomUUID() } };
      }
      case 'treeHoldsOp': if (!this.confirmed) throw new Error('unconfirmed tree'); return this.said.has(JSON.stringify(input));
      case 'treeName': { if (!this.confirmed) throw new Error('unconfirmed tree'); const sealed = this.named.get(String(input.Item)); return sealed ? open(sealed) : ''; }
      case 'treeList': if (!this.confirmed) throw new Error('unconfirmed tree'); return [...this.tree.values()].filter(n => n.parent === input.Parent).map(n => ({ id: n.id, kind: n.kind, parent: n.parent, state: n.state, latest: n.latest, ...(n.kind === 'file' && { size: 1536 }), name: open(n.sealed) }));
      case 'releasedClose': this.released = null; this.releasedCloses++; return null;
      case 'releasedList': return this.opens().filter(n => n.parent === input.Parent).map(n => ({ id: n.id, kind: n.kind, parent: n.parent, state: n.state, latest: n.latest, ...(n.kind === 'file' && { size: 1536 }), name: open(n.sealed) }));
      case 'releasedOpenBegin': {
        const n = this.opens().find(x => x.id === input.File), manifest = input.Manifest as { number: number; size: number };
        if (!n || n.latest !== input.Number || manifest.number !== n.latest) throw new Error('Not the verified version');
        const h = this.nextHandle++; this.handles.set(h, { file: n.id, number: n.latest, size: 0, want: manifest.size }); return h;
      }
      case 'treeVersions': { if (!this.confirmed) throw new Error('unconfirmed tree'); const f = String(input.File), n = this.tree.get(f)?.latest ?? 0; return Array.from({ length: n }, (_, i) => ({ number: n - i, size: 1536 })).filter(v => !this.purgedVersions.has(`${f}:${v.number}`)); }
      case 'treeChange': if (!this.confirmed) throw new Error('unconfirmed tree'); return { vault: this.active!.vault, file: input.Item, action: input.Action, revision: input.Revision, kind: input.Kind, parent: input.Parent, name: input.Name === undefined ? undefined : seal(String(input.Name)), tag: 'tag', nonce: crypto.randomUUID(), after: place(this.cursor) };
      case 'sealBegin': { const h = this.nextHandle++; this.handles.set(h, { file: String(input.File), number: Number(input.Number), size: 0 }); return h; }
      case 'sealEnd': {
        const h = this.handles.get(Number(input.Handle))!;
        this.handles.delete(Number(input.Handle));
        return { manifest: { vault: this.active!.vault, generation: this.generation(), file: h.file, number: h.number, size: h.size, digest: String(input.Handle).padStart(64, 'c') }, tail: h.held === undefined ? '' : toBase64(xor(Uint8Array.of(h.held))) };
      }
      case 'openBegin': { const h = this.nextHandle++; this.handles.set(h, { file: String(input.File), number: Number(input.Number), size: 0 }); return h; }
      case 'openEnd': {
        const h = this.handles.get(Number(input.Handle)); this.handles.delete(Number(input.Handle));
        if (h?.want !== undefined && h.want !== h.size) throw new Error('The file is incomplete');
        return '';
      }
      case 'linkSealBegin': { const h = this.nextHandle++, key = LINK_KEY + h; this.linkNames.set(key, String(input.Name)); this.handles.set(h, { file: '', number: 0, size: 0, key }); return { handle: h, key }; }
      case 'linkSealEnd': this.handles.delete(Number(input.Handle)); return { tail: '' };
      case 'linkOpenBegin': { const h = this.nextHandle++; this.handles.set(h, { file: '', number: 0, size: 0, key: String(input.Key) }); return h; }
      case 'linkOpenEnd': {
        const h = this.handles.get(Number(input.Handle))!;
        this.handles.delete(Number(input.Handle));
        const name = this.linkNames.get(h.key!);
        if (this.linkFailEnd || !name) throw new Error('This link\'s file did not decrypt');
        return { name, tail: '' };
      }
      default: throw new Error('unexpected action ' + action);
    }
  }

  private opens(): Node[] { if (!this.released) throw new Error('Open the released workspace first'); return [...this.released.tree.values()]; }

  // commit appends a write to the vault's feed. loseReply: the server commits the next write,
  // then the reply is lost (a crash after commit).
  loseReply = false;
  private commit(vault: string, e: Omit<FeedEntry, 'seq'>) {
    const list = this.feed.get(vault) ?? [];
    this.feed.set(vault, [...list, { seq: list.length + 1, ...e }]);
    if (this.loseReply) { this.loseReply = false; throw new TypeError('network'); }
  }

  // commitElsewhere is a folder another member's device made.
  commitElsewhere(vault: string) { this.commit(vault, { op: { vault, file: crypto.randomUUID(), action: 'create', kind: 'folder', parent: '', name: seal('elsewhere') }, intent: 'elsewhere' }); }

  // tab is another page with its own WebAssembly, on the same server: a second tab of this browser,
  // or another browser if it has its own localStorage.
  tab(): FakeVault { return Object.assign(new FakeVault(), { user: this.user, keyFP: this.keyFP, account: this.account, resigned: this.resigned, kinds: this.kinds, versions: this.versions }); }

  // moved: a change signed for another head than the feed has.
  private moved = (vault: string, e: { after?: string }) => e.after !== place((this.feed.get(vault) ?? []).length);

  // fetch is the server: it records every request as sent.
  fetch = async (input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> => {
    const r = await this.answer(input, init), date = this.date === undefined ? new Date(Date.now() + this.clock).toUTCString() : this.date;
    if (date !== null) r.headers.set('Date', date);
    return r;
  };
  private answer = async (input: RequestInfo | URL, init: RequestInit): Promise<Response> => {
    const url = String(input), method = init.method ?? 'GET', headers = Object.fromEntries(new Headers(init.headers).entries());
    const raw = init.body;
    const body = ArrayBuffer.isView(raw) ? new Uint8Array(raw.buffer, raw.byteOffset, raw.byteLength) : typeof raw === 'string' ? enc.encode(raw) : raw instanceof URLSearchParams ? enc.encode(raw.toString()) : new Uint8Array();
    this.requests.push({ method, url, headers, body });
    const text = () => JSON.parse(dec.decode(body));
    const header = (name: string) => JSON.parse(dec.decode(fromBase64(headers[name.toLowerCase()])));
    const path = url.split('?')[0], after = Number(new URL(url, 'http://x').searchParams.get('after') ?? 0);
    let m: RegExpMatchArray | null;
    if (headers['kydrive-date'] && Math.abs(this.clock) > 300_000) return json({ error: 'device_clock' }, 401);
    if (headers['kydrive-date'] && headers['kydrive-vault-format'] !== '2' && url !== '/api/vault-browser/token') return json({ error: 'The server was updated after this page was opened. Reload the page to open encrypted files.' }, 400);
    if (path === '/api/public-links/status') return json(this.sharing);
    if (path === '/api/public-links' && method === 'POST') {
      if (this.stepUp) { this.stepUp = false; return json({ error: 'Confirm it is you', code: 'step_up_required', method: 'password' }, 403); }
      if (!this.sharing.allowed) return json({ error: 'Public links are off for this account', code: 'public_links_off', reason: this.sharing.reason }, 403);
      const { size, expires_in_days, max_downloads } = text() as Record<string, number>, id = LINK_ID.slice(0, 20) + String(this.links.size).padStart(2, '0');
      const link = { id, status: 'uploading', size, received: 0, created_at: 1800000000, expires_at: 1800000000 + (expires_in_days ?? 7) * 86400, max_downloads: max_downloads ?? 100, downloads: 0 };
      this.links.set(id, { link, parts: [] });
      return json({ link, path: '/s/#' + id, upload: `/api/public-links/${id}/upload`, chunk_limit: 64 << 20 }, 201);
    }
    if (path === '/api/public-links') return json([...this.links.values()].map(l => l.link).reverse());
    if (path === '/api/auth/step-up') return json(null, 204);
    if ((m = path.match(/^\/api\/public-links\/warnings\/([^/]+)\/acknowledge$/))) { const id = m[1]; this.sharing = { ...this.sharing, warnings: (this.sharing.warnings as { id: string }[]).map(w => w.id === id ? { ...w, acknowledged: true } : w) }; return json(null, 204); }
    if ((m = path.match(/^\/api\/public-links\/([^/]+)(\/upload|\/complete)?$/))) {
      const l = this.links.get(m[1]);
      if (!l) return json({ error: 'Not found' }, 404);
      if (method === 'DELETE') { Object.assign(l.link, { status: 'revoked', revoke_reason: 'owner' }); return json(null, 204); }
      if (m[2] === '/complete') { l.link.status = 'active'; return json(l.link, 201); }
      l.parts.push(body);
      l.link.received = l.parts.reduce((n, p) => n + p.length, 0);
      return json(null, 204, { 'Upload-Offset': String(l.link.received) });
    }
    if ((m = path.match(/^\/api\/public\/([^/]+)(\/content)?$/))) {
      const l = this.links.get(m[1]);
      if (!l || l.link.status !== 'active') return json({ error: 'Not found' }, 404);
      if (!m[2]) return json({ size: l.link.size, expires_at: l.link.expires_at });
      const bytes = new Uint8Array(l.parts.reduce((n, p) => n + p.length, 0)); let at = 0; for (const p of l.parts) { bytes.set(p, at); at += p.length; }
      return new Response(bytes as Uint8Array<ArrayBuffer>, { headers: { 'Content-Type': 'application/octet-stream' } });
    }
    if (path === '/api/vault/config') return json({ enabled: true, witness_key: 'd2l0bmVzcw==', origin: 'http://localhost:3000', steward: false, ...this.peopleOn && { identity_origin: 'https://id.example', people_folders: true } });
    if (path.startsWith('/api/drive/people-folders')) return this.peopleRoutes(method, path, text);
    if (path === '/api/drive/people') { const q = new URL(url, 'http://x').searchParams.get('q')!.toLowerCase(); return json(this.directory.filter(d => d.id !== this.user && [d.name, d.username, d.address].some(x => x.toLowerCase().includes(q))).map(({ state: _, ...d }) => d)); }
    if (path === '/api/drive/personal-workspace') return json({}, 201);
    if (path === '/api/drive/workspaces') return json(this.workspaces);
    if (/^\/api\/drive\/workspaces\/[^/]+\/(files|folders|grants)$/.test(path)) return json([]);
    if (path === '/api/devices/approve') return json({ redirect: `${location.origin}/?code=c0de&state=${text().state}` });
    if (path === '/api/vault-browser/token') return json({ token: 'kyd_token', user_id: this.user, org_id: 'o1' });
    if ((m = path.match(/^\/api\/vault-keys\/(.+)$/))) { const k = this.keys.get(decodeURIComponent(m[1])); return k ? json(k) : json({ error: 'Not found' }, 404); }
    if (path === '/api/vault-recovery' && method === 'POST') {
      if (this.failRecoveryPost) { this.failRecoveryPost = false; throw new TypeError('network'); }
      // As drive.CommitVaultRecovery: it enrols the key of an account that has none.
      const { key } = (text() as unknown as { record: { key: { recipient: string; signing: string } } }).record, now = this.keys.get(this.user);
      if (now && JSON.stringify(now) !== JSON.stringify(key)) return json({ error: 'Vault state conflict' }, 409);
      this.keys.set(this.user, key);
      this.recoveryPosts.push(dec.decode(body));
      // As the server: the same record again changes nothing, also not the envelope.
      const sent = JSON.parse(dec.decode(body)) as { record?: unknown; keyring_envelope?: string }, had = this.recoveryBody as typeof sent | null;
      this.recoveryBody = had && !this.lostRecovery && JSON.stringify(had.record) === JSON.stringify(sent.record) ? had : sent;
      this.lostRecovery = false;
      if (this.loseRecoveryReply) { this.loseRecoveryReply = false; throw new TypeError('network'); }
      return json(null, 204);
    }
    if (path === '/api/vault-keyring-envelope' && method === 'PUT') { // as resealVaultRecovery
      if (!this.confirmedReseal) return json({ error: 'Confirm it is you', code: 'step_up_required', method: 'sso', action: 'reseal' }, 403);
      this.confirmedReseal = false;
      const { head, keyring_envelope } = text() as { head: string; keyring_envelope: string }, had = this.recoveryBody as { record?: unknown; keyring_envelope?: string };
      const hash = new Uint8Array(await crypto.subtle.digest('SHA-256', enc.encode(JSON.stringify(had.record ?? {}))));
      if (head !== Array.from(hash, b => b.toString(16).padStart(2, '0')).join('')) return json({ error: 'Vault state conflict' }, 409);
      this.recoveryBody = { ...had, keyring_envelope };
      return json(null, 204);
    }
    if (path === '/api/vault-recovery') return this.lostRecovery ? json({ error: 'Not found' }, 404) : json({ record: {}, copy: 'Y29weQ==', ...this.recoveryBody });
    if ((m = path.match(/^\/api\/vault-recovery\/([^/]+)\/records$/))) {
      const chain = this.recoveryChains.get(decodeURIComponent(m[1])) ?? [], q = new URL(url, 'http://x').searchParams;
      if (q.get('after') === '0') return chain.length ? json({ records: chain, more: false }) : json({ error: 'Not found' }, 404);
      const prints = await Promise.all(chain.map(r => fingerprint(r.key)));
      const from = q.has('after') ? chain.findIndex(r => r.sequence > Number(q.get('after'))) : prints.indexOf(q.get('key') ?? '');
      if (from < 0 && this.gone.includes(decodeURIComponent(m[1]))) return json({ error: 'Not found' }, 404); // as the server says it always
      const page = from < 0 ? [] : chain.slice(from, from + 1); // one record a page, to exercise paging
      return json({ records: page, more: from >= 0 && from + 1 < chain.length });
    }
    if (this.account && path.startsWith('/api/vault-seen-heads')) return this.account.answer(method, path.slice(21), body.length ? text() as never : null, headers['if-match']);
    if (path === '/api/vault-seen-heads/token') return json({ token_sha256: 'tok', sub: 'sub-1' });
    if (path === '/api/vault-seen-heads') {
      if (method === 'PUT') this.seenHead++;
      const links = [this.seenHead - 1, this.seenHead].map(sequence => ({ link: { sequence, previous: 'h' + (sequence - 1), record: 'r' }, sealed: 's', receipt_signature: 'c2ln' }));
      const head = { log_index: 0, log: 'seen-0', sequence: this.seenHead, hash: 'h' + this.seenHead };
      if (method === 'PUT') return json({ head, receipt: { log: 'seen-0', link: links[1].link, signature: 'c2ln' } });
      return json({ log_index: 0, log: 'seen-0', entries: links, more: false, head, record_key: { fingerprint: 'fp', generation: 1, new_log_required: false }, reserve: ['evidence', 'hold'] });
    }
    if (path.startsWith('/api/vault-seen-witness/')) {
      if (method === 'POST') this.seenWitness = (text() as { link: { sequence: number } }[]).at(-1)!.link.sequence;
      return json({ head: { log: 'seen-0', sequence: this.seenWitness, hash: 'h' + this.seenWitness }, issued_ms: Date.now() + this.clock, ...this.seenRestored && { restored_ms: this.seenRestored }, signature: 'c2ln' });
    }
    if ((m = path.match(/^\/api\/vault-witness\/(.+)$/))) {
      if (!headers['kydrive-vault']) return json({ error: 'KyDrive was updated. Reload the page to go on.' }, 400);
      if (!decodeURIComponent(m[1]).includes(headers['kydrive-vault'])) return json({ error: 'Not found' }, 404);
      const log = decodeURIComponent(m[1]);
      const signed = () => { const cp = this.checkpoints.get(log)!; return json({ ...cp, issued_ms: (this.resigned ? Date.now() : cp.issued_ms) + this.clock }); };
      if (method === 'GET') return this.checkpoints.has(log) ? signed() : json({ error: 'Not found' }, 404);
      const receipts = text() as { link: { sequence: number } }[];
      this.checkpoints.set(log, { head: { log, sequence: receipts[receipts.length - 1].link.sequence, hash: 'h' + receipts[receipts.length - 1].link.sequence }, issued_ms: Date.now(), signature: 'c2ln' });
      return signed();
    }
    if ((m = path.match(/^\/api\/vaults\/([^/]+)\/(.+)$/))) {
      const [, vault, rest] = m;
      const recs = this.records.get(vault) ?? [];
      if (rest === 'records' && method === 'POST' && this.restored.has(vault)) return json({ error: 'Vault restored from a backup; replay its log' }, 409);
      if (/^release(\/|$)/.test(rest)) {
        const release = this.releases.get(vault), yours = release?.user === this.user, v = this.versions.get(rest.split('/')[2]);
        if (method !== 'GET' || !release || rest !== 'release' && !yours) return json({ error: 'Not found', code: 'release_ended' }, 404);
        if (rest === 'release') return json({ ...release, yours });
        const sent = v!.bytes as Uint8Array<ArrayBuffer>, headers = { 'KyDrive-Vault-Revision': toBase64(enc.encode(JSON.stringify(v!.manifest))) };
        if (rest.split('/')[2] !== this.cut) return new Response(sent, { headers });
        this.releases.delete(vault);
        let half = false;
        return new Response(new ReadableStream({ pull: c => { if (half) c.error(new TypeError('network')); else { half = true; c.enqueue(sent.slice(0, sent.length >> 1)); } } }), { headers });
      }
      if (this.folders.has(vault)) {
        const members = recs.at(-1)!.state.members;
        if (!members.some(m => m.user === this.user) || this.folders.get(vault)!.left.includes(this.user) || this.folders.get(vault)!.deleted) return json({ error: 'Not found' }, 404);
        if (rest === 'records' && method === 'POST') {
          this.meanwhile?.(); this.meanwhile = null;
          const r = text() as Rec, now = this.records.get(vault)!;
          if (r.sequence !== now.length + 1) return json({ error: 'Vault state changed' }, 409);
          this.sign(vault, r.signer, r.state.members, r.change);
          // The server ends the uploads that were sealed for the old key.
          if (r.change === 'remove') for (const u of this.uploads.values()) if (u.vault === vault) u.done = true;
          return json({ log: 'log-' + vault, link: { sequence: r.sequence }, signature: 'c2ln' });
        }
        if (method === 'POST' && /^(items\/|files\/[^/]+\/uploads$)/.test(rest) && this.goneFrom(vault).length) return json({ error: 'Vault state changed', code: 'key_change' }, 409);
      }
      if (rest === 'records' && method === 'POST') { const r = text() as Rec, out = r.change === 'remove' && recs.at(-1)!.state.members.some(m => this.gone.includes(m.user) && !r.state.members.some(x => x.user === m.user));
        if (r.change !== 'add' && !out && r.state.members.some(m => this.gone.includes(m.user))) return json({ error: 'Vault state changed' }, 409);
        this.records.set(vault, [...recs, r]); return json({ log: 'log-' + vault, link: { sequence: r.sequence }, signature: 'c2ln' }); }
      if (rest === 'records') return json({ records: recs.slice(after), receipts: recs.slice(after).map(r => ({ log: 'log-' + vault, link: { sequence: r.sequence } })), head: { log: 'log-' + vault, sequence: recs.length, hash: 'h' + recs.length }, restored: this.restored.has(vault) });
      if (rest === 'workspace') { if (this.bindStatus === 204) this.bound.set(vault, text().workspace); return json(this.bindStatus === 204 ? null : { error: 'Workspace holds files' }, this.bindStatus); }
      if (rest === 'workspace-members') return json({ workspace: this.bound.get(vault), members: this.members, gone: recs.at(-1)!.state.members.map(m => m.user).filter(u => this.gone.includes(u)), replayed: this.given.get(vault) ?? [] });
      if (rest === 'feed/receipts') {
        // Each epoch's links: its anchor, then its entries (a restart is the next epoch's link 2).
        const epoch = Number(new URL(url, 'http://x').searchParams.get('epoch') ?? 0), log = feedLog(vault, epoch);
        // A skipped epoch (at or below the feed's) has its anchor only.
        let current = 0, length = epoch === 0 ? 1 : 0;
        for (const e of this.feed.get(vault) ?? []) {
          if (e.restart) { if (epoch > current && epoch < e.restart.epoch) length = 1; current = e.restart.epoch; if (current === epoch) length = 1; }
          if (current === epoch) length++;
        }
        if (!length) return json({ error: 'Not found' }, 404);
        const receipts = [];
        for (let n = after + 1; n <= length && receipts.length < this.receiptPage; n++) receipts.push({ log, link: { sequence: n } });
        return json({ log, receipts });
      }
      // A manager's restart is the first entry of its epoch; the old epoch's witness log keeps its head.
      if (rest === 'feed/restart') {
        if (this.restored.has(vault)) return json({ error: 'Vault restored from a backup; replay its log' }, 409);
        const body = text() as { restart: { epoch: number } }, list = this.feed.get(vault) ?? [];
        this.restarts.push(body);
        this.feed.set(vault, [...list, { seq: list.length + 1, restart: this.swapRestart(body.restart) }]);
        if (!this.folders.has(vault)) this.feedFenced.delete(vault);
        return json(null, 204);
      }
      if (rest === 'keys' && method === 'POST') {
        const given = text() as FakeVault['givenKeys'][number];
        this.givenKeys.push(given);
        for (const g of given.keys) if (this.gone.includes(g.user)) { this.keys.set(g.user, g.key); if (g.chain) this.recoveryChains.set(g.user, g.chain); }
        return json(null, 204);
      }
      if (rest === 'replay') {
        this.replays.push(text());
        if (this.refuseReplay) return json({ error: 'Vault state changed' }, 409);
        if (this.replayStaged) return json({ log: 'log-' + vault, sequence: recs.length, hash: 'h' + recs.length, restored: true });
        const given = (text() as { records: Rec[] }).records;
        if (!this.restored.has(vault) || given.length && given[0].sequence !== recs.length + 1) return json({ error: 'Vault state changed' }, 409);
        const all = [...recs, ...given];
        this.records.set(vault, all);
        this.given.set(vault, [...this.given.get(vault) ?? [], ...given.map(r => r.sequence)]);
        this.restored.delete(vault);
        return json({ log: 'log-' + vault, sequence: all.length, hash: 'h' + all.length, restored: false });
      }
      if (rest === 'feed/confirm') {
        const { checkpoint: cp, members } = text() as { checkpoint: { head: { log: string; sequence: number } }; members?: string };
        this.confirms.push(cp);
        if (this.restored.has(vault)) return json({ error: 'Vault restored from a backup; replay its log' }, 409);
        const entries = this.feed.get(vault) ?? [], last = entries.map(e => !!e.restart).lastIndexOf(true);
        if (cp.head.log !== feedLog(vault, entries[last]?.restart?.epoch ?? 0) || cp.head.sequence !== entries.length - Math.max(last, 0) + 1) return json({ error: 'Vault state changed' }, 409);
        // A folder that people share opens for writing only for a manager who names its list.
        if (members !== undefined && members !== 'h' + recs.length) return json({ error: 'Vault state changed' }, 409);
        if (!this.folders.has(vault) || members) this.feedFenced.delete(vault);
        return json(null, 204);
      }
      if (rest === 'feed' && this.hosted && (this.feedFenced.has(vault) || this.restored.has(vault)) && recs[recs.length - 1].state.members.find(x => x.user === this.user)?.role !== 'manager')
        return json({ error: 'Vault files restored from a backup; open the workspace to check them' }, 409);
      if (rest === 'feed') { const entries = (this.feed.get(vault) ?? []).filter(e => e.seq > after); return json({ entries, tree: {}, next: entries.at(-1)?.seq ?? after, more: false, restored: this.feedFenced.has(vault), membership_restored: this.restored.has(vault) }); }
      if (/^items\//.test(rest) && this.conflicts > 0) { this.conflicts--; return json({ error: 'Vault state changed' }, 409); }
      if ((m = rest.match(/^items\/(.+)$/))) { if (this.moved(vault, text().op)) return json({ error: 'Vault state changed' }, 409); this.commit(vault, { op: text().op, intent: header('KyDrive-Vault-Intent').id }); return json(null, 204); }
      if ((m = rest.match(/^intents\/([^/]+)\/cancel$/))) { this.cancels.push(m[1]); return this.cancelAnswer === null ? json({ error: 'Try again' }, 503) : json({ state: this.cancelAnswer }); }
      // turns answers the vault's line: how many come before the page each time it asks, 0 once there
      // are no more answers; null is a server that knows no turns.
      if (rest.startsWith('turns/')) {
        this.turnAsks.push(`${method} ${rest.slice(6)}`);
        if (this.turns === null) return json({ error: 'Not found' }, 404);
        if (method === 'DELETE') return json(null, 204);
        const ahead = this.turns.shift() ?? 0;
        return json({ yours: ahead === 0, ahead });
      }
      if (rest === 'notices') return json({ notices: this.notices });
      if ((m = rest.match(/^files\/([^/]+)\/uploads$/))) {
        const manifest = text() as Record<string, unknown>, sid = crypto.randomUUID();
        this.uploads.set(sid, { vault, file: m[1], manifest, parts: [] });
        return json({ id: sid, vault, file: m[1], revision: manifest.number, size: manifest.size, received: 0 }, 201);
      }
      // The server answers with the newest version it holds, whatever number was asked for.
      if ((m = rest.match(/^files\/([^/]+)\/versions\/(\d+|latest)$/))) { const v = this.versions.get(m[1])!; return new Response(v.bytes as Uint8Array<ArrayBuffer>, { headers: { 'KyDrive-Vault-Revision': toBase64(enc.encode(JSON.stringify(v.manifest))) } }); }
    }
    if ((m = path.match(/^\/api\/vault-uploads\/([^/]+)(\/complete)?$/))) {
      const u = this.uploads.get(m[1])!;
      if (!u || u.done) return json({ error: 'not found' }, 404);
      if (this.goneFrom(u.vault).length) return json({ error: 'Vault state changed', code: 'key_change' }, 409);
      if (method === 'GET') return json({ received: u.parts.reduce((n, p) => n + p.length, 0) });
      if (method === 'DELETE') { u.done = true; return json(null, 204); }
      if (m[2]) {
        const manifest = header('KyDrive-Vault-Revision'), bytes = new Uint8Array(u.parts.reduce((n, p) => n + p.length, 0));
        if (['number', 'size', 'digest'].some(k => manifest[k] !== u.manifest[k])) return json({ error: 'Invalid vault request' }, 400);
        if (this.conflicts > 0 ? this.conflicts-- : bytes.length !== manifest.size || this.moved(u.vault, manifest)) return json({ error: 'Vault state changed' }, 409);
        u.done = true;
        let at = 0; for (const p of u.parts) { bytes.set(p, at); at += p.length; }
        this.versions.set(u.file, { manifest, bytes, seq: (this.feed.get(u.vault) ?? []).length + 1 });
        this.commit(u.vault, { intent: header('KyDrive-Vault-Intent').id });
        return json(null, 204);
      }
      u.parts.push(body);
      return json(null, 204, { 'Upload-Offset': String(u.parts.reduce((n, p) => n + p.length, 0)) });
    }
    return json({ error: 'unexpected ' + method + ' ' + url }, 500);
  };
}

// Bucket is a rate limit that refills steadily, as KyIdentity's: take answers 0, or the seconds to wait.
export class Bucket {
  private at = Date.now();
  private left: number;
  constructor(private readonly perSecond: number, private readonly burst: number) { this.left = burst; }
  take(): number {
    this.left = Math.min(this.burst, this.left + (Date.now() - this.at) / 1000 * this.perSecond);
    this.at = Date.now();
    if (this.left < 1) return Math.ceil((1 - this.left) / this.perSecond);
    this.left--;
    return 0;
  }
}

// FakeRecord is KyIdentity's record of one account, behind KyDrive's relay: one log of heads, each
// device's pin, and a limit on the writes. refuse refuses a request for another reason of the test's.
export class FakeRecord {
  entries: string[] = [];
  counter = 0;
  refused = { append: 0, pin: 0, read: 0 };
  refuse: (what: 'append' | 'pin' | 'read') => boolean = () => false;
  constructor(private readonly limit: Bucket | null = null) {}
  answer(method: string, path: string, body: { link: { record: string }; counter: number } | null, ifMatch?: string): Response {
    const head = this.entries.length ? { log_index: 0, log: 'seen-0', sequence: this.entries.length + 1, hash: this.entries.at(-1)! } : null;
    if (path === '/token') return json({ token_sha256: 'hash', sub: 'sub-1' });
    if (method === 'GET' && this.refuse('read')) { this.refused.read++; return json({ error: 'rate_limit_exceeded' }, 429); }
    if (method === 'GET') return json({ log_index: 0, log: 'seen-0', entries: [], more: false, head, record_key: { fingerprint: 'fp', generation: 1, new_log_required: false }, reserve: ['evidence', 'hold'] });
    const write = path ? 'pin' : 'append', wait = this.limit?.take() ?? 0;
    if (wait || this.refuse(write)) { this.refused[write]++; return json({ error: 'rate_limit_exceeded' }, 429, wait ? { 'Retry-After': String(wait) } : {}); }
    if (path) {
      if (body!.counter <= this.counter) return json({ error: 'precondition_failed' }, 412);
      this.counter = body!.counter;
      return json(null, 204);
    }
    if (ifMatch !== (head?.hash ?? '0'.repeat(64))) return json({ error: 'precondition_failed' }, 412);
    this.entries.push(body!.link.record);
    return json({ receipt: { log: 'seen-0', link: body!.link, signature: 'rs' }, head: { log_index: 0, log: 'seen-0', sequence: this.entries.length + 1, hash: body!.link.record } });
  }
}

// FakeLocks is navigator.locks for one origin: an exclusive lock runs its callbacks one at a
// time, in the order asked, and is free again once a callback settles (a closed tab's too).
export class FakeLocks {
  private tails = new Map<string, Promise<unknown>>();
  private held = new Map<string, number>();
  asked: string[] = [];
  request<T>(name: string, options: unknown, callback: (lock: object | null) => Promise<T>): Promise<T> {
    this.asked.push(name);
    if ((options as LockOptions).ifAvailable && this.held.get(name)) return Promise.resolve().then(() => callback(null));
    this.held.set(name, (this.held.get(name) ?? 0) + 1);
    const run = (this.tails.get(name) ?? Promise.resolve()).then(() => callback({ name })).finally(() => { this.held.set(name, this.held.get(name)! - 1); });
    this.tails.set(name, run.catch(() => {}));
    return run;
  }
}

// installLocks gives the page's navigator a FakeLocks.
export function installLocks(): FakeLocks {
  const locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, value: locks });
  return locks;
}

// FakeFolder is a folder the person picked (File System Access), in memory. As the browser: what a
// writable got shows only after close, and a missing name is a NotFoundError. full: the disk is.
export class FakeFolder {
  full = false;
  refuses: (name: string) => boolean = () => false;
  private readonly at = new Map<string, Uint8Array>();
  private readonly dirs = new Set<string>(['']);
  constructor(files: Record<string, string> = {}) { for (const [p, c] of Object.entries(files)) this.write(p, c); }
  write(path: string, content: string) { this.at.set(path, enc.encode(content)); for (let d = path; d; d = d.slice(0, Math.max(0, d.lastIndexOf('/')))) if (d !== path) this.dirs.add(d); }
  remove(path: string) { this.at.delete(path); }
  files(): Record<string, string> { return Object.fromEntries([...this.at].map(([p, c]) => [p, dec.decode(c)])); }
  get handle(): FileSystemDirectoryHandle { return this.dir(''); }
  private dir(path: string): FileSystemDirectoryHandle {
    const join = (n: string) => { if (this.refuses(n)) throw new TypeError('Name is not allowed.'); return path ? `${path}/${n}` : n; }, none = () => new DOMException('none', 'NotFoundError');
    return {
      getDirectoryHandle: async (n: string, o?: { create?: boolean }) => { const p = join(n); if (!this.dirs.has(p)) { if (!o?.create) throw none(); this.dirs.add(p); } return this.dir(p); },
      getFileHandle: async (n: string, o?: { create?: boolean }) => {
        const p = join(n);
        if (this.dirs.has(p)) throw new DOMException('a folder', 'TypeMismatchError');
        if (!this.at.has(p)) { if (!o?.create) throw none(); this.at.set(p, new Uint8Array()); }
        return {
          getFile: async () => ({ size: this.at.get(p)!.length }),
          createWritable: async () => {
            const parts: Uint8Array[] = [];
            return {
              write: async (b: Uint8Array | Blob) => { if (this.full) throw new DOMException('full', 'QuotaExceededError'); parts.push(ArrayBuffer.isView(b) ? b as Uint8Array : enc.encode('a list'));  },
              abort: async () => {},
              close: async () => { const all = new Uint8Array(parts.reduce((n2, x) => n2 + x.length, 0)); let i = 0; for (const x of parts) { all.set(x, i); i += x.length; } this.at.set(p, all); },
            };
          },
        };
      },
      removeEntry: async (n: string) => { this.at.delete(join(n)); },
    } as unknown as FileSystemDirectoryHandle;
  }
}
