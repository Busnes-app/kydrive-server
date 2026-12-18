package api

import (
	"context"
	"log"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The divergence self-check job (rollback protection spec §6.2). Each sweep compares every
// vault's feed with the feed witness, with no member keys, and records the four approved
// series (divergent, restore marked, check errors, completion time) in drive_vault_selfcheck,
// which the fleet monitor's scrape role reads (docs/fleet-monitor/kydrive-vault-selfcheck.sql).
// The log carries the same four values and the sweep's duration, and `[VAULT] ALERT self-check:`
// lines for alert-worthy states, the operator signals as booleans without counts. No line names a
// vault, an org, a log or a head.

const (
	// vaultSelfCheckTick is the sweep interval; the fleet monitor alerts on a sweep older than
	// 30 minutes.
	vaultSelfCheckTick = 10 * time.Minute
	// vaultWitnessTimeout bounds each witness request of a sweep.
	vaultWitnessTimeout = 5 * time.Second
)

// vaultSelfCheckDeadline bounds a sweep, below the tick, so a slow witness fails the sweep
// instead of stalling it. A variable for tests.
var vaultSelfCheckDeadline = 8 * time.Minute

// RunVaultSelfCheck sweeps while ctx lives, on an install with vault keys. Without
// KYDRIVE_VAULT_WITNESS_URL no sweep can run: every pass records not_checked and logs an ALERT,
// and the completion time the fleet monitor reads never advances.
func (s *Server) RunVaultSelfCheck(ctx context.Context) {
	if s.config.Vault.Publisher == nil || s.config.Vault.Witness == nil {
		return
	}
	tick := time.NewTicker(vaultSelfCheckTick)
	defer tick.Stop()
	var previous drive.VaultSelfCheck
	for {
		previous = s.vaultSelfCheckPass(ctx, previous)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// vaultSelfCheckPass runs one sweep under the deadline, records it and logs it. Check errors
// alert when the previous sweep had them too.
func (s *Server) vaultSelfCheckPass(ctx context.Context, previous drive.VaultSelfCheck) drive.VaultSelfCheck {
	d := s.store.Drive()
	var c drive.VaultSelfCheck
	if s.config.Vault.WitnessURL == "" {
		c = drive.VaultSelfCheck{Status: drive.SelfCheckNotChecked}
		log.Print("[VAULT] ALERT self-check: not checked: KYDRIVE_VAULT_WITNESS_URL is not set")
	} else {
		run, cancel := context.WithTimeout(ctx, vaultSelfCheckDeadline)
		var err error
		c, err = d.CheckVaultFeeds(run, drive.VaultSelfCheckInput{
			Fetch:   vault.WitnessGetter(s.config.Vault.WitnessURL, s.config.Vault.WitnessPins, vaultWitnessTimeout),
			Witness: s.config.Vault.Witness,
		})
		cancel()
		switch {
		case ctx.Err() != nil:
			return previous // shutting down: nothing to record
		case err != nil:
			log.Printf("[VAULT] ALERT self-check: sweep %s after %s", c.Status, c.Duration.Round(time.Millisecond))
		default:
			log.Printf("[VAULT] self-check: %s in %s: divergent=%d restore_marked=%d check_errors=%d",
				c.Status, c.Duration.Round(time.Millisecond), c.Divergent, c.RestoreMarked, c.CheckErrors)
		}
		if len(s.config.Vault.WitnessPins) == 0 && s.config.Database.Tenancy == "multi" {
			log.Print("[VAULT] ALERT self-check: the witness TLS key is not pinned (KYDRIVE_VAULT_WITNESS_PINS)")
		}
	}
	if err := d.RecordVaultSelfCheck(context.WithoutCancel(ctx), c); err != nil {
		log.Printf("[VAULT] ALERT self-check: the sweep could not be recorded")
	}
	alert := func(on bool, what string) {
		if on {
			log.Printf("[VAULT] ALERT self-check: %s", what)
		}
	}
	alert(c.Divergent > 0, "vaults diverge from the feed witness")
	alert(c.RestoreMarked > 0, "vaults see an unacknowledged witness restore")
	alert(c.CheckErrors > 0 && previous.CheckErrors > 0, "vault checks failed on two sweeps running")
	alert(c.FencedStale, "a restored vault feed has been fenced for over 24 hours")
	alert(c.EpochsHigh, "a vault has reached 32 feed epochs")
	alert(c.Status == drive.SelfCheckIncomplete, "sweep incomplete: a vault check failed or a fenced vault's future epochs were not probed")
	alert(c.WindowsDeferred, "future-epoch probes of unfenced vaults deferred to a later sweep")
	return c
}
