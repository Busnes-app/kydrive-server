import { afterEach, expect, it, vi } from 'vitest';
import { OTHER_RELEASE, loadBridge } from './bridge';

vi.mock('virtual:vault-wasm', () => ({ url: '/assets/vault-0123456789abcdef.wasm', integrity: 'sha384-x' }));
afterEach(() => { vi.unstubAllGlobals(); });

// A page from before an update names a module the server no longer has.
it('says to reload when the server has another release, and tries again when asked again', async () => {
  const asked: unknown[] = [];
  let status = 404;
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => { asked.push([url, init.integrity]); return new Response('', { status }); });
  await expect(loadBridge()).rejects.toThrow(OTHER_RELEASE);
  status = 503;
  await expect(loadBridge()).rejects.toThrow('Could not load the encryption module');
  expect(asked).toEqual([['/assets/vault-0123456789abcdef.wasm', 'sha384-x'], ['/assets/vault-0123456789abcdef.wasm', 'sha384-x']]);
});
