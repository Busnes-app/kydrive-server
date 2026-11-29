// Relay configuration: the image's example config, plus the vault gateway's admin key so only
// the gateway can delete retired rooms (deploy/vault-gateway/relay.mjs).
const key = process.env.KY_VAULT_RELAY_ADMIN_KEY || '';
if (!/^[A-Za-z0-9+/]{43}=$/.test(key)) throw new Error('KY_VAULT_RELAY_ADMIN_KEY must be the gateway\'s Ed25519 public key');
module.exports = Object.assign(require('/cryptpad/config.local/config.example.js'), { adminKeys: [key] });
