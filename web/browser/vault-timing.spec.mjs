import { randomBytes } from 'node:crypto';
import { mkdir, writeFile } from 'node:fs/promises';
import { test, expect } from '@playwright/test';

// vault-timing measures a vault upload from the file pick to its item commit, request by request
// and WebAssembly call by call, against the compiled server with a real witness (server.mjs
// --vault) and a fake seen-heads record routed as KyDrive's relay would answer it. It is a
// measurement, not a regression: it runs only with KY_VAULT_TIMING=1 and writes its timeline to
// test-results/vault-timing-<rtt>.json. KY_VAULT_RTT (ms, default 0) delays every /api request by
// one round trip, and seen-heads requests by two (KyDrive's relay to KyIdentity is a second hop).
test.use({ baseURL: 'http://127.0.0.1:5394' });
test.skip(process.env.KY_VAULT_TIMING !== '1', 'a measurement: KY_VAULT_TIMING=1');

const PASSPHRASE = 'browser vault passphrase 42';
const RTT = Number(process.env.KY_VAULT_RTT ?? '0');
const UPLOADS = Number(process.env.KY_VAULT_UPLOADS ?? '3');
const pause = ms => new Promise(r => setTimeout(r, ms));

const seen = [];
async function withRecord(context) {
  const head = () => seen.length ? { log_index: 0, log: 'seen-0', sequence: seen.length, hash: `h${seen.length}` } : null;
  await context.route('**/api/vault/config', async route => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...await response.json(), identity_origin: 'https://identity.test' } });
  });
  await context.route('**/api/vault-seen-heads**', async route => {
    const req = route.request(), url = new URL(req.url());
    await pause(RTT); // the relay's own hop to KyIdentity
    if (url.pathname.endsWith('/token')) return route.fulfill({ json: { token_sha256: 'ab'.repeat(32), sub: 'browser-sub' } });
    if (url.pathname.includes('/pins/')) return route.fulfill({ json: {} });
    if (req.method() === 'GET') {
      if (url.searchParams.get('log') !== '0') return route.fulfill({ status: 404, json: { error: 'no log' } });
      const after = Number(url.searchParams.get('after'));
      return route.fulfill({ json: { log_index: 0, log: 'seen-0', entries: seen.filter(e => e.link.sequence > after), more: false, head: head(),
        record_key: { fingerprint: seen.length ? 'fp' : '', generation: 1 }, reserve: ['evidence', 'hold'] } });
    }
    if (req.headers()['if-match'] !== (head()?.hash ?? '0'.repeat(64))) return route.fulfill({ status: 412, json: { error: 'moved' } });
    const put = JSON.parse(req.postData());
    seen.push({ link: put.link, sealed: put.sealed });
    return route.fulfill({ json: { receipt: { log: 'seen-0', link: put.link, signature: 'r' }, head: head() } });
  });
  // Registered last, so it runs first: one round trip for every API request.
  if (RTT) await context.route('**/api/**', async route => { await pause(RTT); await route.fallback(); });
}

// The WebAssembly's exports, wrapped as Go installs them: each call's action and duration (an
// async action's runs until its promise settles, transport waits included).
const INSTRUMENT = () => {
  const calls = [];
  globalThis.__vaultCalls = calls;
  for (const name of ['kyDriveVault', 'kyDriveVaultBytes', 'kyDriveVaultAsync']) {
    let inner;
    Object.defineProperty(globalThis, name, {
      configurable: true,
      get: () => inner && ((action, ...rest) => {
        const t0 = performance.timeOrigin + performance.now();
        const out = inner(action, ...rest);
        if (out && typeof out.then === 'function') {
          return out.finally(() => calls.push({ name, action, t0, t1: performance.timeOrigin + performance.now() }));
        }
        calls.push({ name, action, t0, t1: performance.timeOrigin + performance.now() });
        return out;
      }),
      set: v => { inner = v; },
    });
  }
};

function label(method, path) {
  if (path.startsWith('/api/vault-witness/')) return method === 'GET' ? 'witness GET' : 'witness POST (receipts)';
  if (path.startsWith('/api/vault-seen-heads/token')) return 'seen token GET';
  if (path.startsWith('/api/vault-seen-heads/pins/')) return 'seen pin PUT';
  if (path.startsWith('/api/vault-seen-heads')) return method === 'GET' ? 'seen read GET' : 'seen append PUT';
  if (/\/api\/vaults\/[^/]+\/feed\/receipts/.test(path)) return 'feed receipts GET';
  if (/\/api\/vaults\/[^/]+\/feed/.test(path)) return 'feed GET';
  if (/\/api\/vaults\/[^/]+\/files\/[^/]+\/uploads/.test(path)) return 'upload start POST';
  if (/\/api\/vault-uploads\/[^/]+\/complete/.test(path)) return 'upload complete POST (version commit)';
  if (/\/api\/vault-uploads\//.test(path)) return `upload chunk ${method}`;
  if (/\/api\/vaults\/[^/]+\/items\//.test(path)) return 'item POST (item commit)';
  if (/\/api\/vaults\/[^/]+\/intents\//.test(path)) return 'intent cancel POST';
  return `${method} ${path}`;
}

async function signIn(page) {
  const api = page.request;
  await page.goto('/');
  const first = await api.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserInitial123!' } });
  if (first.ok()) {
    const csrf = (await page.context().cookies()).find(c => c.name === 'ky_csrf').value;
    expect((await api.post('/api/auth/change-password', { headers: { 'X-CSRF-Token': csrf }, data: { current_password: 'BrowserInitial123!', new_password: 'BrowserUpdated456!' } })).ok()).toBe(true);
  }
  expect((await api.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } })).ok()).toBe(true);
}

test('vault upload timeline', async ({ page }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one account, one vault');
  test.setTimeout(600000);
  await page.addInitScript(INSTRUMENT);
  await withRecord(page.context());
  await signIn(page);
  await page.goto('/');
  await page.getByRole('button', { name: 'Set up encryption' }).click();
  const confirm = page.getByRole('dialog', { name: "Confirm it's you" });
  await expect(page.getByLabel('Passphrase', { exact: true }).or(confirm)).toBeVisible({ timeout: 60000 });
  if (await confirm.isVisible()) {
    await confirm.getByLabel('Password').fill('BrowserUpdated456!');
    await confirm.getByRole('button', { name: 'Confirm' }).click();
  }
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByLabel('Passphrase again').fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Create encryption key' }).click();
  await expect(page.getByLabel('Recovery key', { exact: true })).toBeVisible({ timeout: 60000 });
  await page.getByRole('button', { name: 'I saved my recovery key' }).click();
  const reduced = page.getByRole('alert', { name: 'Nothing earlier to compare with' });
  await expect(reduced).toBeVisible({ timeout: 60000 });
  await reduced.getByRole('button', { name: 'Open' }).click();
  await expect(page.getByText('No files here yet')).toBeVisible({ timeout: 60000 });

  const runs = [];
  for (let n = 0; n < UPLOADS; n++) {
    const requests = new Map();
    const onRequest = r => requests.set(r, { method: r.method(), path: new URL(r.url()).pathname, t0: Date.now() });
    const onDone = r => { const e = requests.get(r); if (e) { e.t1 = Date.now(); e.status = undefined; } };
    page.on('request', onRequest);
    page.on('requestfinished', onDone);
    page.on('requestfailed', onDone);
    await page.evaluate(() => { globalThis.__vaultCalls.length = 0; });
    const name = `timing-${n}-${randomBytes(3).toString('hex')}.bin`;
    const t0 = Date.now();
    await page.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: randomBytes(300000) });
    await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 300000 });
    const shown = Date.now();
    // Settled: no vault request in flight or started for 1.5 s (the app polls other routes).
    const vaultReq = e => /^\/api\/(vault|vaults)[-/]/.test(e.path);
    console.log(`upload ${n} listed after ${shown - t0} ms`);
    for (const until = Date.now() + 20000; Date.now() < until;) {
      const mine = [...requests.values()].filter(vaultReq);
      const last = Math.max(0, ...mine.map(e => e.t1 ?? e.t0));
      if (Date.now() - last > 1500) break;
      await pause(200);
    }
    page.off('request', onRequest);
    page.off('requestfinished', onDone);
    page.off('requestfailed', onDone);
    const calls = await page.evaluate(() => globalThis.__vaultCalls.slice());
    const reqs = [...requests.values()].filter(r => r.path.startsWith('/api/')).sort((a, b) => a.t0 - b.t0)
      .map(r => ({ at: r.t0 - t0, ms: (r.t1 ?? r.t0) - r.t0, what: label(r.method, r.path) }));
    const wasm = calls.sort((a, b) => a.t0 - b.t0).map(c => ({ at: Math.round(c.t0 - t0), ms: Math.round(c.t1 - c.t0), what: `${c.name}:${c.action}` }));
    const item = reqs.find(r => r.what.startsWith('item POST'));
    const complete = reqs.find(r => r.what.startsWith('upload complete'));
    runs.push({ upload: n, item_commit_ms: item ? item.at + item.ms : null, version_commit_ms: complete ? complete.at + complete.ms : null,
      gap_version_to_item_ms: item && complete ? item.at - (complete.at + complete.ms) : null, listed_ms: shown - t0, requests: reqs, wasm });
  }
  await mkdir('test-results', { recursive: true });
  await writeFile(`test-results/vault-timing-${RTT}.json`, JSON.stringify({ rtt: RTT, runs }, null, 1));
  for (const r of runs) console.log(`upload ${r.upload}: version commit ${r.version_commit_ms} ms, item commit ${r.item_commit_ms} ms, gap ${r.gap_version_to_item_ms} ms, listed ${r.listed_ms} ms, ${r.requests.length} requests`);
});
