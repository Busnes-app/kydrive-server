package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

const (
	fenceOrg   = "11111111-1111-4111-8111-111111111111"
	fenceStaff = "99999999-9999-4999-8999-999999999999"
)

var fenceDatabase = migrated.New(drive.Tenancy{Mode: drive.TenancyMulti, StaffOrg: fenceStaff, Cells: []string{"eu-1"}})

// restored is a hosted database as a restore leaves it: a person signed in with a phone and a
// service token, two encrypted folders, of which the witness has seen more of "ahead".
type restored struct {
	t       *testing.T
	cfg     *config.Config
	db      *sql.DB
	witness *httptest.Server
}

func newRestored(t *testing.T) *restored {
	t.Helper()
	ctx := t.Context()
	cfg := &config.Config{Database: ownDatabase(t)}
	cfg.Security.EncryptionKey = testdb.Key
	cfg.Database.DataDir = t.TempDir()
	st, err := store.Open(ctx, cfg.Database, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Drive().ConfigureCells(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	r := &restored{t: t, cfg: cfg, db: testdb.Open(t, cfg.Database)}
	publisher, key := newHybrid(t), newHybrid(t)
	marker := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	witness, err := vault.InitializeWitness(ctx, filepath.Join(marker, "witness.db"), filepath.Join(marker, "marker"), key, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { witness.Close() })
	r.witness = httptest.NewServer(witness.Handler())
	t.Cleanup(r.witness.Close)
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: key.Public(), WitnessURL: r.witness.URL}

	r.exec(`INSERT INTO drive_orgs(id,status,revision,enabled,home_region,report_seq,report_stale) VALUES(?,'active',4,1,'eu-1',7,9)`, fenceOrg)
	r.exec(`INSERT INTO users(id,username,email,display_name,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES('ann','ann','ann@local.test','Ann','user','active','kysignon','sub-ann',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, fenceOrg)
	r.exec(`INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('s','ann','','',?,?)`, time.Now().UTC(), time.Now().Add(time.Hour).UTC())
	r.exec(`INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used) VALUES('d','ann',?,'Phone','android','h',?,?)`, fenceOrg, time.Now().UTC().Format(time.RFC3339Nano), time.Now().Unix())
	r.exec(`INSERT INTO server_settings(key,value,updated_at) VALUES('orgs_since','4',CURRENT_TIMESTAMP),(?,'3',CURRENT_TIMESTAMP),(?,?,CURRENT_TIMESTAMP)`,
		store.ErasedSince, drive.OrgsFreshUntil, fmt.Sprint(time.Now().Add(time.Hour).Unix()))
	for _, name := range []string{"agree", "ahead"} {
		first := vault.Link{Sequence: 1, Record: vault.Digest([]byte(name))}
		log := first.Hash()
		links := []vault.Link{first}
		if name == "ahead" {
			links = append(links, vault.Link{Sequence: 2, Previous: first.Hash(), Record: vault.Digest([]byte("removed"))})
		}
		var receipts []vault.Receipt
		for _, l := range links {
			receipt, err := vault.SignReceipt(publisher, log, l)
			if err != nil {
				t.Fatal(err)
			}
			receipts = append(receipts, receipt)
		}
		if _, err := witness.Advance(ctx, log, receipts); err != nil {
			t.Fatal(err)
		}
		r.exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,?)`, fenceOrg, name, log, log)
		r.exec(`INSERT INTO drive_vault_records(org_id,vault_id,sequence,body) VALUES(?,?,1,'{}')`, fenceOrg, name)
	}
	return r
}

// ownDatabase is fenceDatabase, on PostgreSQL in a database of its own: the fence counts everyone
// connected to the database, and the tests share theirs.
func ownDatabase(t *testing.T) config.DatabaseConfig {
	t.Helper()
	if !testdb.Postgres() {
		return fenceDatabase(t)
	}
	server, err := url.Parse(os.Getenv("KY_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	name := "fence_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	admin := func(q string) {
		db, err := sql.Open("pgx", server.String())
		if err == nil {
			_, err = db.ExecContext(context.Background(), q)
			db.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	admin(`CREATE DATABASE ` + name)
	t.Cleanup(func() { admin(`DROP DATABASE ` + name + ` WITH (FORCE)`) })
	own := *server
	own.Path = "/" + name
	return config.DatabaseConfig{Driver: "postgres", DSN: own.String(), Tenancy: drive.TenancyMulti, StaffOrg: fenceStaff, Cells: []string{"eu-1"}, MaxOpenConns: 10}
}

func newHybrid(t *testing.T) *hybridsig.PrivateKey {
	t.Helper()
	k, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (r *restored) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.db.ExecContext(r.t.Context(), q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
}

func (r *restored) count(q string, args ...any) (n int64) {
	r.t.Helper()
	if err := r.db.QueryRowContext(r.t.Context(), q, args...).Scan(&n); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// run is the command with the test's own connections gone, as they are other sessions.
func (r *restored) run(in fenceRequest) (string, error) {
	r.t.Helper()
	r.t.Setenv("PGAPPNAME", "") // fenceOn sets it; the test's end restores it
	if err := r.db.Close(); err != nil {
		r.t.Fatal(err)
	}
	var out strings.Builder
	err := fenceOn(r.t.Context(), r.cfg, in, &out)
	os.Unsetenv("PGAPPNAME")
	r.db = testdb.Open(r.t, r.cfg.Database)
	return out.String(), err
}

func (r *restored) untouched(when string) {
	r.t.Helper()
	if n := r.count(`SELECT (SELECT COUNT(*) FROM sessions)+(SELECT COUNT(*) FROM drive_devices)`); n != 2 {
		r.t.Fatalf("%s: %d sessions and devices left of 2", when, n)
	}
	if n := r.count(`SELECT COUNT(*) FROM drive_vaults WHERE restored=0 AND feed_restored=0`); n != 2 {
		r.t.Fatalf("%s: %d folders open of 2", when, n)
	}
	if n := r.count(`SELECT COUNT(*) FROM server_settings WHERE key IN ('orgs_since',?)`, drive.RestoredFenceSetting); n != 1 {
		r.t.Fatalf("%s: settings changed", when)
	}
}

func confirmed(restore string) fenceRequest {
	return fenceRequest{confirm: "eu-1", fence: drive.RestoredFence{Restore: restore, Reason: "rehearsal"}}
}

// Without -confirm the command says what it would do, and changes nothing.
func TestFenceReportChangesNothing(t *testing.T) {
	r := newRestored(t)
	out, err := r.run(fenceRequest{})
	if !errors.Is(err, errNotFenced) {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"Cells: eu-1\n", "Customers: 1\n", "1 sessions, 1 computers and phones", "Would close: 2 encrypted folders",
		"agrees with 1 folders, is ahead of 1 and gave no usable answer for 0", "ahead\t" + fenceOrg + "/ahead\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing in\n%s", want, out)
		}
	}
	r.untouched("report")
	r.witness.Close()
	if out, _ = r.run(fenceRequest{}); !strings.Contains(out, "agrees with 0 folders, is ahead of 0 and gave no usable answer for 2") {
		t.Errorf("without a witness:\n%s", out)
	}
}

// Confirmed, it does everything in one go, once for each restore.
func TestFenceRestoredDatabase(t *testing.T) {
	r := newRestored(t)
	before := time.Now().UnixMilli()
	out, err := r.run(confirmed("20261223-010203F"))
	if err != nil || !strings.Contains(out, "\nDone.") {
		t.Fatalf("%v\n%s", err, out)
	}
	for what, q := range map[string]string{
		"sessions": `SELECT COUNT(*) FROM sessions`, "devices": `SELECT COUNT(*) FROM drive_devices`,
		"open folders": `SELECT COUNT(*) FROM drive_vaults WHERE restored=0 OR feed_restored=0`,
		"list cursors": `SELECT COUNT(*) FROM server_settings WHERE key IN ('orgs_since','erased_since','orgs_fresh_until')`,
		"old reports":  `SELECT COUNT(*) FROM drive_orgs WHERE seeded=0 AND (report_stale<>0 OR report_due=0)`,
	} {
		if n := r.count(q); n != 0 {
			t.Errorf("%d %s left", n, what)
		}
	}
	if n := r.count(`SELECT report_seq FROM drive_orgs WHERE id=?`, fenceOrg); n < before {
		t.Errorf("reports go on from %d, want %d or more", n, before)
	}
	if n := r.count(`SELECT COUNT(*) FROM server_settings WHERE key=?`, drive.RestoreReplaySetting); n != 1 {
		t.Error("customers are served before the lists were read from the start")
	}
	if n := r.count(`SELECT COUNT(*) FROM drive_events WHERE action='platform.restore_fenced' AND resource LIKE '%20261223-010203F%rehearsal%ahead of 1 encrypted folders%ended=%1 sessions%'`); n != 1 {
		t.Error("not in the platform log")
	}
	// Again for the same restore: a retry. Whoever signed in since stays signed in.
	r.exec(`INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('new','ann','','',?,?)`, time.Now().UTC(), time.Now().Add(time.Hour).UTC())
	if out, err = r.run(confirmed("20261223-010203F")); err != nil || !strings.Contains(out, "Already done for 20261223-010203F") || r.count(`SELECT COUNT(*) FROM sessions`) != 1 {
		t.Fatalf("again: %v\n%s", err, out)
	}
	// Also when two run at the same moment, where only the transaction can tell.
	st, err := store.Open(t.Context(), r.cfg.Database, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	done, err := st.FenceRestored(t.Context(), drive.RestoredFence{Restore: "20261223-010203F"}, "", "")
	if st.Close(); err != nil && !errors.Is(err, store.ErrFenceSessions) || done {
		t.Fatalf("at the same moment: %v %v", done, err)
	}
	if out, err = r.run(confirmed("20261224-010203F")); err != nil || !strings.Contains(out, "\nDone.") || r.count(`SELECT COUNT(*) FROM sessions`) != 0 {
		t.Fatalf("another restore: %v\n%s", err, out)
	}
}

// Each doubt stops it before it changes anything.
func TestFenceRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*restored, *fenceRequest)
		want   string
	}{
		"another cell": {func(_ *restored, in *fenceRequest) { in.confirm = "eu-2" }, "this configuration serves eu-1"},
		"another cell's database": {func(r *restored, _ *fenceRequest) {
			r.exec(`UPDATE drive_cells SET cell='eu-2'`)
		}, "the database served eu-2"},
		"a newer schema": {func(r *restored, _ *fenceRequest) { r.exec(`INSERT INTO drive_schema(version) VALUES(9999)`) }, "has schema 9999"},
		"no evidence": {func(r *restored, _ *fenceRequest) {
			r.exec(`UPDATE drive_vaults SET sequence=3 WHERE id='ahead'`)
			r.exec(`UPDATE drive_vault_records SET sequence=3 WHERE vault_id='ahead'`)
		}, "nothing shows that this database was restored"},
		"another cell's files": {func(r *restored, _ *fenceRequest) {
			r.exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,digest,size,blob,manifest) VALUES(?,'agree','f',1,'x',1,?,'{}')`, fenceOrg, uuid.NewString())
		}, "none of 1 files"},
		"a failure in the middle": {func(r *restored, _ *fenceRequest) {
			if testdb.Postgres() {
				r.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''refused''; END'`)
				r.exec(`CREATE TRIGGER refuse BEFORE INSERT ON drive_events FOR EACH ROW WHEN (NEW.action='platform.restore_fenced') EXECUTE FUNCTION refuse()`)
				return
			}
			r.exec(`CREATE TRIGGER refuse BEFORE INSERT ON drive_events WHEN NEW.action='platform.restore_fenced' BEGIN SELECT RAISE(ABORT,'refused'); END`)
		}, "refused"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestored(t)
			in := confirmed("one")
			c.change(r, &in)
			out, err := r.run(in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q\n%s", err, c.want, out)
			}
			r.untouched(name)
		})
	}
	t.Run("without evidence, on purpose", func(t *testing.T) {
		r := newRestored(t)
		r.exec(`DELETE FROM drive_vault_records WHERE vault_id='ahead'`)
		r.exec(`DELETE FROM drive_vaults WHERE id='ahead'`)
		in := confirmed("one")
		in.force = true
		if out, err := r.run(in); err != nil || r.count(`SELECT COUNT(*) FROM drive_events WHERE resource LIKE '%went on without%'`) != 1 {
			t.Fatalf("%v\n%s", err, out)
		}
	})
	t.Run("a server is still connected", func(t *testing.T) {
		if !testdb.Postgres() {
			t.Skip("PostgreSQL's sessions")
		}
		r := newRestored(t)
		server := testdb.Open(t, r.cfg.Database)
		if err := server.PingContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := r.run(confirmed("one")); !errors.Is(err, store.ErrFenceSessions) {
			t.Fatalf("%v, want %v", err, store.ErrFenceSessions)
		}
		r.untouched("a server is connected")
	})
}

func TestFenceArguments(t *testing.T) {
	for _, args := range [][]string{{"now"}, {"-reason", "x"}, {"-confirm", "eu-1"}, {"-confirm", "eu-1", "-reason", "x"}, {"-confirm", "eu-1", "-restore-id", " ", "-reason", "x"}, {"-without-evidence"}} {
		var out strings.Builder
		if err := fenceRestored(context.Background(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "-restore-id and -reason") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// storage-seq -all lets every customer report again after a restore, whatever KyIdentity holds.
func TestStorageSeqAll(t *testing.T) {
	r := newRestored(t)
	st, err := store.Open(t.Context(), r.cfg.Database, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	far := time.Now().Add(time.Hour).UnixMilli()
	r.exec(`INSERT INTO drive_orgs(id,status,revision,enabled,home_region,report_seq,report_stale,grant_ceiling,grant_expires) VALUES('22222222-2222-4222-8222-222222222222','active',4,1,'eu-1',?,0,5,99999999999)`, far)
	r.exec(`INSERT INTO drive_orgs(id,status,revision,enabled,home_region,report_seq,report_stale) VALUES('33333333-3333-4333-8333-333333333333','deleted',4,1,'eu-1',7,0)`)
	before := time.Now().UnixMilli()
	var out strings.Builder
	if err := storageSeqOn(t.Context(), st, "", 0, true, &out); err != nil || !strings.HasPrefix(out.String(), "2 orgs ") {
		t.Fatalf("%v %s", err, out.String())
	}
	for org, want := range map[string]func(int64) bool{
		fenceOrg:                               func(n int64) bool { return n >= before && n < far },
		"22222222-2222-4222-8222-222222222222": func(n int64) bool { return n == far },
		"33333333-3333-4333-8333-333333333333": func(n int64) bool { return n == 7 },
	} {
		if n := r.count(`SELECT report_seq FROM drive_orgs WHERE id=?`, org); !want(n) {
			t.Errorf("%s reports from %d", org, n)
		}
	}
	if n := r.count(`SELECT COUNT(*) FROM drive_orgs WHERE seeded=0 AND status='active' AND (report_stale<>0 OR grant_ceiling IS NOT NULL OR report_due=0)`); n != 0 {
		t.Errorf("%d orgs keep an old answer", n)
	}
}
