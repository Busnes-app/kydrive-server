import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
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
  const css = Object.keys(JSON.parse(expected).files).find(path => path.endsWith('.css'));
  assert.ok(css);
  const asset = join(cwd, 'dist', css);
  const bytes = readFileSync(asset);
  bytes[0] ^= 1;
  writeFileSync(asset, bytes);
  const a = join(cwd, 'a.json');
  const b = join(cwd, 'b.json');
  writeFileSync(a, expected);
  writeFileSync(b, from(cwd));
  assert.equal(spawnSync('cmp', [a, b]).status, 1);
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
