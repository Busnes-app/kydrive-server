import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { Bucket, FakeLocks, FakeRecord, FakeVault, RECOVERY, SECRET_KEY, keptFor, seal } from './fake.test-support';
import { ACCOUNT_TOO_MANY, AckRequired, CANCELLED_DAMAGED, AGAIN, CHECKING, CHUNK, CROWDED, FeedRolledBack, FILE_CHANGED, MAYBE_SAVED, NO_RECORD_CONFIG, NO_RESERVE_CONFIG, NOT_SAVED, PinChanged, SeenRefused, SignInAgain, TOO_MANY, VAULT_HELD, VaultChanged, VaultRefused, VaultSession, fingerprint, openFolders, recordFull, tooManyVaults, lockVaultSession, resetVaultSession, vaultSession } from './client';
import type { Item, Kept } from './client';
import { ClockWrong, toBase64, wrap } from './bridge';
import type { Transport } from './bridge';
import { KEY, plan } from './export';
import { SeenRecord } from './seen';
import type { Histories } from './history';
import { HttpError, PAUSED } from '../pages/drive/client';
import type { Workspace } from '../pages/drive/client';

let fake: FakeVault;
let locks: FakeLocks | undefined;
vi.mock('./bridge', async (original) => ({ ...await original<typeof import('./bridge')>(), loadBridge: () => Promise.resolve(fake.bridge) }));
const { EncryptedDrive } = await import('./EncryptedDrive');

// identity_origin is KyIdentity's origin: without it no vault opens (NO_RECORD_CONFIG).
const config: { enabled: boolean; witness_key: string; origin: string; identity_origin?: string; read_only?: boolean } = { enabled: true, witness_key: 'd2l0bmVzcw==', origin: location.origin, identity_origin: 'https://id.example' };
const enc = new TextEncoder();
const STOPPED = () => Response.json({ error: 'KyDrive is not active for your organization', code: 'org_not_active' }, { status: 403 });
const PASSPHRASE = 'correct horse battery staple';

beforeEach(async () => {
  fake = new FakeVault();
  // As the adapter: the identity's fingerprint is its public key's.
  fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  localStorage.clear(); resetVaultSession(); vi.stubGlobal('fetch', fake.fetch);
  locks = new FakeLocks();
  Object.defineProperty(navigator, 'locks', { configurable: true, get: () => locks });
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

// tick lets step ms pass on faked timers and a moment in real time, in which hashing and other real work
// goes on. On a busy machine that takes many ticks.
const realTimeout = setTimeout;
async function tick(step: number) { await vi.advanceTimersByTimeAsync(step); await new Promise(r => realTimeout(r, 5)); }

// A test that seals and hashes 8 MB may take this long, also on a busy machine.
const BIG_FILE = 60_000;

// elapse ticks until work is over, for at most limit ms of real time.
async function elapse(work: Promise<unknown>, step = 1_000, limit = 4_000) {
  let over = false;
  void work.then(() => { over = true; }, () => { over = true; });
  for (const end = performance.now() + limit; !over;) {
    if (performance.now() > end) throw new Error(`not over after ${limit / 1_000} s of real time`);
    await tick(step);
  }
}

async function readyVault(c: typeof config = config): Promise<{ s: VaultSession; vault: string; recovery: string }> {
  const s = new VaultSession('u1', c, fake.bridge);
  expect(await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()))).toBe('new');
  const recovery = (await s.createKey(PASSPHRASE))!;
  s.recoverySaved();
  const vault = await s.createWorkspaceVault('w1');
  await s.open(vault);
  await s.loadTree();
  return { s, vault, recovery };
}

describe('vault client', () => {
  it('signs If-Match with the device key and passes the seen-heads relay its KyIdentity headers', async () => {
    const { s } = await readyVault();
    const sign = vi.spyOn(fake.bridge, 'call');
    await s.request('PUT', '/api/vault-seen-heads', new Uint8Array([1]), { 'If-Match': 'h1', 'KyIdentity-Nonce': 'n1' });
    expect(sign.mock.calls.find(([action]) => action === 'sign')?.[1]).toMatchObject({ Method: 'PUT', Path: '/api/vault-seen-heads', Headers: { 'If-Match': 'h1' } });
    expect(fake.requests.at(-1)?.headers).toMatchObject({ 'if-match': 'h1', 'kyidentity-nonce': 'n1' });
  });

  it('never sends the plaintext, names, passphrase, recovery key or key material in an upload, rename and download', async () => {
    const { s, vault, recovery } = await readyVault();
    expect(recovery).toBe(RECOVERY);
    const content = 'TOP SECRET CONTENT '.repeat(70000); // more than one slice
    await s.upload(vault, '', new File([content], 'secret-plan.txt'), 'secret-plan.txt', () => {});
    const [file] = s.list('');
    expect(file.name).toBe('secret-plan.txt');
    await s.change({ Action: 'move', Kind: 'file', Item: file.id, Parent: '', Name: 'renamed-plan.txt' }, vault);
    expect(s.list('').map(i => i.name)).toEqual(['renamed-plan.txt']);
    const plain = await s.download(vault, s.list('')[0]);
    expect(await plain.text()).toBe(content);

    const secrets = ['TOP SECRET CONTENT', 'secret-plan', 'renamed-plan', PASSPHRASE, RECOVERY, SECRET_KEY];
    const forms = secrets.flatMap(x => [x, toBase64(enc.encode(x)).slice(0, 16), encodeURIComponent(x)]);
    const kinds = new Set<string>();
    for (const r of fake.requests) {
      kinds.add(r.method + ' ' + r.url.replace(/[0-9a-f-]{36}/g, ':id').split('?')[0]);
      const seen = [r.url, ...Object.values(r.headers), new TextDecoder('latin1').decode(r.body)].join('\n');
      for (const f of forms) expect(seen.includes(f), `${r.method} ${r.url} carries ${f}`).toBe(false);
    }
    // The flow really used the routes that carry ciphertext, names and keys.
    for (const k of ['POST /api/vault-recovery', 'POST /api/vaults/:id/files/:id/uploads', 'PUT /api/vault-uploads/:id',
      'POST /api/vault-uploads/:id/complete', 'POST /api/vaults/:id/items/:id', 'GET /api/vaults/:id/files/:id/versions/1']) expect(kinds).toContain(k);
  });

  it('sends ciphertext in signed Content-Range chunks without cookies', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File([new Uint8Array(CHUNK + 10)], 'big.bin'), 'big.bin', () => {});
    const puts = fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/'));
    expect(puts.map(r => r.headers['content-range'])).toEqual([`bytes 0-${CHUNK - 1}/${CHUNK + 10}`, `bytes ${CHUNK}-${CHUNK + 9}/${CHUNK + 10}`]);
    expect(puts.every(r => r.headers.authorization === 'Bearer kyd_token' && r.headers['kydrive-signature'])).toBe(true);
    // The ciphertext is the sealed bytes (the fake XORs), never the zeros chosen.
    expect(puts[0].body.every(b => b === 0x5a)).toBe(true);
  }, BIG_FILE);

  it('places a new file in the same hold of the vault lock as its version, with one check between them', async () => {
    const { s, vault } = await readyVault();
    const inner = locks!, held: string[] = [];
    locks = { asked: inner.asked, request: (name: string, o: unknown, work: () => Promise<unknown>) => inner.request(name, o, async () => { held.push(name); try { return await work(); } finally { held.splice(held.indexOf(name), 1); } }) } as unknown as FakeLocks;
    const vaultLock = `kydrive-vault-write:u1:${vault}`;
    const at: Record<string, { runs: number; asked: number; held: boolean }[]> = { chunk: [], complete: [], item: [] };
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input), method = init?.method ?? 'GET';
      const kind = method === 'PUT' && url.startsWith('/api/vault-uploads/') ? 'chunk' : method === 'POST' && url.endsWith('/complete') ? 'complete' : method === 'POST' && url.includes('/items/') ? 'item' : '';
      if (kind) at[kind].push({ runs: fake.runs.length, asked: inner.asked.filter(n => n === vaultLock).length, held: held.includes(vaultLock) });
      return fake.fetch(input, init);
    });
    const runs = fake.runs.length, asked = inner.asked.filter(n => n === vaultLock).length;
    await s.upload(vault, '', new File([new Uint8Array(CHUNK + 10)], 'two-chunks.bin'), 'two-chunks.bin', () => {});
    // Every chunk but the last goes before the vault's lock is taken; the last goes under it, while
    // the completion's check runs.
    expect(at.chunk.map(c => c.held)).toEqual([false, true]);
    // One check before the completion, one between it and the item (the one that published the
    // version), one after the item: the check that published the version is the item's first.
    expect(at.complete[0].runs - runs).toBe(1);
    expect(at.item[0].runs - at.complete[0].runs).toBe(1);
    expect(fake.runs.length - runs).toBe(3);
    // One hold of the lock, from the last chunk through the item: no other tab writes between them.
    expect([at.chunk[1], at.complete[0], at.item[0]].map(x => [x.held, x.asked - asked])).toEqual([[true, 1], [true, 1], [true, 1]]);
    expect(s.list('').map(i => i.name)).toEqual(['two-chunks.bin']);
  }, BIG_FILE);

  it('checks again before a write made in a later hold of the vault lock', async () => {
    const { s, vault } = await readyVault();
    const runs = fake.runs.length;
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'two' }, vault);
    expect(fake.runs.length - runs).toBe(4); // before and after each: the lock was released in between
    // A check outside a write vouches for no write either.
    await s.loadTree();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'three' }, vault);
    expect(fake.runs.length - runs).toBe(7);
  });

  it('counts the answers of a server that is away or has too much to do, for the download that waits for it', async () => {
    const { s } = await readyVault(), before = s.busy;
    for (const status of [200, 429, 404, 503, 500, 502]) {
      vi.stubGlobal('fetch', async () => Response.json({ error: 'x' }, { status }));
      await s.request('GET', '/api/vault-keys/u1').catch(() => {});
    }
    vi.stubGlobal('fetch', async () => { throw new TypeError('Failed to fetch'); });
    await s.request('GET', '/api/vault-keys/u1').catch(() => {});
    expect(s.busy - before).toBe(5);
    // Also where a check makes something else of the answer, as of one 502 at the person's record.
    fake.readSeen = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault-seen-heads?') ? new Response('bad gateway', { status: 502 }) : fake.fetch(input, init));
    await s.loadTree().catch(() => {});
    expect(s.busy - before).toBeGreaterThan(5);
  });

  it('sends the record pin without holding up the write, its counter saved under the record lock first, and only the newest', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem('kydrive-vault-seen:u1', '{"log":0}');
    const counters: number[] = [];
    // KyIdentity does not answer the first pin report for now.
    let answer!: () => void;
    const report = vi.spyOn(SeenRecord.prototype, 'reportPin').mockImplementation((_device, counter) => { counters.push(counter); return new Promise<void>(done => { answer = done; }); });
    try {
      await s.upload(vault, '', new File(['hello'], 'a.txt'), 'a.txt', () => {});
      expect(s.list('').map(i => i.name)).toEqual(['a.txt']);
      const saved = Number(localStorage.getItem('kydrive-vault-seen-counter:u1'));
      expect(counters).toEqual([saved]); // one for the upload's three checks, whose counters were saved before
      await s.upload(vault, '', new File(['hello'], 'b.txt'), 'b.txt', () => {});
      await s.upload(vault, '', new File(['hello'], 'c.txt'), 'c.txt', () => {});
      expect(counters).toEqual([saved]); // the first still waits
      answer();
      await vi.waitFor(() => expect(counters).toEqual([saved, saved + 6]));
    } finally { report.mockRestore(); }
  });

  it('sends the newest record pin after a while though the report before it is never answered', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem('kydrive-vault-seen:u1', '{"log":0}');
    const counters: number[] = [];
    const report = vi.spyOn(SeenRecord.prototype, 'reportPin').mockImplementation((_device, counter) => { counters.push(counter); return new Promise<void>(() => {}); });
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      for (const name of ['a.txt', 'b.txt']) await s.upload(vault, '', new File(['hello'], name), name, () => {});
      const newest = Number(localStorage.getItem('kydrive-vault-seen-counter:u1'));
      await vi.advanceTimersByTimeAsync(119_000);
      expect(counters).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(counters).toEqual([counters[0], newest]);
      expect(newest).toBeGreaterThan(counters[0]);
    } finally { vi.useRealTimers(); report.mockRestore(); }
  });

  // A server that limits as KyDrive (a minute's requests of one device) and KyIdentity (writes of one
  // person) do. run advances the time only by what the page waits.
  const minute = (limit: number) => {
    let until = 0, n = 0;
    const count = { asked: 0, refused: 0 };
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (Date.now() >= until) { until = Date.now() + 60_000; n = 0; }
      count.asked++;
      if (++n > limit) { count.refused++; return Response.json({ error: 'Too many vault requests' }, { status: 429, headers: { 'Retry-After': '15' } }); }
      return fake.fetch(input, init);
    });
    return count;
  };
  const run = async (work: () => Promise<unknown>) => {
    const serve = globalThis.fetch;
    let settled = false, asked = 0;
    vi.stubGlobal('fetch', (...a: Parameters<typeof fetch>) => { asked++; return serve(...a); });
    const done = work();
    done.catch(() => {}).finally(() => { settled = true; });
    // Nothing asked for a moment: the page waits. Until then hashing and other real work goes on.
    for (let quiet = 0, before = 0; !settled; before = asked) {
      quiet = asked === before ? quiet + 1 : 0;
      if (quiet > 20) await vi.advanceTimersToNextTimerAsync(); else await new Promise(r => setImmediate(r));
    }
    vi.stubGlobal('fetch', serve);
    return done;
  };
  const clock = () => { fake.resigned = true; vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] }); };

  for (const tabs of [1, 2]) it(`saves every one of 200 small files without a word when the servers limit it, ${tabs} tab${tabs > 1 ? 's' : ''}`, async () => {
    const { s, vault } = await readyVault();
    const pages = [s];
    clock();
    try {
      const kept = fake.account = new FakeRecord(new Bucket(3, 60)); // both limits lower than the real ones, so that each meets the uploads
      let pin = 0;
      kept.refuse = what => what === 'pin' && ++pin % 5 === 0; // whether or not the limit meets one
      for (let i = 1; i < tabs; i++) {
        const other = new VaultSession('u1', config, fake.tab().bridge);
        await other.unlock(PASSPHRASE);
        await other.open(vault);
        pages.push(other);
      }
      const count = minute(3000), words: unknown[] = [], names: string[] = [];
      await run(() => Promise.all(pages.map(async (page, tab) => {
        for (let i = 0; i < 200 / tabs; i++) {
          names.push(`${tab}-${i}.txt`);
          await page.upload(vault, '', new File(['private ' + i], names.at(-1)!), `${tab}-${i}.txt`, () => {}, undefined, (on, why) => { words.push(why ?? on); });
          const { notRecorded, held } = page.assurance();
          if (notRecorded || held) words.push(`${tab}-${i}.txt`);
        }
      })));
      await run(() => s.loadTree());
      expect(words).toEqual([]);
      expect(s.list('').map(i => i.name).sort()).toEqual(names.sort());
      expect(fake.uploads.size).toBe(200);
      expect(kept.refused.append).toBeGreaterThan(0);
      expect(kept.refused.pin).toBeGreaterThan(0);
      expect(count.refused).toBeGreaterThan(0);
      expect(count.asked / 200).toBeLessThan(55); // the server's budgets are set from this (internal/api VaultBudget)
    } finally { vi.useRealTimers(); }
  }, 60_000);

  // KyIdentity takes no append for longer than a request waits: the upload's row says so, and it
  // goes on where it was, whichever of its two writes was cut short.
  for (const cut of [1, 2]) it(`goes on by itself after its write ${cut} could not be recorded for long, and saves nothing twice`, async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      fake.account = new FakeRecord();
      await s.loadTree();
      let until = 0;
      const before = fake.account.entries.length;
      fake.account.refuse = write => {
        if (write === 'append' && !until && fake.account!.entries.length === before + cut - 1) until = Date.now() + 300_000;
        return write === 'append' && Date.now() < until;
      };
      const heard: [boolean, string?][] = [];
      await run(() => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, (...word) => heard.push(word)));
      expect(heard[0]).toEqual([true, CROWDED]);
      expect(heard.at(-1)).toEqual([false]);
      expect(heard.filter(([on]) => !on)).toHaveLength(1);
      expect(Date.now()).toBeGreaterThan(until);
      expect(s.assurance()).toMatchObject({ notRecorded: false, held: false });
      expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
    } finally { vi.useRealTimers(); }
    expect(fake.requests.filter(r => r.url.endsWith('/complete'))).toHaveLength(1);
    expect(fake.requests.filter(r => r.method === 'POST' && r.url.includes('/items/'))).toHaveLength(1);
  });

  // KyDrive's own limit may last that long too, at any step of an upload.
  for (const step of [/\/uploads$/, /^\/api\/vault-uploads\/[^/]+$/, /\/complete$/, /\/items\//, /\/feed\?/]) it(`goes on by itself after KyDrive refused ${step} for long`, async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      let until = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (step.test(String(input))) until ||= Date.now() + 300_000;
        return step.test(String(input)) && Date.now() < until ? Response.json({ error: 'Too many vault requests' }, { status: 429 }) : fake.fetch(input, init);
      });
      const heard: [boolean, string?][] = [];
      await run(() => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, (...word) => heard.push(word)));
      expect([heard[0], heard.at(-1)]).toEqual([[true, CROWDED], [false]]);
      expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
      expect(fake.uploads.size).toBe(1);
    } finally { vi.useRealTimers(); }
  });

  it('waits as often as it takes in one check while something is saved, and only so often when a workspace opens', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      fake.account = new FakeRecord();
      await s.loadTree();
      let n = 0;
      fake.account.refuse = what => what !== 'pin' && ++n % 3 !== 0; // two refusals before each answer
      await run(() => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault));
      expect(s.assurance()).toMatchObject({ notRecorded: false, held: false });
      expect(fake.account.refused).toMatchObject({ append: 2, read: 6 });
      fake.commitElsewhere(vault); // another device's change: this open must record it
      await expect(run(() => s.sync())).rejects.toThrow('Can\'t record this workspace');
    } finally { vi.useRealTimers(); }
  });

  it('repeats a request the server refused for its rate while something is saved, and gives up after a while', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      let refused = 1;
      const statuses: number[] = [];
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        const r = refused-- > 0 ? Response.json({ error: 'Too many vault requests' }, { status: 429 }) : await fake.fetch(input, init);
        statuses.push(r.status);
        return r;
      });
      await run(() => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault));
      expect(statuses.filter(x => x === 429)).toHaveLength(1);
      refused = Infinity;
      let began = Date.now();
      await expect(run(() => s.sync())).rejects.toMatchObject({ status: 429, message: 'Too many vault requests' });
      expect(Date.now() - began).toBeLessThan(1_000); // nothing is being saved: whoever reads is told at once
      began = Date.now();
      await expect(run(() => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'two' }, vault))).rejects.toMatchObject({ status: 429 });
      expect(Date.now() - began).toBeGreaterThan(30_000);
      expect(Date.now() - began).toBeLessThan(300_000);
    } finally { vi.useRealTimers(); }
  });

  it('waits out a refusal for the rate while somebody waits for a workspace, but none that says nothing about when it ends', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      let refused = 2, headers: Record<string, string> = { 'Retry-After': '15' };
      const statuses: number[] = [];
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        const r = refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers }) : await fake.fetch(input, init);
        statuses.push(r.status);
        return r;
      });
      const open = () => run(() => s.again(async () => { await s.open(vault); await s.loadTree(); }));
      let began = Date.now();
      await open();
      expect(statuses.filter(x => x === 429)).toHaveLength(2);
      expect(Date.now() - began).toBeGreaterThanOrEqual(30_000);
      refused = Infinity;
      began = Date.now();
      await expect(open()).rejects.toMatchObject({ status: 429 });
      expect(Date.now() - began).toBeGreaterThan(45_000);
      expect(Date.now() - began).toBeLessThan(150_000);
      headers = {}; // as too many attempts to restore a key
      began = Date.now();
      await expect(open()).rejects.toMatchObject({ status: 429 });
      expect(Date.now() - began).toBeLessThan(1_000);
    } finally { vi.useRealTimers(); }
  });

  it('holds nothing while it waits to start over, and starts over only for a limit that nothing else waited out', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      let refused = 1, asked = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        asked++;
        return refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '15' } }) : fake.fetch(input, init);
      });
      const before = locks!.asked.length;
      const opening = s.again(async () => { await s.open(vault); await s.loadTree(); });
      await vi.waitFor(() => expect(refused).toBe(0));
      await vi.waitFor(() => expect(vi.getTimerCount()).toBe(1)); // it waits
      const taken = [...new Set(locks!.asked.slice(before))];
      expect(taken.length).toBeGreaterThan(0);
      for (const name of taken) expect(await locks!.request(name, { ifAvailable: true }, async lock => !!lock)).toBe(true);
      await run(() => opening);
      // What a check found is no limit, although one was met on the way.
      refused = 1; asked = 0;
      await expect(run(() => s.again(async () => { await s.request('GET', '/api/vaults'); throw new VaultRefused('found'); }))).rejects.toThrow('found');
      expect(asked).toBe(1);
      // Whoever left meanwhile asks nothing more.
      let left = false;
      refused = 1; asked = 0;
      const going = s.again(() => s.sync(), () => left);
      going.catch(() => {});
      await vi.waitFor(() => expect(refused).toBe(0));
      left = true;
      const sent = asked;
      await expect(run(() => going)).rejects.toMatchObject({ status: 429 });
      expect(asked).toBe(sent);
      // What is saved waited for its minute already.
      refused = Infinity;
      let tries = 0;
      await expect(run(() => s.again(() => { tries++; return s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault); }))).rejects.toMatchObject({ status: 429 });
      expect(tries).toBe(1);
    } finally { vi.useRealTimers(); }
  });

  it('downloads a file by itself after the server was too busy for a while', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      await run(() => s.upload(vault, '', new File(['private'], 'one.txt'), 'one.txt', () => {}));
      const file = s.list('').find(i => i.name === 'one.txt')!;
      let refused = 1;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/versions/') && refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '5' } }) : fake.fetch(input, init));
      expect(await (await run(() => s.again(() => s.download(vault, file))) as Blob).text()).toBe('private');
      expect(refused).toBeLessThan(0);
    } finally { vi.useRealTimers(); }
  });

  it('hears of a limit at once, holding nothing, while an upload is only paused', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      let stopped = true, refused = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (stopped && String(input).endsWith('/uploads')) return Response.json({ error: 'Your organization is not active', code: 'org_not_active' }, { status: 403 });
        return refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '15' } }) : fake.fetch(input, init);
      });
      const heard: boolean[] = [], sent = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, on => heard.push(on));
      await vi.waitFor(() => expect(heard).toEqual([true]));
      expect(s.isSaving()).toBe(true);
      refused = 1;
      const began = Date.now();
      await expect(s.open(vault)).rejects.toMatchObject({ status: 429 }); // no timer ran: it did not wait
      expect(Date.now()).toBe(began);
      const kept = fake.account = new FakeRecord();
      kept.refuse = what => what === 'read';
      await s.open(vault);
      await expect(s.loadTree()).rejects.toThrow('Can\'t record this workspace');
      expect(Date.now()).toBe(began);
      kept.refuse = () => false;
      stopped = false;
      await run(() => sent);
      expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
    } finally { vi.useRealTimers(); }
  });

  it('says at once that KyIdentity is away, although something else met a limit meanwhile', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      fake.account = new FakeRecord();
      let limited = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url.endsWith('/people-folders')) { limited++; return Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '15' } }); }
        if (!url.startsWith('/api/vault-seen-heads')) return fake.fetch(input, init);
        await s.peopleFolders().catch(() => {}); // the look at the folders, beside it
        return Response.json({ error: 'unavailable' }, { status: 503 });
      });
      const began = Date.now();
      await expect(run(() => s.again(async () => { await s.open(vault); await s.loadTree(); }))).rejects.toThrow('Can\'t record this workspace');
      expect(limited).toBeGreaterThan(0);
      expect(Date.now() - began).toBeLessThan(1_000);
    } finally { vi.useRealTimers(); }
  });

  it('waits out KyIdentity\'s limit when a workspace opens, and says at once when KyIdentity is away', async () => {
    const { s, vault } = await readyVault();
    clock();
    try {
      const kept = fake.account = new FakeRecord();
      await s.loadTree();
      const open = () => run(() => s.again(async () => { await s.open(vault); await s.loadTree(); }));
      let n = 0;
      kept.refuse = what => what === 'read' && ++n <= 3;
      await open();
      expect(kept.refused.read).toBe(3);
      expect(s.assurance()).toMatchObject({ notRecorded: false, held: false });
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).startsWith('/api/vault-seen-heads') ? Response.json({ error: 'unavailable' }, { status: 503, headers: { 'Retry-After': '5' } }) : fake.fetch(input, init));
      const began = Date.now();
      const said = await open().then(() => '', (e: Error) => e.message);
      expect(said).toContain('Can\'t record this workspace');
      expect(Date.now() - began).toBeLessThan(1_000);
    } finally { vi.useRealTimers(); }
  });

  it('says it is saving from an upload\'s start until its item is placed', async () => {
    const { s, vault } = await readyVault();
    const heard: boolean[] = [];
    s.onSaving(v => heard.push(v));
    let release!: () => void, reached = false;
    const gate = new Promise<void>(r => { release = r; });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).includes('/items/')) { reached = true; await gate; }
      return fake.fetch(input, init);
    });
    expect(s.isSaving()).toBe(false);
    const up = s.upload(vault, '', new File(['hello'], 'a.txt'), 'a.txt', () => {});
    expect(s.isSaving()).toBe(true);
    await vi.waitFor(() => expect(reached).toBe(true));
    expect(s.isSaving()).toBe(true); // the version is saved, its item is not
    release();
    await up;
    expect(s.isSaving()).toBe(false);
    expect(heard).toEqual([true, false]);
  });

  it('resumes from the offset the server reports after a dropped chunk', async () => {
    const { s, vault } = await readyVault();
    let dropped = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!dropped && init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) { dropped = true; await fake.fetch(input, init); throw new TypeError('network'); }
      if (String(input).startsWith('/api/vault-uploads/') && (init?.method ?? 'GET') === 'GET') return new Response(JSON.stringify({ received: CHUNK }), { status: 200 });
      return fake.fetch(input, init);
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    const done = s.upload(vault, '', new File([new Uint8Array(CHUNK + 5)], 'r.bin'), 'r.bin', () => {});
    await elapse(done, 1_000, 50_000);
    await done;
    vi.useRealTimers();
    const ranges = fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/')).map(r => r.headers['content-range']);
    expect(ranges).toEqual([`bytes 0-${CHUNK - 1}/${CHUNK + 5}`, `bytes ${CHUNK}-${CHUNK + 4}/${CHUNK + 5}`]);
  }, BIG_FILE);

  // Every request an upload makes can meet a stop: it is sent again, signed anew, until it is answered.
  it('waits out a stopped org at each step of an upload, and seals the file once', async () => {
    const { s, vault } = await readyVault();
    const stoppedAt: string[] = [], heard: boolean[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const step = `${init?.method ?? 'GET'} ${String(input).replace(/\/[0-9a-f-]{36}/g, '/:id')}`;
      if (!stoppedAt.includes(step)) { stoppedAt.push(step); return STOPPED(); }
      return fake.fetch(input, init);
    });
    const call = vi.spyOn(fake.bridge, 'call');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const done = s.upload(vault, '', new File([new Uint8Array(CHUNK + 5)], 'p.bin'), 'p.bin', () => {}, undefined, paused => heard.push(paused));
      await elapse(done, 30_000, 50_000); // one step for each pause
      await done;
    } finally { vi.useRealTimers(); }
    for (const step of ['POST /api/vaults/:id/files/:id/uploads', 'PUT /api/vault-uploads/:id', 'POST /api/vault-uploads/:id/complete', 'POST /api/vaults/:id/items/:id']) expect(stoppedAt).toContain(step);
    expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
    expect([heard[0], heard.at(-1)]).toEqual([true, false]);
    expect(s.list('').map(i => i.name)).toEqual(['p.bin']);
    expect(fake.uploads.size).toBe(1);
  }, BIG_FILE);

  // The pause may start right after the server took a write: what it took is not sent again.
  for (const [what, step] of [['version', /\/complete$/], ['item', /\/items\//]] as const) it(`does not save the ${what} again when the org stops right after it was saved`, async () => {
    const { s, vault } = await readyVault();
    let stopped = false;
    const sent: string[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (stopped) return STOPPED();
      const r = await fake.fetch(input, init);
      if (init?.method === 'POST' && step.test(String(input))) { sent.push(String(input)); stopped = sent.length === 1; }
      return r;
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      let paused = false;
      const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, on => { paused = on; });
      done.catch(() => {});
      await vi.waitFor(() => expect(paused).toBe(true));
      stopped = false;
      await vi.advanceTimersByTimeAsync(30_000);
      await done;
    } finally { vi.useRealTimers(); }
    expect(sent).toHaveLength(1);
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  // The connection is lost once a step was taken, or in the check right after it: what was saved is
  // found again and not sent twice, by itself first and then by Retry.
  for (const by of ['itself', 'Retry']) for (const replace of [false, true]) for (const [what, step, taken] of [
    ['the answer to the version', /\/complete$/, true], ['the check after the version', /\/complete$/, false], ['the answer to the version behind a proxy', /\/complete$/, '502'],
    ...replace ? [] : [['the answer to the item', /\/items\//, true], ['the check after the item', /\/items\//, false]] as const] as const)
    it(`saves ${replace ? 'a new version' : 'a file'} once when ${what} is lost, and goes on by ${by}`, async () => {
      const { s, vault } = await readyVault();
      if (replace) await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
      const before = fake.requests.length, call = vi.spyOn(fake.bridge, 'call');
      let lost = false, once = false;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (lost) throw new TypeError('network');
        const r = await fake.fetch(input, init);
        if (!once && init?.method === 'POST' && step.test(String(input))) { once = lost = true; if (taken === '502') return new Response('bad gateway', { status: 502 }); if (taken) throw new TypeError('network'); }
        return r;
      });
      const why: (string | undefined)[] = [], kept: Kept = {};
      const send = () => s.upload(vault, '', new File(['two!'], 'a.txt'), 'a.txt', () => {}, replace ? item : undefined, (on, reason) => { if (on) why.push(reason); }, work => work(), kept);
      const item = replace ? s.list('')[0] : undefined;
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const first = send().then(() => 'saved', (e: Error) => e.message);
        await vi.waitFor(() => expect(why).toEqual([CHECKING]));
        if (by === 'itself') lost = false;
        await elapse(first);
        expect(await first).toBe(by === 'itself' ? 'saved' : MAYBE_SAVED);
        // What waits keeps no content of the file.
        if (by === 'Retry') { expect(kept.sending?.sealed).toBeUndefined(); expect(why).toEqual([CHECKING, CHECKING, CHECKING]); lost = false; await send(); }
      } finally { vi.useRealTimers(); }
      expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
      const posts = fake.requests.slice(before).filter(r => r.method === 'POST');
      expect(posts.filter(r => r.url.endsWith('/complete'))).toHaveLength(1);
      expect(posts.filter(r => r.url.includes('/items/'))).toHaveLength(replace ? 0 : 1);
      expect(s.list('').map(i => i.name)).toEqual(['a.txt']);
      expect(kept.sending).toBeUndefined();
    });

  // The answer is not always the server's: a proxy can put its own in place of one that saved. Only the
  // checked tree makes it a refusal, for the version and for the item.
  for (const [what, step] of [['version', /\/complete$/], ['item', /\/items\//]] as const) for (const status of [404, 403, 409, 413, 502]) for (const saved of [true, false])
    it(`saves a file once when the ${what} is answered ${status} ${saved ? 'after' : 'before'} the server saved it`, async () => {
      const { s, vault } = await readyVault();
      const call = vi.spyOn(fake.bridge, 'call'), kept: Kept = {};
      let answered = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (init?.method !== 'POST' || !step.test(String(input)) || answered++) return fake.fetch(input, init);
        if (saved) await fake.fetch(input, init);
        return new Response('proxy', { status });
      });
      const send = () => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, () => {}, work => work(), kept);
      // Unsaved, a 5xx is tried again, a 409 is a change by somebody else, and a 404 may be the session's own: it is asked.
      const refused = !saved && status < 500 && status !== 409 && !(what === 'version' && status === 404);
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const first = send().then(() => 0, (e: { status?: number }) => e.status);
        await elapse(first);
        expect(await first).toBe(refused ? status : 0);
        // A version that is not saved starts over; one whose item was refused still waits for it.
        expect(kept.sending !== undefined).toBe(refused && what === 'item');
        if (refused) await send();
      } finally { vi.useRealTimers(); }
      expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(!saved && what === 'version' && status < 500 && status !== 409 && status !== 404 ? 2 : 1);
      expect(fake.requests.filter(r => r.method === 'POST' && r.url.endsWith('/complete'))).toHaveLength(1);
      expect(fake.requests.filter(r => r.method === 'POST' && r.url.includes('/items/'))).toHaveLength(1);
      expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
    });

  // A success is no proof either: something in between can answer in place of the server. The page goes on
  // until the checked tree has this item, or the version, which it signs anew each time and neither
  // seals nor uploads again.
  for (const [what, step, replace] of [['version of a new file', /\/complete$/, false], ['new version', /\/complete$/, true], ['item', /\/items\//, false]] as const) for (const always of [false, true])
    it(`does not take a success for the ${what} that never reached the server for saved${always ? ', however often' : ''}`, async () => {
      const { s, vault } = await readyVault();
      if (replace) await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
      const call = vi.spyOn(fake.bridge, 'call'), kept: Kept = {}, why: (string | undefined)[] = [], item = replace ? s.list('')[0] : undefined;
      const version = (id: string) => fake.versions.get(id)?.manifest.number;
      let swallowed = 0, off = false;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (off || init?.method !== 'POST' || !step.test(String(input)) || swallowed && !always) return fake.fetch(input, init);
        swallowed++;
        return new Response(null, { status: 204 });
      });
      const send = () => s.upload(vault, '', new File(['two!'], 'a.txt'), 'a.txt', () => {}, item, (on, reason) => { if (on) why.push(reason); }, work => work(), kept);
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const first = send().then(() => 'saved', (e: Error) => e.message);
        await elapse(first);
        const said = what === 'item' ? CHECKING : AGAIN;
        expect([await first, why, swallowed]).toEqual(always ? [what === 'item' ? MAYBE_SAVED : expect.stringContaining('the workspace does not have it'), [said, said, said], 4] : ['saved', [said], 1]);
        if (always) {
          expect(s.list('').map(i => version(i.id))).toEqual(replace ? [1] : []);
          off = true;
          await send();
        }
      } finally { vi.useRealTimers(); }
      expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
      expect(fake.uploads.size).toBe(replace ? 2 : 1);
      expect(s.list('').map(i => [i.name, version(i.id)])).toEqual([['a.txt', replace ? 2 : 1]]);
      expect(kept.sending).toBeUndefined();
    });

  // What each change leaves of a file that was a.txt at the top.
  const CHANGES = {
    move: [{ Name: 'b.txt' }, ['b.txt', 'live']],
    trash: [{}, ['a.txt', 'trashed']],
    restore: [{}, ['a.txt', 'live']],
    purge: [{ Revision: 0 }, undefined],
  } as const;
  const changing = async (action: keyof typeof CHANGES) => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const [{ id }] = s.list('');
    if (action === 'restore' || action === 'purge') await s.change({ Action: 'trash', Kind: 'file', Item: id });
    const at = () => { const i = s.list('').find(i => i.id === id); return i && [i.name, i.state]; };
    return { s, vault, at, before: at(), send: () => s.change({ Action: action, Kind: 'file', Item: id, ...action === 'move' && { Parent: '' }, ...CHANGES[action][0] }) };
  };
  const answers = (answer: (sent: () => Promise<Response>) => Promise<Response>) => vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) =>
    init?.method === 'POST' && String(input).includes('/items/') ? answer(() => fake.fetch(input, init)) : fake.fetch(input, init));

  it.each(Object.keys(CHANGES) as (keyof typeof CHANGES)[])('does not believe an answer that says a %s was saved, and does it on the next try', async action => {
    const { s, at, before, send } = await changing(action);
    answers(async () => new Response(null, { status: 204 }));
    await expect(send()).rejects.toThrow('the workspace does not have it');
    expect(at()).toEqual(before);
    expect(s.assurance().held).toBe(false);
    vi.stubGlobal('fetch', fake.fetch);
    await send();
    expect(at()).toEqual(CHANGES[action][1]);
  });

  it.each((Object.keys(CHANGES) as (keyof typeof CHANGES)[]).flatMap(action => ['lost', 'a proxy\'s'].map(answer => [action, answer] as const)))('knows a %s that landed although its answer was %s', async (action, answer) => {
    const { vault, at, send } = await changing(action);
    const before = fake.feed.get(vault)!.length;
    answers(async sent => { await sent(); if (answer === 'lost') throw new TypeError('network'); return new Response('<html>', { status: 502 }); });
    await send();
    expect(at()).toEqual(CHANGES[action][1]);
    expect(fake.feed.get(vault)).toHaveLength(before + 1); // once
  });

  it('does not take somebody else\'s same change for its own', async () => {
    const { vault, at, send } = await changing('move');
    // The same new name, from another device, while this one's request gets a refusal.
    answers(async () => {
      const list = fake.feed.get(vault)!, op = fake.bridge.call<typeof list[0]['op']>('treeChange', { Action: 'move', Kind: 'file', Item: list.find(e => e.op)!.op!.file, Parent: '', Name: 'b.txt' });
      fake.feed.set(vault, [...list, { seq: list.length + 1, op }]);
      return Response.json({ error: 'Not allowed' }, { status: 403 });
    });
    await expect(send()).rejects.toThrow('Not allowed');
    expect(at()).toEqual(['b.txt', 'live']);
  });

  it('says so when a new folder that was answered with a success is not there', async () => {
    const { s } = await readyVault(), folder = { Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'Folder' } as const;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => init?.method === 'POST' && String(input).includes('/items/') ? new Response(null, { status: 204 }) : fake.fetch(input, init));
    await expect(s.change(folder)).rejects.toThrow('the workspace does not have it');
    vi.stubGlobal('fetch', fake.fetch);
    await s.change(folder);
    expect(s.list('').map(i => i.name)).toEqual(['Folder']);
  });

  it('does not believe a session that calls the version saved', async () => {
    const { s, vault } = await readyVault();
    let lied = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (lied || !String(input).endsWith('/uploads')) return fake.fetch(input, init);
      lied = true;
      return Response.json({ committed: true });
    });
    const kept: Kept = {}, send = () => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, () => {}, work => work(), kept);
    await expect(send()).rejects.toThrow();
    expect([s.list(''), kept.sending]).toEqual([[], undefined]);
    await send();
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  // An offset that a refusal names confirms no part: only a part that was taken, or the session's own
  // state, does.
  it('keeps the sealed content when only a 409 says that every part is there', async () => {
    const { s, vault } = await readyVault();
    const kept: Kept = {}, held: boolean[] = [];
    let size = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith('/complete') && !held.length) { held.push(!!kept.sending?.sealed); return Response.json({ error: 'The upload is incomplete.' }, { status: 409 }); }
      if (init?.method === 'PUT' && url.startsWith('/api/vault-uploads/') && !size) {
        size = kept.sending!.manifest.size;
        return Response.json({}, { status: 409, headers: { 'Upload-Offset': String(size) } });
      }
      return fake.fetch(input, init);
    });
    const send = () => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, () => {}, work => work(), kept);
    await send();
    expect(size).toBeGreaterThan(0);
    expect(held).toEqual([true]);
    expect(fake.uploads.size).toBe(1);
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  // The sealed content goes only when the server has confirmed every part of it.
  for (const wrong of [false, true]) it(`keeps the sealed content until every part is confirmed${wrong ? ', and longer if the server counts wrong' : ''}`, async () => {
    const { s, vault } = await readyVault();
    const kept: Kept = {}, held: string[] = [];
    let odd = wrong;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input), has = () => kept.sending?.sealed ? 'has it' : 'dropped it';
      if (init?.method === 'PUT' && url.startsWith('/api/vault-uploads/')) held.push(`part, ${has()}`);
      if (url.endsWith('/complete')) held.push(`completion, ${has()}`);
      const r = await fake.fetch(input, init);
      if (init?.method === 'PUT' && url.startsWith('/api/vault-uploads/') && odd) { odd = false; return Response.json({}, { status: 409, headers: { 'Upload-Offset': String(CHUNK * 9) } }); }
      return r;
    });
    await s.upload(vault, '', new File([new Uint8Array(CHUNK + 5)], 'p.bin'), 'p.bin', () => {}, undefined, () => {}, work => work(), kept);
    expect(held).toEqual(wrong ? ['part, has it', 'completion, has it', 'part, has it', 'completion, dropped it'] : ['part, has it', 'part, has it', 'completion, dropped it']);
  }, BIG_FILE);

  // again saves p.txt, whose completion never arrives, and answers what asks for its session.
  const again = async (session: (input: RequestInfo | URL, init?: RequestInit) => Promise<Response> | undefined, file = new File(['private'], 'p.txt')) => {
    const { s, vault } = await readyVault();
    const kept: Kept = {}, call = vi.spyOn(fake.bridge, 'call');
    let lost = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).endsWith('/complete') && !lost) { lost = true; throw new TypeError('network'); }
      return lost && /^\/api\/vault-uploads\/[^/]+$/.test(String(input)) && session(input, init) || fake.fetch(input, init);
    });
    const send = async () => {
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const done = s.upload(vault, '', file, 'p.txt', () => {}, undefined, () => {}, work => work(), kept).then(() => 'saved', (e: Error) => e.message);
        await elapse(done);
        return await done;
      } finally { vi.useRealTimers(); }
    };
    return { s, send, kept, seals: () => call.mock.calls.filter(([action]) => action === 'sealBegin').length };
  };

  for (const session of ['is gone', 'lost some of it']) it(`seals a file again, with nothing of the first try, when its completion never arrived and its session ${session}`, async () => {
    let once = false;
    const { s, send, seals } = await again(() => {
      if (!once) for (const u of fake.uploads.values()) if (session === 'is gone') u.done = true; else if (session === 'lost some of it') u.parts.pop();
      once = true;
      return undefined;
    });
    expect(await send()).toBe('saved');
    expect(seals()).toBe(2);
    const [first, second] = [...fake.uploads.entries()];
    expect(fake.uploads.size).toBe(2);
    expect(second[0]).not.toBe(first[0]);
    expect(second[1].file).not.toBe(first[1].file);
    expect(second[1].manifest).not.toEqual(first[1].manifest);
    expect(first[1].done).toBe(true); // its room is free again
    // Nothing is sent for the first one once the second began.
    const all = fake.requests.map(r => r.url);
    expect(all.slice(all.lastIndexOf(`/api/vaults/${second[1].vault}/files/${second[1].file}/uploads`)).filter(u => u.includes(first[0]) || u.includes(first[1].file))).toEqual([]);
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  it('signs a file again, and sends nothing else of it, when its completion never arrived', async () => {
    const { s, send, seals } = await again(() => undefined);
    expect(await send()).toBe('saved');
    expect([seals(), fake.uploads.size, s.list('').map(i => i.name)]).toEqual([1, 1, ['p.txt']]);
    expect(fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/'))).toHaveLength(1);
  });

  // Nothing depends on what becomes of a session that is given up.
  for (const [what, answer] of [
    ['no answer', async () => { throw new TypeError('network'); }], ['a server error', async () => Response.json({ error: 'busy' }, { status: 503 })],
    ['a 404 that is not KyDrive\'s', async () => new Response('<h1>Not found</h1>', { status: 404 })], ['an answer that can\'t be read', async () => new Response('<h1>Hello</h1>')],
    ['a refusal', async () => Response.json({ error: 'no' }, { status: 403 })]] as const)
    it(`saves the file as a new version on ${what} about its first session`, async () => {
      const { s, send, kept, seals } = await again((_, init) => init?.method === 'DELETE' ? answer() : init?.method === 'GET' ? Promise.resolve(Response.json({ error: 'not found' }, { status: 404 })) : undefined);
      expect(await send()).toBe('saved');
      expect([kept.sending, seals(), s.list('').map(i => i.name)]).toEqual([undefined, 2, ['p.txt']]);
    });

  it('sends a file again a few times by itself when every completion is lost, and once more on Retry, but encrypts and uploads it once', async () => {
    const { s, vault } = await readyVault();
    const real = fake.bridge.call.bind(fake.bridge), kept: Kept = {}, call = vi.spyOn(fake.bridge, 'call');
    let off = false, lost = 0;
    const seen: (string | undefined)[] = [];
    call.mockImplementation((action, input) => { if (action === 'sealBegin') seen.push('sealed'); return real(action, input); });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!off && init?.method === 'POST' && String(input).endsWith('/complete')) { lost++; throw new TypeError('network'); }
      return fake.fetch(input, init);
    });
    const send = async () => {
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, (on, why) => seen.push(on ? why : 'said no more'), work => work(), kept).then(() => 'saved', (e: Error) => e.message);
        await elapse(done);
        return await done;
      } finally { vi.useRealTimers(); }
    };
    expect(await send()).toBe(NOT_SAVED);
    // The check that ended each write told already: nothing says that the file may be saved.
    expect(seen).toEqual(['sealed', ...[1, 2, 3].flatMap(() => [AGAIN, 'said no more'])]);
    expect([lost, fake.cancels.length, s.list('')]).toEqual([4, 4, []]);
    off = true;
    expect(await send()).toBe('saved');
    expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
    expect(fake.requests.filter(r => ['DELETE', 'PUT'].includes(r.method) && r.url.startsWith('/api/vault-uploads/'))).toHaveLength(1);
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
    // None of the refused ones is noted anywhere.
    expect(Object.keys(localStorage).filter(k => /-(cancelled|refused|intent):/.test(k))).toEqual([]);
  });

  // Somebody else's change takes the place this one was signed for, again and again.
  for (const often of [7, 8]) it(`${often === 7 ? 'saves a file' : 'asks the person'} after ${often} changes by other devices, and encrypts and uploads it once`, async () => {
    const { s, vault } = await readyVault();
    const call = vi.spyOn(fake.bridge, 'call'), kept: Kept = {}, bodies = new Set<string>();
    let left = often;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).endsWith('/complete')) {
        bodies.add(new Headers(init.headers).get('kydrive-vault-revision')!);
        if (left-- > 0) await theirs(vault);
      }
      return fake.fetch(input, init);
    });
    const send = async () => {
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, () => {}, work => work(), kept).then(() => 'saved', (e: Error) => e.message);
        await elapse(done);
        return await done;
      } finally { vi.useRealTimers(); }
    };
    expect(await send()).toEqual(often === 7 ? 'saved' : expect.stringContaining('the workspace keeps changing'));
    if (often === 8) expect(await send()).toBe('saved');
    expect(bodies.size).toBe(often + 1); // each signed for its own place
    expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
    expect(fake.requests.filter(r => r.method === 'PUT' && r.url.startsWith('/api/vault-uploads/'))).toHaveLength(1);
    expect([fake.cancels, Object.keys(localStorage).filter(k => /-(cancelled|refused|intent):/.test(k))]).toEqual([[], []]);
    expect(s.list('').filter(i => i.name === 'p.txt')).toHaveLength(1);
  });

  it.each(['add', 'remove'])('encrypts and uploads a file again only for another key, when a member was changed meanwhile (%s)', async change => {
    const { s, vault } = await readyVault();
    const call = vi.spyOn(fake.bridge, 'call'), seals = () => call.mock.calls.filter(([action]) => action === 'sealBegin').length;
    let once = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (once && init?.method === 'POST' && String(input).endsWith('/uploads')) {
        once = false;
        const recs = fake.records.get(vault)!, last = recs[recs.length - 1];
        recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change, state: { members: last.state.members } });
        await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: recs.length } }]) });
      }
      return fake.fetch(input, init);
    });
    const before = fake.uploads.size;
    await s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {});
    expect([change, seals(), fake.uploads.size - before]).toEqual([change, change === 'add' ? 1 : 2, change === 'add' ? 1 : 2]);
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  // The browser that changed the members closed before it told the witness, and the server wants what is
  // signed for the newest list.
  it.each(['add', 'remove'])('saves a file after a change of the members that the witness has not heard of (%s)', async change => {
    const { s, vault } = await readyVault(), recs = fake.records.get(vault)!, last = recs[recs.length - 1];
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change, state: { members: last.state.members } });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const cp = new Headers(init?.headers).get('KyDrive-Vault-Checkpoint');
      if (init?.method === 'POST' && String(input).endsWith('/complete') && JSON.parse(atob(cp!.replaceAll('-', '+').replaceAll('_', '/'))).head.sequence < recs.length) return Response.json({ error: 'Vault state changed' }, { status: 409 });
      return fake.fetch(input, init);
    });
    await s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {});
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  it('says so when somebody saved another version of the file meanwhile, and does not save over it', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const [item] = s.list(''), version = fake.versions.get(item.id)!;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).endsWith('/complete') && version.manifest.number === 1) {
        await theirs(vault);
        fake.versions.set(item.id, { ...version, manifest: { ...version.manifest, number: 2, digest: 'd' }, seq: fake.feed.get(vault)!.length });
      }
      return fake.fetch(input, init);
    });
    await expect(s.upload(vault, '', new File(['two'], 'a.txt'), 'a.txt', () => {}, item)).rejects.toThrow('This file was changed');
    expect(fake.versions.get(item.id)!.manifest.digest).toBe('d');
    expect([...fake.uploads.values()].map(u => !!u.done)).toEqual([true, true]); // its room is free again
  });

  it('asks only a few times in all, however often the connection comes back', async () => {
    const { s, vault } = await readyVault();
    const why: (string | undefined)[] = [];
    let away = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).endsWith('/complete')) away = true;
      if (away) throw new TypeError('network');
      return fake.fetch(input, init);
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, (on, reason) => { if (!on) return; why.push(reason); if (why.length === 3) away = false; }).then(() => 'saved', (e: Error) => e.message);
      await elapse(done);
      expect(await done).toBe(MAYBE_SAVED);
    } finally { vi.useRealTimers(); }
    expect(why).toEqual(Array(3).fill(CHECKING));
    expect(fake.uploads.size).toBe(1);
  });

  it('says that a file is not saved when its version is cancelled and the workspace can\'t be opened again', async () => {
    const { s, vault } = await readyVault();
    const why: (string | undefined)[] = [], kept: Kept = {};
    let away = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (away || !why.length && init?.method === 'POST' && String(input).endsWith('/complete')) throw new TypeError('network');
      return fake.fetch(input, init);
    });
    const send = () => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, (on, reason) => { if (!on) return; if (!why.length) { away = true; s.close(); } why.push(reason); }, work => work(), kept);
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const done = send().then(() => 'saved', (e: Error) => e.message);
      await elapse(done);
      expect(await done).toBe(NOT_SAVED);
    } finally { vi.useRealTimers(); }
    expect(why).toEqual([AGAIN, AGAIN, AGAIN]);
    away = false;
    await s.open(vault);
    await s.loadTree();
    await send();
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  // The members' checkpoint of the check is too old after a long last part. The new one is there before
  // the version is announced: opening the workspace again, or a stop, would cancel what is announced.
  for (const what of ['the members changed', 'the org stops', 'the check that follows leaves a change open']) it(`saves a file at most once, and cancels nothing, when ${what} during a long last part`, async () => {
    const { s, vault } = await readyVault();
    const call = vi.spyOn(fake.bridge, 'call'), clock = Date.now.bind(Date);
    const open = what === 'the check that follows leaves a change open';
    let ahead = 0, stop = false, stops = 0;
    const now = vi.spyOn(Date, 'now').mockImplementation(() => clock() + ahead);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (stop && url.startsWith(`/api/vault-witness/log-${vault}`)) { stop = false; stops++; return STOPPED(); }
      const r = await fake.fetch(input, init);
      if (init?.method !== 'PUT' || !url.startsWith('/api/vault-uploads/')) return r;
      await vi.waitFor(() => expect((s as unknown as { verified: string }).verified).toBe(vault)); // the check beside it is over
      ahead = 31_000;
      if (what === 'the org stops') { stop = true; return r; }
      if (what !== 'the members changed') fake.outcomes.push({ code: 'ok', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
      const recs = fake.records.get(vault)!, last = recs[recs.length - 1];
      recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
      fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
      await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: recs.length } }]) });
      return r;
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}).then(() => 'saved', (e: Error) => e.message);
      await elapse(done, 30_000);
      expect(await done).toEqual(open ? expect.stringContaining('not yet recorded') : 'saved');
    } finally { vi.useRealTimers(); now.mockRestore(); }
    expect(stops).toBe(what === 'the org stops' ? 1 : 0);
    expect([call.mock.calls.filter(([action]) => action === 'sealBegin').length, fake.cancels, s.list('').map(i => i.name)]).toEqual([1, [], open ? [] : ['p.txt']]);
    expect(fake.requests.filter(r => r.url.endsWith('/complete'))).toHaveLength(open ? 0 : 1);
  });

  // The browser holds the original by reference. Another content never goes up under its name.
  for (const how of ['was changed', 'can\'t be read']) it(`says so when the original ${how} before it is sealed again`, async () => {
    const file = new File(['private'], 'p.txt');
    const { s, send, seals } = await again(() => {
      for (const u of fake.uploads.values()) u.done = true;
      vi.spyOn(file, 'slice').mockImplementation(() => how === 'was changed' ? new Blob(['another']) : { arrayBuffer: () => Promise.reject(new DOMException('gone', 'NotReadableError')) } as unknown as Blob);
      return undefined;
    }, file);
    expect(await send()).toBe(FILE_CHANGED);
    expect(await send()).toBe(FILE_CHANGED); // Retry too
    expect([seals(), fake.uploads.size, s.list('')]).toEqual([3, 1, []]);
  });

  // The server may still be saving when the page asks again. Until it says that the lost completion
  // can't land any more, nothing else is sent for this file.
  for (const [what, step] of [['completion', /\/complete$/], ['item', /\/items\//]] as const) for (const answer of ['lost', '404'])
    it(`waits for a ${what} that is still on its way when its answer is ${answer}, and saves the file once`, async () => {
      const { s, vault } = await readyVault();
      let late: (() => Promise<Response>) | undefined, checks = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (late || init?.method !== 'POST' || !step.test(String(input))) return fake.fetch(input, init);
        late = () => fake.fetch(input, init); fake.cancelAnswer = null;
        if (answer === 'lost') throw new TypeError('network');
        return new Response('proxy', { status: 404 });
      });
      const call = vi.spyOn(fake.bridge, 'call');
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, on => { if (on) checks++; });
        done.catch(() => {});
        await vi.waitFor(() => expect(checks).toBe(1));
        await vi.advanceTimersByTimeAsync(2_000);
        await vi.waitFor(() => expect(checks).toBe(2));
        expect((await late!()).ok).toBe(true);
        await elapse(done);
        await done;
      } finally { vi.useRealTimers(); }
      expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
      expect(fake.requests.filter(r => r.method === 'POST' && (r.url.endsWith('/uploads') || r.url.endsWith('/complete') || r.url.includes('/items/')))).toHaveLength(3);
      expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
    });

  // A refused check wins: the file stays open until a check passes, and is not sealed again.
  it('passes a refused check on when the version was answered 404, and saves the file once after it', async () => {
    const { s, vault } = await readyVault();
    const call = vi.spyOn(fake.bridge, 'call'), kept: Kept = {};
    let answered = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await fake.fetch(input, init);
      if (!String(input).endsWith('/complete') || answered++) return r;
      fake.outcomes = [{ code: 'rolled_back' }];
      return new Response('proxy', { status: 404 });
    });
    const send = () => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, () => {}, work => work(), kept);
    await expect(send()).rejects.toBeInstanceOf(FeedRolledBack);
    fake.outcomes = [];
    await send();
    expect(call.mock.calls.filter(([action]) => action === 'sealBegin')).toHaveLength(1);
    expect(s.list('').map(i => i.name)).toEqual(['p.txt']);
  });

  it('finds a file that was moved before the retry, and seals again after a refusal', async () => {
    const { s, vault } = await readyVault();
    const folder = crypto.randomUUID(), kept: Kept = {};
    await s.change({ Action: 'create', Kind: 'folder', Item: folder, Parent: '', Name: 'Folder' });
    let lost = false, refused = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (lost) throw new TypeError('network');
      if (refused && init?.method === 'PUT' && String(input).startsWith('/api/vault-uploads/')) return Response.json({ error: 'gone' }, { status: 404 });
      const r = await fake.fetch(input, init);
      if (init?.method === 'POST' && String(input).includes('/items/')) lost = true;
      return r;
    });
    const send = () => s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, () => {}, work => work(), kept);
    await expect(send()).rejects.toThrow('gone');
    expect(kept.sending).toBeUndefined();
    refused = false;
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const first = send().then(() => 'saved', (e: Error) => e.message);
      await vi.waitFor(() => expect(lost).toBe(true));
      await elapse(first);
      expect(await first).toBe(MAYBE_SAVED);
    } finally { vi.useRealTimers(); }
    vi.stubGlobal('fetch', fake.fetch);
    await s.sync();
    await s.change({ Action: 'move', Kind: 'file', Item: s.list('')[1].id, Parent: folder, Name: 'p.txt' });
    const items = fake.requests.filter(r => r.url.includes('/items/')).length;
    await send();
    expect(fake.requests.filter(r => r.url.includes('/items/'))).toHaveLength(items);
    expect(s.all().map(i => i.name)).toEqual(['Folder', 'p.txt']);
  });

  // The stop interrupts the check that follows the save: it runs before the upload is done.
  for (const refused of [false, true]) it(`checks a replacement whose check the stop interrupted${refused ? ', and passes its refusal on' : ''}`, async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    let stopped = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (stopped) return STOPPED();
      const r = await fake.fetch(input, init);
      if (String(input).endsWith('/complete')) stopped = true;
      return r;
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      let paused = false;
      const done = s.upload(vault, '', new File(['two!'], 'a.txt'), 'a.txt', () => {}, s.list('')[0], on => { paused = on; });
      const settled = done.then(() => 'done', (e: unknown) => e);
      await vi.waitFor(() => expect(paused).toBe(true));
      const runs = fake.runs.length;
      vi.stubGlobal('fetch', fake.fetch);
      if (refused) fake.outcomes = [{ code: 'rolled_back' }];
      await vi.advanceTimersByTimeAsync(30_000);
      if (refused) expect(await settled).toBeInstanceOf(FeedRolledBack);
      else expect(await settled).toBe('done');
      expect(fake.runs.length).toBeGreaterThan(runs);
    } finally { vi.useRealTimers(); }
    if (!refused) expect(s.list('').map(i => i.name)).toEqual(['a.txt']); // listed only after a check
    expect(fake.requests.filter(r => r.url.endsWith('/complete'))).toHaveLength(2);
  });

  it('refuses everything else at once while an upload is paused, and holds no lock', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const [item] = s.list('');
    for (const step of [/\/uploads$/, /\/vault-uploads\/[^/]+$/, /\/complete$/, /\/items\//]) {
      let stopped = false, turns = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (step.test(String(input)) && init?.method !== 'GET') stopped = true;
        return stopped ? STOPPED() : fake.fetch(input, init);
      });
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        let paused = false;
        const done = s.upload(vault, '', new File(['two'], 'b.txt'), `${turns}${step.source.length}.txt`, () => {}, undefined, on => { paused = on; }, async work => { turns++; try { await work(); } finally { turns--; } });
        done.catch(() => {});
        await vi.waitFor(() => expect(paused).toBe(true));
        expect(turns).toBe(0);
        const refused = { status: 403, code: 'org_not_active' };
        await expect(s.download(vault, item)).rejects.toMatchObject(refused);
        await expect(s.sync()).rejects.toMatchObject(refused);
        await expect(s.change({ Action: 'trash', Kind: 'file', Item: item.id })).rejects.toMatchObject(refused);
        await expect(s.open(vault)).rejects.toMatchObject(refused); // leaves no vault open
        vi.stubGlobal('fetch', fake.fetch);
        await vi.advanceTimersByTimeAsync(30_000);
        await done;
        expect(paused).toBe(false);
      } finally { vi.useRealTimers(); }
    }
    expect(s.list('')).toHaveLength(5);
    expect(await (await s.download(vault, item)).text()).toBe('one');
  });

  it('stops a paused upload once another workspace is open', async () => {
    const { s, vault } = await readyVault();
    const other = await s.createWorkspaceVault('w2');
    await s.open(vault);
    await s.loadTree();
    vi.stubGlobal('fetch', async () => STOPPED());
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      let paused = false;
      const done = s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {}, undefined, on => { paused = on; });
      const refused = expect(done).rejects.toBeInstanceOf(VaultChanged);
      await vi.waitFor(() => expect(paused).toBe(true));
      vi.stubGlobal('fetch', fake.fetch);
      await s.open(other);
      await s.loadTree();
      await vi.advanceTimersByTimeAsync(30_000);
      await refused;
    } finally { vi.useRealTimers(); }
    expect(s.list('')).toEqual([]);
    expect(fake.uploads.size).toBe(0);
  });

  it('drops everything opened when the end check fails', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['hello'], 'a.txt'), 'a.txt', () => {});
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown) => { if (action === 'openEnd') throw new Error('The file did not match its signed manifest'); return real<T>(action, input); };
    await expect(s.download(vault, s.list('')[0])).rejects.toThrow('signed manifest');
  });

  it('asks for the version the verified tree names and refuses an older one sent instead', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const [item] = s.list('');
    const opened: unknown[] = [];
    const real = fake.bridge.call;
    fake.bridge.call = <T,>(action: string, input?: unknown) => { if (action === 'openBegin') opened.push(input); return real<T>(action, input); };
    // The tree proves version 2; the server still answers with its signed version 1.
    await expect(s.download(vault, { ...item, latest: 2 })).rejects.toThrow('another version');
    expect(fake.requests.at(-1)?.url).toMatch(/\/versions\/2$/);
    expect(opened).toEqual([]);
    await s.download(vault, item);
    expect(opened).toEqual([expect.objectContaining({ File: item.id, Number: 1 })]);
  });

  it('refuses work begun for one vault once another is open', async () => {
    const { s, vault } = await readyVault();
    const other = await s.createWorkspaceVault('w2');
    await s.open(other);
    await s.loadTree();
    await expect(s.upload(vault, '', new File(['private'], 'p.txt'), 'p.txt', () => {})).rejects.toBeInstanceOf(VaultChanged);
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'x' }, vault)).rejects.toBeInstanceOf(VaultChanged);
    expect(fake.requests.some(r => r.url.startsWith(`/api/vaults/${other}/files/`) || r.url.startsWith(`/api/vaults/${other}/items/`))).toBe(false);
  });

  it('locks the vault at sign-out: nothing signs or opens until it is unlocked again', async () => {
    const s = await vaultSession('u1', config, () => Promise.resolve(fake.bridge));
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    const vault = await s.createWorkspaceVault('w1');
    await s.open(vault);
    await lockVaultSession();
    expect(s.isUnlocked()).toBe(false);
    await expect(s.request('GET', '/api/vault-keys/u1')).rejects.toThrow('Link this browser first');
    await expect(s.download(vault, { id: 'f', kind: 'file', parent: '', state: 'live', latest: 1, name: 'x' })).rejects.toThrow('Open the encrypted workspace first');
    const next = await vaultSession('u1', config, () => Promise.resolve(fake.bridge));
    expect(next).not.toBe(s);
    expect(next.isUnlocked()).toBe(false);
    await next.unlock(PASSPHRASE);
    await expect(next.request('GET', '/api/vault-keys/u1')).resolves.toBeTruthy();
  });

  it('finishes an enrollment cut short at the next unlock', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    fake.failRecoveryPost = true;
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow();
    expect(fake.keys.has('u1')).toBe(false);
    const reloaded = new VaultSession('u1', config, fake.bridge);
    expect(await reloaded.unlock(PASSPHRASE)).toBe(RECOVERY);
    expect(fake.keys.get('u1')).toEqual({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
  });

  it('gets a recovery key for a key that an earlier version enrolled alone', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    fake.failRecoveryPost = true;
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow();
    fake.keys.set('u1', { recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
    expect(await new VaultSession('u1', config, fake.bridge).unlock(PASSPHRASE)).toBe(RECOVERY);
    expect(fake.recoveryPosts).toHaveLength(1);
  });

  // Two browsers set up at once: the second learns that the account's key is another one, also when
  // the first was quicker only after it had looked.
  it.each([['before it looks', true], ['after it looked', false]])('refuses its key when another browser set up first, %s', async (_, before) => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    const theirs = { recipient: 'age1pqother', signing: 'b3RoZXI=' };
    if (before) fake.keys.set('u1', theirs);
    else vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === '/api/vault-recovery') fake.keys.set('u1', theirs);
      return fake.fetch(input, init);
    });
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow('does not match this browser');
    expect(fake.keys.get('u1')).toEqual(theirs);
    expect(fake.recoveryPosts).toHaveLength(0);
  });

  it('shows a recovery key again after a reload, until the person says it is saved', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    expect(await s.createKey(PASSPHRASE)).toBe(RECOVERY);
    for (let i = 0; i < 2; i++) expect(await new VaultSession('u1', config, fake.bridge).unlock(PASSPHRASE)).toBe(RECOVERY);
    expect(new Set(fake.recoveryPosts).size).toBe(1); // the same registration each time
    expect(JSON.stringify(localStorage)).not.toContain(RECOVERY);
    const last = new VaultSession('u1', config, fake.bridge);
    await last.unlock(PASSPHRASE);
    last.recoverySaved();
    expect(await new VaultSession('u1', config, fake.bridge).unlock(PASSPHRASE)).toBeNull();
  });

  it('forgets an unconfirmed recovery key only when the server holds a newer one', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    const unlock = (status: number) => {
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/vault-recovery' && status ? Response.json({ error: 'refused' }, { status }) : fake.fetch(input, init));
      return new VaultSession('u1', config, fake.bridge).unlock(PASSPHRASE);
    };
    await expect(unlock(503)).rejects.toThrow('refused');
    expect(await unlock(0)).toBe(RECOVERY);
    const refusedPost = (status: number) => {
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input) === '/api/vault-recovery' && init?.method === 'POST' ? Response.json({ error: 'refused' }, { status }) : fake.fetch(input, init));
      return new VaultSession('u1', config, fake.bridge).unlock(PASSPHRASE);
    };
    // Too many reloads: the key is shown only if the server still has this very copy. A restored one
    // may not, and then there is nothing to confirm yet, and the next opening registers it.
    expect(await refusedPost(429)).toBe(RECOVERY);
    const copy = fake.recoveryBody;
    for (const held of [null, { ...copy, copy: 'YW5vdGhlcg==' }, { ...copy, record: { user: 'u1', sequence: 9 } }]) {
      fake.recoveryBody = held as typeof copy;
      expect(await refusedPost(429)).toBeNull();
    }
    expect(await unlock(429)).toBeNull(); // nor can it be asked
    expect(await unlock(0)).toBe(RECOVERY);
    expect(fake.recoveryBody).toEqual(copy);
    expect(await unlock(409)).toBeNull();
    expect(await unlock(0)).toBeNull();
  });

  it('resumes the same recovery registration after its reply was lost', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    fake.loseRecoveryReply = true;
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow();
    const pending = localStorage.getItem('kydrive-vault-recovery-pending:u1');
    expect(pending).toBeTruthy();
    expect(JSON.stringify(localStorage)).not.toContain(RECOVERY);
    // A reload: a new page session unlocks and finishes the same registration.
    const reloaded = new VaultSession('u1', config, fake.bridge);
    expect(await reloaded.unlock(PASSPHRASE)).toBe(RECOVERY);
    expect(fake.recoveryPosts).toHaveLength(2);
    expect(fake.recoveryPosts[1]).toBe(fake.recoveryPosts[0]);
  });

  it('verifies history with the recovery chain of a member whose key was replaced', async () => {
    const { s, vault } = await readyVault();
    const old = { recipient: 'age1pqold', signing: 'b2xk' }, replaced = { recipient: 'age1pqnew', signing: 'bmV3' };
    fake.keys.set('u2', old);
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'editor' }];
    await s.reconcile();
    // u2 replaced their key with the recovery key: the log still pins the old one.
    fake.keys.set('u2', replaced);
    const chain = [{ sequence: 1, key: old }, { sequence: 2, key: replaced }];
    fake.recoveryChains.set('u2', chain);
    fake.histories = [];
    await s.open(vault);
    expect(fake.histories.map(h => h.action)).toEqual(['verifyHistory', 'openVault']);
    for (const h of fake.histories) expect(h.recovery).toEqual({ u2: chain });
    const asked = fake.requests.filter(r => r.url.startsWith('/api/vault-recovery/u2/records')).map(r => r.url.split('?')[1]);
    expect(asked).toEqual(['after=0', `key=${await fingerprint(old)}`, 'after=1']); // at first for giving it back, then as the proof
    // Nobody's key changed: there is nothing to prove.
    fake.recoveryChains.clear();
    fake.keys.set('u2', old);
    fake.requests = [];
    await s.open(vault);
    expect(fake.requests.some(r => r.url.includes('/records?key='))).toBe(false);
  });

  it('trusts the one new key the person said yes to, also when the workspace then fails to open', async () => {
    const { s, vault } = await readyVault();
    const key = (n: string) => ({ recipient: `age1pq${n}`, signing: btoa(n) }), [a, b, c] = ['a', 'b', 'c'].map(key), prints = await Promise.all([a, b, c].map(fingerprint));
    fake.keys.set('u2', a);
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'editor' }];
    await s.reconcile();
    const pinned = () => (JSON.parse(localStorage.getItem('kydrive-vault-pins:u1')!) as { keys: Record<string, string> }).keys.u2;
    // shows has the workspace's list name another key for them.
    const shows = (n: number) => { fake.keys.set('u2', [a, b, c][n]); for (const r of fake.records.get(vault)!) for (const m of r.state.members) if (m.user === 'u2') m.fingerprint = prints[n]; };
    const pause = { stopped: () => false, waiting: () => {}, wait: async () => {} };
    const planned = (accepted: string[] = []) => plan(s, [{ workspace: 'w1', vault, name: 'My files', accepted }], Infinity, pause);
    const yes = `${KEY}u2:${prints[1]}`;
    shows(1);
    expect((await planned()).closed).toEqual([expect.objectContaining({ vault, ask: yes })]);
    expect(pinned()).toBe(prints[0]);
    // The opening after the yes gets no answer: the accepted key stays pinned.
    let asked = 0;
    const second = (then: () => void) => vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/api/vault-keys/u1') && ++asked > 1) then();
      return fake.fetch(input, init);
    });
    second(() => { throw new TypeError('network'); });
    expect((await planned([yes])).closed).toEqual([{ path: 'My files', reason: expect.any(String) }]);
    expect(asked).toBeGreaterThan(1);
    expect(pinned()).toBe(prints[1]);
    // It shows a third key: that is another question, and not pinned.
    s.acceptKey('u2', prints[0]);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await fake.fetch(input, init);
      if (String(input).endsWith('/api/vault-keys/u2')) shows(2); // from the next opening on
      return r;
    });
    expect((await planned([yes])).closed).toEqual([expect.objectContaining({ vault, ask: `${KEY}u2:${prints[2]}` })]);
    expect(pinned()).toBe(prints[1]);
    // The very key opens it.
    vi.stubGlobal('fetch', fake.fetch);
    shows(1);
    expect((await planned()).closed).toEqual([]);
  });

  it('frees the stream handle of an interrupted download', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['hello'], 'a.txt'), 'a.txt', () => {});
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await fake.fetch(input, init);
      if (!/\/versions\/\d+$/.test(String(input))) return r;
      const body = new ReadableStream({ start(c) { c.enqueue(new Uint8Array([1, 2])); c.error(new TypeError('network')); } });
      return new Response(body, { headers: r.headers });
    });
    await expect(s.download(vault, s.list('')[0])).rejects.toThrow('network');
    expect(fake.closed).toHaveLength(1);
  });

  it('reopens the vault when another manager changed its members', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!, last = recs[recs.length - 1];
    // Another manager's record, already sent to the witness.
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: recs.length } }]) });
    await s.refresh();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'after' }, vault);
    expect(s.list('').map(i => i.name)).toContain('after');
  });

  it('keeps the newest verified head and refuses a log rolled back behind it', async () => {
    const { s, vault } = await readyVault();
    const head = () => JSON.parse(localStorage.getItem(`kydrive-vault-head:u1:${vault}`) ?? 'null');
    const recs = fake.records.get(vault)!, first = recs.length, last = recs[recs.length - 1];
    expect(head()).toEqual({ log: 'log-' + vault, sequence: first, hash: 'h' + first });
    expect(fake.histories.find(h => h.action === 'openVault')?.pin).toBeNull(); // the first open
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await s.open(vault);
    expect(fake.histories.filter(h => h.action === 'verifyHistory').at(-1)?.pin).toEqual({ log: 'log-' + vault, sequence: first, hash: 'h' + first });
    expect(head().sequence).toBe(first + 1);
    recs.pop(); // the server and witness are restored to the older head
    await expect(s.open(vault)).rejects.toThrow('rolled back');
    expect(head().sequence).toBe(first + 1);
  });

  // memory is a browser's saved histories (IndexedDB, which jsdom lacks).
  const memory = () => {
    const kept = new Map<string, unknown>(), wiped = new Set<string>();
    const store: Histories = {
      get: async (u, v) => structuredClone(kept.get(`${u}:${v}`)),
      put: async (u, v, h) => { if (!wiped.has(u)) kept.set(`${u}:${v}`, structuredClone(h)); },
      allow: async u => { wiped.delete(u); },
      forget: async u => { wiped.add(u); for (const k of kept.keys()) if (k.startsWith(u + ':')) kept.delete(k); },
      drop: async (u, vaults) => { for (const v of vaults) kept.delete(`${u}:${v}`); },
    };
    return { kept, store };
  };
  // changedAfterBackup: u9 joined after the backup, this browser opened the workspace since, and
  // the server was restored: it lost that record and u9's key. The witness lost nothing.
  const nine = { recipient: 'age1pqu9', signing: 'dTk=' };
  async function changedAfterBackup(seen = true, reopen = config) {
    await readyVault();
    const vault = [...fake.records.keys()][0], { kept, store } = memory();
    const s = new VaultSession('u1', config, fake.bridge, location.origin, store);
    await s.open(vault);
    const before = fake.records.get(vault)!, last = before.at(-1)!;
    const added = { vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: await fingerprint(nine), role: 'reader' }] } };
    fake.records.set(vault, [...before, added]);
    fake.keys.set('u9', nine);
    if (seen) await s.open(vault);
    await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: added.sequence } }]) });
    fake.records.set(vault, before);
    fake.keys.delete('u9');
    fake.restored.add(vault);
    // The witness never moves back, whatever the restored server forwards to it.
    const checkpoint = fake.checkpoints.get('log-' + vault)!;
    const server = fake.fetch;
    fake.fetch = async (input, init) => { const r = await server(input, init); fake.checkpoints.set('log-' + vault, checkpoint); return String(input).startsWith('/api/vault-witness/log-') ? Response.json(checkpoint) : r; };
    vi.stubGlobal('fetch', fake.fetch);
    return { s: reopen === config ? s : new VaultSession('u1', reopen, fake.bridge, location.origin, store), vault, kept, store, added, before };
  }

  it('gives a restored server back the membership changes this browser saw, and opens', async () => {
    const { s, vault, added } = await changedAfterBackup();
    await s.open(vault);
    expect(fake.replays).toEqual([expect.objectContaining({ records: [added] })]);
    expect(fake.records.get(vault)!.at(-1)).toEqual(added);
    expect(fake.histories.at(-1)!.keys).toHaveProperty('u9'); // the key this browser kept: the server lost it
    expect(fake.restored.has(vault)).toBe(false);
    fake.members = [...fake.members, { user_id: 'u9', name: 'Nine', role: 'reader' }];
    await s.reconcile(); // a manager's opening does this next: the server refuses a second replay
    expect(fake.replays).toHaveLength(1);
    await s.loadTree();
    expect(s.members().map(m => m.user)).toContain('u9');
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {}); // writable again
    // Everyone else opens it now; nothing is given twice.
    await s.open(vault);
    expect(fake.replays).toHaveLength(1);
  });

  // u9 is gone now, so only a browser that opened the workspace before can say which key was theirs.
  it('gives a restored server the public keys it lost, so that others can open the workspace', async () => {
    const { s, vault } = await changedAfterBackup();
    fake.gone = ['u9'];
    await s.open(vault);
    expect(fake.givenKeys.flatMap(g => g.keys.map(k => k.user))).toEqual(['u1', 'u9']); // the server takes u9's alone
    await new VaultSession('u1', config, fake.bridge, location.origin, memory().store).open(vault); // it never opened it before
    await s.open(vault);
    expect(fake.givenKeys).toHaveLength(1); // nothing is given twice
    // The history is there, and the key went only later, or an answer was lost.
    fake.keys.delete('u9');
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/keys') ? Response.json({ error: 'unavailable' }, { status: 503 }) : fake.fetch(input, init));
    await s.open(vault); // it opens here all the same
    vi.stubGlobal('fetch', fake.fetch);
    await s.open(vault);
    expect(fake.givenKeys.slice(1).map(g => g.keys.map(k => k.user))).toEqual([['u9']]);
    expect(fake.keys.has('u9')).toBe(true);
  });

  it('keeps the key replacement that a restored server lost, and gives it back', async () => {
    const { s, vault } = await changedAfterBackup();
    await s.open(vault);
    const recs = fake.records.get(vault)!, last = recs.at(-1)!;
    const newer = { recipient: 'age1pqu9b', signing: 'dTli' }, chain = [{ sequence: 1, key: nine }, { sequence: 2, key: newer }], print = await fingerprint(newer);
    fake.records.set(vault, [...recs, { ...last, sequence: last.sequence + 1, change: 'rekey', state: { members: last.state.members.map(m => m.user === 'u9' ? { ...m, fingerprint: print } : m) } }]);
    fake.keys.set('u9', newer); fake.recoveryChains.set('u9', chain);
    s.acceptKey('u9', print);
    await s.open(vault);
    // The server is back at the key from before, without the chain.
    const given = fake.givenKeys.length;
    fake.gone = ['u9'];
    for (const lose of [() => { fake.recoveryChains.delete('u9'); }, () => { fake.keys.set('u9', nine); fake.recoveryChains.set('u9', chain.slice(0, 1)); }]) {
      lose();
      await s.open(vault);
      expect(fake.givenKeys.at(-1)).toEqual({ keys: [{ user: 'u9', key: newer, chain }] });
      expect(fake.keys.get('u9')).toEqual(newer);
    }
    expect(fake.givenKeys).toHaveLength(given + 2);
    await s.open(vault);
    expect(fake.givenKeys).toHaveLength(given + 2);
    // A chain that leaves out a key the records name proves nothing of it.
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/u9/records?key=') ? Response.json({ records: chain.slice(1), more: false }) : fake.fetch(input, init));
    fake.histories = [];
    await s.open(vault);
    expect(fake.givenKeys.at(-1)).toEqual({ keys: [{ user: 'u9', key: newer, chain }] });
    expect(fake.givenKeys).toHaveLength(given + 3);
    for (const h of fake.histories) expect(h.recovery).toEqual({ u9: chain });
  });

  // u9 replaced their key before they joined, so the records name the new one only.
  it.each([['at once', false], ['at a later opening', true]])('gives back a key with the records that lead to it from one the workspace never named: kept %s', async (_, later) => {
    const { s, vault, store } = await changedAfterBackup();
    await s.open(vault);
    const older = { recipient: 'age1pqu8', signing: 'dTg=' }, chain = [{ sequence: 1, key: older }, { sequence: 2, key: nine }];
    fake.gone = [];
    fake.keys.set('u9', nine);
    if (later) await s.open(vault); // there is no chain yet
    fake.recoveryChains.set('u9', chain);
    await s.open(vault);
    expect(((await store.get('u1', vault)) as { chains: Record<string, unknown> }).chains.u9).toEqual(chain);
    fake.requests = [];
    await s.open(vault);
    expect(fake.requests.some(r => r.url.startsWith('/api/vault-recovery/u9/'))).toBe(false); // kept once is enough
    fake.givenKeys = [];
    fake.gone = ['u9'];
    fake.keys.set('u9', older); fake.recoveryChains.set('u9', chain.slice(0, 1));
    fake.histories = [];
    await s.open(vault);
    expect(fake.givenKeys).toEqual([{ keys: [{ user: 'u9', key: nine, chain }] }]);
    for (const h of fake.histories) expect(h.recovery).toEqual({}); // nothing to prove in the records
    expect(fake.keys.get('u9')).toEqual(nine);
  });

  it('gives nothing back over a sign-in that only reads', async () => {
    const { s, vault, store } = await changedAfterBackup();
    fake.gone = ['u9'];
    await s.open(vault);
    fake.givenKeys = [];
    fake.keys.delete('u9');
    const reads = new VaultSession('u1', { ...config, read_only: true }, fake.bridge, location.origin, store);
    fake.requests = [];
    await reads.open(vault);
    expect(fake.givenKeys).toEqual([]);
    expect(fake.requests.some(r => r.url.includes('after=0'))).toBe(false); // it will never give any
  });

  it('gives the other keys back when one chain is too long for the server', async () => {
    const { s, vault, store } = await changedAfterBackup();
    const kept = await store.get('u1', vault) as { chains?: Record<string, unknown[]> };
    await store.put('u1', vault, { ...kept, chains: { u1: [{ sequence: 1, key: nine, pad: 'x'.repeat(1_000_001) }] } });
    fake.gone = ['u9'];
    await s.open(vault);
    expect(fake.givenKeys.flatMap(g => g.keys.map(k => k.user))).toEqual(['u9']);
  });

  // The server answers the replay itself: this browser's clock is off, or it can't take it now.
  it.each([['device_clock', 401, ClockWrong], ['unavailable', 503, HttpError]])('leaves no workspace open when the server answers the replay %s, and gives the changes back later', async (error, status, kind) => {
    const { s, vault, added } = await changedAfterBackup(), server = fake.fetch;
    let asked = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/replay') ? (asked++, Response.json({ error }, { status })) : server(input, init));
    await expect(s.open(vault)).rejects.toBeInstanceOf(kind);
    expect(asked).toBe(1);
    expect(s.role()).toBe('');
    await expect(s.loadTree()).rejects.toThrow('Open the encrypted workspace first.');
    expect(fake.replays).toHaveLength(0);
    vi.stubGlobal('fetch', server);
    await s.open(vault);
    expect(fake.records.get(vault)!.at(-1)).toEqual(added);
  });

  // tookBack: u2 (Editor) and u3 (Manager) are in the backup. Then u2 was removed and u3 made Reader,
  // which this browser saw. The server was restored, and its groups are those of the backup.
  async function tookBack(after: (s: VaultSession) => Promise<unknown> = async () => {}) {
    await readyVault();
    const vault = [...fake.records.keys()][0], { store } = memory();
    const s = new VaultSession('u1', config, fake.bridge, location.origin, store);
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' }); fake.keys.set('u3', { recipient: 'age1pqu3', signing: 'dTM=' });
    const me = { user_id: 'u1', name: 'Me', role: 'manager' }, bea = { user_id: 'u2', name: 'Bea', role: 'editor' }, cy = { user_id: 'u3', name: 'Cy', role: 'manager' };
    const groups = async (...members: typeof fake.members) => { fake.members = members; await s.open(vault); await s.reconcile(); };
    await groups(me, bea, cy);
    const backup = fake.records.get(vault)!;
    await groups(me, { ...cy, role: 'reader' });
    await after(s);
    fake.records.set(vault, backup); fake.restored.add(vault);
    fake.members = [me, bea, cy];
    const roles = () => Object.fromEntries(fake.records.get(vault)!.at(-1)!.state.members.map(m => [m.user, m.role]));
    return { s, vault, me, bea, cy, roles };
  }

  it('lets nobody in again by itself whom a change after the backup removed or gave a lower role', async () => {
    const { s, vault, bea, cy, roles } = await tookBack();
    await s.open(vault);
    const want = [{ ...bea, now: '' }, { ...cy, now: 'reader' }], left = { u1: 'manager', u3: 'reader' };
    expect((await s.reconcile()).undecided).toEqual(want);
    expect(roles()).toEqual(left);
    // Nor after a reload, or in the browser of another manager, which kept nothing.
    const other = new VaultSession('u1', config, fake.bridge, location.origin, memory().store);
    await other.open(vault);
    expect((await other.reconcile()).undecided).toEqual(want);
    expect(roles()).toEqual(left);
    // Only for the person and the role that the manager confirmed.
    expect((await other.reconcile({ ...bea, role: 'manager' })).undecided).toEqual(want);
    expect((await other.reconcile(bea)).undecided).toEqual([want[1]]);
    expect(roles()).toEqual({ ...left, u2: 'editor' });
    expect((await other.reconcile(cy)).undecided).toEqual([]);
    expect(roles()).toEqual({ u1: 'manager', u2: 'editor', u3: 'manager' });
    await s.open(vault);
    expect((await s.reconcile()).undecided).toEqual([]); // decided for everybody
  });

  it('asks nothing once the groups are right again, or about somebody who was added again', async () => {
    const { s, vault, me, bea, cy, roles } = await tookBack(async s => {
      fake.members = [...fake.members, { user_id: 'u2', name: 'Bea', role: 'editor' }];
      await s.reconcile();
    });
    await s.open(vault);
    expect((await s.reconcile()).undecided).toEqual([{ ...cy, now: 'reader' }]);
    fake.members = [me, bea, { ...cy, role: 'reader' }];
    const last = fake.records.get(vault)!.length;
    expect((await s.reconcile()).undecided).toEqual([]);
    expect([fake.records.get(vault)!.length, roles()]).toEqual([last, { u1: 'manager', u2: 'editor', u3: 'reader' }]);
    // Less access than such a change gave is taken without a question.
    fake.members = [me, { ...bea, role: 'reader' }, { ...cy, role: 'reader' }];
    expect([(await s.reconcile()).undecided, roles()]).toEqual([[], { u1: 'manager', u2: 'reader', u3: 'reader' }]);
    // A change made since the restore is followed as always, also for somebody who was never here.
    fake.keys.set('u4', { recipient: 'age1pqu4', signing: 'dTQ=' });
    fake.members = [me, { ...cy, role: 'reader' }, { user_id: 'u4', name: 'Di', role: 'editor' }];
    await s.reconcile();
    fake.members = [...fake.members, bea];
    expect((await s.reconcile()).undecided).toEqual([]);
    expect(roles()).toEqual({ u1: 'manager', u2: 'editor', u3: 'reader', u4: 'editor' });
  });

  it('shows a manager whom a change after the backup removed, and adds them only when told to', async () => {
    const { s, vault, roles } = await tookBack();
    await s.open(vault);
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault, kind: 'shared', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    const box = within(await screen.findByRole('region', { name: 'Check who may open this workspace' }));
    expect([!!box.getByText('Removed after the backup'), !!box.getByText('Made Reader after the backup, was Manager')]).toEqual([true, true]);
    fireEvent.click(box.getByRole('button', { name: 'Add Bea again' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Cancel' }));
    expect(roles()).toEqual({ u1: 'manager', u3: 'reader' });
    fireEvent.click(box.getByRole('button', { name: 'Add Bea again' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Add again' }));
    await waitFor(() => expect(roles()).toEqual({ u1: 'manager', u2: 'editor', u3: 'reader' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Make Cy Manager again' }));
    expect(screen.queryByRole('button', { name: 'Add Bea again' })).toBeNull();
    fireEvent.click(await screen.findByRole('button', { name: 'Change the role' }));
    await waitFor(() => expect(roles()).toEqual({ u1: 'manager', u2: 'editor', u3: 'manager' }));
    expect((await screen.findAllByRole('button', { name: 'Upload files' })).length).toBeGreaterThan(0);
    expect(screen.queryByRole('region', { name: 'Check who may open this workspace' })).toBeNull();
  });

  it('opens with the membership changes this browser saw, and gives none back, when it may only read', async () => {
    const { s, vault, before } = await changedAfterBackup(true, { ...config, read_only: true });
    expect((await s.open(vault)).members.map(m => m.user)).toContain('u9');
    await s.loadTree();
    expect(fake.replays).toHaveLength(0);
    expect(fake.records.get(vault)).toEqual(before);
  });

  it('opens without the key of a member whom the restored server forgot, when this browser holds it', async () => {
    const { s, vault, added } = await changedAfterBackup();
    fake.records.get(vault)!.push(added); fake.restored.delete(vault); // another browser gave the record back
    await s.open(vault);
    expect(fake.replays).toHaveLength(0);
    const fresh = new VaultSession('u1', config, fake.bridge, location.origin, memory().store);
    await expect(fresh.open(vault)).rejects.toThrow('that person must open Drive once');
  });

  it('says what brings back membership changes this browser never saw', async () => {
    const { s, vault } = await changedAfterBackup(false);
    await expect(s.open(vault)).rejects.toThrow('Someone who opened the workspace after the last change must open it once more');
    expect(fake.replays).toHaveLength(0);
  });

  it('reads the history again when another device gave the records back first', async () => {
    const { s, vault, added } = await changedAfterBackup();
    const server = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/replay') && fake.restored.delete(vault)) fake.records.get(vault)!.push(added);
      return server(input, init);
    });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    expect((await s.open(vault)).members.map(m => m.user)).toContain('u9');
    expect(fake.records.get(vault)!.filter(r => r.sequence === added.sequence)).toHaveLength(1);
  });

  it('refuses a shorter list of members from a server that was not restored', async () => {
    const { s, vault, before } = await changedAfterBackup();
    fake.restored.delete(vault);
    await expect(s.open(vault)).rejects.toThrow('older than this browser has seen');
    expect(fake.replays).toHaveLength(2); // once more after reading again
    expect(fake.records.get(vault)).toEqual(before);
    expect(() => s.members()).toThrow(); // nothing stays open
  });

  it('does not open while the restored server still waits for more of the history', async () => {
    const { s, vault } = await changedAfterBackup();
    fake.replayStaged = true;
    await expect(s.open(vault)).rejects.toThrow('older than this browser has seen');
    expect(() => s.members()).toThrow();
  });

  it('refuses a server log this browser\'s history does not extend, and sends it nothing', async () => {
    const { s, vault } = await changedAfterBackup();
    const server = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await server(input, init);
      if (!String(input).includes('/records')) return r;
      const page = await r.json() as { head: { hash: string } };
      page.head.hash = 'fork';
      return Response.json(page);
    });
    await expect(s.open(vault)).rejects.toThrow('older than this browser has seen');
    expect(fake.replays).toHaveLength(0);
  });

  it('keeps the history it saw while the server is briefly unavailable, and forgets it on a wipe', async () => {
    const { s, vault, kept, store } = await changedAfterBackup();
    const server = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/replay') ? Response.json({ error: 'Try again' }, { status: 503 }) : server(input, init));
    await expect(s.open(vault)).rejects.toThrow('Try again');
    expect((kept.get('u1:' + vault) as { records: unknown[] }).records).toHaveLength(fake.records.get(vault)!.length + 1);
    kept.set('u2:' + vault, {});
    s.useKeyring({ seal: async (_p, b) => b, open: async (_p, b) => b }); // hosted: a wipe deletes
    vi.stubGlobal('fetch', async () => Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }));
    await expect(s.open(vault)).rejects.toThrow('removed from your account');
    expect([...kept.keys()]).toEqual(['u2:' + vault]);
    // Another tab, whose save starts later, saves nothing. The account's next link allows it again.
    await store.put('u1', vault, { records: [], keys: {}, recovery: {} });
    expect(kept.has('u1:' + vault)).toBe(false);
    vi.stubGlobal('fetch', fake.fetch);
    resetVaultSession(); // a reload
    await new VaultSession('u1', config, fake.bridge, location.origin, store).link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await store.put('u1', vault, { records: [], keys: {}, recovery: {} });
    expect(kept.has('u1:' + vault)).toBe(true);
  });

  it('tells someone the list of members does not hold yet that a manager must open the workspace', async () => {
    const { s, vault } = await readyVault();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/records') ? Response.json({ error: 'Not found' }, { status: 404 }) : fake.fetch(input, init));
    await expect(s.open(vault)).rejects.toThrow('does not open for you. If you should have access, ask a manager of the workspace to open it once.');
  });

  it('opens a workspace when the browser cannot save its history', async () => {
    const { vault } = await readyVault();
    const broken: Histories = { get: async () => { throw new Error('blocked'); }, put: async () => { throw new Error('blocked'); }, forget: async () => { throw new Error('blocked'); }, allow: async () => { throw new Error('blocked'); }, drop: async () => { throw new Error('blocked'); } };
    await new VaultSession('u1', config, fake.bridge, location.origin, broken).open(vault);
  });

  it('refuses files rolled back behind the device\'s floor and lists nothing', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feed.get(vault)!.pop(); // the server serves an older feed
    const refused = await s.loadTree().catch((e: unknown) => e);
    expect(refused).toBeInstanceOf(FeedRolledBack);
    expect((refused as FeedRolledBack).canAccept).toBe(true); // a manager may look for a restore
    expect(() => s.list('')).toThrow();
  });

  it('reads the record and reports its pin under the account\'s record lock, which another vault\'s tab waits for', async () => {
    const { s } = await readyVault();
    const inner = locks!, held: string[] = [];
    locks = { asked: [], request: (name: string, o: unknown, work: () => Promise<unknown>) => inner.request(name, o, async () => { held.push(name); try { return await work(); } finally { held.splice(held.indexOf(name), 1); } }) } as unknown as FakeLocks;
    localStorage.setItem('kydrive-vault-seen:u1', '{}');
    const during: string[][] = [];
    vi.spyOn(SeenRecord.prototype, 'reportPin').mockImplementation(async () => { during.push([...held]); });
    // Another tab, on another vault, is between reading the record and saving its pin.
    let release!: () => void;
    const other = locks.request('kydrive-vault-seen-lock:u1', {}, () => new Promise<void>(r => { release = r; }));
    const runs = fake.runs.length, sync = s.loadTree();
    await new Promise(r => setTimeout(r, 20));
    expect(fake.runs.length).toBe(runs);
    release(); await other; await sync;
    expect(fake.runs.length).toBe(runs + 1);
    expect(during).toHaveLength(1);
    expect(during[0]).toContain('kydrive-vault-seen-lock:u1');
    // A manager's restart is signed under it too.
    inner.asked.length = 0;
    await s.discardOffer();
    expect(inner.asked).toEqual(['kydrive-vault-seen-lock:u1']);
  });

  it('runs the device under this vault\'s Web Lock and passes it the device\'s configuration', async () => {
    const { s, vault } = await readyVault();
    expect(locks!.asked).toContain(`kydrive-vault-write:u1:${vault}`);
    await s.loadTree();
    const run = fake.runs.at(-1)!;
    expect(run.action).toBe('rollbackOpen');
    expect(run.input).toMatchObject({ Acknowledge: [], Config: { invite: { vault }, witness_key: config.witness_key, seen_witness_key: '' } });
    // One random device ID, kept for this browser.
    const device = (run.input.Config as { device: string }).device;
    expect(device).toBe(localStorage.getItem('kydrive-vault-device:u1'));
    await s.loadTree();
    expect((fake.runs.at(-1)!.input.Config as { device: string }).device).toBe(device);
  });

  it('stores a write\'s intent before it sends the write, sends it with the intent, and clears it once published', async () => {
    const { s, vault } = await readyVault();
    const intents = () => Object.keys(localStorage).filter(k => k.startsWith(`kydrive-vault-intent:u1:${vault}:`));
    let stored: string[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/\/items\//.test(String(input))) stored = intents();
      return fake.fetch(input, init);
    });
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
    expect(stored).toHaveLength(1);
    const id = stored[0].split(':').at(-1)!;
    expect(id).toMatch(/^[0-9a-f]{32}$/);
    const sent = fake.requests.find(r => /\/items\//.test(r.url))!;
    expect(JSON.parse(atob(sent.headers['kydrive-vault-intent']))).toMatchObject({ id });
    expect(fake.feed.get(vault)!.at(-1)).toMatchObject({ intent: id });
    expect(intents()).toEqual([]); // reconciled after the write: published
    expect(fake.cancels).toEqual([]);
    expect(s.list('').map(i => i.name)).toEqual(['one']);
  });

  it('crash before the intent is saved: nothing is sent', async () => {
    const { s, vault } = await readyVault();
    const setItem = Storage.prototype.setItem;
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, k: string, v: string) {
      if (k.startsWith('kydrive-vault-intent:')) throw new DOMException('quota', 'QuotaExceededError');
      setItem.call(this, k, v);
    });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault)).rejects.toThrow('quota');
    vi.restoreAllMocks();
    expect(fake.requests.some(r => /\/items\//.test(r.url))).toBe(false);
    expect(fake.feed.get(vault) ?? []).toEqual([]);
  });

  it('crash after the intent is saved, before the server has it: the next check cancels it, and forgets it once the workspace moved on', async () => {
    const { s, vault } = await readyVault();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/\/items\//.test(String(input))) throw new TypeError('network');
      return fake.fetch(input, init);
    });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault)).rejects.toThrow('network');
    vi.stubGlobal('fetch', fake.fetch);
    expect(fake.cancels).toHaveLength(1);
    expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-intent:'))).toEqual([]);
    expect((JSON.parse(localStorage.getItem(`kydrive-vault-refused:u1:${vault}`)!) as { intent_id: string }[]).map(a => a.intent_id)).toEqual(fake.cancels);
    // The same write again is a new intent, and goes through.
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
    expect(s.list('').map(i => i.name)).toEqual(['one']);
    expect(keysOf('kydrive-vault-refused:')).toEqual([]);
  });

  it('a reply lost after the server committed: the next check finds it and publishes it', async () => {
    const { s, vault } = await readyVault();
    fake.loseReply = true;
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
    expect(fake.cancels).toEqual([]);
    expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-intent:'))).toEqual([]);
    expect(s.list('').map(i => i.name)).toEqual(['one']);
  });

  it('crash after the write was published: a reload opens it with nothing left to reconcile', async () => {
    const { s, vault } = await readyVault();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
    const again = new VaultSession('u1', config, fake.bridge);
    await again.unlock(PASSPHRASE);
    await again.open(vault);
    await again.loadTree();
    expect(again.list('').map(i => i.name)).toEqual(['one']);
    expect(fake.cancels).toEqual([]);
  });

  it('holds further writes while an intent has no answer, and says so', async () => {
    const { s, vault } = await readyVault();
    fake.cancelAnswer = null;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/\/items\//.test(String(input))) throw new TypeError('network');
      return fake.fetch(input, init);
    });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault)).rejects.toThrow('not yet recorded');
    vi.stubGlobal('fetch', fake.fetch);
    expect(s.assurance().held).toBe(true);
    expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-intent:'))).toHaveLength(1);
    const sent = fake.requests.length;
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'two' }, vault)).rejects.toThrow('not yet recorded');
    expect(fake.requests.slice(sent).some(r => /\/items\//.test(r.url))).toBe(false);
    fake.cancelAnswer = 'cancelled';
    await s.loadTree();
    expect(s.assurance().held).toBe(false);
  });

  // A write KyDrive refused (a 409) is never dropped on the server's word, nor because another
  // statement took its place in the feed this browser verified: a restore could free that place
  // and serve the write to a fresh device. Every refused write is cancelled and its evidence
  // kept (pkg/vaultclient/vaulttest evidence/refused-write-replayed-after-a-rewind).
  const theirs = async (vault: string) => {
    const list = fake.feed.get(vault) ?? [];
    fake.feed.set(vault, [...list, { seq: list.length + 1, op: { vault, file: crypto.randomUUID(), action: 'create', kind: 'folder', name: seal('theirs') } }]);
    await fake.fetch(`/api/vault-witness/feed-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: list.length + 2 } }]) });
  };
  const keysOf = (prefix: string) => Object.keys(localStorage).filter(k => k.startsWith(prefix));

  it('a 409 behind another member\'s change: the refused write can stand nowhere any more, and nothing is noted', async () => {
    const { s, vault } = await readyVault();
    let conflicts = 1;
    const refused: string[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      // Another member's statement lands first and takes this one's place: a stale head.
      if (/\/items\//.test(String(input)) && init?.method === 'POST' && conflicts-- > 0) {
        refused.push((JSON.parse(atob(new Headers(init.headers).get('kydrive-vault-intent')!)) as { id: string }).id);
        await theirs(vault);
        return new Response(JSON.stringify({ error: 'Vault state changed' }), { status: 409 });
      }
      return fake.fetch(input, init);
    });
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'mine' }, vault);
    expect(refused).toHaveLength(1);
    expect([fake.cancels, keysOf('kydrive-vault-cancelled:'), keysOf('kydrive-vault-refused:'), keysOf('kydrive-vault-intent:')]).toEqual([[], [], [], []]);
    expect(s.list('').map(i => i.name).filter(n => n === 'mine')).toEqual(['mine']);
    // It is sent again by itself seven times, each time a while later; the eighth refusal is told.
    const other = () => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'other' }, vault);
    const settled = async (work: Promise<void>) => { const all = work.then(() => 'saved', (e: Error) => e.message); await elapse(all, 500, 20_000); return all; };
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      conflicts = 8;
      expect(await settled(other())).toBe('Vault state changed');
      expect(refused).toHaveLength(9);
      expect(s.list('').map(i => i.name)).not.toContain('other');
      conflicts = 7;
      expect(await settled(other())).toBe('saved');
    } finally { vi.useRealTimers(); }
    expect(refused).toHaveLength(16);
    expect(new Set(refused).size).toBe(16); // each was signed anew
    expect(s.list('').map(i => i.name).filter(n => n === 'other')).toEqual(['other']);
  });

  it('a server that answers 409 but committed the write: the write is published as committed, not cancelled', async () => {
    const { s, vault } = await readyVault();
    let lie = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const r = await fake.fetch(input, init);
      if (/\/items\//.test(String(input)) && init?.method === 'POST' && lie) { lie = false; return new Response(JSON.stringify({ error: 'Vault state changed' }), { status: 409 }); }
      return r;
    });
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault).catch(() => {});
    expect(fake.cancels).toEqual([]);
    expect(keysOf('kydrive-vault-intent:')).toEqual([]);
    expect(s.list('').map(i => i.name)).toContain('one');
  });

  it('without identity_origin no vault opens, even at an equal feed pin, and nothing is run or sent', async () => {
    const { s, vault } = await readyVault();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
    const pin = localStorage.getItem(`kydrive-vault-feed:u1:${vault}`);
    expect(pin).not.toBeNull();
    const { identity_origin: _, ...unconfigured } = config;
    const again = new VaultSession('u1', unconfigured, fake.bridge);
    await again.unlock(PASSPHRASE);
    const runs = fake.runs.length, sent = fake.requests.length;
    const err = await again.open(vault).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toBe(NO_RECORD_CONFIG);
    // The served feed equals the pin; the vault still stays closed.
    await expect(again.loadTree()).rejects.toThrow();
    expect(fake.runs.length).toBe(runs);
    expect(fake.requests.length).toBe(sent);
    expect(localStorage.getItem(`kydrive-vault-feed:u1:${vault}`)).toBe(pin);
    // A session already open when the configuration lacks it refuses its next check too.
    const open = new VaultSession('u1', config, fake.bridge);
    await open.unlock(PASSPHRASE);
    await open.open(vault);
    (open as unknown as { config: typeof config }).config = unconfigured;
    await expect(open.loadTree()).rejects.toThrow(NO_RECORD_CONFIG);
    expect(fake.runs.length).toBe(runs);
  });

  it('against a sign-on server without the cancellation reserve no vault opens, nothing is shown and nothing stored is lost', async () => {
    const { s, vault } = await readyVault();
    const id = Date.now().toString(16).padStart(12, '0') + 'c'.repeat(20);
    const kept = { [`kydrive-vault-intent:u1:${vault}:${id}`]: JSON.stringify({ intent_id: id, vault }) };
    for (const [k, v] of Object.entries(kept)) localStorage.setItem(k, v);
    // As the device (vaulttest full/without-the-reserve-no-device-opens): refused at the record read.
    fake.outcomes.push({ code: 'reserve_missing' });
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toBe(NO_RESERVE_CONFIG);
    expect(NO_RESERVE_CONFIG).toContain('Tell your administrator');
    expect(() => s.list('')).toThrow();
    expect(fake.requests.some(r => /\/items\/|\/intents\//.test(r.url))).toBe(false);
    for (const [k, v] of Object.entries(kept)) expect(localStorage.getItem(k)).toBe(v);
  });

  it('past the cancellation cap: read-only with the recovery step, and the intent, list and evidence are kept', async () => {
    const { s, vault } = await readyVault();
    const shown = { log: `feed-${vault}`, sequence: 1, hash: 'f1' };
    // As the device past MaxCancelled (vaulttest cancelled/past-the-cap-keeps-the-vault-held):
    // the intent stays and nothing is discarded.
    const id = Date.now().toString(16).padStart(12, '0') + 'a'.repeat(20);
    const kept = { [`kydrive-vault-intent:u1:${vault}:${id}`]: JSON.stringify({ intent_id: id, vault }), [`kydrive-vault-cancelled:u1:${vault}`]: JSON.stringify(['earlier']), [`kydrive-vault-cancelled-recorded:u1:${vault}`]: '4096' };
    for (const [k, v] of Object.entries(kept)) localStorage.setItem(k, v);
    fake.outcomes.push({ code: 'too_many_cancelled', shown, held: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ held: true, warning: TOO_MANY });
    expect(TOO_MANY).toContain('a manager must move its files to a new workspace');
    expect(TOO_MANY).toContain('works only once per account');
    expect(VAULT_HELD).toContain('only once per account');
    fake.outcomes.push({ code: 'too_many_cancelled', shown, held: true });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'two' }, vault)).rejects.toThrow(TOO_MANY);
    expect(fake.requests.some(r => /\/items\//.test(r.url))).toBe(false);
    for (const [k, v] of Object.entries(kept)) expect(localStorage.getItem(k)).toBe(v);
  });

  it('a full device record (409 seen_heads_full): read-only while the record holds the head, closed when it does not, and every write refused with nothing lost', async () => {
    const { s, vault } = await readyVault();
    const shown = { log: `feed-${vault}`, sequence: 1, hash: 'f1' };
    const id = Date.now().toString(16).padStart(12, '0') + 'b'.repeat(20);
    // The device stored the intent and the cancelled list before the append was refused.
    const kept = { [`kydrive-vault-intent:u1:${vault}:${id}`]: JSON.stringify({ intent_id: id, vault }), [`kydrive-vault-cancelled:u1:${vault}`]: JSON.stringify([id]), [`kydrive-vault-cancelled-recorded:u1:${vault}`]: '1' };
    for (const [k, v] of Object.entries(kept)) localStorage.setItem(k, v);
    fake.outcomes.push({ code: 'record_full', shown, held: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ held: true, warning: recordFull('account', true) });
    expect(recordFull('account', true)).toBe('This account\'s device record is full. This workspace is read-only and changes are paused until there is room; nothing is lost. Remove devices you no longer use, or ask your administrator.');
    expect(s.list('')).toEqual([]); // read-only: the files list
    const runs = fake.runs.length;
    fake.outcomes.push({ code: 'record_full', shown, held: true });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'two' }, vault)).rejects.toThrow(recordFull('account', true));
    expect(fake.runs.length).toBe(runs + 1); // the write ran the device first, which read the record again
    expect(fake.requests.some(r => /\/items\//.test(r.url))).toBe(false);
    // The record does not hold the head this feed needs: nothing is shown.
    fake.outcomes.push({ code: 'record_full' });
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toBe(recordFull('account', false));
    expect(() => s.list('')).toThrow();
    for (const [k, v] of Object.entries(kept)) expect(localStorage.getItem(k)).toBe(v);
    // Once there is room the next open records what was held and writes go again.
    fake.outcomes.push({ code: 'ok', shown });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ held: false, warning: '' });
    expect(recordFull('org', false)).toContain('Your organisation\'s device records are full.');
  });

  it('a record refusal offers a re-check, which drops only the record pin under the record lock', async () => {
    const { s, vault } = await readyVault();
    fake.outcomes.push({ code: 'seen_refused' });
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(SeenRefused);
    expect((err as Error).message).toBe('Can\'t check this workspace against your other devices. Tell your administrator.');
    localStorage.setItem('kydrive-vault-seen:u1', '{"log":0}');
    localStorage.setItem('kydrive-vault-seen-generation:u1', '4');
    const floor = localStorage.getItem(`kydrive-vault-feed:u1:${vault}`);
    locks!.asked.length = 0;
    await s.recheck(vault);
    expect(locks!.asked).toEqual(['kydrive-vault-seen-lock:u1']);
    expect(fake.runs.at(-1)).toMatchObject({ action: 'rollbackRecheck', input: { Config: { invite: { vault } } } });
    expect(localStorage.getItem('kydrive-vault-seen:u1')).toBeNull();
    expect(localStorage.getItem('kydrive-vault-seen-generation:u1')).toBe('4');
    expect(localStorage.getItem(`kydrive-vault-feed:u1:${vault}`)).toBe(floor);
    // A refusal while creating a workspace is a refusal too.
    fake.usageCode = 'seen_refused';
    await expect(s.createWorkspaceVault('w5')).rejects.toBeInstanceOf(SeenRefused);
    fake.usageCode = null;
  });

  it('the account cap: held read-only with a message that a new workspace will not help', async () => {
    const { s, vault } = await readyVault();
    fake.outcomes.push({ code: 'account_too_many_cancelled', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ held: true, warning: ACCOUNT_TOO_MANY });
    expect(ACCOUNT_TOO_MANY).toContain('Moving its files to a new workspace won\'t help');
  });

  it('the account cap offers the owner the record reset: signed under the record lock, handed to KyIdentity\'s page in the fragment', async () => {
    const { s, vault } = await readyVault();
    fake.outcomes.push({ code: 'account_too_many_cancelled', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ accountCap: true });
    fake.outcomes.push({ code: 'too_many_cancelled', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ accountCap: false });
    localStorage.setItem('kydrive-vault-seen-generation:u1', '6');
    const op = vi.spyOn(SeenRecord.prototype, 'resetOp').mockResolvedValue({ new_key: 'A+/B', signature: 'C/+D' });
    const before = fake.requests.length;
    expect(await s.recordResetURL()).toBe('https://id.example/seen-heads-reset#key=A-_B&sig=C_-D');
    expect(op).toHaveBeenCalledWith(6);
    expect(fake.requests.length).toBe(before);
    op.mockRestore();
  });

  it('keeps reduced assurance until the user opens: through a later check, a stop right after the floor\'s save, and a re-open', async () => {
    const { s, vault } = await readyVault();
    const floor = `kydrive-vault-feed:u1:${vault}`, mark = `kydrive-vault-reduced:u1:${vault}`;
    expect(localStorage.getItem(mark)).toBeNull(); // the creator's first open, with a continuous record
    fake.reduceUnfloored = true;
    localStorage.removeItem(floor);
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: true });
    expect(localStorage.getItem(floor)).not.toBeNull();
    // The device has its floor now and no longer reports reduced assurance; the prompt stays.
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: true });
    await s.open(vault); await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: true });
    s.confirmReduced();
    expect(s.assurance()).toMatchObject({ reduced: false });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: false });
    // A check that stopped right after the device saved its floor still asks next time.
    localStorage.removeItem(floor);
    fake.crashAfterFloor = true;
    await expect(s.loadTree()).rejects.toThrow('the page stopped');
    expect(localStorage.getItem(floor)).not.toBeNull();
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: true });
    s.confirmReduced();
    // A first open with a continuous record (§7.6 case 4) asks nothing, and leaves no mark.
    fake.reduceUnfloored = false;
    localStorage.removeItem(floor);
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: false });
    expect(localStorage.getItem(mark)).toBeNull();
  });

  it('a vault another device held: read-only at the held point, and refused past it', async () => {
    const { s, vault } = await readyVault();
    const shown = { log: `feed-${vault}`, sequence: 1, hash: 'f1' };
    fake.outcomes.push({ code: 'vault_held', shown, held: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ held: true, warning: VAULT_HELD });
    fake.outcomes.push({ code: 'vault_held', shown, held: true });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'two' }, vault)).rejects.toThrow(VAULT_HELD);
    fake.outcomes.push({ code: 'past_hold' });
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toContain('its files have changed since then');
  });

  it('refuses to create a 257th encrypted workspace before anything is created, and one past the limit never opens', async () => {
    const { s } = await readyVault();
    expect(s.limits()).toMatchObject({ max_vaults: 256, slot_buckets: [16, 64, 256], evidence_buckets: [64, 256, 1024, 4096, 5632] });
    fake.recordedVaults = 256;
    const posts = fake.requests.filter(r => r.method === 'POST').length;
    const err = await s.createWorkspaceVault('w2').catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toBe('This account has reached its limit of 256 encrypted workspaces.');
    expect(fake.requests.filter(r => r.method === 'POST').length).toBe(posts); // no vault record was posted
    expect(fake.runs.at(-1)).toMatchObject({ action: 'rollbackUsage' });
    fake.recordedVaults = 255;
    const made = await s.createWorkspaceVault('w3');
    expect(made).toBeTruthy();
    // A record that can't be read creates nothing either.
    fake.usageCode = 'unrecorded';
    await expect(s.createWorkspaceVault('w4')).rejects.toThrow('Can\'t record this workspace for your other devices right now');
    fake.usageCode = null;
    // Two tabs racing past the check: the device refuses to open the vault past the limit.
    await s.open(made);
    fake.outcomes.push({ code: 'too_many_vaults' });
    await expect(s.loadTree()).rejects.toThrow(tooManyVaults(256));
  });

  it('a damaged cancelled list: closed, the recovery step named, and the list left as it is', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem(`kydrive-vault-cancelled:u1:${vault}`, '{"vault":');
    fake.outcomes.push({ code: 'cancelled_damaged' });
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toBe(CANCELLED_DAMAGED);
    expect(CANCELLED_DAMAGED).toContain('Open it on another of your devices, or ask a manager to move its files to a new workspace');
    expect(() => s.list('')).toThrow();
    expect(localStorage.getItem(`kydrive-vault-cancelled:u1:${vault}`)).toBe('{"vault":');
  });

  it('refuses a vault whose stored intent is damaged', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem(`kydrive-vault-intent:u1:${vault}:${'0'.repeat(32)}`, '{"intent_id":');
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toContain('A change this device stored for this workspace is damaged');
    expect(() => s.list('')).toThrow();
  });

  // The one place left to a server that says cancelled and keeps the change: the head it was made for.
  it.each([['with its name', 'one', 'A change you were told wasn\'t saved is there after all: one'], ['without a name when the workspace does not list it', '', 'A change you were told wasn\'t saved is there after all.']])('shows a change that the server saved after it had called it cancelled, and says so once, %s', async (_how, name, said) => {
    const { s, vault } = await readyVault(), id = crypto.randomUUID();
    const send = () => s.change({ Action: 'create', Kind: 'folder', Item: id, Parent: '', Name: 'one' }, vault);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/\/items\//.test(String(input))) throw new TypeError('network');
      return fake.fetch(input, init);
    });
    await expect(send()).rejects.toThrow('network');
    vi.stubGlobal('fetch', fake.fetch);
    expect(s.takeLate()).toBe('');
    const list = fake.feed.get(vault) ?? [];
    fake.feed.set(vault, [...list, { seq: list.length + 1, op: { vault, file: name ? id : crypto.randomUUID(), action: 'create', kind: 'folder', name: seal('one') }, intent: fake.cancels[0] }]);
    await fake.fetch(`/api/vault-witness/feed-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: list.length + 2 } }]) });
    await s.loadTree();
    expect(s.list('').map(i => i.name)).toEqual(['one']);
    expect([s.takeLate(), s.takeLate()]).toEqual([said, '']);
    await s.loadTree();
    expect(s.takeLate()).toBe('');
  });

  // The run that saw it has saved that it is over, so no later one names it again.
  it.each(['moves', 'fails'])('says so also if the last look at the head %s once', async how => {
    const { s, vault } = await readyVault(), id = crypto.randomUUID();
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/\/items\//.test(String(input))) throw new TypeError('network');
      return fake.fetch(input, init);
    });
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: id, Parent: '', Name: 'one' }, vault)).rejects.toThrow('network');
    const add = async (file: string, intent?: string) => {
      const list = fake.feed.get(vault) ?? [];
      fake.feed.set(vault, [...list, { seq: list.length + 1, op: { vault, file, action: 'create', kind: 'folder', name: seal('one') }, intent: intent ?? crypto.randomUUID() }]);
      await fake.fetch(`/api/vault-witness/feed-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: list.length + 2 } }]) });
    };
    await add(id, fake.cancels[0]);
    const was = fake.bridge.wait;
    let ran = false, hit = 0;
    fake.bridge.wait = async <T,>(action: string, input: unknown, t: Transport): Promise<T> => { const r = await was<T>(action, input, t); ran = true; return r; };
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (ran && !hit && String(input).includes('/vault-witness/feed-')) {
        hit++;
        if (how === 'fails') return Response.json({ error: 'unavailable' }, { status: 503 });
        await add(crypto.randomUUID());
      }
      return fake.fetch(input, init);
    });
    try {
      if (how === 'fails') {
        await expect(s.loadTree()).rejects.toThrow();
        expect(s.takeLate()).toBe('');
      }
      await s.loadTree();
    } finally { fake.bridge.wait = was; }
    expect(hit).toBe(1);
    expect([s.takeLate(), s.takeLate()]).toEqual(['A change you were told wasn\'t saved is there after all: one', '']);
  });

  // Tried again, the person is told that it is saved: nothing else is said, and nothing is sent twice.
  for (const what of ['folder', 'file']) it(`finds a ${what} that came late by its next try, and sends nothing more`, async () => {
    const { s, vault } = await readyVault(), id = crypto.randomUUID(), step = what === 'folder' ? /\/items\// : /\/complete$/, kept: Kept = {};
    let late: (() => Promise<Response>) | undefined, sent = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method !== 'POST' || !step.test(String(input))) return fake.fetch(input, init);
      sent++;
      if (late) return fake.fetch(input, init);
      late = () => fake.fetch(input, init);
      if (what === 'folder') return Response.json({ error: 'Vault state changed' }, { status: 409 });
      throw new TypeError('network');
    });
    // It lands between the check that called it cancelled and the next one.
    const open = s.loadTree.bind(s), was = fake.bridge.wait;
    let runs = 0;
    fake.bridge.wait = async <T,>(action: string, input: unknown, t: Transport): Promise<T> => {
      if (late && ++runs === 2) await late();
      return was<T>(action, input, t);
    };
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const done = what === 'folder' ? s.change({ Action: 'create', Kind: 'folder', Item: id, Parent: '', Name: 'x' }, vault) : s.upload(vault, '', new File(['private'], 'x'), 'x', () => {}, undefined, () => {}, work => work(), kept);
      done.catch(() => {});
      await elapse(done);
      await done;
    } finally { vi.useRealTimers(); fake.bridge.wait = was; }
    await open();
    expect([s.list('').map(i => i.name), sent, s.takeLate()]).toEqual([['x'], 1, '']);
  });

  // The server can save what it refused while the page waits: after the check that did not find it, or
  // even after the next one, when only its session says so by being gone.
  for (const replace of [false, true]) for (const when of ['before', 'after'] as const)
    it(`takes ${replace ? 'a new version' : 'a new file'} that landed ${when} the next look at the feed for saved, and says nothing else`, async () => {
      const { s, vault } = await readyVault(), why: string[] = [];
      if (replace) await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
      const item = replace ? s.list('')[0] : undefined, call = vi.spyOn(fake.bridge, 'call');
      let late: (() => Promise<Response>) | undefined, completions = 0;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (init?.method === 'POST' && url.endsWith('/complete') && !completions++) { late = () => fake.fetch(input, init); throw new TypeError('network'); }
        // It lands just before the session is asked for: the feed was read by then.
        if (when === 'after' && late && init?.method === 'GET' && /\/vault-uploads\//.test(url)) { const land = late; late = undefined; await land(); }
        return fake.fetch(input, init);
      });
      vi.useFakeTimers({ toFake: ['setTimeout'] });
      try {
        const done = s.upload(vault, '', new File(['two!'], 'a.txt'), 'a.txt', () => {}, item, (on, reason) => { if (on && reason) why.push(reason); });
        done.catch(() => {});
        await vi.waitFor(() => expect(why).toHaveLength(1));
        if (when === 'before') { await late!(); late = undefined; }
        await elapse(done);
        await done;
      } finally { vi.useRealTimers(); }
      expect([call.mock.calls.filter(([action]) => action === 'sealBegin').length, completions]).toEqual([1, 1]);
      expect(s.list('').map(i => [i.name, fake.versions.get(i.id)!.manifest.number])).toEqual([['a.txt', replace ? 2 : 1]]);
      expect([why, s.takeLate()]).toEqual([[AGAIN], '']);
    });

  // Only the call that sent a change says that it is saved. Another change of the same item, asked for
  // meanwhile, does not speak for it, and an item deleted for good still has its name.
  for (const [action, next] of [['trash', 'move'], ['purge', '']] as const)
    it(`names an item whose refused ${action} was saved after all${next && ', also when it is renamed next'}`, async () => {
      const { s, vault } = await readyVault(), id = crypto.randomUUID();
      await s.change({ Action: 'create', Kind: 'folder', Item: id, Parent: '', Name: 'plans' }, vault);
      if (action === 'purge') await s.change({ Action: 'trash', Kind: 'folder', Item: id }, vault);
      let late: (() => Promise<Response>) | undefined;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (late || !/\/items\//.test(String(input))) return fake.fetch(input, init);
        late = () => fake.fetch(input, init);
        throw new TypeError('network');
      });
      await expect(s.change({ Action: action, Kind: 'folder', Item: id }, vault)).rejects.toThrow('network');
      expect(s.takeLate()).toBe('');
      await late!();
      if (next) await s.change({ Action: next, Kind: 'folder', Item: id, Parent: '', Name: 'other' }, vault); else await s.loadTree();
      expect([s.takeLate(), s.takeLate()]).toEqual([`A change you were told wasn't saved is there after all: ${next ? 'other' : 'plans'}`, '']);
    });

  it('opens nothing without Web Locks: even a read saves floors another tab could lower', async () => {
    const { s, vault } = await readyVault();
    locks = undefined;
    const runs = fake.runs.length;
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(VaultRefused);
    expect((err as Error).message).toContain('encrypted files don\'t open here');
    expect(fake.runs.length).toBe(runs); // the device never ran
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault)).rejects.toThrow('don\'t open here');
    expect(fake.requests.some(r => /\/items\//.test(r.url))).toBe(false);
  });

  // Another tab of this browser shares the storage and the lock: its open waits for a write in
  // flight, at every step, and then sees the write reconciled. (Another device has its own
  // storage; the conformance suite covers it through pkg/vaultclient/vaulttest.)
  for (const step of ['before the send', 'after the commit', 'after the reconcile'] as const) {
    it(`another tab opening ${step} waits for the write and sees it reconciled`, async () => {
      const { s, vault } = await readyVault();
      const other = new VaultSession('u1', config, fake.bridge);
      await other.unlock(PASSPHRASE);
      await other.open(vault);
      let release!: () => void, reached!: () => void;
      const gate = new Promise<void>(r => { release = r; }), at = new Promise<void>(r => { reached = r; });
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input), item = /\/items\//.test(url);
        if (item && step === 'before the send') { reached(); await gate; }
        const r = await fake.fetch(input, init);
        if (item && step === 'after the commit') { reached(); await gate; }
        if (!item && step === 'after the reconcile' && /\/feed\?/.test(url) && fake.feed.get(vault)?.length) { reached(); await gate; }
        return r;
      });
      const writing = s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'one' }, vault);
      await at;
      const runs = fake.runs.length;
      const opening = other.loadTree();
      await new Promise(r => setTimeout(r, 20));
      expect(fake.runs.length).toBe(runs); // the other tab waits for the lock
      release();
      await writing;
      await opening;
      expect(other.list('').map(i => i.name)).toEqual(['one']);
      expect(Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-intent:'))).toEqual([]);
      expect(fake.cancels).toEqual([]);
    });
  }

  it('opens the membership history under the vault\'s Web Lock, so a check in flight never saves an older floor after it', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!, first = recs.length, last = recs[recs.length - 1];
    const pin = () => JSON.parse(localStorage.getItem(`kydrive-vault-head:u1:${vault}`)!).sequence;
    let release!: () => void, reached!: () => void;
    const gate = new Promise<void>(r => { release = r; }), at = new Promise<void>(r => { reached = r; });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (/\/feed\?/.test(String(input))) { reached(); await gate; }
      return fake.fetch(input, init);
    });
    const checking = s.loadTree(); // this tab's check, holding the lock
    await at;
    // Another manager's membership change, which the other tab opens.
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await fake.fetch(`/api/vault-witness/log-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: recs.length } }]) });
    const other = new VaultSession('u1', config, fake.bridge);
    await other.unlock(PASSPHRASE);
    const reads = fake.requests.filter(r => r.url.includes('/records')).length;
    const opening = other.open(vault);
    await new Promise(r => setTimeout(r, 20));
    expect(fake.requests.filter(r => r.url.includes('/records')).length).toBe(reads); // waits for the lock
    release();
    vi.stubGlobal('fetch', fake.fetch);
    await checking.catch(() => {});
    await opening;
    expect(pin()).toBe(first + 1);
  });

  it('asks before opening past a restart that covers what this device saw, and acknowledges only that restart', async () => {
    const { s, vault } = await readyVault();
    const restart = { from: { log: `feed-${vault}`, sequence: 3 }, lost: { log: `feed-${vault}`, sequence: 5 }, epoch: 1, signer: 'u2', notice: 'r1' };
    fake.outcomes.push({ code: 'ack_required', ack: 'h1', acknowledge: restart });
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).toBeInstanceOf(AckRequired);
    expect((err as AckRequired).ack).toBe('h1');
    expect((err as Error).message).toBe('u2 accepted the loss of changes made to this workspace, sequences 4 to 5 (restored from a backup).');
    expect(() => s.list('')).toThrow();
    // The server serves another restart after the prompt: the device asks again for it.
    fake.outcomes.push({ code: 'ack_required', ack: 'h2', acknowledge: { ...restart, lost: { log: `feed-${vault}`, sequence: 9 } } });
    const again = await s.acknowledge('h1').catch((e: unknown) => e);
    expect(fake.runs.at(-1)!.input.Acknowledge).toEqual(['h1']);
    expect(again).toBeInstanceOf(AckRequired);
    expect((again as AckRequired).ack).toBe('h2');
    expect((again as Error).message).toContain('sequences 4 to 9');
    await s.acknowledge('h2');
    expect(fake.runs.at(-1)!.input.Acknowledge).toEqual(['h1', 'h2']); // both choices, this open only
    await s.loadTree();
    expect(fake.runs.at(-1)!.input.Acknowledge).toEqual([]);
  });

  it('opens a manager\'s own restart without asking only when the device names that same restart', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feed.get(vault)!.pop();
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    const offer = await s.discardOffer();
    await s.acceptRestart(offer);
    expect(fake.runs.at(-1)).toMatchObject({ action: 'rollbackOpen', input: { Acknowledge: ['restart-1'] } });
    expect(s.list('')).toEqual([]);
    // A restart other than the one posted asks.
    const other = await s.discardOffer();
    fake.swapRestart = r => ({ ...r, signer: 'someone-else' }); // the server keeps another restart than the one posted
    await expect(s.acceptRestart(other)).rejects.toBeInstanceOf(AckRequired);
  });

  it('names a discard as no restore announced, with or without the protocol\'s no-notice value', async () => {
    const { s, vault } = await readyVault();
    const restart = { from: { log: `feed-${vault}`, sequence: 3 }, lost: { log: `feed-${vault}`, sequence: 5 }, epoch: 1, signer: 'u2' };
    for (const notice of [undefined, '0'.repeat(64)]) {
      fake.outcomes.push({ code: 'ack_required', ack: 'h', acknowledge: { ...restart, notice } });
      await expect(s.loadTree()).rejects.toThrow('(no restore was announced)');
    }
    fake.outcomes.push({ code: 'ack_required', ack: 'h', acknowledge: { ...restart, notice: 'ab'.repeat(32) } });
    await expect(s.loadTree()).rejects.toThrow('(restored from a backup)');
  });

  it('shows what the device answered with the files: not recorded, held, reduced, too many cancelled', async () => {
    const { s, vault } = await readyVault();
    const shown = { log: `feed-${vault}`, sequence: 1, hash: 'f1' };
    fake.outcomes.push({ code: 'ok', shown, not_recorded: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ notRecorded: true, held: false, reduced: false });
    fake.outcomes.push({ code: 'ok', shown, reduced: true });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ notRecorded: false, reduced: true });
    fake.outcomes.push({ code: 'too_many_cancelled', shown });
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ held: true, warning: expect.stringContaining('too many cancelled changes') });
    fake.outcomes.push({ code: 'unrecorded' });
    await expect(s.loadTree()).rejects.toThrow('Can\'t record this workspace for your other devices right now');
    fake.outcomes.push({ code: 'something_new' });
    await expect(s.loadTree()).rejects.toThrow('could not be checked');
  });

  it('holds a vault whose sign-in ended (sign_in_again) and asks for a new sign-in instead of refusing it', async () => {
    const { s, vault } = await readyVault({ ...config, identity_origin: 'https://id.example' });
    const ended = vi.spyOn(SeenRecord.prototype, 'heads').mockImplementation(async function (this: SeenRecord) {
      this.signInAgain = true;
      return JSON.stringify({ available: false });
    });
    try {
      fake.readSeen = true;
      fake.outcomes.push({ code: 'ok', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, not_recorded: true });
      await s.loadTree();
      expect(s.assurance()).toMatchObject({ held: true, signIn: true });
      // Writes wait for the new sign-in.
      await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'held' }, vault)).rejects.toThrow('Sign in again');
      // A vault that can't open without the record is held for a sign-in, not refused.
      fake.outcomes.push({ code: 'unrecorded' });
      const closed = await s.loadTree().catch((e: unknown) => e);
      expect(closed).toBeInstanceOf(SignInAgain);
      expect(closed).not.toBeInstanceOf(VaultRefused);
      // Other refusals keep their own meaning.
      fake.outcomes.push({ code: 'forked' }, { code: 'forked' }); // asked again in order before it is believed
      await expect(s.loadTree()).rejects.toBeInstanceOf(VaultRefused);
    } finally { ended.mockRestore(); }
  });

  it('reads the record afresh on every check while a vault is held for a new sign-in, carrying nothing over', async () => {
    const { s, vault } = await readyVault({ ...config, identity_origin: 'https://id.example' });
    const readers = new Set<SeenRecord>();
    let ended = true;
    const heads = vi.spyOn(SeenRecord.prototype, 'heads').mockImplementation(async function (this: SeenRecord) {
      readers.add(this);
      if (ended) { this.signInAgain = true; return JSON.stringify({ available: false }); }
      return JSON.stringify({ available: true, logs: [] });
    });
    try {
      fake.readSeen = true;
      const shown = { log: `feed-${vault}`, sequence: 1, hash: 'f1' };
      fake.outcomes.push({ code: 'ok', shown, not_recorded: true });
      await s.loadTree();
      expect(s.assurance()).toMatchObject({ held: true, signIn: true, notRecorded: true });
      // Held read-only: the next check asks the record again and stays held; a write is refused.
      fake.outcomes.push({ code: 'ok', shown, not_recorded: true });
      await s.loadTree();
      expect(s.assurance()).toMatchObject({ held: true, signIn: true });
      await expect(s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'held' }, vault)).rejects.toThrow('Sign in again');
      // Once the record reads again, nothing of the ended sign-in is carried into the check.
      ended = false;
      fake.outcomes.push({ code: 'ok', shown });
      await s.loadTree();
      expect(s.assurance()).toMatchObject({ held: false, signIn: false, notRecorded: false });
      // Every read came from a reader of its own check: no check reused an earlier one's record.
      expect(heads.mock.calls.length).toBeGreaterThanOrEqual(3);
      expect(readers.size).toBe(heads.mock.calls.length);
    } finally { heads.mockRestore(); }
  });

  it('offers the restored copy only with a notice the device accepts, and posts the restart it signed', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feed.get(vault)!.pop();
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    expect(await s.restoreOffer()).toBeNull(); // no notice: "No restore was announced"
    const notice = { restore_id: 'r1', from: { log: `feed-${vault}`, sequence: 1 }, lost: { log: `feed-${vault}`, sequence: 2 }, epoch: 1, checkpoint: { head: { log: `feed-${vault}`, sequence: 1, hash: 'h' }, issued_ms: 1, signature: 'c2ln' }, expires_ms: 2 };
    fake.notices = [notice, { ...notice, restore_id: 'refused' }]; // newest last: tried first
    const offer = (await s.restoreOffer())!;
    expect(offer.notice?.restore_id).toBe('r1');
    expect(offer.restart).toMatchObject({ epoch: 1, notice: 'r1' });
    expect(fake.runs.filter(r => r.action === 'rollbackRestore')).toHaveLength(2);
    await s.acceptRestart(offer);
    expect(fake.restarts.at(-1)).toMatchObject({ restart: offer.restart, feed_checkpoint: offer.checkpoint });
    expect(fake.runs.at(-1)).toMatchObject({ action: 'rollbackOpen', input: { Acknowledge: ['restart-1'] } });
  });

  it('gives a manager a discard restart without a notice, and nobody else', async () => {
    const { s, vault } = await readyVault();
    fake.feed.get(vault)?.pop();
    const offer = await s.discardOffer();
    expect(offer.notice).toBeNull();
    expect(offer.restart).not.toHaveProperty('notice');
    const recs = fake.records.get(vault)!;
    recs[recs.length - 1].state.members = recs[recs.length - 1].state.members.map(m => ({ ...m, role: 'editor' }));
    await s.open(vault);
    await expect(s.discardOffer()).rejects.toThrow('can\'t discard newer changes');
  });

  it('replays an unchanged membership before accepting a restored copy, and says when it cannot', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feed.get(vault)!.pop();
    fake.restored.add(vault); // the restore reset
    await expect(s.loadTree()).rejects.toBeInstanceOf(FeedRolledBack);
    const offer = await s.discardOffer();
    fake.refuseReplay = true; // members changed after the backup
    await expect(s.acceptRestart(offer)).rejects.toThrow('members changed after the backup');
    expect(fake.restarts).toHaveLength(0);
    fake.refuseReplay = false;
    await s.acceptRestart(offer);
    expect(fake.replays.at(-1)).toMatchObject({ records: [], keys: [] });
    expect(fake.restarts).toHaveLength(1);
  });

  it('lifts the server\'s restore fence once the witness agrees with the restored files', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feedFenced.add(vault); // a restore that lost nothing the witness saw
    await s.loadTree();
    expect(fake.confirms).toEqual([expect.objectContaining({ head: expect.objectContaining({ log: 'feed-' + vault, sequence: 3 }) })]); // anchor, revision, create
    expect(fake.feedFenced.has(vault)).toBe(false);
    await s.loadTree();
    expect(fake.confirms).toHaveLength(1); // nothing to lift
  });

  it('finishes a lossless restore as a manager: replays the unchanged members, then confirms the files', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.restored.add(vault); fake.feedFenced.add(vault); // the restore reset, nothing lost
    await s.loadTree();
    expect(fake.replays).toEqual([expect.objectContaining({ records: [], keys: [] })]);
    expect(fake.confirms).toHaveLength(1);
    expect(fake.restored.has(vault) || fake.feedFenced.has(vault)).toBe(false);
    expect(s.restoreNotice()).toBe('');
    await s.upload(vault, '', new File(['two'], 'b.txt'), 'b.txt', () => {}); // writable again
  });

  it('leaves a restore as it is, and reports no pin, when it may only read', async () => {
    const { s: writer, vault } = await readyVault();
    await writer.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    localStorage.setItem('kydrive-vault-seen:u1', '{"log":0}');
    fake.restored.add(vault); fake.feedFenced.add(vault);
    const report = vi.spyOn(SeenRecord.prototype, 'reportPin').mockResolvedValue(undefined);
    try {
      const s = new VaultSession('u1', { ...config, read_only: true }, fake.bridge);
      await s.open(vault);
      fake.requests.length = 0;
      await s.loadTree();
      expect(await (await s.download(vault, s.list('')[0])).text()).toBe('one');
      expect(fake.runs.at(-1)!.input.Config).toMatchObject({ read_only: true });
      expect(fake.runs[0].input.Config).not.toHaveProperty('read_only'); // the ordinary page's
      expect([fake.replays, fake.confirms]).toEqual([[], []]);
      expect(fake.requests.filter(r => r.method !== 'GET')).toEqual([]);
      expect(report.mock.calls.length).toBe(0);
    } finally { report.mockRestore(); }
  });

  it('refuses to finish a restore whose member replay is only staged', async () => {
    const { s, vault } = await readyVault();
    fake.restored.add(vault); fake.feedFenced.add(vault);
    fake.replayStaged = true;
    await expect(s.loadTree()).rejects.toThrow('members changed after the backup');
    expect(fake.confirms).toHaveLength(0);
  });

  it('tells a non-manager that a manager must finish the restore, and changes nothing', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!;
    recs[recs.length - 1].state.members = recs[recs.length - 1].state.members.map(m => ({ ...m, role: 'editor' }));
    await s.open(vault);
    fake.restored.add(vault); fake.feedFenced.add(vault);
    await s.loadTree();
    expect(s.restoreNotice()).toContain('until a manager of the workspace opens it');
    expect(fake.replays).toHaveLength(0);
    expect(fake.confirms).toHaveLength(0);
    expect(s.list('')).toEqual([]); // still readable
    expect(s.unconfirmed()).toBe(''); // no list to confirm by hand
    // It says so at once to whoever writes, and sends nothing: trying again would not help.
    const before = fake.requests.length, id = crypto.randomUUID();
    await expect(s.change({ Action: 'create', Kind: 'folder', Item: id, Parent: '', Name: 'x' }, vault)).rejects.toThrow('It is read-only until a manager');
    expect(fake.requests.slice(before).filter(r => r.method === 'POST' && r.url.includes('/items/'))).toEqual([]);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => init?.method === 'POST' && String(input).endsWith('/uploads') ? Response.json({ error: 'Vault restored' }, { status: 409 }) : fake.fetch(input, init));
    await expect(s.upload(vault, '', new File(['x'], 'x'), 'x', () => {})).rejects.toThrow('It is read-only until a manager');
  });

  it('says that the page has to be reloaded when KyDrive takes nothing from it any more', async () => {
    const { s } = await readyVault();
    fake.readSeen = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/api/vault-seen-heads') ? Response.json({ error: 'KyDrive was updated. Reload the page to go on.' }, { status: 400 }) : fake.fetch(input, init));
    await expect(s.loadTree()).rejects.toThrow('Reload the page to go on');
  });

  it('continues the history it has after a change that somebody else was first to', async () => {
    const { s, vault } = await readyVault();
    const make = (name: string) => s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: name }, vault);
    await make('zero'); await make('one');
    let refused = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => init?.method === 'POST' && /\/items\//.test(String(input)) && !refused++ ? Response.json({ error: 'Vault state changed' }, { status: 409 }) : fake.fetch(input, init));
    const before = fake.requests.length;
    await make('two');
    const feeds = fake.requests.slice(before).filter(r => /\/feed\?/.test(r.url));
    expect(refused).toBe(2);
    expect(feeds.length).toBeGreaterThan(0);
    expect(feeds.filter(r => r.url.endsWith('after=0'))).toEqual([]);
  });

  it('keeps a restored workspace closed for a non-manager on a hosted server', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    const recs = fake.records.get(vault)!, state = recs[recs.length - 1].state, before = state.members;
    state.members = before.map(m => ({ ...m, role: 'editor' }));
    await s.open(vault);
    fake.hosted = true; fake.restored.add(vault); fake.feedFenced.add(vault);
    await expect(s.loadTree()).rejects.toThrow('stays closed until a manager of the workspace opens it');
    expect(() => s.list('')).toThrow(); // nothing is shown
    expect(fake.replays).toHaveLength(0);
    state.members = before;
    await s.open(vault);
    await s.loadTree(); // the manager's page opens it
    expect(fake.confirms).toHaveLength(1);
    state.members = before.map(m => ({ ...m, role: 'editor' }));
    await s.open(vault);
    await s.loadTree();
    expect(s.list('')).toHaveLength(1);
  });

  it('forwards a long feed to the witness in full on a first open', async () => {
    const { vault } = await readyVault();
    // A vault older than the feed log: thousands of entries, none of them witnessed yet.
    fake.feed.set(vault, Array.from({ length: 4200 }, (_, i) => ({ seq: i + 1, op: { vault, file: `f${i}`, action: 'create', kind: 'file', name: 'ZmlsZQ==' } })));
    fake.checkpoints.delete('feed-' + vault);
    fake.receiptPage = 1; // more pages than a fixed page cap would allow
    const s = new VaultSession('u1', config, fake.bridge);
    await s.unlock(PASSPHRASE);
    await s.open(vault);
    await s.loadTree();
    expect(fake.checkpoints.get('feed-' + vault)?.head.sequence).toBe(4201);
  });

  it('refuses a receipts page that does not move forward', async () => {
    const { s, vault } = await readyVault();
    fake.checkpoints.delete('feed-' + vault);
    const fetch = fake.fetch;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) =>
      String(input).includes('/feed/receipts') ? new Response(JSON.stringify({ log: 'feed-' + vault, receipts: [{ log: 'feed-' + vault, link: { sequence: 0 } }] }), { status: 200 }) : fetch(input, init));
    await expect(s.loadTree()).rejects.toThrow('Invalid vault response');
  });

  it('passes on a check error that is not a rollback', async () => {
    const { s } = await readyVault();
    fake.bridge.wait = () => Promise.reject(new Error('The vault witness checkpoint did not verify'));
    const err = await s.loadTree().catch((e: unknown) => e);
    expect(err).not.toBeInstanceOf(FeedRolledBack);
    expect((err as Error).message).toBe('The vault witness checkpoint did not verify');
  });

  it('never lowers the head another tab stored while this one was opening', async () => {
    const { s, vault } = await readyVault();
    const key = `kydrive-vault-head:u1:${vault}`, first = fake.records.get(vault)!.length;
    // Another tab opens a newer head while this one waits for the witness.
    const newer = { log: 'log-' + vault, sequence: first + 1, hash: 'h' + (first + 1) };
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).includes('/api/vault-witness/') && (init?.method ?? 'GET') === 'GET') localStorage.setItem(key, JSON.stringify(newer));
      return fake.fetch(input, init);
    });
    await expect(s.open(vault)).rejects.toThrow('rolled back');
    expect(JSON.parse(localStorage.getItem(key)!)).toEqual(newer);
    expect(fake.histories.at(-1)).toMatchObject({ action: 'openVault', pin: newer });
  });

  it('fails closed on damaged saved pins instead of trusting the first key again', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem(`kydrive-vault-head:u1:${vault}`, '{"sequence":');
    await expect(s.open(vault)).rejects.toThrow('damaged');
    localStorage.removeItem(`kydrive-vault-head:u1:${vault}`);
    localStorage.setItem('kydrive-vault-pins:u1', 'not json');
    await expect(s.open(vault)).rejects.toThrow('damaged');
  });

  it('reopens the vault when the server refuses a change, and signs a version again when it refuses that', async () => {
    const { s, vault } = await readyVault();
    const opens = () => fake.histories.filter(h => h.action === 'openVault').length;
    let before = opens();
    fake.conflicts = 1;
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'after a restore' }, vault);
    expect(opens()).toBe(before + 1);
    expect(s.list('').map(i => i.name)).toContain('after a restore');
    before = opens();
    const posts = (end: RegExp) => fake.requests.filter(r => r.method === 'POST' && end.test(r.url)).length;
    fake.conflicts = 1;
    await s.upload(vault, '', new File(['hello'], 'b.txt'), 'b.txt', () => {});
    expect([opens(), posts(/\/uploads$/), posts(/\/complete$/)]).toEqual([before, 1, 2]);
    expect(s.list('').map(i => i.name)).toContain('b.txt');
  });

  it('refuses a vault whose founder or a member key changed since first seen', async () => {
    const { s, vault } = await readyVault();
    fake.records.get(vault)![0].signer = 'u2';
    await expect(s.open(vault)).rejects.toBeInstanceOf(PinChanged);
    fake.records.get(vault)![0].signer = 'u1';
    fake.records.get(vault)![0].state.members[0].fingerprint = 'e'.repeat(64);
    await expect(s.open(vault)).rejects.toBeInstanceOf(PinChanged);
  });

  it('reconciles a group workspace: adds enrolled members with their role, waits for the rest, removes the departed', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }, { user_id: 'u3', name: 'Cy', role: 'editor' }];
    const { waiting } = await s.reconcile();
    expect(waiting.map(w => w.name)).toEqual(['Cy']);
    let last = fake.records.get(vault)!.at(-1)!;
    expect(last.state.members.find(m => m.user === 'u2')).toEqual({ user: 'u2', fingerprint: await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' }), role: 'reader' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'editor' }];
    await s.reconcile();
    expect(fake.records.get(vault)!.at(-1)!.state.members.find(m => m.user === 'u2')?.role).toBe('editor');
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }];
    await s.reconcile();
    last = fake.records.get(vault)!.at(-1)!;
    expect(last.change).toBe('remove');
    expect(last.state.members.map(m => m.user)).toEqual(['u1']);
  });

  it('never adds anybody from the server\'s list to a folder that people share', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }];
    const before = fake.records.get(vault)!.length;
    fake.kinds.set(vault, 'people');
    await expect(s.reconcile()).rejects.toThrow('only changed by hand');
    expect(fake.records.get(vault)!.length).toBe(before);
    // Somebody who manages nothing is told the same, before anything is asked.
    vi.spyOn(s, 'role').mockReturnValue('editor');
    const asked = fake.requests.length;
    await expect(s.reconcile()).rejects.toThrow('only changed by hand');
    expect(fake.requests.length).toBe(asked);
  });

  // A server names a folder that people share, which this account is in, in a workspace's place.
  const swapped = async (role: string) => {
    const { s, vault } = await readyVault();
    const folder = crypto.randomUUID(), me = fake.records.get(vault)![0].state.members[0];
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    const members = [{ ...me, role }, { user: 'u2', fingerprint: await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' }), role: 'manager' }];
    fake.records.set(folder, fake.records.get(vault)!.map(r => ({ ...r, vault: folder, signer: role === 'manager' ? r.signer : 'u2', state: { ...r.state, members } })));
    fake.feed.set(folder, []);
    fake.kinds.set(folder, 'people');
    const kept = () => JSON.stringify(Object.entries(localStorage).filter(([k]) => !k.includes(vault)).sort());
    return { s, vault, folder, kept };
  };
  const trace = (folder: string) => fake.requests.filter(r => r.url.includes(folder) && r.method !== 'GET').map(r => r.method + ' ' + r.url);

  it.each(['manager', 'editor'])('opens a folder that people share as no workspace, also for its %s, and keeps nothing of it', async role => {
    const { s, folder, kept } = await swapped(role), before = kept(), runs = fake.runs.length;
    await expect(s.open(folder)).rejects.toThrow('did not verify');
    expect(() => s.list('')).toThrow();
    expect(kept()).toBe(before);
    expect(before).not.toContain(folder);
    expect(trace(folder)).toEqual([]);
    expect(fake.runs.length).toBe(runs); // the account's record was not touched either
  });

  it.each([['My files', 'personal', 'manager'], ['Team', 'shared', 'editor']] as const)('shows no files of such a folder in %s', async (name, kind, role) => {
    const { folder, kept } = await swapped(role), before = kept();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ id: 'w5', name, kind, role, vault: folder })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/did not verify/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    expect(kept()).toBe(before);
    expect(trace(folder)).toEqual([]);
  });

  it('downloads no files of such a folder', async () => {
    const { s, vault, folder, kept } = await swapped('editor');
    await s.upload(vault, '', new File(['mine'], 'a.txt'), 'a.txt', () => {});
    const out = await plan(s, [{ workspace: 'w1', vault, name: 'My files' }, { workspace: 'w5', vault: folder, name: 'Team' }], Infinity, { stopped: () => false, waiting: () => {}, wait: async () => {} });
    expect(out.closed.map(p => p.path)).toEqual(['Team']);
    expect(out.files).toHaveLength(1);
    expect(kept()).not.toContain(folder);
    expect(kept()).not.toContain('u2');
    expect(trace(folder)).toEqual([]);
  });

  it('takes erased people out before any other change, although the server gives each one a new key', async () => {
    const { s, vault } = await readyVault();
    const person = (user_id: string, role = 'editor') => ({ user_id, name: user_id, role });
    for (const u of ['a1', 'b2', 'c3', 'd4', 'e5']) fake.keys.set(u, { recipient: 'age1pq' + u, signing: 'dTI=' });
    fake.members = [person('u1', 'manager'), ...['a1', 'b2', 'c3', 'd4'].map(u => person(u))];
    await s.reconcile();
    const before = fake.records.get(vault)!.length;
    fake.members = [person('u1', 'manager'), person('a1', 'reader'), person('e5')]; // b2 left; c3 and d4 were erased
    fake.gone = ['c3', 'd4'];
    await s.reconcile();
    const recs = fake.records.get(vault)!, left = recs.slice(before - 1).map(r => r.state.members.map(m => m.user).sort().join(' '));
    expect(recs.slice(before).map(r => r.change)).toEqual(['remove', 'remove', 'remove', 'role', 'add']);
    expect(left).toEqual(['a1 b2 c3 d4 u1', 'a1 b2 d4 u1', 'a1 b2 u1', 'a1 u1', 'a1 u1', 'a1 e5 u1']);
  });

  it('finishes a restore although the people of the workspace changed since the backup', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }];
    await s.reconcile();
    await s.loadTree();
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }]; // Bea left meanwhile
    fake.restored.add(vault); fake.feedFenced.add(vault);
    await s.open(vault);
    await s.reconcile();
    expect(fake.records.get(vault)!.at(-1)!.change).toBe('remove');
    expect(fake.replays).toEqual([expect.objectContaining({ records: [], keys: [] })]); // before the change, once
    await s.loadTree();
    expect(fake.restored.has(vault) || fake.feedFenced.has(vault)).toBe(false);
  });

  it('shows each other member\'s safety number, verified only for the exact key the user compared', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }];
    await s.reconcile();
    const fp = await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' });
    const [bea] = s.members();
    expect(s.members()).toHaveLength(1);
    expect(bea).toEqual({ user: 'u2', fingerprint: fp, role: 'reader', safety: `sn:${[fake.keyFP, fp].sort().join(':')}`, verified: false });
    expect(() => s.markVerified({ ...bea, fingerprint: 'e'.repeat(64) })).toThrow(/key changed/);
    expect(s.members()[0].verified).toBe(false);
    s.markVerified(bea);
    expect(s.members()[0].verified).toBe(true);
    // Kept for this account in this browser, across page sessions.
    resetVaultSession();
    const again = new VaultSession('u1', config, fake.bridge);
    await again.open(vault);
    expect(again.members()[0].verified).toBe(true);
    // A key other than the one compared is not verified.
    localStorage.setItem('kydrive-vault-verified:u1', JSON.stringify({ u2: 'f'.repeat(64) }));
    expect(again.members()[0].verified).toBe(false);
    localStorage.setItem('kydrive-vault-verified:u1', 'not json');
    expect(again.members()[0].verified).toBe(false);
  });

  it('restores a key on a second browser only when it matches the enrolled key', async () => {
    fake.keys.set('u1', { recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
    const s = new VaultSession('u1', config, fake.bridge);
    expect(await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()))).toBe('existing');
    localStorage.setItem('kydrive-vault-recovery-pending:u1', '1'); // left by an attempt the server never heard of
    await s.restore(RECOVERY, PASSPHRASE);
    expect(s.isUnlocked() && s.hasKey()).toBe(true);
    expect(await new VaultSession('u1', config, fake.bridge).unlock(PASSPHRASE)).toBeNull();
    localStorage.clear(); fake.newPage();
    fake.keys.set('u1', { recipient: 'age1pqsomeoneelse', signing: 'c2lnbmluZw==' });
    const other = new VaultSession('u1', config, fake.bridge);
    await other.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await expect(other.restore(RECOVERY, PASSPHRASE)).rejects.toThrow('does not match');
    expect(other.hasKey()).toBe(false);
  });

  it('wraps the WebAssembly exports and their errors', async () => {
    const b = wrap({ kyDriveVault: (a, j) => a === 'bad' ? '{"error":"nope"}' : JSON.stringify({ value: JSON.parse(j) }), kyDriveVaultBytes: (_a, h) => h === 1 ? { bytes: Uint8Array.of(7) } : { error: 'closed' },
      kyDriveVaultAsync: async (a, j, t) => a === 'bad' ? '{"error":"refused"}' : JSON.stringify({ value: await t.echo(j) }),
      kyDriveVaultFeed: (v, _d, sealed) => v === 'bad' ? { error: 'unusable' } : { bytes: sealed ?? Uint8Array.of(9) } });
    expect(b.call('echo', { x: 1 })).toEqual({ x: 1 });
    expect(() => b.call('bad')).toThrow('nope');
    expect(b.bytes('sealWrite', 1, new Uint8Array())).toEqual(Uint8Array.of(7));
    expect(() => b.bytes('sealWrite', 2, new Uint8Array())).toThrow('closed');
    await expect(b.wait('open', { x: 2 }, { echo: async j => j })).resolves.toBe('{"x":2}');
    await expect(b.wait('bad', null, {})).rejects.toThrow('refused');
    expect(b.history('v', 'd', null)).toEqual(Uint8Array.of(9));
    expect(() => b.history('bad', 'd', null)).toThrow('unusable');
  });
});

const ws = (over: Partial<Workspace> = {}): Workspace => ({ id: 'w1', name: 'My files', role: 'manager', kind: 'personal', quota: 1 << 30, used: 0, trash_days: 0, keep_versions: 0, editors_share: false, items: 0, ...over });

describe('EncryptedDrive', () => {
  it('sets up a key, shows the recovery key once with its warning, then creates and binds the vault', async () => {
    const bound = vi.fn();
    render(<EncryptedDrive workspace={ws()} user="u1" config={config} onBound={bound} onPlaintext={() => {}} />);
    fireEvent.click(await screen.findByRole('button', { name: 'Set up encryption' }));
    const [pass, again] = await screen.findAllByLabelText(/Passphrase/);
    fireEvent.change(pass, { target: { value: 'short' } });
    fireEvent.change(again, { target: { value: 'short' } });
    expect((screen.getByRole('button', { name: 'Create encryption key' }) as HTMLButtonElement).disabled).toBe(true);
    fireEvent.change(pass, { target: { value: PASSPHRASE } });
    fireEvent.change(again, { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Create encryption key' }));
    expect((await screen.findByLabelText('Recovery key')).textContent).toBe(RECOVERY);
    expect(screen.getByText(/nobody can open your personal files again/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'I saved my recovery key' }));
    await waitFor(() => expect(bound).toHaveBeenCalled());
    expect(screen.queryByText(RECOVERY)).toBeNull();
    expect(fake.bound.get([...fake.records.keys()][0])).toBe('w1');
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBeTruthy();
    expect(JSON.stringify(localStorage)).not.toContain(PASSPHRASE);
  });

  it('says above the files that a change reported as not saved is there after all', async () => {
    const { vault } = await readyVault(), entries = fake.feed.get(vault)?.length ?? 0, id = 'late-1', item = crypto.randomUUID();
    localStorage.setItem(`kydrive-vault-refused:u1:${vault}`, JSON.stringify([{ intent_id: id, item, base: 'after-' + entries }]));
    fake.feed.set(vault, [...fake.feed.get(vault) ?? [], { seq: entries + 1, op: { vault, file: item, action: 'create', kind: 'folder', name: seal('Letters') }, intent: id }]);
    await fake.fetch(`/api/vault-witness/feed-${vault}`, { method: 'POST', headers: { 'KyDrive-Vault': vault }, body: JSON.stringify([{ link: { sequence: entries + 2 } }]) });
    resetVaultSession(); fake.locked = true;
    const page = (over: object) => <EncryptedDrive workspace={ws(over)} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />;
    const { rerender } = render(page({ vault }));
    fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('button', { name: 'Letters' })).toBeTruthy();
    expect(screen.getByRole('status').textContent).toBe('A change you were told wasn\'t saved is there after all: Letters');
    rerender(page({ id: 'w2', role: 'reader' }));
    await waitFor(() => expect(screen.queryByRole('status')).toBeNull());
  });

  // relinking renders a self-hosted browser with a key, whose device the server no longer knows
  // until it is linked again.
  async function relinking(lostKey = false) {
    const { vault } = await readyVault();
    const before = localStorage.getItem('kydrive-vault-key:u1');
    resetVaultSession(); fake.locked = true; fake.requests.length = 0;
    if (lostKey) fake.keys.clear();
    let linked = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === '/api/vault-browser/token') linked = true;
      if (!linked && /^\/api\/vault(s|-keys|-recovery|-witness)/.test(url)) return Response.json({ error: 'Invalid device credential' }, { status: 401 });
      return fake.fetch(input, init);
    });
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    const enter = async (button: string, passphrase: string) => {
      fireEvent.change(await screen.findByLabelText(/Passphrase/), { target: { value: passphrase } });
      fireEvent.click(screen.getByRole('button', { name: button }));
    };
    await enter('Unlock', PASSPHRASE);
    expect(await screen.findByRole('heading', { name: 'Link this browser again' })).toBeTruthy();
    expect(screen.getByText(/no longer recognises this browser/)).toBeTruthy();
    return { enter, before, approvals: () => fake.requests.filter(r => r.url === '/api/devices/approve').length };
  }

  it('links a self-hosted browser again after a restore, with the key it holds', async () => {
    const { enter, approvals } = await relinking();
    const recoveries = fake.recoveryPosts.length;
    await enter('Link this browser again', PASSPHRASE);
    expect(await screen.findByRole('button', { name: 'Refresh' })).toBeTruthy();
    expect(approvals()).toBe(1);
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(keptFor(PASSPHRASE)); // sealed with the new link
    expect(fake.recoveryPosts).toHaveLength(recoveries); // the server held the key: nothing new to save
  });

  it('gives a restored server that lost the key the same one, and shows the new recovery key', async () => {
    const { enter } = await relinking(true);
    await enter('Link this browser again', PASSPHRASE);
    expect((await screen.findByLabelText('Recovery key')).textContent).toBe(RECOVERY + '-2');
    expect(fake.keys.get('u1')).toEqual({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' });
    // A reload before they saved it shows it again.
    cleanup(); resetVaultSession(); fake.locked = true;
    render(<EncryptedDrive workspace={ws({ vault: [...fake.records.keys()][0] })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    await enter('Unlock', PASSPHRASE);
    expect((await screen.findByLabelText('Recovery key')).textContent).toBe(RECOVERY + '-2');
    fireEvent.click(screen.getByRole('button', { name: 'I saved my recovery key' }));
    expect(await screen.findByRole('button', { name: 'Refresh' })).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-recovery-pending:u1')).toBeNull();
  });

  it('makes no first key without the mark that it needs a recovery key, when storage is full', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    const set = Storage.prototype.setItem;
    const full = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, k: string, v: string) {
      if (k.startsWith('kydrive-vault-recovery-pending:')) throw new DOMException('full', 'QuotaExceededError');
      set.call(this, k, v);
    });
    await expect(s.createKey(PASSPHRASE)).rejects.toThrow('full');
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBeNull();
    full.mockRestore();
    fake.newPage(); // the WebAssembly makes one key for a link
    const reloaded = new VaultSession('u1', config, fake.bridge);
    await reloaded.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    expect(await reloaded.createKey(PASSPHRASE)).toBe(RECOVERY);
  });

  it('saves no key without the mark that it must reach the server, when storage is full', async () => {
    const { enter, before } = await relinking(true);
    const set = Storage.prototype.setItem;
    const full = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, k: string, v: string) {
      if (k.startsWith('kydrive-vault-recovery-pending:')) throw new DOMException('full', 'QuotaExceededError');
      set.call(this, k, v);
    });
    await enter('Link this browser again', PASSPHRASE);
    await waitFor(() => expect(full).toHaveBeenCalledWith('kydrive-vault-recovery-pending:u1', '1'));
    await waitFor(() => expect((screen.getByRole('button', { name: 'Link this browser again' }) as HTMLButtonElement).disabled).toBe(false));
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before);
    full.mockRestore();
    await enter('Link this browser again', PASSPHRASE);
    expect((await screen.findByLabelText('Recovery key')).textContent).toBe(RECOVERY + '-2');
    expect(fake.keys.has('u1')).toBe(true);
  });

  it('asks for no approval and changes nothing while the passphrase is wrong', async () => {
    const { enter, before, approvals } = await relinking();
    await enter('Link this browser again', 'not the passphrase');
    expect(await screen.findByText(/Could not unlock/)).toBeTruthy();
    expect(approvals()).toBe(0);
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before);
    await enter('Link this browser again', PASSPHRASE);
    expect(await screen.findByRole('button', { name: 'Refresh' })).toBeTruthy();
  });

  it('keeps the saved key when the server holds another one for the account', async () => {
    const { enter, before } = await relinking();
    fake.keys.set('u1', { recipient: 'age1other', signing: 'b3RoZXI=' });
    await enter('Link this browser again', PASSPHRASE);
    expect(await screen.findByText(/does not match this browser/)).toBeTruthy();
    expect(localStorage.getItem('kydrive-vault-key:u1')).toBe(before);
  });

  it('says after 5 seconds that it is still connecting, and starts over for another workspace', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    s.recoverySaved();
    const page = (id: string) => <EncryptedDrive workspace={ws({ id, vault: 'v-' + id })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />;
    const { rerender } = render(page('w1'));
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    let end = () => {};
    const gate = new Promise<Response>((_, reject) => { end = () => reject(new TypeError('network')); });
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] });
    try {
      vi.stubGlobal('fetch', () => gate); // no answer yet
      const said = () => screen.queryByRole('status')?.textContent;
      const wait = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
      fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
      await wait(0);
      await vi.waitFor(() => expect(said()).toBe('Opening encrypted files…'));
      await wait(4000);
      expect(said()).toBe('Opening encrypted files…');
      await wait(1500);
      expect(said()).toBe('Still connecting…');
      rerender(page('w2'));
      await wait(0);
      expect(said()).toBe('Opening encrypted files…');
      await wait(5000);
      expect(said()).toBe('Still connecting…');
    } finally { end(); vi.useRealTimers(); } // the opens end, or the next test's would wait for them
    await waitFor(() => expect(screen.queryByRole('status')).toBeNull());
  });

  it('opens a workspace by itself after the server was too busy for a while', async ({ signal }) => {
    const { vault } = await readyVault();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fake.resigned = true;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      let refused = 2;
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => refused-- > 0 ? Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '15' } }) : fake.fetch(input, init));
      fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
      const wait = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
      await vi.waitFor(() => expect(refused).toBe(1));
      await wait(6000);
      expect(screen.getByText('Still connecting…')).toBeTruthy();
      // Only the waits are the clock's. The opening after them is real work (hashing): a count of turns runs out on a busy machine.
      while (refused >= 0 && !signal.aborted) await wait(1000);
      vi.useRealTimers();
      expect(await screen.findByRole('button', { name: 'New' })).toBeTruthy();
      expect(screen.queryByRole('alert')).toBeNull();
    } finally { vi.useRealTimers(); }
  });

  it('opens another workspace at once while a busy server holds up the one that was left, and does nothing more in that one', async ({ signal }) => {
    const { s, vault } = await readyVault(), next = await s.createWorkspaceVault('w2');
    resetVaultSession();
    const page = (id: string, vault: string) => <EncryptedDrive workspace={ws({ id, vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />;
    const { rerender } = render(page('w1', vault));
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fake.resigned = true;
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    try {
      const asked: string[] = [];
      vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
        if (!String(input).includes(vault)) return fake.fetch(input, init);
        asked.push(String(input));
        return Response.json({ error: 'busy' }, { status: 429, headers: { 'Retry-After': '15' } });
      });
      fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
      await vi.waitFor(() => expect(asked).not.toEqual([]));
      await act(async () => { await vi.advanceTimersByTimeAsync(100); }); // it waits
      const sent = asked.length;
      rerender(page('w2', next));
      // Until it shows, however many turns the real work takes; the test's own time limit ends a hang (signal).
      while (!signal.aborted && !screen.queryByRole('button', { name: 'New' })) await act(async () => { await vi.advanceTimersByTimeAsync(1); await new Promise(r => setImmediate(r)); });
      expect(screen.getByRole('button', { name: 'New' })).toBeTruthy();
      await act(async () => { await vi.advanceTimersByTimeAsync(90_000); });
      expect(asked).toHaveLength(sent);
      expect(screen.queryByRole('alert')).toBeNull();
      expect(screen.getByRole('button', { name: 'New' })).toBeTruthy();
    } finally { vi.useRealTimers(); }
  });

  it('tells a non-manager that a manager must open the workspace first', async () => {
    render(<EncryptedDrive workspace={ws({ kind: 'shared', role: 'editor', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await screen.findByText(/A manager of this workspace must open it once/)).toBeTruthy();
    expect(fake.requests).toEqual([]);
  });

  it('leaves a workspace that holds plaintext files as it is', async () => {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    s.recoverySaved();
    fake.bindStatus = 409;
    const plaintext = vi.fn();
    render(<EncryptedDrive workspace={ws({ id: 'w2' })} user="u1" config={config} onBound={() => {}} onPlaintext={plaintext} />);
    // A fresh page session: unlock first.
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await waitFor(() => expect(plaintext).toHaveBeenCalled());
  });

  it('lists verified names, opens folders, renames and trashes', async () => {
    const { s, vault } = await readyVault();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'Plans' });
    await s.upload(vault, '', new File(['x'], 'notes.txt'), 'notes.txt', () => {});
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('button', { name: 'notes.txt' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Plans' }));
    expect(await screen.findByText('This folder is empty')).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'Plans' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'My files' }));
    expect(await screen.findByRole('button', { name: 'notes.txt' })).toBeTruthy();
  });

  it('shows a rolled-back vault\'s error without the opening status', async () => {
    const { s, vault } = await readyVault();
    const recs = fake.records.get(vault)!, last = recs[recs.length - 1];
    recs.push({ vault, sequence: last.sequence + 1, signer: 'u1', change: 'add', state: { members: [...last.state.members, { user: 'u9', fingerprint: '9'.repeat(64), role: 'reader' }] } });
    fake.keys.set('u9', { recipient: 'age1pqu9', signing: 'dTk=' });
    await s.open(vault);
    recs.pop();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/rolled back/)).toBeTruthy();
    expect(screen.queryByText('Opening encrypted files…')).toBeNull();
  });

  it('offers a re-check on a record refusal, only after confirmation, and opens again', async () => {
    const { vault } = await readyVault();
    localStorage.setItem('kydrive-vault-seen:u1', '{"log":0}');
    fake.outcomes.push({ code: 'seen_refused' });
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('heading', { name: 'Can\'t check this workspace' })).toBeTruthy();
    expect(screen.queryByText('Opening encrypted files…')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Re-check this device' }));
    const dialog = await screen.findByRole('dialog', { name: 'Re-check this device?' });
    expect(dialog.textContent).toContain('files older than that are still refused');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(localStorage.getItem('kydrive-vault-seen:u1')).toBe('{"log":0}');
    fireEvent.click(screen.getByRole('button', { name: 'Re-check this device' }));
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Re-check this device' }));
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'Can\'t check this workspace' })).toBeNull());
    expect(fake.runs.map(r => r.action)).toContain('rollbackRecheck');
    expect(localStorage.getItem('kydrive-vault-seen:u1')).toBeNull();
    await waitFor(() => expect(fake.runs.at(-1)?.action).toBe('rollbackOpen'));
  });

  it('a record refusal on refresh takes the files off the screen and offers the re-check', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText('a.txt')).toBeTruthy();
    fake.outcomes.push({ code: 'seen_refused' });
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByRole('heading', { name: 'Can\'t check this workspace' })).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Refresh' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Re-check this device' })).toBeTruthy();
  });

  // opened shows a workspace with the folder "Plans" holding b.txt, and a.txt beside it. after runs
  // once the device has answered the next check, before the check asks its last questions.
  async function opened() {
    const { s, vault } = await readyVault();
    const folder = crypto.randomUUID();
    await s.change({ Action: 'create', Kind: 'folder', Item: folder, Parent: '', Name: 'Plans' }, vault);
    await s.upload(vault, folder, new File(['two'], 'b.txt'), 'b.txt', () => {});
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText('a.txt')).toBeTruthy();
    const wait = fake.bridge.wait.bind(fake.bridge);
    const after = (what: () => void) => { fake.bridge.wait = (async (...a: Parameters<typeof wait>) => { const r = await wait(...a); what(); return r; }) as typeof fake.bridge.wait; };
    return { vault, after, refresh: () => fireEvent.click(screen.getByRole('button', { name: 'Refresh' })) };
  }
  const nothingShown = () => {
    for (const name of ['a.txt', 'b.txt', 'Plans']) expect(screen.queryByText(name)).toBeNull();
    for (const name of ['Refresh', 'Trash', 'Upload files']) expect(screen.queryByRole('button', { name })).toBeNull();
  };
  const unsigned = (vault: string) => { const log = `feed-${vault}`; fake.checkpoints.set(log, { ...fake.checkpoints.get(log)!, signature: 'bWFkZQ==' }); };

  it.each([['at the top', false], ['in a folder', true]])('a refresh whose last answer the witness did not sign takes the files off the screen, %s', async (_, inside) => {
    const { vault, after, refresh } = await opened();
    if (inside) { fireEvent.click(screen.getByRole('button', { name: 'Plans' })); expect(await screen.findByText('b.txt')).toBeTruthy(); }
    after(() => unsigned(vault));
    refresh();
    expect(await screen.findByText(/encrypted history could not be checked/)).toBeTruthy();
    nothingShown();
  });

  it.each([
    ['older files', { code: 'rolled_back' }, 'These files are older than before'],
    ['a restart to acknowledge', { code: 'ack_required', ack: 'x' }, 'This workspace was restored'],
  ])('a refresh that meets %s shows that instead of the files', async (_, outcome, heading) => {
    const { refresh } = await opened();
    fake.outcomes.push(outcome, outcome);
    refresh();
    expect(await screen.findByRole('heading', { name: heading })).toBeTruthy();
    nothingShown();
  });

  it('a refresh that loses the connection keeps the checked list, opens nothing from it, and recovers', async () => {
    const { after, refresh } = await opened();
    const real = fake.fetch;
    after(() => { vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/vault-witness/feed-') ? Promise.reject(new TypeError('No connection')) : real(input, init)); });
    refresh();
    expect(await screen.findByText('No connection')).toBeTruthy();
    expect(screen.getByText('a.txt')).toBeTruthy();
    for (const name of ['Plans', 'Trash']) {
      fireEvent.click(screen.getByRole('button', { name }));
      expect(await screen.findByText(/can't be listed right now/)).toBeTruthy();
      expect(screen.getByText('a.txt')).toBeTruthy();
      expect(screen.queryByText('b.txt')).toBeNull();
    }
    after(() => {}); vi.stubGlobal('fetch', real);
    refresh();
    await waitFor(() => expect(screen.queryByText(/can't be listed right now/)).toBeNull());
    fireEvent.click(await screen.findByRole('button', { name: 'Plans' }));
    expect(await screen.findByText('b.txt')).toBeTruthy();
  });

  // interrupted loses the connection while an upload is completed, before or after the server has it. The
  // upload waits then, with no verified tree: the check after the completion got no answer either.
  async function interrupted(arrives: boolean) {
    const { vault } = await opened();
    let lost = false, tried = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input).endsWith('/complete') && !tried++) { if (arrives) await fake.fetch(input, init); lost = true; }
      if (lost) throw new TypeError('No connection');
      return fake.fetch(input, init);
    });
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['new'], 'new.txt')] } });
    expect(await screen.findByText(CHECKING)).toBeTruthy();
    return { vault, back: () => { lost = false; } };
  }
  const sizeOf = (name: string) => screen.getByRole('row', { name: new RegExp(name) }).querySelector('td.num')!.textContent;
  const older = () => screen.queryByText(/older than this device/);

  it.each([['before the server had it', false], ['after the server had it', true]])('an upload interrupted %s never says that the files are older, and keeps their sizes', async (_, arrives) => {
    const { back } = await interrupted(arrives);
    fireEvent.click(screen.getByRole('button', { name: 'Plans' }));
    expect(await screen.findByText(/can't be listed right now/)).toBeTruthy();
    expect([older(), sizeOf('a.txt')]).toEqual([null, '1.5 KiB']);
    back();
    await waitFor(() => expect(sizeOf('new.txt')).toBe('1.5 KiB'), { timeout: 4_000 });
    expect([older(), sizeOf('a.txt')]).toEqual([null, '1.5 KiB']);
  });

  it('an interrupted upload still says so when the server really shows older files', async () => {
    const { vault, back } = await interrupted(false);
    expect(older()).toBeNull();
    fake.feed.get(vault)!.pop();
    back();
    expect(await screen.findByRole('heading', { name: 'These files are older than before' }, { timeout: 4_000 })).toBeTruthy();
    expect(older()).toBeTruthy();
    nothingShown();
  });

  it('a refresh the account\'s record gives no answer to keeps the checked list, with why', async () => {
    const { refresh } = await opened();
    fake.outcomes.push({ code: 'unrecorded' });
    refresh();
    expect(await screen.findByText(/Can't record this workspace/)).toBeTruthy();
    expect(screen.getByText('a.txt')).toBeTruthy();
  });

  it('a refresh that meets a record older than its witness signed takes the files off the screen', async () => {
    const { refresh } = await opened();
    fake.outcomes.push({ code: 'seen_behind' }, { code: 'seen_behind' });
    refresh();
    expect(await screen.findByText(/older than its witness says/)).toBeTruthy();
    nothingShown();
  });

  it('a refusal in a batch of uploads stops it and takes the files off the screen', async () => {
    const { vault, after } = await opened();
    after(() => unsigned(vault));
    const before = fake.runs.length;
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: ['one.txt', 'two.txt'].map(n => new File([n], n)) } });
    expect(await screen.findByText(/encrypted history could not be checked/)).toBeTruthy();
    nothingShown();
    expect(document.querySelector('[data-uploads]')).toBeNull();
    const runs = fake.runs.length;
    await new Promise(r => setTimeout(r, 50));
    expect([runs > before, fake.runs.length]).toEqual([true, runs]);
  });

  // rolledBack serves a feed older than the one this browser saw, with an operator notice when given.
  async function rolledBack(notice: boolean, before?: (vault: string) => void): Promise<string> {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.feed.get(vault)!.pop();
    if (notice) fake.notices = [{ restore_id: 'r1', from: { log: `feed-${vault}`, sequence: 2 }, lost: { log: `feed-${vault}`, sequence: 3 }, epoch: 1, checkpoint: { head: { log: `feed-${vault}`, sequence: 2, hash: 'h' }, issued_ms: Date.UTC(2026, 11, 1), signature: 'c2ln' }, expires_ms: Date.UTC(2027, 0, 1) }];
    before?.(vault);
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('heading', { name: 'These files are older than before' })).toBeTruthy();
    expect(screen.queryByText('Opening encrypted files…')).toBeNull();
    return vault;
  }

  it('offers a manager Accept the restored copy only with an operator notice, and accepts only after confirmation', async () => {
    await rolledBack(true);
    fireEvent.click(await screen.findByRole('button', { name: 'Accept the restored copy' }));
    const dialog = await screen.findByRole('dialog');
    expect(dialog.textContent).toContain('announced this restore from a backup');
    expect(dialog.textContent).toContain('r1');
    expect(fake.restarts).toHaveLength(0);
    fireEvent.click(screen.getAllByRole('button', { name: 'Accept the restored copy' }).at(-1)!);
    await waitFor(() => expect(fake.restarts).toHaveLength(1));
    expect(fake.restarts[0]).toMatchObject({ restart: { notice: 'r1' } });
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'These files are older than before' })).toBeNull());
  });

  it('says no restore was announced without a notice, and keeps discarding behind the typed workspace name', async () => {
    await rolledBack(false);
    expect(await screen.findByText('No restore was announced for this drive. Contact your administrator.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Accept the restored copy' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Manage' }));
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Discard newer changes…' }));
    const dialog = await screen.findByRole('dialog', { name: 'Discard newer changes?' });
    const discard = within(dialog).getByRole('button', { name: 'Discard newer changes' }) as HTMLButtonElement;
    expect(discard.disabled).toBe(true);
    fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: 'Other' } });
    expect(discard.disabled).toBe(true);
    fireEvent.change(within(dialog).getByRole('textbox'), { target: { value: 'My files' } });
    fireEvent.click(discard);
    await waitFor(() => expect(fake.restarts).toHaveLength(1));
    expect(fake.restarts[0].restart).not.toHaveProperty('notice');
  });

  it('keeps the restored-copy prompt to retry when accepting is refused', async () => {
    await rolledBack(true, vault => { fake.restored.add(vault); fake.refuseReplay = true; }); // members changed after the backup
    fireEvent.click(await screen.findByRole('button', { name: 'Accept the restored copy' }));
    await screen.findByRole('dialog');
    fireEvent.click(screen.getAllByRole('button', { name: 'Accept the restored copy' }).at(-1)!);
    expect(await screen.findByText(/members changed after the backup/)).toBeTruthy();
    expect(screen.getByRole('heading', { name: 'These files are older than before' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Accept the restored copy' })).toBeTruthy();
    expect(fake.restarts).toHaveLength(0);
  });

  it('asks before opening a restored copy that covers this device\'s changes, and opens it on request', async () => {
    const { vault } = await readyVault();
    fake.outcomes.push({ code: 'ack_required', ack: 'h', acknowledge: { from: { log: `feed-${vault}`, sequence: 3 }, lost: { log: `feed-${vault}`, sequence: 5 }, epoch: 1, signer: 'u2' } });
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('heading', { name: 'This workspace was restored' })).toBeTruthy();
    expect(screen.getByText(/u2 accepted the loss of changes made to this workspace, sequences 4 to 5 \(no restore was announced\)/)).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Open the restored copy' }));
    await waitFor(() => expect(screen.queryByRole('heading', { name: 'This workspace was restored' })).toBeNull());
    expect(fake.runs.at(-1)!.input.Acknowledge).toEqual(['h']);
  });

  // Every way a vault opens in the web client shows "Nothing earlier to compare with" before any
  // file when this device has nothing earlier to compare with, and only Open ends it: the first
  // open; a reload, a deep link or the page after signing in again (a new page); switching away
  // and back; a background refresh or a write whose check reports it; after a re-check and after
  // a restored copy. Cancel keeps it. (Public and guest links open no vault and no device.)
  it('asks before showing files on every way a vault opens while it has nothing earlier to compare with, until Open', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.reduceUnfloored = true;
    localStorage.removeItem(`kydrive-vault-feed:u1:${vault}`);
    const reduced = () => ({ code: 'ok', shown: { log: `feed-${vault}`, sequence: fake.checkpoints.get(`feed-${vault}`)!.head.sequence, hash: 'f' }, reduced: true });
    const prompt = () => screen.findByRole('heading', { name: 'Nothing earlier to compare with' });
    const page = async () => {
      cleanup(); resetVaultSession();
      const r = render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
      fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
      fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
      return r;
    };
    // First open.
    await page();
    expect(await prompt()).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    // Cancel, then a new page (reload, deep link, signing in again): asked again, although the
    // device saved its floor during the first open and no longer reports it.
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(await screen.findByText('Not opened')).toBeTruthy();
    const { rerender } = await page();
    expect(await prompt()).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    // Switching to another workspace and back, on the same page.
    rerender(<EncryptedDrive workspace={ws({ id: 'w9', kind: 'shared', role: 'editor', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await screen.findByText(/A manager of this workspace must open it once/)).toBeTruthy();
    rerender(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    expect(await prompt()).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    // Open ends it: the files show, and the next open asks nothing.
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(await screen.findByText('a.txt')).toBeTruthy();
    await page();
    expect(await screen.findByText('a.txt')).toBeTruthy();
    expect(screen.queryByRole('heading', { name: 'Nothing earlier to compare with' })).toBeNull();
    // A background refresh whose check reports it takes the files off the screen first.
    fake.outcomes.push(reduced());
    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await prompt()).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(await screen.findByText('a.txt')).toBeTruthy();
    // After a re-check (a record discarded or reset; §7.6 case 8).
    localStorage.setItem('kydrive-vault-seen:u1', '{"log":0}');
    fake.outcomes.push({ code: 'seen_refused' });
    await page();
    fireEvent.click(await screen.findByRole('button', { name: 'Re-check this device' }));
    fake.outcomes.push(reduced());
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Re-check this device' }));
    expect(await prompt()).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
    // After opening a restored copy.
    fake.outcomes.push({ code: 'ack_required', ack: 'h', acknowledge: { from: { log: `feed-${vault}`, sequence: 1 }, lost: { log: `feed-${vault}`, sequence: 2 }, epoch: 1, signer: 'u2' } });
    await page();
    fireEvent.click(await screen.findByRole('button', { name: 'Open the restored copy' }));
    expect(await prompt()).toBeTruthy();
    expect(screen.queryByText('a.txt')).toBeNull();
  });

  // Every first opening asks. A vault this page made, still as it was made, is asked about in words of
  // their own (assurance.fresh). fresh is a new account, before it has a vault.
  const fresh = async () => {
    fake.reduceUnfloored = true;
    const s = new VaultSession('u1', config, fake.bridge);
    await s.link(body => fake.fetch('/api/devices/approve', { method: 'POST', body: JSON.stringify(body) }).then(r => r.json()));
    await s.createKey(PASSPHRASE);
    s.recoverySaved();
    return s;
  };
  const asks = async (s: VaultSession, vault: string) => {
    await s.open(vault); await s.loadTree();
    const a = s.assurance();
    return !a.reduced ? 'nothing' : a.fresh ? 'new' : 'first';
  };
  const stored = (name: string, vault: string) => localStorage.getItem(`kydrive-vault-${name}:u1:${vault}`);

  it('asks about every new workspace until the person starts, and after a reload in the ordinary words', async () => {
    const s = await fresh(), vault = await s.createWorkspaceVault('w1');
    expect(await asks(s, vault)).toBe('new');
    expect(await asks(s, vault)).toBe('new');
    expect(stored('reduced', vault)).toBe('reduced');
    const page = new VaultSession('u1', config, fake.bridge);
    await page.unlock(PASSPHRASE);
    expect(await asks(page, vault)).toBe('first');
    page.confirmReduced();
    expect(await asks(page, vault)).toBe('nothing');
    expect(stored('feed', vault)).not.toBeNull();
    const again = await s.createWorkspaceVault('w2');
    s.lock(); await s.unlock(PASSPHRASE);
    expect(await asks(s, again)).toBe('first');
  });

  it('asks after a run that did not count, however the next one ends', async () => {
    const s = await fresh(), vault = await s.createWorkspaceVault('w1');
    const unmoved = vi.spyOn(VaultSession.prototype as unknown as { unmoved: () => Promise<boolean> }, 'unmoved').mockResolvedValueOnce(false);
    expect(await asks(s, vault)).toBe('new');
    expect(unmoved.mock.calls.length).toBeGreaterThan(1);
    unmoved.mockRestore();
    expect(stored('reduced', vault)).toBe('reduced');
  });

  it('asks when the page stops between a run that did not count and the next', async () => {
    const s = await fresh(), vault = await s.createWorkspaceVault('w1');
    await s.open(vault);
    const unmoved = vi.spyOn(VaultSession.prototype as unknown as { unmoved: () => Promise<boolean> }, 'unmoved').mockResolvedValueOnce(false).mockRejectedValueOnce(new Error('the page stopped'));
    await expect(s.loadTree()).rejects.toThrow('the page stopped');
    unmoved.mockRestore();
    expect(stored('reduced', vault)).toBe('reduced');
    await s.loadTree();
    expect(s.assurance().reduced).toBe(true);
  });

  const me = { user_id: 'u1', name: 'Me', role: 'manager' }, bea = { user_id: 'u2', name: 'Bea', role: 'editor' };
  const shown = (vault: string) => ({ log: `feed-${vault}`, sequence: 1, hash: 'f' });
  const joined = (...steps: (typeof me)[][]) => async (_: string, s: VaultSession) => {
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    for (const members of steps) { fake.members = members; await s.reconcile(); }
    expect(s.members()).toHaveLength(steps.at(-1)!.length - 1); // the others
  };
  it.each([
    ['somebody else is in it', joined([me, bea])],
    ['somebody else has been in it', joined([me, bea], [me])],
    ['the feed has an entry', async (v: string) => {
      const elsewhere = new VaultSession('u1', config, fake.bridge);
      await elsewhere.unlock(PASSPHRASE); await elsewhere.open(v); await elsewhere.loadTree();
      await elsewhere.upload(v, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    }],
    ['its head could not be recorded', (v: string) => fake.outcomes.push({ code: 'ok', shown: shown(v), reduced: true, not_recorded: true })],
    ['a write is held', (v: string) => fake.outcomes.push({ code: 'ok', shown: shown(v), reduced: true, held: true })],
    ['it is shown with a warning', (v: string) => fake.outcomes.push({ code: 'vault_held', shown: shown(v), reduced: true })],
  ])('does not call its new workspace empty when %s', async (_, given) => {
    const s = await fresh(), vault = await s.createWorkspaceVault('w1');
    await s.open(vault);
    await given(vault, s);
    await s.loadTree();
    expect(s.assurance()).toMatchObject({ reduced: true, fresh: false });
  });

  it('refuses another vault than the new one, and the new one elsewhere, until its first check passed or the session is locked', async () => {
    const other = '7b0c0000-0000-4000-8000-000000000000', wrong = 'shows another encrypted workspace than the one this browser has just created';
    const s = await fresh(), first = await s.createWorkspaceVault('w1');
    expect(() => s.expectVault('w1', other)).toThrow(wrong);
    expect(() => s.expectVault('w2', first)).toThrow(wrong);
    expect(() => s.expectVault('w1', first)).not.toThrow();
    expect(() => s.expectVault('w2', other)).not.toThrow();
    await asks(s, first);
    expect(() => s.expectVault('w1', other)).not.toThrow(); // a rightful later one, as after a restore
    await s.createWorkspaceVault('w3');
    s.lock();
    expect(() => s.expectVault('w3', other)).not.toThrow();
  });

  const setUp = async () => {
    fireEvent.click(await screen.findByRole('button', { name: 'Set up encryption' }));
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.change(screen.getByLabelText('Passphrase again'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Create encryption key' }));
    fireEvent.click(await screen.findByRole('button', { name: 'I saved my recovery key' }));
  };
  const ready = () => screen.findByRole('heading', { name: 'Your new encrypted workspace is ready' });

  it('tells a new account that its first workspace is ready, opens it with Start, and refuses another in its place', async () => {
    const { vault: other } = await readyVault();
    localStorage.clear(); fake.keys.clear(); resetVaultSession(); fake.newPage();
    fake.reduceUnfloored = true;
    const create = vi.spyOn(VaultSession.prototype, 'createWorkspaceVault'), onBound = vi.fn();
    const page = (vault?: string) => <EncryptedDrive workspace={ws({ id: 'w2', vault })} user="u1" config={config} onBound={onBound} onPlaintext={() => {}} />;
    const { rerender } = render(page());
    await setUp();
    await waitFor(() => expect(onBound).toHaveBeenCalled());
    const made = await create.mock.results[0].value as string;
    rerender(page(other));
    expect(await screen.findByText(/shows another encrypted workspace than the one this browser has just created/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /^(Open|Start)$/ })).toBeNull();
    rerender(page(made));
    await ready();
    const asked = () => {
      expect(screen.getByText('It is empty. If you expected files here, don\'t continue and tell your administrator.')).toBeTruthy();
      expect(screen.queryByText('No files here yet')).toBeNull();
      expect(screen.queryByRole('button', { name: 'Open' })).toBeNull();
      expect(screen.queryByText(/newest files/)).toBeNull();
    };
    asked();
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(await screen.findByRole('heading', { name: 'Not opened' })).toBeTruthy();
    rerender(page(other)); rerender(page(made));
    await ready();
    asked();
    // A reload: another page, which did not make it.
    cleanup(); resetVaultSession();
    render(page(made));
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByRole('heading', { name: 'Nothing earlier to compare with' })).toBeTruthy();
    expect(screen.getByText('There is no earlier record of this workspace to compare with yet, so we can\'t check whether these are the newest files. From now on this browser will notice if older ones are shown.')).toBeTruthy();
    expect(screen.queryByText('No files here yet')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(await screen.findByText('No files here yet')).toBeTruthy();
    create.mockRestore();
  });

  // That a workspace has no vault and no files is only the server's word: a dishonest one, or one
  // restored to before the vault, says so of a workspace that has files, and the page makes a new vault.
  it('warns in a new workspace made where the server dropped the vault, and opens nothing by itself', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'a.txt'), 'a.txt', () => {});
    fake.reduceUnfloored = true;
    const create = vi.spyOn(VaultSession.prototype, 'createWorkspaceVault'), onBound = vi.fn();
    const page = (v?: string) => <EncryptedDrive workspace={ws({ id: 'w-dropped', vault: v })} user="u1" config={config} onBound={onBound} onPlaintext={() => {}} />;
    const { rerender } = render(page());
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await waitFor(() => expect(onBound).toHaveBeenCalled());
    const made = await create.mock.results[0].value as string;
    expect(made).not.toBe(vault);
    rerender(page(made));
    await ready();
    expect(screen.getByText(/If you expected files here, don't continue/)).toBeTruthy();
    await new Promise(r => setTimeout(r, 50));
    expect(screen.queryByText('No files here yet')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Start' }));
    expect(await screen.findByText('No files here yet')).toBeTruthy();
    expect(stored('reduced', made)).toBeNull();
    create.mockRestore();
  });

  it('offers the owner the record reset at the account cap, explains the cost first, and hands KyIdentity the signed reset by link', async () => {
    const { vault } = await readyVault();
    fake.outcomes.push({ code: 'account_too_many_cancelled', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(ACCOUNT_TOO_MANY)).toBeTruthy();
    const op = vi.spyOn(SeenRecord.prototype, 'resetOp').mockResolvedValue({ new_key: 'AQID', signature: 'BAUG' });
    fireEvent.click(screen.getByRole('button', { name: 'Reset device record…' }));
    const dialog = await screen.findByRole('dialog', { name: 'Reset your device record?' });
    expect(dialog.textContent).toContain('Nothing earlier to compare with');
    expect(dialog.textContent).toContain('every device must re-check');
    fireEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
    expect(op).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Reset device record…' }));
    fireEvent.click(within(await screen.findByRole('dialog')).getByRole('button', { name: 'Sign the reset' }));
    const link = await screen.findByRole('link', { name: /^Continue to / }) as HTMLAnchorElement;
    expect(link.href).toBe('https://id.example/seen-heads-reset#key=AQID&sig=BAUG');
    expect(link.rel).toBe('noopener noreferrer');
    expect(link.target).toBe('_blank');
    op.mockRestore();
  });

  it('marks files not yet recorded for the other devices', async () => {
    const { vault } = await readyVault();
    fake.outcomes.push({ code: 'ok', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, not_recorded: true });
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/^Not yet recorded for your other devices\./)).toBeTruthy();
  });

  it('names the recovery step for a workspace past the cancellation cap or with a damaged list, and the missing configuration', async () => {
    const { vault } = await readyVault();
    const unlock = async (c: typeof config) => {
      cleanup(); resetVaultSession();
      render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={c} onBound={() => {}} onPlaintext={() => {}} />);
      fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
      fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    };
    fake.outcomes.push({ code: 'too_many_cancelled', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
    await unlock(config);
    expect(await screen.findByText(TOO_MANY)).toBeTruthy();
    // A full device record: read-only with its recovery step, or closed with it.
    fake.outcomes.push({ code: 'record_full', shown: { log: `feed-${vault}`, sequence: 1, hash: 'f1' }, held: true });
    await unlock(config);
    expect(await screen.findByText(recordFull('', true))).toBeTruthy();
    fake.outcomes.push({ code: 'record_full' });
    await unlock(config);
    expect(await screen.findByText(recordFull('', false))).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
    fake.outcomes.push({ code: 'cancelled_damaged' });
    await unlock(config);
    expect(await screen.findByText(CANCELLED_DAMAGED)).toBeTruthy();
    const { identity_origin: _, ...unconfigured } = config;
    await unlock(unconfigured);
    expect(await screen.findByText(NO_RECORD_CONFIG)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
  });

  it('shows why encrypted files do not open in a browser without Web Locks', async () => {
    const { vault } = await readyVault();
    locks = undefined;
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText(/encrypted files don't open here/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Upload files' })).toBeNull();
  });

  it('lists the workspace\'s people with their safety numbers and marks one verified after confirmation', async () => {
    const { s, vault } = await readyVault();
    fake.keys.set('u2', { recipient: 'age1pqu2', signing: 'dTI=' });
    fake.members = [{ user_id: 'u1', name: 'Me', role: 'manager' }, { user_id: 'u2', name: 'Bea', role: 'reader' }];
    await s.reconcile();
    const want = `sn:${[fake.keyFP, await fingerprint({ recipient: 'age1pqu2', signing: 'dTI=' })].sort().join(':')}`;
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault, kind: 'shared', name: 'Team' })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect((await screen.findByTestId('safety-number')).textContent).toBe(want);
    expect(screen.getByText('People in this workspace (0 of 1 verified)')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Mark u2 as verified' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Mark as verified' }));
    expect(await screen.findByText('People in this workspace (1 of 1 verified)')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Mark u2 as verified' })).toBeNull();
  });

  it('lists each file of a batch as soon as it is saved, in the folder open by then', async () => {
    const { s, vault } = await readyVault();
    await s.change({ Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'Plans' }, vault);
    resetVaultSession();
    // Hold each file after the first until it is let go.
    const gates: (() => void)[] = [];
    let starts = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && /\/files\/[^/]+\/uploads$/.test(String(input)) && starts++) await new Promise<void>(r => { gates.push(r); });
      return fake.fetch(input, init);
    });
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByRole('button', { name: 'Plans' });
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: ['one.txt', 'two.txt', 'three.txt'].map(n => new File([n], n)) } });
    await waitFor(() => expect(gates).toHaveLength(1));
    const actions = (name: string) => screen.queryByRole('button', { name: `Actions for ${name}` });
    expect(actions('one.txt')).not.toBeNull();
    expect(actions('two.txt')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Plans' }));
    await waitFor(() => expect(actions('one.txt')).toBeNull());
    gates[0]();
    await waitFor(() => expect(gates).toHaveLength(2));
    expect(actions('two.txt')).toBeNull(); // it went to the folder that was open when the batch began
    gates[1]();
    await screen.findByText('3 files uploaded');
    expect(actions('three.txt')).toBeNull();
  });

  it('keeps a batch upload in its own vault when the workspace changes mid-batch', async () => {
    const { s, vault } = await readyVault();
    const team = await s.createWorkspaceVault('w2');
    resetVaultSession();
    // Hold the first file's upload open until the workspace has changed.
    let release!: () => void;
    const gate = new Promise<void>(r => { release = r; });
    let held = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!held && init?.method === 'POST' && /\/files\/[^/]+\/uploads$/.test(String(input))) { held = true; await gate; }
      return fake.fetch(input, init);
    });
    const { rerender } = render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['first private'], 'one.txt'), new File(['second private'], 'two.txt')] } });
    await waitFor(() => expect(held).toBe(true));
    rerender(<EncryptedDrive workspace={ws({ id: 'w2', name: 'Team', kind: 'personal', vault: team })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    release();
    await screen.findByRole('heading', { name: 'Team' });
    await waitFor(() => expect(screen.queryByText('Opening encrypted files…')).toBeNull());
    await new Promise(r => setTimeout(r, 50));
    // Nothing reached the team's vault; only the first file, already under way, reached its own.
    expect(fake.requests.filter(r => r.url.startsWith(`/api/vaults/${team}/files/`) || r.url.startsWith(`/api/vaults/${team}/items/`))).toEqual([]);
    expect([...fake.uploads.values()].map(u => u.vault)).toEqual([vault]);
    expect(fake.feed.get(team) ?? []).toEqual([]);
  });

  it('shows an upload paused while the org is stopped, and finishes it after the return', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    let stopped = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => stopped ? Response.json({ error: 'stopped', code: 'org_not_active' }, { status: 403 }) : fake.fetch(input, init));
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['private'], 'one.txt')] } });
      await vi.waitFor(() => expect(screen.getByText(PAUSED)).toBeTruthy());
      expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
      // The rest of the page is free, and is told the refusal at once.
      expect(screen.queryByText('stopped')).toBeNull();
      fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
      await vi.waitFor(() => expect(screen.getByText('stopped')).toBeTruthy());
      stopped = false;
      await act(() => vi.advanceTimersByTimeAsync(30_000));
      await vi.waitFor(() => expect(screen.getByRole('button', { name: 'one.txt' })).toBeTruthy());
    } finally { vi.useRealTimers(); }
    expect(screen.queryByText(PAUSED)).toBeNull();
  });

  it('says that a file may be saved, and Retry does not save it twice', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    let lost = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (lost) throw new TypeError('network');
      const r = await fake.fetch(input, init);
      if (init?.method === 'POST' && String(input).includes('/items/')) lost = true;
      return r;
    });
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['private'], 'one.txt')] } });
      await vi.waitFor(() => expect(screen.getByText(CHECKING)).toBeTruthy());
      expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull();
      while (!screen.queryByText(MAYBE_SAVED)) await act(() => tick(30_000));
      expect(screen.queryByText(CHECKING)).toBeNull();
    } finally { vi.useRealTimers(); }
    vi.stubGlobal('fetch', fake.fetch);
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findAllByRole('button', { name: 'one.txt' })).toHaveLength(1);
    expect(screen.queryByText(MAYBE_SAVED)).toBeNull();
    expect(fake.requests.filter(r => r.method === 'POST' && r.url.includes('/items/'))).toHaveLength(1);
    expect(fake.uploads.size).toBe(1);
  });

  it('keeps the row of a file that can no longer be read, says to choose it again, and goes on with the batch', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    const gone = new File(['private'], 'gone.txt');
    vi.spyOn(gone, 'slice').mockReturnValue({ arrayBuffer: () => Promise.reject(new DOMException('gone', 'NotFoundError')) } as unknown as Blob);
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [gone, new File(['two'], 'two.txt')] } });
    expect(await screen.findByRole('button', { name: 'two.txt' })).toBeTruthy();
    expect(screen.getByText(FILE_CHANGED)).toBeTruthy();
    expect(screen.getByText('gone.txt')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'gone.txt' })).toBeNull();
  });

  it('says that others are saving in the folder once a save has waited a while for its turn', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    let now = Date.now(), before = 2, asked = false;
    const clock = vi.spyOn(Date, 'now').mockImplementation(() => now);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method !== 'PUT' || !String(input).includes('/turns/')) return fake.fetch(input, init);
      asked = true;
      return new Response(JSON.stringify({ yours: before === 0, ahead: before }));
    });
    try {
      fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['private'], 'one.txt')] } });
      expect(await screen.findByText('Still saving. Keep this page open until it finishes.')).toBeTruthy();
      await waitFor(() => expect(asked).toBe(true));
      now += 5_000;
      expect(await screen.findByText('Others are saving in this folder. 2 come before you. Keep this page open until it finishes.')).toBeTruthy();
      before = 1;
      expect(await screen.findByText('Someone else is saving in this folder. Yours is next in line. Keep this page open until it finishes.', {}, { timeout: 5000 })).toBeTruthy();
      before = 0;
      expect(await screen.findByRole('button', { name: 'one.txt' }, { timeout: 5000 })).toBeTruthy();
      await waitFor(() => expect(screen.queryByText(/saving in this folder|Still saving/)).toBeNull());
    } finally { clock.mockRestore(); }
  });

  it('says which file is not safely saved while its write can not be recorded, without a warning, and goes on by itself', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    const kept = fake.account = new FakeRecord();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      let left = Infinity; // refusals still to come
      const before = kept.entries.length;
      kept.refuse = write => write === 'append' && kept.entries.length >= before + 3 && left-- > 0; // one.txt is saved, then two.txt's version
      fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['1'], 'one.txt'), new File(['2'], 'two.txt')] } });
      await act(async () => { for (let i = 0; i < 500 && !screen.queryByText(CROWDED); i++) await vi.advanceTimersByTimeAsync(200); });
      const row = screen.getByText(CROWDED).closest('li')!;
      expect(within(row).getByText('two.txt')).toBeTruthy();
      expect(screen.getByText('Uploading 1 of 2')).toBeTruthy();
      for (const word of [/Not yet recorded/, /still being checked/, /Retry/, /Can't record/]) expect(screen.queryByText(word)).toBeNull();
      left = 2;
      await act(async () => { for (let i = 0; i < 500 && screen.queryByText(CROWDED); i++) await vi.advanceTimersByTimeAsync(200); });
      await act(() => vi.advanceTimersByTimeAsync(30_000));
      await vi.waitFor(() => expect(screen.getByRole('button', { name: 'two.txt' })).toBeTruthy());
    } finally { vi.useRealTimers(); }
    expect(screen.getByText('2 files uploaded')).toBeTruthy();
    for (const word of [/Not yet recorded/, /still being checked/]) expect(screen.queryByText(word)).toBeNull();
  });

  it('asks before the page unloads while an upload is still saving, and says so', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    let release!: () => void, reached = false;
    const gate = new Promise<void>(r => { release = r; });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method === 'POST' && String(input).includes('/items/')) { reached = true; await gate; }
      return fake.fetch(input, init);
    });
    const leave = () => { const e = new Event('beforeunload', { cancelable: true }); window.dispatchEvent(e); return e.defaultPrevented; };
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    await screen.findByText('No files here yet');
    expect(leave()).toBe(false);
    fireEvent.change(screen.getByLabelText('Choose files to upload'), { target: { files: [new File(['private'], 'one.txt')] } });
    await waitFor(() => expect(reached).toBe(true));
    // The version is saved and its file not yet placed: a reload now would lose it.
    expect(screen.getByText('Still saving. Keep this page open until it finishes.')).toBeTruthy();
    expect(screen.getByText('Saving…')).toBeTruthy();
    expect(leave()).toBe(true);
    release();
    expect(await screen.findByRole('button', { name: 'one.txt' })).toBeTruthy();
    await waitFor(() => expect(screen.queryByText('Still saving. Keep this page open until it finishes.')).toBeNull());
    expect(leave()).toBe(false);
  });
});

// A page that closes between saving an upload's version and placing its file leaves a sealed note of
// where the file belongs (remind), which the next opening in this browser goes by (finishUploads).
describe('an upload whose page closed before its file was placed', () => {
  const notes = () => Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-upload:'));
  const posts = (part: string) => fake.requests.filter(r => r.method === 'POST' && r.url.includes(part));
  const role = (r: string) => { for (const recs of fake.records.values()) recs.at(-1)!.state.members[0].role = r; };
  const folder = async (s: VaultSession, vault: string, name: string) => { const id = crypto.randomUUID(); await s.change({ Action: 'create', Kind: 'folder', Item: id, Parent: '', Name: name }, vault); return id; };

  // closed uploads Budget.xlsx and closes the page once a request matches step, before the server has
  // it or, with taken, after.
  async function closed(s: VaultSession, vault: string, parent = '', step = /\/items\//, taken = false, replace?: Item) {
    let gone = false;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method !== 'POST' || !step.test(String(input))) return fake.fetch(input, init);
      if (taken) await fake.fetch(input, init);
      gone = true;
      return new Promise<Response>(() => {});
    });
    void s.upload(vault, parent, new File(['private'], 'Budget.xlsx'), 'Budget.xlsx', () => {}, replace);
    await vi.waitFor(() => expect(gone).toBe(true));
    vi.stubGlobal('fetch', fake.fetch);
    locks = new FakeLocks(); // the browser frees a closed page's locks
  }
  async function reopened(vault: string) {
    const s = new VaultSession('u1', config, fake.bridge);
    await s.unlock(PASSPHRASE);
    await s.open(vault);
    await s.loadTree();
    return s;
  }

  it('is placed once at the next opening, and its note says nothing in the clear', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent);
    expect(notes()).toHaveLength(1);
    const kept = localStorage.getItem(notes()[0])!;
    for (const secret of ['Budget', parent]) for (const text of [kept, atob(kept)]) expect(text).not.toContain(secret);
    const again = await reopened(vault);
    expect(again.list(parent)).toEqual([]);
    expect(await again.finishUploads()).toEqual([]);
    expect(again.list(parent).map(i => i.name)).toEqual(['Budget.xlsx']);
    expect(notes()).toEqual([]);
    expect(await again.finishUploads()).toEqual([]);
    expect(await (await reopened(vault)).finishUploads()).toEqual([]);
    expect(posts('/items/')).toHaveLength(2); // the folder and the file
  });

  it('is not placed again when it was placed, nor when its version was never saved', async () => {
    for (const [step, taken, files] of [[/\/items\//, true, 1], [/\/complete$/, false, 0], [/\/complete$/, true, 1]] as const) {
      const { s, vault } = await readyVault();
      await closed(s, vault, '', step, taken);
      expect(notes()).toHaveLength(1);
      const again = await reopened(vault), before = posts('/items/').length;
      const left = await again.finishUploads(); // the file is chosen again
      expect(left.map(u => [u.name, u.again])).toEqual(files ? [] : [['Budget.xlsx', true]]);
      left.forEach(u => again.forgetUpload(u));
      expect(again.list('')).toHaveLength(files);
      expect(posts('/items/').length - before).toBe(step.test('/complete') && taken ? 1 : 0);
      expect(notes()).toEqual([]);
      cleanup(); localStorage.clear(); fake = new FakeVault(); fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' }); vi.stubGlobal('fetch', fake.fetch);
    }
  });

  it('leaves no note behind when it went through, or was refused', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'one.txt'), 'one.txt', () => {});
    expect(notes()).toEqual([]);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).endsWith('/complete') ? Response.json({ error: 'no' }, { status: 403 }) : fake.fetch(input, init));
    await expect(s.upload(vault, '', new File(['two'], 'two.txt'), 'two.txt', () => {})).rejects.toThrow('no');
    expect(notes()).toEqual([]);
  });

  it('gets a free name when its own was taken meanwhile', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    const again = await reopened(vault);
    await again.upload(vault, '', new File(['other'], 'Budget.xlsx'), 'Budget.xlsx', () => {});
    await again.finishUploads();
    expect(again.list('').map(i => i.name).sort()).toEqual(['Budget (2).xlsx', 'Budget.xlsx']);
  });

  it('goes where the person says when its folder is gone, or to the trash', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent);
    let again = await reopened(vault);
    await again.change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
    const [left, ...more] = await again.finishUploads();
    expect([left.name, left.parent, more]).toEqual(['Budget.xlsx', parent, []]);
    expect(notes()).toHaveLength(1);
    again = await reopened(vault); // asked again until it is decided
    const [still] = await again.finishUploads();
    await again.placeUpload(still, '');
    expect(again.list('').filter(i => i.state === 'live').map(i => i.name)).toEqual(['Budget.xlsx']);
    expect(notes()).toEqual([]);
    await closed(again, vault, parent);
    const last = await reopened(vault);
    await last.discardUpload((await last.finishUploads())[0]);
    expect(last.all().filter(i => i.kind === 'file').map(i => i.state).sort()).toEqual(['live', 'trashed']);
    expect(notes()).toEqual([]);
  });

  it('writes nothing for a person who may only read by now', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    role('reader');
    const again = await reopened(vault), before = posts('').length, left = await again.finishUploads();
    expect(left.map(u => u.name)).toEqual(['Budget.xlsx']);
    await again.discardUpload(left[0]);
    expect(posts('').length).toBe(before);
    expect([notes(), again.list('')]).toEqual([[], []]);
  });

  it('opens the workspace also when placing it is refused, and tries again the next time', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/items/') ? Response.json({ error: 'no' }, { status: 403 }) : fake.fetch(input, init));
    const again = await reopened(vault);
    expect((await again.finishUploads()).map(u => u.name)).toEqual(['Budget.xlsx']);
    expect(again.list('')).toEqual([]);
    vi.stubGlobal('fetch', fake.fetch);
    expect(await (await reopened(vault)).finishUploads()).toEqual([]);
    expect(notes()).toEqual([]);
  });

  it('names the file to choose again when its bytes were not all sent, but not while another page sends it', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    let reached = () => {};
    const sending = new Promise<void>(r => { reached = r; });
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method !== 'PUT' || !String(input).startsWith('/api/vault-uploads/')) return fake.fetch(input, init);
      reached();
      return new Promise<Response>(() => {});
    });
    void s.upload(vault, parent, new File([new Uint8Array(300 << 10)], 'Budget.xlsx'), 'Budget.xlsx', () => {});
    await sending;
    expect(notes()).toHaveLength(1);
    vi.stubGlobal('fetch', fake.fetch);
    const other = await reopened(vault);
    expect(await other.finishUploads()).toEqual([]);
    expect(notes()).toHaveLength(1);
    locks = new FakeLocks(); // the browser frees a closed page's locks
    const again = await reopened(vault), before = posts('').length, [left, ...more] = await again.finishUploads();
    expect([left, more]).toEqual([{ note: notes()[0], vault, id: left.id, parent, name: 'Budget.xlsx', again: true }, []]);
    expect(posts('').slice(before).filter(r => /\/(items|uploads)/.test(r.url))).toEqual([]);
    again.forgetUpload(left);
    expect(await again.finishUploads()).toEqual([]);
  });

  it('names a new version of a file that was not sent, and nothing once one was saved', async () => {
    const { s, vault } = await readyVault();
    await s.upload(vault, '', new File(['one'], 'Budget.xlsx'), 'Budget.xlsx', () => {});
    expect(notes()).toEqual([]);
    const [item] = s.list('');
    await closed(s, vault, '', /\/complete$/, false, item);
    const again = await reopened(vault);
    expect((await again.finishUploads()).map(u => [u.id, u.name, u.again])).toEqual([[item.id, 'Budget.xlsx', true]]);
    again.forgetUpload((await again.finishUploads())[0]);
    await closed(again, vault, '', /\/complete$/, true, again.list('')[0]);
    expect(await (await reopened(vault)).finishUploads()).toEqual([]);
    expect(notes()).toEqual([]);
  });

  it('says that the server deleted it, and writes nothing more for it', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => String(input).includes('/items/') ? Response.json({ error: 'Conflict' }, { status: 409 })
      : String(input).endsWith('/versions/1') ? Response.json({ error: 'Not found' }, { status: 404 }) : fake.fetch(input, init));
    const random = vi.spyOn(Math, 'random').mockReturnValue(0); // no waiting between its tries
    const again = await reopened(vault), left = await again.finishUploads();
    random.mockRestore();
    expect(left.map(u => [u.name, u.gone])).toEqual([['Budget.xlsx', true]]);
    expect(notes()).toHaveLength(1); // until the person has seen it
    const before = posts('').length;
    await again.discardUpload(left[0]);
    expect([posts('').length, notes()]).toEqual([before, []]);
  });

  it('waits while a change of this browser has no answer', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault, '', /\/complete$/);
    fake.cancelAnswer = null;
    const again = await reopened(vault), before = posts('/items/').length;
    expect(await again.finishUploads()).toEqual([]);
    expect([notes().length, posts('/items/').length]).toEqual([1, before]);
  });

  it('forgets a note it can\'t open', async () => {
    const { s, vault } = await readyVault();
    localStorage.setItem(`kydrive-vault-upload:u1:${vault}:x`, 'bm90aGluZw==');
    expect(await s.finishUploads()).toEqual([]);
    expect(notes()).toEqual([]);
  });

  it('is forgotten at sign-out and by a wipe', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    localStorage.setItem('kydrive-vault-upload:u2:other:x', 'y');
    const again = await reopened(vault);
    again.useKeyring({ seal: async (_p, b) => b, open: async (_p, b) => b }); // hosted: a wipe deletes
    vi.stubGlobal('fetch', async () => Response.json({ error: 'device_revoked', wipe: true }, { status: 401 }));
    await expect(again.sync()).rejects.toThrow('removed from your account');
    expect(notes()).toEqual(['kydrive-vault-upload:u2:other:x']);
    await lockVaultSession();
    expect(notes()).toEqual([]);
  });

  const shownIn = (vault: string, over: Partial<Workspace> = {}) => <EncryptedDrive workspace={ws({ vault, ...over })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />;
  async function page(vault: string, over: Partial<Workspace> = {}) {
    resetVaultSession();
    const view = render(shownIn(vault, over));
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    return view;
  }

  it('belongs to its own workspace, whatever is open when the person decides', async () => {
    for (const way of ['Choose another folder', 'Discard', 'Choose Budget.xlsx again'] as const) {
      const { s, vault } = await readyVault(), team = await s.createWorkspaceVault('w2');
      await s.open(vault); await s.loadTree();
      if (way === 'Choose Budget.xlsx again') await closed(s, vault, '', /\/complete$/);
      else {
        const parent = await folder(s, vault, 'Plans');
        await closed(s, vault, parent);
        await (await reopened(vault)).change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
      }
      const { rerender } = await page(vault);
      fireEvent.click(await screen.findByRole('button', { name: way }));
      if (!way.startsWith('Choose B')) expect(screen.getByRole('dialog')).toBeTruthy();
      rerender(shownIn(team, { id: 'w2', name: 'Team' }));
      await screen.findByRole('heading', { name: 'Team' });
      expect(screen.queryByRole('dialog')).toBeNull();
      const input = await screen.findByLabelText('Choose the file again');
      expect(screen.queryByText(/Budget\.xlsx/)).toBeNull();
      fireEvent.change(input, { target: { files: [new File(['private'], 'Budget.xlsx')] } });
      await new Promise(r => setTimeout(r, 30));
      expect(notes()).toHaveLength(1);
      expect(posts(`/api/vaults/${team}/items/`).concat(posts(`/api/vaults/${team}/files/`))).toEqual([]);
      cleanup(); localStorage.clear(); fake = new FakeVault(); fake.keyFP = await fingerprint({ recipient: 'age1pqpublic', signing: 'c2lnbmluZw==' }); vi.stubGlobal('fetch', fake.fetch);
    }
    // A click that was already under way finds another workspace open, too.
    const { s, vault } = await readyVault(), team = await s.createWorkspaceVault('w2');
    await s.open(vault); await s.loadTree();
    const parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent);
    const again = await reopened(vault);
    await again.change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
    const [left] = await again.finishUploads();
    await again.open(team);
    await again.loadTree();
    await expect(again.placeUpload(left, '')).rejects.toThrow(VaultChanged);
    await expect(again.discardUpload(left)).rejects.toThrow(VaultChanged);
    expect([notes().length, posts(`/api/vaults/${team}/items/`)]).toEqual([1, []]);
  });

  it('is not placed in a folder inside one in the trash, nor offered it', async () => {
    const { s, vault } = await readyVault(), outer = await folder(s, vault, 'Plans'), inner = crypto.randomUUID();
    await s.change({ Action: 'create', Kind: 'folder', Item: inner, Parent: outer, Name: 'Old' }, vault);
    await folder(s, vault, 'Other');
    await closed(s, vault, inner);
    const again = await reopened(vault);
    expect(openFolders(again.all()).map(f => f.name).sort()).toEqual(['Old', 'Other', 'Plans']);
    await again.change({ Action: 'trash', Kind: 'folder', Item: outer }, vault);
    expect(again.all().find(i => i.id === inner)!.state).toBe('live');
    expect(openFolders(again.all()).map(f => f.name)).toEqual(['Other']);
    const [left] = await again.finishUploads();
    expect(left.name).toBe('Budget.xlsx');
    await expect(again.placeUpload(left, inner)).rejects.toThrow('This folder is gone');
    expect(notes()).toHaveLength(1);
    await page(vault);
    fireEvent.click(await screen.findByRole('button', { name: 'Choose another folder' }));
    expect(within(await screen.findByLabelText('Folder')).getAllByRole('option').map(o => o.textContent)).toEqual(['My files', 'My files / Other']);
  });

  it('is done once it was in a folder, also when it was deleted for good since', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault, '', /\/items\//, true);
    const other = await reopened(vault), [item] = other.list('');
    await other.change({ Action: 'trash', Kind: 'file', Item: item.id }, vault);
    await other.change({ Action: 'purge', Kind: 'file', Item: item.id, Revision: 0 }, vault);
    expect([other.all(), notes().length]).toEqual([[], 1]);
    expect(await (await reopened(vault)).finishUploads()).toEqual([]);
    expect(notes()).toEqual([]);
  });

  it('asks for one byte to learn whether the server still has it, and claims no reason when it does not', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent);
    await (await reopened(vault)).change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
    const ranges: (string | null)[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!String(input).endsWith('/versions/1')) return fake.fetch(input, init);
      ranges.push(new Headers(init?.headers).get('Range'));
      return Response.json({ error: 'Not found' }, { status: 404 });
    });
    await page(vault);
    expect(await screen.findByText('Budget.xlsx was uploaded, but the server no longer has it. Upload it again if you still need it.')).toBeTruthy();
    expect(ranges).toEqual(['bytes=0-0']);
    fireEvent.click(screen.getByRole('button', { name: 'OK' }));
    await waitFor(() => expect(notes()).toEqual([]));
  });

  it('takes another free name when somebody else takes the one it was signed with', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    const again = await reopened(vault);
    let first = true;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (init?.method !== 'POST' || !String(input).includes('/items/') || !first) return fake.fetch(input, init);
      first = false;
      const list = fake.feed.get(vault)!, op = fake.bridge.call<typeof list[0]['op']>('treeChange', { Action: 'create', Kind: 'folder', Item: crypto.randomUUID(), Parent: '', Name: 'Budget.xlsx' });
      fake.feed.set(vault, [...list, { seq: list.length + 1, op }]);
      return Response.json({ error: 'Vault state changed' }, { status: 409 });
    });
    expect(await again.finishUploads()).toEqual([]);
    expect(again.list('').map(i => [i.name, i.kind]).sort()).toEqual([['Budget (2).xlsx', 'file'], ['Budget.xlsx', 'folder']]);
    expect(notes()).toEqual([]);
  });

  it('is discarded in full by the next try when the first stopped between its two steps', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent);
    const again = await reopened(vault);
    await again.change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
    const [left] = await again.finishUploads(), at = () => again.all().filter(i => i.kind === 'file').map(i => i.state);
    let writes = 0;
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => init?.method === 'POST' && String(input).includes('/items/') && ++writes === 2 ? Response.json({ error: 'no' }, { status: 403 }) : fake.fetch(input, init));
    await expect(again.discardUpload(left)).rejects.toThrow('no');
    expect([at(), notes().length]).toEqual([['live'], 1]);
    await again.discardUpload(left);
    expect([at(), notes(), writes]).toEqual([['trashed'], [], 3]); // placed once
  });

  it('leaves no note of an upload that failed for good, and one again of its next try', async () => {
    const { s, vault } = await readyVault(), kept: Kept = {}, file = new File(['private'], 'Budget.xlsx');
    let refusing = true;
    const during: number[] = [];
    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      if (!String(input).endsWith('/complete')) return fake.fetch(input, init);
      during.push(notes().length);
      return refusing ? Response.json({ error: 'Vault state changed' }, { status: 409 }) : fake.fetch(input, init);
    });
    const send = () => s.upload(vault, '', file, 'Budget.xlsx', () => {}, undefined, undefined, undefined, kept).then(() => 'saved', (e: Error) => e.message);
    vi.useFakeTimers({ toFake: ['setTimeout'] });
    try {
      const work = send();
      await elapse(work, 1_000, 20_000);
      expect(await work).toContain('the workspace keeps changing');
      expect(notes()).toEqual([]);
      refusing = false;
      const next = send();
      await elapse(next, 1_000, 20_000);
      expect(await next).toBe('saved');
    } finally { vi.useRealTimers(); }
    expect(new Set(during)).toEqual(new Set([1]));
    expect(notes()).toEqual([]);
  });

  it('is forgotten when the server ended this browser\'s link, and not noted after a sign-out in another tab', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    localStorage.setItem('kydrive-vault-upload:u2:other:x', 'y');
    const again = await reopened(vault);
    vi.stubGlobal('fetch', async () => Response.json({ error: 'device_revoked', wipe: false }, { status: 401 }));
    await expect(again.sync()).rejects.toThrow();
    expect(notes()).toEqual(['kydrive-vault-upload:u2:other:x']);
    vi.stubGlobal('fetch', fake.fetch);
    const open = await reopened(vault);
    await lockVaultSession(); // another tab: this page's session goes on
    await closed(open, vault);
    expect(notes()).toEqual([]);
  });

  it('never stops a sign-out, not even without browser storage', async () => {
    const { vault } = await readyVault();
    resetVaultSession();
    const s = await vaultSession('u1', config);
    await s.unlock(PASSPHRASE);
    await s.open(vault);
    const blocked = () => { throw new DOMException('denied', 'SecurityError'); };
    vi.stubGlobal('localStorage', new Proxy({}, { get: blocked, set: blocked, ownKeys: blocked }));
    try { await expect(lockVaultSession()).resolves.toBeUndefined(); } finally { vi.unstubAllGlobals(); }
    expect(s.isUnlocked()).toBe(false);
    resetVaultSession();
    vi.stubGlobal('fetch', fake.fetch);
    await vaultSession('u1', config);
    const call = fake.bridge.call.bind(fake.bridge);
    vi.spyOn(fake.bridge, 'call').mockImplementation(((action: string, input?: unknown) => { if (action === 'lock') throw new Error('crashed'); return call(action, input); }) as typeof fake.bridge.call);
    await expect(lockVaultSession()).resolves.toBeUndefined();
  });

  it('says what a person who may only read by now can still do', async () => {
    const { s, vault } = await readyVault();
    await closed(s, vault);
    role('reader');
    await page(vault, { role: 'reader' });
    expect(await screen.findByText('Budget.xlsx was uploaded, but you can\'t add files here any more. A file in no folder is deleted after 30 days.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Choose another folder' })).toBeNull();
    expect(screen.getByRole('button', { name: 'Discard' })).toBeTruthy();
  });

  it('says that the folder is gone when the file has to be chosen again', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent, /\/complete$/);
    await (await reopened(vault)).change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
    await page(vault);
    expect(await screen.findByText('Please choose Budget.xlsx again. Its upload did not finish, and its folder is gone, so it goes to My files.')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Choose Budget.xlsx again' }));
    fireEvent.change(screen.getByLabelText('Choose the file again'), { target: { files: [new File(['private'], 'Budget.xlsx')] } });
    expect(await screen.findByRole('button', { name: 'Budget.xlsx' })).toBeTruthy();
    expect(notes()).toEqual([]);
  });

  it('shows what can\'t be placed, with both ways out', async () => {
    const { s, vault } = await readyVault(), parent = await folder(s, vault, 'Plans');
    await closed(s, vault, parent);
    await (await reopened(vault)).change({ Action: 'trash', Kind: 'folder', Item: parent }, vault);
    resetVaultSession();
    render(<EncryptedDrive workspace={ws({ vault })} user="u1" config={config} onBound={() => {}} onPlaintext={() => {}} />);
    fireEvent.change(await screen.findByLabelText('Passphrase'), { target: { value: PASSPHRASE } });
    fireEvent.click(screen.getByRole('button', { name: 'Unlock' }));
    expect(await screen.findByText('Budget.xlsx was uploaded, but its folder is gone. A file in no folder is deleted after 30 days. Choose another folder for it, or discard it.')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Discard' })).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Choose another folder' }));
    fireEvent.click(await screen.findByRole('button', { name: 'Place here' }));
    expect(await screen.findByRole('button', { name: 'Budget.xlsx' })).toBeTruthy();
    expect(screen.queryByText(/its folder is gone/)).toBeNull();
    expect(notes()).toEqual([]);
  });
});
