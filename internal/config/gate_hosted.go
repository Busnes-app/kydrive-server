//go:build kyhosted && !kye2e

package config

// The private hosted build. It runs only KYDRIVE_TENANCY=multi, and only with one of
// hostedIssuerHosts. No public image carries it: scripts/check-release-image.sh refuses one
// that does. With kye2e as well, nothing compiles.
const multiTenantBuild = true

// vaultBrowserBuild: the staging vault browser fixture origin stays refused.
const vaultBrowserBuild = false

const hostedBuild = true
