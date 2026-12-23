import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readdirSync } from 'node:fs';
import { expect, test } from '@playwright/test';

const sri = bytes => `sha384-${createHash('sha384').update(bytes).digest('base64')}`;

test.beforeEach(({}, info) => {
  test.skip(info.project.name !== 'light-1280', 'manifest, SRI and CSP do not vary by theme or viewport');
});

test('the embedded server serves every manifest byte and enforces SRI on the entries', async ({ page, request }) => {
  const manifest = JSON.parse(execFileSync(process.execPath, [
    'release-assets.mjs', 'manifest', '0.0.0', 'stable', '2', '1', 'a'.repeat(40), '2026-12-02T12:00:00Z',
  ], { encoding: 'utf8' }));
  expect(manifest.type).toBe('kyverify-release/1');
  const built = readdirSync('dist', { recursive: true, withFileTypes: true });
  // The gzip copies (dist/_gz) are no paths of their own: each is sent for its file, below.
  const expectedPaths = built.filter(e => !/^dist\/_gz(\/|$)/.test(e.parentPath))
    .filter(e => e.isFile() && !/^(\.gitkeep|\.kyverify-csp)$|\.(html|png|ico)$/i.test(e.name))
    .map(e => `${e.parentPath.slice('dist'.length)}/${e.name}`).sort();
  expect(Object.keys(manifest.files).sort()).toEqual(expectedPaths);
  const packed = new Set(built.filter(e => e.isFile() && e.parentPath.startsWith('dist/_gz')).map(e => `${e.parentPath.slice('dist/_gz'.length)}/${e.name}`));
  expect([...packed].some(p => p.endsWith('.wasm'))).toBe(true);
  for (const [path, hash] of Object.entries({ ...manifest.files, ...manifest.documents })) {
    for (const coding of ['gzip', 'identity']) {
      const response = await request.get(path === '/index.html' ? '/' : path, { headers: { 'accept-encoding': coding } });
      expect(response.ok(), path).toBe(true);
      expect(response.headers()['content-encoding'], path).toBe(coding === 'gzip' && packed.has(path) ? 'gzip' : undefined);
      expect(sri(await response.body()), path).toBe(hash);
      await response.dispose();
    }
  }
  for (const path of ['/.kyverify-csp', '/sw.js', '/excalidraw/fonts/Xiaolai/', '/excalidraw/fonts/Xiaolai/missing.woff2']) {
    expect((await request.get(path)).status(), path).toBe(404);
  }
  for (const path of ['/', '/whiteboard.html']) {
    const response = await page.goto(path);
    expect(response.headers()['content-security-policy']).toBe(manifest.csp);
    expect(response.headers()['integrity-policy']).toBe('blocked-destinations=(script)');
    const script = page.locator('script');
    await expect(script).toHaveCount(1);
    await expect(script).toHaveAttribute('integrity', manifest.files[await script.getAttribute('src')]);
    const style = page.locator('link[rel=stylesheet]');
    await expect(style).toHaveCount(1);
    await expect(style).toHaveAttribute('integrity', manifest.files[await style.getAttribute('href')]);
  }
});

test('the release CSP compiles the vault WebAssembly fetched with its integrity, and nothing else', async ({ page }) => {
  const manifest = JSON.parse(execFileSync(process.execPath, [
    'release-assets.mjs', 'manifest', '0.0.0', 'stable', '2', '1', 'a'.repeat(40), '2026-12-02T12:00:00Z',
  ], { encoding: 'utf8' }));
  const [path, integrity] = Object.entries(manifest.files).find(([p]) => p.endsWith('.wasm'));
  await page.goto('/');
  const result = await page.evaluate(async ({ path, integrity }) => {
    const response = await fetch(path, { integrity });
    const type = response.headers.get('content-type');
    const compiled = await WebAssembly.compile(await response.arrayBuffer()).then(() => 'compiled', e => e.message);
    const forged = await fetch(path, { integrity: 'sha384-' + 'A'.repeat(64) }).then(() => 'loaded', () => 'refused');
    return { type, compiled, forged };
  }, { path, integrity });
  expect(result).toEqual({ type: 'application/wasm', compiled: 'compiled', forged: 'refused' });
});

test('the production CSP blocks a static inline script while loading the integrity-tagged entry module', async ({ page }) => {
  await page.addInitScript(() => {
    document.addEventListener('securitypolicyviolation', event => {
      if (event.blockedURI === 'inline') document.documentElement.dataset.inlineViolation = event.effectiveDirective;
    });
  });
  await page.route('/', async route => {
    const response = await route.fetch();
    const body = (await response.text()).replace('</body>', '<script>document.documentElement.dataset.inlineRan = "yes";</script></body>');
    await route.fulfill({ response, body });
  });
  await page.goto('/');
  await expect(page.getByRole('button', { name: 'Sign in', exact: true })).toBeVisible();
  await expect(page.locator('html')).toHaveAttribute('data-inline-violation', 'script-src-elem');
  expect(await page.locator('html').getAttribute('data-inline-ran')).toBeNull();
});
