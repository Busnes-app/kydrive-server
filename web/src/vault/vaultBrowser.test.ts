import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import { afterEach, describe, expect, it, vi } from 'vitest';

// Low #5b (review r2): deploy/vault-browser/vault.mjs must re-read headPin right before
// localStorage.setItem so a newer head saved by another tab during wasm('openVault') is never
// overwritten with an older sequence.
describe('deploy/vault-browser/vault.mjs head pin guard', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    localStorage.clear();
    sessionStorage.clear();
    document.body.innerHTML = '';
  });

  it('re-reads headPin before setItem so a concurrent tab head is never lowered', async () => {
    const html = readFileSync(resolve(process.cwd(), '../deploy/vault-browser/index.html'), 'utf8');
    const mainMatch = html.match(/<main>[\s\S]*<\/main>/);
    expect(mainMatch).not.toBeNull();
    document.body.innerHTML = mainMatch![0];

    const drive = 'https://drive.example.test';
    const witness = 'https://witness.example.test';
    const user = 'usr_test';
    const vaultID = '11111111-1111-4111-8111-111111111111';
    const fp = 'a'.repeat(64);
    const log = 'b'.repeat(64);
    const head1 = { log, sequence: 1, hash: 'c'.repeat(64) };
    const head2 = { log, sequence: 2, hash: 'd'.repeat(64) };
    const invite = { vault: vaultID, owner: { user, fingerprint: fp } };

    const storage = 'kydrive-vault-browser:' + drive;
    const headKey = `${storage}:head:${user}:${vaultID}`;
    localStorage.setItem(storage, 'sealed-key');
    localStorage.setItem(`${storage}:vault:${user}`, JSON.stringify(invite));
    localStorage.setItem(headKey, JSON.stringify(head1));

    // Polyfill Uint8Array.prototype.toBase64 on both jsdom and TextEncoder's realm if missing.
    for (const proto of [Uint8Array.prototype, Object.getPrototypeOf(new TextEncoder().encode(''))] as { toBase64?: () => string }[]) {
      if (!proto.toBase64) {
        proto.toBase64 = function () { return Buffer.from(this as unknown as Uint8Array).toString('base64'); };
      }
    }

    vi.stubGlobal('Go', class {
      importObject = {};
      run() { return new Promise(() => {}); }
    });
    vi.stubGlobal('WebAssembly', {
      instantiateStreaming: async () => ({ instance: {} }),
    });
    vi.stubGlobal('kyDriveVault', (action: string, raw: string) => {
      const arg = JSON.parse(raw);
      switch (action) {
        case 'revisionPlaintextLimit': return JSON.stringify({ value: 32 << 20 });
        case 'unlock': return JSON.stringify({ value: user });
        case 'publicKey': return JSON.stringify({ value: { recipient: 'age1pq', signing: 'sig' } });
        case 'identity': return JSON.stringify({ value: { user, fingerprint: fp } });
        case 'sign': return JSON.stringify({ value: {} });
        case 'closeVault': return JSON.stringify({ value: null });
        case 'verifyHistory': return JSON.stringify({ value: head1 });
        case 'openVault':
          // Another tab stores a newer head while this tab is executing openVault.
          localStorage.setItem(headKey, JSON.stringify(head2));
          return JSON.stringify({ value: { generation: 1, members: [{ user, fingerprint: fp, role: 'manager' }] } });
        default:
          return JSON.stringify({ error: `unexpected action ${action} (${JSON.stringify(arg)})` });
      }
    });

    const jsonResponse = (value: unknown, status = 200) =>
      new Response(JSON.stringify(value), { status, headers: { 'Content-Type': 'application/json' } });

    vi.stubGlobal('fetch', async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      const method = init?.method ?? 'GET';
      if (url === '/config.json') return jsonResponse({ drive, witness, witnessKey: 'wk' });
      if (url === '/vault.wasm') return new Response(new Uint8Array(), { status: 200 });
      if (url === `${drive}/api/vault-keys` && method === 'PUT') return new Response(null, { status: 204 });
      if (url === `${drive}/api/vault-keys/${user}`) return jsonResponse({ recipient: 'age1pq', signing: 'sig' });
      if (url === `${drive}/api/vaults/${vaultID}/records`) {
        return jsonResponse({
          head: head1,
          records: [{ sequence: 1, state: { members: [{ user, fingerprint: fp, role: 'manager' }] } }],
          receipts: [{ link: { sequence: 1 } }],
        });
      }
      if (url === `${witness}/v1/logs/${log}`) return jsonResponse({ head: head1, issued_ms: Date.now() });
      if (url === `${drive}/api/vaults/${vaultID}/check`) return new Response(null, { status: 204 });
      throw new Error(`unexpected fetch ${method} ${url}`);
    });

    const vaultModule = pathToFileURL(resolve(process.cwd(), '../deploy/vault-browser/vault.mjs')).href;
    await import(/* @vite-ignore */ vaultModule);
    // Wait for start() to finish fetching config/wasm and show the unlock form.
    const keyForm = document.querySelector('#key') as HTMLFormElement;
    const openBtn = document.querySelector('#open') as HTMLButtonElement;
    await vi.waitFor(() => expect(keyForm.hidden).toBe(false));

    (document.querySelector('#passphrase') as HTMLInputElement).value = 'correct horse battery staple';
    keyForm.dispatchEvent(new Event('submit', { cancelable: true }));
    await vi.waitFor(() => {
      const text = document.querySelector('#status')?.textContent;
      if (text && text !== 'Unlock the vault key saved in this browser' && text !== 'Vault key ready') {
        throw new Error(`unlock failed: ${text}`);
      }
      expect(openBtn.hidden).toBe(false);
    });

    openBtn.click();
    await vi.waitFor(() => expect(document.querySelector('#status')?.textContent).toContain('Verified and opened'));

    // The newer head stored by the concurrent tab must not have been lowered back to head1.
    expect(JSON.parse(localStorage.getItem(headKey)!)).toEqual(head2);
  });
});
