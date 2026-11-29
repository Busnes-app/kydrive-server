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
// Only whole-line comments are skipped, never code before or after one: an inline `//` may be
// JSX text, and `/* x */ code` still holds code. A block opened at the start of a line is
// skipped until it closes, and the rest of the closing line is scanned.
const lineComment = /^\s*(?:\/\/|\*(?!\/)|\/\*.*\*\/\s*$|\{\s*\/\*.*\*\/\s*\}\s*$|<!--.*-->\s*$)/;
const blockOpen = /^\s*(?:\{\s*)?(\/\*|<!--)/;
const files = execFileSync('git', ['ls-files', '-z', '--', ...dirs], { encoding: 'utf8' }).split('\0')
  .filter(file => file && userFacing.test(file) && !skipped.test(file) && !(self && file.startsWith(`${self}/`)));
const found = [];
for (const file of files) {
  let close = null;
  for (const [index, raw] of (await readFile(file, 'utf8')).split('\n').entries()) {
    let line = raw;
    if (!close && !lineComment.test(line)) {
      const open = line.match(blockOpen);
      if (open) close = open[1] === '/*' ? '*/' : '-->';
    }
    if (close) {
      const end = line.indexOf(close);
      if (end < 0) continue;
      line = line.slice(end + close.length);
      close = null;
    }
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
