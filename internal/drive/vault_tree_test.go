package drive_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// TestVaultFeedBackfill: schema 38 gives a vault's existing versions a feed a client can
// verify. Each file's revisions keep their order, a version S1 purged appears as its purge
// statement in its revision's place, membership heads never go back, and a file S1 purged
// whole is left out.
func TestVaultFeedBackfill(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	v, x, y, z := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	manifest := func(head int) string { return fmt.Sprintf(`{"head":{"sequence":%d}}`, head) }
	version := func(file string, revision, head int) {
		t.Helper()
		if _, err := o.db.Exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,?,?,?,'d',1,?)`,
			v, file, revision, uuid.NewString(), manifest(head)); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES('org-a',?,?,3,'h',?)`, []any{v, uuid.NewString(), o.teamA.ID}},
		{`INSERT INTO drive_vault_version_purges(org_id,vault_id,file_id,revision,statement) VALUES('org-a',?,?,2,'{"purge":"x2"}'),('org-a',?,?,1,'{"purge":"z1"}')`, []any{v, x, v, z}},
		{`INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES('org-a',?,?,'purged',0,'{}')`, []any{v, z}},
	} {
		if _, err := o.db.Exec(q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	version(x, 3, 3)
	version(x, 1, 2)
	version(y, 1, 1)
	if err := drive.BackfillVaultFeed(o.ctx, o.d); err != nil {
		t.Fatal(err)
	}
	rows, err := o.db.Query(`SELECT seq,kind,body FROM drive_vault_feed WHERE vault_id=? ORDER BY seq`, v)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int
		var kind, body string
		if err := rows.Scan(&seq, &kind, &body); err != nil {
			t.Fatal(err)
		}
		var m struct {
			Head  struct{ Sequence int } `json:"head"`
			Purge string                 `json:"purge"`
		}
		if err := json.Unmarshal([]byte(body), &m); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d %s %d%s", seq, kind, m.Head.Sequence, m.Purge))
	}
	want := []string{"1 version 1", "2 version 2", "3 op 0x2", "4 version 3"}
	var feed int
	if err := o.db.QueryRow(`SELECT feed_sequence FROM drive_vaults WHERE id=?`, v).Scan(&feed); err != nil || !slices.Equal(got, want) || feed != 4 {
		t.Fatalf("feed %q (cursor %d), want %q", got, feed, want)
	}
}

// TestVaultFeedLinkFill: schema 52 gives every existing feed row the link a client computes
// for it in the witnessed feed log (vault.FeedLink), per vault from epoch 0's anchor, S1
// purges included; an empty feed keeps its anchor as the head.
func TestVaultFeedLinkFill(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	v, empty, log, emptyLog := uuid.NewString(), uuid.NewString(), vault.Digest([]byte("log")), vault.Digest([]byte("empty"))
	bodies := []struct{ kind, body string }{
		{"op", `{"action":"create","kind":"file","sequence":1,"nonce":"n1"}`},
		{"version", `{"number":1,"digest":"d"}`},
		{"op", `{"action":"purge","revision":1,"nonce":"n2"}`},
	}
	// More rows than one fill batch holds, so the head carries across batches.
	for i := range 1200 {
		bodies = append(bodies, struct{ kind, body string }{"version", fmt.Sprintf(`{"number":%d,"digest":"d"}`, i+2)})
	}
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace,feed_sequence) VALUES('org-a',?,?,1,'h',?,1203)`, []any{v, log, o.teamA.ID}},
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES('org-a',?,?,1,'h',?)`, []any{empty, emptyLog, o.teamA.ID}},
	} {
		if _, err := o.db.Exec(q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, b := range bodies {
		if _, err := o.db.Exec(`INSERT INTO drive_vault_feed(org_id,vault_id,seq,kind,body) VALUES('org-a',?,?,?,?)`, v, i+1, b.kind, b.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := drive.FillVaultFeedLinks(o.ctx, o.d); err != nil {
		t.Fatal(err)
	}
	head := vault.FeedGenesis(log, 0)
	for i, b := range bodies {
		var e vault.FeedEntry
		if b.kind == "op" {
			e.Op = new(vault.Deletion)
			_ = json.Unmarshal([]byte(b.body), e.Op)
		} else {
			e.Revision = new(vault.Revision)
			_ = json.Unmarshal([]byte(b.body), e.Revision)
		}
		want, _ := vault.FeedLink(log, 0, head, e)
		var epoch, sequence int64
		var previous string
		if err := o.db.QueryRow(`SELECT epoch,link_sequence,link_previous FROM drive_vault_feed WHERE vault_id=? AND seq=?`, v, i+1).Scan(&epoch, &sequence, &previous); err != nil {
			t.Fatal(err)
		}
		if epoch != 0 || sequence != want.Sequence || previous != want.Previous {
			t.Fatalf("row %d: epoch %d link %d %s, want %+v", i+1, epoch, sequence, previous, want)
		}
		head.Sequence, head.Hash = want.Sequence, want.Hash()
	}
	if head.Sequence != int64(len(bodies))+1 {
		t.Fatalf("head %+v", head)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_vault_feed WHERE vault_id=?`, empty); n != 0 {
		t.Fatalf("empty vault got %d rows", n)
	}
}

// TestVaultFeedLinksOnSchema52Upgrade: a database at schema 51 with populated feeds reaches the
// links a client computes through the production migration, across more than one fill batch.
func TestVaultFeedLinksOnSchema52Upgrade(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "upgrades from drive schema 51 to 52")
	ctx := context.Background()
	db := testdb.Open(t, testdb.Config(t))
	if err := migrations.Run(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	d, err := drive.OpenAt(ctx, db, testdb.Key, 51)
	if err != nil {
		t.Fatal(err)
	}
	v, log := uuid.NewString(), vault.Digest([]byte("upgrade log"))
	if _, err := db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,feed_sequence) VALUES(?,?,?,1,'h',?)`, drive.DefaultOrg, v, log, 701); err != nil {
		t.Fatal(err)
	}
	var entries []vault.FeedEntry
	for i := range 701 {
		kind, body := "version", fmt.Sprintf(`{"number":%d,"digest":"d"}`, i+1)
		if i%7 == 0 {
			kind, body = "op", fmt.Sprintf(`{"action":"trash","kind":"file","sequence":%d,"nonce":"n%d"}`, i+1, i)
		}
		if _, err := db.Exec(`INSERT INTO drive_vault_feed(org_id,vault_id,seq,kind,body) VALUES(?,?,?,?,?)`, drive.DefaultOrg, v, i+1, kind, body); err != nil {
			t.Fatal(err)
		}
		var e vault.FeedEntry
		if kind == "op" {
			e.Op = new(vault.Deletion)
			_ = json.Unmarshal([]byte(body), e.Op)
		} else {
			e.Revision = new(vault.Revision)
			_ = json.Unmarshal([]byte(body), e.Revision)
		}
		entries = append(entries, e)
	}
	if err := drive.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	head := vault.FeedGenesis(log, 0)
	for i, e := range entries {
		want, _ := vault.FeedLink(log, 0, head, e)
		var sequence int64
		var previous string
		if err := db.QueryRow(`SELECT link_sequence,link_previous FROM drive_vault_feed WHERE vault_id=? AND seq=?`, v, i+1).Scan(&sequence, &previous); err != nil {
			t.Fatal(err)
		}
		if sequence != want.Sequence || previous != want.Previous {
			t.Fatalf("row %d: link %d %s, want %+v", i+1, sequence, previous, want)
		}
		head.Sequence, head.Hash = want.Sequence, want.Hash()
	}
}

// TestVaultNoticesSchemaUpgrade: a database one schema version before the notices (schema 55)
// gains the notice and restart report tables, both removed with their vault.
func TestVaultNoticesSchemaUpgrade(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "upgrades to the restore notice schema")
	ctx := context.Background()
	db := testdb.Open(t, testdb.Config(t))
	if err := migrations.Run(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	d, err := drive.OpenAt(ctx, db, testdb.Key, 54)
	if err != nil {
		t.Fatal(err)
	}
	v := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'h')`, drive.DefaultOrg, v, vault.Digest([]byte("log"))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`SELECT 1 FROM drive_vault_notices`); err == nil {
		t.Fatal("notice table before its schema version")
	}
	if err := drive.Migrate(ctx, d); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO drive_vault_notices(org_id,vault_id,restore_id,digest,epoch,body,loaded_ms,expires_ms) VALUES(?,?,'r','d',1,'{}',1,2)`,
		`INSERT INTO drive_vault_restart_reports(org_id,vault_id,epoch,link,notice,time_ms) VALUES(?,?,1,'l','n',1)`,
	} {
		if _, err := db.Exec(q, drive.DefaultOrg, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM drive_vaults WHERE id=?`, v); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM drive_vault_notices)+(SELECT COUNT(*) FROM drive_vault_restart_reports)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows outlived their vault: %v", n, err)
	}
}

// TestPostgresVaultNoticesSchemaUpgrade: a PostgreSQL drive recorded one version before the
// restore notices creates their tables and index on its next open, and opens again cleanly.
func TestPostgresVaultNoticesSchemaUpgrade(t *testing.T) {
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
		`DELETE FROM drive_schema WHERE version >= 55`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for range 2 {
		up, err := store.Open(ctx, cfg, testdb.Key)
		if err != nil {
			t.Fatalf("reopen one version back: %v", err)
		}
		if err := up.Close(); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_notices`).Scan(&n); err != nil {
		t.Fatalf("notice table after the upgrade: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_indexes WHERE schemaname=current_schema() AND indexname='drive_vault_feed_restarts'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("restart index after the upgrade: %d %v", n, err)
	}
}
