import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { gunzipSync } from 'node:zlib';
import { JSDOM } from 'jsdom';
import { gzip } from 'pako';

const [command, version, channel, sequenceArg, floorArg, commit, created] = process.argv.slice(2);
const dist = 'dist';
const policyFile = join(dist, '.kyverify-csp');
const sri = (bytes) => `sha384-${createHash('sha384').update(bytes).digest('base64')}`;
const isScript = (path) => /\.m?js$/i.test(path);
const isStyle = (path) => /\.css$/i.test(path);

// The packed copies embed.go sends to browsers that take gzip. They are the server's, not part of
// the page: never served under a name of their own, and not in the release manifest. pako, not
// node:zlib, whose bytes depend on the machine: a rebuilt server must equal the released one.
const packed = join(dist, '_gz');
if (command === 'prepare') rmSync(packed, { recursive: true, force: true });

const paths = readdirSync(dist, { recursive: true, withFileTypes: true }).flatMap((entry) => {
  if (entry.isDirectory() || entry.parentPath === packed || entry.parentPath.startsWith(packed + '/') || ['.gitkeep', '.kyverify-csp'].includes(entry.name)) return [];
  assert(entry.isFile(), `Unexpected asset: ${entry.name}`);
  const path = '/' + join(entry.parentPath, entry.name).slice(dist.length + 1);
  assert(/^\/(?:[\w.-]+\/)*[\w.-]+$/.test(path), `Non-canonical asset path: ${path}`);
  return [path];
}).sort();

const read = (path) => readFileSync(join(dist, path));
const content = Object.fromEntries(paths.map((path) => [path, sri(read(path))]));
const scripts = new Set(paths.filter(isScript));
const styles = new Set(paths.filter(isStyle));
const entryScripts = new Set();
const entryStyles = new Set();
const documents = {};
for (const path of paths.filter((path) => path.endsWith('.html'))) {
  const dom = new JSDOM(read(path));
  try {
    const doc = dom.window.document;
    assert(!doc.querySelector('base, object, embed, style, link[rel="modulepreload"], meta[http-equiv]'), `${path}: forbidden markup`);
    for (const element of doc.querySelectorAll('*')) {
      for (const { name, value } of element.attributes) {
        assert(!name.startsWith('on') && name !== 'style' && name !== 'srcdoc' && !/^javascript:/i.test(value.replace(/[\u0000-\u0020]/g, '')),
          `${path}: forbidden inline ${name}`);
      }
    }
    const tags = doc.querySelectorAll('script');
    assert.equal(tags.length, 1, `${path}: expected a single bundled script`);
    for (const tag of tags) {
      const src = tag.getAttribute('src');
      assert(scripts.has(src) && tag.getAttribute('type') === 'module' && !tag.textContent.trim(), `${path}: expected an external module`);
      entryScripts.add(src);
      if (command === 'prepare') tag.setAttribute('integrity', content[src]);
      assert.equal(tag.getAttribute('integrity'), content[src], `${path}: wrong or missing script integrity`);
    }
    for (const tag of doc.querySelectorAll('link[rel~="stylesheet" i]')) {
      const href = tag.getAttribute('href');
      assert(styles.has(href), `${path}: expected a built stylesheet`);
      entryStyles.add(href);
      if (command === 'prepare') tag.setAttribute('integrity', content[href]);
      assert.equal(tag.getAttribute('integrity'), content[href], `${path}: wrong or missing stylesheet integrity`);
    }
    if (command === 'prepare') writeFileSync(join(dist, path), dom.serialize());
    documents[path] = sri(read(path));
  } finally {
    dom.window.close();
  }
}
assert(documents['/index.html'] && documents['/whiteboard.html'], 'Missing entry document');
assert.deepEqual(entryScripts, scripts, 'All scripts must be entry modules (no extra chunks or workers)');
// embed.go lets browsers keep these for a year, so each needs an integrity value that they check.
assert.deepEqual(entryStyles, styles, 'All stylesheets must be linked by an entry document');
for (const path of ['/', '/g', '/g/', '/s', '/s/', '/link']) documents[path] = documents['/index.html'];

const csp = [
  "default-src 'none'",
  // The vault WebAssembly is fetched with its integrity by an integrity-checked entry script.
  `script-src ${[...new Set([...scripts].map((path) => `'${content[path]}'`))].sort().join(' ')} 'wasm-unsafe-eval'`,
  "script-src-attr 'none'",
  "style-src 'self'",
  "img-src 'self' data: blob:",
  "font-src 'self' data:",
  "connect-src 'self'",
  "frame-src 'self'",
  "object-src 'none'",
  "base-uri 'none'",
  "worker-src 'none'",
  "frame-ancestors 'self'",
  "form-action 'self'",
  "manifest-src 'self'",
].join('; ');
const packable = paths.filter((path) => /\.(css|js|json|svg|ttf|txt|wasm)$/i.test(path) && read(path).length > 1024);
if (command === 'prepare') {
  writeFileSync(policyFile, csp);
  for (const path of packable) {
    const file = join(packed, path);
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, gzip(read(path), { level: 9 }));
  }
} else {
  assert.equal(command, 'manifest', 'Expected prepare or manifest');
  assert.equal(readFileSync(policyFile, 'utf8'), csp, 'Served CSP does not match the built scripts');
  // A copy too many would be sent as well, for a file nobody packed.
  const copies = readdirSync(packed, { recursive: true, withFileTypes: true }).filter((entry) => !entry.isDirectory())
    .map((entry) => '/' + join(entry.parentPath, entry.name).slice(packed.length + 1)).sort();
  assert.deepEqual(copies, packable, 'The packed copies are not exactly those of the files that shrink');
  for (const path of packable) assert(gunzipSync(readFileSync(join(packed, path))).equals(read(path)), `${path}: the packed copy differs`);
  assert(/^\d+\.\d+\.\d+(?:\.\d+)?$/.test(version), 'Expected version X.Y.Z[.N]');
  assert(channel === 'stable' || channel === 'beta', 'Expected stable or beta channel');
  assert(/^\d+$/.test(sequenceArg) && /^\d+$/.test(floorArg), 'Expected explicit sequence and min_sequence');
  const sequence = Number(sequenceArg);
  const min_sequence = Number(floorArg);
  assert(Number.isSafeInteger(sequence) && Number.isSafeInteger(min_sequence) && min_sequence > 0 && min_sequence <= sequence, 'Invalid sequence or rollback floor');
  assert(/^[0-9a-f]{40}$/.test(commit), 'Expected the full Git commit SHA');
  assert(/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$/.test(created) && !Number.isNaN(Date.parse(created)), 'Expected a UTC creation date (RFC 3339)');
  const files = Object.fromEntries(paths.filter((path) => !documents[path] && !/\.(ico|png)$/i.test(path)).map((path) => [path, content[path]]));
  assert(Object.keys(files).length <= 512 && Object.keys(documents).length <= 64, 'Manifest exceeds verifier limits');
  // All values are strings, safe integers, or string-keyed objects (no integer property names).
  const ordered = (value) => value !== null && typeof value === 'object'
    ? Object.fromEntries(Object.keys(value).sort().map((key) => [key, ordered(value[key])]))
    : value;
  process.stdout.write(JSON.stringify(ordered({
    type: 'kyverify-release/1', app: 'kydrive-web', version, channel, sequence, min_sequence,
    source: { repo: 'Busnes-app/kydrive-server', commit }, documents, files, csp, created,
  })));
}
