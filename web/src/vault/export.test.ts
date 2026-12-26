import { describe, expect, it } from 'vitest';
import { HttpError } from '../pages/drive/client';
import { ClockWrong } from './bridge';
import { AckRequired, DeviceWiped, PinChanged, SeenRefused, SignInAgain, VaultRefused } from './client';
import type { Item, VaultSession } from './client';
import { Stopped, Zip, crc32, doneStore, intoFolder, intoZips, listText, missing, plan, safeName, save, stillThere } from './export';
import type { Done, Options, Place, Sink } from './export';
import { FakeFolder } from './fake.test-support';

const enc = new TextEncoder(), dec = new TextDecoder();
const read = (b: Blob) => new Promise<Uint8Array>((resolve, reject) => { const r = new FileReader(); r.onload = () => resolve(new Uint8Array(r.result as ArrayBuffer)); r.onerror = () => reject(r.error); r.readAsArrayBuffer(b); });

// Files is a session as export.ts uses it: workspaces of items, whose content each test can break.
class Files {
  opened: string[] = [];
  reads: string[] = [];
  current = '';
  reduced = false;
  busy = 0;
  opens: () => void = () => {};
  refuse: Record<string, string> = {};
  content = new Map<string, () => Promise<Uint8Array[]>>();
  up: () => void = () => {};
  constructor(readonly tree: Record<string, Item[]>) {}
  expected: string[] = [];
  refused: string[] = [];
  kinds: (string | undefined)[] = [];
  expectVault(w: string, v: string, kind?: string) { this.kinds.push(kind); this.expected.push(`${w} ${v}`); if (this.refused.includes(v)) throw new Error('not the one'); }
  async open(v: string) { this.opened.push(v); this.opens(); if (this.refuse[v]) throw new Error(this.refuse[v]); this.current = v; }
  async loadTree() {}
  assurance() { return { reduced: this.reduced }; }
  confirmed: string[] = [];
  confirmReduced() { this.confirmed.push(this.current); }
  list(parent: string) { return this.tree[this.current].filter(i => i.parent === parent); }
  all() { return this.tree[this.current]; }
  forgot: string[] = [];
  acceptKey(id: string, fingerprint: string) { this.forgot.push(`key ${id} ${fingerprint}`); }
  async recheck(v: string) { this.forgot.push(`record ${v}`); }
  async acknowledge(ack: string) { this.forgot.push(`restart ${ack}`); this.current = this.opened.at(-1)!; }
  async reachable() { this.up(); }
  async read(v: string, item: Item, write: (p: Uint8Array) => Promise<void>) {
    if (v !== this.current) throw new Error('another workspace is open');
    this.reads.push(`${item.id}@${item.latest}`);
    for (const p of await (this.content.get(item.id) ?? (async () => [enc.encode('content of '), enc.encode(item.id)]))()) await write(p);
  }
  get session() { return this as unknown as VaultSession; }
}
const file = (id: string, name: string, parent = '', over: Partial<Item> = {}): Item => ({ id, kind: 'file', parent, state: 'live', latest: 1, size: 11 + id.length, name, ...over });
const folder = (id: string, name: string, parent = '', over: Partial<Item> = {}): Item => ({ id, kind: 'folder', parent, state: 'live', latest: 0, name, ...over });
const MINE: Place[] = [{ workspace: 'w1', vault: 'v1', name: 'My files' }];
const never = () => false;
const planned = (f: Files, places = MINE, limit = Infinity) => plan(f.session, places, limit, { stopped: never, waiting: () => {}, wait: async () => {} });
const options = (over: Partial<Options> = {}): Options => ({ done: {}, keep: async () => {}, stopped: never, on: () => {}, wait: async () => {}, ...over });

describe('names', () => {
  it.each([
    ['plan.txt', 'plan.txt'], ['a/b:c*?.txt', 'a_b_c__.txt'], ['back\\slash', 'back_slash'], ['tab\there', 'tab_here'],
    ['ends with dot.', 'ends with dot_'], ['ends with space ', 'ends with space_'], ['..', '__'], ['', '_'],
    ['CON', '_CON'], ['nul.txt', '_nul.txt'], ['com1.tar.gz', '_com1.tar.gz'], ['console.txt', 'console.txt'],
    ['page.url', 'page.url_'], ['x.LNK', 'x.LNK_'], ['e\u0301.txt', '\u00e9.txt'], ['日本語.pdf', '日本語.pdf'],
    ['invoice\u202efdp.exe', 'invoice_fdp.exe'], ['a\u2066b\u2069c.txt', 'a_b_c.txt'], ['\u200fx.txt', '_x.txt'], ['x.lnk\u200b', 'x.lnk_'], ['x\u0085\u2028y', 'x__y'],
    ['\u0645\u06cc\u200c\u062e.txt', '\u0645\u06cc\u200c\u062e.txt'], ['\ud83d\udc69\u200d\ud83d\udcbb.txt', '\ud83d\udc69\u200d\ud83d\udcbb.txt'],
  ])('%j becomes %j', (name, want) => { expect(safeName(name, new Set())).toBe(want); });

  it('numbers names that differ only in upper and lower case, or in how an accent is written', () => {
    const taken = new Set<string>();
    expect(['Photo.JPG', 'photo.jpg', 'PHOTO.jpg', '\u00e9', 'e\u0301'].map(n => safeName(n, taken))).toEqual(['Photo.JPG', 'photo (2).jpg', 'PHOTO (3).jpg', '\u00e9', '\u00e9 (2)']);
  });

  it('cuts a very long name before its ending, never inside a character', () => {
    const out = safeName('😀'.repeat(100) + '.jpg', new Set());
    expect(out).toBe('😀'.repeat(59) + '.jpg');
  });

  // What the cut leaves is judged like any name, and what is added still fits.
  it.each([
    ['a dot', 'a'.repeat(239) + '.' + 'b'.repeat(30), 'a'.repeat(239) + '_'],
    ['a space', 'a'.repeat(239) + ' ' + 'b'.repeat(30), 'a'.repeat(239) + '_'],
    ['.lnk', 'a'.repeat(236) + '.lnk' + 'b'.repeat(30), 'a'.repeat(235) + '.lnk_'],
    ['.lnk as its own ending', 'a'.repeat(260) + '.lnk', 'a'.repeat(235) + '.lnk_'],
  ])('cleans what a cut leaves: %s', (_what, name, want) => { expect(safeName(name, new Set())).toBe(want); });
});

describe('plan', () => {
  it('lists the live files of every ticked workspace, each in a folder of its own', async () => {
    const f = new Files({
      v1: [folder('d1', 'Trip'), file('a', 'a.txt', 'd1'), file('b', 'b.txt'), file('t', 'gone.txt', '', { state: 'trashed' }), folder('d2', 'Old', '', { state: 'trashed' }), file('u', 'under.txt', 'd2')],
      v2: [folder('d3', 'Empty')],
    });
    const p = await planned(f, [...MINE, { workspace: 'w2', vault: 'v2', name: 'my files' }]);
    expect(p.files.map(x => x.path.join('/'))).toEqual(['My files/Trip/a.txt', 'My files/b.txt']);
    expect(p.folders.map(x => x.join('/'))).toEqual(['My files', 'My files/Trip', 'my files (2)', 'my files (2)/Empty']);
    expect(p.size).toBe(24);
    expect(p.renamed).toEqual([{ from: 'my files', to: 'my files (2)' }]);
  });

  it('names what it leaves out: too large, no content, a workspace that does not open or was never compared', async () => {
    const f = new Files({ v1: [file('big', 'film.mov', '', { size: 5e9 }), file('n', 'never.txt', '', { latest: 0 }), file('x', 'not shown', '', { name_error: true })], v2: [] });
    f.refuse.v2 = 'closed today';
    const p = await planned(f, [...MINE, { workspace: 'w2', vault: 'v2', name: 'Team' }], 4e9);
    expect(p.problems.map(x => x.path)).toEqual(['My files/film.mov', 'My files/never.txt']);
    expect(p.problems[0].reason).toMatch(/^It is .* and this browser can save files up to /);
    expect(p.closed).toEqual([{ path: 'Team', reason: 'closed today' }]);
    expect(p.files.map(x => x.path.at(-1))).toEqual(['Unreadable name x']);
    expect(p.renamed).toEqual([{ from: 'My files/Unreadable name x', to: 'My files/Unreadable name x' }]);
    f.reduced = true;
    expect((await planned(f)).closed[0]).toMatchObject({ reason: expect.stringContaining('nothing earlier to compare it with'), vault: 'v1', ask: 'unknown' });
    expect(f.confirmed).toEqual([]);
    expect((await planned(f, [{ ...MINE[0], accepted: ['another question'] }])).closed).toHaveLength(1);
    expect((await planned(f, [{ ...MINE[0], accepted: ['unknown'] }])).files).toHaveLength(2);
    expect(f.confirmed).toEqual(['v1']); // the files view need not ask again
  });
});

describe('a name', () => {
  it('that hides its ending is changed, and the list says so', async () => {
    const p = await planned(new Files({ v1: [file('a', 'invoice\u202efdp.exe')] }));
    expect(p.renamed).toEqual([{ from: 'My files/invoice\u202efdp.exe', to: 'My files/invoice_fdp.exe' }]);
  });

  it('that this browser refuses is that file\'s or folder\'s problem, and the rest is saved', async () => {
    const f = new Files({ v1: [folder('d1', 'bad one'), file('a', 'inside.txt', 'd1'), file('b', 'bad.txt'), file('c', 'good.txt')] }), root = new FakeFolder();
    root.refuses = n => n.startsWith('bad');
    const p = await planned(f), r = await save(f.session, p, intoFolder(root.handle), options());
    expect(r.stopped).toBe('');
    expect(Object.keys(root.files())).toEqual(['My files/good.txt']);
    expect(r.problems.map(x => x.path).sort()).toEqual(['My files/bad one', 'My files/bad one/inside.txt', 'My files/bad.txt']);
    expect(new Set(r.problems.map(x => x.reason))).toEqual(new Set(['This browser refuses its name.']));
  });
});

describe('the encrypted folder this browser knows', () => {
  it('is the only one that opens, each time a workspace is opened', async () => {
    const f = new Files({ v1: [file('a', 'a.txt')], v2: [file('b', 'b.txt')] }), places = [...MINE, { workspace: 'w2', vault: 'v2', name: 'Team' }];
    f.refused = ['v2'];
    const first = await planned(f, places);
    expect([first.closed, f.opened]).toEqual([[{ path: 'Team', reason: 'not the one' }], ['v1']]);
    f.refused = [];
    const p = await planned(f, places);
    f.expected = []; f.opened = []; f.refused = ['v2'];
    const r = await save(f.session, p, intoFolder(new FakeFolder().handle), options());
    expect([f.expected, f.opened, r.saved, r.stopped, r.closed]).toEqual([['w1 v1', 'w2 v2'], ['v1'], 1, '', [{ path: 'Team', reason: 'not the one' }]]);
  });
});

describe('save into a folder', () => {
  const two = () => new Files({ v1: [folder('d1', 'Trip'), file('a', 'a.txt', 'd1'), file('b', 'b.txt')] });

  it('writes every file, and says how many', async () => {
    const f = two(), root = new FakeFolder(), kept: Done[] = [];
    const r = await save(f.session, await planned(f), intoFolder(root.handle), options({ keep: async d => { kept.push({ ...d }); } }));
    expect(root.files()).toEqual({ 'My files/Trip/a.txt': 'content of a', 'My files/b.txt': 'content of b' });
    expect(r).toMatchObject({ saved: 2, total: 2, problems: [], stopped: '' });
    expect(Object.keys(kept.at(-1)!)).toEqual(['v1:a', 'v1:b']);
  });

  it('leaves no trace of a file whose check fails at the end, names it, and saves the rest', async () => {
    const f = two(), root = new FakeFolder();
    f.content.set('a', async () => { throw new Error('The file revision did not decrypt'); });
    const p = await planned(f);
    let r = await save(f.session, p, intoFolder(root.handle), options());
    expect(f.reads.filter(x => x === 'a@1')).toHaveLength(2); // one more try
    expect(root.files()).toEqual({ 'My files/b.txt': 'content of b' });
    expect(r.problems).toEqual([{ path: 'My files/Trip/a.txt', reason: 'Its content is damaged or incomplete.' }]);
    expect(missing(r)).toBe(1);
    f.content.set('a', async () => { throw new HttpError('Vault unavailable', 503, 'content_missing'); });
    r = await save(f.session, p, intoFolder(new FakeFolder().handle), options());
    expect(r.problems[0].reason).toBe('The server could not send its content.');
    expect(r.saved).toBe(1);
  });

  it('never writes over a file that is there, and goes on with what is missing', async () => {
    const f = two(), root = new FakeFolder({ 'My files/b.txt': 'mine' }), p = await planned(f), done: Done = {};
    let r = await save(f.session, p, intoFolder(root.handle), options({ done }));
    expect(root.files()).toEqual({ 'My files/Trip/a.txt': 'content of a', 'My files/b.txt': 'mine', 'My files/b (2).txt': 'content of b' });
    expect(r.renamed).toEqual([{ from: 'My files/b.txt', to: 'My files/b (2).txt' }]);
    // The next run finds both; one deleted or changed meanwhile is saved again.
    f.reads = [];
    r = await save(f.session, p, intoFolder(root.handle), options({ done: await stillThere(root.handle, p.files, done) }));
    expect(r).toMatchObject({ saved: 0, earlier: 2 });
    expect(f.reads).toEqual([]);
    root.remove('My files/Trip/a.txt');
    root.write('My files/b (2).txt', 'edited');
    expect(await stillThere(root.handle, p.files, done)).toEqual({});
    expect(await stillThere(new FakeFolder().handle, p.files, done)).toEqual({});
    // A newer version is not the one that was saved.
    f.tree.v1[2].latest = 2;
    expect(await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options({ done }))).toMatchObject({ saved: 1, earlier: 1 });
    expect(f.reads).toEqual(['b@2']);
  });

  it('looks again when a file changed or was deleted meanwhile', async () => {
    const f = two(), root = new FakeFolder(), p = await planned(f);
    p.files = p.files.map(x => ({ ...x, item: { ...x.item } }));
    f.content.set('a', async () => { if (f.reads.at(-1) === 'a@1') throw new HttpError('Not found', 404); return [enc.encode('newer')]; });
    f.content.set('b', async () => { throw new HttpError('Not found', 404); });
    f.tree.v1[1].latest = 2;
    f.tree.v1[2].state = 'trashed';
    const r = await save(f.session, p, intoFolder(root.handle), options());
    expect(root.files()).toEqual({ 'My files/Trip/a.txt': 'newer' });
    expect(r.problems).toEqual([{ path: 'My files/b.txt', reason: 'It was deleted during the download.' }]);
  });

  it('leaves out a file that grew past the limit since it was listed', async () => {
    const f = two(), zips: Blob[] = [], p = await planned(f, MINE, 1000);
    p.files = p.files.map(x => ({ ...x, item: { ...x.item } }));
    f.content.set('a', async () => { throw new HttpError('Not found', 404); });
    Object.assign(f.tree.v1[1], { latest: 2, size: 1001 });
    const r = await save(f.session, p, intoZips(1e6, async z => { zips.push(z); }), options());
    expect(r.problems).toEqual([{ path: 'My files/Trip/a.txt', reason: 'It is 1001 B, and this browser can save files up to 1000 B.' }]);
    expect(f.reads).not.toContain('a@2');
    expect(r.saved).toBe(1);
  });

  it('waits out a server that does not answer and goes on, without losing the file', async () => {
    const f = two(), root = new FakeFolder(), waits: number[] = [], waiting: boolean[] = [];
    let down = false;
    f.content.set('a', async () => { if (!waits.length) { down = true; throw new TypeError('Failed to fetch'); } return [enc.encode('a at last')]; });
    f.up = () => { if (down) throw new HttpError('rate_limit_exceeded', 429); };
    const r = await save(f.session, await planned(f), intoFolder(root.handle), options({ wait: async s => { waits.push(s); if (waits.length === 3) down = false; }, on: p => waiting.push(p.waiting) }));
    expect(waits).toEqual([5, 15, 30]);
    expect(waiting).toContain(true);
    expect(waiting.at(-1)).toBe(false);
    expect(r).toMatchObject({ saved: 2, problems: [], stopped: '' });
    expect(root.files()['My files/Trip/a.txt']).toBe('a at last');
  });

  it('slows down at the limit of requests, and never calls a file missing for it', async () => {
    const f = two(), root = new FakeFolder(), waits: number[] = [];
    let refused = 0;
    f.content.set('a', async () => { if (refused++ < 4) throw new HttpError('rate_limit_exceeded', 429); return [enc.encode('a at last')]; });
    const r = await save(f.session, await planned(f), intoFolder(root.handle), options({ wait: async s => { waits.push(s); } }));
    expect(waits).toEqual([5, 15, 30, 60]);
    expect(r).toMatchObject({ saved: 2, problems: [], stopped: '' });
    // One that never ends is a server that is away, not a missing file.
    f.content.set('a', async () => { throw new HttpError('rate_limit_exceeded', 429); });
    const never = await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options());
    expect(never.stopped).toContain('could not be reached for several minutes');
    expect(never.problems).toEqual([]);
  });

  it('waits for storage that is away as for a busy server, and stops when it stays away', async () => {
    const f = two(), waits: number[] = [], wait = async (s: number) => { waits.push(s); };
    let refused = 0;
    f.content.set('a', async () => { if (refused++ < 5) throw new HttpError('Vault unavailable', 503); return [enc.encode('a at last')]; });
    const r = await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options({ wait }));
    expect(waits).toEqual([5, 15, 30, 60, 60]);
    expect(r).toMatchObject({ saved: 2, problems: [], stopped: '' });
    // Content that never comes, while the next file's does, is one file's problem.
    f.content.set('a', async () => { throw new HttpError('Vault unavailable', 503); });
    expect(await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options())).toMatchObject({ saved: 1, stopped: '', problems: [{ path: 'My files/Trip/a.txt', reason: 'The server could not send its content.' }] });
    f.content.set('b', async () => { throw new HttpError('Bad gateway', 502); });
    const away = await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options());
    expect(away.stopped).toContain('could not read its storage');
    expect(missing(away)).toBe(2);
  });

  it.each<[string, () => unknown, string]>([
    ['was restored', () => new VaultRefused('closed after a restore'), 'closed after a restore'],
    ['has no access any more', () => new HttpError('Vault access denied', 403), 'You no longer have access to this workspace.'],
  ])('ends only the workspace that %s, at its first file', async (_name, error, reason) => {
    const f = new Files({ v1: [file('a', 'a.txt'), file('b', 'b.txt')], v2: [file('c', 'c.txt')] }), root = new FakeFolder();
    f.content.set('a', async () => { throw error(); });
    const r = await save(f.session, await planned(f, [...MINE, { workspace: 'w2', vault: 'v2', name: 'Team' }]), intoFolder(root.handle), options());
    expect(f.reads).toEqual(['a@1', 'c@1']);
    expect(root.files()).toEqual({ 'Team/c.txt': 'content of c' });
    expect(r).toMatchObject({ saved: 1, total: 3, stopped: '', problems: [], closed: [{ path: 'My files', reason }] });
  });

  it.each([404, 403])('ends only the folder that the server answers %i for, and names it', async status => {
    const f = new Files({ v1: [file('a', 'a.txt'), file('b', 'b.txt')], v2: [file('c', 'c.txt')] }), root = new FakeFolder(), gone = () => { throw new HttpError('Not found', status); };
    // The first file may only be deleted; the folder itself says that it is all gone.
    f.content.set('a', async () => { if (status === 404) gone(); throw new TypeError('Failed to fetch'); });
    f.up = gone;
    const r = await save(f.session, await planned(f, [{ workspace: 'v1', vault: 'v1', kind: 'people', name: 'Budget' }, { workspace: 'w2', vault: 'v2', name: 'Team' }]), intoFolder(root.handle), options());
    expect(root.files()).toEqual({ 'Team/c.txt': 'content of c' });
    expect(r).toMatchObject({ saved: 1, total: 3, stopped: '', closed: [{ path: 'Budget', reason: 'You no longer have access to this folder.' }] });
    expect(missing(r)).toBe(2);
    expect(f.kinds.slice(0, 2)).toEqual(['people', undefined]);
  });

  it('stops at once when the sign-in\'s time at KyIdentity is over, also while it lists', async () => {
    const f = two(), places = [...MINE, { workspace: 'w2', vault: 'v2', name: 'Team' }];
    f.tree.v2 = [file('c', 'c.txt')];
    const p = await planned(f, places);
    f.opens = () => { if (f.opened.at(-1) === 'v2') throw new SignInAgain(); };
    f.opened = [];
    expect(await save(f.session, p, intoFolder(new FakeFolder().handle), options())).toMatchObject({ saved: 2, total: 3, signIn: true, stopped: expect.stringContaining('Your sign-in ended') });
    f.opens = () => { throw new SignInAgain(); };
    f.opened = [];
    await expect(planned(f, places)).rejects.toMatchObject({ why: 'signin' });
    expect(f.opened).toEqual(['v1']);
  });

  it('asks each question of a workspace once, and does what the answer says', async () => {
    const f = two(), asks: unknown[] = [new PinChanged('changed', 'key', 'u2', 'fp2'), new SeenRefused('refused'), new AckRequired(undefined, 'h1')];
    const from = (left: unknown[]) => { f.opens = () => { const e = left.shift(); if (e) throw e; }; };
    const accepted: string[] = [];
    for (const [i, ask] of ['key:u2:fp2', 'recheck', 'h1'].entries()) {
      from(asks.slice(0, i + 1));
      expect((await planned(f, [{ ...MINE[0], accepted: [...accepted] }])).closed).toEqual([expect.objectContaining({ vault: 'v1', ask })]);
      accepted.push(ask);
    }
    f.forgot = [];
    from(asks.slice());
    expect((await planned(f, [{ ...MINE[0], accepted }])).files).toHaveLength(2);
    expect(f.forgot).toEqual(['key u2 fp2', 'record v1', 'restart h1']);
    // The same person's next key, a second refusal and a changed founder are asked about anew, or not at all.
    for (const [e, ask] of [[new PinChanged('changed', 'key', 'u2', 'fp3'), 'key:u2:fp3'], [new PinChanged('changed', 'vault', 'v1', 'fp3'), undefined]] as const) {
      from([e]);
      expect((await planned(f, [{ ...MINE[0], accepted }])).closed[0].ask).toBe(ask);
    }
    from([new SeenRefused('refused'), new SeenRefused('refused')]);
    expect((await planned(f, [{ ...MINE[0], accepted }])).closed).toHaveLength(1);
  });

  it('waits to open a workspace too, whether KyDrive or KyIdentity is busy', async () => {
    const f = two(), waits: number[] = [], said: boolean[] = [], pause = { stopped: never, waiting: (now: boolean) => said.push(now), wait: async (s: number) => { waits.push(s); } };
    let turn = 0;
    f.opens = () => { if (turn++ === 0) throw new HttpError('rate_limit_exceeded', 429); if (turn === 2) { f.busy++; throw new Error('The record could not be read'); } };
    const p = await plan(f.session, MINE, Infinity, pause);
    expect(p).toMatchObject({ closed: [], files: [{}, {}] });
    expect([waits, said]).toEqual([[5, 15], [true, true, false]]);
    turn = 0;
    const r = await save(f.session, p, intoFolder(new FakeFolder().handle), options({ wait: pause.wait }));
    expect(r).toMatchObject({ saved: 2, stopped: '' });
    expect(waits).toEqual([5, 15, 5, 15]);
  });

  it('lists the other workspaces when one never answers, and waits for it only once', async () => {
    const f = new Files({ v1: [], v2: [], v3: [file('a', 'a.txt')] }), waits: number[] = [];
    f.opens = () => { if (f.opened.at(-1) !== 'v3') throw new HttpError('Vault unavailable', 503); };
    const p = await plan(f.session, ['v1', 'v2', 'v3'].map(v => ({ workspace: 'w-' + v, vault: v, name: v })), Infinity, { stopped: never, waiting: () => {}, wait: async s => { waits.push(s); } });
    expect(p.closed.map(x => x.path)).toEqual(['v1', 'v2']);
    expect(p.files).toHaveLength(1);
    expect(waits.reduce((a, b) => a + b, 0)).toBe(290);
  });

  it('ends a wait at once when the person stops', async () => {
    const f = two(), at = Date.now();
    let stop = false;
    f.opens = () => { throw new TypeError('Failed to fetch'); };
    await expect(plan(f.session, MINE, Infinity, { stopped: () => stop, waiting: () => { setTimeout(() => { stop = true; }, 50); } })).rejects.toBeInstanceOf(Stopped);
    expect(Date.now() - at).toBeLessThan(2000);
  });

  it.each<[string, () => unknown, string]>([
    ['the server stays away', () => new TypeError('Failed to fetch'), 'could not be reached for several minutes'],
    ['the sign-in ended', () => new HttpError('device_revoked', 401, '', '', '', false), 'Your sign-in ended'],
    ['the browser was removed', () => new HttpError('device_wipe_pending', 401), 'This browser was removed'],
    ['the organization may not export any more', () => new HttpError('Your organization is not active', 403, 'org_not_active'), 'Access has ended'],
    ['the browser was wiped', () => new DeviceWiped(), 'This browser was removed'],
  ])('stops, and says why, when %s', async (_name, error, want) => {
    const f = two();
    f.content.set('a', async () => { throw error(); });
    f.up = () => { throw error(); };
    const r = await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options());
    expect(r.stopped).toContain(want);
    expect(missing(r)).toBe(2);
  });

  it('stops at the first file when the clock of this computer is wrong', async () => {
    const f = two();
    f.content.set('a', async () => { throw new ClockWrong(); });
    const r = await save(f.session, await planned(f), intoFolder(new FakeFolder().handle), options());
    expect(r.stopped).toContain("Your computer's clock is wrong");
    expect(f.reads).toHaveLength(1); // the server answers, but no other file would open either
    expect(missing(r)).toBe(2);
  });

  it('stops at once when the disk is full, and when the user says so', async () => {
    const f = two(), root = new FakeFolder();
    root.full = true;
    let r = await save(f.session, await planned(f), intoFolder(root.handle), options());
    expect(r.stopped).toContain('The disk may be full');
    expect(f.reads).toHaveLength(1);
    expect(root.files()).toEqual({});
    let pieces = 0;
    const ok = new FakeFolder();
    r = await save(f.session, await planned(f), intoFolder(ok.handle), options({ stopped: () => pieces > 0, on: p => { if (p.bytes) pieces++; } }));
    expect(r.stopped).toBe('You stopped it.');
    expect(ok.files()).toEqual({}); // the file under way is dropped
  });
});

// entries reads a zip back through its directory.
async function entries(zip: Blob) {
  const b = await read(zip), v = new DataView(b.buffer, b.byteOffset, b.length), end = b.length - 22, out: Record<string, string> = {};
  expect(v.getUint32(end, true)).toBe(0x06054b50);
  let at = v.getUint32(end + 16, true);
  for (let n = v.getUint16(end + 10, true); n; n--) {
    const [crc, size, length, local] = [v.getUint32(at + 16, true), v.getUint32(at + 24, true), v.getUint16(at + 28, true), v.getUint32(at + 42, true)];
    const name = dec.decode(b.subarray(at + 46, at + 46 + length)), start = local + 30 + v.getUint16(local + 26, true), content = b.subarray(start, start + size);
    expect(dec.decode(b.subarray(local + 30, start))).toBe(name);
    expect([v.getUint16(at + 8, true), v.getUint16(local + 6, true)]).toEqual([0x800, 0x800]); // UTF-8 names
    expect(crc32(content)).toBe(crc);
    out[name] = dec.decode(content);
    at += 46 + length;
  }
  expect(at).toBe(end);
  return out;
}

describe('save into zip files', () => {
  it('knows the standard checksum', () => { expect(crc32(enc.encode('123456789'))).toBe(0xcbf43926); expect(crc32(enc.encode('6789'), crc32(enc.encode('12345')))).toBe(0xcbf43926); });

  it('fills zip files up to the limit, gives a large file its own, and keeps empty folders', async () => {
    const f = new Files({ v1: [folder('d', 'Leer ü'), file('a', '1.txt'), file('b', '2.txt'), file('big', '3.txt'), file('c', '4.txt')] });
    f.content.set('big', async () => [enc.encode('x'.repeat(400))]);
    const zips: Blob[] = [], numbers: number[] = [];
    const r = await save(f.session, await planned(f), intoZips(300, async (z, n) => { zips.push(z); numbers.push(n); }), options());
    expect(await Promise.all(zips.map(entries))).toEqual([
      { 'My files/': '', 'My files/Leer ü/': '', 'My files/1.txt': 'content of a', 'My files/2.txt': 'content of b' },
      { 'My files/3.txt': 'x'.repeat(400) }, { 'My files/4.txt': 'content of c' }]);
    expect(numbers).toEqual([1, 2, 3]);
    expect(r).toMatchObject({ saved: 4, stopped: '' });
  });

  it('gives what is ready before it stops, but nothing once this browser was removed', async () => {
    for (const [error, given] of [[new TypeError('Failed to fetch'), 1], [new DeviceWiped(), 0]] as const) {
      const f = new Files({ v1: [file('a', '1.txt'), file('b', '2.txt')] }), zips: Blob[] = [], done: Done = {};
      f.content.set('b', async () => { throw error; });
      f.up = () => { throw error; };
      const r = await save(f.session, await planned(f), intoZips(1e6, async z => { zips.push(z); }), options({ done }));
      expect(r.stopped).not.toBe('');
      expect([zips.length, r.saved, Object.keys(done).length]).toEqual([given, given, given]);
      if (given) expect(Object.keys(await entries(zips[0]))).toEqual(['My files/', 'My files/1.txt']);
    }
  });

  it('gives no zip of nothing but folders after a stop, but one of a drive that has only folders', async () => {
    const f = new Files({ v1: [folder('d', 'Trip'), file('a', 'a.txt', 'd')] }), zips: Blob[] = [], into = () => intoZips(1e6, async z => { zips.push(z); });
    expect((await save(f.session, await planned(f), into(), options({ stopped: () => true }))).stopped).not.toBe('');
    expect(zips).toEqual([]);
    await save(new Files({ v1: [folder('d', 'Trip')] }).session, await planned(new Files({ v1: [folder('d', 'Trip')] })), into(), options());
    expect(Object.keys(await entries(zips[0]))).toEqual(['My files/', 'My files/Trip/']);
  });

  it('gives a zip away before it loads a file that has no room in it', async () => {
    const f = new Files({ v1: [file('a', '1.txt', '', { size: 200 }), file('b', '2.txt', '', { size: 200 })] }), order: string[] = [];
    for (const id of ['a', 'b']) f.content.set(id, async () => { order.push('load ' + id); return [enc.encode('x'.repeat(200))]; });
    await save(f.session, await planned(f), intoZips(450, async () => { order.push('zip'); }), options());
    expect(order).toEqual(['load a', 'zip', 'load b', 'zip']);
  });

  it('takes 60,000 files and folders in one zip', async () => {
    const zips: number[] = [], sink = intoZips(1e9, async z => { const b = await read(z); zips.push(new DataView(b.buffer).getUint16(b.length - 12, true)); });
    for (let i = 0; i < 60001; i++) await sink.folder([String(i)]);
    await sink.end();
    expect(zips).toEqual([60000, 1]);
  });

  it('asks again when a workspace has nothing left to be compared with once it is saved', async () => {
    const f = new Files({ v1: [file('a', 'a.txt')], v2: [file('b', 'b.txt')] }), root = new FakeFolder();
    const p = await planned(f, [...MINE, { workspace: 'w2', vault: 'v2', name: 'Team', accepted: ['unknown'] }]);
    f.reduced = true;
    const r = await save(f.session, p, intoFolder(root.handle), options());
    expect(root.files()).toEqual({ 'Team/b.txt': 'content of b' }); // the person said yes to Team only
    expect(r).toMatchObject({ saved: 1, total: 2, closed: [{ path: 'My files', vault: 'v1', ask: 'unknown' }] });
    expect(p.closed).toEqual([]);
  });

  it.each([['asked about', true], ['an older version', false]])('never saves an older version than the one listed (%s)', async (_how, reduced) => {
    const f = new Files({ v1: [file('a', 'a.txt', '', { latest: 3 })] }), root = new FakeFolder(), p = await planned(f);
    // The listed version is refused; the workspace opened for the second look is behind it.
    f.content.set('a', async () => { f.tree.v1 = [file('a', 'a.txt', '', { latest: 2 })]; f.reduced = reduced; throw new Error('not in the tree'); });
    const r = await save(f.session, p, intoFolder(root.handle), options());
    expect(root.files()).toEqual({});
    expect(f.reads).toEqual(['a@3', 'a@3']);
    expect(r.problems).toEqual([{ path: 'My files/a.txt', reason: reduced ? 'Its content is damaged or incomplete.' : 'Only an older version than the one listed is there now.' }]);
    expect(r.closed.length).toBe(reduced ? 1 : 0);
  });

  it('counts a file only once its zip file was saved', async () => {
    const f = new Files({ v1: [file('a', '1.txt'), file('b', '2.txt')] }), done: Done = {};
    let given = 0;
    const sink: Sink = intoZips(60, async () => { if (given++) throw new Error('not saved'); });
    const r = await save(f.session, { ...await planned(f), folders: [] }, sink, options({ done }));
    expect(Object.keys(done)).toEqual(['v1:a']);
    expect(r).toMatchObject({ saved: 1, total: 2, stopped: 'not saved' });
  });

  it('makes a zip that says it is empty when there is nothing in it', async () => { expect(await entries(new Zip().blob())).toEqual({}); });
});

describe('the list', () => {
  it('names every missing and renamed file', () => {
    const t = listText({ saved: 1, earlier: 1, total: 3, problems: [{ path: 'My files/x', reason: 'Its content is damaged.' }], closed: [{ path: 'Team', reason: 'no' }], renamed: [{ from: 'a', to: 'b' }], stopped: '' }, 'KyDrive', new Date(0));
    expect(t.split('\r\n').slice(1)).toEqual(['2 of 3 files saved.', '', 'NOT SAVED', 'My files/x: Its content is damaged.', '', 'WORKSPACES NOT OPENED', 'Team: no', '', 'SAVED UNDER ANOTHER NAME', 'a -> b', '']);
  });
  it('keeps the record per way of saving, sealed, and lives without storage', async () => {
    const m = new Map<string, unknown>(), held = { get: async (u: string, v: string) => m.get(u + v), put: async (u: string, v: string, h: unknown) => { m.set(u + v, h); } };
    const by = (kept: object) => ({ user: 'u1', kept, sealNote: (n: string) => btoa(n), openNote: (n: string) => atob(n) }) as unknown as VaultSession;
    const done: Done = { a: { latest: 1, path: ['Budget.xlsx'] } };
    await doneStore(by(held), 'zip').put(done);
    expect(JSON.stringify([...m])).not.toContain('Budget');
    expect(await doneStore(by(held), 'folder').get()).toEqual({});
    expect(await doneStore(by(held), 'zip').get()).toEqual(done);
    const broken = by({ get: async () => { throw new Error(); }, put: async () => { throw new Error(); } });
    await doneStore(broken, 'zip').put({});
    expect(await doneStore(broken, 'zip').get()).toEqual({});
    const locked = { ...by(held), sealNote: () => { throw new Error('locked'); }, openNote: () => { throw new Error('locked'); } } as unknown as VaultSession;
    await doneStore(locked, 'zip').put({});
    expect(await doneStore(locked, 'zip').get()).toEqual({});
    expect(await doneStore(by(held), 'zip').get()).toEqual(done);
  });
});
