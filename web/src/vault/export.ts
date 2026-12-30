import { HttpError, bytes } from '../pages/drive/client';
import { AckRequired, PinChanged, REMOVED, SeenRefused, SignInAgain, VaultRefused, removedDevice } from './client';
import { ClockWrong } from './bridge';
import type { Item, VaultKind, VaultSession } from './client';
import { histories } from './history';

// "Download all my files": the newest version of every file in the workspaces the user ticks, each
// workspace in a folder of its own. plan reads the lists, save fetches, checks and stores one file
// at a time. Nothing is skipped in silence: what is not saved, or saved under another name, is in
// the Report. No dates: the server keeps none for encrypted files.

// Source is what a download reads from: the page's session, or a released workspace (released.ts).
export type Source = {
  readonly busy: number;
  expectVault(workspace: string, vault: string, kind?: VaultKind): void;
  open(vault: string): Promise<unknown>; loadTree(): Promise<unknown>;
  acknowledge(ack: string): Promise<unknown>; acceptKey(user: string, fingerprint: string): void; recheck(vault: string): Promise<unknown>;
  assurance(): { reduced: boolean }; confirmReduced(): void;
  list(parent: string): Item[]; all(): Item[];
  read(vault: string, item: Item, write: (piece: Uint8Array) => Promise<void>): Promise<void>;
  reachable(vault: string): Promise<void>;
};

// kind is what the vault is opened as (VaultSession.expectVault).
// accepted holds the questions (Problem.ask) the person answered with yes for it.
export type Place = { workspace: string; vault: string; kind?: VaultKind; name: string; accepted?: string[] };
// path is where the file goes, made of safe names; shown is its place in Drive.
export type Wanted = { vault: string; item: Item; path: string[]; shown: string };
// ask names a workspace's question that only the person can answer: 'unknown' (nothing earlier to
// compare with), 'recheck' (the account's record refuses this browser), KEY and a member with their new
// key, or the hash of a restart that lost changes.
export type Problem = { path: string; reason: string; vault?: string; ask?: string };
// places, by vault, answers the same questions when save opens the vault again: a read-only device
// keeps no answer. roots names the vault of each workspace's own folder; limit is plan's.
export type Plan = { roots: Record<string, string>; limit: number; files: Wanted[]; folders: string[][]; size: number; problems: Problem[]; closed: Problem[]; renamed: { from: string; to: string }[]; places: Record<string, Place> };
// Report: stopped says why the download ended early ('' when it went through every file); signIn: a new
// sign-in goes on; each: problems names the files not reached too.
export type Report = { signIn?: boolean; saved: number; earlier: number; total: number; problems: Problem[]; closed: Problem[]; renamed: { from: string; to: string }[]; stopped: string; each?: boolean };
// Done is what an earlier download saved: the version, and where, by vault and file. It is kept in
// this browser, so that a stopped download goes on instead of starting over.
export type Done = Record<string, { latest: number; path: string[] }>;
type Write = (piece: Uint8Array) => Promise<void>;
// Sink stores files. file calls read once and keeps what it wrote only when read resolves. saved is
// called once a file is stored for good, with the path it got. end stores what is left, also of a download that
// stops early (stopped).
export type Sink = { folder(path: string[]): Promise<void>; file(f: Wanted, read: (write: Write) => Promise<void>, saved: (f: Wanted, path: string[]) => void): Promise<void>; end(stopped?: boolean): Promise<void> };

// What a browser that cannot write into a folder puts together: measured to 4 GB in Firefox and
// WebKit on a computer. PHONE is a cautious guess, not a measurement.
export const COMPUTER = { file: 3.5 * 1024 ** 3, zip: 1024 ** 3 };
export const PHONE = { file: 500 * 1024 ** 2, zip: 250 * 1024 ** 2 };

// Stopped ends the whole download: the user, the disk, the server or the sign-in. Everything else is one
// file's or one workspace's (Closed).
export class Stopped extends Error { constructor(message = '', readonly why: '' | 'signin' | 'removed' = '') { super(message); } }
// Closed ends one workspace of it.
class Closed extends Error {}
// NameRefused is this browser refusing a name as such: one file's or folder's problem, not the disk's.
class NameRefused extends Error { constructor() { super('This browser refuses its name.'); } }
export const KEY = 'key:';
const DISK = 'The files could not be written. The disk may be full, or this browser may no longer write to the folder.';
const OFFLINE = 'The server could not be reached for several minutes.';
const STORAGE = 'The server could not read its storage for several minutes.';
const UNSENT = 'The server could not send its content.';
const NO_ACCESS = 'You no longer have access to this workspace.';
const ENDED = 'Access has ended, so nothing more can be downloaded. The files saved until then are complete.';
export const SIGNED_OUT = 'Your sign-in ended. While you can still sign in, a new download goes on where this one stopped.';

// folded is a name as systems that ignore upper and lower case compare it.
const folded = (t: string) => t.normalize('NFC').toLowerCase();
const tooLarge = (item: Item, limit: number) => `It is ${bytes(item.size ?? 0)}, and this browser can save files up to ${bytes(limit)}.`;

// safeName is the one rule for names that Windows, macOS, Linux or a zip can't take: a forbidden
// or invisible character (one that turns the reading direction, for example) becomes "_", a trailing dot
// or space too, a name Windows or the browser reserves gets
// a "_", a very long one is cut before its ending, and a name already in the folder (upper and
// lower case count as the same) gets a number. taken holds the folder's names so far.
export function safeName(name: string, taken: Set<string>): string {
  const size = (t: string) => new TextEncoder().encode(t).length;
  // 240 bytes: every system takes 255, and a number may follow.
  const cut = (t: string) => {
    const dot = t.lastIndexOf('.'), end = dot > 0 && t.length - dot <= 16 ? t.slice(dot) : '', base = [...t.slice(0, t.length - end.length)];
    while (size(base.join('') + end) > 240) base.pop();
    return { base: base.join(''), end };
  };
  // The two joiners stay: some scripts and emoji need them.
  let s = name.normalize('NFC').replace(/[\p{Cc}\p{Zl}\p{Zp}<>:"/\\|?*]|(?![\u200c\u200d])\p{Cf}/gu, '_') || '_';
  // What a cut leaves can end in what may not end a name, and what is added can need another cut.
  for (let was = ''; s !== was;) {
    was = s;
    const { base, end } = cut(s);
    s = (base + end).replace(/[. ]+$/, m => '_'.repeat(m.length));
    if (/^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³]|desktop\.ini|thumbs\.db)(\.|$)/i.test(s)) s = '_' + s;
    if (/\.(lnk|local|scf|url|crswap|crdownload)$/i.test(s)) s += '_';
  }
  const { base, end } = cut(s);
  let out = base + end;
  for (let n = 2; taken.has(folded(out)); n++) out = `${base} (${n})${end}`;
  taken.add(folded(out));
  return out;
}

const text = (e: unknown) => e instanceof Error ? e.message : 'It could not be opened.';

// Pause is how a wait looks to the caller. wait ends early once stopped says so.
export type Pause = { stopped: () => boolean; waiting: (now: boolean) => void; wait?: (seconds: number) => Promise<void> };
// OUTAGE is how long, in seconds, a server that does not answer or is too busy is waited for.
const OUTAGE = [5, 15, 30, 60, 60, 60, 60];
const slow = (e: unknown) => e instanceof TypeError || e instanceof HttpError && (e.status >= 500 || e.status === 429);

// final is the end of the whole download that e means, or null: this browser was removed, or the sign-in
// ended, or its time at KyIdentity did (SignInAgain), or the organization's. Nothing after it can work.
const final = (e: unknown): Stopped | null => removedDevice(e) ? new Stopped(REMOVED, 'removed')
  : e instanceof SignInAgain || e instanceof HttpError && e.status === 401 ? new Stopped(SIGNED_OUT, 'signin')
    : e instanceof HttpError && e.status === 403 && e.code === 'org_not_active' ? new Stopped(ENDED) : null;

// patient does work again until the server takes it: for OUTAGE in all, turns counts how far that
// is. It says whether it had to wait. Any other failure of work is the caller's.
async function patient(s: Source, work: () => Promise<unknown>, o: Pause, turns = { n: 0 }): Promise<boolean> {
  const wait = o.wait ?? (async seconds => { for (let n = seconds * 4; n > 0 && !o.stopped(); n--) await new Promise(r => setTimeout(r, 250)); });
  for (let waited = false; ; waited = true) {
    const before = s.busy;
    try { await work(); if (waited) o.waiting(false); return waited; } catch (e) {
      const end = final(e);
      if (end) throw end;
      // busy: KyIdentity was too busy, whatever the check that needed it made of that.
      if (!slow(e) && s.busy === before) throw e;
      if (turns.n === OUTAGE.length) throw new Stopped(OFFLINE);
    }
    o.waiting(true);
    await wait(OUTAGE[turns.n++]);
    if (o.stopped()) throw new Stopped('You stopped it.');
  }
}
// question is what the person can answer about a workspace that refused with e (Problem.ask), or ''.
// called is a text about a workspace, for a folder that people share.
const called = (place: Place, t: string) => place.kind === 'people' ? t.replaceAll('workspace', 'folder') : t;
const question = (e: unknown) => e instanceof AckRequired ? e.ack : e instanceof SeenRefused ? 'recheck' : e instanceof PinChanged && e.kind === 'key' ? `${KEY}${e.id}:${e.fingerprint}` : '';
const refused = (place: Place, e: unknown): Problem => { const ask = question(e); return { path: place.name, reason: called(place, text(e)), ...(ask && { vault: place.vault, ask }) }; };
// enter opens a place's vault, if it is the one this browser knows there, past the questions the person
// answered with yes, each once.
const enter = async (s: Source, { workspace, vault, kind, accepted = [] }: Place) => {
  s.expectVault(workspace, vault, kind);
  const left = new Set(accepted), open = async () => { await s.open(vault); await s.loadTree(); };
  for (let go: () => Promise<unknown> = open; ;) try { await go(); return; } catch (e) {
    if (!left.delete(question(e))) throw e;
    go = open;
    if (e instanceof AckRequired) go = () => s.acknowledge(e.ack);
    else if (e instanceof PinChanged) s.acceptKey(e.id, e.fingerprint);
    else await s.recheck(vault);
  }
};
// sure is false for a place whose files have nothing earlier here to be compared with, until the person
// said yes to that. The files view asks before it shows such a workspace; so nothing is saved from it
// unasked either.
const sure = (s: Source, place: Place) => {
  if (!s.assurance().reduced) return true;
  if (!place.accepted?.includes('unknown')) return false;
  s.confirmReduced();
  return true;
};
const UNKNOWN = 'This device has nothing earlier to compare it with. Its files match what the witness holds now, but this can\'t show whether they are the newest.';
const unsure = (place: Place): Problem => ({ path: place.name, reason: UNKNOWN, vault: place.vault, ask: 'unknown' });

// plan opens each place and lists what will be saved. limit is the largest file this browser saves.
// had is what earlier downloads saved: a workspace keeps the folder it got there, and no other gets that one.
export async function plan(s: Source, places: Place[], limit: number, o: Pause, had: Done = {}): Promise<Plan> {
  const earlier = Object.entries(had).map(([k, d]) => ({ vault: vaultOf(k), root: folded(d.path[0]) }));
  const out: Plan = { roots: {}, limit, files: [], folders: [], size: 0, problems: [], closed: [], renamed: [], places: Object.fromEntries(places.map(p => [p.vault, p])) }, roots = new Set<string>(), turns = { n: 0 };
  for (const place of places) {
    if (o.stopped()) throw new Stopped();
    try {
      await patient(s, () => enter(s, place), o, turns);
    } catch (e) {
      if (o.stopped()) throw new Stopped();
      if (e instanceof Stopped && e.why) throw e;
      out.closed.push(refused(place, e));
      continue;
    }
    if (!sure(s, place)) { out.closed.push(unsure(place)); continue; }
    const root = safeName(place.name, new Set([...roots, ...earlier.filter(e => e.vault !== place.vault).map(e => e.root)]));
    roots.add(folded(root));
    out.roots[root] = place.vault;
    if (root !== place.name) out.renamed.push({ from: place.name, to: root });
    out.folders.push([root]);
    const walk = (parent: string, path: string[], shown: string) => {
      const taken = new Set<string>();
      // By name, then ID, so a later download gives each file the same name again.
      const items = s.list(parent).filter(i => i.state === 'live').sort((a, b) => a.name < b.name ? -1 : a.name > b.name ? 1 : a.id < b.id ? -1 : 1);
      for (const item of items) {
        const name = item.name_error ? `Unreadable name ${item.id.slice(0, 8)}` : item.name;
        const to = [...path, safeName(name, taken)], here = `${shown}/${name}`;
        if (item.name_error || to.at(-1) !== name) out.renamed.push({ from: here, to: to.join('/') });
        if (item.kind === 'folder') { out.folders.push(to); walk(item.id, to, here); }
        else if (item.latest < 1) out.problems.push({ path: here, reason: 'It has no content: its upload was never finished.' });
        else if ((item.size ?? 0) > limit) out.problems.push({ path: here, reason: tooLarge(item, limit) });
        else { out.files.push({ vault: place.vault, item, path: to, shown: here }); out.size += item.size ?? 0; }
      }
    };
    walk('', [root], place.name);
  }
  return out;
}

const key = (f: Wanted) => `${f.vault}:${f.item.id}`;
export const vaultOf = (saved: string) => saved.slice(0, saved.indexOf(':'));
// unlisted is what done holds of files that p does not list: another choice of workspaces must not forget it.
export const unlisted = (done: Done, p: Plan): Done => { const mine = new Set(p.files.map(key)); return Object.fromEntries(Object.entries(done).filter(([k]) => !mine.has(k))); };
export const saved = (done: Done, f: Wanted) => done[key(f)]?.latest === f.item.latest;

export type Progress = { files: number; bytes: number; name: string; waiting: boolean };
// each: the report also names every file that was not reached.
export type Options = { each?: boolean; done: Done; keep: (done: Done) => Promise<void>; stopped: () => boolean; on: (p: Progress) => void; wait?: (seconds: number) => Promise<void> };

export async function save(s: Source, p: Plan, sink: Sink, o: Options): Promise<Report> {
  const report: Report = { saved: 0, earlier: 0, total: p.files.length + p.problems.length, problems: [...p.problems], closed: [...p.closed], renamed: [...p.renamed], stopped: '' };
  const progress: Progress = { files: 0, bytes: 0, name: '', waiting: false };
  const show = (change: Partial<Progress>) => o.on({ ...Object.assign(progress, change) });
  let kept = Date.now(), told = report.problems.length;
  const store = (f: Wanted, path: string[]) => {
    report.saved++;
    o.done[key(f)] = { latest: f.item.latest, path };
    if (path.join('/') !== f.path.join('/')) report.renamed.push({ from: f.shown, to: path.join('/') });
  };
  const check = () => { if (o.stopped()) throw new Stopped('You stopped it.'); };
  const pause: Pause = { stopped: o.stopped, waiting: now => show({ waiting: now }), wait: o.wait };
  // reopen opens a place again. One that refuses, or asks something new, is left out; the others go on.
  const reopen = async (place: Place): Promise<boolean> => {
    try { await patient(s, () => enter(s, place), pause); } catch (e) {
      if (e instanceof Stopped || e instanceof ClockWrong) throw e;
      report.closed.push(refused(place, e));
      return false;
    }
    if (sure(s, place)) return true;
    report.closed.push(unsure(place));
    return false;
  };
  // away counts the files in a row whose content never came, though the server answered: one is that
  // file's problem, two are the storage's.
  let away = 0;
  // fetch saves one file, and says why when it can't. A second try covers a broken connection; one
  // that ended in an outage, or at the limit of requests, does not count.
  const fetch = async (f: Wanted): Promise<string> => {
    const turns = { n: 0 };
    for (let tries = 2; ;) {
      const from = progress.bytes;
      try {
        await sink.file(f, write => s.read(f.vault, f.item, async piece => { check(); await write(piece); show({ bytes: progress.bytes + piece.length }); }), store);
        away = 0;
        return '';
      } catch (e) {
        if (e instanceof Stopped || e instanceof ClockWrong) throw e;
        show({ bytes: from });
        if (e instanceof NameRefused) return e.message;
        if (e instanceof VaultRefused) throw new Closed(e.message);
        if (e instanceof HttpError && e.status === 403 && e.code !== 'org_not_active') throw new Closed(NO_ACCESS);
        // Storage that is away waits like the limit of requests; content the server lost (content_missing)
        // never comes. Otherwise a server that still answers has a problem with this one file only.
        const storage = e instanceof HttpError && e.status >= 500 && e.code !== 'content_missing';
        if (storage && turns.n === OUTAGE.length) {
          if (++away > 1) throw new Stopped(STORAGE);
          return UNSENT;
        }
        let busy = storage || e instanceof HttpError && e.status === 429;
        const outage = await patient(s, async () => {
          if (busy) { busy = false; throw e; } // wait first
          await s.reachable(f.vault);
        }, pause, turns).catch(x => {
          // That is the end of this workspace only: the others go on, and the report names it.
          if (x instanceof HttpError && (x.status === 404 || x.status === 403)) throw new Closed(NO_ACCESS);
          if (x instanceof VaultRefused) throw new Closed(x.message);
          throw x instanceof HttpError ? new Stopped(`The server refused to go on: ${x.message}.`) : x;
        });
        if (!outage && --tries === 0) return e instanceof HttpError ? UNSENT : 'Its content is damaged or incomplete.';
      }
    }
  };
  try {
    for (const d of p.folders) await sink.folder(d).catch(e => {
      if (!(e instanceof NameRefused)) throw e;
      report.problems.push({ path: d.join('/'), reason: e.message });
    });
    told = report.problems.length;
    for (const vault of new Set(p.files.map(f => f.vault))) {
      const failed: { f: Wanted; reason: string }[] = [];
      const pass = async (files: Wanted[]) => {
        for (const f of files) {
          check();
          show({ name: f.shown });
          const reason = await fetch(f);
          if (reason) failed.push({ f, reason });
          show({ files: progress.files + 1 });
          if (Date.now() - kept > 5000) { kept = Date.now(); await o.keep(o.done); }
        }
      };
      const mine = p.files.filter(f => f.vault === vault), left = mine.filter(f => !saved(o.done, f));
      report.earlier += mine.length - left.length;
      show({ files: progress.files + mine.length - left.length, bytes: progress.bytes + mine.filter(f => saved(o.done, f)).reduce((n, f) => n + (f.item.size ?? 0), 0) });
      if (!left.length) continue;
      // Opened again, it may have lost what plan compared it with: then it is asked about again.
      const place = p.places[vault];
      if (!await reopen(place)) continue;
      const lost = (rows: { f: Wanted; reason: string }[]) => { for (const { f, reason } of rows) report.problems.push({ path: f.shown, reason }); };
      const ends = async (files: Wanted[]) => {
        try { await pass(files); return false; } catch (e) {
          if (!(e instanceof Closed)) throw e;
          report.closed.push({ path: place.name, reason: called(place, e.message) });
          lost(failed);
          return true;
        }
      };
      if (await ends(left) || !failed.length) continue;
      // Someone may have changed or deleted these files since they were listed: look again, once.
      const again = failed.splice(0);
      if (!await reopen(place)) { lost(again); continue; }
      const now = new Map(s.all().map(i => [i.id, i]));
      const changed: Wanted[] = [];
      for (const { f, reason } of again) {
        const item = now.get(f.item.id);
        if (!item || item.state !== 'live') report.problems.push({ path: f.shown, reason: 'It was deleted during the download.' });
        else if (item.latest < f.item.latest) report.problems.push({ path: f.shown, reason: 'Only an older version than the one listed is there now.' });
        else if ((item.size ?? 0) > p.limit) report.problems.push({ path: f.shown, reason: tooLarge(item, p.limit) });
        else if (item.latest !== f.item.latest) changed.push({ ...f, item });
        else report.problems.push({ path: f.shown, reason });
      }
      progress.files -= changed.length;
      if (!await ends(changed)) lost(failed);
    }
    await sink.end();
  } catch (e) {
    report.stopped = e instanceof Stopped ? e.message : text(e);
    report.signIn = e instanceof Stopped && e.why === 'signin';
    // What is ready is still stored, unless this browser may keep nothing of the account.
    if (!(e instanceof Stopped && e.why === 'removed')) await sink.end(true).catch(() => {});
  }
  if (o.each) {
    // By count: two files may have the same path.
    const named = new Map<string, number>();
    for (const x of report.problems.slice(told)) named.set(x.path, (named.get(x.path) ?? 0) + 1);
    for (const f of p.files) if (!saved(o.done, f)) {
      const n = named.get(f.shown) ?? 0;
      if (n) named.set(f.shown, n - 1); else report.problems.push({ path: f.shown, reason: 'It was not reached.' });
    }
    report.each = true;
  }
  await o.keep(o.done).catch(() => {});
  return report;
}

export const missing = (r: Report) => r.total - r.saved - r.earlier;

// listText is the list the person keeps, or sends to support.
export function listText(r: Report, drive: string, now = new Date()): string {
  const lines = [`Download from ${drive}, ${now.toLocaleString()}`, `${r.saved + r.earlier} of ${r.total} files saved.`];
  if (r.stopped) lines.push('', `Stopped early: ${r.stopped}${r.each ? '' : ' Files not reached are not listed one by one.'}`);
  const part = (title: string, rows: string[]) => { if (rows.length) lines.push('', title, ...rows); };
  part('NOT SAVED', r.problems.map(x => `${x.path}: ${x.reason}`));
  part('WORKSPACES NOT OPENED', r.closed.map(x => `${x.path}: ${x.reason}`));
  part('SAVED UNDER ANOTHER NAME', r.renamed.map(x => `${x.from} -> ${x.to}`));
  return lines.join('\r\n') + '\r\n';
}

// disk turns a failed write of ours into the end of the download, and leaves read's errors alone.
const disk = <T>(work: Promise<T>): Promise<T> => work.catch(() => { throw new Stopped(DISK); });
// named is disk for what takes a name.
const named = <T>(work: Promise<T>): Promise<T> => work.catch(e => { throw e instanceof TypeError ? new NameRefused() : new Stopped(DISK); });

// intoFolder writes into a folder the person picked. A file appears only once its content passed
// every check (close), however large it is. It never writes over a file that is not empty: one it
// saved before, of the same version and size, is left (kept), any other stays and ours gets a number.
export function intoFolder(root: FileSystemDirectoryHandle): Sink {
  const dirs = new Map<string, Promise<FileSystemDirectoryHandle>>([['', Promise.resolve(root)]]);
  const dir = (path: string[]): Promise<FileSystemDirectoryHandle> => {
    const id = path.join('/');
    let d = dirs.get(id);
    if (!d) { d = dir(path.slice(0, -1)).then(up => up.getDirectoryHandle(path.at(-1)!, { create: true })); dirs.set(id, d); }
    return d;
  };
  const used = async (d: FileSystemDirectoryHandle, name: string) => {
    try { return (await (await d.getFileHandle(name)).getFile()).size > 0; } catch (e) {
      if (e instanceof DOMException && e.name === 'NotFoundError') return false;
      if (e instanceof DOMException && e.name === 'TypeMismatchError') return true; // a folder
      throw e;
    }
  };
  return {
    folder: async path => { await named(dir(path)); },
    async file(f, read, saved) {
      const d = await named(dir(f.path.slice(0, -1)));
      const name = f.path.at(-1)!, dot = name.lastIndexOf('.'), at = dot > 0 ? dot : name.length;
      let to = name;
      for (let n = 2; await named(used(d, to)); n++) to = `${name.slice(0, at)} (${n})${name.slice(at)}`;
      const out = await named(d.getFileHandle(to, { create: true }).then(h => h.createWritable()));
      try { await read(piece => disk(out.write(piece as Uint8Array<ArrayBuffer>))); } catch (e) {
        await out.abort().catch(() => {});
        await d.removeEntry(to).catch(() => {});
        throw e;
      }
      await disk(out.close());
      saved(f, [...f.path.slice(0, -1), to]);
    },
    end: async () => {},
  };
}

// stillThere drops from done what is no longer in the folder at the size it was saved with.
export async function stillThere(root: FileSystemDirectoryHandle, files: Wanted[], done: Done): Promise<Done> {
  const out: Done = {};
  for (const f of files) {
    if (!saved(done, f)) continue;
    const { path } = done[key(f)];
    try {
      let d = root;
      for (const p of path.slice(0, -1)) d = await d.getDirectoryHandle(p);
      if ((await (await d.getFileHandle(path.at(-1)!)).getFile()).size === f.item.size) out[key(f)] = done[key(f)];
    } catch { /* not there: saved again */ }
  }
  return out;
}

const CRC = Uint32Array.from({ length: 256 }, (_, n) => { for (let k = 0; k < 8; k++) n = n & 1 ? 0xedb88320 ^ n >>> 1 : n >>> 1; return n; });
export const crc32 = (piece: Uint8Array, crc = 0) => { let c = ~crc; for (let i = 0; i < piece.length; i++) c = CRC[(c ^ piece[i]) & 255] ^ c >>> 8; return ~c >>> 0; };

// Zip is one archive without compression, built from Blobs. Under 4 GiB and 65,535 entries, which
// intoZips keeps to, the plain format is enough. now is the date every entry carries.
export class Zip {
  private parts: Blob[] = [];
  private directory: Uint8Array<ArrayBuffer>[] = [];
  size = 0;
  get entries() { return this.directory.length; }
  constructor(private readonly now = new Date()) {}
  add(path: string, content: Blob[], size: number, crc: number) {
    const name = new TextEncoder().encode(path), d = this.now;
    const head = (central: boolean) => {
      const at = central ? 46 : 30, b = new Uint8Array(at + name.length), v = new DataView(b.buffer), o = central ? 2 : 0;
      v.setUint32(0, central ? 0x02014b50 : 0x04034b50, true);
      if (central) v.setUint16(4, 20, true);
      v.setUint16(4 + o, 20, true);
      v.setUint16(6 + o, 0x0800, true); // the name is UTF-8
      v.setUint16(10 + o, d.getHours() << 11 | d.getMinutes() << 5 | d.getSeconds() >> 1, true);
      v.setUint16(12 + o, d.getFullYear() - 1980 << 9 | d.getMonth() + 1 << 5 | d.getDate(), true);
      v.setUint32(14 + o, crc, true);
      v.setUint32(18 + o, size, true);
      v.setUint32(22 + o, size, true);
      v.setUint16(26 + o, name.length, true);
      if (central) { v.setUint32(38, path.endsWith('/') ? 0x10 : 0, true); v.setUint32(42, this.size, true); }
      b.set(name, at);
      return b;
    };
    const local = head(false);
    this.directory.push(head(true));
    this.parts.push(new Blob([local]), ...content);
    this.size += local.length + size;
  }
  blob(): Blob {
    const end = new DataView(new ArrayBuffer(22)), length = this.directory.reduce((n, d) => n + d.length, 0);
    end.setUint32(0, 0x06054b50, true);
    end.setUint16(8, this.entries, true);
    end.setUint16(10, this.entries, true);
    end.setUint32(12, length, true);
    end.setUint32(16, this.size, true);
    return new Blob([...this.parts, ...this.directory, end.buffer], { type: 'application/zip' });
  }
}

// ENTRIES is how many files and folders one zip takes.
const ENTRIES = 60000;

// intoZips puts files into zip files of about limit bytes; a larger file gets one of its own. give
// hands a finished one to the person and resolves once they saved it: only then do its files count.
export function intoZips(limit: number, give: (zip: Blob, number: number) => Promise<void>, first = 1): Sink {
  let zip = new Zip(), number = first, inside: (() => void)[] = [];
  const flush = async () => {
    if (!zip.entries) return;
    await give(zip.blob(), number++);
    for (const done of inside) done();
    zip = new Zip(); inside = [];
  };
  // room gives the zip away before what is next would make it too large, so that both are never held.
  const room = async (size: number) => { if (zip.entries && (zip.size + size > limit || zip.entries >= ENTRIES)) await flush(); };
  return {
    folder: async path => { await room(0); zip.add(path.join('/') + '/', [], 0, 0); },
    async file(f, read, saved) {
      await room(f.item.size ?? 0);
      const parts: Blob[] = [];
      let size = 0, crc = 0, held: Uint8Array[] = [], waiting = 0;
      const pack = () => { if (waiting) parts.push(new Blob(held as Uint8Array<ArrayBuffer>[])); held = []; waiting = 0; };
      await read(async piece => { held.push(piece); waiting += piece.length; size += piece.length; crc = crc32(piece, crc); if (waiting >= 1 << 22) pack(); });
      pack();
      await room(size);
      zip.add(f.path.join('/'), parts, size, crc);
      inside.push(() => saved(f, f.path));
      if (zip.size >= limit) await flush();
    },
    // A stop before the first file leaves nothing worth a zip.
    end: async stopped => { if (!stopped || inside.length) await flush(); },
  };
}

// The record of what is saved lives beside the kept histories: a wipe forgets it with them. It stays
// after a sign-out, so that the download goes on after the next sign-in, and it holds names: so it is
// sealed under the account's key.
export type DoneStore = { get(): Promise<Done>; put(done: Done): Promise<void> };
export const doneStore = (s: VaultSession, how: 'folder' | 'zip'): DoneStore => ({
  get: async (): Promise<Done> => {
    try {
      const v: unknown = JSON.parse(s.openNote(String(await s.kept.get(s.user, 'export-' + how))));
      return v && typeof v === 'object' ? v as Done : {};
    } catch { return {}; }
  },
  put: async (done: Done) => { try { await s.kept.put(s.user, 'export-' + how, s.sealNote(JSON.stringify(done))); } catch { /* the next one is kept */ } },
});
// pageStore keeps that record on this page only: nothing of a released workspace stays in the browser.
export const pageStore = (): DoneStore => { let now: Done = {}; return { get: async () => ({ ...now }), put: async done => { now = { ...done }; } }; };
// forgetDone drops both records of an account that signs out by itself. One whose sign-in only ran out goes on later.
export const forgetDone = (user: string) => histories.drop(user, ['export-folder', 'export-zip']).catch(() => {});
