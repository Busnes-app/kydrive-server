import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { RESET_NOTHING, RESET_OTHER_KEY, RESET_UNREADABLE, Patience, SeenRecord } from './seen';
import { vaultConfigFrom } from './client';
import type { Bridge } from './bridge';

// A fake KyDrive relay to KyIdentity's seen-heads API (KyIdentity docs/SEEN-HEADS.md) and to the
// seen-heads witness.
const ORIGIN = 'https://id.example.test';
// Sequence 1 of every log is its anchor (previous ''); entries start at 2.
const link = (sequence: number) => ({ sequence, previous: sequence > 1 ? 'h' + (sequence - 1) : '', record: 'r' + sequence });
const key = (pinned = false, new_log_required = false) => ({ fingerprint: pinned ? 'fp' : '', generation: 3, new_log_required });
const headOf = (log_index: number, sequence: number) => ({ log_index, log: `seen-${log_index}`, sequence, hash: 'h' + sequence });
const page = (log_index: number, sequences: number[], more: boolean, head: number | null, pinned = false) => ({
  log_index, log: `seen-${log_index}`, more, entries: sequences.map(n => ({ link: link(n), sealed: 's' + n, receipt_signature: 'sig' + n })),
  head: head === null ? null : headOf(log_index, head), record_key: key(pinned), reserve: ['evidence', 'hold'],
});
// gone is KyIdentity's S1 body for a 410 or 404: the head and the key, no entries.
const gone = (status: 404 | 410, head: ReturnType<typeof headOf>, k = key(true, true)) =>
  json({ error: status === 410 ? 'seen_heads_gap' : 'log_not_found', head, record_key: k, restore: null }, status);
const read = (pin: unknown = null, floor = 2) => JSON.stringify({ pin, floor });
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

// RESET_KEY is the key the fake WebAssembly signs a reset with ("record-key"), and RESET_FP its
// hex SHA-256 as KyIdentity serves a pinned key's fingerprint.
const RESET_KEY = 'cmVjb3JkLWtleQ==';
const RESET_FP = Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode('record-key'))), b => b.toString(16).padStart(2, '0')).join('');
let calls: { action: string; input: Record<string, unknown> }[];
type Sent = { url: string; init: { method: string; headers: Record<string, string>; body?: Uint8Array } };
let sent: Sent[];
let hashes: number;
let witness: { method: string; log: string; body?: unknown }[];
let witnessHead: number | null;
const bridge = { call: (action: string, input: Record<string, unknown>) => {
  calls.push({ action, input });
  if (input.Op === 'reset') return { signature: 'cmVzZXQtc2ln', record_key: RESET_KEY };
  return action === 'seenSign' ? { 'KyIdentity-Device-Key': 'dk', 'KyIdentity-Signature': 'ds' } : { signature: 'opsig', record_key: 'rk' };
} } as unknown as Bridge;
const relay = async (method: 'GET' | 'POST', log: string, body?: unknown) => {
  witness.push({ method, log, body });
  if (method === 'POST') { witnessHead = Math.max(witnessHead ?? 0, ...(body as { link: { sequence: number } }[]).map(r => r.link.sequence)); return json({ head: { log, sequence: witnessHead, hash: 'h' } }); }
  return witnessHead === null ? json({ error: 'Not found' }, 404) : json({ head: { log, sequence: witnessHead, hash: 'h' } });
};
// answer serves the relayed requests; the token route answers the token hash (403 without one).
let answer: (url: URL, init: Sent['init']) => Response = () => json({});
const serve = (a: typeof answer) => { answer = a; };
const request = (token: string | null) => async (method: string, path: string, body?: unknown, extra: Record<string, string> = {}) => {
  if (path === '/api/vault-seen-heads/token') { hashes++; return token ? json({ token_sha256: `${token}-hash`, sub: 'sub-1' }) : json({ error: 'Sign in again' }, 403); }
  const init = { method, headers: extra, body: body as Uint8Array | undefined };
  sent.push({ url: path, init });
  return answer(new URL(path, 'https://drive.example.test'), init);
};
const record = (token: string | null = 'tok', seenWitness = true) => new SeenRecord(bridge, ORIGIN, request(token), seenWitness ? relay : null);
const RELAY = '/api/vault-seen-heads';

beforeEach(() => { calls = []; sent = []; witness = []; witnessHead = null; hashes = 0; answer = () => json({}); });

describe('a 429 or 503 from KyIdentity', () => {
  let waits: number[];
  beforeEach(() => {
    waits = [];
    vi.spyOn(Math, 'random').mockReturnValue(0);
    vi.stubGlobal('setTimeout', (done: () => void, ms: number) => { waits.push(ms / 1000); done(); return 0; });
  });
  afterEach(() => { vi.unstubAllGlobals(); vi.restoreAllMocks(); });
  const busy = (after?: string) => new Response('{"error":"rate_limit_exceeded"}', { status: 429, headers: after ? { 'Retry-After': after } : {} });
  const empty = () => json(page(0, [], false, null));

  it('waits, signs the read again and goes on', async () => {
    let refused = 2;
    serve(() => refused-- > 0 ? busy() : empty());
    expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, logs: [] });
    expect(waits).toEqual([1, 2]);
    expect(sent.map(s => s.url)).toEqual(Array(3).fill(`${RELAY}?log=0&after=0`));
    expect(calls.filter(c => c.action === 'seenSign')).toHaveLength(3);
  });

  it('repeats a refused append once it may, and appends it only once', async () => {
    let refused = true;
    const stored: unknown[] = [];
    serve((_url, init) => {
      if (init.method === 'GET') return json(page(0, [1, 2], false, 2, true));
      if (refused) { refused = false; return busy('9'); }
      stored.push(init.body);
      return json({ receipt: { log: 'seen-0', link: link(3), signature: 'rs' }, head: headOf(0, 3) });
    });
    const r = record();
    await r.heads(read());
    expect(JSON.parse(await r.put(JSON.stringify({ log: 0, link: { link: link(3), sealed: 's3' }, generation: 3 })))).toEqual({ answer: 'ok' });
    expect(stored).toHaveLength(1);
    expect(waits).toEqual([9]); // longer than its own first wait, so KyIdentity's counts
  });

  it('gives up after five waits in one check, never longer than asked for by an absurd header', async () => {
    serve(() => busy('4000'));
    const r = record();
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(waits).toEqual([15, 15, 15, 15, 15]);
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(waits).toHaveLength(5);
  });

  it('repeats a refused pin even after a check used up its waits', async () => {
    serve(() => busy());
    const r = record();
    await r.heads(read());
    let refused = 2;
    const stored: unknown[] = [];
    serve((_url, init) => { if (refused-- > 0) return busy('3'); stored.push(init.body); return json({}); });
    await r.reportPin('0a-0b', 7, { log: 0, head: { log: 'seen-0', sequence: 3, hash: 'h3' } });
    expect(stored).toHaveLength(1);
    expect(waits.slice(5)).toEqual([3, 3]);
  });

  it('keeps waiting as long as answers come between, says when it gave up, and does not wait while nothing is saved', async () => {
    const gaveUp = vi.fn();
    let n = 0, saving = true;
    const r = new SeenRecord(bridge, ORIGIN, request('tok'), null, undefined, new Patience(undefined, () => saving, gaveUp));
    serve(() => ++n % 2 ? busy() : empty());
    for (let i = 0; i < 8; i++) await r.heads(read());
    expect(waits).toEqual(Array(8).fill(1));
    expect(gaveUp).not.toHaveBeenCalled();
    serve(() => busy());
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(gaveUp).toHaveBeenCalledTimes(1);
    saving = false;
    waits.length = 0;
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(waits).toEqual([]);
    expect(gaveUp).toHaveBeenCalledTimes(1);
  });

  it('ends a wait with the request it is for', async () => {
    vi.unstubAllGlobals();
    const stop = new AbortController(), wait = new Patience().paused(busy(), stop.signal);
    stop.abort(new Error('no longer needed'));
    await expect(wait).rejects.toThrow('no longer needed');
    await expect(new Patience().paused(busy(), stop.signal)).rejects.toThrow('no longer needed');
  });

  it('waits out a 503 too, also while KyDrive cannot name the token yet', async () => {
    let refused = 1, early = 1;
    serve(() => refused-- > 0 ? json({ error: 'temporarily_unavailable' }, 503) : empty());
    const ask = request('tok');
    const r = new SeenRecord(bridge, ORIGIN, (method, path, ...rest) =>
      path.endsWith('/token') && early-- > 0 ? Promise.resolve(json({}, 503)) : ask(method, path, ...rest), relay);
    expect(JSON.parse(await r.heads(read()))).toMatchObject({ available: true });
    expect(waits).toEqual([1, 1]);
  });

  it('asks for the token once after it changed, and waits no longer for that', async () => {
    let first = true, named = 0;
    serve(() => { if (first) { first = false; return json({ error: 'invalid_token' }, 401); } return busy(); });
    const ask = request('tok'), gaveUp = vi.fn();
    const r = new SeenRecord(bridge, ORIGIN, (method, path, ...rest) => { if (path.endsWith('/token')) named++; return ask(method, path, ...rest); }, relay, undefined,
      new Patience(undefined, undefined, gaveUp));
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(named).toBe(2); // at the start, and after the 401
    expect(waits).toEqual([1, 2, 4, 8, 15]);
    expect(gaveUp).toHaveBeenCalledTimes(1);
  });

  it('never appends twice when a 503 hides an append that was stored', async () => {
    const stored: number[] = [];
    serve((_url, init) => {
      if (init.method === 'GET') return json(page(0, [1, 2], false, 2, true));
      if (stored.length) return json({ error: 'precondition_failed' }, 412);
      stored.push(3);
      return json({}, 503);
    });
    const r = record();
    await r.heads(read());
    // The device reads the record again on this answer and finds its entry.
    expect(JSON.parse(await r.put(JSON.stringify({ log: 0, link: { link: link(3), sealed: 's3' }, generation: 3 })))).toEqual({ answer: 'precondition_failed' });
    expect(stored).toEqual([3]);
  });

  it('stops repeating a minute after the first such answer, however slow the answers are', async () => {
    let now = 0;
    vi.spyOn(Date, 'now').mockImplementation(() => now);
    serve(() => { now += 25_000; return busy(); });
    expect(JSON.parse(await record().heads(read()))).toEqual({ available: false });
    expect(waits).toEqual([1, 2, 4]); // refusals at 25, 50 and 75 s; the one at 100 s is past the minute
  });

  it('sends the last repeat a minute after the first refusal, however long the server asks to wait', async () => {
    let now = 0;
    vi.mocked(Math.random).mockReturnValue(1);
    vi.spyOn(Date, 'now').mockImplementation(() => now);
    vi.stubGlobal('setTimeout', (done: () => void, ms: number) => { waits.push(ms / 1000); now += ms; done(); return 0; });
    serve(() => busy('15'));
    expect(JSON.parse(await record().heads(read()))).toEqual({ available: false });
    expect(waits).toEqual([22.5, 22.5, 15]);
    expect(now).toBe(60_000);
    now = 0; // a limit's minute is over by then
    serve(() => now < 60_000 ? busy('15') : empty());
    expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true });
  });

  it('does not repeat any other refusal', async () => {
    for (const status of [400, 403, 404, 500, 502]) {
      serve(() => json({}, status));
      await record().heads(read());
    }
    expect(waits).toEqual([]);
  });

  it('spreads the waits of many browsers', async () => {
    vi.mocked(Math.random).mockReturnValue(0.5);
    let refused = true;
    serve(() => { if (refused) { refused = false; return busy(); } return empty(); });
    await record().heads(read());
    expect(waits).toEqual([1.25]);
  });
});

describe('seen-heads record', () => {
  it('is unavailable when KyDrive keeps no KyIdentity token, and relays nothing', async () => {
    serve(() => json({}));
    expect(JSON.parse(await record(null).heads(read()))).toEqual({ available: false });
    expect(sent).toEqual([]);
  });

  it('passes on that KyDrive takes nothing from a page this old, and keeps KyIdentity\'s own refusals', async () => {
    const old = json({ error: 'KyDrive was updated. Reload the page to go on.' }, 400);
    let updated = false;
    const seen = new SeenRecord(bridge, ORIGIN, async (method, path, body, extra) => updated ? old.clone() : request('tok')(method, path, body, extra), relay);
    serve(() => json({ error: 'bad' }, 400));
    expect(JSON.parse(await seen.heads(read()))).toEqual({ available: false });
    updated = true; // the page knows the token's hash by now
    await expect(seen.heads(read())).rejects.toThrow('Reload the page');
    await expect(new SeenRecord(bridge, ORIGIN, async () => old.clone(), relay).heads(read())).rejects.toThrow('Reload the page');
  });

  it('reads the head\'s log page by page from its anchor, through the relay, signed over the token hash, with the floor', async () => {
    serve(url => {
      const log = Number(url.searchParams.get('log')), after = Number(url.searchParams.get('after'));
      if (log === 0) return gone(410, headOf(2, 4), key()); // names the head's log
      return json(after === 0 ? page(2, [1, 2, 3], true, 4) : page(2, [4], false, 4));
    });
    const got = JSON.parse(await record().heads(read(null, 7)));
    expect(got).toEqual({ available: true, logs: [{ log: 2, links: [2, 3, 4].map(n => ({ link: link(n), sealed: 's' + n })) }], head: headOf(2, 4), record_key: key(), reserve: true });
    expect(sent.map(s => s.url)).toEqual(['0&after=0', '2&after=0', '2&after=3'].map(q => `${RELAY}?log=${q}`));
    for (const s of sent) expect(s.init.headers).toEqual({ 'KyDrive-Seen-Generation-Floor': '7', 'KyIdentity-Device-Key': 'dk', 'KyIdentity-Signature': 'ds' });
    // The page signs KyIdentity's URI over the hash KyDrive gave it, asked for once.
    expect(calls[0]).toMatchObject({ action: 'seenSign', input: { Origin: ORIGIN, Method: 'GET', Path: '/api/v1/drive/seen-heads?log=0&after=0', TokenSHA256: 'tok-hash', IfMatch: '' } });
    expect(calls[0].input).not.toHaveProperty('Token');
    expect(hashes).toBe(1);
  });

  it('follows a head into the next log, reading each from its anchor', async () => {
    serve(url => {
      const log = Number(url.searchParams.get('log'));
      return json(log === 0 ? { ...page(0, [2], false, null), head: headOf(1, 2) } : page(1, [1, 2], false, 2));
    });
    const got = JSON.parse(await record().heads(read({ log: 0, head: { log: 'seen-0', sequence: 2, hash: 'h2' } })));
    expect(got.logs.map((l: { log: number; links: unknown[] }) => [l.log, l.links.length])).toEqual([[0, 1], [1, 1]]);
    expect(sent.map(s => s.url)).toEqual(['0&after=0', '1&after=0'].map(q => `${RELAY}?log=${q}`));
  });

  it('reads an empty record and a log holding only its anchor', async () => {
    serve(() => json({ error: 'log_not_found' }, 404));
    expect(JSON.parse(await record().heads(read()))).toEqual({ available: true, logs: [], reserve: false });
    serve(() => json(page(3, [1], false, 1)));
    expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, logs: [{ log: 3, links: [] }], head: headOf(3, 1) });
  });

  it('hashes the token again and retries once when KyIdentity refuses it', async () => {
    serve(() => json({ error: 'invalid_token' }, 401));
    expect(JSON.parse(await record().heads(read()))).toEqual({ available: false });
    expect(sent.length).toBe(2);
    expect(hashes).toBe(2);
  });

  it('shares the token hash across a page\'s records, asks again after a 401 and forgets it at sign_in_again', async () => {
    serve(() => json(page(0, [1, 2], false, 2)));
    const token = { tokenSHA256: '', sub: '' };
    const shared = (t = 'tok') => new SeenRecord(bridge, ORIGIN, request(t), null, token);
    await shared().heads(read());
    await shared().heads(read());
    expect(hashes).toBe(1); // each check builds a new record, but the hash is asked for once
    expect(token).toEqual({ tokenSHA256: 'tok-hash', sub: 'sub-1' });
    // A refreshed token: KyIdentity refuses the old hash once, and every later record uses the new one.
    let refused = false;
    serve(url => url.pathname === RELAY && !refused ? (refused = true, json({ error: 'invalid_token' }, 401)) : json(page(0, [1, 2], false, 2)));
    await shared('tok2').heads(read());
    expect(hashes).toBe(2);
    expect(token.tokenSHA256).toBe('tok2-hash');
    // The sign-in ended: the shared hash is forgotten, so no later record signs with it.
    serve(() => json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403));
    await shared('tok2').heads(read());
    expect(token).toEqual({ tokenSHA256: '', sub: '' });
  });

  it('stops asking once KyDrive says the sign-in ended (sign_in_again), and relays nothing', async () => {
    const ended = async (method: string, path: string) => {
      if (path === '/api/vault-seen-heads/token') { hashes++; return json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403); }
      sent.push({ url: path, init: { method, headers: {} } });
      return json({});
    };
    const r = new SeenRecord(bridge, ORIGIN, ended, relay);
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(r.signInAgain).toBe(true);
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(JSON.parse(await r.put(JSON.stringify({ log: 0, link: { link: link(1), sealed: 's1' } })))).toEqual({ answer: '' });
    expect(hashes).toBe(1);
    expect(sent).toEqual([]);
  });

  it('takes a relayed sign_in_again as the end of the sign-in: no retry, nothing more sent', async () => {
    serve(() => json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403));
    const r = record();
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(r.signInAgain).toBe(true);
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(sent.length).toBe(1);
    expect(hashes).toBe(1);
  });

  it('forgets the record it read once the sign-in ends: no stale heads, receipts or checkpoint', async () => {
    let ended = false;
    serve(() => ended ? json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403) : json(page(0, [1, 2, 3], false, 3)));
    const r = record();
    expect(JSON.parse(await r.heads(read()))).toMatchObject({ available: true });
    ended = true;
    // The next read ends the sign-in; nothing read before it is answered from memory.
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(r.signInAgain).toBe(true);
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    // The witness gets none of the earlier read's receipts, and no checkpoint vouches for it.
    witnessHead = 1;
    expect(JSON.parse(await r.checkpoint(JSON.stringify('seen-0')))).toEqual({ available: false });
    expect(witness).toEqual([]);
    // Nothing is appended against the head read before.
    const before = sent.length;
    expect(JSON.parse(await r.put(JSON.stringify({ log: 0, link: { link: link(4), sealed: 's4' } })))).toEqual({ answer: '' });
    await r.reportPin('0123456789abcdef0123456789abcdef', 1, { log: 0, head: { log: 'seen-0', sequence: 3, hash: 'h3' } });
    expect(sent.length).toBe(before);
    expect(calls.filter(c => c.action === 'seenOp')).toEqual([]);
  });

  it('keeps an ordinary 403 apart from sign_in_again', async () => {
    const r = record(null);
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: false });
    expect(r.signInAgain).toBe(false);
  });

  it('reads without a seen-heads witness, whose checkpoint is then unavailable', async () => {
    serve(() => json(page(0, [2], false, 2)));
    const r = record('tok', false);
    expect(JSON.parse(await r.heads(read()))).toMatchObject({ available: true });
    expect(JSON.parse(await r.checkpoint(JSON.stringify('seen-0')))).toEqual({ available: false });
    expect(witness).toEqual([]);
  });

  it('gives a device served a gap no logs, with the head and key S1 carries', async () => {
    serve(() => gone(410, headOf(5, 1)));
    const pin = { log: 4, head: { log: 'seen-4', sequence: 7, hash: 'h7' } };
    expect(JSON.parse(await record().heads(read(pin)))).toEqual({ available: true, logs: [], gone: true, head: headOf(5, 1), record_key: key(true, true), reserve: false });
    expect(sent[0].url).toBe(`${RELAY}?log=4&after=6`);
    // Unpinned, the head's log answering 404 is gone too.
    sent = [];
    serve(url => url.searchParams.get('log') === '0' ? gone(410, headOf(2, 9)) : gone(404, headOf(2, 9)));
    expect(JSON.parse(await record().heads(read()))).toEqual({ available: true, logs: [], gone: true, head: headOf(2, 9), record_key: key(true, true), reserve: false });
    expect(sent.map(s => s.url)).toEqual(['0&after=0', '2&after=0'].map(q => `${RELAY}?log=${q}`));
  });

  it('reports the cancellation reserve only when every page read names both tiers', async () => {
    const without = (p: ReturnType<typeof page>, reserve?: unknown) => { const { reserve: _, ...rest } = p; return reserve === undefined ? rest : { ...rest, reserve }; };
    serve(() => json(page(0, [2], false, 2)));
    expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, reserve: true });
    serve(() => json(page(0, [], false, null)));
    expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, logs: [], reserve: true });
    // An older KyIdentity names no tiers, or not both: the device opens no vault (reserve_missing).
    for (const reserve of [undefined, ['evidence'], 'evidence,hold']) {
      serve(() => json(without(page(0, [2], false, 2), reserve)));
      expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, reserve: false });
      serve(() => json(without(page(0, [], false, null), reserve)));
      expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, logs: [], reserve: false });
    }
    // One page of two without the tiers is enough to refuse.
    serve(url => json(Number(url.searchParams.get('after')) === 0 ? page(0, [1, 2], true, 3) : without(page(0, [3], false, 3))));
    expect(JSON.parse(await record().heads(read()))).toMatchObject({ available: true, reserve: false });
  });

  it('forwards a new log\'s anchor receipt the witness missed, without handing the anchor to the device', async () => {
    // The witness POST after the anchor's append failed, so the witness has no log yet.
    serve(() => json(page(1, [1, 2, 3], false, 3)));
    const r = record();
    const got = JSON.parse(await r.heads(read()));
    expect(got.logs).toEqual([{ log: 1, links: [2, 3].map(n => ({ link: link(n), sealed: 's' + n })) }]);
    expect(sent[0].url).toBe(`${RELAY}?log=0&after=0`);
    expect(JSON.parse(await r.checkpoint(JSON.stringify('seen-1')))).toMatchObject({ available: true, checkpoint: { head: { sequence: 3 } } });
    expect(witness.filter(w => w.method === 'POST').map(w => (w.body as { link: { sequence: number } }[]).map(x => x.link.sequence))).toEqual([[1, 2, 3]]);
    // A device pinned at the log's first entry reads from the anchor too.
    sent = [];
    await record().heads(read({ log: 1, head: { log: 'seen-1', sequence: 2, hash: 'h2' } }));
    expect(sent[0].url).toBe(`${RELAY}?log=1&after=0`);
  });

  it('forwards the receipts the seen-heads witness lacks before asking for its checkpoint', async () => {
    serve(() => json(page(0, [2, 3, 4], false, 4)));
    const r = record();
    await r.heads(read());
    witnessHead = 2;
    const got = JSON.parse(await r.checkpoint(JSON.stringify('seen-0')));
    expect(witness.filter(w => w.method === 'POST').map(w => (w.body as { link: { sequence: number } }[]).map(x => x.link.sequence))).toEqual([[3, 4]]);
    expect(got).toMatchObject({ available: true, checkpoint: { head: { sequence: 4 } } });
    expect(witness.map(w => w.method)).toEqual(['GET', 'POST']); // the POST's answer is that checkpoint
  });

  it('asks for the checkpoint again when the seen-heads witness refuses the receipts', async () => {
    serve(() => json(page(0, [2, 3, 4], false, 4)));
    const asked: string[] = [];
    const r = new SeenRecord(bridge, ORIGIN, request('tok'), async (method, log) => {
      asked.push(method);
      return method === 'POST' ? json({ error: 'conflict' }, 409) : json({ head: { log, sequence: 2, hash: 'other' } });
    });
    await r.heads(read());
    expect(JSON.parse(await r.checkpoint(JSON.stringify('seen-0')))).toMatchObject({ available: true, checkpoint: { head: { sequence: 2, hash: 'other' } } });
    expect(asked).toEqual(['GET', 'POST', 'GET']);
  });

  it('says whether the witness still holds the head it gave, and takes no answer for no', async () => {
    serve(() => json(page(0, [2, 3, 4], false, 4)));
    let answer: () => Promise<Response>;
    const at = (sequence: number, restored_ms?: number) => async () => json({ head: { log: 'seen-0', sequence, hash: 'h' + sequence }, restored_ms }), none = async () => json({ error: 'Not found' }, 404);
    const r = new SeenRecord(bridge, ORIGIN, request('tok'), () => answer());
    expect(await r.unmoved()).toBe(true); // the device compared none
    for (const [given, now, want] of [[at(4), at(4), true], [at(4), at(5), false], [at(4), none, false], [none, none, true], [none, at(1), false],
      [at(4), at(4, 7), false], [at(4, 7), at(4, 7), true], [at(4, 7), at(4, 8), false], // restored meanwhile, or before
      [at(4), async () => json({}, 503), false], [at(4), async () => { throw new TypeError('network'); }, false]] as const) {
      answer = given;
      await r.checkpoint(JSON.stringify('seen-0'));
      answer = now;
      expect(await r.unmoved()).toBe(want);
    }
  });

  it('appends on the head it read at the generation it was given, offering the record key until one is pinned, and forwards the receipt', async () => {
    let status = 412;
    serve((_url, init) => {
      if (init.method !== 'PUT') return json(page(0, [2], false, 2));
      return status === 412 ? json({ error: 'moved' }, 412) : json({ receipt: { log: 'seen-0', link: link(3), signature: 'rs' }, head: headOf(0, 3) });
    });
    const r = record(), write = (n: number) => JSON.stringify({ log: 0, link: { link: link(n), sealed: 's' + n }, generation: 4 });
    await r.heads(read());
    expect(JSON.parse(await r.put(write(3)))).toEqual({ answer: 'precondition_failed' });
    status = 200;
    expect(JSON.parse(await r.put(write(3)))).toEqual({ answer: 'ok' });
    const puts = sent.filter(s => s.init.method === 'PUT');
    expect(puts[1].init.headers['If-Match']).toBe('h2');
    expect(puts[1].init.headers).not.toHaveProperty('KyDrive-Seen-Generation-Floor');
    expect(JSON.parse(new TextDecoder().decode(puts[1].init.body!))).toMatchObject({ log_index: 0, signature: 'opsig', record_key: 'rk' });
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'append', Origin: ORIGIN, Sub: 'sub-1', Generation: 4, Fields: ['0', '3', 'h2', 'r3'] } });
    expect(witness.at(-1)).toMatchObject({ method: 'POST', log: 'seen-0' });
    await r.put(write(4));
    const third = sent.filter(s => s.init.method === 'PUT')[2];
    expect(third.init.headers['If-Match']).toBe('h3');
    expect(JSON.parse(new TextDecoder().decode(third.init.body!))).not.toHaveProperty('record_key');
  });

  it('starts a log with its anchor on the served head, then the first entry on the anchor', async () => {
    const anchor = { link: { sequence: 1, previous: '', record: 'ra' }, sealed: 'sa' };
    const first = { link: { sequence: 2, previous: 'anchor-hash', record: 'r2' }, sealed: 's2' };
    serve((_url, init) => {
      if (init.method !== 'PUT') return gone(410, headOf(0, 9));
      const body = JSON.parse(new TextDecoder().decode(init.body!)) as { link: { sequence: number } };
      const head = body.link.sequence === 1 ? { log_index: 1, log: 'seen-1', sequence: 1, hash: 'anchor-hash' } : { log_index: 1, log: 'seen-1', sequence: 2, hash: 'h2' };
      return json({ receipt: { log: 'seen-1', link: body.link, signature: 'rs' }, head });
    });
    const r = record();
    await r.heads(read());
    expect(JSON.parse(await r.put(JSON.stringify({ log: 1, link: first, anchor, generation: 3 })))).toEqual({ answer: 'ok' });
    const puts = sent.filter(s => s.init.method === 'PUT');
    expect(puts.map(p => p.init.headers['If-Match'])).toEqual(['h9', 'anchor-hash']);
    expect(puts.map(p => (JSON.parse(new TextDecoder().decode(p.init.body!)) as { link: { sequence: number } }).link.sequence)).toEqual([1, 2]);
    expect(calls.filter(c => c.action === 'seenOp').map(c => c.input.Fields)).toEqual([['1', '1', '-', 'ra'], ['1', '2', 'anchor-hash', 'r2']]);
    expect(witness.filter(w => w.method === 'POST').length).toBe(2);
  });

  it('resumes a start that stopped after its anchor, and stops at a refused anchor', async () => {
    const anchor = { link: { sequence: 1, previous: '', record: 'ra' }, sealed: 'sa' };
    const first = { link: { sequence: 2, previous: 'h1', record: 'r2' }, sealed: 's2' };
    let put = () => json({ receipt: { log: 'h1', link: first.link, signature: 'rs' }, head: { ...headOf(1, 2), log: 'h1' } });
    // The head is exactly the anchor: log 1, sequence 1, and its hash as both log ID and hash.
    serve((_url, init) => init.method !== 'PUT' ? json({ ...page(1, [], false, null), log: 'h1', head: { log_index: 1, log: 'h1', sequence: 1, hash: 'h1' } }) : put());
    const r = record();
    await r.heads(read());
    // The head is the anchor (h1): only the first entry is appended.
    expect(JSON.parse(await r.put(JSON.stringify({ log: 1, link: first, anchor, generation: 3 })))).toEqual({ answer: 'ok' });
    expect(sent.filter(s => s.init.method === 'PUT').map(s => s.init.headers['If-Match'])).toEqual(['h1']);
    // A refused anchor whose re-read does not show that exact anchor appends nothing more.
    sent = [];
    put = () => json({ error: 'moved' }, 412);
    serve((_url, init) => init.method !== 'PUT' ? gone(410, headOf(0, 9)) : put());
    const s2 = record();
    await s2.heads(read());
    expect(JSON.parse(await s2.put(JSON.stringify({ log: 1, link: first, anchor, generation: 3 })))).toEqual({ answer: 'precondition_failed' });
    expect(sent.filter(s => s.init.method === 'PUT').length).toBe(1);
  });

  it('answers refused to 403 record_key_refused, and no answer to any other 403', async () => {
    let body: unknown = { error: 'record_key_refused' };
    serve((_url, init) => init.method !== 'PUT' ? json(page(0, [2], false, 2)) : json(body, 403));
    const r = record(), write = JSON.stringify({ log: 0, link: { link: link(3), sealed: 's3' }, generation: 2 });
    await r.heads(read());
    expect(JSON.parse(await r.put(write))).toEqual({ answer: 'refused' });
    body = { error: 'Sign in again' };
    expect(JSON.parse(await r.put(write))).toEqual({ answer: '' });
  });

  // KyIdentity's append rules (internal/store/seen_heads.go SeenHeadsAppend): If-Match is the head's
  // hash (64 zeros with none), and a log starts only at sequence 1, its anchor, whose hash is the log ID.
  const kyIdentity = () => {
    type Link = { sequence: number; previous: string; record: string };
    const stored: { link: Link; sealed: string }[] = [];
    const hash = (l: Link) => l.sequence === 1 ? 'A' : 'h' + l.sequence;
    let drop = 0; // answers to lose after appending
    const state = { stored, loseNext: () => { drop++; } };
    serve((_url, init) => {
      const last = stored.at(-1)?.link, head = last ? { log_index: 0, log: 'A', sequence: last.sequence, hash: hash(last) } : null;
      if (init.method !== 'PUT') return json({ ...page(0, [], false, null), entries: stored.map(e => ({ ...e, receipt_signature: 'sig' })), head });
      const b = JSON.parse(new TextDecoder().decode(init.body!)) as { log_index: number; link: Link; sealed: string };
      const ok = init.headers['If-Match'] === (head?.hash ?? '0'.repeat(64)) && b.log_index === 0 &&
        (last ? b.link.sequence === last.sequence + 1 && b.link.previous === hash(last) : b.link.sequence === 1 && b.link.previous === '');
      if (!ok) return json({ error: 'precondition_failed' }, 412);
      stored.push({ link: b.link, sealed: b.sealed });
      if (drop) { drop--; throw new TypeError('network'); }
      return json({ receipt: { log: 'A', link: b.link, signature: 'rs' }, head: { log_index: 0, log: 'A', sequence: b.link.sequence, hash: hash(b.link) } });
    });
    return state;
  };
  const kyAnchor = { link: { sequence: 1, previous: '', record: 'ra' }, sealed: 'sa' };
  const first = JSON.stringify({ log: 0, link: { link: { sequence: 2, previous: 'A', record: 'r2' }, sealed: 's2' }, anchor: kyAnchor, generation: 3 });

  it('starts a log with its anchor at sequence 1, then appends the first entry on it', async () => {
    const k = kyIdentity(), r = record();
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: true, logs: [], record_key: key(), reserve: true });
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'ok' });
    expect(k.stored.map(e => e.link.sequence)).toEqual([1, 2]);
    const puts = sent.filter(s => s.init.method === 'PUT');
    expect(puts.map(p => p.init.headers['If-Match'])).toEqual(['0'.repeat(64), 'A']);
    // The anchor offers the record key KyIdentity pins; the entry after it does not.
    expect(puts.map(p => 'record_key' in JSON.parse(new TextDecoder().decode(p.init.body!)))).toEqual([true, false]);
    expect(calls.filter(c => c.action === 'seenOp').map(c => (c.input as { Fields: string[] }).Fields)).toEqual([['0', '1', '-', 'ra'], ['0', '2', 'A', 'r2']]);
    // Both receipts reach the witness, whose log starts at the anchor.
    expect(witness.filter(w => w.method === 'POST').map(w => (w.body as { link: { sequence: number } }[])[0].link.sequence)).toEqual([1, 2]);
    // A read from the log's start shows the entry, not the anchor.
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: true, logs: [{ log: 0, links: [{ link: { sequence: 2, previous: 'A', record: 'r2' }, sealed: 's2' }] }],
      head: { log_index: 0, log: 'A', sequence: 2, hash: 'h2' }, record_key: key(), reserve: true });
  });

  it('after a start that stopped at its anchor, appends only the entry on it', async () => {
    const k = kyIdentity(), r = record();
    await r.heads(read());
    k.loseNext();
    expect(JSON.parse(await r.put(first))).toEqual({ answer: '' });
    expect(k.stored.map(e => e.link.sequence)).toEqual([1]);
    // The anchor alone holds no entry: the log is served empty, the head at its anchor.
    expect(JSON.parse(await r.heads(read()))).toEqual({ available: true, logs: [{ log: 0, links: [] }], head: { log_index: 0, log: 'A', sequence: 1, hash: 'A' },
      record_key: key(), reserve: true });
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'ok' });
    expect(k.stored.map(e => e.link.sequence)).toEqual([1, 2]);
  });

  // Hostile or raced heads around the anchor: each ends in a refusal (precondition_failed) or one
  // bounded retry, never in an entry appended on an anchor this write did not carry.
  const puts = () => sent.filter(s => s.init.method === 'PUT').map(p => JSON.parse(new TextDecoder().decode(p.init.body!)) as { log_index: number; link: { sequence: number } });

  it('takes another device\'s exact anchor after a 412, re-reading once, then appends the entry', async () => {
    const k = kyIdentity(), r = record();
    await r.heads(read());
    k.stored.push(kyAnchor); // another device started the log since this read
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'ok' });
    expect(puts().map(p => p.link.sequence)).toEqual([1, 2]);
    expect(sent.filter(s => s.init.method !== 'PUT').length).toBe(2); // the read, and one re-read
    expect(k.stored.map(e => e.link.sequence)).toEqual([1, 2]);
  });

  it('refuses a write whose anchor is not the one the log holds (another key\'s anchor)', async () => {
    const k = kyIdentity(), r = record();
    await r.heads(read());
    k.loseNext();
    await r.put(first); // the log now holds anchor A alone
    sent = [];
    const other = JSON.stringify({ log: 0, link: { link: { sequence: 2, previous: 'B', record: 'r2' }, sealed: 's2' }, anchor: kyAnchor, generation: 3 });
    expect(JSON.parse(await r.put(other))).toEqual({ answer: 'precondition_failed' });
    expect(puts().map(p => p.link.sequence)).toEqual([1]); // the anchor tried once, the entry never
    expect(k.stored.map(e => e.link.sequence)).toEqual([1]);
  });

  it('refuses a write that starts another log than the one at the anchor', async () => {
    const k = kyIdentity(), r = record();
    await r.heads(read());
    k.loseNext();
    await r.put(first);
    sent = [];
    const log1 = JSON.stringify({ log: 1, link: { link: { sequence: 2, previous: 'A', record: 'r2' }, sealed: 's2' }, anchor: kyAnchor, generation: 3 });
    expect(JSON.parse(await r.put(log1))).toEqual({ answer: 'precondition_failed' });
    expect(puts().map(p => [p.log_index, p.link.sequence])).toEqual([[1, 1]]);
    expect(k.stored.map(e => e.link.sequence)).toEqual([1]);
  });

  it('does not take a head past the anchor whose hash names it for the anchor', async () => {
    // A hostile head: the anchor's hash, but at sequence 2. The bare hash matches; the shortcut must not.
    serve((_url, init) => init.method === 'PUT' ? json({ error: 'precondition_failed' }, 412)
      : json({ ...page(0, [], false, null), log: 'A', head: { log_index: 0, log: 'A', sequence: 2, hash: 'A' } }));
    const r = record();
    await r.heads(read());
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'precondition_failed' });
    expect(puts().map(p => p.link.sequence)).toEqual([1]);
    expect(sent.filter(s => s.init.method !== 'PUT').length).toBe(2); // the read, and one re-read: no loop
  });

  it('answers full to 409 seen_heads_full, keeping its scope, and no answer to any other 409', async () => {
    let body: unknown = { error: 'seen_heads_full', message: 'The record has reached its limit.' };
    serve((_url, init) => init.method !== 'PUT' ? json(page(0, [2], false, 2)) : json(body, 409));
    const r = record(), write = JSON.stringify({ log: 0, link: { link: link(3), sealed: 's3' }, generation: 3 });
    await r.heads(read());
    expect(JSON.parse(await r.put(write))).toEqual({ answer: 'full' });
    expect(r.full).toBe('account');
    body = { error: 'seen_heads_full', scope: 'instance' };
    expect(JSON.parse(await r.put(write))).toEqual({ answer: 'full' });
    expect(r.full).toBe('instance');
    // Nothing was appended, so the head the next append names is unchanged.
    expect(sent.filter(s => s.init.method === 'PUT').map(s => s.init.headers['If-Match'])).toEqual(['h2', 'h2']);
    body = { error: 'conflict' };
    expect(JSON.parse(await r.put(write))).toEqual({ answer: '' });
  });

  it('claims the cancellation reserve only when asked, signing its tier, and reads a refused claim as no answer', async () => {
    let status = 400;
    serve((_url, init) => {
      if (init.method !== 'PUT') return json(page(0, [2], false, 2));
      return status === 400 ? json({ error: 'invalid_request' }, 400) : status === 409 ? json({ error: 'seen_heads_full', scope: 'account' }, 409)
        : json({ receipt: { log: 'seen-0', link: link(3), signature: 'rs' }, head: headOf(0, 3) });
    });
    const r = record(), write = (reserve?: string) => JSON.stringify({ log: 0, link: { link: link(3), sealed: 's3' }, generation: 3, ...(reserve && { reserve }) });
    await r.heads(read());
    // A KyIdentity without the reserve refuses the field: nothing was appended.
    expect(JSON.parse(await r.put(write('evidence')))).toEqual({ answer: '' });
    status = 409;
    expect(JSON.parse(await r.put(write('evidence')))).toEqual({ answer: 'full' });
    status = 200;
    expect(JSON.parse(await r.put(write('hold')))).toEqual({ answer: 'ok' });
    await r.put(write('bogus'));
    const bodies = sent.filter(s => s.init.method === 'PUT').map(s => JSON.parse(new TextDecoder().decode(s.init.body!)) as Record<string, unknown>);
    expect(bodies.map(b => b.reserve)).toEqual(['evidence', 'evidence', 'hold', undefined]);
    const ops = calls.filter(c => c.action === 'seenOp').map(c => (c.input as { Fields: string[] }).Fields);
    expect(ops).toEqual([['0', '3', 'h2', 'r3', 'evidence'], ['0', '3', 'h2', 'r3', 'evidence'], ['0', '3', 'h2', 'r3', 'hold'], ['0', '3', 'h2', 'r3']]);
  });

  it('claims the same reserve tier for the anchor of a log the write starts', async () => {
    const anchor = { link: { sequence: 1, previous: '', record: 'ra' }, sealed: 'sa' };
    const first = { link: { sequence: 2, previous: 'h1', record: 'r2' }, sealed: 's2' };
    serve((_url, init) => {
      if (init.method !== 'PUT') return json(page(0, [512], false, 513));
      const body = JSON.parse(new TextDecoder().decode(init.body!)) as { link: { sequence: number } };
      return json({ receipt: { log: 'seen-1', link: body.link, signature: 'rs' }, head: headOf(1, body.link.sequence) });
    });
    const r = record();
    await r.heads(read());
    expect(JSON.parse(await r.put(JSON.stringify({ log: 1, link: first, anchor, generation: 3, reserve: 'hold' })))).toEqual({ answer: 'ok' });
    const bodies = sent.filter(s => s.init.method === 'PUT').map(s => JSON.parse(new TextDecoder().decode(s.init.body!)) as { reserve?: string; link: { sequence: number } });
    expect(bodies.map(b => [b.link.sequence, b.reserve])).toEqual([[1, 'hold'], [2, 'hold']]);
    expect(calls.filter(c => c.action === 'seenOp').map(c => (c.input as { Fields: string[] }).Fields.at(-1))).toEqual(['hold', 'hold']);
  });

  it('reports a pin under the device ID with its counter, at the served generation', async () => {
    serve(url => url.searchParams.has('log') ? json(page(2, [9], false, 9)) : json({}));
    const r = record();
    await r.heads(read());
    sent = []; calls = [];
    await r.reportPin('0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0', 5, { log: 2, head: { log: 'seen-2', sequence: 9, hash: 'h9' } });
    expect(sent[0].url).toBe(`${RELAY}/pins/0f1e2d3c4b5a69788796a5b4c3d2e1f0`);
    expect(calls[0]).toMatchObject({ action: 'seenOp' });
    expect(calls[1]).toMatchObject({ action: 'seenSign', input: { Method: 'PUT', Path: '/api/v1/drive/seen-heads/pins/0f1e2d3c4b5a69788796a5b4c3d2e1f0' } });
    expect(JSON.parse(new TextDecoder().decode(sent[0].init.body!))).toEqual({ counter: 5, log_index: 2, sequence: 9, signature: 'opsig' });
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'pin', Generation: 3, Fields: ['0f1e2d3c4b5a69788796a5b4c3d2e1f0', '5', '2', '9'] } });
  });
});

describe('record reset', () => {
  const served = (fingerprint: string, generation: number) => ({ ...page(0, [], false, null), record_key: { fingerprint, generation, new_log_required: false } });

  it('signs the reset that keeps this key after a live read, at the served generation plus one, with the floor sent', async () => {
    serve(() => json(served(RESET_FP, 7)));
    expect(await record().resetOp(5)).toEqual({ new_key: RESET_KEY, signature: 'cmVzZXQtc2ln' });
    expect(sent.map(s => s.url)).toEqual([`${RELAY}?log=0&after=0`]);
    expect(sent[0].init.headers['KyDrive-Seen-Generation-Floor']).toBe('5');
    // No field from the page: the WebAssembly names the key's own fingerprint.
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'reset', Origin: ORIGIN, Sub: 'sub-1', Generation: 8, Fields: [] } });
    // Nothing is sent to KyIdentity's reset: only its page, under the owner's session, may.
    expect(sent.some(s => s.init.method !== 'GET')).toBe(false);
  });

  it('reads the key from a compacted log\'s answer too (S1)', async () => {
    serve(() => gone(410, headOf(3, 1), { fingerprint: RESET_FP, generation: 9, new_log_required: true }));
    await record().resetOp(0);
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'reset', Generation: 10 } });
  });

  it('refuses a record held by another key, an empty record, one it cannot read and a generation below the floor', async () => {
    serve(() => json(served('0'.repeat(64), 7)));
    await expect(record().resetOp(0)).rejects.toThrow(RESET_OTHER_KEY);
    serve(() => json(served('', 1)));
    await expect(record().resetOp(0)).rejects.toThrow(RESET_NOTHING);
    serve(() => json({}, 500));
    await expect(record().resetOp(0)).rejects.toThrow(RESET_UNREADABLE);
    await expect(record(null).resetOp(0)).rejects.toThrow(RESET_UNREADABLE);
    calls = [];
    serve(() => json(served(RESET_FP, 4)));
    await expect(record().resetOp(6)).rejects.toThrow(RESET_UNREADABLE);
    expect(calls.filter(c => c.action === 'seenOp')).toEqual([]);
  });
});

describe('vault config', () => {
  it('keeps the rollback trust the server sends, and only well-formed fields', () => {
    const base = { enabled: true, witness_key: 'wk', origin: 'https://drive.example.test' };
    expect(vaultConfigFrom({ ...base, deployment: 'd1', notice_keys: ['nk'], seen_witness_key: 'sk', identity_origin: ORIGIN }))
      .toEqual({ ...base, deployment: 'd1', notice_keys: ['nk'], seen_witness_key: 'sk', identity_origin: ORIGIN, people_folders: false });
    expect(vaultConfigFrom({ ...base, deployment: 1, notice_keys: [1], seen_witness_key: '', identity_origin: null }))
      .toEqual({ ...base, deployment: undefined, notice_keys: undefined, seen_witness_key: undefined, identity_origin: undefined, people_folders: false });
    expect(vaultConfigFrom({ ...base, people_folders: true })?.people_folders).toBe(true);
    expect(vaultConfigFrom({ ...base, enabled: false })).toBeNull();
    expect(vaultConfigFrom({ ...base, witness_key: '' })).toBeNull();
  });
});
