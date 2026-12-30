package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/jackc/pgx/v5/pgconn"
)

func needPostgres(t *testing.T) {
	t.Helper()
	if !testdb.Postgres() {
		t.Skip("migrates into PostgreSQL")
	}
}

func strs(t *testing.T, db *sql.DB, q string, args ...any) []string {
	t.Helper()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatal(q, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func count(t *testing.T, db *sql.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(table, err)
	}
	return n
}

// source is a SQLite deployment with a row in every table, the way the server writes them
// where that is easy and by hand elsewhere. It returns the database path and a published
// file's ID.
func source(t *testing.T) (string, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	cfg := config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(dir, "ky_server.db")}
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, u := range []*store.User{
		{ID: "owner", Username: "owner", Email: "owner@local.test", PasswordHash: "hash", Role: "admin", Status: "active", SSOProvider: "local", MustChangePassword: true},
		{ID: "member", Username: "member", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "subject"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "team", DisplayName: "Team", ExternalID: "ext", Members: []string{"member"}}, true); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "session", UserID: "owner", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "hash", false); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := st.Audit().LogAudit(ctx, &store.AuditRecord{UserID: "owner", Action: "auth.login"}); err != nil {
			t.Fatal(err)
		}
	}
	d := st.Drive()
	w, err := d.CreateWorkspace(ctx, "owner", "Team files", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Grant(ctx, "owner", w.ID, "team", "editor"); err != nil {
		t.Fatal(err)
	}
	folder, err := d.AddFolder(ctx, "member", w.ID, "", "Reports")
	if err != nil {
		t.Fatal(err)
	}
	v, err := drive.WriteBlob(objects.Dir(filepath.Join(dir, "blobs")), drive.Deployment(testdb.Key), strings.NewReader("kept"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	f, err := d.Publish(ctx, "member", drive.File{Workspace: w.ID, Parent: folder.ID, Name: "notes.txt"}, v, 0)
	if err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg)
	for _, q := range []string{
		// A row an older release wrote, its time in SQLite's own format.
		`INSERT INTO users(id,username,created_at,updated_at) VALUES('old','old',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO mfa_challenges(token_hash,user_id,expires_at) VALUES('mfa','owner',CURRENT_TIMESTAMP)`,
		`INSERT INTO session_logouts(token_hash,expires_at) VALUES('sesshash',CURRENT_TIMESTAMP)`,
		`INSERT INTO sso_logouts(sid,expires_at) VALUES('sid',CURRENT_TIMESTAMP)`,
		`INSERT INTO sso_logout_tokens(jti,expires_at) VALUES('jti',CURRENT_TIMESTAMP)`,
		`INSERT INTO sso_subject_logouts(provider,subject,cutoff,expires_at) VALUES('kysignon','s',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO drive_suite_groups(kyid,workspace,grp) VALUES('kyid','` + w.ID + `','team')`,
		`INSERT INTO drive_suite_feed(org_id,kyid,name,slug,state,pending) VALUES('not-mirrored','pending','Pending','pending','active',true)`,
		`INSERT INTO drive_suite_subjects(org_id,kyid,subject) VALUES('not-mirrored','pending','late')`,
		`INSERT INTO drive_suite_foreign_orgs(org_id) VALUES('other-cell')`,
		// Change seqs with gaps, as purged history leaves them.
		`INSERT INTO drive_changes(seq,workspace,kind,item,created) VALUES(90,'` + w.ID + `','file','` + f.ID + `',1),(95,'` + w.ID + `','folder','` + folder.ID + `',1)`,
		`INSERT INTO drive_change_floor(workspace,seq) VALUES('` + w.ID + `',0)`,
		`INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('share','` + w.ID + `','file','` + f.ID + `','user','owner','reader','member','now')`,
		`INSERT INTO drive_links(id,workspace,resource_kind,resource_id,role,scope,token_hash,created_by,created) VALUES('link','` + w.ID + `','file','` + f.ID + `','reader','org','link-hash','member','now')`,
		`INSERT INTO drive_link_users VALUES('link','owner','now')`,
		`INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,revoked) VALUES('service','owner','` + w.ID + `','Service','reader','service-hash',1,true)`,
		`INSERT INTO session_ends(token_hash,user_id,created_at,reason,ended_at) VALUES('ended','member',CURRENT_TIMESTAMP,'expired',CURRENT_TIMESTAMP)`,
		`INSERT INTO drive_editor_sessions(id,file_id,revision,user_id,token_hash,expires,editable) VALUES('editor','` + f.ID + `',1,'member','editor-hash',1,false)`,
		`INSERT INTO drive_editor_documents(key,file_id,base_revision,current_revision) VALUES('document','` + f.ID + `',1,1)`,
		`INSERT INTO drive_editor_saves(key,digest,revision) VALUES('document','digest',1)`,
		`INSERT INTO drive_upload_sessions(id,owner,workspace,parent,name,name_hmac,file,expected,size,expires) VALUES('upload','member','` + w.ID + `','','n','mac','',4,4,1)`,
		`INSERT INTO drive_upload_segments(session,start,path,size) VALUES('upload',0,'segment',4)`,
		`INSERT INTO drive_upload_receipts(session,owner,workspace,parent,name,file,revision,saved,ticket,token_hash,pairing) VALUES('saved','owner','` + w.ID + `','','n','` + f.ID + `',1,1,'ticket-0','spent-hash','pairing')`,
		`INSERT INTO drive_blob_kyb1(blob) VALUES('sealed')`,
		`INSERT INTO drive_blob_retire(blob) VALUES('retired')`,
		`INSERT INTO drive_app_passwords(id,user_id,name,hash,created,scope) VALUES('dav','owner','DAV','dav-hash','now','dav')`,
		`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used) VALUES('device','owner','Desktop','linux','device-hash','now',1)`,
		`INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires) VALUES('code','owner','Desktop','linux','challenge',1)`,
		`INSERT INTO drive_view_copies(id,user_id,workspace,name,size,pairing,ticket_expires,expires) VALUES('view','owner','` + w.ID + `','name',1,'pairing',1,1)`,
		`INSERT INTO drive_peer_settings(user_id,enabled) VALUES('owner',1)`,
		`INSERT INTO drive_peer_folders(owner,folder) VALUES('owner','` + folder.ID + `')`,
		`INSERT INTO drive_peer_tickets(id,token_hash,owner,name,size,expires,pairing) VALUES('ticket','ticket-hash','owner','name',1,1,'pairing')`,
		`INSERT INTO drive_peer_picks(owner,file,expires) VALUES('owner','` + f.ID + `',1)`,
		`INSERT INTO drive_peer_guest(user_id) VALUES('owner')`,
		`INSERT INTO drive_cells(cell) VALUES('e2e-1')`,
		`INSERT INTO drive_search_index(org_id,object,version) VALUES('` + drive.DefaultOrg + `','snapshot',1)`,
		`INSERT INTO drive_search_queue(org_id,file,first,not_before) VALUES('` + drive.DefaultOrg + `','` + f.ID + `',1,1)`,
		`INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES('` + drive.DefaultOrg + `','owner','fixture-public-key')`,
		`INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,recovery_copy) VALUES('` + drive.DefaultOrg + `','owner',1,'fixture-recovery','fixture-copy')`,
		`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('` + drive.DefaultOrg + `','vault-fixture','log',1,'head')`,
		`INSERT INTO drive_vault_records(org_id,vault_id,sequence,body) VALUES('` + drive.DefaultOrg + `','vault-fixture',1,'fixture-record')`,
		`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest)
			VALUES('` + drive.DefaultOrg + `','vault-fixture','vault-file',1,'vault-blob','digest',42,'manifest')`,
		`INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding)
			VALUES('` + drive.DefaultOrg + `','vault-fixture','vault-file','head','binding','body')`,
		`INSERT INTO drive_vault_rooms(room,binding_id) VALUES('room','binding')`,
		`INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_size,checkpoint_digest)
			VALUES('editor-blob','binding','checkpoint-object',17,'checkpoint-digest')`,
		`INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires)
			VALUES('vault-upload','` + drive.DefaultOrg + `','vault-fixture','vault-file',2,'owner','device','manifest',9,1)`,
		`INSERT INTO drive_vault_upload_segments(session,start,path,size) VALUES('vault-upload',0,'segment',9)`,
		`INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES('` + drive.DefaultOrg + `','vault-fixture','vault-file','trashed',1,'statement')`,
		`INSERT INTO drive_vault_version_purges(org_id,vault_id,file_id,revision,statement) VALUES('` + drive.DefaultOrg + `','vault-fixture','vault-file',3,'statement')`,
		`INSERT INTO drive_vault_unplaced(org_id,vault_id,file_id,since) VALUES('` + drive.DefaultOrg + `','vault-fixture','unplaced',1)`,
		`INSERT INTO drive_vault_turns(org_id,vault_id,turn_id,device,asked,seen) VALUES('` + drive.DefaultOrg + `','vault-fixture','turn','device',1,1)`,
		`INSERT INTO drive_vault_nonces(org_id,vault_id,nonce) VALUES('` + drive.DefaultOrg + `','vault-fixture','nonce')`,
		`INSERT INTO drive_vault_retired_rooms(room) VALUES('retired-room')`,
		`INSERT INTO drive_vault_feed(org_id,vault_id,seq,body,kind) VALUES('` + drive.DefaultOrg + `','vault-fixture',1,'{}','op')`,
		`INSERT INTO drive_vault_intents(org_id,vault_id,intent_id,user_id,state,intent_ms) VALUES('` + drive.DefaultOrg + `','vault-fixture','0123456789abcdef0123456789abcdef','owner','cancelled',1)`,
		`INSERT INTO drive_vault_releases(org_id,vault_id,release_id,user_id,staff,confirmed_by,reason,restored,feed_restored,opened,until) VALUES('` + drive.DefaultOrg + `','vault-fixture','release','owner','staff','admin','why',1,1,1,2)`,
		`INSERT INTO drive_vault_notices(org_id,vault_id,restore_id,digest,epoch,body,loaded_ms,expires_ms) VALUES('` + drive.DefaultOrg + `','vault-fixture','r1','d1',1,'{}',1,2)`,
		`INSERT INTO drive_vault_restart_reports(org_id,vault_id,epoch,link,notice,time_ms) VALUES('` + drive.DefaultOrg + `','vault-fixture',1,'l1','n1',1)`,
		`INSERT INTO drive_vault_window_probes(org_id,vault_id,probed_ms) VALUES('` + drive.DefaultOrg + `','vault-fixture',1)`,
		`INSERT INTO drive_vault_selfcheck(id,status,checked_ms,duration_ms,completed_ms,divergent,restore_marked,check_errors) VALUES(1,'ok',2,3,2,0,0,1)`,
		`INSERT INTO drive_completions(session,cell,org,queued,seen,lease) VALUES('completion','','org',1,1,0)`,
		`INSERT INTO drive_vault_usage(org_id,items,bytes) VALUES('` + drive.DefaultOrg + `',3,300)`,
		`INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES('` + w.ID + `','` + drive.DefaultOrg + `','vault-fixture')`,
		`INSERT INTO drive_vault_rates(org_id,vault_id,kind,since,n) VALUES('` + drive.DefaultOrg + `','vault-fixture','transition',1,2)`,
		`INSERT INTO drive_erasures(subject,org_id,revision) VALUES('erased','org',1)`,
		`INSERT INTO drive_ended_devices(hash,ended,wipe) VALUES('ended-device',1,1)`,
		`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,kind) VALUES('` + drive.DefaultOrg + `','people-fixture','people-log',1,'head','people')`,
		`INSERT INTO drive_people_folders(org_id,vault_id,name,created) VALUES('` + drive.DefaultOrg + `','people-fixture','Plans',1)`,
		`INSERT INTO drive_people_members(org_id,vault_id,user_id,role) VALUES('` + drive.DefaultOrg + `','people-fixture','owner','manager')`,
		`INSERT INTO drive_removals(subject,revision,ended,until) VALUES('removed',1,1,2)`,
		`INSERT INTO drive_unread_accounts(user_id,since) SELECT id,1 FROM users ORDER BY id LIMIT 1`,
		`INSERT INTO drive_erasure_blobs(subject,blob) VALUES('erased','blob-1')`,
		`INSERT INTO drive_erasure_staging(subject,session) VALUES('erased','session-1')`,
		`INSERT INTO drive_unresolved_writes(key,org,at,hidden) VALUES('cells/e2e-1/orgs/org/blobs/x','org',1,0)`,
		`INSERT INTO drive_public_links(id,org_id,owner,size,received,upload_expires,blob,created,expires,max_downloads,downloads)
			VALUES('public-link','` + drive.DefaultOrg + `','owner',4,4,1,'public-blob',1,2,100,1)`,
		`INSERT INTO drive_public_link_segments(session,start,path,size) VALUES('public-link',0,'segment',4)`,
		`INSERT INTO drive_public_link_usage(org_id,owner,month,bytes) VALUES('` + drive.DefaultOrg + `','owner','2026-12',4)`,
		`INSERT INTO drive_public_strikes(id,org_id,account,notice,step,created,created_by) VALUES('strike','` + drive.DefaultOrg + `','owner','DMCA-1',1,1,'admin')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if _, err := d.EnsurePersonalWorkspace(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	for _, table := range store.MigrationTables {
		if count(t, db, table) == 0 {
			t.Fatalf("the source has no %s row: add one, so its copy is tested", table)
		}
	}
	return cfg.DSN, f.ID
}

// A migration copies every row, keeps change seqs and IDs, and leaves a store that works:
// the same key opens it, the copied file reads back, and new rows get fresh IDs.
func TestMigrateToPostgresKeepsEveryRow(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	ctx := context.Background()
	path, file := source(t)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lite := testdb.Open(t, config.DatabaseConfig{Driver: "sqlite", DSN: path})
	want := map[string]int64{}
	for _, table := range store.MigrationTables {
		want[table] = count(t, lite, table)
	}
	target := testdb.Config(t)
	pg := testdb.Open(t, target)

	for range 2 { // a check leaves nothing a second check or the copy trips on
		report, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, true)
		if err != nil {
			t.Fatal("check:", err)
		}
		if !maps(report.Rows, want) {
			t.Fatalf("check copied %v, want %v", report.Rows, want)
		}
		if n := count(t, pg, "users"); n != 0 {
			t.Fatalf("a check kept %d users", n)
		}
	}
	report, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false)
	if err != nil {
		t.Fatal(err)
	}
	if !maps(report.Rows, want) {
		t.Fatalf("copied %v, want %v", report.Rows, want)
	}
	for _, table := range store.MigrationTables {
		if n := count(t, pg, table); n != want[table] {
			t.Errorf("%s: %d rows, want %d", table, n, want[table])
		}
	}
	if got := strs(t, pg, `SELECT seq::text FROM drive_changes WHERE seq>=90 ORDER BY seq`); !slices.Equal(got, []string{"90", "95"}) {
		t.Errorf("change seqs %v, want [90 95]", got)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Error("the SQLite database changed")
	}

	st, err := store.Open(ctx, target, testdb.Key)
	if err != nil {
		t.Fatal("open the copy:", err)
	}
	defer st.Close()
	u, err := st.Users().GetUserByUsername(ctx, "owner")
	if err != nil || u.PasswordHash != "hash" || !u.MustChangePassword || u.CreatedAt.IsZero() {
		t.Fatalf("owner: %+v %v", u, err)
	}
	if _, err := st.Sessions().GetSession(ctx, "session"); err != nil {
		t.Fatal("session:", err)
	}
	d := st.Drive()
	f, err := d.File(ctx, "member", file, 1)
	if err != nil || f.Name != "notes.txt" {
		t.Fatalf("file: %+v %v", f, err)
	}
	// New rows: an audit record and a change row each take an ID past the copied ones.
	if err := st.Audit().LogAudit(ctx, &store.AuditRecord{UserID: "owner", Action: "after"}); err != nil {
		t.Fatal("audit after migration:", err)
	}
	if _, err := d.MoveFile(ctx, "member", f.ID, f.Revision, drive.Location{Workspace: f.Workspace, Parent: f.Parent, Name: "renamed.txt"}); err != nil {
		t.Fatal("change after migration:", err)
	}
	if got := strs(t, pg, `SELECT COUNT(*)::text FROM drive_changes WHERE seq>95`); got[0] != "1" {
		t.Errorf("%v change rows after the copied ones, want 1", got)
	}
	// Every sequence is past its column's largest value.
	for _, c := range strs(t, pg, `SELECT table_name||'.'||column_name FROM information_schema.columns WHERE table_schema=current_schema() AND (is_identity='YES' OR column_default LIKE 'nextval(%')`) {
		table, col, _ := strings.Cut(c, ".")
		var ok bool
		if err := pg.QueryRow(`SELECT (SELECT last_value FROM pg_sequences WHERE schemaname=current_schema() AND sequencename=split_part(pg_get_serial_sequence(?,?),'.',2))>=COALESCE(MAX(`+col+`),0) FROM `+table, table, col).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: sequence behind its rows (%v)", c, err)
		}
	}

	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false); err == nil || !strings.Contains(err.Error(), "already has data") {
		t.Fatalf("a second migration into the same database: %v", err)
	}
}

func maps(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A migration is refused before it copies anything while a server runs on the source, with
// another deployment's key, or into a database holding tables KyDrive does not know.
func TestMigrateToPostgresRefuses(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	ctx := context.Background()
	path, _ := source(t)
	target := testdb.Config(t)
	pg := testdb.Open(t, target)

	lock, err := store.LockSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false); err == nil || !strings.Contains(err.Error(), "stop the KyDrive server") {
		t.Errorf("while a server runs: %v", err)
	}
	lock.Close()

	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, bytes.Repeat([]byte{8}, 32), false); err == nil {
		t.Error("migrated with another key")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".postgres-migration-*")); len(left) > 0 {
		t.Errorf("a refused migration left %v", left)
	}
	if _, err := store.MigrateToPostgres(ctx, filepath.Join(t.TempDir(), "typo.db"), target.DSN, testdb.Key, false); err == nil {
		t.Error("migrated a missing file")
	}

	if _, err := pg.Exec(`CREATE TABLE stranger(id TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false); err == nil || !strings.Contains(err.Error(), "does not know") {
		t.Errorf("into a database with an unknown table: %v", err)
	}
	if n := len(strs(t, pg, `SELECT tablename FROM pg_tables WHERE schemaname=current_schema()`)); n != 1 {
		t.Errorf("a refused migration created %d tables", n-1)
	}
}

// A source table this release does not list is refused, not left behind.
func TestMigrateToPostgresRefusesAnUnknownSourceTable(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	path, _ := source(t)
	if _, err := testdb.Open(t, config.DatabaseConfig{Driver: "sqlite", DSN: path}).Exec(`CREATE TABLE extra(id TEXT)`); err != nil {
		t.Fatal(err)
	}
	target := testdb.Config(t)
	if _, err := store.MigrateToPostgres(context.Background(), path, target.DSN, testdb.Key, false); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("migrated around an unknown table: %v", err)
	}
	if n := count(t, testdb.Open(t, target), "users"); n != 0 {
		t.Fatalf("a refused migration copied %d users", n)
	}
}

// A source row PostgreSQL would read differently, or one whose foreign key points nowhere, is
// refused and nothing is kept.
func TestMigrateToPostgresRefusesBadSourceRows(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	for name, q := range map[string]string{
		"a boolean that is neither 0 nor 1": `UPDATE users SET totp_enabled=2 WHERE id='owner'`,
		"a dangling foreign key":            `INSERT INTO sessions(token_hash,user_id,created_at,expires_at) VALUES('orphan','gone',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := source(t)
			db := testdb.Open(t, config.DatabaseConfig{Driver: "sqlite", DSN: path})
			if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
			target := testdb.Config(t)
			if _, err := store.MigrateToPostgres(context.Background(), path, target.DSN, testdb.Key, false); err == nil {
				t.Fatal("migrated")
			}
			if n := count(t, testdb.Open(t, target), "users"); n != 0 {
				t.Fatalf("kept %d users", n)
			}
		})
	}
}

// A copy PostgreSQL interrupts is run again whole and arrives complete; one it interrupts every
// time ends after CopyAttempts runs. A copy that differs is refused at once. The trigger counts
// its calls on a sequence, which no rollback resets.
func TestMigrateToPostgresRunsAnInterruptedCopyAgain(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	const row, commit = `BEFORE INSERT ON users`, `AFTER INSERT ON users DEFERRABLE INITIALLY DEFERRED`
	for name, c := range map[string]struct {
		body, when string
		calls      int64  // of the trigger; the source has three users
		code, text string // of the error, "" for a complete copy
	}{
		"a row's insert, once":   {`IF nextval('calls')=1 THEN RAISE EXCEPTION 'x' USING ERRCODE='40001'; END IF;`, row, 1 + 3, "", ""},
		"the commit, once":       {`IF nextval('calls')=1 THEN RAISE EXCEPTION 'x' USING ERRCODE='40P01'; END IF;`, commit, 1 + 3, "", ""},
		"every time":             {`PERFORM nextval('calls'); RAISE EXCEPTION 'x' USING ERRCODE='40001';`, row, store.CopyAttempts, "40001", "users row 1"},
		"another database error": {`PERFORM nextval('calls'); RAISE EXCEPTION 'x' USING ERRCODE='53100';`, row, 1, "53100", "users row 1"},
		"a changed row":          {`PERFORM nextval('calls'); NEW.email='changed';`, row, 3, "", "users did not arrive intact"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			path, _ := source(t)
			lite := testdb.Open(t, config.DatabaseConfig{Driver: "sqlite", DSN: path})
			target := testdb.Config(t)
			pg := testdb.Open(t, target)
			if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, true); err != nil {
				t.Fatal("create the schema:", err)
			}
			kind := "TRIGGER"
			if c.when == commit {
				kind = "CONSTRAINT TRIGGER"
			}
			for _, q := range []string{
				`CREATE SEQUENCE calls`,
				`CREATE FUNCTION interrupt() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN ` + c.body + ` RETURN NEW; END$$`,
				`CREATE ` + kind + ` interrupt ` + c.when + ` FOR EACH ROW EXECUTE FUNCTION interrupt()`,
			} {
				if _, err := pg.Exec(q); err != nil {
					t.Fatal(q, err)
				}
			}
			report, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false)
			var calls int64
			if err := pg.QueryRow(`SELECT last_value FROM calls`).Scan(&calls); err != nil || calls != c.calls {
				t.Errorf("%d trigger calls (%v), want %d", calls, err, c.calls)
			}
			if c.text != "" {
				if err == nil || !strings.Contains(err.Error(), c.text) || !strings.Contains(err.Error(), c.code) || strings.Contains(err.Error(), "intact") != (c.code == "") {
					t.Errorf("error %v, want %q with %q", err, c.text, c.code)
				}
				if n := count(t, pg, "users"); n != 0 {
					t.Errorf("a failed copy kept %d users", n)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, table := range store.MigrationTables {
				want := count(t, lite, table)
				if n := count(t, pg, table); n != want || report.Rows[table] != want {
					t.Errorf("%s: %d rows, reported %d, want %d", table, n, report.Rows[table], want)
				}
				if same, err := store.SameRows(ctx, lite, pg, table); err != nil || !same {
					t.Errorf("%s: the copied rows differ (%v)", table, err)
				}
			}
		})
	}
}

// A server that writes to the target while no run holds its locks is refused by the next run,
// which deletes nothing and is the last. Not parallel: the hook is the package's.
func TestMigrateToPostgresKeepsWhatAServerWroteBetweenRuns(t *testing.T) {
	needPostgres(t)
	ctx := context.Background()
	path, _ := source(t)
	for name, c := range map[string]struct{ table, write, find string }{
		"a setting":       {"server_settings", `INSERT INTO server_settings(key,value,updated_at) VALUES('site_theme','dark',now())`, `SELECT value FROM server_settings WHERE key='site_theme'`},
		"an organization": {"drive_orgs", `INSERT INTO drive_orgs(id,status) VALUES('dark','active')`, `SELECT id FROM drive_orgs WHERE id='dark'`},
		"the seeded org":  {"drive_orgs", `UPDATE drive_orgs SET home_region='dark'`, `SELECT home_region FROM drive_orgs`},
		"an account":      {"users", `INSERT INTO users(id,username,created_at,updated_at) VALUES('dark','dark',now(),now())`, `SELECT id FROM users`},
	} {
		for _, at := range []int{1, 2} { // before the first run, and after an interrupted one
			t.Run(fmt.Sprintf("%s before run %d", name, at), func(t *testing.T) {
				target := testdb.Config(t)
				pg := testdb.Open(t, target)
				if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, true); err != nil {
					t.Fatal("create the schema:", err)
				}
				for _, q := range []string{
					`CREATE FUNCTION interrupt() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'x' USING ERRCODE='40001'; END$$`,
					`CREATE TRIGGER interrupt BEFORE INSERT ON groups FOR EACH ROW EXECUTE FUNCTION interrupt()`,
				} {
					if _, err := pg.Exec(q); err != nil {
						t.Fatal(q, err)
					}
				}
				last := 0
				*store.CopyRunHook = func(run int) {
					if last = run; run == at {
						if _, err := pg.Exec(c.write); err != nil {
							t.Error(c.write, err)
						}
					}
				}
				defer func() { *store.CopyRunHook = nil }()
				_, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false)
				if err == nil || !strings.Contains(err.Error(), "("+c.table+"); use an empty database") {
					t.Errorf("error %v, want %s refused", err, c.table)
				}
				if last != at {
					t.Errorf("%d runs, want %d", last, at)
				}
				if got := strs(t, pg, c.find); !slices.Equal(got, []string{"dark"}) {
					t.Errorf("the server's row is gone: %v", got)
				}
				if n := count(t, pg, "groups"); n != 0 {
					t.Errorf("kept %d copied groups", n)
				}
			})
		}
	}
}

type failingQuerier struct{ err error }

func (q failingQuerier) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, q.err
}
func (q failingQuerier) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }

// A copied table that cannot be read back is not reported as damaged, and a serialization
// failure there can be retried.
func TestVerifyCopyTellsAReadErrorFromADifference(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	runs := 0
	err := qmark.RetryN(ctx, 2, func() error {
		runs++
		return store.VerifyCopy(ctx, failingQuerier{&pgconn.PgError{Message: "could not serialize access", Code: "40001"}}, "drive_key")
	})
	if err == nil || strings.Contains(err.Error(), "intact") || !strings.Contains(err.Error(), "drive_key") || runs != 2 {
		t.Errorf("a failed read: %v after %d runs", err, runs)
	}
	db := testdb.Open(t, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "x.db")})
	if _, err := db.Exec(`CREATE TABLE drive_key(id TEXT)`); err != nil {
		t.Fatal(err)
	}
	if err := store.VerifyCopy(ctx, db, "drive_key"); err == nil || !strings.Contains(err.Error(), "did not arrive intact") {
		t.Errorf("a missing row: %v", err)
	}
}

// A target another session holds is reported as in use, and only that is.
func TestMigrateToPostgresRefusesATargetInUse(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	ctx := context.Background()
	path, _ := source(t)
	target := testdb.Config(t)
	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, true); err != nil {
		t.Fatal(err)
	}
	tx, err := testdb.Open(t, target).Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// A reader: a writer would already hold up the store open before the copy.
	if _, err := tx.Exec(`LOCK TABLE users IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // never wait for the lock
	defer cancel()
	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false); err == nil || !strings.Contains(err.Error(), "is in use") {
		t.Fatalf("a target in use: %v", err)
	}
}

// listed fails unless migrationTables names exactly the tables of a database, bar schema bookkeeping.
func listed(t *testing.T, tables []string) {
	t.Helper()
	tables = slices.DeleteFunc(tables, func(s string) bool {
		return slices.Contains(store.SchemaTables, s) || slices.Contains(store.SharedTables, s)
	})
	slices.Sort(tables)
	if want := slices.Sorted(slices.Values(store.MigrationTables)); !slices.Equal(tables, want) {
		t.Errorf("tables %v, migrationTables %v", tables, want)
	}
}

// Every table SQLite has is in migrationTables, and source has a row of it. It needs no PostgreSQL,
// so a new table that is missing shows in every run of the tests.
func TestMigrationTablesAreComplete(t *testing.T) {
	t.Parallel()
	path, _ := source(t)
	listed(t, strs(t, testdb.Open(t, config.DatabaseConfig{Driver: "sqlite", DSN: path}), `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`))
}

// PostgreSQL has the same tables, and each is listed after those its foreign keys point to.
func TestMigrationTablesAreCompleteAndInOrder(t *testing.T) {
	t.Parallel()
	needPostgres(t)
	pg := testdb.Config(t)
	st, err := store.Open(context.Background(), pg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db := testdb.Open(t, pg)
	listed(t, strs(t, db, `SELECT tablename FROM pg_tables WHERE schemaname=current_schema()`))
	for _, fk := range strs(t, db, `SELECT conrelid::regclass::text||' '||confrelid::regclass::text FROM pg_constraint WHERE contype='f' AND connamespace=current_schema()::regnamespace`) {
		child, parent, _ := strings.Cut(fk, " ")
		if slices.Index(store.MigrationTables, parent) > slices.Index(store.MigrationTables, child) {
			t.Errorf("%s is copied before %s, which its foreign key needs", child, parent)
		}
	}
	// A fresh open writes only the rows the copy replaces.
	for _, table := range store.MigrationTables {
		if count(t, db, table) > 0 && !slices.Contains(store.OpenedTables, table) {
			t.Errorf("opening an empty database writes %s, which migrate-postgres would refuse", table)
		}
	}
}

// A second server, or migrate-postgres, cannot take a SQLite database a server holds.
func TestLockSQLiteExcludesASecondHolder(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ky_server.db")
	first, err := store.LockSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockSQLite(path); err == nil {
		t.Fatal("two holders")
	}
	first.Close()
	again, err := store.LockSQLite(path)
	if err != nil {
		t.Fatal("not released on close:", err)
	}
	again.Close()
}
