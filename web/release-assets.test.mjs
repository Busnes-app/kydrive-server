import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { gzipSync } from 'node:zlib';
import { fileURLToPath } from 'node:url';

const tool = fileURLToPath(new URL('./release-assets.mjs', import.meta.url));
const args = [tool, 'manifest', '0.0.0', 'stable', '2', '1', 'a'.repeat(40), '2026-12-02T12:00:00Z'];
const from = cwd => execFileSync(process.execPath, args, { cwd });

test('a single changed served byte fails the release comparison', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'kyverify-'));
  t.after(() => rmSync(cwd, { recursive: true }));
  cpSync('dist', join(cwd, 'dist'), { recursive: true });
  const expected = from(process.cwd());
  assert.deepEqual(from(cwd), expected);
  // One that no page checks itself, unlike a script or a stylesheet.
  const font = Object.keys(JSON.parse(expected).files).find(path => path.endsWith('.ttf'));
  assert.ok(font);
  const asset = join(cwd, 'dist', font);
  const bytes = readFileSync(asset);
  bytes[0] ^= 1;
  writeFileSync(asset, bytes);
  // The copies must not depend on the machine that packed them (byte 9 is its system).
  assert.deepEqual([...readFileSync(join(cwd, 'dist/_gz', font)).subarray(4, 10)], [0, 0, 0, 0, 2, 3]);
  // The copy browsers get has to be the same file.
  assert.match(spawnSync(process.execPath, args, { cwd, encoding: 'utf8' }).stderr, /the packed copy differs/);
  writeFileSync(join(cwd, 'dist/_gz', font), gzipSync(bytes));
  const a = join(cwd, 'a.json');
  const b = join(cwd, 'b.json');
  writeFileSync(a, expected);
  writeFileSync(b, from(cwd));
  assert.equal(spawnSync('cmp', [a, b]).status, 1);
});

test('a packed copy too many, or one that is missing, fails the release', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'kyverify-'));
  t.after(() => rmSync(cwd, { recursive: true }));
  cpSync('dist', join(cwd, 'dist'), { recursive: true });
  const refused = () => assert.match(spawnSync(process.execPath, args, { cwd, encoding: 'utf8' }).stderr, /The packed copies are not exactly/);
  // A file too small to be packed, a picture, and one that is not there at all.
  for (const name of ['small.txt', 'favicon.png', 'none.js']) {
    if (name === 'small.txt') writeFileSync(join(cwd, 'dist', name), 'small');
    from(cwd);
    writeFileSync(join(cwd, 'dist/_gz', name), gzipSync('other'));
    refused();
    rmSync(join(cwd, 'dist/_gz', name));
  }
  const css = Object.keys(JSON.parse(from(cwd)).files).find(path => path.endsWith('.css'));
  rmSync(join(cwd, 'dist/_gz', css));
  refused();
});

test('a stylesheet without its integrity, or that no page links, fails the release', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'kyverify-'));
  t.after(() => rmSync(cwd, { recursive: true }));
  cpSync('dist', join(cwd, 'dist'), { recursive: true });
  const error = () => spawnSync(process.execPath, args, { cwd, encoding: 'utf8' }).stderr;
  writeFileSync(join(cwd, 'dist/assets/late-01234567.css'), 'a{}');
  assert.match(error(), /All stylesheets must be linked/);
  rmSync(join(cwd, 'dist/assets/late-01234567.css'));
  const html = join(cwd, 'dist/index.html');
  const original = readFileSync(html, 'utf8');
  const changed = original.replace(/(<link rel="stylesheet"[^>]*) integrity="sha384-[^"]+"/, '$1');
  assert.notEqual(changed, original);
  writeFileSync(html, changed);
  assert.match(error(), /wrong or missing stylesheet integrity/);
});

test('unsigned manifests cannot be generated for HTML missing its integrity attribute', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'kyverify-'));
  t.after(() => rmSync(cwd, { recursive: true }));
  cpSync('dist', join(cwd, 'dist'), { recursive: true });
  const html = join(cwd, 'dist/index.html');
  const original = readFileSync(html, 'utf8');
  const changed = original.replace(/ integrity="sha384-[^"]+"/, '');
  assert.notEqual(changed, original);
  writeFileSync(html, changed);
  const result = spawnSync(process.execPath, args, { cwd, encoding: 'utf8' });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /wrong or missing script integrity/);
});

test('the vault WebAssembly is a manifest file and the CSP admits only wasm-unsafe-eval beyond the hashes', () => {
  const manifest = JSON.parse(from(process.cwd()));
  const wasm = Object.keys(manifest.files).filter(path => path.endsWith('.wasm'));
  assert.equal(wasm.length, 1);
  assert.match(wasm[0], /^\/assets\/vault-[0-9a-f]{16}\.wasm$/);
  const scriptSrc = manifest.csp.split('; ').find(d => d.startsWith('script-src '));
  assert.deepEqual(scriptSrc.split(' ').slice(1).filter(s => !/^'sha384-[A-Za-z0-9+/=]+'$/.test(s)), ["'wasm-unsafe-eval'"]);
  // The main entry carries the file's integrity; the whiteboard does not load it.
  const main = readFileSync(join('dist', Object.keys(manifest.files).find(p => /^\/assets\/index-.*\.js$/.test(p))), 'utf8');
  assert.ok(main.includes(manifest.files[wasm[0]]) && main.includes(wasm[0]));
});
