// A stand-in for the vault WebAssembly and the server's vault routes, for the vault tests.
// "Sealing" XORs bytes and reverses names, so a plaintext leak shows up in a request.
import { fromBase64, toBase64 } from './bridge';
import type { Bridge } from './bridge';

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
const json = (v: unknown, status = 200, headers: Record<string, string> = {}) => new Response(v === null ? null : JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json', ...headers } });

type Member = { user: string; fingerprint: string; role: string };
type Rec = { vault: string; sequence: number; signer: string; change?: string; state: { members: Member[] } };
type Op = { vault: string; file: string; action: string; kind: string; parent?: string; name?: string };
// A feed entry is a tree statement or a manager's restart into a later epoch.
type FeedEntry = { seq: number; op?: Op; restart?: { epoch: number } };
export const feedLog = (vault: string, epoch: number) => epoch === 0 ? 'feed-' + vault : `feed-${vault}-${epoch}`;
type Node = { id: string; kind: string; parent: string; state: string; latest: number; sealed: string };

export class FakeVault {
  user = 'u1';
  keyFP = 'f'.repeat(64);
  keys = new Map<string, { recipient: string; signing: string }>();
  records = new Map<string, Rec[]>();
  checkpoints = new Map<string, { head: { log: string; sequence: number; hash: string }; issued_ms: number; signature: string }>();
  feed = new Map<string, FeedEntry[]>();
  versions = new Map<string, { manifest: Record<string, unknown>; bytes: Uint8Array }>();
  uploads = new Map<string, { vault: string; file: string; manifest: Record<string, unknown>; parts: Uint8Array[] }>();
  members: { user_id: string; name: string; role: string }[] = [];
  bound = new Map<string, string>();
  bindStatus = 204;
  requests: { method: string; url: string; headers: Record<string, string>; body: Uint8Array }[] = [];
  locked = false;
  recoveries = 0;
  recoveryPosts: string[] = [];
  recoveryBody: { keyring_envelope?: string } | null = null;
  // loseRecoveryReply commits the next registration, then drops its reply.
  loseRecoveryReply = false;
  failKeyPut = false;
  // badRecoveryCopy makes recoveryRestore refuse, as a copy the recovery key does not open.
  badRecoveryCopy = false;
  // restoreAs makes recoveryRestore yield a key of that account (a recovery copy of someone else).
  restoreAs: string | null = null;
  private foreign = new Map<string, string>();
  // recoveryChains are the public chains GET /api/vault-recovery/{user}/records pages through.
  recoveryChains = new Map<string, { sequence: number; key: string }[]>();
  histories: { action: string; recovery: unknown; pin?: unknown }[] = [];
  // conflicts answers that many tree changes and upload starts 409, as a server whose head moved.
  conflicts = 0;
  closed: number[] = [];
  private tree = new Map<string, Node>();
  private cursor = 0;
  // confirmed: as the adapter, nothing is listed or signed until treeCheckFeed accepts the feed.
  private confirmed = false;
  // The feed's epochs as the adapter tracks them: restarts move to a later epoch's log.
  private epoch = 0;
  private epochStart = 0;
  private epochs = [0];
  feedChecks: { pin: unknown; first: unknown; next: unknown }[] = [];
  restarts: Record<string, unknown>[] = [];
  // restored: vaults the restore reset marked; a restart is refused until a replay clears it.
  restored = new Set<string>();
  replays: unknown[] = [];
  // feedFenced: vaults whose feed the restore reset fenced; confirms are the checkpoints posted.
  feedFenced = new Set<string>();
  confirms: unknown[] = [];
  refuseReplay = false;
  // replayStaged answers a replay as staged (restored: true), as for records the server still lacks.
  replayStaged = false;
  // receiptPage is how many receipts a page of GET .../feed/receipts holds (the server's is 32).
  receiptPage = 32;
  private handles = new Map<number, { file: string; number: number; size: number; held?: number; key?: string }>();
  // Public links: the fake keeps each link's name by key (the real one seals it inside).
  linkNames = new Map<string, string>();
  linkFailEnd = false;
  sharing: Record<string, unknown> = { allowed: true, warnings: [] };
  stepUp = false;
  links = new Map<string, { link: Record<string, unknown>; parts: Uint8Array[] }>();
  private nextHandle = 1;
  private active?: { vault: string; members: Member[]; sequence: number };

  bridge: Bridge = {
    call: <T,>(action: string, input: unknown = null): T => this.call(action, input as Record<string, unknown>) as T,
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
      return xor(data);
    },
  };

  // As the adapter: a pinned head the history no longer reaches is a rollback, and no pin must be
  // an explicit first open.
  private pinned(action: string, input: Record<string, unknown>): Rec[] {
    const recs = input.Records as Rec[], pin = input.Pin as { sequence: number } | null;
    this.histories.push({ action, recovery: input.Recovery, pin });
    if (!pin && input.FirstOpen !== true) throw new Error('Pass the vault head this device saw last, or FirstOpen if it never opened the vault');
    if (pin && pin.sequence > recs.length) throw new Error('The vault log is older than one this device has seen: it was rolled back or forked');
    return recs;
  }

  private call(action: string, input: Record<string, unknown>): unknown {
    switch (action) {
      case 'lock': this.locked = true; this.active = undefined; this.handles.clear(); return null;
      case 'sign': if (this.locked) throw new Error('Link this browser first'); return { Authorization: 'Bearer kyd_token', 'KyDrive-Date': '1', 'KyDrive-Nonce': 'n', 'KyDrive-Content-SHA256': 'd', 'KyDrive-Signature': 'sig' };
      case 'device': return 'REVWSUNFLVBVQg==';
      case 'link': this.locked = false; return (input as { user_id: string }).user_id;
      case 'createKey': return sealedFor(input as unknown as string);
      // As the adapter: a sealed key opens only under the passphrase it was sealed with.
      case 'unlock': if (input.Sealed !== sealedFor(String(input.Passphrase))) throw new Error('Could not unlock the browser vault key'); this.locked = false; return this.foreign.get(String(input.Sealed)) ?? this.user;
      case 'publicKey': return { recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' };
      case 'identity': return { user: this.user, fingerprint: this.keyFP };
      // The real number is ky-primitives' (cmd/vault-browser tests run its vectors); here, both inputs in order.
      case 'safetyNumber': return `sn:${[String(input.A), String(input.B)].sort().join(':')}`;
      case 'recoveryCreate': {
        // A sealed pending copy gives back the same key and registration; else a new one.
        const n = input?.Sealed ? Number(dec.decode(fromBase64(String(input.Sealed))).replace('pending-', '')) : ++this.recoveries;
        return { recovery: n === 1 ? RECOVERY : `${RECOVERY}-${n}`, upload: { record: { user: this.user, sequence: n }, copy: toBase64(enc.encode('age-ciphertext')) }, sealed: toBase64(enc.encode(`pending-${n}`)) };
      }
      case 'recoveryRestore': {
        if (this.badRecoveryCopy) throw new Error('Could not open the recovery copy');
        const sealed = sealedFor(String(input.Passphrase));
        if (this.restoreAs) this.foreign.set(sealed, this.restoreAs);
        return sealed;
      }
      case 'closeVault': this.active = undefined; return null;
      case 'createVault': return { vault: crypto.randomUUID(), sequence: 1, signer: this.user, state: { members: [{ user: this.user, fingerprint: this.keyFP, role: 'manager' }] } };
      case 'verifyHistory': { const recs = this.pinned(action, input); return { log: 'log-' + recs[0].vault, sequence: recs.length, hash: 'h' + recs.length }; }
      case 'openVault': { const recs = this.pinned(action, input); this.active = { vault: recs[0].vault, members: recs[recs.length - 1].state.members, sequence: recs.length }; return { generation: recs.length, members: this.active.members }; }
      // As the adapter: only a checkpoint of the head that was verified and opened.
      case 'refreshCheckpoint': if ((input as unknown as { head: { sequence: number } }).head.sequence !== this.active?.sequence) throw new Error('The checkpoint names another membership head'); return null;
      case 'streamClose': this.closed.push(Number(input.Handle)); this.handles.delete(Number(input.Handle)); return null;
      case 'changeMembership': {
        const recs = this.records.get(this.active!.vault)!, last = recs[recs.length - 1];
        const target = (input.Target as Member).user;
        let members = last.state.members.filter(m => m.user !== target);
        if (input.Action === 'add') members = [...members, { user: target, fingerprint: (input.Target as Member).fingerprint, role: String(input.Role) }];
        if (input.Action === 'role') members = [...members, { ...last.state.members.find(m => m.user === target)!, role: String(input.Role) }];
        return { vault: last.vault, sequence: last.sequence + 1, signer: this.user, change: input.Action, state: { members } };
      }
      case 'treeReset': this.tree.clear(); this.cursor = 0; this.confirmed = false; this.epoch = 0; this.epochStart = 0; this.epochs = [0]; return null;
      // The feed log's head: link 1 is each epoch's anchor, a restart its link 2.
      case 'treeFeed': {
        const v = this.active!.vault, at = this.cursor - this.epochStart + 1;
        // Every epoch up to the current one, skipped ones included, as the adapter lists them.
        const epochs = Array.from({ length: this.epoch + 1 }, (_, e) => e);
        return { head: { log: feedLog(v, this.epoch), sequence: at, hash: 'f' + at }, logs: [...epochs, this.epoch + 1].map(e => feedLog(v, e)), epoch: this.epoch, epochs };
      }
      case 'treeFeedLog': return feedLog(this.active!.vault, Number(input.Epoch));
      case 'treeCheckFeed': {
        const v = this.active!.vault, pin = input.Pin as { log: string; sequence: number } | null, cps = input.Checkpoints as { head: { log: string; sequence: number } }[];
        const at = this.cursor - this.epochStart + 1, log = feedLog(v, this.epoch);
        this.feedChecks.push({ pin, first: input.FirstOpen, next: input.NextUnknown });
        if (!pin && input.FirstOpen !== true) throw new Error('Pass the feed head this device saw last, or FirstOpen');
        if (cps.length !== this.epoch + 1 || cps.some((cp, i) => cp.head.log !== feedLog(v, i))) throw new Error('Ask the witness about every epoch of the feed');
        // A pin in an earlier epoch is one a restart acknowledged (the adapter checks Lost exactly).
        const pinHeld = !pin || (pin.log === log ? pin.sequence <= at : this.epochs.length > 1);
        if (cps.at(-1)!.head.sequence > at) throw new Error('The workspace\'s files changed on the witness after they were read');
        if (!pinHeld || cps.at(-1)!.head.sequence !== at || input.NextUnknown !== true) throw new Error('This workspace\'s files are older than this device or the witness has seen.');
        this.confirmed = true;
        return { log, sequence: at, hash: 'f' + at };
      }
      // As the adapter: Lost is the witness's head, or this browser's pin past it when the witness says it lost heads.
      case 'treeRestart': {
        const cp = input.Checkpoint as { head: { log: string; sequence: number }; restored_ms?: number }, pin = input.Pin as { log: string; sequence: number } | null;
        const lost = cp.restored_ms && pin && pin.log === cp.head.log && pin.sequence > cp.head.sequence ? pin : cp.head;
        return { from: { log: feedLog(this.active!.vault, this.epoch), sequence: this.cursor - this.epochStart + 1 }, lost, epoch: input.Epoch };
      }
      case 'treeVerify': {
        for (const e of input.Entries as FeedEntry[]) {
          this.cursor = e.seq;
          this.confirmed = false;
          if (e.restart) { this.epoch = e.restart.epoch; this.epochStart = e.seq - 1; this.epochs.push(this.epoch); continue; }
          const op = e.op!, node = this.tree.get(op.file);
          if (op.action === 'create') this.tree.set(op.file, { id: op.file, kind: op.kind, parent: op.parent ?? '', state: 'live', latest: 1, sealed: op.name! });
          else if (op.action === 'move' && node) Object.assign(node, { parent: op.parent ?? '', sealed: op.name });
          else if (op.action === 'trash' && node) node.state = 'trashed';
          else if (op.action === 'restore' && node) node.state = 'live';
          else if (op.action === 'purge') this.tree.delete(op.file);
        }
        return { head: { sequence: this.cursor, hash: 'x' }, cursor: this.cursor };
      }
      case 'treeList': if (!this.confirmed) throw new Error('unconfirmed tree'); return [...this.tree.values()].filter(n => n.parent === input.Parent).map(n => ({ id: n.id, kind: n.kind, parent: n.parent, state: n.state, latest: n.latest, name: open(n.sealed) }));
      case 'treeChange': if (!this.confirmed) throw new Error('unconfirmed tree'); return { vault: this.active!.vault, file: input.Item, action: input.Action, kind: input.Kind, parent: input.Parent, name: input.Name === undefined ? undefined : seal(String(input.Name)), tag: 'tag' };
      case 'sealBegin': { const h = this.nextHandle++; this.handles.set(h, { file: String(input.File), number: Number(input.Number), size: 0 }); return h; }
      case 'sealEnd': {
        const h = this.handles.get(Number(input.Handle))!;
        this.handles.delete(Number(input.Handle));
        return { manifest: { vault: this.active!.vault, file: h.file, number: h.number, size: h.size, digest: 'c'.repeat(64) }, tail: h.held === undefined ? '' : toBase64(xor(Uint8Array.of(h.held))) };
      }
      case 'openBegin': { const h = this.nextHandle++; this.handles.set(h, { file: String(input.File), number: Number(input.Number), size: 0 }); return h; }
      case 'openEnd': this.handles.delete(Number(input.Handle)); return '';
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

  // fetch is the server: it records every request as sent.
  fetch = async (input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> => {
    const url = String(input), method = init.method ?? 'GET', headers = Object.fromEntries(new Headers(init.headers).entries());
    const raw = init.body;
    const body = ArrayBuffer.isView(raw) ? new Uint8Array(raw.buffer, raw.byteOffset, raw.byteLength) : typeof raw === 'string' ? enc.encode(raw) : raw instanceof URLSearchParams ? enc.encode(raw.toString()) : new Uint8Array();
    this.requests.push({ method, url, headers, body });
    const text = () => JSON.parse(dec.decode(body));
    const header = (name: string) => JSON.parse(dec.decode(fromBase64(headers[name.toLowerCase()])));
    const path = url.split('?')[0], after = Number(new URL(url, 'http://x').searchParams.get('after') ?? 0);
    let m: RegExpMatchArray | null;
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
    if (path === '/api/vault/config') return json({ enabled: true, witness_key: 'd2l0bmVzcw==', origin: 'http://localhost:3000', steward: false });
    if (path === '/api/devices/approve') return json({ redirect: `${location.origin}/?code=c0de&state=${text().state}` });
    if (path === '/api/vault-browser/token') return json({ token: 'kyd_token', user_id: this.user, org_id: 'o1' });
    if ((m = path.match(/^\/api\/vault-keys\/(.+)$/))) { const k = this.keys.get(decodeURIComponent(m[1])); return k ? json(k) : json({ error: 'Not found' }, 404); }
    if (path === '/api/vault-keys' && method === 'PUT') {
      if (this.failKeyPut) { this.failKeyPut = false; throw new TypeError('network'); }
      this.keys.set(this.user, text()); return json(null, 204);
    }
    if (path === '/api/vault-recovery' && method === 'POST') {
      this.recoveryPosts.push(dec.decode(body));
      this.recoveryBody = JSON.parse(dec.decode(body)) as { keyring_envelope?: string };
      if (this.loseRecoveryReply) { this.loseRecoveryReply = false; throw new TypeError('network'); }
      return json(null, 204);
    }
    if (path === '/api/vault-recovery') return json({ record: {}, copy: 'Y29weQ==', keyring_envelope: this.recoveryBody?.keyring_envelope });
    if ((m = path.match(/^\/api\/vault-recovery\/([^/]+)\/records$/))) {
      const chain = this.recoveryChains.get(decodeURIComponent(m[1])) ?? [], q = new URL(url, 'http://x').searchParams;
      const from = q.has('after') ? chain.findIndex(r => r.sequence > Number(q.get('after'))) : chain.findIndex(r => r.key === q.get('key'));
      const page = from < 0 ? [] : chain.slice(from, from + 1); // one record a page, to exercise paging
      return json({ records: page, more: from >= 0 && from + 1 < chain.length });
    }
    if ((m = path.match(/^\/api\/vault-witness\/(.+)$/))) {
      const log = decodeURIComponent(m[1]);
      if (method === 'GET') return this.checkpoints.has(log) ? json(this.checkpoints.get(log)) : json({ error: 'Not found' }, 404);
      const receipts = text() as { link: { sequence: number } }[];
      this.checkpoints.set(log, { head: { log, sequence: receipts[receipts.length - 1].link.sequence, hash: 'h' }, issued_ms: Date.now(), signature: 'c2ln' });
      return json(this.checkpoints.get(log));
    }
    if ((m = path.match(/^\/api\/vaults\/([^/]+)\/(.+)$/))) {
      const [, vault, rest] = m;
      const recs = this.records.get(vault) ?? [];
      if (rest === 'records' && method === 'POST') { const r = text() as Rec; this.records.set(vault, [...recs, r]); return json({ log: 'log-' + vault, link: { sequence: r.sequence }, signature: 'c2ln' }); }
      if (rest === 'records') return json({ records: recs.slice(after), receipts: recs.slice(after).map(r => ({ log: 'log-' + vault, link: { sequence: r.sequence } })), head: { log: 'log-' + vault, sequence: recs.length, hash: 'h' + recs.length } });
      if (rest === 'workspace') { if (this.bindStatus === 204) this.bound.set(vault, text().workspace); return json(this.bindStatus === 204 ? null : { error: 'Workspace holds files' }, this.bindStatus); }
      if (rest === 'workspace-members') return json({ workspace: this.bound.get(vault), members: this.members });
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
        this.feed.set(vault, [...list, { seq: list.length + 1, restart: body.restart }]);
        this.feedFenced.delete(vault);
        return json(null, 204);
      }
      if (rest === 'replay') {
        this.replays.push(text());
        if (this.refuseReplay) return json({ error: 'Vault state changed' }, 409);
        if (this.replayStaged) return json({ log: 'log-' + vault, sequence: recs.length, hash: 'h' + recs.length, restored: true });
        this.restored.delete(vault);
        return json({ log: 'log-' + vault, sequence: recs.length, hash: 'h' + recs.length, restored: false });
      }
      if (rest === 'feed/confirm') {
        const cp = (text() as { checkpoint: { head: { log: string; sequence: number } } }).checkpoint;
        this.confirms.push(cp);
        if (this.restored.has(vault)) return json({ error: 'Vault restored from a backup; replay its log' }, 409);
        if (cp.head.log !== 'feed-' + vault || cp.head.sequence !== (this.feed.get(vault) ?? []).length + 1) return json({ error: 'Vault state changed' }, 409);
        this.feedFenced.delete(vault);
        return json(null, 204);
      }
      if (rest === 'feed') { const entries = (this.feed.get(vault) ?? []).filter(e => e.seq > after); return json({ entries, tree: {}, next: entries.at(-1)?.seq ?? after, more: false, restored: this.feedFenced.has(vault), membership_restored: this.restored.has(vault) }); }
      if ((/^items\//.test(rest) || /^files\/[^/]+\/uploads$/.test(rest)) && this.conflicts > 0) { this.conflicts--; return json({ error: 'Vault state changed' }, 409); }
      if ((m = rest.match(/^items\/(.+)$/))) { const list = this.feed.get(vault) ?? []; this.feed.set(vault, [...list, { seq: list.length + 1, op: text().op }]); return json(null, 204); }
      if ((m = rest.match(/^files\/([^/]+)\/uploads$/))) {
        const manifest = header('KyDrive-Vault-Revision'), sid = crypto.randomUUID();
        this.uploads.set(sid, { vault, file: m[1], manifest, parts: [] });
        return json({ id: sid, vault, file: m[1], revision: manifest.number, size: manifest.size, received: 0 }, 201);
      }
      // The server answers with the newest version it holds, whatever number was asked for.
      if ((m = rest.match(/^files\/([^/]+)\/versions\/(\d+|latest)$/))) { const v = this.versions.get(m[1])!; return new Response(v.bytes as Uint8Array<ArrayBuffer>, { headers: { 'KyDrive-Vault-Revision': toBase64(enc.encode(JSON.stringify(v.manifest))) } }); }
    }
    if ((m = path.match(/^\/api\/vault-uploads\/([^/]+)(\/complete)?$/))) {
      const u = this.uploads.get(m[1])!;
      if (m[2]) { const bytes = new Uint8Array(u.parts.reduce((n, p) => n + p.length, 0)); let at = 0; for (const p of u.parts) { bytes.set(p, at); at += p.length; } this.versions.set(u.file, { manifest: u.manifest, bytes }); return json(null, 204); }
      u.parts.push(body);
      return json(null, 204, { 'Upload-Offset': String(u.parts.reduce((n, p) => n + p.length, 0)) });
    }
    return json({ error: 'unexpected ' + method + ' ' + url }, 500);
  };
}
