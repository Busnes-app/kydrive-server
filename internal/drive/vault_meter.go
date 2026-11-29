package drive

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Vault control-plane metering (Daybreak DB-H2). Membership records, editor bindings with their
// rooms and blob reservations, tree statements with their nonces and feed entries stay in the
// database, and a purge moves rooms to the retired list rather than freeing them. Each write
// charges its rows and bytes to its org and to its signer's share of it in the same
// transaction, against VaultMeter's allowances, and counts against the vault's hourly rate for
// its kind. Charges are not refunded: these rows outlive the files they describe until
// compaction exists (the 2026-11-29 section of the E2E vault design). An org's charges touch
// only its own rows, so one org at its limit neither slows nor refuses another; a member's
// share keeps one member from spending the whole org's allowance.
const vaultMeterSchema = `CREATE TABLE drive_vault_usage(org_id TEXT NOT NULL REFERENCES drive_orgs(id) ON DELETE CASCADE,pool TEXT NOT NULL DEFAULT '',user_id TEXT NOT NULL DEFAULT '',items BIGINT NOT NULL DEFAULT 0,bytes BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(org_id,pool,user_id));
CREATE TABLE drive_vault_rates(org_id TEXT NOT NULL,vault_id TEXT NOT NULL,kind TEXT NOT NULL,since BIGINT NOT NULL,n BIGINT NOT NULL,PRIMARY KEY(org_id,vault_id,kind),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE);`

// VaultMeter is an org's lifetime vault metadata allowance (the drive_vault_usage row with an
// empty user), each member's share of it, and each vault's hourly rates. Key maintenance has
// its own allowance of the same size (pool "keys"), so it never spends what ordinary writes
// need; revocations are recorded (pool "revocations") and never refused.
type VaultMeter struct {
	Items, Bytes          int64 // per org
	UserItems, UserBytes  int64 // per member
	Transitions, Bindings int64 // per vault per hour; Transitions bounds statements and records apart
}

// DefaultVaultMeter is what Open sets: a million rows and 1 GiB per org, a tenth of that per
// member; a vault may take 600 tree statements, 600 membership records and 240 editor bindings
// an hour.
var DefaultVaultMeter = VaultMeter{Items: 1_000_000, Bytes: 1 << 30, UserItems: 100_000, UserBytes: 1 << 30 / 10, Transitions: 600, Bindings: 240}

// SetVaultMeter replaces the store's allowance; call it before serving.
func (s *Store) SetVaultMeter(m VaultMeter) { s.meter = m }

// Kinds of vault write. Only managers sign membership records, so editors' statements and
// bindings cannot spend the rate a removal needs. A revocation (a removal or a demotion) is
// recorded but never refused, so spent limits cannot keep a member in; key maintenance (rotate,
// rekey) draws on its own allowance, so a spent ordinary allowance cannot stop a manager
// re-keying a vault, and re-keying cannot spend other members' ordinary allowance.
const (
	vaultTransition = "transition" // tree statements (create, move, trash, restore, purge)
	vaultMembership = "membership" // membership records that add or raise
	vaultKeys       = "keys"       // rotate and rekey records
	vaultRevocation = "revocation" // records that remove a member or lower a role
	vaultBinding    = "binding"    // editor bindings
)

// membershipKind is the kind record charges.
func membershipKind(before *vault.Record, record vault.Record) string {
	if before == nil {
		return vaultMembership
	}
	old, _ := before.State.Member(record.Target)
	next, remains := record.State.Member(record.Target)
	switch {
	case record.Change == "remove" || record.Change == "role" && remains && roleRank[next.Role] < roleRank[old.Role]:
		return vaultRevocation
	case record.Change == "rotate" || record.Change == "rekey":
		return vaultKeys
	}
	return vaultMembership
}

// chargeVault reserves items rows and bytes for org and its member user, and one write of kind
// for vault, in tx, or refuses with ErrQuota.
func (s *Store) chargeVault(ctx context.Context, tx *sql.Tx, org, vault, user, kind string, items, bytes int64) error {
	rate, limit := kind, s.meter.Transitions
	switch kind {
	case vaultBinding:
		limit = s.meter.Bindings
	case vaultKeys:
		rate = vaultMembership // the same budget as other membership records
	}
	now := time.Now().Unix()
	var n int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO drive_vault_rates(org_id,vault_id,kind,since,n) VALUES(?1,?2,?3,?4,1)
 ON CONFLICT(org_id,vault_id,kind) DO UPDATE SET n=CASE WHEN drive_vault_rates.since<=?4-3600 THEN 1 ELSE drive_vault_rates.n+1 END,
 since=CASE WHEN drive_vault_rates.since<=?4-3600 THEN ?4 ELSE drive_vault_rates.since END RETURNING n`, org, vault, rate, now).Scan(&n); err != nil {
		return err
	}
	if n > limit && kind != vaultRevocation {
		return fmt.Errorf("%w: too many vault %ss this hour", ErrQuota, kind)
	}
	pool := ""
	switch kind {
	case vaultKeys:
		pool = "keys"
	case vaultRevocation:
		pool = "revocations"
	}
	for _, share := range []struct {
		user         string
		items, bytes int64
	}{{"", s.meter.Items, s.meter.Bytes}, {user, s.meter.UserItems, s.meter.UserBytes}} {
		var used, size int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO drive_vault_usage(org_id,pool,user_id,items,bytes) VALUES(?1,?2,?3,?4,?5)
 ON CONFLICT(org_id,pool,user_id) DO UPDATE SET items=drive_vault_usage.items+?4,bytes=drive_vault_usage.bytes+?5 RETURNING items,bytes`, org, pool, share.user, items, bytes).Scan(&used, &size); err != nil {
			return err
		}
		if (used > share.items || size > share.bytes) && kind != vaultRevocation {
			return fmt.Errorf("%w: vault metadata allowance used", ErrQuota)
		}
	}
	return nil
}
