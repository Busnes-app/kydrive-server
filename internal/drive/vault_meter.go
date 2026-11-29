package drive

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Vault control-plane metering (Daybreak DB-H2). Membership records, editor bindings with their
// rooms and blob reservations, deletion statements and their nonces stay in the database, and
// a purge moves rooms to the retired list rather than freeing them. Each write charges its rows
// and bytes to its org in the same transaction, against VaultMeter's allowance, and counts
// against the vault's hourly rate for its kind. Charges are not refunded: these rows outlive
// the files they describe until compaction exists (the 2026-11-29 section of the E2E vault
// design). An org's charges touch only its own row, so one org at its limit neither slows nor
// refuses another.
const vaultMeterSchema = `CREATE TABLE drive_vault_usage(org_id TEXT PRIMARY KEY REFERENCES drive_orgs(id),items BIGINT NOT NULL DEFAULT 0,bytes BIGINT NOT NULL DEFAULT 0);
CREATE TABLE drive_vault_rates(org_id TEXT NOT NULL,vault_id TEXT NOT NULL,kind TEXT NOT NULL,since BIGINT NOT NULL,n BIGINT NOT NULL,PRIMARY KEY(org_id,vault_id,kind),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE);`

// VaultMeter is an org's lifetime vault metadata allowance and each vault's hourly rates.
type VaultMeter struct {
	Items, Bytes          int64
	Transitions, Bindings int64 // per vault per hour
}

// DefaultVaultMeter is what Open sets: a million rows and 1 GiB per org; a vault may change
// membership or file state 600 times and bind editors 240 times an hour.
var DefaultVaultMeter = VaultMeter{Items: 1_000_000, Bytes: 1 << 30, Transitions: 600, Bindings: 240}

// SetVaultMeter replaces the store's allowance; call it before serving.
func (s *Store) SetVaultMeter(m VaultMeter) { s.meter = m }

// Kinds of vault write a rate counts.
const (
	vaultTransition = "transition" // membership records and deletion statements
	vaultBinding    = "binding"    // editor bindings
)

// chargeVault reserves items rows and bytes for org and one write of kind for vault, in tx,
// or refuses with ErrQuota.
func (s *Store) chargeVault(ctx context.Context, tx *sql.Tx, org, vault, kind string, items, bytes int64) error {
	limit := s.meter.Transitions
	if kind == vaultBinding {
		limit = s.meter.Bindings
	}
	now := time.Now().Unix()
	var n int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO drive_vault_rates(org_id,vault_id,kind,since,n) VALUES(?1,?2,?3,?4,1)
 ON CONFLICT(org_id,vault_id,kind) DO UPDATE SET n=CASE WHEN drive_vault_rates.since<=?4-3600 THEN 1 ELSE drive_vault_rates.n+1 END,
 since=CASE WHEN drive_vault_rates.since<=?4-3600 THEN ?4 ELSE drive_vault_rates.since END RETURNING n`, org, vault, kind, now).Scan(&n); err != nil {
		return err
	}
	if n > limit {
		return fmt.Errorf("%w: too many vault %ss this hour", ErrQuota, kind)
	}
	var used, size int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO drive_vault_usage(org_id,items,bytes) VALUES(?1,?2,?3)
 ON CONFLICT(org_id) DO UPDATE SET items=drive_vault_usage.items+?2,bytes=drive_vault_usage.bytes+?3 RETURNING items,bytes`, org, items, bytes).Scan(&used, &size); err != nil {
		return err
	}
	if used > s.meter.Items || size > s.meter.Bytes {
		return fmt.Errorf("%w: vault metadata allowance used", ErrQuota)
	}
	return nil
}
