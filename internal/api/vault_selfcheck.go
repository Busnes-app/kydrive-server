package api

import (
	"context"
	"log"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The divergence self-check job (rollback protection spec §6.2): every sweep compares each
// vault's feed with the feed witness, with no member keys, and exports only totals: the gauges
// drive.CheckVaultFeeds sets and one summary log line. Alert-worthy totals log `[VAULT] ALERT`,
// which the fleet monitor alerts on. No log line names a vault, an org, a log or a head.

// vaultSelfCheckTick is the sweep interval; the fleet monitor alerts on a sweep older than 30
// minutes.
const vaultSelfCheckTick = 10 * time.Minute

// RunVaultSelfCheck sweeps while ctx lives, on an install with vault keys. Without
// KYDRIVE_VAULT_WITNESS_URL it warns at start and exports only the database totals.
func (s *Server) RunVaultSelfCheck(ctx context.Context) {
	if s.config.Vault.Publisher == nil || s.config.Vault.Witness == nil {
		return
	}
	if s.config.Vault.WitnessURL == "" {
		log.Print("[VAULT] WARNING: KYDRIVE_VAULT_WITNESS_URL is not set: the divergence self-check does not poll the witness")
	}
	tick := time.NewTicker(vaultSelfCheckTick)
	defer tick.Stop()
	var previous drive.VaultSelfCheck
	for {
		if c, err := s.vaultSelfCheckPass(ctx, previous); err == nil {
			previous = c
		} else if ctx.Err() == nil {
			log.Printf("[VAULT] ALERT divergence self-check sweep failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// vaultSelfCheckPass runs one sweep and logs its totals, and an ALERT line for each
// alert-worthy one. Check errors alert when the previous sweep had them too.
func (s *Server) vaultSelfCheckPass(ctx context.Context, previous drive.VaultSelfCheck) (drive.VaultSelfCheck, error) {
	var fetch drive.WitnessFetch
	if s.config.Vault.WitnessURL != "" {
		fetch = vault.WitnessGetter(s.config.Vault.WitnessURL)
	}
	c, err := s.store.Drive().CheckVaultFeeds(ctx, fetch, s.config.Vault.Witness)
	if err != nil {
		return c, err
	}
	log.Printf("[VAULT] self-check: vaults=%d divergent=%d restore_marked=%d check_errors=%d fenced=%d notices_unused=%d restart_reports_stuck=%d intents_cancelled=%d epochs_high=%d",
		c.Vaults, c.Divergent, c.RestoreMarked, c.CheckErrors, c.Fenced, c.NoticesUnused, c.ReportsStuck, c.IntentsCancelled, c.EpochsHigh)
	alert := func(n int64, what string) {
		if n > 0 {
			log.Printf("[VAULT] ALERT self-check: %d %s", n, what)
		}
	}
	alert(c.Divergent, "vaults diverge from the feed witness")
	alert(c.RestoreMarked, "vaults see an unacknowledged witness restore")
	alert(min(c.CheckErrors, previous.CheckErrors), "vault checks failed on two sweeps running")
	alert(c.FencedStale, "restored vault feeds fenced for over 24 hours")
	alert(c.EpochsHigh, "vaults at 32 or more feed epochs")
	return c, nil
}
