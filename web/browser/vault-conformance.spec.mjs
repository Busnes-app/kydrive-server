import { execFileSync } from 'node:child_process';
import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { test, expect } from '@playwright/test';

// The rollback-protection conformance suite (pkg/vaultclient/vaulttest) against the web client's
// device in WebAssembly, storing in Chromium's real localStorage: cmd/vault-browser's
// TestWebConformance, compiled as a js/wasm test binary and run in a page. Node has no
// localStorage of its own, so the Go WebAssembly step in CI cannot run it there.
const root = fileURLToPath(new URL('../../', import.meta.url));
const binary = `${root}.browser/vault-browser.test.wasm`;
const ORIGIN = 'http://conformance.test';

test('vault rollback conformance in browser storage', async ({ page }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one run is enough');
  test.setTimeout(240000);
  execFileSync('go', ['test', '-c', '-o', binary, './cmd/vault-browser'], { cwd: root, env: { ...process.env, GOOS: 'js', GOARCH: 'wasm', CGO_ENABLED: '0' }, stdio: 'inherit' });
  const goroot = execFileSync('go', ['env', 'GOROOT'], { cwd: root, encoding: 'utf8' }).trim();
  const files = {
    '/': ['text/html', '<!doctype html><meta charset="utf-8"><title>conformance</title><script src="/wasm_exec.js"></script>'],
    '/wasm_exec.js': ['text/javascript', await readFile(`${goroot}/lib/wasm/wasm_exec.js`)],
    '/test.wasm': ['application/wasm', await readFile(binary)],
  };
  await page.route(`${ORIGIN}/**`, route => {
    const file = files[new URL(route.request().url()).pathname];
    return file ? route.fulfill({ contentType: file[0], body: file[1] }) : route.fulfill({ status: 404 });
  });
  const output = [];
  page.on('console', m => output.push(m.text()));
  await page.goto(`${ORIGIN}/`);
  const code = await page.evaluate(async () => {
    const go = new globalThis.Go();
    let code = -1;
    go.argv = ['vault-browser.test', '-test.run', '^TestWebConformance$', '-test.v'];
    // Without localStorage the test fails rather than skips.
    go.env = { KYDRIVE_REQUIRE_BROWSER_STORAGE: '1' };
    go.exit = c => { code = c; };
    const { instance } = await WebAssembly.instantiateStreaming(fetch('/test.wasm'), go.importObject);
    await go.run(instance);
    return code;
  });
  const log = output.join('\n');
  expect(code, log).toBe(0);
  expect(log).toContain('--- PASS: TestWebConformance');
  expect(log).not.toContain('--- SKIP');
});
