import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { SeenRecord } from './seen';
import type { Bridge } from './bridge';

// A fake KyIdentity seen-heads API (KyIdentity docs/SEEN-HEADS.md) and seen-heads witness relay.
const ORIGIN = 'https://id.example.test';
const link = (sequence: number) => ({ sequence, previous: sequence > 1 ? 'p' + (sequence - 1) : '', record: 'r' + sequence });
const page = (log_index: number, sequences: number[], more: boolean, head: number | null, pinned = false) => ({
  log_index, log: `seen-${log_index}`, more, entries: sequences.map(n => ({ link: link(n), sealed: 's' + n, receipt_signature: 'sig' + n })),
  head: head === null ? null : { log_index, log: `seen-${log_index}`, sequence: head, hash: 'h' + head },
  record_key: { fingerprint: pinned ? 'fp' : '', generation: 3, new_log_required: false },
});
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

let calls: { action: string; input: Record<string, unknown> }[];
let sent: { url: string; init: RequestInit }[];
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
const serve = (answer: (url: URL, init: RequestInit) => Response) => vi.stubGlobal('fetch', async (u: string, init: RequestInit) => { sent.push({ url: u, init }); return answer(new URL(u), init); });
const record = (token: string | null = 'tok') => new SeenRecord(bridge, ORIGIN, 'sub-1', async () => token, relay);

beforeEach(() => { calls = []; sent = []; witness = []; witnessHead = null; });
afterEach(() => vi.unstubAllGlobals());

describe('seen-heads record', () => {
  it('is unavailable without a KyIdentity token, and sends nothing', async () => {
    serve(() => json({}));
    expect(JSON.parse(await record(null).heads('null'))).toEqual({ available: false });
    expect(sent).toEqual([]);
  });

  it('reads the newest log page by page with the bearer token and the device signature, never cookies', async () => {
    serve(url => {
      const log = Number(url.searchParams.get('log')), after = Number(url.searchParams.get('after'));
      if (log === 0) return json({ error: 'compacted' }, 410);
      if (log === 1) return json({ ...page(1, [], false, null), head: { log_index: 2, log: 'seen-2', sequence: 3, hash: 'h3' } }); // names a newer log
      return json(after === 0 ? page(2, [1, 2], true, 3) : page(2, [3], false, 3));
    });
    const got = JSON.parse(await record().heads('null'));
    expect(got).toEqual({ available: true, logs: [{ log: 2, links: [1, 2, 3].map(n => ({ link: link(n), sealed: 's' + n })) }] });
    expect(sent.map(s => s.url.replace(ORIGIN, ''))).toEqual([0, '1&after=0', '2&after=0', '2&after=2'].map(q => typeof q === 'number' ? '/api/v1/drive/seen-heads?log=0&after=0' : `/api/v1/drive/seen-heads?log=${q}`));
    for (const s of sent) {
      expect(s.init.credentials).toBe('omit');
      expect(s.init.headers).toMatchObject({ Authorization: 'Bearer tok', 'KyIdentity-Device-Key': 'dk', 'KyIdentity-Signature': 'ds' });
    }
    expect(calls[0]).toMatchObject({ action: 'seenSign', input: { Origin: ORIGIN, Method: 'GET', Token: 'tok', IfMatch: '' } });
  });

  it('gives a pinned device served a gap no logs, which the device refuses', async () => {
    serve(() => json({ error: 'gone' }, 410));
    expect(JSON.parse(await record().heads(JSON.stringify({ log: 4, head: { log: 'seen-4', sequence: 7, hash: 'h7' } })))).toEqual({ available: true, logs: [] });
    expect(sent[0].url).toBe(`${ORIGIN}/api/v1/drive/seen-heads?log=4&after=6`);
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
    expect((puts[1].init.headers as Record<string, string>)['If-Match']).toBe('h1');
    expect(JSON.parse(new TextDecoder().decode(puts[1].init.body as Uint8Array))).toMatchObject({ log_index: 0, signature: 'opsig', record_key: 'rk' });
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'append', Origin: ORIGIN, Sub: 'sub-1', Generation: 3, Fields: ['0', '2', 'p1', 'r2'] } });
    expect(witness.at(-1)).toMatchObject({ method: 'POST', log: 'seen-0' });
    await r.put(write(3));
    const third = sent.filter(s => s.init.method === 'PUT')[2];
    expect((third.init.headers as Record<string, string>)['If-Match']).toBe('h2');
    expect(JSON.parse(new TextDecoder().decode(third.init.body as Uint8Array))).not.toHaveProperty('record_key');
  });

  it('reports a pin under the device ID with its counter', async () => {
    serve(() => json({}));
    await record().reportPin('0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0', 5, { log: 2, head: { log: 'seen-2', sequence: 9, hash: 'h9' } });
    expect(sent[0].url).toBe(`${ORIGIN}/api/v1/drive/seen-heads/pins/0f1e2d3c4b5a69788796a5b4c3d2e1f0`);
    expect(JSON.parse(new TextDecoder().decode(sent[0].init.body as Uint8Array))).toEqual({ counter: 5, log_index: 2, sequence: 9, signature: 'opsig' });
    expect(calls.find(c => c.action === 'seenOp')).toMatchObject({ input: { Op: 'pin', Fields: ['0f1e2d3c4b5a69788796a5b4c3d2e1f0', '5', '2', '9'] } });
  });
});
