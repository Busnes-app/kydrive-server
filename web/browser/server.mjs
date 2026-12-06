import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { execFileSync, spawn } from 'node:child_process';
import { createServer } from 'node:http';
import { once } from 'node:events';

const legacySSO = process.argv.includes('--legacy-sso');
const sso = legacySSO || process.argv.includes('--sso');
const vault = process.argv.includes('--vault');
const port = vault ? '5394' : legacySSO ? '5393' : sso ? '5392' : '5391';
let issuer;
if (sso) {
  const provider = createServer((req, res) => {
    if (req.url === '/.well-known/openid-configuration') {
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify({ issuer, authorization_endpoint: `${issuer}/authorize`, token_endpoint: `${issuer}/token`, jwks_uri: `${issuer}/keys` }));
    } else if (!legacySSO && req.url === '/api/suite/email-domains') {
      if (req.headers.authorization !== `Basic ${Buffer.from('browser-test:browser-client-secret').toString('base64')}`) {
        res.writeHead(401).end();
        return;
      }
      res.setHeader('Content-Type', 'application/json');
      res.end(JSON.stringify({ domains: ['suite.test'] }));
    } else if (req.url?.startsWith('/authorize?')) {
      res.end('Test identity provider');
    } else {
      res.writeHead(404).end();
    }
  });
  const listening = once(provider, 'listening');
  provider.listen(0, '127.0.0.1');
  await listening;
  issuer = `http://127.0.0.1:${provider.address().port}`;
}

// Always own disposable data. Never reuse a running development/production server.
const dir = await mkdtemp(join(tmpdir(), 'ky-browser-'));
// KyPost is paired from the environment (a disposable secret), so its settings render.
await writeFile(join(dir, 'kypost.secret'), 'browser-test-kypost-pair-secret-0123456789', { mode: 0o600 });
// --vault: the web vault with its own keys and a real witness (go build -o .browser/vault-witness
// ./cmd/vault-witness) over loopback TLS, which the server trusts through SSL_CERT_FILE.
let witness, vaultEnv = {};
if (vault) {
  const bin = fileURLToPath(new URL('../../.browser/vault-witness', import.meta.url));
  const w = join(dir, 'witness'), state = join(w, 'state');
  await mkdir(state, { recursive: true, mode: 0o700 });
  const key = name => execFileSync(bin, ['-generate-key', '-key-file', join(w, name)], { encoding: 'utf8' }).trim();
  const publisher = key('publisher.key'), witnessKey = key('witness.key');
  // The rollback marker sits outside the state directory, as the witness requires.
  const flags = ['-state-dir', state, '-marker-file', join(w, 'witness.marker'), '-key-file', join(w, 'witness.key'), '-publisher-key', publisher];
  execFileSync(bin, ['-initialize', ...flags]);
  execFileSync('openssl', ['req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes', '-days', '1', '-subj', '/CN=127.0.0.1',
    '-addext', 'subjectAltName=IP:127.0.0.1', '-keyout', join(w, 'tls.key'), '-out', join(w, 'tls.crt')], { stdio: 'ignore' });
  witness = spawn(bin, ['-listen', '127.0.0.1:5395', '-tls-cert', join(w, 'tls.crt'), '-tls-key', join(w, 'tls.key'), ...flags], { stdio: 'inherit' });
  vaultEnv = { KYDRIVE_VAULT_PUBLISHER_KEY_FILE: join(w, 'publisher.key'), KYDRIVE_VAULT_WITNESS_KEY: witnessKey, KYDRIVE_VAULT_WITNESS_URL: 'https://127.0.0.1:5395', SSL_CERT_FILE: join(w, 'tls.crt') };
}
const server = spawn(fileURLToPath(new URL('../../.browser/server', import.meta.url)), [], {
  cwd: dir,
  env: {
    PATH: process.env.PATH,
    KY_APP_URL: `http://127.0.0.1:${port}`,
    KY_HOST: '127.0.0.1', KY_PORT: port, KY_DB_DRIVER: 'sqlite',
    ...(sso && { KY_KYSIGNON_ISSUER: issuer, KY_KYSIGNON_CLIENT_ID: 'browser-test', KY_KYSIGNON_SECRET: 'browser-client-secret' }),
    KY_DATA_DIR: join(dir, 'data'), KY_BACKUP_DIR: join(dir, 'backups'),
    KY_ADMIN_PASSWORD: 'BrowserInitial123!', KY_CAPTCHA_PROVIDER: 'none',
    KYDRIVE_KYPOST_URL: 'https://post.example', KYDRIVE_KYPOST_SECRET_FILE: join(dir, 'kypost.secret'),
    ...vaultEnv,
  },
  stdio: 'inherit',
});
let stopping = false;
for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, () => {
  stopping = true;
  server.kill('SIGKILL');
  witness?.kill('SIGKILL');
});
server.on('error', async error => { console.error(error.message); await rm(dir, { recursive: true, force: true }); process.exit(1); });
server.on('exit', async code => { witness?.kill('SIGKILL'); await rm(dir, { recursive: true, force: true }); process.exit(stopping ? 0 : (code ?? 1)); });
