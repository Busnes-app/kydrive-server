import { randomBytes } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { test, expect } from '@playwright/test';

// The web vault against the compiled server with vault keys and a real witness (server.mjs
// --vault). One account gets one My files vault, so it runs in one project only.
test.use({ baseURL: 'http://127.0.0.1:5394' });

const PASSPHRASE = 'browser vault passphrase 42';
const NOTICE = "Code not verified: you're trusting Krotri's server for this page.";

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

test('set up a key, see the recovery key once, create My files vault, upload and download, leaking nothing', async ({ page }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one account, one vault');
  const sent = [];
  page.on('request', r => sent.push({ method: r.method(), url: r.url(), headers: r.headers(), body: r.postDataBuffer() ?? Buffer.alloc(0) }));
  await signIn(page);
  const marker = `PLAINTEXT-${randomBytes(8).toString('hex')}`;
  const content = Buffer.concat([Buffer.from(marker), randomBytes(300000), Buffer.from(marker)]);
  const name = `secret-${randomBytes(4).toString('hex')}.bin`;

  await page.goto('/');
  await expect(page.getByText(NOTICE)).toBeVisible();
  await page.getByRole('button', { name: 'Set up encryption' }).click();
  const confirm = page.getByRole('dialog', { name: "Confirm it's you" });
  await expect(page.getByLabel('Passphrase', { exact: true }).or(confirm)).toBeVisible({ timeout: 20000 });
  if (await confirm.isVisible()) {
    await confirm.getByLabel('Password').fill('BrowserUpdated456!');
    await confirm.getByRole('button', { name: 'Confirm' }).click();
  }
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByLabel('Passphrase again').fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Create encryption key' }).click();
  const shown = page.getByLabel('Recovery key', { exact: true });
  await expect(shown).toBeVisible({ timeout: 20000 });
  const recovery = (await shown.textContent()).trim();
  expect(recovery.length).toBeGreaterThan(20);
  await expect(page.getByText(/nobody can open your personal files again/)).toBeVisible();
  await page.getByRole('button', { name: 'I saved my recovery key' }).click();
  await expect(page.getByText('No files here yet')).toBeVisible({ timeout: 20000 });
  await expect(page.getByText(recovery)).toHaveCount(0);
  const mine = (await (await page.request.get('/api/drive/workspaces')).json()).find(w => w.kind === 'personal');
  expect(mine.vault).toMatch(/^[0-9a-f-]{36}$/);

  await page.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: content });
  await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });
  const [download] = await Promise.all([page.waitForEvent('download'), page.getByRole('button', { name, exact: true }).click()]);
  expect(download.suggestedFilename()).toBe(name);
  expect(Buffer.compare(await readFile(await download.path()), content)).toBe(0);

  // After a reload the key unlocks with the passphrase and the verified listing shows the name.
  await page.reload();
  await page.getByLabel('Passphrase', { exact: true }).fill(PASSPHRASE);
  await page.getByRole('button', { name: 'Unlock' }).click();
  await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 20000 });

  // The shipped vault WebAssembly gives ky-primitives' frozen kydrive safety numbers, either order.
  const vectors = JSON.parse(await readFile(new URL('../../cmd/vault-browser/testdata/safety-number.json', import.meta.url), 'utf8'));
  for (const c of vectors.numbers.filter(v => v.app === 'kydrive')) {
    for (const [A, B] of [[c.a, c.b], [c.b, c.a]]) {
      expect(JSON.parse(await page.evaluate(input => globalThis.kyDriveVault('safetyNumber', input), JSON.stringify({ A, B }))).value, c.note).toBe(c.digits);
    }
  }

  const secrets = [marker, name, PASSPHRASE, recovery];
  const forms = secrets.flatMap(s => [s, encodeURIComponent(s), Buffer.from(s).toString('base64').slice(0, 16)]);
  expect(sent.some(r => r.url.includes('/api/vault-uploads/'))).toBe(true);
  for (const r of sent) {
    const seen = [r.url, ...Object.values(r.headers), r.body.toString('latin1')].join('\n');
    for (const f of forms) expect(seen.includes(f), `${r.method} ${r.url} carries a secret`).toBe(false);
  }
});
