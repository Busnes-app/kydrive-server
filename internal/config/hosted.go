package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
)

// hostedIssuerHosts are the only issuers a hosted build serves: production and the
// qualification cell. Exact hosts, no suffixes.
var hostedIssuerHosts = []string{"id.krotri.app", "id.staging.krotri.app"}

// hostedCommands are what a hosted build runs besides the server: the probe, version, the
// multi-tenant maintenance commands and the capsule backup and recovery path (multi-tenant
// aware). The others act on a single-tenant install, its local accounts or its directory.
var hostedCommands = []string{"healthcheck", "version", "accept-replica-config", "storage-seq", "missing-files", "fence-restored-database",
	"backup-drill", "export-capsule", "deposit", "restore", "restore-reset", "bulk-restore"}

// hostedBulkRestoreEnv turns hosted bulk-restore on; it is off unless set to "on".
const hostedBulkRestoreEnv = "KYDRIVE_HOSTED_BULK_RESTORE"

// errHostedMode: a hosted build has no single-tenant mode to fall back to.
var errHostedMode = errors.New("this is a hosted build: KYDRIVE_TENANCY=multi is required")

// hostedIssuer refuses anything but exactly https://<a hosted issuer host>.
func hostedIssuer(issuer string) error {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || strings.HasSuffix(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Opaque != "" ||
		!slices.Contains(hostedIssuerHosts, strings.ToLower(u.Hostname())) {
		return fmt.Errorf("KY_KYSIGNON_ISSUER: this is a hosted build: the issuer must be https://%s, got %q",
			strings.Join(hostedIssuerHosts, " or https://"), issuer)
	}
	return nil
}

// HostedCommand refuses, in a hosted build, every command but the server and hostedCommands,
// and every KYDRIVE_TENANCY but multi. args are os.Args[1:]. Elsewhere it allows everything.
func HostedCommand(args []string) error {
	if !hostedBuild {
		return nil
	}
	if len(args) > 0 && !slices.Contains(hostedCommands, args[0]) {
		return fmt.Errorf("%s: not available in this hosted build", args[0])
	}
	// Hosted bulk restore is off until it is qualified: KYDRIVE_HOSTED_BULK_RESTORE=on turns it on.
	if len(args) > 0 && args[0] == "bulk-restore" && os.Getenv(hostedBulkRestoreEnv) != "on" {
		return fmt.Errorf("bulk-restore: off in this hosted build until it is qualified; set %s=on to enable it", hostedBulkRestoreEnv)
	}
	if os.Getenv("KYDRIVE_TENANCY") != "multi" {
		return errHostedMode
	}
	return nil
}

// HostedBuild reports whether this is the private hosted build, for tests of other packages.
func HostedBuild() bool { return hostedBuild }
