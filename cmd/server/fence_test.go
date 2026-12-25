package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/api"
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
	r.exec(`INSERT INTO groups(id,display_name,external_id,created_at,updated_at,org_id) VALUES('g','Family','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, fenceOrg)
	r.exec(`INSERT INTO group_members VALUES('g','ann')`)
	r.exec(`INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES('shares','Shares',1000,?)`, fenceOrg)
	r.exec(`INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('to-ann','shares','folder','plans','user','ann','editor','ben','now')`)
	r.exec(`INSERT INTO drive_suite_feed(org_id,kyid,name,slug,state,pending) VALUES(?,'family','Family','family','active',?)`, fenceOrg, true)
	r.exec(`INSERT INTO drive_peer_tickets(id,token_hash,owner,name,size,expires,pairing,org_id) VALUES('t','t','ann','x',1,?,'p',?)`, time.Now().Add(time.Hour).Unix(), fenceOrg)
	r.exec(`INSERT INTO server_settings(key,value,updated_at) VALUES('suite_groups_cursor','{}',CURRENT_TIMESTAMP)`)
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
		r.exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,feed_read) VALUES(?,?,?,1,?,7)`, fenceOrg, name, log, log)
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
		"open folders": `SELECT COUNT(*) FROM drive_vaults WHERE restored=0 OR feed_restored=0 OR feed_read<>0`,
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
	for what, q := range map[string]string{
		"KyPost tickets": `SELECT COUNT(*) FROM drive_peer_tickets`, "group memberships": `SELECT COUNT(*) FROM group_members`,
		"group changes": `SELECT COUNT(*) FROM drive_suite_feed`, "groups' cursor": `SELECT COUNT(*) FROM server_settings WHERE key='suite_groups_cursor'`,
	} {
		if n := r.count(q); n != 0 {
			t.Errorf("%d %s left", n, what)
		}
	}
	if groups, unread := r.count(`SELECT COUNT(*) FROM groups`), r.count(`SELECT COUNT(*) FROM drive_unread_accounts WHERE user_id='ann'`); groups != 1 || unread != 1 {
		t.Errorf("%d groups and %d unread accounts, want 1 and 1", groups, unread)
	}
	// What somebody shared with a person stays as the backup has it, so the operator is told to say so.
	if n := r.count(`SELECT COUNT(*) FROM drive_shares WHERE id='to-ann' AND role='editor'`); n != 1 || !strings.Contains(out, "shared as at the time of the backup again") || !strings.Contains(out, "tell the owners to check their shares") {
		t.Errorf("%d shares, want 1, and a reminder in:\n%s", n, out)
	}
	// The files saved since the backup have no row now: they stay until the operator releases them.
	if _, held, err := drive.FilesHeld(t.Context(), r.db); err != nil || !held {
		t.Fatalf("the clean-up is held: %v, %v", held, err)
	}
	// Again for the same restore: a retry, before a server runs.
	if out, err = r.run(confirmed("20261223-010203F")); err != nil || !strings.Contains(out, "Already done for 20261223-010203F") {
		t.Fatalf("again: %v\n%s", err, out)
	}
	fenceAgain := func(open func() (store.Store, error)) (bool, error) { // what a second run meets that read its report before the first one ended
		r.db.Close()
		defer func() { r.db = testdb.Open(t, r.cfg.Database) }()
		st, err := open()
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		return st.FenceRestored(t.Context(), drive.RestoredFence{Restore: "20261223-010203F"}, "", "again")
	}
	t.Setenv("PGAPPNAME", "again")
	if done, err := fenceAgain(func() (store.Store, error) {
		return store.OpenAlone(t.Context(), r.cfg.Database, testdb.Key, "again")
	}); err != nil || done {
		t.Fatalf("in the transaction: %v %v", done, err)
	}
	// A server used it since: it may be a backup of that use that was restored, so the old label is no answer.
	if done, err := fenceAgain(func() (store.Store, error) { return store.Open(t.Context(), r.cfg.Database, testdb.Key) }); !errors.Is(err, drive.ErrFenceUsed) || done {
		t.Fatalf("in the transaction, after a server's start: %v %v", done, err)
	}
	now := time.Now().UTC()
	r.exec(`INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('new','ann','','',?,?)`, now, now.Add(time.Hour))
	if out, err = r.run(confirmed("20261223-010203F")); !errors.Is(err, drive.ErrFenceUsed) || !strings.Contains(err.Error(), "-restore-id of its own") || !strings.Contains(out, "Since then: ") {
		t.Fatalf("after a server's start: %v\n%s", err, out)
	}
	if r.count(`SELECT COUNT(*) FROM sessions`) != 1 {
		t.Fatal("the refusal ended a session")
	}
	if out, err = r.run(confirmed("20261224-010203F")); err != nil || !strings.Contains(out, "\nDone.") || r.count(`SELECT COUNT(*) FROM sessions`) != 0 {
		t.Fatalf("another restore: %v\n%s", err, out)
	}
	// Restored from a backup made before any server ran on it: nothing used it, but it is another restore.
	if out, err = r.run(confirmed("20261225-010203F")); err != nil || !strings.Contains(out, "\nDone.") {
		t.Fatalf("a third restore: %v\n%s", err, out)
	}
}

// Two operators, or a Job that ran twice, fence the same restore at the same moment: one does it, and the
// other says so. Both are processes of their own, as each names its sessions in its environment.
func TestTwoFencesAtOnce(t *testing.T) {
	const which = "KYDRIVE_TEST_FENCE_ON"
	pooled := os.Getenv("KY_TEST_POOLED") != "" // scripts/test-pgbouncer.sh
	if dsn := os.Getenv(which); dsn != "" {     // one of the two
		aloneEvery = 50 * time.Millisecond
		if pooled {
			aloneWait = 5 * time.Second
		}
		cfg := &config.Config{Database: config.DatabaseConfig{Driver: "postgres", DSN: dsn, Tenancy: drive.TenancyMulti, StaffOrg: fenceStaff, Cells: []string{"eu-1"}, MaxOpenConns: 10, DataDir: t.TempDir()}}
		cfg.Security.EncryptionKey = testdb.Key
		in := confirmed("one")
		in.force = true
		if err := fenceOn(t.Context(), cfg, in, os.Stdout); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !testdb.Postgres() {
		t.Skip("SQLite has one process at a time (store.LockSQLite)")
	}
	r := newRestored(t)
	r.db.Close()
	outs, errs := make([]string, 2), make([]error, 2)
	var wg sync.WaitGroup
	for i := range outs {
		wg.Go(func() {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTwoFencesAtOnce$")
			cmd.Env = append(os.Environ(), which+"="+r.cfg.Database.DSN)
			out, err := cmd.CombinedOutput()
			outs[i], errs[i] = string(out), err
		})
	}
	wg.Wait()
	r.db = testdb.Open(t, r.cfg.Database)
	both := outs[0] + outs[1]
	// A pool keeps the other one's connections too, without their name: one gives up, or both do.
	gaveUp := func(i int) bool {
		return pooled && errs[i] != nil && strings.Contains(outs[i], "Stop every KyDrive server")
	}
	if gaveUp(0) && gaveUp(1) {
		r.untouched("two at once through a pool")
		return
	}
	for i := range outs {
		if gaveUp(i) {
			errs[i], both = nil, both+"Already done"
		}
	}
	if errs[0] != nil || errs[1] != nil || strings.Count(both, "\nDone.") != 1 || strings.Count(both, "Already done") != 1 {
		t.Fatalf("%v %v\n%s\n---\n%s", errs[0], errs[1], outs[0], outs[1])
	}
	if n := r.count(`SELECT COUNT(*) FROM drive_events WHERE action='platform.restore_fenced'`); n != 1 {
		t.Fatalf("fenced %d times", n)
	}
}

// serve starts a server on the fenced database as runServer does, with KyIdentity's lists of organizations
// and deleted accounts, and returns once it has read them.
func (r *restored) serve(erased string) *api.Server {
	r.t.Helper()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body := map[string]string{
			"/api/suite/orgs":   fmt.Sprintf(`{"orgs":[{"id":%q,"status":"active","revision":4,"enabled":true,"home_region":"eu-1","quotas":{}}]}`, fenceOrg),
			"/api/suite/erased": fmt.Sprintf(`{"subjects":[{"sub":%q,"org_id":%q,"revision":3}]}`, erased, fenceOrg),
		}[q.URL.Path]
		if since, _ := strconv.Atoi(q.URL.Query().Get("since")); since > 0 { // nothing after the backup
			body = map[string]string{"/api/suite/orgs": `{"orgs":[]}`, "/api/suite/erased": `{"subjects":[]}`}[q.URL.Path]
		}
		_, _ = w.Write([]byte(body))
	}))
	r.t.Cleanup(idp.Close)
	cfg := *r.cfg
	cfg.Security.SessionSecret = strings.Repeat("s", 32)
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret, cfg.SSO.KySignOnHMACSecret = true, idp.URL, "drive", "secret", fenceHook
	st, err := store.Open(r.t.Context(), cfg.Database, testdb.Key)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { st.Close() })
	srv := api.NewServer(&cfg, st)
	r.t.Cleanup(srv.Close)
	ctx, stop := context.WithCancel(r.t.Context())
	jobs := startJobs(ctx, st, srv.RunSuiteOrgs)
	r.t.Cleanup(func() { stop(); <-jobs[0] })
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, active, err := st.Drive().OrgActive(ctx, fenceOrg); err == nil && active {
			return srv
		} else if time.Now().After(end) {
			r.t.Fatal("the organization is not served", err)
		}
	}
}

const fenceHook = "0123456789abcdef0123456789abcdef"

// send delivers KyIdentity's signed notice about user, whose subject is "sub-"+user.
func (r *restored) send(srv http.Handler, user string, active bool, rev int, reason string) {
	r.t.Helper()
	body := fmt.Appendf(nil, `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":%q,"userName":%q,"active":%t,"meta":{"version":"W/\"%d\""},"org_id":%q,"ky_reason":%q}`, "sub-"+user, user, active, rev, fenceOrg, reason)
	q := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", bytes.NewReader(body))
	h, err := syncauth.Sign([]byte(fenceHook), time.Now(), "user.updated", uuid.NewString(), body)
	if err != nil {
		r.t.Fatal(err)
	}
	h.Apply(q)
	w := httptest.NewRecorder()
	if srv.ServeHTTP(w, q); w.Code != http.StatusOK {
		r.t.Fatalf("%s at %d: %d %s", user, rev, w.Code, w.Body)
	}
}

// What offline devices are told after a fence, by a server started on that database: "try again" for a
// link that was live and for one that was to wipe, until KyIdentity has sent the account's state again.
func TestFenceKeepsWhatDevicesMustHear(t *testing.T) {
	r := newRestored(t)
	ago := func(days int) int64 { return time.Now().AddDate(0, 0, -days).Unix() }
	for _, user := range []string{"still-off", "back", "off-later", "still-on", "app-off", "deleted-later"} {
		status := map[bool]string{true: "active", false: "inactive"}[strings.HasSuffix(user, "later") || user == "still-on" || user == "app-off"]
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
	stopped := token("app-off", "ios", 0, 0)
	stillOn, unlinked := token("still-on", "ios", 0, 0), token("still-on", "macos", ago(2), 0)
	lost, asked := token("back", "ios", ago(3), 1), token("still-on", "windows", ago(3), 2)
	askedOff, askedBack := token("still-off", "linux", ago(40), 4), token("back", "macos", ago(40), 4)
	r.exec(`INSERT INTO drive_ended_devices(hash,ended,wipe) VALUES(?,?,1)`, fenceHash("kyd_gone"), ago(300))
	if out, err := r.run(confirmed("one")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	srv := r.serve("sub-deleted-later")
	const (
		later   = `503 {"code":"unavailable","error":"KyDrive is temporarily unavailable; try again"}`
		unknown = `401 {"error":"Invalid device credential"}`
		wipe    = `401 {"error":"device_revoked","wipe":true}`
		keep    = `401 {"error":"device_revoked","wipe":false}`
		pending = `401 {"error":"device_wipe_pending"}`
	)
	hears := func(when string, want map[string][]string) {
		t.Helper()
		for answer, tokens := range want {
			for _, token := range tokens {
				q := httptest.NewRequest(http.MethodGet, "/api/drive/device", nil)
				q.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, q)
				if got := fmt.Sprintf("%d %s", w.Code, strings.TrimSpace(w.Body.String())); got != answer {
					t.Errorf("%s, %s: %s, want %s", when, token, got, answer)
				}
			}
		}
	}
	always := func(when string) { // nothing that KyIdentity can say changes these
		t.Helper()
		hears(when, map[string][]string{wipe: {lost, "kyd_gone", deletedLater}, pending: {asked}})
	}
	always("lists read")
	hears("lists read", map[string][]string{later: {stillOff, stillOffPC, back, backPC, offLater, offLaterPC, stillOn, unlinked, askedOff, askedBack, stopped}})
	// The app is off for the org. That is only sent about a person with an access of their own, but these two
	// are disabled as far as the backup knows.
	r.send(srv, "still-off", false, 5, "org_not_active")
	r.send(srv, "back", false, 6, "org_not_active")
	r.send(srv, "app-off", false, 6, "org_not_active")
	hears("app off", map[string][]string{later: {stillOff, stillOffPC, back, backPC, askedOff, askedBack, stopped}})
	if n := r.count(`SELECT COUNT(*) FROM drive_unread_accounts WHERE user_id IN ('still-off','back','app-off')`); n != 2 {
		t.Errorf("%d of the three are unread, want the two disabled ones", n)
	}
	// KyIdentity sends every account again, those unchanged at the revision they had.
	r.send(srv, "still-off", false, 5, "")
	r.send(srv, "still-on", true, 5, "")
	r.send(srv, "back", true, 7, "")
	r.send(srv, "off-later", false, 6, "")
	always("sent")
	hears("sent", map[string][]string{wipe: {stillOff, stillOffPC, askedOff, offLater, offLaterPC}, keep: {back, backPC, unlinked}, pending: {askedBack}, unknown: {stillOn}})
	if n := r.count(`SELECT COUNT(*) FROM drive_unread_accounts WHERE user_id<>'ann'`); n != 0 {
		t.Errorf("%d accounts are still unread", n)
	}
	// Disabled once more: as without a restore, what an earlier disabling said counts again.
	r.send(srv, "back", false, 8, "")
	hears("disabled again", map[string][]string{wipe: {back, backPC, askedBack}})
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
	// What opening the database refuses is found before that changes the schema.
	for name, c := range map[string]struct {
		change func(*restored)
		want   string
	}{
		"another key":                {func(r *restored) { r.cfg.Security.EncryptionKey = bytes.Repeat([]byte("k"), 32) }, "key does not match"},
		"another staff organization": {func(r *restored) { r.cfg.Database.StaffOrg = uuid.NewString() }, "this database's staff org is " + fenceStaff},
		"superseded": {func(r *restored) {
			r.exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,'restore-1 1 imported',CURRENT_TIMESTAMP)`, drive.RestoreFenceSetting)
		}, "a bulk restore superseded this database"},
		"a fence nobody can read": {func(r *restored) {
			r.exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,'restore-1 soon held',CURRENT_TIMESTAMP)`, drive.RestoreFenceSetting)
		}, "is malformed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRestored(t)
			r.exec(`DELETE FROM drive_schema WHERE version=(SELECT MAX(version) FROM drive_schema)`)
			older := r.count(`SELECT MAX(version) FROM drive_schema`)
			c.change(r)
			in := confirmed("one")
			in.force = true
			if out, err := r.run(in); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v, want %q\n%s", err, c.want, out)
			}
			if n := r.count(`SELECT MAX(version) FROM drive_schema`); n != older {
				t.Fatalf("schema %d, was %d", n, older)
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
	t.Run("the database's clock, 90 seconds ahead", func(t *testing.T) {
		if !testdb.Postgres() {
			t.Skip("PostgreSQL has a clock of its own")
		}
		r := newRestored(t)
		r.exec(`CREATE SCHEMA wrong`)
		r.exec(`CREATE FUNCTION wrong.clock_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE AS 'SELECT pg_catalog.clock_timestamp()+interval ''90 seconds'''`)
		r.exec(`DO $$BEGIN EXECUTE 'ALTER DATABASE '||current_database()||' SET search_path=wrong,pg_catalog,public'; END$$`)
		out, err := r.run(confirmed("one"))
		if err == nil || !strings.Contains(err.Error(), "the clock of the database is 1m") || !strings.Contains(err.Error(), "ahead of this computer's") {
			t.Fatalf("%v\n%s", err, out)
		}
		r.untouched("a wrong clock")
		if st, err := openForSeq(t.Context(), r.cfg, true, io.Discard); err == nil || !strings.Contains(err.Error(), "the clock of the database is 1m") {
			t.Fatalf("storage-seq -all: %v %v", st, err)
		}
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

// Released is released: the same fence can't hold the clean-up again, another restore does.
func TestReleaseFileCleanUp(t *testing.T) {
	r := newRestored(t)
	if out, err := r.run(confirmed("one")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	release := func(in releaseRequest) (string, error) {
		var out strings.Builder
		err := releaseFilesOn(t.Context(), r.cfg, in, &out)
		return out.String(), err
	}
	as := func(restore string) releaseRequest { return releaseRequest{"eu-1", restore, "all of it is back"} }
	marked := func() bool {
		return r.count(`SELECT COUNT(*) FROM server_settings WHERE key='restored_database_unused'`) == 1
	}
	held := func() bool {
		_, held, err := drive.FilesHeld(t.Context(), r.db)
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	replay := func(on bool) {
		q := `DELETE FROM server_settings WHERE key=?`
		if on {
			q = `INSERT INTO server_settings(key,value,updated_at) VALUES(?,'1',CURRENT_TIMESTAMP)`
		}
		if _, err := r.db.Exec(q, drive.RestoreReplaySetting); err != nil {
			t.Fatal(err)
		}
	}
	// Nobody knows yet whom KyIdentity erased since the backup.
	if _, err := release(as("one")); err == nil || !strings.Contains(err.Error(), "lists from the start") || !held() {
		t.Fatalf("released during the replay: %v", err)
	}
	replay(false)
	for name, in := range map[string]releaseRequest{"another label": as("two"), "another cell": {"us-1", "one", "x"}} {
		if out, err := release(in); err == nil || strings.Contains(out, "Released") || !held() {
			t.Fatalf("%s: %v %q", name, err, out)
		}
	}
	// Which cell, which restore and when, before anything is released.
	out, err := release(releaseRequest{})
	if !errors.Is(err, errNotReleased) || !held() || !strings.Contains(out, "Cells: eu-1\nClean-up of files held since the restore: one\nLast fenced: 20") {
		t.Fatalf("the report: %v %q", err, out)
	}
	if !marked() {
		t.Fatal("a run that released nothing counts as use of the database")
	}
	if _, err := r.db.Exec(`INSERT INTO drive_cells(cell) VALUES('us-1')`); err != nil {
		t.Fatal(err)
	}
	if _, err := release(as("one")); err == nil || !strings.Contains(err.Error(), "is it the right one?") || !held() {
		t.Fatalf("another cell's database: %v", err)
	}
	if _, err := r.db.Exec(`DELETE FROM drive_cells WHERE cell='us-1'`); err != nil {
		t.Fatal(err)
	}
	if out, err := release(as("one")); err != nil || !strings.HasSuffix(out, "Released. Within an hour a server deletes the files that the database does not name.\n") || held() || marked() {
		t.Fatalf("%v %q", err, out)
	}
	if _, err := release(releaseRequest{}); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("the report once released: %v", err)
	}
	if n := r.count(`SELECT COUNT(*) FROM drive_events WHERE action='platform.files_released' AND user_id='system:operator-cli' AND resource LIKE '%all of it is back%one%'`); n != 1 {
		t.Error("not in the platform log")
	}
	if out, err := r.run(confirmed("one")); !errors.Is(err, drive.ErrFenceUsed) || held() {
		t.Fatalf("again: %v %q", err, out)
	}
	if out, err := r.run(confirmed("two")); err != nil || !held() {
		t.Fatalf("another restore: %v %q", err, out)
	}
	for _, args := range [][]string{{"now"}, {"-restore-id", "one"}, {"-reason", "x"}, {"-restore-id", "one", "-reason", "x"}, {"-confirm", "eu-1"}, {"-confirm", "eu-1", "-restore-id", " ", "-reason", "x"}, {"-confirm", "eu-1", "-restore-id", "one", "-reason", "x", "more"}} {
		var out strings.Builder
		if err := releaseFiles(t.Context(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "-restore-id and -reason") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestFenceArguments(t *testing.T) {
	for _, args := range [][]string{{"now"}, {"-reason", "x"}, {"-confirm", "eu-1"}, {"-confirm", "eu-1", "-reason", "x"}, {"-confirm", "eu-1", "-restore-id", " ", "-reason", "x"}, {"-without-evidence"}} {
		var out strings.Builder
		if err := fenceRestored(context.Background(), args, &out, &out); err == nil || !strings.Contains(err.Error(), "-restore-id and -reason") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// storage-seq -all runs alone, as a server that still counts from the old number would be refused. The
// other forms run beside servers.
func TestStorageSeqAllRunsAlone(t *testing.T) {
	r := newRestored(t)
	t.Setenv("PGAPPNAME", "") // openForSeq sets it
	wait, every := aloneWait, aloneEvery
	defer func() { aloneWait, aloneEvery = wait, every }()
	aloneWait, aloneEvery = 50*time.Millisecond, 10*time.Millisecond
	open := func(all bool) error {
		st, err := openForSeq(t.Context(), r.cfg, all, io.Discard)
		if err == nil {
			err = st.Close()
		}
		os.Unsetenv("PGAPPNAME")
		return err
	}
	r.count(`SELECT 1`) // connected
	if err := open(true); testdb.Postgres() && (!errors.Is(err, store.ErrFenceSessions) || !strings.Contains(err.Error(), "Stop every KyDrive server")) {
		t.Fatalf("beside a server: %v, want %v", err, store.ErrFenceSessions)
	}
	if err := open(false); err != nil {
		t.Fatalf("one org beside a server: %v", err)
	}
	r.db.Close()
	if err := open(true); err != nil {
		t.Fatalf("alone: %v", err)
	}
	r.db = testdb.Open(t, r.cfg.Database)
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
