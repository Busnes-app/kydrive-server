package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	key     *hybridsig.PrivateKey // the witness's
	seen    *vault.Witness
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
	publisher, key := newHybrid(t), newHybrid(t)
	r := &restored{t: t, cfg: cfg, db: testdb.Open(t, cfg.Database), key: key}
	marker := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	witness, err := vault.InitializeWitness(ctx, filepath.Join(marker, "witness.db"), filepath.Join(marker, "marker"), key, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { witness.Close() })
	r.seen = witness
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

// fenceHash is how the database names a device token.
func fenceHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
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

// files leaves only the folder "agree", whose members agree, and gives the witness links more of its
// files in epoch.
func (r *restored) files(epoch int64, links ...vault.Link) {
	r.t.Helper()
	r.exec(`DELETE FROM drive_vault_records WHERE vault_id='ahead'`)
	r.exec(`DELETE FROM drive_vaults WHERE id='ahead'`)
	log := (vault.Link{Sequence: 1, Record: vault.Digest([]byte("agree"))}).Hash()
	var receipts []vault.Receipt
	for _, l := range append([]vault.Link{vault.FeedAnchor(log, epoch)}, links...) {
		receipt, err := vault.SignReceipt(r.cfg.Vault.Publisher, vault.FeedLog(log, epoch), l)
		if err != nil {
			r.t.Fatal(err)
		}
		receipts = append(receipts, receipt)
	}
	if _, err := r.seen.Advance(r.t.Context(), vault.FeedLog(log, epoch), receipts); err != nil {
		r.t.Fatal(err)
	}
}

// second is the first change to the files of "agree" in epoch 0.
func second() vault.Link {
	log := (vault.Link{Sequence: 1, Record: vault.Digest([]byte("agree"))}).Hash()
	return vault.Link{Sequence: 2, Previous: vault.FeedLog(log, 0), Record: vault.Digest([]byte("a file"))}
}

// witnessClock makes every answer of the witness one it signed at its own time, off from ours.
func (r *restored) witnessClock(off time.Duration) {
	real := r.witness.Config.Handler
	r.witness.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		rec := httptest.NewRecorder()
		real.ServeHTTP(rec, q)
		var cp vault.Checkpoint
		if rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &cp) == nil {
			cp, _ = vault.SignCheckpoint(r.key, cp.Head, time.Now().Add(off), cp.RestoredMS)
			json.NewEncoder(w).Encode(cp)
			return
		}
		w.WriteHeader(rec.Code)
	})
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
		"agrees with 1 folders, is ahead of 1, has another history of 0 and gave no usable answer for 0", "ahead\t" + fenceOrg + "/ahead\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing in\n%s", want, out)
		}
	}
	r.untouched("report")
	r.witness.Close()
	if out, _ = r.run(fenceRequest{}); !strings.Contains(out, "agrees with 0 folders, is ahead of 0, has another history of 0 and gave no usable answer for 2") {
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
		"sessions": `SELECT COUNT(*) FROM sessions`, "devices": `SELECT COUNT(*) FROM drive_devices WHERE revoked_at=0 OR platform='vault-browser'`,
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
	// Again for the same restore: a retry.
	if out, err = r.run(confirmed("20261223-010203F")); err != nil || !strings.Contains(out, "Already done for 20261223-010203F") {
		t.Fatalf("again: %v\n%s", err, out)
	}
	fenceAgain := func() (bool, error) { // what a second run at the same moment meets in its transaction
		st, err := store.Open(t.Context(), r.cfg.Database, testdb.Key)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		r.db.Close()
		done, err := st.FenceRestored(t.Context(), drive.RestoredFence{Restore: "20261223-010203F"}, "", "")
		r.db = testdb.Open(t, r.cfg.Database)
		return done, err
	}
	if done, err := fenceAgain(); err != nil && !errors.Is(err, store.ErrFenceSessions) || done {
		t.Fatalf("at the same moment: %v %v", done, err)
	}
	// Used since, it may be a backup of that use that was restored: the old label is no answer.
	now := time.Now().UTC()
	for name, q := range map[string][3]any{
		"a sign-in":       {`INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('new','ann','','',?,?)`, now, now.Add(time.Hour)},
		"a linked device": {`INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used) VALUES('new','ann',?,'Phone','ios','new',?,1)`, fenceOrg, now.Format(time.RFC3339Nano)},
		"activity":        {`INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES('new','ann','file.created','f',?,?)`, now.Add(time.Second).Format(time.RFC3339Nano), fenceOrg},
		"a server ran":    {`DELETE FROM server_settings WHERE key=? AND ?<>''`, drive.RestoreReplaySetting, "x"},
	} {
		r.exec(q[0].(string), q[1:]...)
		if out, err = r.run(confirmed("20261223-010203F")); !errors.Is(err, drive.ErrFenceUsed) || !strings.Contains(err.Error(), "-restore-id of its own") || !strings.Contains(out, "Since then: ") {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		if done, err := fenceAgain(); err == nil || done {
			t.Fatalf("%s, at the same moment: %v %v", name, done, err)
		}
		if name == "a sign-in" && r.count(`SELECT COUNT(*) FROM sessions`) != 1 {
			t.Fatal("the refusal ended a session")
		}
		r.exec(`DELETE FROM sessions`)
		r.exec(`DELETE FROM drive_devices WHERE id='new'`)
		r.exec(`DELETE FROM drive_events WHERE id='new'`)
		r.exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,'1',CURRENT_TIMESTAMP) ON CONFLICT(key) DO NOTHING`, drive.RestoreReplaySetting)
	}
	r.exec(`INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('new','ann','','',?,?)`, now, now.Add(time.Hour))
	if out, err = r.run(confirmed("20261224-010203F")); err != nil || !strings.Contains(out, "\nDone.") || r.count(`SELECT COUNT(*) FROM sessions`) != 0 {
		t.Fatalf("another restore: %v\n%s", err, out)
	}
}

// What offline devices are told after a fence. A link that was live is unknown, and one that was to
// wipe is neither told to nor forgotten, until KyIdentity has sent the account's state again.
func TestFenceKeepsWhatDevicesMustHear(t *testing.T) {
	r := newRestored(t)
	ago := func(days int) int64 { return time.Now().AddDate(0, 0, -days).Unix() }
	for _, user := range []string{"still-off", "back", "off-later", "deleted-later"} {
		status := map[bool]string{true: "active", false: "inactive"}[strings.HasSuffix(user, "later")]
		r.exec(`INSERT INTO users(id,username,email,display_name,role,status,sso_provider,sso_subject,directory_rev,created_at,updated_at,org_id) VALUES(?,?,?,'','user',?,'kysignon',?,5,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`,
			user, user, user+"@local.test", status, "sub-"+user, fenceOrg)
	}
	token := func(user, platform string, revoked, wipe int64) string {
		name := fmt.Sprintf("%s-%s-%d-%d", user, platform, revoked, wipe)
		r.exec(`INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used,revoked_at,wipe) VALUES(?,?,?,'x',?,?,?,?,?,?)`,
			name, user, fenceOrg, platform, fenceHash("kyd_"+name), time.Now().UTC().Format(time.RFC3339Nano), time.Now().Unix(), revoked, wipe)
		return "kyd_" + name
	}
	stillOff, stillOffPC := token("still-off", "ios", ago(200), 3), token("still-off", "windows", ago(2), 3)
	back, backPC := token("back", "android", ago(200), 3), token("back", "linux", ago(2), 3)
	offLater, offLaterPC, deletedLater := token("off-later", "ios", 0, 0), token("off-later", "macos", 0, 0), token("deleted-later", "ios", 0, 0)
	lost, asked, lifted := token("back", "ios", ago(3), 1), token("ann", "ios", ago(3), 2), token("ann", "linux", ago(3), 3)
	askedOff, askedBack := token("still-off", "linux", ago(40), 4), token("back", "macos", ago(40), 4)
	r.exec(`INSERT INTO drive_ended_devices(hash,ended,wipe) VALUES(?,?,1)`, fenceHash("kyd_gone"), ago(300))
	if out, err := r.run(confirmed("one")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	st, err := store.Open(t.Context(), r.cfg.Database, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	const held, unknown = "try again", "unknown"
	want := func(when, token string, want any) {
		t.Helper()
		_, err := st.Drive().DeviceUser(t.Context(), token, func(string, *drive.DeviceKey) error { return nil })
		var told drive.ErrDeviceRevoked
		var got any
		switch {
		case errors.As(err, &told):
			got = told
		case errors.Is(err, drive.ErrHeld):
			got = held
		case errors.Is(err, drive.ErrDenied):
			got = unknown
		}
		if got != want {
			t.Errorf("%s, %s: %v (%v), want %v", when, token, got, err, want)
		}
	}
	wipe, only := drive.ErrDeviceRevoked{Wipe: true}, drive.ErrDeviceRevoked{}
	disabledBefore := func(when string, off, on, onAsked any) {
		t.Helper()
		want(when+": a wipe not confirmed when it was disabled", askedOff, off)
		want(when+": a wipe not confirmed when it was disabled", askedBack, onAsked)
		for _, d := range []string{stillOff, stillOffPC} {
			want(when, d, off)
		}
		want(when, backPC, on)
		want(when, back, on)
		want(when+": a wipe somebody confirmed", lost, wipe)
		want(when+": one not confirmed yet", asked, drive.ErrDeviceRevoked{WipePending: true})
		want(when+": deleted before the backup", "kyd_gone", wipe)
	}
	disabledBefore("fenced", held, held, held)
	want("fenced: active again before the backup", lifted, held)
	for _, d := range []string{offLater, offLaterPC, deletedLater} {
		want("fenced", d, unknown)
	}
	// The organizations and the deleted accounts are read again. That says nothing about a disabled one.
	r.exec(`DELETE FROM server_settings WHERE key=? OR key LIKE 'groups_unread:%'`, drive.RestoreReplaySetting)
	r.exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, drive.OrgsFreshUntil, fmt.Sprint(time.Now().Add(time.Hour).Unix()))
	disabledBefore("lists read", held, held, held)
	update := func(user string, rev int64, active, paused bool) {
		t.Helper()
		if _, err := st.Users().ApplyDirectoryUser(t.Context(), &store.DirectoryUser{ID: user, Provider: "kysignon", Subject: "sub-" + user, Username: user, Email: user + "@local.test", Active: active, Paused: paused, Revision: rev}); err != nil {
			t.Fatal(err)
		}
	}
	// The app is off for the org: that says nothing about the person.
	update("still-off", 5, false, true)
	update("back", 6, false, true)
	disabledBefore("app off", held, held, held)
	// KyIdentity sends every account again: the disabled one at the revision it had.
	update("still-off", 5, false, false)
	update("back", 7, true, false)
	update("off-later", 6, false, false)
	disabledBefore("sent again", wipe, only, drive.ErrDeviceRevoked{WipePending: true})
	want("disabled after the backup", offLater, wipe)
	want("disabled after the backup", offLaterPC, wipe)
	// The list of deleted accounts is read from the start.
	if err := st.Users().EraseDirectoryUser(t.Context(), "sub-deleted-later", fenceOrg, 6); err != nil {
		t.Fatal(err)
	}
	want("deleted after the backup", deletedLater, wipe)
	// Disabled once more: as without a restore, what an earlier disabling said counts again.
	update("back", 8, false, false)
	want("disabled again", back, wipe)
	want("disabled again", backPC, wipe)
	if err := st.Drive().PruneDevices(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	want("after the hourly clean-up", stillOff, wipe)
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
		// The witness signed another second change than the database has, and knows nothing of a third folder.
		"a conflicting history is no proof": {func(r *restored, _ *fenceRequest) {
			r.exec(`UPDATE drive_vaults SET sequence=2,hash=log_id WHERE id='ahead'`)
			r.exec(`UPDATE drive_vault_records SET sequence=2 WHERE vault_id='ahead'`)
			r.exec(`UPDATE drive_vaults SET log_id=? WHERE id='agree'`, strings.Repeat("0", 64))
		}, "another history of 1 encrypted folders"},
		"another cell's files": {func(r *restored, _ *fenceRequest) {
			r.exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,digest,size,blob,manifest) VALUES(?,'agree','f',1,'x',1,?,'{}')`, fenceOrg, uuid.NewString())
		}, "none of 1 files"},
		"the witness's clock is behind": {func(r *restored, _ *fenceRequest) { r.witnessClock(-time.Hour) }, "behind this computer's"},
		"the witness's clock is ahead":  {func(r *restored, _ *fenceRequest) { r.witnessClock(time.Minute) }, "ahead of this computer's"},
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
			if strings.HasPrefix(name, "a conflicting") && (!strings.Contains(out, "agrees with 0 folders, is ahead of 0, has another history of 1 and gave no usable answer for 1") || !strings.Contains(out, "conflict\t"+fenceOrg+"/ahead\n")) {
				t.Errorf("report:\n%s", out)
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
	t.Run("what the witness knows of the files", func(t *testing.T) {
		for name, c := range map[string]struct {
			epoch int64
			links []vault.Link
			have  string // the head of the files in the database
			want  string
		}{
			"a later change": {0, []vault.Link{second()}, "", "agrees with 0 folders, is ahead of 1, has another history of 0"},
			"a later epoch":  {1, nil, "", "agrees with 0 folders, is ahead of 1, has another history of 0"},
			"the same":       {0, []vault.Link{second()}, second().Hash(), "agrees with 1 folders, is ahead of 0, has another history of 0"},
			"another change": {0, []vault.Link{second()}, strings.Repeat("0", 64), "agrees with 0 folders, is ahead of 0, has another history of 1"},
		} {
			r := newRestored(t)
			r.files(c.epoch, c.links...)
			if c.have != "" {
				r.exec(`UPDATE drive_vaults SET feed_sequence=1,feed_head_seq=1,feed_link_seq=2,feed_head_hash=? WHERE id='agree'`, c.have)
			}
			if out, _ := r.run(fenceRequest{}); !strings.Contains(out, c.want) {
				t.Errorf("%s: want %q in\n%s", name, c.want, out)
			}
		}
	})
	t.Run("clocks a little apart", func(t *testing.T) {
		for _, off := range []time.Duration{-3 * time.Second, 3 * time.Second} {
			r := newRestored(t)
			r.witnessClock(off)
			if out, err := r.run(confirmed("one")); err != nil || strings.Contains(out, "Clocks:") || !strings.Contains(out, "is ahead of 1,") {
				t.Fatalf("%s: %v\n%s", off, err, out)
			}
		}
	})
	t.Run("the database's clock", func(t *testing.T) {
		if err := clocksApart(-time.Minute, nil); err == nil || !strings.Contains(err.Error(), "clock of the database is 1m0s behind") {
			t.Fatal(err)
		}
		maxFenceSkew = -1
		defer func() { maxFenceSkew = drive.MaxFenceSkew }()
		r := newRestored(t)
		r.witness.Close()
		in := confirmed("one")
		in.force = true
		out, err := r.run(in)
		if err == nil || !strings.Contains(err.Error(), "clock of the database") || !strings.Contains(out, "\nClocks: ") {
			t.Fatalf("%v\n%s", err, out)
		}
		r.untouched("the database's clock")
	})
	t.Run("a server is still connected", func(t *testing.T) {
		if !testdb.Postgres() {
			t.Skip("PostgreSQL's sessions")
		}
		wait, every := aloneWait, aloneEvery
		defer func() { aloneWait, aloneEvery = wait, every }()
		aloneWait, aloneEvery = 50*time.Millisecond, 10*time.Millisecond
		r := newRestored(t)
		server := testdb.Open(t, r.cfg.Database)
		if err := server.PingContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := r.run(confirmed("one")); !errors.Is(err, store.ErrFenceSessions) {
			t.Fatalf("%v, want %v", err, store.ErrFenceSessions)
		}
		r.untouched("a server is connected")
		// One that connected after the schema was opened stops it too.
		st, err := store.Open(t.Context(), r.cfg.Database, testdb.Key)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if done, err := st.FenceRestored(t.Context(), confirmed("one").fence, "", "nobody"); done || !errors.Is(err, store.ErrFenceSessions) {
			t.Fatalf("in the transaction: %v %v", done, err)
		}
		r.untouched("a server connected late")
		// Not even the schema of an older release changes under that server.
		r.exec(`DELETE FROM drive_schema WHERE version=(SELECT MAX(version) FROM drive_schema)`)
		older := r.count(`SELECT MAX(version) FROM drive_schema`)
		in := confirmed("one")
		in.force = true
		out, err := r.run(in)
		if !errors.Is(err, store.ErrFenceSessions) || !strings.Contains(err.Error(), "Stop every KyDrive server") || !strings.Contains(out, "older schema") {
			t.Fatalf("%v\n%s", err, out)
		}
		if n := r.count(`SELECT MAX(version) FROM drive_schema`); n != older {
			t.Fatalf("schema %d under a running server, was %d", n, older)
		}
		r.untouched("a server is connected, older schema")
	})
	// A pool in front of the database keeps connections after their owner has gone.
	t.Run("others leave", func(t *testing.T) {
		if !testdb.Postgres() {
			t.Skip("PostgreSQL's sessions")
		}
		wait, every := aloneWait, aloneEvery
		defer func() { aloneWait, aloneEvery = wait, every }()
		aloneWait, aloneEvery = time.Minute, 20*time.Millisecond
		r := newRestored(t)
		var stranger *sql.DB
		joins := func() {
			stranger = testdb.Open(t, r.cfg.Database)
			if err := stranger.PingContext(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		joins()
		tries := 0
		aloneStep = func() { // after each refusal
			if tries++; tries == 3 {
				stranger.Close()
			}
		}
		defer func() { aloneStep = func() {} }()
		// In the transaction: somebody who came after the schema was opened.
		t.Setenv("PGAPPNAME", "mine")
		r.db.Close()
		stranger.Close()
		st, err := store.Open(t.Context(), r.cfg.Database, testdb.Key)
		if err != nil {
			t.Fatal(err)
		}
		os.Unsetenv("PGAPPNAME")
		joins()
		var out strings.Builder
		done := false
		err = onceAlone(t.Context(), &out, func() (err error) {
			done, err = st.FenceRestored(t.Context(), confirmed("late").fence, "", "mine")
			return err
		})
		if err != nil || !done || tries != 3 || strings.Count(out.String(), "Waiting") != 1 {
			t.Fatalf("in the transaction: %v %v after %d\n%s", done, err, tries, out.String())
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		// The whole command.
		r = newRestored(t)
		joins()
		tries = 0
		if out, err := r.run(confirmed("one")); err != nil || tries != 3 || !strings.Contains(out, "Waiting up to 1m0s: the database has other sessions: postgres (1") {
			t.Fatalf("%v after %d\n%s", err, tries, out)
		}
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
