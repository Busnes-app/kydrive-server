// Fails when an old product name from brand.json shows in a user-facing file.
// Run from the repository root: node path/to/ky-ui/check-brand.mjs <dir>...
// Exceptions live in brand-allow.txt at the root, one `path-regex:line-regex  # reason` per
// line; both regexes match whole (path) or anywhere (line), and the reason is required.
import { readFile } from 'node:fs/promises';
import { execFileSync } from 'node:child_process';
import { dirname, relative } from 'node:path';
import { fileURLToPath } from 'node:url';

const brand = JSON.parse(await readFile(new URL('./brand.json', import.meta.url), 'utf8'));
const dirs = process.argv.slice(2);
if (!dirs.length || dirs.some(dir => dir.startsWith('-'))) throw new Error('Usage: check-brand.mjs <dir>...');
const legacy = [...new Set(Object.values(brand.products).flatMap(product => product.legacy))];
const old = new RegExp(`\\b(?:${legacy.map(name => name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|')})\\b`);

const allow = [];
let text = '';
try { text = await readFile('brand-allow.txt', 'utf8'); } catch (error) { if (error.code !== 'ENOENT') throw error; }
for (const [index, raw] of text.split('\n').entries()) {
  if (!raw.trim() || raw.trimStart().startsWith('#')) continue;
  const match = raw.match(/^([^:]+):(.+?)\s+#\s*(\S.*)$/);
  if (!match) throw new Error(`brand-allow.txt:${index + 1}: needs \`path-regex:line-regex  # reason\``);
  allow.push([new RegExp(`^(?:${match[1]})$`), new RegExp(match[2])]);
}

const self = relative(process.cwd(), dirname(fileURLToPath(import.meta.url)));
const userFacing = /(?:\.(?:html|webmanifest|tsx?|jsx?|mjs|go|hbs|tmpl)|(?:^|\/)manifest\.json)$/;
const skipped = /\.(?:test|spec)\.|_test\.go$|(?:^|\/)(?:tests?|e2e|__tests__|testdata|node_modules|dist|vendor)\//;
// Comments are skipped, code never: a block comment (`/*`, `<!--`) is cut out wherever it
// opens outside a quoted string on its line, across lines until it closes, and the code around
// it is scanned. Of `//` comments only whole lines are skipped, since an inline `//` may be
// JSX text. The quote test is a per-line count, so an apostrophe in text keeps a block shut
// (more flags); a `/*` inside a string after an odd apostrophe can still open one.
const lineComment = /^\s*(?:\/\/|\*(?!\/))/;
const quoted = prefix => ["'", '"', '`'].some(q => prefix.split(q).length % 2 === 0);
// A `/*` after an unquoted `//` is inside a line comment (or JSX text) and opens nothing.
const opens = (line, at) => {
  const prefix = line.slice(0, at);
  const slashes = prefix.indexOf('//');
  return !quoted(prefix) && (slashes < 0 || quoted(prefix.slice(0, slashes)));
};
function code(line, state) {
  let out = '';
  for (;;) {
    if (state.close) {
      const end = line.indexOf(state.close);
      if (end < 0) return out;
      line = line.slice(end + state.close.length);
      state.close = null;
    }
    const open = [...line.matchAll(/\/\*|<!--/g)].find(match => opens(line, match.index));
    if (!open) return out + line;
    out += `${line.slice(0, open.index)} `;
    state.close = open[0] === '/*' ? '*/' : '-->';
    line = line.slice(open.index + open[0].length);
  }
}
const files = execFileSync('git', ['ls-files', '-z', '--', ...dirs], { encoding: 'utf8' }).split('\0')
  .filter(file => file && userFacing.test(file) && !skipped.test(file) && !(self && file.startsWith(`${self}/`)));
const found = [];
for (const file of files) {
  const state = { close: null };
  for (const [index, raw] of (await readFile(file, 'utf8')).split('\n').entries()) {
    const line = code(raw, state);
    if (!old.test(line) || lineComment.test(line)) continue;
    if (allow.some(([path, pattern]) => path.test(file) && pattern.test(line))) continue;
    found.push(`${file}:${index + 1}: ${raw.trim()}`);
  }
}
if (found.length) {
  console.error(`Old product names in user-facing files (use brand.json, or allow with a reason in brand-allow.txt):\n${found.join('\n')}`);
  process.exit(1);
}
console.log(`check-brand: ${files.length} files clean`);
