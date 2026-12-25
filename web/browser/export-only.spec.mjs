import { execFileSync, spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { mkdtemp, readFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { test, expect } from '@playwright/test';

// The way out of an organization that stopped, in Chromium and with nothing replaced in the page:
// internal/api's TestServeExportBrowser is a multi-tenant server with a real checkpoint witness and
// a KyIdentity that hands over the account's key. Which routes the sign-in reaches is checked by
// internal/api's TestExportOnlySignInReachesNothingElse.
const root = fileURLToPath(new URL('../../', import.meta.url)), LISTEN = '127.0.0.1:5396', APP = `http://${LISTEN}`;
const binary = `${root}.browser/api.test`;
test.use({ baseURL: APP, ignoreHTTPSErrors: true, actionTimeout: 30000 });

let server, log = '';
test.beforeAll(async ({}, info) => {
  if (info.project.name !== 'light-1280') return;
  test.setTimeout(240000);
  execFileSync('go', ['test', '-c', '-o', binary, './internal/api'], { cwd: root, stdio: 'inherit' });
  server = spawn(binary, ['-test.run', '^TestServeExportBrowser$', '-test.v'], { cwd: `${root}internal/api`, env: { ...process.env, KYDRIVE_BROWSER_LISTEN: LISTEN } });
  for (const out of [server.stdout, server.stderr]) out.on('data', d => { log += d; });
  await expect(async () => { expect((await fetch(`${APP}/livez`)).ok).toBe(true); }).toPass({ timeout: 30000 });
});
test.afterAll(() => { server?.kill('SIGKILL'); });

test('files encrypted before an organization stopped are downloaded after it, whole', async ({ page, browser }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one run is enough');
  test.setTimeout(180000);
  const files = { 'Übersicht.txt': randomBytes(1234), 'large.bin': randomBytes(9 << 20) };
  // An ordinary sign-in sets the account up and stores the files, one of them in a folder.
  await page.goto('/');
  await page.getByRole('alert', { name: 'Your new encrypted workspace is ready' }).getByRole('button', { name: 'Start' }).click({ timeout: 60000 });
  const upload = async name => {
    await page.getByLabel('Choose files to upload').setInputFiles({ name, mimeType: 'application/octet-stream', buffer: files[name] });
    await expect(page.getByRole('button', { name, exact: true })).toBeVisible({ timeout: 30000 });
  };
  await upload('Übersicht.txt');
  await page.getByRole('button', { name: 'New', exact: true }).click();
  await page.getByRole('menuitem', { name: 'New folder' }).click();
  const folder = page.getByRole('dialog', { name: 'New folder' });
  await folder.getByLabel('Folder name').fill('Trips');
  await folder.getByRole('button', { name: 'Create' }).click();
  await page.getByRole('button', { name: 'Trips', exact: true }).click();
  await upload('large.bin');

  expect((await fetch(`${APP}/__test/stop`, { method: 'POST' })).ok).toBe(true);
  // Twice from a browser that knows nothing of the account: into a folder, and as a zip file.
  for (const way of ['folder', 'zip']) {
    const context = await browser.newContext({ baseURL: APP, ignoreHTTPSErrors: true, acceptDownloads: true });
    // The page's own storage stands in for the folder somebody chooses in the system's window.
    await context.addInitScript(way => { window.showDirectoryPicker = way === 'folder' ? () => navigator.storage.getDirectory() : undefined; }, way);
    const p = await context.newPage(), writes = new Set();
    p.on('request', r => { if (r.url().startsWith(`${APP}/api/`) && r.method() !== 'GET') writes.add(`${r.method()} ${new URL(r.url()).pathname.replace(/[0-9a-f]{64}$/, '{log}')}`); });
    await p.goto('/');
    await expect(p.getByRole('heading', { name: 'Download your files' })).toBeVisible({ timeout: 30000 });
    await p.getByRole('button', { name: 'Download all my files' }).click({ timeout: 30000 });
    const dialog = p.getByRole('dialog');
    await dialog.getByRole('button', { name: 'Continue' }).click();
    await dialog.getByRole('button', { name: way === 'folder' ? 'Choose a folder and download' : 'Start download' }).click({ timeout: 30000 });
    const got = {};
    if (way === 'folder') {
      await expect(dialog.getByText('2 of 2 files saved.')).toBeVisible({ timeout: 60000 });
      const read = await p.evaluate(async () => {
        const out = {}, base64 = async f => new Promise(done => { const r = new FileReader(); r.onload = () => done(r.result.split(',')[1]); r.readAsDataURL(f); });
        const walk = async (dir, at) => { for await (const [name, h] of dir) if (h.kind === 'directory') await walk(h, `${at}${name}/`); else out[at + name] = await base64(await h.getFile()); };
        await walk(await navigator.storage.getDirectory(), '');
        return out;
      });
      for (const [path, data] of Object.entries(read)) got[path] = Buffer.from(data, 'base64');
    } else {
      const [download] = await Promise.all([p.waitForEvent('download'), dialog.getByRole('button', { name: /^Save .+ 1\.zip$/ }).click({ timeout: 60000 })]);
      const dir = await mkdtemp(join(tmpdir(), 'ky-export-'));
      try {
        execFileSync('python3', ['-c', 'import sys, zipfile; z = zipfile.ZipFile(sys.argv[1]); assert z.testzip() is None; z.extractall(sys.argv[2])', await download.path(), dir]);
        for (const path of ['My files/Übersicht.txt', 'My files/Trips/large.bin']) got[path] = await readFile(join(dir, path));
      } finally { await rm(dir, { recursive: true, force: true }); }
      await expect(dialog.getByText('2 of 2 files saved.')).toBeVisible({ timeout: 30000 });
    }
    expect(Object.keys(got).filter(path => !path.startsWith('Download list ')).sort()).toEqual(['My files/Trips/large.bin', 'My files/Übersicht.txt']);
    expect(got['My files/Übersicht.txt'].equals(files['Übersicht.txt'])).toBe(true);
    expect(got['My files/Trips/large.bin'].equals(files['large.bin'])).toBe(true);
    // The page asked for nothing but the sign-in, the link of this browser and checkpoints.
    expect([...writes].sort()).toEqual(['POST /api/auth/sso/keyring-binding', 'POST /api/devices/approve', 'POST /api/sso/kysignon/start', 'POST /api/vault-browser/token']);
    await context.close();
  }
  const ended = once(server, 'exit');
  await fetch(`${APP}/__test/quit`, { method: 'POST' }).catch(() => {});
  expect((await ended)[0], log.slice(-4000)).toBe(0);
});
