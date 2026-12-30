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

// run serves the compiled test binary to a page and runs the tests matching pattern in it,
// returning the exit code, the console output and the instance's linear memory at the end.
let compiled = false;
async function run(page, pattern) {
  if (!compiled) {
    execFileSync('go', ['test', '-c', '-o', binary, './cmd/vault-browser'], { cwd: root, env: { ...process.env, GOOS: 'js', GOARCH: 'wasm', CGO_ENABLED: '0' }, stdio: 'inherit' });
    compiled = true;
  }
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
  const { code, memory } = await page.evaluate(async run => {
    const go = new globalThis.Go();
    let code = -1;
    go.argv = ['vault-browser.test', '-test.run', run, '-test.v'];
    // Without localStorage the test fails rather than skips.
    go.env = { KYDRIVE_REQUIRE_BROWSER_STORAGE: '1' };
    go.exit = c => { code = c; };
    const { instance } = await WebAssembly.instantiateStreaming(fetch('/test.wasm'), go.importObject);
    await go.run(instance);
    return { code, memory: instance.exports.mem.buffer.byteLength };
  }, pattern);
  return { code, log: output.join('\n'), memory };
}

test('vault rollback conformance in browser storage', async ({ page }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one run is enough');
  test.setTimeout(240000);
  const { code, log } = await run(page, '^(TestWeb(Conformance|ReadOnly)|TestReleasedInTheBrowser)$');
  expect(code, log).toBe(0);
  expect(log).toContain('--- PASS: TestWebConformance');
  expect(log).toContain('--- PASS: TestWebReadOnly');
  expect(log).toContain('--- PASS: TestReleasedInTheBrowser');
  expect(log).not.toContain('--- SKIP');
});

// The launch budget at the record's caps (cmd/vault-browser TestWebSeenCost): each open of the
// largest record within 500 ms, and the whole WebAssembly instance within 200 MB of linear
// memory, which only grows, so its size at the end is its peak.
test('vault record cost at the caps in Chromium', async ({ page }, info) => {
  test.skip(info.project.name !== 'light-1280', 'one run is enough');
  test.setTimeout(240000);
  const { code, log, memory } = await run(page, '^TestWebSeenCost$');
  console.log(log.split('\n').filter(l => /open \d|decode|memory:/.test(l)).join('\n') + `\nlinear memory at the end: ${memory >> 20} MiB`);
  expect(code, log).toBe(0);
  expect(log).toContain('--- PASS: TestWebSeenCost');
  expect(log).not.toContain('--- SKIP');
  expect(memory, `linear memory ${memory} bytes`).toBeLessThan(200 << 20);
  // Reported, not budgeted: a device pinned far behind verifies every entry from its pin.
  const catchUp = await run(page, '^TestWebSeenCatchUp$');
  console.log(catchUp.log.split('\n').filter(l => /catch-up/.test(l)).join('\n') + `\nlinear memory at the end: ${catchUp.memory >> 20} MiB`);
  expect(catchUp.code, catchUp.log).toBe(0);
});
