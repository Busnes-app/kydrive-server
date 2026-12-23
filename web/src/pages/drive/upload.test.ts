import { afterEach, describe, expect, it, vi } from 'vitest';
import { UploadInterrupted, fromFolderInput, makeFolders, sendUpload, startUpload, walk } from './upload';

afterEach(() => { vi.unstubAllGlobals(); });

const json = (v: unknown, status = 200, headers: Record<string, string> = {}) => new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json', ...headers } });
const done = { id: 'f1', name: 'a.bin', parent: '', revision: 1, size: 10, trashed: false };
const now = () => Promise.resolve();

type Call = { url: string; method: string; range: string | null; body: unknown };
function server(handle: (c: Call, n: number) => Response | Promise<Response>) {
  const calls: Call[] = [];
  vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const c = { url: String(input), method: init?.method ?? 'GET', range: new Headers(init?.headers).get('Content-Range'), body: init?.body };
    calls.push(c);
    return handle(c, calls.length);
  }));
  return calls;
}

describe('resumable upload', () => {
  it('starts a session with the file name, size and target folder', async () => {
    const calls = server(() => json({ id: 's1', size: 10, received: 0 }, 201));
    expect(await startUpload('w1', 'd1', new File(['0123456789'], 'a.bin'))).toEqual({ id: 's1', size: 10, received: 0 });
    expect(calls[0].url).toBe('/api/drive/workspaces/w1/upload-sessions');
    expect(JSON.parse(String(calls[0].body))).toEqual({ parent: 'd1', name: 'a.bin', size: 10 });
  });

  it('sends Content-Range chunks then completes, reporting acknowledged bytes', async () => {
    const calls = server(c => c.method === 'PUT' ? new Response(null, { status: 204 }) : json(done, 201));
    const progress: number[] = [];
    const f = await sendUpload({ id: 's1', size: 10, received: 0 }, new File(['0123456789'], 'a.bin'), n => progress.push(n), { chunk: 4 });
    expect(f).toEqual(done);
    expect(calls.map(c => c.range ?? `${c.method} ${c.url}`)).toEqual(['bytes 0-3/10', 'bytes 4-7/10', 'bytes 8-9/10', 'POST /api/drive/upload-sessions/s1/complete']);
    expect(progress).toEqual([0, 4, 8, 10]);
  });

  it('resumes from the server count after a dropped connection', async () => {
    const calls = server((c, n) => {
      if (n === 2) throw new TypeError('network down');
      if (c.method === 'GET') return json({ id: 's1', size: 10, received: 8 }); // the dropped chunk landed
      return c.method === 'PUT' ? new Response(null, { status: 204 }) : json(done, 201);
    });
    await sendUpload({ id: 's1', size: 10, received: 0 }, new File(['0123456789'], 'a.bin'), () => {}, { chunk: 4, wait: now });
    expect(calls.map(c => c.range ?? c.method)).toEqual(['bytes 0-3/10', 'bytes 4-7/10', 'GET', 'bytes 8-9/10', 'POST']);
  });

  it('jumps to Upload-Offset on a conflict', async () => {
    const calls = server((c, n) => n === 1 ? json({ error: 'conflict' }, 409, { 'Upload-Offset': '4' }) : c.method === 'PUT' ? new Response(null, { status: 204 }) : json(done, 201));
    await sendUpload({ id: 's1', size: 10, received: 0 }, new File(['0123456789'], 'a.bin'), () => {}, { chunk: 4 });
    expect(calls.map(c => c.range ?? c.method)).toEqual(['bytes 0-3/10', 'bytes 4-7/10', 'bytes 8-9/10', 'POST']);
  });

  it('keeps the session for Retry once retries run out', async () => {
    server((c, n) => { if (n === 1) return new Response(null, { status: 204 }); if (c.method === 'GET') return json({ id: 's1', size: 10, received: 4 }); throw new TypeError('offline'); });
    const err = await sendUpload({ id: 's1', size: 10, received: 0 }, new File(['0123456789'], 'a.bin'), () => {}, { chunk: 4, retries: 2, wait: now }).catch(e => e);
    expect(err).toBeInstanceOf(UploadInterrupted);
    expect((err as UploadInterrupted).session).toEqual({ id: 's1', size: 10, received: 4 });
  });

  it('waits out a stopped org at every step and goes on where it was', async () => {
    const stopped = () => json({ error: 'KyDrive is not active for your organization', code: 'org_not_active' }, 403);
    const heard: boolean[] = [], waits: number[] = [];
    const options = { chunk: 4, retries: 0, wait: async (ms: number) => { waits.push(ms); }, onPaused: (paused: boolean) => { heard.push(paused); } };
    const f = new File(['0123456789'], 'a.bin');
    // The start, the second chunk and the completion are refused; the second chunk twice.
    const calls = server((c, n) => [1, 4, 5, 8].includes(n) ? stopped()
      : c.url.endsWith('/upload-sessions') ? json({ id: 's1', size: 10, received: 0 }, 201)
      : c.method === 'PUT' ? new Response(null, { status: 204 }) : json(done, 201));
    const s = await startUpload('w1', '', f, undefined, options);
    expect(await sendUpload(s, f, () => {}, options)).toEqual(done);
    const start = 'POST /api/drive/workspaces/w1/upload-sessions', complete = 'POST /api/drive/upload-sessions/s1/complete';
    expect(calls.map(c => c.range ?? `${c.method} ${c.url}`)).toEqual([start, start, 'bytes 0-3/10', 'bytes 4-7/10', 'bytes 4-7/10', 'bytes 4-7/10', 'bytes 8-9/10', complete, complete]);
    expect(heard).toEqual([true, false, true, false, true, false]);
    expect(waits).toEqual([30_000, 30_000, 30_000, 30_000]);
  });

  it('takes any other 403 as a refusal, and says it goes on when a pause ends without an answer', async () => {
    const f = new File(['0123456789'], 'a.bin'), heard: boolean[] = [];
    for (const refusal of [json({ error: 'Document access denied' }, 403), json({ error: 'x', code: 'e2e_only' }, 403), new Response('org_not_active', { status: 403 }), json({ error: 'x', code: 'org_not_active' }, 409)]) {
      const calls = server(() => refusal);
      await expect(sendUpload({ id: 's1', size: 10, received: 0 }, f, () => {}, { wait: now, onPaused: p => heard.push(p) })).rejects.toThrow();
      expect(calls).toHaveLength(1);
    }
    expect(heard).toEqual([]);
    server((_, n) => { if (n > 1) throw new TypeError('network down'); return json({ code: 'org_not_active' }, 403); });
    await expect(sendUpload({ id: 's1', size: 10, received: 0 }, f, () => {}, { retries: 0, wait: now, onPaused: p => heard.push(p) })).rejects.toBeInstanceOf(UploadInterrupted);
    expect(heard).toEqual([true, false]);
  });

  // A link at 22 KB/s behind a proxy that cuts any request after 60 s (D7): every chunk must
  // finish inside the timeout, and a cut one (504) resumes smaller from the server's count.
  function slowLink(rate: (t: number) => number) {
    let t = 0, received = 0;
    const puts: number[] = [];
    const calls = server(c => {
      if (c.method === 'GET') return json({ id: 's1', size: 0, received });
      if (c.method === 'POST') return json(done, 201);
      const n = (c.body as Blob).size, took = n / rate(t) * 1000;
      if (took > 60_000) { t += 60_000; return new Response('Gateway Timeout', { status: 504 }); }
      t += took + 100;
      received += n;
      puts.push(took);
      return new Response(null, { status: 204 });
    });
    return { calls, puts, clock: () => t, wait: async (ms: number) => { t += ms; }, received: () => received };
  }

  it('finishes a 2 MB upload over a 22 KB/s link, each chunk inside the proxy timeout', async () => {
    const link = slowLink(() => 22_000), size = 2_000_000;
    const f = await sendUpload({ id: 's1', size, received: 0 }, new File([new Uint8Array(size)], 'a.bin'), () => {}, { clock: link.clock, wait: link.wait });
    expect(f).toEqual(done);
    expect(link.received()).toBe(size);
    expect(Math.max(...link.puts)).toBeLessThan(30_000);
    expect(link.calls.some(c => c.method === 'GET')).toBe(false);
  });

  it('starts small again when a fast link turns slow', async () => {
    const size = 48 << 20;
    const link = slowLink(t => t < 1_000 ? 20_000_000 : 22_000);
    let acked = 0;
    const err = await sendUpload({ id: 's1', size, received: 0 }, new File([new Uint8Array(size)], 'a.bin'), n => { acked = n; }, { clock: link.clock, wait: link.wait, retries: 1 }).catch(e => e);
    // The first big chunk after the slowdown is cut once; the next is small enough to land.
    expect(err).not.toBeInstanceOf(Error);
    expect(acked).toBe(size);
    expect(link.calls.filter(c => c.method === 'GET')).toHaveLength(1);
    expect(Math.max(...link.puts.slice(-3))).toBeLessThan(30_000);
  });

  it('surfaces a refusal without retrying', async () => {
    const calls = server(() => json({ error: 'Upload or workspace quota exceeded' }, 413));
    await expect(sendUpload({ id: 's1', size: 10, received: 0 }, new File(['0123456789'], 'a.bin'), () => {})).rejects.toThrow('quota exceeded');
    expect(calls).toHaveLength(1);
  });
});

describe('folder uploads', () => {
  it('creates folders parents first and reuses existing ones', async () => {
    let next = 0;
    const calls = server(c => { const b = JSON.parse(String(c.body)); return json({ id: `new${++next}`, name: b.name, parent: b.parent, trashed: false }, 201); });
    const ids = await makeFolders('w1', 'top', [['A', 'B'], ['C'], ['A']], [{ id: 'a', name: 'A', parent: 'top', trashed: false }, { id: 'x', name: 'C', parent: 'top', trashed: true }]);
    expect(calls.map(c => JSON.parse(String(c.body)))).toEqual([{ parent: 'top', name: 'C' }, { parent: 'a', name: 'B' }]);
    expect(Object.fromEntries(ids)).toEqual({ '': 'top', A: 'a', C: 'new1', 'A/B': 'new2' });
  });

  it('reads folder paths from a directory picker', () => {
    const f = (path: string) => { const x = new File(['x'], path.split('/').pop()!); Object.defineProperty(x, 'webkitRelativePath', { value: path }); return x; };
    const list = [f('Top/a.txt'), f('Top/Sub/b.txt')] as unknown as FileList;
    const out = fromFolderInput(list);
    expect(out.dirs).toEqual([['Top'], ['Top', 'Sub']]);
    expect(out.files.map(e => [e.dirs, e.file.name])).toEqual([[['Top'], 'a.txt'], [['Top', 'Sub'], 'b.txt']]);
  });

  it('walks dropped directories until readEntries is empty', async () => {
    const fileEntry = (name: string) => ({ isFile: true, name, file: (ok: (f: File) => void) => ok(new File(['x'], name)) });
    const dirEntry = (name: string, batches: unknown[][]) => ({ isFile: false, name, createReader: () => ({ readEntries: (ok: (e: unknown[]) => void) => ok(batches.shift() ?? []) }) });
    const root = dirEntry('Drop', [[fileEntry('1.txt')], [dirEntry('Inner', [[fileEntry('2.txt')]])]]);
    const out = await walk([root as unknown as FileSystemEntry, fileEntry('loose.txt') as unknown as FileSystemEntry]);
    expect(out.dirs).toEqual([['Drop'], ['Drop', 'Inner']]);
    expect(out.files.map(e => `${e.dirs.join('/')}:${e.file.name}`)).toEqual(['Drop:1.txt', 'Drop/Inner:2.txt', ':loose.txt']);
  });
});
