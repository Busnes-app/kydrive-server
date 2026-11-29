//go:build kye2e

package config

// multiTenantBuild opens multi-tenant startup in the suite end-to-end build only; that build
// also refuses any issuer outside .test (testIssuer).
const multiTenantBuild = true

// vaultBrowserBuild admits the staging-only vault browser fixture origin
// (KYDRIVE_VAULT_BROWSER_ORIGIN, cmd/vault-browser): never in a release build.
const vaultBrowserBuild = true
