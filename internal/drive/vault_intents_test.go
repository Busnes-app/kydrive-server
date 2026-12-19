package drive_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/google/uuid"
)

// intentRowWorks inserts and reads back one cancelled intent outcome for a fresh vault.
func intentRowWorks(t *testing.T, ctx context.Context, exec func(string, ...any) error, count func(string, ...any) int) {
	t.Helper()
	v := uuid.NewString()
	if err := exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,'log',1,'h')`, drive.DefaultOrg, v); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO drive_vault_intents(org_id,vault_id,intent_id,user_id,state,intent_ms) VALUES(?,?,'0123456789abcdef0123456789abcdef','u','cancelled',1)`, drive.DefaultOrg, v); err != nil {
		t.Fatal(err)
	}
	if err := exec(`INSERT INTO drive_vault_intents(org_id,vault_id,intent_id,user_id,state,intent_ms) VALUES(?,?,'0123456789abcdef0123456789abcdef','u','committed',1)`, drive.DefaultOrg, v); err == nil {
		t.Fatal("an intent took a second outcome")
	}
	if err := exec(`INSERT INTO drive_vault_intents(org_id,vault_id,intent_id,user_id,state,intent_ms) VALUES(?,?,'ffffffffffffffffffffffffffffffff','u','pending',1)`, drive.DefaultOrg, v); err == nil {
		t.Fatal("an unknown outcome state was stored")
	}
	// Outcomes go with their vault.
	if err := exec(`DELETE FROM drive_vaults WHERE org_id=? AND id=?`, drive.DefaultOrg, v); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT COUNT(*) FROM drive_vault_intents WHERE vault_id=?`, v); n != 0 {
		t.Fatalf("%d outcomes outlived their vault", n)
	}
}

// TestVaultIntentsOnSchema54Upgrade: SQLite drives at schema 52 and 53 reach the intent table
// (and, from 52, schema 53's storage erasure columns) through the production migration.
func TestVaultIntentsOnSchema54Upgrade(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "upgrades from drive schemas 52 and 53 to 54")
	for _, from := range []int{52, 53} {
		t.Run(fmt.Sprint(from), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := testdb.Open(t, testdb.Config(t))
			if err := migrations.Run(ctx, db, "sqlite"); err != nil {
				t.Fatal(err)
			}
			d, err := drive.OpenAt(ctx, db, testdb.Key, from)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `SELECT COUNT(*) FROM drive_vault_intents`); err == nil {
				t.Fatalf("schema %d already has drive_vault_intents", from)
			}
			if err := drive.Migrate(ctx, d); err != nil {
				t.Fatal(err)
			}
			var version int
			if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM drive_schema`).Scan(&version); err != nil || version != drive.PostgresVersion {
				t.Fatalf("drive_schema at %d (%v), want %d", version, err, drive.PostgresVersion)
			}
			if _, err := db.ExecContext(ctx, `SELECT storage_erasure_due,purged_at FROM drive_orgs LIMIT 1`); err != nil {
				t.Fatalf("schema 53 columns: %v", err)
			}
			exec := func(q string, args ...any) error { _, err := db.ExecContext(ctx, q, args...); return err }
			count := func(q string, args ...any) int {
				var n int
				if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			intentRowWorks(t, ctx, exec, count)
		})
	}
}

// TestPostgresVaultIntentsOnSchema54Upgrade: a PostgreSQL drive recorded at 53 creates the
// intent table on its next open, and opens again cleanly. TestPostgresLegacyVaultBrowser…
// covers 50 through 53 to 54.
func TestPostgresVaultIntentsOnSchema54Upgrade(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL upgrade path")
	}
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg)
	for _, q := range append(append([]string{}, dropSchema57Postgres...),
		`DROP TABLE drive_vault_selfcheck, drive_vault_window_probes`,
		`DROP INDEX drive_vaults_feed_fenced`,
		`DROP TABLE drive_vault_restart_reports, drive_vault_notices`,
		`DROP INDEX drive_vault_feed_restarts`,
		`DROP TABLE drive_vault_intents`,
		`DELETE FROM drive_schema WHERE version >= 54`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for range 2 {
		up, err := store.Open(ctx, cfg, testdb.Key)
		if err != nil {
			t.Fatalf("reopen at 53: %v", err)
		}
		if err := up.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var version int
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM drive_schema`).Scan(&version); err != nil || version != drive.PostgresVersion {
		t.Fatalf("drive_schema at %d (%v), want %d", version, err, drive.PostgresVersion)
	}
	exec := func(q string, args ...any) error { _, err := db.ExecContext(ctx, q, args...); return err }
	count := func(q string, args ...any) int {
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	intentRowWorks(t, ctx, exec, count)
}
