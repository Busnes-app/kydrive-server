import { beforeEach, describe, expect, it } from 'vitest';
import { SeenRecord } from './seen';
import { vaultConfigFrom } from './client';
import type { Bridge } from './bridge';

// A fake KyDrive relay to KyIdentity's seen-heads API (KyIdentity docs/SEEN-HEADS.md) and to the
// seen-heads witness.
const ORIGIN = 'https://id.example.test';
const link = (sequence: number) => ({ sequence, previous: sequence > 1 ? 'p' + (sequence - 1) : '', record: 'r' + sequence });
const page = (log_index: number, sequences: number[], more: boolean, head: number | null, pinned = false) => ({
  log_index, log: `seen-${log_index}`, more, entries: sequences.map(n => ({ link: link(n), sealed: 's' + n, receipt_signature: 'sig' + n })),
  head: head === null ? null : { log_index, log: `seen-${log_index}`, sequence: head, hash: 'h' + head },
  record_key: { fingerprint: pinned ? 'fp' : '', generation: 3, new_log_required: false }, reserve: ['evidence', 'hold'],
});
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

let calls: { action: string; input: Record<string, unknown> }[];
type Sent = { url: string; init: { method: string; headers: Record<string, string>; body?: Uint8Array } };
let sent: Sent[];
let hashes: number;
let witness: { method: string; log: string; body?: unknown }[];
let witnessHead: number | null;
const bridge = { call: (action: string, input: Record<string, unknown>) => {
  calls.push({ action, input });
  return action === 'seenSign' ? { 'KyIdentity-Device-Key': 'dk', 'KyIdentity-Signature': 'ds' } : { signature: 'opsig', record_key: 'rk' };
} } as unknown as Bridge;
const relay = async (method: 'GET' | 'POST', log: string, body?: unknown) => {
  witness.push({ method, log, body });
  if (method === 'POST') { witnessHead = Math.max(witnessHead ?? 0, ...(body as { link: { sequence: number } }[]).map(r => r.link.sequence)); return json({}); }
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

describe('seen-heads record', () => {
  it('is unavailable when KyDrive keeps no KyIdentity token, and relays nothing', async () => {
    serve(() => json({}));
    expect(JSON.parse(await record(null).heads('null'))).toEqual({ available: false });
    expect(sent).toEqual([]);
  });

  it('reads the newest log page by page through the relay, signed over the token hash', async () => {
    serve(url => {
      const log = Number(url.searchParams.get('log')), after = Number(url.searchParams.get('after'));
      if (log === 0) return json({ error: 'compacted' }, 410);
      if (log === 1) return json({ ...page(1, [], false, null), head: { log_index: 2, log: 'seen-2', sequence: 3, hash: 'h3' } }); // names a newer log
      return json(after === 0 ? page(2, [1, 2], true, 3) : page(2, [3], false, 3));
    });
    const got = JSON.parse(await record().heads('null'));
    // Sequence 1 is the log's anchor, not an entry the device verifies.
    expect(got).toEqual({ available: true, logs: [{ log: 2, links: [2, 3].map(n => ({ link: link(n), sealed: 's' + n })) }], reserve: true });
    expect(sent.map(s => s.url)).toEqual(['0&after=0', '1&after=0', '2&after=0', '2&after=2'].map(q => `${RELAY}?log=${q}`));
    for (const s of sent) expect(s.init.headers).toEqual({ 'KyIdentity-Device-Key': 'dk', 'KyIdentity-Signature': 'ds' });
    // The page signs KyIdentity's URI over the hash KyDrive gave it, asked for once.
    expect(calls[0]).toMatchObject({ action: 'seenSign', input: { Origin: ORIGIN, Method: 'GET', Path: '/api/v1/drive/seen-heads?log=0&after=0', TokenSHA256: 'tok-hash', IfMatch: '' } });
    expect(calls[0].input).not.toHaveProperty('Token');
    expect(hashes).toBe(1);
  });

  it('hashes the token again and retries once when KyIdentity refuses it', async () => {
    serve(() => json({ error: 'invalid_token' }, 401));
    expect(JSON.parse(await record().heads('null'))).toEqual({ available: false });
    expect(sent.length).toBe(2);
    expect(hashes).toBe(2);
  });

  it('shares the token hash across a page\'s records, asks again after a 401 and forgets it at sign_in_again', async () => {
    serve(() => json(page(0, [1, 2], false, 2)));
    const token = { tokenSHA256: '', sub: '' };
    const shared = (t = 'tok') => new SeenRecord(bridge, ORIGIN, request(t), null, token);
    await shared().heads('null');
    await shared().heads('null');
    expect(hashes).toBe(1); // each check builds a new record, but the hash is asked for once
    expect(token).toEqual({ tokenSHA256: 'tok-hash', sub: 'sub-1' });
    // A refreshed token: KyIdentity refuses the old hash once, and every later record uses the new one.
    let refused = false;
    serve(url => url.pathname === RELAY && !refused ? (refused = true, json({ error: 'invalid_token' }, 401)) : json(page(0, [1, 2], false, 2)));
    await shared('tok2').heads('null');
    expect(hashes).toBe(2);
    expect(token.tokenSHA256).toBe('tok2-hash');
    // The sign-in ended: the shared hash is forgotten, so no later record signs with it.
    serve(() => json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403));
    await shared('tok2').heads('null');
    expect(token).toEqual({ tokenSHA256: '', sub: '' });
  });

  it('stops asking once KyDrive says the sign-in ended (sign_in_again), and relays nothing', async () => {
    const ended = async (method: string, path: string) => {
      if (path === '/api/vault-seen-heads/token') { hashes++; return json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403); }
      sent.push({ url: path, init: { method, headers: {} } });
      return json({});
    };
    const r = new SeenRecord(bridge, ORIGIN, ended, relay);
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
    expect(r.signInAgain).toBe(true);
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
    expect(JSON.parse(await r.put(JSON.stringify({ log: 0, link: { link: link(1), sealed: 's1' } })))).toEqual({ answer: '' });
    expect(hashes).toBe(1);
    expect(sent).toEqual([]);
  });

  it('takes a relayed sign_in_again as the end of the sign-in: no retry, nothing more sent', async () => {
    serve(() => json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403));
    const r = record();
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
    expect(r.signInAgain).toBe(true);
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
    expect(sent.length).toBe(1);
    expect(hashes).toBe(1);
  });

  it('forgets the record it read once the sign-in ends: no stale heads, receipts or checkpoint', async () => {
    let ended = false;
    serve(() => ended ? json({ error: 'Your sign-in ended', code: 'sign_in_again' }, 403) : json(page(0, [1, 2, 3], false, 3)));
    const r = record();
    expect(JSON.parse(await r.heads('null'))).toMatchObject({ available: true });
    ended = true;
    // The next read ends the sign-in; nothing read before it is answered from memory.
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
    expect(r.signInAgain).toBe(true);
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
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
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: false });
    expect(r.signInAgain).toBe(false);
  });

  it('reads without a seen-heads witness, whose checkpoint is then unavailable', async () => {
    serve(() => json(page(0, [1], false, 1)));
    const r = record('tok', false);
    expect(JSON.parse(await r.heads('null'))).toMatchObject({ available: true });
    expect(JSON.parse(await r.checkpoint(JSON.stringify('seen-0')))).toEqual({ available: false });
    expect(witness).toEqual([]);
  });

  it('gives a pinned device served a gap no logs, which the device refuses', async () => {
    serve(() => json({ error: 'gone' }, 410));
    expect(JSON.parse(await record().heads(JSON.stringify({ log: 4, head: { log: 'seen-4', sequence: 7, hash: 'h7' } })))).toEqual({ available: true, logs: [], reserve: false });
    expect(sent[0].url).toBe(`${RELAY}?log=4&after=6`);
  });

  it('reports the cancellation reserve only when every page read names both tiers', async () => {
    const without = (p: ReturnType<typeof page>, reserve?: unknown) => { const { reserve: _, ...rest } = p; return reserve === undefined ? rest : { ...rest, reserve }; };
    serve(() => json(page(0, [1], false, 1)));
    expect(JSON.parse(await record().heads('null'))).toMatchObject({ available: true, reserve: true });
    serve(() => json(page(0, [], false, null)));
    expect(JSON.parse(await record().heads('null'))).toEqual({ available: true, logs: [], reserve: true });
    // An older KyIdentity names no tiers, or not both: the device opens no vault (reserve_missing).
    for (const reserve of [undefined, ['evidence'], 'evidence,hold']) {
      serve(() => json(without(page(0, [1], false, 1), reserve)));
      expect(JSON.parse(await record().heads('null'))).toMatchObject({ available: true, reserve: false });
      serve(() => json(without(page(0, [], false, null), reserve)));
      expect(JSON.parse(await record().heads('null'))).toEqual({ available: true, logs: [], reserve: false });
    }
    // One page of two without the tiers is enough to refuse.
    serve(url => json(Number(url.searchParams.get('after')) === 0 ? page(0, [1], true, 2) : without(page(0, [2], false, 2))));
    expect(JSON.parse(await record().heads('null'))).toMatchObject({ available: true, reserve: false });
  });

  it('forwards the receipts the seen-heads witness lacks before asking for its checkpoint', async () => {
    serve(() => json(page(0, [1, 2, 3], false, 3)));
    const r = record();
    await r.heads('null');
    witnessHead = 1;
    const got = JSON.parse(await r.checkpoint(JSON.stringify('seen-0')));
    expect(witness.filter(w => w.method === 'POST').map(w => (w.body as { link: { sequence: number } }[]).map(x => x.link.sequence))).toEqual([[2, 3]]);
    expect(got).toMatchObject({ available: true, checkpoint: { head: { sequence: 3 } } });
  });

  it('appends on the head it read, offering the record key until one is pinned, and forwards the receipt', async () => {
    let status = 412;
    serve((_url, init) => {
      if (init.method !== 'PUT') return json(page(0, [1], false, 1));
      return status === 412 ? json({ error: 'moved' }, 412) : json({ receipt: { log: 'seen-0', link: link(2), signature: 'rs' }, head: { log_index: 0, log: 'seen-0', sequence: 2, hash: 'h2' } });
    });
    const r = record(), write = (n: number) => JSON.stringify({ log: 0, link: { link: link(n), sealed: 's' + n } });
    await r.heads('null');
    expect(JSON.parse(await r.put(write(2)))).toEqual({ answer: 'precondition_failed' });
    status = 200;
    expect(JSON.parse(await r.put(write(2)))).toEqual({ answer: 'ok' });
    const puts = sent.filter(s => s.init.method === 'PUT');
    expect(puts[1].init.headers['If-Match']).toBe('h1');
    expect(JSON.parse(new TextDecoder().decode(puts[1].init.body!))).toMatchObject({ log_index: 0, signature: 'opsig', record_key: 'rk' });
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'append', Origin: ORIGIN, Sub: 'sub-1', Generation: 3, Fields: ['0', '2', 'p1', 'r2'] } });
    expect(witness.at(-1)).toMatchObject({ method: 'POST', log: 'seen-0' });
    await r.put(write(3));
    const third = sent.filter(s => s.init.method === 'PUT')[2];
    expect(third.init.headers['If-Match']).toBe('h2');
    expect(JSON.parse(new TextDecoder().decode(third.init.body!))).not.toHaveProperty('record_key');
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
      if (drop) { drop--; return json({ error: 'temporarily_unavailable' }, 503); }
      return json({ receipt: { log: 'A', link: b.link, signature: 'rs' }, head: { log_index: 0, log: 'A', sequence: b.link.sequence, hash: hash(b.link) } });
    });
    return state;
  };
  const anchor = { link: { sequence: 1, previous: '', record: 'ra' }, sealed: 'sa' };
  const first = JSON.stringify({ log: 0, link: { link: { sequence: 2, previous: 'A', record: 'r2' }, sealed: 's2' }, anchor });

  it('starts a log with its anchor at sequence 1, then appends the first entry on it', async () => {
    const k = kyIdentity(), r = record();
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: true, logs: [], reserve: true });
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
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: true, logs: [{ log: 0, links: [{ link: { sequence: 2, previous: 'A', record: 'r2' }, sealed: 's2' }] }], reserve: true });
  });

  it('after a start that stopped at its anchor, appends only the entry on it', async () => {
    const k = kyIdentity(), r = record();
    await r.heads('null');
    k.loseNext();
    expect(JSON.parse(await r.put(first))).toEqual({ answer: '' });
    expect(k.stored.map(e => e.link.sequence)).toEqual([1]);
    // The anchor alone holds no entry.
    expect(JSON.parse(await r.heads('null'))).toEqual({ available: true, logs: [], reserve: true });
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'ok' });
    expect(k.stored.map(e => e.link.sequence)).toEqual([1, 2]);
  });

  // Hostile or raced heads around the anchor: each ends in a refusal (precondition_failed) or one
  // bounded retry, never in an entry appended on an anchor this write did not carry.
  const puts = () => sent.filter(s => s.init.method === 'PUT').map(p => JSON.parse(new TextDecoder().decode(p.init.body!)) as { log_index: number; link: { sequence: number } });

  it('takes another device\'s exact anchor after a 412, re-reading once, then appends the entry', async () => {
    const k = kyIdentity(), r = record();
    await r.heads('null');
    k.stored.push(anchor); // another device started the log since this read
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'ok' });
    expect(puts().map(p => p.link.sequence)).toEqual([1, 2]);
    expect(sent.filter(s => s.init.method !== 'PUT').length).toBe(2); // the read, and one re-read
    expect(k.stored.map(e => e.link.sequence)).toEqual([1, 2]);
  });

  it('refuses a write whose anchor is not the one the log holds (another key\'s anchor)', async () => {
    const k = kyIdentity(), r = record();
    await r.heads('null');
    k.loseNext();
    await r.put(first); // the log now holds anchor A alone
    sent = [];
    const other = JSON.stringify({ log: 0, link: { link: { sequence: 2, previous: 'B', record: 'r2' }, sealed: 's2' }, anchor });
    expect(JSON.parse(await r.put(other))).toEqual({ answer: 'precondition_failed' });
    expect(puts().map(p => p.link.sequence)).toEqual([1]); // the anchor tried once, the entry never
    expect(k.stored.map(e => e.link.sequence)).toEqual([1]);
  });

  it('refuses a write that starts another log than the one at the anchor', async () => {
    const k = kyIdentity(), r = record();
    await r.heads('null');
    k.loseNext();
    await r.put(first);
    sent = [];
    const log1 = JSON.stringify({ log: 1, link: { link: { sequence: 2, previous: 'A', record: 'r2' }, sealed: 's2' }, anchor });
    expect(JSON.parse(await r.put(log1))).toEqual({ answer: 'precondition_failed' });
    expect(puts().map(p => [p.log_index, p.link.sequence])).toEqual([[1, 1]]);
    expect(k.stored.map(e => e.link.sequence)).toEqual([1]);
  });

  it('does not take a head past the anchor whose hash names it for the anchor', async () => {
    // A hostile head: the anchor's hash, but at sequence 2. The bare hash matches; the shortcut must not.
    serve((_url, init) => init.method === 'PUT' ? json({ error: 'precondition_failed' }, 412)
      : json({ ...page(0, [], false, null), log: 'A', head: { log_index: 0, log: 'A', sequence: 2, hash: 'A' } }));
    const r = record();
    await r.heads('null');
    expect(JSON.parse(await r.put(first))).toEqual({ answer: 'precondition_failed' });
    expect(puts().map(p => p.link.sequence)).toEqual([1]);
    expect(sent.filter(s => s.init.method !== 'PUT').length).toBe(2); // the read, and one re-read: no loop
  });

  it('answers full to 409 seen_heads_full, keeping its scope, and no answer to any other 409', async () => {
    let body: unknown = { error: 'seen_heads_full', message: 'The record has reached its limit.' };
    serve((_url, init) => init.method !== 'PUT' ? json(page(0, [1], false, 1)) : json(body, 409));
    const r = record(), write = JSON.stringify({ log: 0, link: { link: link(2), sealed: 's2' } });
    await r.heads('null');
    expect(JSON.parse(await r.put(write))).toEqual({ answer: 'full' });
    expect(r.full).toBe('account');
    body = { error: 'seen_heads_full', scope: 'instance' };
    expect(JSON.parse(await r.put(write))).toEqual({ answer: 'full' });
    expect(r.full).toBe('instance');
    // Nothing was appended, so the head the next append names is unchanged.
    expect(sent.filter(s => s.init.method === 'PUT').map(s => s.init.headers['If-Match'])).toEqual(['h1', 'h1']);
    body = { error: 'conflict' };
    expect(JSON.parse(await r.put(write))).toEqual({ answer: '' });
  });

  it('claims the cancellation reserve only when asked, signing its tier, and reads a refused claim as no answer', async () => {
    let status = 400;
    serve((_url, init) => {
      if (init.method !== 'PUT') return json(page(0, [1], false, 1));
      return status === 400 ? json({ error: 'invalid_request' }, 400) : status === 409 ? json({ error: 'seen_heads_full', scope: 'account' }, 409)
        : json({ receipt: { log: 'seen-0', link: link(2), signature: 'rs' }, head: { log_index: 0, log: 'seen-0', sequence: 2, hash: 'h2' } });
    });
    const r = record(), write = (reserve?: string) => JSON.stringify({ log: 0, link: { link: link(2), sealed: 's2' }, ...(reserve && { reserve }) });
    await r.heads('null');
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
    expect(ops).toEqual([['0', '2', 'p1', 'r2', 'evidence'], ['0', '2', 'p1', 'r2', 'evidence'], ['0', '2', 'p1', 'r2', 'hold'], ['0', '2', 'p1', 'r2']]);
  });

  it('reports a pin under the device ID with its counter', async () => {
    serve(() => json({}));
    await record().reportPin('0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0', 5, { log: 2, head: { log: 'seen-2', sequence: 9, hash: 'h9' } });
    expect(sent[0].url).toBe(`${RELAY}/pins/0f1e2d3c4b5a69788796a5b4c3d2e1f0`);
    expect(calls[0]).toMatchObject({ action: 'seenOp' });
    expect(calls[1]).toMatchObject({ action: 'seenSign', input: { Method: 'PUT', Path: '/api/v1/drive/seen-heads/pins/0f1e2d3c4b5a69788796a5b4c3d2e1f0' } });
    expect(JSON.parse(new TextDecoder().decode(sent[0].init.body!))).toEqual({ counter: 5, log_index: 2, sequence: 9, signature: 'opsig' });
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'pin', Fields: ['0f1e2d3c4b5a69788796a5b4c3d2e1f0', '5', '2', '9'] } });
  });
});

describe('vault config', () => {
  it('keeps the rollback trust the server sends, and only well-formed fields', () => {
    const base = { enabled: true, witness_key: 'wk', origin: 'https://drive.example.test' };
    expect(vaultConfigFrom({ ...base, deployment: 'd1', notice_keys: ['nk'], seen_witness_key: 'sk', identity_origin: ORIGIN }))
      .toEqual({ ...base, deployment: 'd1', notice_keys: ['nk'], seen_witness_key: 'sk', identity_origin: ORIGIN });
    expect(vaultConfigFrom({ ...base, deployment: 1, notice_keys: [1], seen_witness_key: '', identity_origin: null }))
      .toEqual({ ...base, deployment: undefined, notice_keys: undefined, seen_witness_key: undefined, identity_origin: undefined });
    expect(vaultConfigFrom({ ...base, enabled: false })).toBeNull();
    expect(vaultConfigFrom({ ...base, witness_key: '' })).toBeNull();
  });
});
