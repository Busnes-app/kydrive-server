import { randomBytes, randomUUID } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { test, expect } from '@playwright/test';

// The web vault against the compiled server with vault keys and a real witness (server.mjs
// --vault). One account gets one My files vault, so it runs in one project only.
test.use({ baseURL: 'http://127.0.0.1:5394' });

const PASSPHRASE = 'browser vault passphrase 42', LATE_PASSPHRASE = 'late browser passphrase 42';
// keyed is the browser state of the test that set up the key and the vault, recoveryKey what it saved, for the tests after it.
let keyed, recoveryKey;
const NOTICE = "Code not verified: you're trusting Ky's server for this page.";

// withRecord serves the account's seen-heads record as KyDrive's relay would (the test server has
// no KyIdentity): /api/vault/config names an identity origin, and one log, kept across this file's
// browser contexts, answers reads and appends. It checks only If-Match; the device verifies every
// entry it reads and signs every append.
const seen = [];
async function withRecord(context) {
  const head = () => seen.length ? { log_index: 0, log: 'seen-0', sequence: seen.length, hash: `h${seen.length}` } : null;
  await context.route('**/api/vault/config', async route => {
    const response = await route.fetch();
    await route.fulfill({ response, json: { ...await response.json(), identity_origin: 'https://identity.test' } });
  });
  await context.route('**/api/vault-seen-heads**', async route => {
    const req = route.request(), url = new URL(req.url());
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
}

async function signIn(page) {
  const api = page.request;
  await page.goto('/');
  const first = await api.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserInitial123!' } });
  if (first.ok()) { // a fresh server: the first sign-in must replace the password
    const csrf = (await page.context().cookies()).find(c => c.name === 'ky_csrf').value;
    expect((await api.post('/api/auth/change-password', { headers: { 'X-CSRF-Token': csrf }, data: { current_password: 'BrowserInitial123!', new_password: 'BrowserUpdated456!' } })).ok()).toBe(true);
  }
  expect((await api.post('/api/auth/login', { data: { username: 'admin', password: 'BrowserUpdated456!' } })).ok()).toBe(true);
}

// toPassphrase begins the setup of encryption in a browser or tab, up to its passphrase.
async function toPassphrase(page, passphrase) {
  await page.goto('/');
  await page.getByRole('button', { name: 'Set up encryption' }).click();
  const confirm = page.getByRole('dialog', { name: "Confirm it's you" });
  await expect(page.getByLabel('Passphrase', { exact: true }).or(confirm)).toBeVisible({ timeout: 20000 });
  if (await confirm.isVisible()) {
    await confirm.getByLabel('Password').fill('BrowserUpdated456!');
    await confirm.getByRole('button', { name: 'Confirm' }).click();
  }
  await page.getByLabel('Passphrase', { exact: true }).fill(passphrase);
  await page.getByLabel('Passphrase again').fill(passphrase);
}
// late is another browser that sets up the account while the first test does: its key is on its way
// when the first one's is registered. sendLate lets it go on.
let late, sendLate;

test('set up a key, see the recovery key once, create My files vault, upload and download, share a public link, leaking nothing', async ({ page, browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one account, one vault');
  test.setTimeout(120000);
  const sent = [];
  page.on('request', r => sent.push({ method: r.method(), url: r.url(), headers: r.headers(), body: r.postDataBuffer() ?? Buffer.alloc(0) }));
  await withRecord(page.context());
  await signIn(page);
  const marker = `PLAINTEXT-${randomBytes(8).toString('hex')}`;
  const content = Buffer.concat([Buffer.from(marker), randomBytes(300000), Buffer.from(marker)]);
  const name = `secret-${randomBytes(4).toString('hex')}.bin`;

  await page.goto('/');
  await expect(page.getByText(NOTICE)).toBeVisible();
  await toPassphrase(page, PASSPHRASE);
  // Another browser and another tab of this one are as far.
  const context = await browser.newContext({ baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  late = await context.newPage();
  await signIn(late);
  await toPassphrase(late, LATE_PASSPHRASE);
  const sending = new Promise(sent => late.route('**/api/vault-recovery', async route => {
    if (route.request().method() === 'POST') { sent(); await new Promise(go => { sendLate = go; }); }
    await route.continue();
  }));
  await late.getByRole('button', { name: 'Create encryption key' }).click();
  await sending;
  const tab = await page.context().newPage();
  await toPassphrase(tab, 'another passphrase of the second tab');
  await page.getByRole('button', { name: 'Create encryption key' }).click();
  await expect(page.getByLabel('Recovery key', { exact: true })).toBeVisible({ timeout: 20000 });
  // The tab makes no second key: it asks for the passphrase of the one this browser has.
  await tab.getByRole('button', { name: 'Create encryption key' }).click();
  await expect(tab.getByRole('heading', { name: 'Unlock encrypted files' })).toBeVisible({ timeout: 20000 });
  await expect(tab.getByText('This browser already has an encryption key.')).toBeVisible();
  await tab.close();
  const shown = page.getByLabel('Recovery key', { exact: true });
  await expect(shown).toBeVisible({ timeout: 20000 });
  const recovery = (await shown.textContent()).trim();
  expect(recovery.length).toBeGreaterThan(20);
  await expect(page.getByText(/nobody can open your personal files again/)).toBeVisible();
  await page.getByRole('button', { name: 'I saved my recovery key' }).click();
  // This page made the workspace, and says so. Nothing is shown until the user chooses Start.
  const made = page.getByRole('alert', { name: 'Your new encrypted workspace is ready' }), empty = page.getByText('No files here yet');
  await expect(made.getByText("If you expected files here, don't continue")).toBeVisible({ timeout: 20000 });
  await expect(empty).toHaveCount(0);
  await made.getByRole('button', { name: 'Start' }).click();
  await expect(empty).toBeVisible({ timeout: 20000 });
  const saved = () => page.evaluate(() => Object.keys(localStorage).filter(k => /^kydrive-vault-(feed|reduced):/.test(k)).map(k => k.split(':')[0]));
  expect(await saved()).toEqual(['kydrive-vault-feed']);
  await page.reload();
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Unlock' }).click();
  await expect(empty).toBeVisible({ timeout: 20000 });
  expect(await saved()).toEqual(['kydrive-vault-feed']);
  // A browser and a record that hold nothing of it ask, in other words.
  seen.length = 0;
  await page.evaluate(() => { for (const k of Object.keys(localStorage)) if (/^kydrive-vault-(feed|seen|seen-counter|seen-generation):/.test(k)) localStorage.removeItem(k); });
  await page.reload();
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Unlock' }).click();
  const reduced = page.getByRole('alert', { name: 'Nothing earlier to compare with' });
  await expect(reduced).toBeVisible({ timeout: 20000 });
  // Cancel and a new page do not clear the question: the first open already saved a floor, but
  // nothing is shown until the user chooses Open.
  await reduced.getByRole('button', { name: 'Cancel' }).click();
  await expect(page.getByRole('heading', { name: 'Not opened' })).toBeVisible();
  await page.reload();
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Unlock' }).click();
  await expect(reduced).toBeVisible({ timeout: 20000 });
  await expect(page.getByText('No files here yet')).toHaveCount(0);
  await reduced.getByRole('button', { name: 'Open' }).click();
  await expect(page.getByText('No files here yet')).toBeVisible({ timeout: 20000 });
  await expect(page.getByText(recovery)).toHaveCount(0);
  const mine = (await (await page.request.get('/api/drive/workspaces')).json()).find(w => w.kind === 'personal');
  expect(mine.vault).toMatch(/^[0-9a-f-]{36}$/);

  await page.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: content });
  await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  // Its size, once: a narrow screen shows it under the name, a wide one in its column.
  await expect(page.getByRole('row').filter({ hasText: name }).getByText(`${(content.length / 1024).toFixed(1)} KiB`).filter({ visible: true })).toHaveCount(1);
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByRole('button', { name, exact: true }).click()]);
  expect(download.suggestedFilename()).toBe(name);
  expect(Buffer.compare(await readFile(await download.path()), content)).toBe(0);

  // After a reload the key unlocks with the passphrase and the verified listing shows the name,
  // continuing the history this browser stored, which has no name in the clear.
  const stored = () => page.evaluate(() => new Promise(resolve => {
    const open = indexedDB.open('kydrive-vault-sealed');
    open.onsuccess = () => {
      const all = open.result.transaction('sealed').objectStore('sealed').getAll();
      all.onsuccess = () => { open.result.close(); resolve(all.result.map(b => new TextDecoder('latin1').decode(b))); };
    };
  }));
  await expect.poll(async () => (await stored()).length).toBe(1);
  expect((await stored())[0]).not.toContain(name);
  await page.addInitScript(() => {
    let real;
    Object.defineProperty(globalThis, 'kyDriveVaultFeed', { configurable: true, set: f => { real = f; },
      get: () => real && ((vault, device, sealed) => { const r = real(vault, device, sealed); if (sealed) globalThis.historyOpened = r.error ?? true; return r; }) });
  });
  const starts = [], reading = request => { const from = /\/feed\?after=(\d+)/.exec(request.url()); if (from) starts.push(Number(from[1])); };
  page.on('request', reading);
  await page.reload();
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Unlock' }).click();
  await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  expect(await page.evaluate(() => globalThis.historyOpened)).toBe(true);
  expect(starts.length).toBeGreaterThan(0);
  expect(Math.min(...starts)).toBeGreaterThan(0); // only what came after it was read
  page.off('request', reading);

  // The shipped vault WebAssembly gives ky-primitives' frozen kydrive safety numbers, either order.
  const vectors = JSON.parse(await readFile(new URL('../../cmd/vault-browser/testdata/safety-number.json', import.meta.url), 'utf8'));
  for (const c of vectors.numbers.filter(v => v.app === 'kydrive')) {
    for (const [A, B] of [[c.a, c.b], [c.b, c.a]]) {
      expect(JSON.parse(await page.evaluate(input => globalThis.kyDriveVault('safetyNumber', input), JSON.stringify({ A, B }))).value, c.note).toBe(c.digits);
    }
  }

  // Public link: made in this browser, opened in a new context with no session.
  await page.getByRole('button', { name: `Actions for ${name}` }).click();
  await page.getByRole('menuitem', { name: 'Public link' }).click();
  const dialog = page.getByRole('dialog', { name: `Public link to ${name}` });
  await expect(dialog.getByLabel('Expires after (days)')).toHaveValue('7');
  await expect(dialog.getByLabel('Download limit')).toHaveValue('100');
  await dialog.getByRole('button', { name: 'Create link' }).click();
  const confirm = page.getByRole('dialog', { name: "Confirm it's you" });
  const linkField = dialog.getByLabel('Public link', { exact: true });
  await expect(linkField.or(confirm)).toBeVisible({ timeout: 20000 });
  if (await confirm.isVisible()) {
    await confirm.getByLabel('Password').fill('BrowserUpdated456!');
    await confirm.getByRole('button', { name: 'Confirm' }).click();
  }
  await expect(linkField).toBeVisible({ timeout: 20000 });
  const url = await linkField.inputValue();
  const [, id, key] = url.match(/^http:\/\/127\.0\.0\.1:5394\/s\/#([A-Za-z0-9_-]{22})\.(AGE-SECRET-KEY-PQ-1[0-9A-Z]+)$/) ?? [];
  expect(key, url).toBeTruthy();
  await dialog.getByRole('button', { name: 'Done' }).click();

  const guest = await browser.newContext({ acceptDownloads: true });
  const share = await guest.newPage();
  const shared = [];
  share.on('request', r => shared.push({ method: r.method(), url: r.url(), headers: r.headers(), body: r.postDataBuffer() ?? Buffer.alloc(0) }));
  const doc = await share.goto(url);
  expect(doc.headers()['x-robots-tag']).toBe('noindex, nofollow');
  await expect(share.locator('meta[name="robots"]')).toHaveAttribute('content', 'noindex,nofollow');
  await expect(share.getByText(NOTICE)).toBeVisible();
  expect(await share.evaluate(() => location.href)).toBe('http://127.0.0.1:5394/s/');
  const [got] = await Promise.all([share.waitForEvent('download'), share.getByRole('button', { name: 'Download' }).click()]);
  expect(got.suggestedFilename()).toBe(name);
  expect(Buffer.compare(await readFile(await got.path()), content)).toBe(0);
  expect(await guest.cookies()).toEqual([]);

  // Revoke under Settings → Files; the share page then refuses.
  await page.goto('/#/settings/files');
  const links = page.getByRole('table', { name: 'Public links' });
  await expect(links.getByText('1 of 100')).toBeVisible({ timeout: 20000 });
  await links.getByRole('button', { name: 'Revoke' }).click();
  await page.getByRole('button', { name: 'Revoke link' }).click();
  await expect(links.getByText('Revoked by you')).toBeVisible();
  await share.goto('about:blank'); // the same document with a new fragment would not reload
  await share.goto(url);
  await expect(share.getByText('This link is not available.')).toBeVisible();
  await expect(share.getByRole('button', { name: 'Download' })).toHaveCount(0);

  // The share page sent only the id: Playwright's request URL never includes the fragment, and
  // nothing in any URL, header or body of either browser carries the key, the name or the bytes.
  const opened = shared.filter(r => r.url.startsWith('http://127.0.0.1:5394/s/'));
  expect(opened.length).toBe(2);
  expect(opened.every(r => r.url === 'http://127.0.0.1:5394/s/')).toBe(true);
  expect(shared.filter(r => r.url.includes('/api/')).map(r => `${r.method} ${new URL(r.url).pathname}`)).toEqual([
    `GET /api/public/${id}`, `GET /api/public/${id}/content`, `GET /api/public/${id}`]);
  for (const r of [...shared, ...sent]) {
    const seen = [r.url, ...Object.values(r.headers), r.body.toString('latin1')].join('\n');
    for (const f of [key, key.toLowerCase(), key.slice(-24), encodeURIComponent(key), marker, name, encodeURIComponent(name)]) expect(seen.includes(f), `${r.method} ${r.url} carries a secret`).toBe(false);
  }
  await guest.close();

  // Replace keeps the version before: it saves from Version history until a manager deletes it.
  await page.goto('/#/drive');
  await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  await page.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: Buffer.from(`${marker} second`) });
  await page.getByRole('button', { name: 'Replace (new version)' }).click();
  await expect(page.getByRole('row').filter({ hasText: name }).getByText(`${marker.length + 7} B`).filter({ visible: true })).toHaveCount(1, { timeout: 20000 });
  await page.getByRole('button', { name: `Actions for ${name}` }).click();
  await page.getByRole('menuitem', { name: 'Version history' }).click();
  const versions = page.getByRole('dialog', { name: 'Version history' });
  await expect(versions.getByRole('row').filter({ hasText: 'Version 2' })).toContainText('Current');
  const [older] = await Promise.all([page.waitForEvent('download'), versions.getByRole('button', { name: 'Download version 1' }).click()]);
  expect(Buffer.compare(await readFile(await older.path()), content)).toBe(0);
  await expect(versions.getByRole('button', { name: 'Delete version 2' })).toHaveCount(0);
  await versions.getByRole('button', { name: 'Delete version 1' }).click();
  await page.getByRole('button', { name: 'Delete version', exact: true }).click();
  await expect(versions.getByRole('button', { name: 'Download version 1' })).toHaveCount(0, { timeout: 20000 });
  await expect(versions.getByRole('button', { name: 'Download version 2' })).toBeVisible();
  await versions.getByRole('button', { name: 'Close' }).last().click();

  const secrets = [marker, name, PASSPHRASE, recovery];
  const forms = secrets.flatMap(s => [s, encodeURIComponent(s), Buffer.from(s).toString('base64').slice(0, 16)]);
  expect(sent.some(r => r.url.includes('/api/vault-uploads/'))).toBe(true);
  for (const r of sent) {
    const seen = [r.url, ...Object.values(r.headers), r.body.toString('latin1')].join('\n');
    for (const f of forms) expect(seen.includes(f), `${r.method} ${r.url} carries a secret`).toBe(false);
  }
  recoveryKey = recovery;
  keyed = await page.context().storageState({ indexedDB: true });
});

test('a browser whose key came second keeps it aside and opens the account\'s with the recovery key', async ({ page: _ }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the account the test above set up');
  test.setTimeout(120000);
  expect(sendLate, 'the vault test above ran').toBeTruthy();
  sendLate();
  const confirm = late.getByRole('dialog', { name: "Confirm it's you" }), restore = late.getByRole('heading', { name: 'Restore your encryption key' });
  await expect(restore.or(confirm)).toBeVisible({ timeout: 20000 });
  if (await confirm.isVisible()) {
    await confirm.getByLabel('Password').fill('BrowserUpdated456!');
    await confirm.getByRole('button', { name: 'Confirm' }).click();
  }
  await expect(late.getByText('Another browser set up encryption for your account first')).toBeVisible({ timeout: 20000 });
  const saved = prefix => late.evaluate(p => Object.keys(localStorage).filter(k => k.startsWith(p)).length, prefix);
  expect([await saved('kydrive-vault-archive:'), await saved('kydrive-vault-key:')]).toEqual([1, 0]);
  await late.getByLabel('Recovery key').fill(recoveryKey);
  await late.getByLabel('Passphrase', { exact: true }).fill(LATE_PASSPHRASE);
  await late.getByLabel('Passphrase again').fill(LATE_PASSPHRASE);
  await late.getByRole('button', { name: 'Restore key' }).click();
  const opened = late.getByRole('button', { name: 'New', exact: true }), first = late.getByRole('button', { name: 'Open', exact: true });
  await expect(opened.or(first)).toBeVisible({ timeout: 20000 });
  await late.reload();
  await late.getByLabel('Passphrase', { exact: true }).fill(LATE_PASSPHRASE);
  await late.getByRole('button', { name: 'Unlock' }).click();
  await expect(opened.or(first)).toBeVisible({ timeout: 20000 });
  expect(await saved('kydrive-vault-archive:')).toBe(1);
  await late.context().close();
});

// Two tabs of one browser share the vault's storage and its Web Lock (rollback spec §4.4).
async function unlockedTab(context) {
  const tab = await context.newPage();
  await tab.goto('/');
  await tab.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await tab.getByRole('button', { name: 'Unlock' }).click();
  await expect(tab.getByRole('button', { name: 'New', exact: true })).toBeVisible({ timeout: 20000 });
  // Storage events reach a tab only for changes another tab made.
  await tab.evaluate(() => { globalThis.otherTabChanges = []; addEventListener('storage', e => globalThis.otherTabChanges.push({ key: e.key, value: e.newValue })); });
  return tab;
}
async function newFolder(tab, name) {
  await tab.getByRole('button', { name: 'New', exact: true }).click();
  await tab.getByRole('menuitem', { name: 'New folder' }).click();
  const dialog = tab.getByRole('dialog', { name: 'New folder' });
  await dialog.getByLabel('Folder name').fill(name);
  await dialog.getByRole('button', { name: 'Create' }).click();
}
const ITEM = /\/api\/vaults\/[^/]+\/items\/[^/]+$/;
const intents = tab => tab.evaluate(() => Object.keys(localStorage).filter(k => k.startsWith('kydrive-vault-intent:')));

test('two tabs write the same vault', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  const events = [], reads = [];
  const tab1 = await unlockedTab(context), tab2 = await unlockedTab(context);
  for (const [name, tab] of [['tab1', tab1], ['tab2', tab2]]) {
    tab.on('request', r => events.push(`${name} ${r.method()} ${new URL(r.url()).pathname}`));
    tab.on('requestfinished', r => events.push(`${name} done ${r.method()} ${new URL(r.url()).pathname}`));
    tab.on('request', r => { const u = new URL(r.url()); if (u.pathname.endsWith('/feed')) reads.push(u.searchParams.get('after')); });
  }
  let release, sending;
  const held = new Promise(r => { release = r; }), sent = new Promise(r => { sending = r; });
  let key1, key2;
  await tab1.route(ITEM, async route => { key1 = await intents(tab1); sending(); await held; await route.continue(); });
  await tab2.route(ITEM, async route => { key2 = await intents(tab2); await route.continue(); });
  const one = `one-${randomBytes(3).toString('hex')}`, two = `two-${randomBytes(3).toString('hex')}`;

  // Both start a write; tab1 holds the lock while its write is in flight.
  await newFolder(tab1, one);
  await sent;
  await newFolder(tab2, two);
  await tab2.waitForTimeout(1500);
  const items = () => events.filter(e => / POST /.test(e) && !e.includes(' done ') && ITEM.test(e.split(' ').at(-1)));
  expect(items().map(e => e.split(' ')[0])).toEqual(['tab1']); // exactly one sent first
  expect(key1).toHaveLength(1);

  // tab2 sends only after tab1's write was reconciled and the lock was free.
  release();
  await expect(tab1.getByRole('button', { name: one, exact: true })).toBeVisible({ timeout: 20000 });
  await expect(tab2.getByRole('button', { name: two, exact: true })).toBeVisible({ timeout: 20000 });
  expect(items().map(e => e.split(' ')[0])).toEqual(['tab1', 'tab2']);
  // tab2 continued its own verified feed over tab1's entry; neither tab read the whole feed again.
  await expect(tab2.getByRole('button', { name: one, exact: true })).toBeVisible();
  expect(reads.length).toBeGreaterThan(3);
  expect(reads).not.toContain('0');
  const at = e => events.indexOf(e);
  const tab1Done = events.findIndex(e => e.startsWith('tab1 done POST') && ITEM.test(e.split(' ').at(-1)));
  const tab1Reconciled = events.findIndex((e, i) => i > tab1Done && e.startsWith('tab1 done GET') && e.endsWith('/feed'));
  expect(tab1Reconciled).toBeGreaterThan(tab1Done);
  expect(at(items()[1])).toBeGreaterThan(tab1Reconciled);
  // tab2 stored its own intent under its own key; neither tab overwrote or removed the other's.
  expect(key2).toHaveLength(1);
  expect(key2[0]).not.toBe(key1[0]);
  expect((await tab1.evaluate(() => globalThis.otherTabChanges)).map(c => c.key)).not.toContain(key1[0]);
  expect((await tab2.evaluate(() => globalThis.otherTabChanges)).map(c => c.key)).not.toContain(key2[0]);
  expect(await intents(tab2)).toEqual([]);
  await context.close();
});

// Two browsers share no lock, only the server's line. Without that (an older server) both sign for the
// same place and one is refused: it signs again, a while later each time.
for (const line of [true, false]) test(`two browsers save at the same time${line ? '' : ' without a line'}, and every file is there once`, async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(180000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const known = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(known);
  const other = await browser.newContext({ baseURL: 'http://127.0.0.1:5394' });
  await withRecord(other);
  const tab2 = await other.newPage();
  await signIn(tab2);
  await tab2.goto('/');
  await tab2.getByRole('button', { name: 'Set up encryption' }).click();
  const confirm = tab2.getByRole('dialog', { name: "Confirm it's you" }), key = tab2.getByLabel('Recovery key', { exact: true });
  await expect(confirm.or(key)).toBeVisible({ timeout: 30000 });
  if (await confirm.isVisible()) {
    await confirm.getByLabel('Password').fill('BrowserUpdated456!');
    await confirm.getByRole('button', { name: 'Confirm' }).click();
  }
  await key.fill(recoveryKey);
  await tab2.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await tab2.getByLabel('Passphrase again').fill(PASSPHRASE);
  await tab2.getByRole('button', { name: 'Restore key' }).click();
  const files2 = tab2.getByRole('button', { name: 'New', exact: true }), earlier = tab2.getByRole('alert', { name: 'Nothing earlier to compare with' });
  await expect(files2.or(earlier)).toBeVisible({ timeout: 30000 });
  if (await earlier.isVisible()) await earlier.getByRole('button', { name: 'Open' }).click();
  await expect(files2).toBeVisible({ timeout: 20000 });

  const tab1 = await unlockedTab(known), run = randomBytes(3).toString('hex'), names = [];
  let refused = 0;
  for (const context of [known, other]) if (!line) await context.route('**/api/vaults/*/turns/**', route => route.fulfill({ status: 404, json: { error: 'Not found' } }));
  for (const context of [known, other]) context.on('response', r => { if (r.status() === 409 && r.request().method() === 'POST') refused++; });
  await Promise.all([tab1, tab2].map(async (tab, who) => {
    const mine = [1, 2, 3].map(n => `both-${run}-${who}-${n}.bin`), folder = `both-${run}-${who}`;
    names.push(...mine, folder);
    await tab.getByLabel('Choose files to upload').setInputFiles(mine.map(name => ({ name, mimeType: 'application/octet-stream', buffer: randomBytes(1000) })));
    await newFolder(tab, folder);
    for (const name of [...mine, folder]) await expect(tab.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 90000 });
  }));
  console.log(`two browsers${line ? '' : ' without a line'}: ${refused} refused`);
  if (!line) expect(refused).toBeGreaterThan(0);
  for (const tab of [tab1, tab2]) {
    await tab.getByRole('button', { name: 'Refresh' }).click();
    for (const name of names) await expect(tab.getByRole('button', { name, exact: true })).toHaveCount(1, { timeout: 20000 });
  }
  await known.close();
  await other.close();
});

test('two tabs write the same vault: the first tab closes mid-write and the second reconciles its intent', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  const tab1 = await unlockedTab(context), tab2 = await unlockedTab(context);
  let sending;
  const sent = new Promise(r => { sending = r; });
  let drop;
  const dropped = new Promise(r => { drop = r; });
  let gone;
  const aborted = new Promise(r => { gone = r; });
  // Never sent: aborted once tab1 is frozen, and before it closes (a request left pending is sent then).
  await tab1.route(ITEM, async route => { sending(); await dropped; await route.abort(); gone(); });
  const cancels = [], items = [];
  for (const [name, tab] of [['tab1', tab1], ['tab2', tab2]]) tab.on('request', r => {
    const path = new URL(r.url()).pathname;
    if (path.includes('/intents/')) cancels.push(`${name} ${path}`);
    if (name === 'tab2' && ITEM.test(path)) items.push(path);
  });
  await newFolder(tab1, `lost-${randomBytes(3).toString('hex')}`);
  await sent;
  const [key1] = await intents(tab1);
  const intent = JSON.parse(await tab1.evaluate(k => localStorage.getItem(k), key1));
  const two = `after-${randomBytes(3).toString('hex')}`;
  await newFolder(tab2, two);
  await tab2.waitForTimeout(1000);
  expect(items).toEqual([]); // waiting for tab1's lock
  // tab1 closes mid-write, holding the lock and its intent; the browser frees the lock. It is
  // frozen first, so its aborted request cannot run any more of its script.
  const cdp = await context.newCDPSession(tab1);
  await cdp.send('Page.setWebLifecycleState', { state: 'frozen' });
  drop();
  await aborted;
  await tab1.close();
  // Frozen, it could not give back its turn either: that ends 15 seconds after it was last asked for.
  await expect(tab2.getByRole('button', { name: two, exact: true })).toBeVisible({ timeout: 40000 });
  expect(cancels).toEqual([`tab2 ${new URL(`http://x/api/vaults/${intent.vault}/intents/${intent.intent_id}/cancel`).pathname}`]);
  expect(items).toHaveLength(1);
  expect(await intents(tab2)).toEqual([]);
  // It fitted one place only, which tab2's folder took: nothing is noted about it.
  expect(await tab2.evaluate(() => Object.keys(localStorage).filter(k => /^kydrive-vault-(cancelled|refused):/.test(k)))).toEqual([]);
  await context.close();
});

test('refuses a workspace whose encrypted folder the server no longer shows, and opens it again once it does', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  // What the server says of the workspace: another vault, none, or files that are not encrypted.
  let shows = {};
  const foreign = randomUUID(), asked = [], writes = [];
  await context.route(/\/api\/drive\/workspaces(\?|$)/, async route => {
    const answer = await route.fetch(), list = await answer.json();
    await route.fulfill({ response: answer, json: list.map(w => ({ ...w, ...shows })) });
  });
  context.on('request', r => { if (r.url().includes(foreign)) asked.push(`${r.method()} ${r.url()}`); });
  context.on('request', r => { if (r.method() !== 'GET' && /\/api\/(vaults|drive\/workspaces)\b/.test(r.url())) writes.push(r.url()); });
  const tab = await context.newPage(), refusal = tab.getByRole('alert', { name: "This isn't the encrypted folder this browser knows" });
  const open = async (as) => {
    shows = as;
    await tab.goto('/');
    const passphrase = tab.getByLabel('Passphrase', { exact: true });
    await expect(refusal.or(passphrase)).toBeVisible({ timeout: 20000 });
    if (await passphrase.isVisible()) { await passphrase.fill(PASSPHRASE); await tab.getByRole('button', { name: 'Unlock' }).click(); }
  };
  const known = () => tab.evaluate(() => Object.entries(localStorage).filter(([k]) => k.startsWith('kydrive-vault-workspace')).map(([k, v]) => [k.split(':')[0], v]));
  const files = tab.getByRole('button', { name: 'New', exact: true });
  await open({});
  await expect(files).toBeVisible({ timeout: 20000 });
  const before = await known();
  expect(before).toEqual([['kydrive-vault-workspace', expect.stringMatching(/^[0-9a-f-]{36}$/)]]);

  await open({ vault: '', items: 3 });
  await expect(refusal.getByText('shows this workspace as not encrypted')).toBeVisible({ timeout: 20000 });
  await expect(refusal.getByRole('button')).toHaveText(['Check again']);
  await expect(tab.locator('input[type=file]')).toHaveCount(0);
  await open({ vault: foreign, role: 'editor' });
  await expect(refusal.getByText('shows a different one')).toBeVisible({ timeout: 20000 });
  await expect(refusal.getByRole('button')).toHaveText(['Check again']);
  await open({ vault: '', items: 0 });
  await expect(refusal.getByText('shows none')).toBeVisible({ timeout: 20000 });
  expect(writes.filter(u => !u.includes(before[0][1]))).toEqual([]); // no new vault
  expect(asked).toEqual([]); // and nothing read from the other one
  await refusal.getByRole('button', { name: 'Start a new encrypted folder…' }).click();
  const dialog = tab.getByRole('dialog'), go = dialog.getByRole('button', { name: 'Start a new encrypted folder' });
  await expect(go).toBeDisabled();
  await tab.screenshot({ path: info.outputPath('refused.png') });
  await dialog.getByRole('button', { name: 'Cancel' }).click();
  // The server shows it again: Check again is enough, and the browser still knows it.
  shows = {};
  await refusal.getByRole('button', { name: 'Check again' }).click();
  await expect(files).toBeVisible({ timeout: 20000 });
  expect(await known()).toEqual(before);
  await context.close();
});

test('a reload while an upload is still saving asks first', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  const tab = await unlockedTab(context);
  // The version is saved; its item (the file's place in the folder) is held in flight.
  let release, reached;
  const held = new Promise(r => { release = r; }), placing = new Promise(r => { reached = r; });
  await tab.route(ITEM, async route => { reached(); await held; await route.continue(); });
  const name = `saving-${randomBytes(3).toString('hex')}.bin`;
  await tab.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: randomBytes(1000) });
  await placing;
  await expect(tab.getByText('Still saving. Keep this page open until it finishes.')).toBeVisible();
  // The browser asks before the reload; staying keeps the page and the upload going.
  const asked = [];
  tab.once('dialog', async d => { asked.push(d.type()); await d.dismiss(); });
  await tab.reload({ timeout: 3000 }).catch(() => {});
  expect(asked).toEqual(['beforeunload']);
  release();
  await expect(tab.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  await expect(tab.getByText('Still saving. Keep this page open until it finishes.')).toHaveCount(0);
  // Saved: the reload goes ahead without asking.
  tab.on('dialog', d => { asked.push(d.type()); void d.dismiss(); });
  await tab.reload();
  expect(asked).toEqual(['beforeunload']);
  await context.close();
});

test('a page closed between saving a file and placing it: the next opening puts it into its folder', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  const tab = await unlockedTab(context);
  let reached, drop;
  const placing = new Promise(r => { reached = r; }), dropped = new Promise(r => { drop = r; });
  await tab.route(ITEM, async route => { reached(); await dropped; await route.abort(); });
  const name = `closed-${randomBytes(3).toString('hex')}.bin`, content = randomBytes(1000);
  await tab.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: content });
  await placing;
  const notes = t => t.evaluate(() => Object.entries(localStorage).filter(([k]) => k.startsWith('kydrive-vault-upload:')));
  const [[, sealed], ...more] = await notes(tab);
  expect(more).toEqual([]);
  expect(Buffer.from(sealed, 'base64').toString('latin1')).not.toContain(name);
  const cdp = await context.newCDPSession(tab); // as in the test of two tabs
  await cdp.send('Page.setWebLifecycleState', { state: 'frozen' });
  drop();
  await tab.close();
  const next = await unlockedTab(context);
  await expect(next.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  expect(await notes(next)).toEqual([]);
  const [download] = await Promise.all([next.waitForEvent('download'), next.getByRole('button', { name, exact: true }).click()]);
  expect(Buffer.compare(await readFile(await download.path()), content)).toBe(0);
  await context.close();
});

test('a page closed while a file was being sent: the next opening asks for the file', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  const tab = await unlockedTab(context);
  let reached;
  const sending = new Promise(r => { reached = r; });
  await tab.route('**/api/vault-uploads/*', route => route.request().method() === 'PUT' ? reached() : route.fallback()); // never answered
  const name = `unsent-${randomBytes(3).toString('hex')}.bin`, content = randomBytes(1000), pick = { name, mimeType: 'application/octet-stream', buffer: content };
  await tab.getByLabel('Choose files to upload').setInputFiles(pick);
  await sending;
  await tab.close();
  const next = await unlockedTab(context), asks = next.getByRole('status').filter({ hasText: `Please choose ${name} again.` });
  await expect(asks).toBeVisible({ timeout: 20000 });
  await expect(next.getByRole('button', { name, exact: true })).toHaveCount(0);
  await asks.screenshot({ path: info.outputPath('choose-again.png') });
  await next.getByRole('button', { name: `Choose ${name} again` }).click();
  await next.getByLabel('Choose the file again').setInputFiles(pick);
  await expect(next.getByRole('button', { name, exact: true })).toHaveCount(1, { timeout: 20000 });
  await expect(asks).toHaveCount(0);
  const [download] = await Promise.all([next.waitForEvent('download'), next.getByRole('button', { name, exact: true }).click()]);
  expect(Buffer.compare(await readFile(await download.path()), content)).toBe(0);
  await next.reload();
  await next.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await next.getByRole('button', { name: 'Unlock' }).click();
  await expect(next.getByRole('button', { name, exact: true })).toHaveCount(1, { timeout: 20000 });
  await expect(asks).toHaveCount(0);
  await context.close();
});

test('a connection lost while a file is being saved does not save it twice', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the first test made');
  test.setTimeout(180000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
  await withRecord(context);
  const tab = await unlockedTab(context);
  let lost = false, step = null;
  await tab.route('**/api/**', async route => {
    if (lost) return route.abort('connectionfailed');
    const request = route.request();
    if (!step || request.method() !== 'POST' || !step.test(request.url())) return route.fallback();
    // The server takes it, and its answer never comes.
    step = null;
    await route.fetch();
    lost = true;
    await route.abort('connectionfailed');
  });
  const suffix = randomBytes(3).toString('hex'), files = [];
  for (const [at, retry] of [[/\/complete$/, false], [/\/items\//, false], [/\/items\//, true]]) {
    const name = `lost-${files.length}-${suffix}.bin`;
    files.push(name);
    step = at;
    await tab.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: randomBytes(1000) });
    await expect(tab.getByText('This file may already be saved. Checking again…')).toBeVisible({ timeout: 30000 });
    if (retry) await expect(tab.getByText(/^This file may already be saved, but the connection was lost/)).toBeVisible({ timeout: 60000 });
    lost = false;
    if (retry) await tab.getByRole('button', { name: 'Retry' }).click();
    await expect(tab.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 40000 });
  }
  await tab.unroute('**/api/**');
  await tab.getByRole('button', { name: 'Refresh' }).click();
  for (const name of files) await expect(tab.getByRole('button', { name, exact: true })).toHaveCount(1);
  await expect(tab.locator('.drive-table button.drive-file-name', { hasText: suffix })).toHaveCount(files.length);
  await context.close();
});

// The computer's clock against the server's and a real witness's: the whole page, the WebAssembly's
// time included, reads the shifted Date.
test('a clock that is off: a little opens and saves, more says so, and nothing is lost or linked again', async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the first test made');
  test.setTimeout(240000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394', timezoneId: 'Asia/Tokyo' }); // the text names the zone
  await withRecord(context);
  await context.addInitScript(() => {
    const Real = Date, off = () => Number(localStorage.getItem('test-clock') ?? 0);
    globalThis.Date = class extends Real { constructor(...a) { if (a.length) super(...a); else super(Real.now() + off()); } static now() { return Real.now() + off(); } };
  });
  const tab = await context.newPage();
  const clock = ms => tab.evaluate(v => localStorage.setItem('test-clock', String(v)), ms);
  const devices = async () => (await (await context.request.get('/api/devices')).json()).map(d => d.id).sort();
  const wrong = tab.getByRole('alert', { name: "Check your computer's clock" }), again = tab.getByRole('button', { name: 'Try again' });
  const unlock = async () => {
    await tab.goto('/');
    await tab.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
    await tab.getByRole('button', { name: 'Unlock' }).click();
  };
  const choose = name => tab.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: randomBytes(1000) });
  const strict = /did not verify|could not be checked|no longer recognises|Invalid device credential/;
  await tab.goto('/');
  const linked = await devices(), suffix = randomBytes(3).toString('hex');

  for (const [ms, name] of [[-2000, '2s-slow'], [-90000, '90s-slow'], [240000, '4m-fast']]) {
    await clock(ms);
    await unlock();
    await expect(tab.getByRole('button', { name: 'Upload files' }).first()).toBeVisible({ timeout: 30000 });
    await choose(`${name}-${suffix}.bin`);
    await expect(tab.getByRole('button', { name: `${name}-${suffix}.bin`, exact: true })).toBeVisible({ timeout: 30000 });
    await expect(tab.getByText('Still saving. Keep this page open until it finishes.')).toHaveCount(0);
    await expect(wrong).toHaveCount(0);
  }

  for (const [ms, name] of [[-180000, '3m-slow'], [360000, '6m-fast'], [-360000, '6m-slow']]) {
    // Wrong before the workspace opens.
    await clock(ms);
    await unlock();
    await expect(wrong).toContainText(/Your computer's clock is wrong\. It shows .+ GMT\+9\. Set the time and the time zone to automatic and try again\. If the time and the time zone shown are right, tell your administrator\./, { timeout: 30000 });
    await again.click();
    await expect(wrong).toBeVisible({ timeout: 30000 });
    expect(await tab.locator('body').innerText()).not.toMatch(strict);
    await clock(0);
    await again.click();
    await expect(tab.getByRole('button', { name: `2s-slow-${suffix}.bin`, exact: true })).toBeVisible({ timeout: 30000 });
    // And while it is open: the files stay, and so does what is being saved.
    await clock(ms);
    await choose(`${name}-${suffix}.bin`);
    await expect(wrong).toBeVisible({ timeout: 30000 });
    await expect(tab.getByRole('button', { name: `2s-slow-${suffix}.bin`, exact: true })).toBeVisible();
    expect(await tab.locator('body').innerText()).not.toMatch(strict);
    if (name === '3m-slow') await tab.screenshot({ path: info.outputPath('clock.png') });
    await clock(0);
    await again.click();
    await expect(wrong).toHaveCount(0, { timeout: 30000 });
    await tab.getByRole('button', { name: 'Retry' }).click();
    await expect(tab.getByRole('button', { name: `${name}-${suffix}.bin`, exact: true })).toBeVisible({ timeout: 30000 });
  }
  expect(await devices()).toEqual(linked);
  await context.close();

  // A browser that has no link yet gets none, however often the page is loaded and tried.
  const fresh = await browser.newContext({ baseURL: 'http://127.0.0.1:5394' });
  await withRecord(fresh);
  await fresh.addInitScript(() => { const Real = Date; globalThis.Date = class extends Real { constructor(...a) { if (a.length) super(...a); else super(Real.now() + 360000); } static now() { return Real.now() + 360000; } }; });
  const first = await fresh.newPage();
  await signIn(first);
  for (let i = 0; i < 2; i++) {
    await first.goto('/');
    await first.getByRole('button', { name: 'Set up encryption' }).click();
    const confirm = first.getByRole('dialog', { name: "Confirm it's you" }), says = first.getByRole('alert', { name: "Check your computer's clock" });
    await expect(says.or(confirm)).toBeVisible({ timeout: 30000 });
    if (await confirm.isVisible()) {
      await confirm.getByLabel('Password').fill('BrowserUpdated456!');
      await confirm.getByRole('button', { name: 'Confirm' }).click();
    }
    await expect(says).toBeVisible({ timeout: 30000 });
  }
  expect((await (await fresh.request.get('/api/devices')).json()).map(d => d.id).sort()).toEqual(linked);
  await fresh.close();
});

// A save that did not happen leaves nothing behind: the page signs the same encrypted file for the
// place there is now and sends only that.
for (const [what, fail] of [['never arrives', route => route.abort('connectionfailed')], ['is answered 503', route => route.fulfill({ status: 503, json: { error: 'busy' } })]])
  test(`a save that ${what} is sent again without a new upload, and the workspace opens after it`, async ({ browser }, info) => {
    test.skip(info.project.name !== 'light-1280', 'the vault the first test made');
    test.setTimeout(120000);
    expect(keyed, 'the vault test above ran').toBeTruthy();
    const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394' });
    await withRecord(context);
    const tab = await unlockedTab(context), sent = [], parts = [];
    tab.on('request', r => { if (r.method() === 'PUT' && r.url().includes('/api/vault-uploads/')) parts.push(r.url()); });
    await tab.route('**/api/vault-uploads/*/complete', route => sent.push(route.request().url()) === 1 ? fail(route) : route.fallback());
    const name = `again-${randomBytes(3).toString('hex')}.bin`, file = tab.getByRole('button', { name, exact: true });
    await tab.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: randomBytes(1000) });
    await expect(file).toBeVisible({ timeout: 40000 });
    expect(sent).toHaveLength(2);
    expect(new Set(sent).size).toBe(1); // the same session
    expect(parts).toHaveLength(1);
    expect(await tab.evaluate(() => Object.keys(localStorage).filter(k => /^kydrive-vault-(cancelled|intent|refused):/.test(k)))).toEqual([]);
    await tab.getByRole('button', { name: 'Refresh' }).click();
    await expect(file).toHaveCount(1);
    await tab.close();
    const later = await unlockedTab(context);
    await expect(later.getByRole('button', { name, exact: true })).toHaveCount(1, { timeout: 20000 });
    await context.close();
  });

// The download saves every file with its name and folder: into a folder where the browser can
// write into one (here a folder of the browser's own storage), else as a zip file. The server
// refuses the first requests for content as it does at its limit of requests.
for (const way of ['a folder', 'a zip file']) test(`download all files into ${way}`, async ({ browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'the vault the test above made');
  test.setTimeout(120000);
  expect(keyed, 'the vault test above ran').toBeTruthy();
  const context = await browser.newContext({ storageState: keyed, baseURL: 'http://127.0.0.1:5394', acceptDownloads: true });
  await withRecord(context);
  await context.addInitScript(zip => {
    globalThis.showDirectoryPicker = zip ? undefined : async () => (await navigator.storage.getDirectory()).getDirectoryHandle('chosen', { create: true });
  }, way === 'a zip file');
  const tab = await unlockedTab(context);
  const content = randomBytes(5000), run = randomBytes(3).toString('hex'), folder = `trip-${run}`, name = `what?-${run}.txt`;
  await newFolder(tab, folder);
  await tab.getByRole('button', { name: folder, exact: true }).click();
  await tab.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'text/plain', buffer: content });
  await expect(tab.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  let refused = 0;
  await tab.route(/\/files\/[^/]+\/versions\/\d+$/, route => refused++ < 2 ? route.fulfill({ status: 429, headers: { 'Retry-After': '1' }, json: { error: 'rate_limit_exceeded' } }) : route.fallback());
  await tab.getByRole('button', { name: 'Download all my files' }).click();
  const dialog = tab.getByRole('dialog');
  await expect(dialog.getByText('The files are saved without encryption. Anyone who can use this computer or phone can read them.')).toBeVisible();
  await dialog.getByRole('button', { name: 'Continue' }).click();
  const path = `My files/${folder}/what_-${run}.txt`;
  await expect(dialog.getByText(`My files/${folder}/${name} → ${path}`)).toBeVisible({ timeout: 20000 });
  if (way === 'a folder') {
    await dialog.getByRole('button', { name: 'Choose a folder and download' }).click();
    await expect(tab.getByRole('dialog', { name: 'Download finished', exact: true })).toBeVisible({ timeout: 30000 });
    const saved = await tab.evaluate(async parts => {
      let at = await (await navigator.storage.getDirectory()).getDirectoryHandle('chosen');
      for (const p of parts.slice(0, -1)) at = await at.getDirectoryHandle(p);
      return [...new Uint8Array(await (await (await at.getFileHandle(parts.at(-1))).getFile()).arrayBuffer())];
    }, path.split('/'));
    expect(Buffer.compare(Buffer.from(saved), content)).toBe(0);
    // What was saved is remembered under the account's key: the next download knows it, and its name is nowhere in clear text.
    const record = await tab.evaluate(() => new Promise((resolve, reject) => {
      const open = indexedDB.open('kydrive-vault-history');
      open.onerror = () => reject(open.error);
      open.onsuccess = () => {
        const store = open.result.transaction('history').objectStore('history'), keys = store.getAllKeys(), values = store.getAll();
        values.onsuccess = () => { open.result.close(); resolve(values.result[keys.result.findIndex(k => String(k).endsWith(':export-folder'))]); };
      };
    }));
    expect(typeof record).toBe('string');
    expect(Buffer.from(record, 'base64').toString('latin1')).not.toContain(run);
    await tab.getByRole('dialog').getByRole('button', { name: 'Close' }).click();
    await tab.getByRole('button', { name: 'Download all my files' }).click();
    await dialog.getByRole('button', { name: 'Continue' }).click();
    await expect(dialog.getByText(/^This browser saved .* before\. Choose the same folder to go on/)).toBeVisible({ timeout: 20000 });
  } else {
    await dialog.getByRole('button', { name: 'Start download' }).click();
    const give = dialog.getByRole('button', { name: /^Save .* 1\.zip$/ });
    await expect(give).toBeVisible({ timeout: 30000 });
    const [download] = await Promise.all([tab.waitForEvent('download'), give.click()]);
    await expect(tab.getByRole('dialog', { name: 'Download finished', exact: true })).toBeVisible();
    // The zip is not compressed: the file's bytes follow its name.
    const zip = await readFile(await download.path());
    expect(zip.includes(Buffer.concat([Buffer.from(path), content]))).toBe(true);
  }
  expect(refused).toBeGreaterThan(2);
  await tab.getByRole('dialog').getByRole('button', { name: way === 'a folder' ? 'Cancel' : 'Close' }).click();
  await expect(tab.getByRole('button', { name, exact: true }).or(tab.getByRole('button', { name: folder, exact: true }))).toBeVisible({ timeout: 20000 });
  await context.close();
});
