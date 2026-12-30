package drive_test

import (
	"context"
	"database/sql"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// The catalogue as either backend records it.

func tables(t *testing.T, db *sql.DB) []string {
	if qmark.Is(db) {
		return strs(t, db, `SELECT table_name FROM information_schema.tables WHERE table_schema=current_schema() AND table_type='BASE TABLE' ORDER BY table_name`)
	}
	return strs(t, db, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
}

// columnTypes are table's columns as "name type", the type as either backend stores it:
// int64, int32, text or bool.
func columnTypes(t *testing.T, db *sql.DB, table string) []string {
	if qmark.Is(db) {
		return strs(t, db, `SELECT column_name||' '||CASE data_type WHEN 'bigint' THEN 'int64' WHEN 'integer' THEN 'int32' WHEN 'boolean' THEN 'bool' ELSE data_type END FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? ORDER BY ordinal_position`, table)
	}
	return strs(t, db, `SELECT name||' '||CASE upper(type) WHEN 'INTEGER' THEN 'int64' WHEN 'BIGINT' THEN 'int64' WHEN 'BOOLEAN' THEN 'bool' ELSE lower(type) END FROM pragma_table_info(?) ORDER BY cid`, table)
}

func columns(t *testing.T, db *sql.DB, table string) []string {
	if qmark.Is(db) {
		return strs(t, db, `SELECT column_name FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? ORDER BY ordinal_position`, table)
	}
	return strs(t, db, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
}

// indexes are table's named indexes, not the ones its constraints make.
func indexes(t *testing.T, db *sql.DB, table string) []string {
	if qmark.Is(db) {
		return strs(t, db, `SELECT i.relname FROM pg_index x JOIN pg_class i ON i.oid=x.indexrelid JOIN pg_class c ON c.oid=x.indrelid LEFT JOIN pg_constraint k ON k.conindid=x.indexrelid WHERE c.relname=? AND c.relnamespace=current_schema()::regnamespace AND k.oid IS NULL ORDER BY 1`, table)
	}
	return strs(t, db, `SELECT name FROM sqlite_master WHERE type='index' AND tbl_name=? AND sql IS NOT NULL ORDER BY name`, table)
}

// triggers are the triggers on table ("" for every table) whose names match like.
func triggers(t *testing.T, db *sql.DB, table, like string) []string {
	if qmark.Is(db) {
		return strs(t, db, `SELECT g.tgname FROM pg_trigger g JOIN pg_class c ON c.oid=g.tgrelid WHERE NOT g.tgisinternal AND c.relnamespace=current_schema()::regnamespace AND (?='' OR c.relname=?) AND g.tgname LIKE ? ORDER BY 1`, table, table, like)
	}
	return strs(t, db, `SELECT name FROM sqlite_master WHERE type='trigger' AND (?='' OR tbl_name=?) AND name LIKE ? ORDER BY name`, table, table, like)
}

func dropTrigger(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	q := `DROP TRIGGER ` + name
	if qmark.Is(db) {
		var table string
		if err := db.QueryRow(`SELECT c.relname FROM pg_trigger g JOIN pg_class c ON c.oid=g.tgrelid WHERE g.tgname=? AND c.relnamespace=current_schema()::regnamespace`, name).Scan(&table); err != nil {
			t.Fatal(name, err)
		}
		q += ` ON ` + table
	}
	if _, err := db.Exec(q); err != nil {
		t.Fatal(q, err)
	}
}

// references reports whether child has a foreign key to parent.
func references(t *testing.T, db *sql.DB, child, parent string) bool {
	if testdb.Postgres() {
		return len(strs(t, db, `SELECT 1 FROM pg_constraint WHERE contype='f' AND conrelid=?::regclass AND confrelid=?::regclass`, child, parent)) > 0
	}
	return len(strs(t, db, `SELECT "table" FROM pragma_foreign_key_list(?) WHERE "table"=?`, child, parent)) > 0
}

// cascades reports whether child has a foreign key to parent that deletes child's rows with
// their parent row (ON DELETE CASCADE).
func cascades(t *testing.T, db *sql.DB, child, parent string) bool {
	if testdb.Postgres() {
		return len(strs(t, db, `SELECT 1 FROM pg_constraint WHERE contype='f' AND confdeltype='c' AND conrelid=?::regclass AND confrelid=?::regclass`, child, parent)) > 0
	}
	return len(strs(t, db, `SELECT "table" FROM pragma_foreign_key_list(?) WHERE "table"=? AND on_delete='CASCADE'`, child, parent)) > 0
}

// orgIDColumn is table's org_id: whether it is NOT NULL, and its default as SQL text.
func orgIDColumn(db *sql.DB, table string) (notNull bool, def string, err error) {
	var d sql.NullString
	if qmark.Is(db) {
		var nullable string
		err = db.QueryRow(`SELECT is_nullable,column_default FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=? AND column_name='org_id'`, table).Scan(&nullable, &d)
		return nullable == "NO", strings.TrimSuffix(d.String, "::text"), err
	}
	var n int
	err = db.QueryRow(`SELECT "notnull",dflt_value FROM pragma_table_info(?) WHERE name='org_id'`, table).Scan(&n, &d)
	return n == 1, d.String, err
}

// catalogue is a database's drive tables, each with its columns, indexes and triggers.
func catalogue(t *testing.T, db *sql.DB) map[string][]string {
	out := map[string][]string{}
	for _, table := range tables(t, db) {
		if !strings.HasPrefix(table, "drive_") && !slices.Contains([]string{"users", "groups", "audit_records", "group_members"}, table) {
			continue
		}
		var entry []string
		for _, c := range columnTypes(t, db, table) {
			if strings.HasPrefix(table, "drive_") || strings.HasPrefix(c, "org_id ") {
				entry = append(entry, "column "+c)
			}
		}
		for _, i := range indexes(t, db, table) {
			if strings.HasPrefix(i, "drive_") || i == "idx_users_kysignon_subject" {
				entry = append(entry, "index "+i)
			}
		}
		for _, g := range triggers(t, db, table, "%") {
			entry = append(entry, "trigger "+g)
		}
		slices.Sort(entry)
		out[table] = entry
	}
	return out
}

// postgresOnly are the PostgreSQL forms of what SQLite's one writer gives for free.
var postgresOnly = map[string][]string{"drive_changes": {"trigger drive_changes_in_order"}}

// A PostgreSQL drive has every table, column (of the same type: 64-bit where SQLite's INTEGER
// is), index and trigger a SQLite one has, and nothing else but postgresOnly.
func TestBackendsHaveTheSameColumns(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("compares a PostgreSQL drive with SQLite's")
	}
	ctx := context.Background()
	open := func(cfg config.DatabaseConfig) *sql.DB {
		st, err := store.Open(ctx, cfg, testdb.Key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return testdb.Open(t, cfg)
	}
	pg := catalogue(t, open(testdb.Config(t)))
	lite := catalogue(t, open(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "lite.db")}))
	for table, extra := range postgresOnly {
		pg[table] = slices.DeleteFunc(pg[table], func(e string) bool { return slices.Contains(extra, e) })
	}
	delete(lite, "drive_name_scrub") // a SQLite upgrade's marker
	for _, table := range slices.Sorted(maps.Keys(lite)) {
		if !slices.Equal(pg[table], lite[table]) {
			t.Errorf("%s:\n postgres %v\n sqlite   %v", table, pg[table], lite[table])
		}
	}
	for table := range pg {
		if lite[table] == nil {
			t.Errorf("%s exists only on PostgreSQL", table)
		}
	}
}

// A schema entry appended for SQLite needs its PostgreSQL form in schema_postgres.go.
func TestPostgresSchemaIsCurrent(t *testing.T) {
	t.Parallel()
	if drive.PostgresVersion != drive.SchemaVersion {
		t.Fatalf("PostgreSQL schema is at %d, SQLite at %d: add the new entries to schema_postgres.go", drive.PostgresVersion, drive.SchemaVersion)
	}
}

// Processes starting together on an empty PostgreSQL database all open it: one creates the
// schema while the others wait, then find it done.
func TestConcurrentFirstStartsOpen(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite opens one file with one writer")
	}
	cfg := testdb.Config(t)
	const n = 4
	errs := make(chan error, n)
	for range n {
		go func() {
			st, err := store.Open(context.Background(), cfg, testdb.Key)
			if err == nil {
				err = st.Close()
			}
			errs <- err
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

// dropSchema57Postgres reverts the objects of PostgreSQL schemas 57 to 69 so older-schema upgrade tests
// can reopen and replay through schema 57 cleanly.
var dropSchema57Postgres = []string{
	`DROP TABLE IF EXISTS drive_vault_releases`, // schema 69
	`DROP FUNCTION IF EXISTS drive_phone_sid_logout, drive_phone_subject_logout, drive_phone_replaced_ended, drive_phone_tokens_ended CASCADE`,
	`ALTER TABLE drive_devices DROP COLUMN IF EXISTS read_only, DROP COLUMN IF EXISTS sign_in_until, DROP COLUMN IF EXISTS sign_in_binding, DROP COLUMN IF EXISTS sign_in_binding_until, DROP COLUMN IF EXISTS old_hash, DROP COLUMN IF EXISTS old_pubkey, DROP COLUMN IF EXISTS identity_tokens, DROP COLUMN IF EXISTS identity_refresh_state, DROP COLUMN IF EXISTS identity_refresh_attempt, DROP COLUMN IF EXISTS identity_refresh_at`, // schemas 67, 68
	// schema 66
	`DROP FUNCTION IF EXISTS drive_vaults_kind_fixed, drive_vault_records_kind, drive_workspace_vaults_kind CASCADE`,
	`DROP TABLE IF EXISTS drive_people_members, drive_people_folders`,
	`ALTER TABLE drive_vault_records DROP COLUMN IF EXISTS kind`,
	`ALTER TABLE drive_vaults DROP COLUMN IF EXISTS kind, DROP COLUMN IF EXISTS feed_read`,
	`DROP TABLE IF EXISTS drive_vault_turns`,                                                          // schema 65
	`DROP TABLE IF EXISTS drive_vault_unplaced`,                                                       // schema 64
	`DROP INDEX IF EXISTS drive_vault_items_purged`,                                                   // schema 64
	`ALTER TABLE drive_orgs DROP COLUMN IF EXISTS export_allowed, DROP COLUMN IF EXISTS export_until`, // schema 63
	`ALTER TABLE drive_devices DROP COLUMN IF EXISTS export_only`,                                     // schema 63
	`DROP TABLE IF EXISTS drive_unread_accounts`,                                                      // schema 62
	`ALTER TABLE drive_orgs DROP COLUMN IF EXISTS restored_at, DROP COLUMN IF EXISTS resync_since`,    // schema 62
	`DROP TABLE IF EXISTS drive_removals`,                                                             // schema 61
	`ALTER TABLE drive_vault_records DROP COLUMN IF EXISTS replayed`,                                  // schema 60
	`DROP TABLE IF EXISTS drive_ended_devices`,                                                        // schema 59
	`DROP TABLE IF EXISTS drive_upload_receipts`,                                                      // schema 58
	`DROP VIEW IF EXISTS drive_org_usage`,
	`DROP TABLE IF EXISTS drive_org_usage_buckets`,
	`ALTER TABLE drive_vaults DROP COLUMN IF EXISTS feed_head_seq, DROP COLUMN IF EXISTS feed_epoch, DROP COLUMN IF EXISTS feed_link_seq, DROP COLUMN IF EXISTS feed_head_hash`,
	`DROP INDEX IF EXISTS drive_shares_workspace, drive_vault_feed_epoch_link, drive_public_links_blob, drive_unresolved_writes_org, drive_completions_org, drive_vault_editor_blobs_pending`,
	`DROP TRIGGER IF EXISTS drive_versions_usage_ins ON drive_versions`,
	`DROP TRIGGER IF EXISTS drive_versions_usage_del ON drive_versions`,
	`DROP TRIGGER IF EXISTS drive_versions_usage_upd ON drive_versions`,
	`DROP TRIGGER IF EXISTS drive_vault_versions_usage_ins ON drive_vault_versions`,
	`DROP TRIGGER IF EXISTS drive_vault_versions_usage_del ON drive_vault_versions`,
	`DROP TRIGGER IF EXISTS drive_vault_versions_usage_upd ON drive_vault_versions`,
	`DROP TRIGGER IF EXISTS drive_vault_uploads_usage_ins ON drive_vault_uploads`,
	`DROP TRIGGER IF EXISTS drive_vault_uploads_usage_del ON drive_vault_uploads`,
	`DROP TRIGGER IF EXISTS drive_vault_uploads_usage_upd ON drive_vault_uploads`,
	`DROP TRIGGER IF EXISTS drive_vault_rooms_usage_ins ON drive_vault_rooms`,
	`DROP TRIGGER IF EXISTS drive_vault_rooms_usage_del ON drive_vault_rooms`,
	`DROP TRIGGER IF EXISTS drive_vault_rooms_usage_upd ON drive_vault_rooms`,
	`DROP TRIGGER IF EXISTS drive_vault_editor_blobs_usage_ins ON drive_vault_editor_blobs`,
	`DROP TRIGGER IF EXISTS drive_vault_editor_blobs_usage_del ON drive_vault_editor_blobs`,
	`DROP TRIGGER IF EXISTS drive_vault_editor_blobs_usage_upd ON drive_vault_editor_blobs`,
	`DROP TRIGGER IF EXISTS drive_upload_sessions_usage_ins ON drive_upload_sessions`,
	`DROP TRIGGER IF EXISTS drive_upload_sessions_usage_del ON drive_upload_sessions`,
	`DROP TRIGGER IF EXISTS drive_upload_sessions_usage_upd ON drive_upload_sessions`,
	`DROP TRIGGER IF EXISTS drive_public_links_usage_ins ON drive_public_links`,
	`DROP TRIGGER IF EXISTS drive_public_links_usage_del ON drive_public_links`,
	`DROP TRIGGER IF EXISTS drive_public_links_usage_upd ON drive_public_links`,
	`DROP TRIGGER IF EXISTS drive_vault_bindings_usage_del ON drive_vault_bindings`,
	`DROP TRIGGER IF EXISTS drive_vaults_usage_del ON drive_vaults`,
	`DROP FUNCTION IF EXISTS drive_versions_usage_ins(), drive_versions_usage_del(), drive_versions_usage_upd(),
		drive_vault_versions_usage_ins(), drive_vault_versions_usage_del(), drive_vault_versions_usage_upd(),
		drive_vault_uploads_usage_ins(), drive_vault_uploads_usage_del(), drive_vault_uploads_usage_upd(),
		drive_vault_rooms_usage_ins(), drive_vault_rooms_usage_del(), drive_vault_rooms_usage_upd(),
		drive_vault_editor_blobs_usage_ins(), drive_vault_editor_blobs_usage_del(), drive_vault_editor_blobs_usage_upd(),
		drive_upload_sessions_usage_ins(), drive_upload_sessions_usage_del(), drive_upload_sessions_usage_upd(),
		drive_public_links_usage_ins(), drive_public_links_usage_del(), drive_public_links_usage_upd(),
		drive_vault_bindings_usage_del(), drive_vaults_usage_del()`,
}

// Reopening an existing PostgreSQL database recorded at version 30 must apply the remaining migrations
// so drive_cells, search tables, and drive_orgs.home_region persist across subsequent opens.
func TestPostgresUpgradeFromVersion30Persists(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL upgrade path")
	}
	cfg := testdb.Config(t)
	ctx := context.Background()
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg)
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS drive_org_home_fixed ON drive_orgs`,
		`DROP FUNCTION IF EXISTS drive_org_home_fixed()`,
		`DROP TABLE drive_search_queue`,
		`DROP TABLE drive_search_index`,
		`DROP FUNCTION IF EXISTS drive_search_queue_org_exists()`,
		`DROP FUNCTION IF EXISTS drive_search_queue_org_fixed()`,
		`DROP FUNCTION IF EXISTS drive_search_index_org_exists()`,
		`DROP FUNCTION IF EXISTS drive_search_index_org_fixed()`,
		`DROP TABLE drive_cells`,
		`ALTER TABLE drive_orgs DROP COLUMN home_region`,
		`DROP FUNCTION drive_vaults_kind_fixed, drive_vault_records_kind, drive_workspace_vaults_kind CASCADE`,
		`DROP TABLE drive_people_members, drive_people_folders`,
		`DROP TABLE drive_workspace_vaults`,
		`DROP FUNCTION drive_workspace_vaults_org_fixed()`,
		`DROP TABLE drive_vault_rates`,
		`DROP TABLE drive_vault_usage`,
		`DROP TABLE drive_completions`,
		`DROP TABLE drive_vault_releases`,
		`DROP TABLE drive_vault_turns`,
		`DROP TABLE drive_vault_unplaced`,
		`DROP TABLE drive_unread_accounts`,
		`ALTER TABLE drive_orgs DROP COLUMN restored_at, DROP COLUMN resync_since`,
		`DROP TABLE drive_removals`,
		`DROP TABLE drive_ended_devices`,
		`DROP TABLE drive_upload_receipts`,
		`DROP TABLE drive_suite_subjects, drive_suite_feed, drive_suite_foreign_orgs`,
		`ALTER TABLE drive_upload_sessions DROP COLUMN reserved`,
		`DROP TABLE drive_vault_upload_segments`,
		`DROP TABLE drive_vault_uploads`,
		`DROP TABLE drive_vault_file_states`,
		`DROP TABLE drive_vault_version_purges`,
		`DROP TABLE drive_vault_nonces`,
		`DROP TABLE drive_vault_selfcheck, drive_vault_window_probes`,
		`DROP INDEX drive_vaults_feed_fenced`,
		`DROP TABLE drive_vault_intents`,
		`DROP TABLE drive_vault_notices, drive_vault_restart_reports`,
		`DROP TABLE drive_vault_feed`,
		`DROP TABLE drive_vault_retired_rooms`,
		`DROP TABLE drive_vault_recovery`,
		`DROP TABLE drive_vault_rooms`,
		`DROP TABLE drive_vault_editor_blobs`,
		`DROP TABLE drive_vault_bindings`,
		`DROP TABLE drive_vault_versions`,
		`DROP TABLE drive_vault_records`,
		`DROP TABLE drive_vaults`,
		`DROP TABLE drive_vault_user_keys`,
		`DROP FUNCTION drive_vault_records_org_exists(), drive_vault_records_org_fixed(),
			drive_vaults_org_exists(), drive_vaults_org_fixed(),
			drive_vault_user_keys_org_exists(), drive_vault_user_keys_org_fixed()`,
		`DROP TABLE drive_public_link_segments, drive_public_links, drive_public_link_usage, drive_public_strikes`,
		`DROP FUNCTION drive_public_links_org_exists(), drive_public_links_org_fixed(),
			drive_public_link_usage_org_exists(), drive_public_link_usage_org_fixed(),
			drive_public_strikes_org_exists(), drive_public_strikes_org_fixed()`,
		`ALTER TABLE drive_orgs DROP COLUMN first_payment_completed_at, DROP COLUMN export_allowed, DROP COLUMN export_until`,
		`DROP INDEX drive_device_codes_session, drive_device_codes_sids, drive_device_codes_user`,
		`DROP INDEX drive_shares_workspace`,
		`DROP INDEX drive_devices_sids`,
		`DROP INDEX drive_devices_session`,
		`DROP FUNCTION IF EXISTS drive_phone_sid_logout, drive_phone_subject_logout, drive_phone_replaced_ended, drive_phone_tokens_ended CASCADE`,
		`ALTER TABLE drive_devices DROP COLUMN sso_sid, DROP COLUMN login_at, DROP COLUMN session_hash, DROP COLUMN hard_expires_at, DROP COLUMN export_only,
			DROP COLUMN read_only, DROP COLUMN sign_in_until, DROP COLUMN sign_in_binding, DROP COLUMN sign_in_binding_until, DROP COLUMN old_hash, DROP COLUMN old_pubkey,
			DROP COLUMN identity_tokens, DROP COLUMN identity_refresh_state, DROP COLUMN identity_refresh_attempt, DROP COLUMN identity_refresh_at`,
		`ALTER TABLE drive_device_codes DROP COLUMN sso_sid, DROP COLUMN login_at, DROP COLUMN session_hash, DROP COLUMN hard_expires_at`,
		`ALTER TABLE drive_orgs DROP COLUMN storage_erasure_due, DROP COLUMN purged_at`,
		`ALTER TABLE drive_erasures DROP COLUMN storage_erasure_due, DROP COLUMN erased_at`,
		`DROP TABLE drive_erasure_blobs`,
		`DROP TABLE drive_erasure_staging`,
		`DROP TABLE drive_unresolved_writes`,
		`DROP VIEW IF EXISTS drive_org_usage`,
		`DROP TABLE drive_org_usage_buckets`,
		`DROP TRIGGER IF EXISTS drive_versions_usage_ins ON drive_versions`,
		`DROP TRIGGER IF EXISTS drive_versions_usage_del ON drive_versions`,
		`DROP TRIGGER IF EXISTS drive_versions_usage_upd ON drive_versions`,
		`DROP TRIGGER IF EXISTS drive_upload_sessions_usage_ins ON drive_upload_sessions`,
		`DROP TRIGGER IF EXISTS drive_upload_sessions_usage_del ON drive_upload_sessions`,
		`DROP TRIGGER IF EXISTS drive_upload_sessions_usage_upd ON drive_upload_sessions`,
		`DROP FUNCTION IF EXISTS drive_versions_usage_ins(), drive_versions_usage_del(), drive_versions_usage_upd(),
			drive_vault_versions_usage_ins(), drive_vault_versions_usage_del(), drive_vault_versions_usage_upd(),
			drive_vault_uploads_usage_ins(), drive_vault_uploads_usage_del(), drive_vault_uploads_usage_upd(),
			drive_vault_rooms_usage_ins(), drive_vault_rooms_usage_del(), drive_vault_rooms_usage_upd(),
			drive_vault_editor_blobs_usage_ins(), drive_vault_editor_blobs_usage_del(), drive_vault_editor_blobs_usage_upd(),
			drive_upload_sessions_usage_ins(), drive_upload_sessions_usage_del(), drive_upload_sessions_usage_upd(),
			drive_public_links_usage_ins(), drive_public_links_usage_del(), drive_public_links_usage_upd(),
			drive_vault_bindings_usage_del(), drive_vaults_usage_del()`,
		`DELETE FROM drive_schema WHERE version >= 31`,
		`INSERT INTO drive_workspaces(id,name,quota) VALUES('upgrade-workspace','Upgrade workspace',1024)`,
		`INSERT INTO drive_upload_sessions(id,owner,workspace,parent,name,name_hmac,file,expected,size,expires) VALUES('upgrade-session','owner','upgrade-workspace','','Upload','test','',0,4,unixepoch()+3600)`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	upgraded, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatalf("reopen at version 30: %v", err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatalf("reopen after upgrade: %v", err)
	}
	defer reopened.Close()
	var version int
	if err := db.QueryRowContext(ctx, `SELECT MAX(version) FROM drive_schema`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != drive.PostgresVersion {
		t.Fatalf("drive_schema max version = %d, want %d", version, drive.PostgresVersion)
	}
	var reserved bool
	if err := db.QueryRowContext(ctx, `SELECT reserved FROM drive_upload_sessions WHERE id='upgrade-session'`).Scan(&reserved); err != nil || reserved {
		t.Fatalf("legacy session must survive without a reservation: reserved=%t, %v", reserved, err)
	}
	for _, query := range []string{
		`SELECT home_region FROM drive_orgs LIMIT 1`,
		`SELECT COUNT(*) FROM drive_cells`,
		`SELECT COUNT(*) FROM drive_search_index`,
		`SELECT COUNT(*) FROM drive_search_queue`,
		`SELECT COUNT(*) FROM drive_suite_feed`,
		`SELECT COUNT(*) FROM drive_suite_subjects`,
		`SELECT COUNT(*) FROM drive_suite_foreign_orgs`,
		`SELECT sso_sid, login_at, session_hash, hard_expires_at FROM drive_devices LIMIT 1`,
		`SELECT sso_sid, login_at, session_hash, hard_expires_at FROM drive_device_codes LIMIT 1`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("post-upgrade query %q failed: %v", query, err)
		}
	}
}
