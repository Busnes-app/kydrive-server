package drive_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/google/uuid"
)

// The fleet monitor's scrape role (docs/fleet-monitor/kydrive-vault-selfcheck.sql) reads the four
// approved series of the last completed sweep through its one function, and no table: a failed
// sweep leaves them as they were, so the completion time goes stale.
func TestVaultSelfCheckScrapeRole(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("the fleet monitor reads hosted PostgreSQL")
	}
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := st.Drive()
	db := testdb.Open(t, cfg)
	var schema string
	if err := db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	// The script as written, with this test's own table schema, function schema and role (roles are
	// cluster-wide, so parallel runs must not share one).
	script, err := os.ReadFile("../../docs/fleet-monitor/kydrive-vault-selfcheck.sql")
	if err != nil {
		t.Fatal(err)
	}
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	monitor, role := "fleet_monitor_"+suffix, "fleet_kydrive_"+suffix
	sql := strings.NewReplacer("public.", schema+".", "schemaname = 'public'", "schemaname = '"+schema+"'",
		"fleet_monitor", monitor, "fleet_kydrive", role).Replace(string(script))
	if _, err := db.ExecContext(ctx, sql); err != nil {
		t.Fatalf("scrape script: %v", err)
	}
	t.Cleanup(func() {
		for _, q := range []string{"DROP SCHEMA " + monitor + " CASCADE", "DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := db.ExecContext(context.Background(), q); err != nil {
				t.Logf("%s: %v", q, err)
			}
		}
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "RESET ROLE")
	read := func() (n int, divergent, marked, errs, completed int64) {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT divergent,restore_marked,check_errors,sweep_completed_timestamp FROM `+monitor+`.kydrive_vault_selfcheck()`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			n++
			if err := rows.Scan(&divergent, &marked, &errs, &completed); err != nil {
				t.Fatal(err)
			}
		}
		return n, divergent, marked, errs, completed
	}
	if n, _, _, _, _ := read(); n != 0 {
		t.Fatalf("%d rows before any sweep", n)
	}
	if err := d.RecordVaultSelfCheck(ctx, drive.VaultSelfCheck{Status: drive.SelfCheckNotChecked}); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _, completed := read(); n != 1 || completed != 0 {
		t.Fatalf("never completed: %d rows, completed %d", n, completed)
	}
	at := time.Now().UnixMilli()
	if err := d.RecordVaultSelfCheck(ctx, drive.VaultSelfCheck{Status: drive.SelfCheckOK, Divergent: 2, RestoreMarked: 1, CheckErrors: 3, CompletedMS: at}); err != nil {
		t.Fatal(err)
	}
	if n, div, marked, errs, completed := read(); n != 1 || div != 2 || marked != 1 || errs != 3 || completed != at/1000 {
		t.Fatalf("scraped %d rows: %d %d %d %d", n, div, marked, errs, completed)
	}
	if err := d.RecordVaultSelfCheck(ctx, drive.VaultSelfCheck{Status: drive.SelfCheckIncomplete, Divergent: 4, CheckErrors: 3}); err != nil {
		t.Fatal(err)
	}
	if n, div, _, _, completed := read(); n != 1 || div != 4 || completed != at/1000 {
		t.Fatalf("an incomplete sweep: divergent %d, completed %d", div, completed)
	}
	for _, status := range []string{drive.SelfCheckTimeout, drive.SelfCheckNotChecked, drive.SelfCheckFailed} {
		if err := d.RecordVaultSelfCheck(ctx, drive.VaultSelfCheck{Status: status, CheckErrors: 9}); err != nil {
			t.Fatal(err)
		}
		if _, div, _, errs, completed := read(); div != 4 || errs != 3 || completed != at/1000 {
			t.Fatalf("%s moved the completed sweep: errors %d, completed %d", status, errs, completed)
		}
	}
	for _, table := range []string{"drive_vault_selfcheck", "drive_vaults"} {
		if _, err := conn.ExecContext(ctx, `SELECT 1 FROM `+schema+`.`+table+` LIMIT 1`); err == nil {
			t.Errorf("the scrape role reads %s", table)
		}
	}
}

// A PostgreSQL database at schema 55 gains the self-check's record on reopen, once.
func TestPostgresVaultSelfCheckSchemaUpgrade(t *testing.T) {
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
	for _, q := range append(append([]string{}, dropSchema57Postgres...), `DROP TABLE drive_vault_selfcheck, drive_vault_window_probes`, `DROP INDEX drive_vaults_feed_fenced`, `DELETE FROM drive_schema WHERE version >= 56`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for range 2 {
		up, err := store.Open(ctx, cfg, testdb.Key)
		if err != nil {
			t.Fatalf("reopen at 55: %v", err)
		}
		if err := up.Drive().RecordVaultSelfCheck(ctx, drive.VaultSelfCheck{Status: drive.SelfCheckNotChecked}); err != nil {
			t.Fatal(err)
		}
		if err := up.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A SQLite database at schema 55, before the self-check's, gains its record on migration.
func TestVaultSelfCheckSchemaUpgrade(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "upgrades to the self-check schema")
	ctx := context.Background()
	db := testdb.Open(t, testdb.Config(t))
	if err := migrations.Run(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	d, err := drive.OpenAt(ctx, db, testdb.Key, 55)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`SELECT 1 FROM drive_vault_selfcheck`); err == nil {
		t.Fatal("self-check table before its schema version")
	}
	if err := drive.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordVaultSelfCheck(ctx, drive.VaultSelfCheck{Status: drive.SelfCheckOK, CompletedMS: 1}); err != nil {
		t.Fatal(err)
	}
}
