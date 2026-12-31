package drive_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// publicEnv uploads public links for one store.
type publicEnv struct {
	t       *testing.T
	ctx     context.Context
	d       *drive.Store
	staging objects.Tree
	blobs   objects.Local
}

func newPublicEnv(t *testing.T, d *drive.Store) *publicEnv {
	return &publicEnv{t, context.Background(), d, objects.DirTree(t.TempDir()), objects.Dir(t.TempDir())}
}

// link creates a link of body for user and uploads it in two chunks.
func (e *publicEnv) link(user, body string, days, downloads int) drive.PublicLink {
	e.t.Helper()
	l, err := e.d.CreatePublicLink(e.ctx, user, int64(len(body)), days, downloads, 1<<20)
	if err != nil {
		e.t.Fatal("create:", err)
	}
	half := int64(len(body) / 2)
	if _, err = e.d.AppendPublicLink(e.ctx, e.staging, user, l.ID, 0, half, strings.NewReader(body[:half])); err != nil {
		e.t.Fatal("append:", err)
	}
	if _, err = e.d.AppendPublicLink(e.ctx, e.staging, user, l.ID, half, int64(len(body))-half, strings.NewReader(body[half:])); err != nil {
		e.t.Fatal("append:", err)
	}
	if l, err = e.d.CompletePublicLink(e.ctx, e.staging, e.blobs, user, l.ID); err != nil {
		e.t.Fatal("complete:", err)
	}
	return l
}

// download returns the ciphertext an anonymous GET would send.
func (e *publicEnv) download(id string) (string, error) {
	r, _, err := e.d.OpenPublicLink(e.ctx, e.blobs, id)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

func (e *publicEnv) exec(q string, args ...any) {
	e.t.Helper()
	if err := drive.ExecSQL(e.ctx, e.d, q, args...); err != nil {
		e.t.Fatal(q, err)
	}
}

func notFound(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("%s: %v, want ErrNotFound", what, err)
	}
}

// The owner's limits: lifetime 1 to 30 days, 1 to 100 downloads, the file size limit; a link
// serves exactly its download limit, then answers as missing, as an expired, revoked or
// unknown one does.
func TestPublicLinkLimits(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	for _, c := range []struct {
		days, downloads int
		size            int64
		want            error
	}{{31, 100, 5, drive.ErrInvalid}, {0, 100, 5, drive.ErrInvalid}, {7, 101, 5, drive.ErrInvalid}, {7, 0, 5, drive.ErrInvalid}, {7, 100, 0, drive.ErrInvalid}, {7, 100, 1<<20 + 1, drive.ErrTooLarge}} {
		if _, err := e.d.CreatePublicLink(e.ctx, "worker", c.size, c.days, c.downloads, 1<<20); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	thirty := e.link("worker", "thirty days", 30, 100)
	if got := thirty.Expires - thirty.Created; got != 30*24*3600 {
		t.Fatalf("30-day link lives %ds", got)
	}

	two := e.link("worker", "ciphertext", 7, 2)
	for i := range 2 {
		if got, err := e.download(two.ID); err != nil || got != "ciphertext" {
			t.Fatalf("download %d: %q %v", i, got, err)
		}
	}
	_, err := e.download(two.ID)
	notFound(t, "third download of two", err)
	_, _, err = e.d.PublicLinkInfo(e.ctx, two.ID)
	notFound(t, "info past the download limit", err)

	expired := e.link("worker", "old", 1, 100)
	e.exec(`UPDATE drive_public_links SET expires=? WHERE id=?`, time.Now().Unix()-1, expired.ID)
	_, err = e.download(expired.ID)
	notFound(t, "expired", err)

	revoked := e.link("worker", "gone", 1, 100)
	if size, _, err := e.d.PublicLinkInfo(e.ctx, revoked.ID); err != nil || size != 4 {
		t.Fatalf("info: %d %v", size, err)
	}
	notFound(t, "a stranger revokes", e.d.RevokePublicLink(e.ctx, "stranger", revoked.ID))
	if err := e.d.RevokePublicLink(e.ctx, "worker", revoked.ID); err != nil {
		t.Fatal(err)
	}
	_, err = e.download(revoked.ID)
	notFound(t, "revoked", err)
	_, err = e.download("AAAAAAAAAAAAAAAAAAAAAA")
	notFound(t, "unknown", err)

	// A deactivated owner's links stop.
	live := e.link("worker", "live", 1, 100)
	e.exec(`UPDATE users SET status='inactive' WHERE id='worker'`)
	_, err = e.download(live.ID)
	notFound(t, "inactive owner", err)

	list, err := e.d.PublicLinks(e.ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for _, l := range list {
		status[l.ID] = l.Status
		if l.RevokedBy != "" || l.Strike != "" {
			t.Errorf("owner sees staff fields: %+v", l)
		}
	}
	if status[two.ID] != "exhausted" || status[expired.ID] != "expired" || status[revoked.ID] != "revoked" || status[live.ID] != "active" {
		t.Fatalf("statuses %v", status)
	}
	// A password change, reset or deactivation revokes them (RevokeUserCredentials).
	e.exec(`UPDATE users SET status='active' WHERE id='worker'`)
	creds := e.link("worker", "creds", 1, 100)
	tx, err := drive.DB(e.d).BeginTx(e.ctx, nil)
	noErr(t, "begin", err)
	noErr(t, "revoke credentials", e.d.RevokeUserCredentials(e.ctx, tx, "worker"))
	noErr(t, "commit", tx.Commit())
	_, err = e.download(creds.ID)
	notFound(t, "after a password change", err)
}

// A download that waited on another's row lock sees that download counted. The pool is
// serializable; the count's own WHERE keeps this true at READ COMMITTED as well.
func TestPublicLinkDownloadLimitUnderConcurrency(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only: SQLite has one writer")
	}
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	l := e.link("worker", "once", 1, 1)
	db := drive.DB(e.d)
	tx, err := db.BeginTx(e.ctx, nil)
	noErr(t, "begin", err)
	defer tx.Rollback()
	_, err = tx.ExecContext(e.ctx, `UPDATE drive_public_links SET downloads=downloads+1 WHERE id=?`, l.ID)
	noErr(t, "count the first download", err)
	second := make(chan error, 1)
	go func() { _, err := e.download(l.ID); second <- err }()
	for waiting := 0; waiting == 0; {
		noErr(t, "locks", db.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE 'UPDATE drive_public_links SET downloads=downloads+1 WHERE % IN (SELECT %'`).Scan(&waiting))
		select {
		case err := <-second:
			t.Fatalf("the second download did not wait: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	noErr(t, "commit", tx.Commit())
	notFound(t, "a second download of a one-download link", <-second)
}

// The server holds no name, file, vault or digest for a link: only its ciphertext and limits.
func TestPublicLinkStoresNoName(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	e.link("worker", "sealed bytes", 7, 100)
	rows, err := drive.DB(e.d).Query(`SELECT * FROM drive_public_links`)
	if err != nil {
		t.Fatal(err)
	}
	cols, _ := rows.Columns()
	rows.Close()
	for _, c := range cols {
		for _, banned := range []string{"name", "file", "vault", "digest", "path"} {
			if strings.Contains(c, banned) {
				t.Errorf("drive_public_links has column %s", c)
			}
		}
	}
	// The stored blob is sealed: the ciphertext the browser sent never sits on disk as is.
	entries, err := os.ReadDir(e.blobs.Root())
	if err != nil || len(entries) != 1 {
		t.Fatalf("blobs %v %v", entries, err)
	}
	raw, _ := os.ReadFile(filepath.Join(e.blobs.Root(), entries[0].Name()))
	if strings.Contains(string(raw), "sealed bytes") {
		t.Fatal("blob holds the uploaded bytes unsealed")
	}
}

// Anonymous bytes are capped at PublicMonthlyBytes per account per UTC month, each download
// reserving its whole size; the previous month does not count.
func TestPublicLinkMonthlyBandwidth(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	l := e.link("worker", "abc", 7, 100)
	now := time.Now().UTC()
	// From the first: a month back from the 31st can land in the same month.
	lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	e.exec(`INSERT INTO drive_public_link_usage(owner,month,bytes) VALUES('worker',?,?)`, lastMonth.Format("2006-01"), drive.PublicMonthlyBytes)
	e.exec(`INSERT INTO drive_public_link_usage(owner,month,bytes) VALUES('worker',?,?)`, now.Format("2006-01"), drive.PublicMonthlyBytes-3)
	if got, err := e.download(l.ID); err != nil || got != "abc" {
		t.Fatalf("download up to the cap: %q %v", got, err)
	}
	_, err := e.download(l.ID)
	notFound(t, "past the monthly cap", err)
	_, _, err = e.d.PublicLinkInfo(e.ctx, l.ID)
	notFound(t, "info past the monthly cap", err)
	if n, err := drive.QueryInt(e.ctx, e.d, `SELECT downloads FROM drive_public_links WHERE id=?`, l.ID); err != nil || n != 1 {
		t.Fatalf("a refused download counted: %d %v", n, err)
	}
}

// A link's size counts against its owner's My files quota from creation until the sweep
// releases its blob; the sweep keeps strike-revoked blobs until expiry for a counter-notice.
func TestPublicLinkQuotaAndSweep(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	mine, err := e.d.EnsurePersonalWorkspace(e.ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE drive_workspaces SET quota=10 WHERE id=?`, mine)
	a := e.link("worker", "123456", 7, 100)
	if _, err := e.d.CreatePublicLink(e.ctx, "worker", 5, 7, 100, 1<<20); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("past My files quota: %v", err)
	}
	b, err := e.d.CreatePublicLink(e.ctx, "worker", 4, 7, 100, 1<<20) // never uploaded
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.RecordStrike(e.ctx, "admin", "worker", a.ID, "N-1"); err != nil {
		t.Fatal(err)
	}
	blobs, err := e.d.SweepPublicLinks(e.ctx, e.staging)
	if err != nil || len(blobs) != 0 {
		t.Fatalf("sweep released %v %v; a strike's link stays until expiry", blobs, err)
	}
	e.exec(`UPDATE drive_public_links SET upload_expires=1 WHERE id=?`, b.ID)
	e.exec(`UPDATE drive_public_links SET expires=1 WHERE id=?`, a.ID)
	if blobs, err = e.d.SweepPublicLinks(e.ctx, e.staging); err != nil || len(blobs) != 1 {
		t.Fatalf("sweep %v %v", blobs, err)
	}
	if n, _ := drive.QueryInt(e.ctx, e.d, `SELECT COUNT(*) FROM drive_public_links WHERE id=?`, b.ID); n != 0 {
		t.Fatal("an expired upload was kept")
	}
	if _, err := e.d.CreatePublicLink(e.ctx, "worker", 10, 7, 100, 1<<20); err != nil {
		t.Fatalf("released links still count: %v", err)
	}
	// An owner's revocation releases at the next sweep.
	e.exec(`UPDATE drive_workspaces SET quota=100 WHERE id=?`, mine)
	c := e.link("worker", "cc", 7, 100)
	noErr(t, "revoke", e.d.RevokePublicLink(e.ctx, "worker", c.ID))
	if blobs, err = e.d.SweepPublicLinks(e.ctx, e.staging); err != nil || len(blobs) != 1 {
		t.Fatalf("owner-revoked sweep %v %v", blobs, err)
	}
	// A link is ciphertext, so a My files bound to a vault (which refuses plaintext) still
	// carries its quota.
	e.exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES(?,'vault-mine','log-mine',1,'h',?)`, drive.DefaultOrg, mine)
	e.exec(`INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,?,'vault-mine')`, mine, drive.DefaultOrg)
	if _, err := e.d.CreatePublicLink(e.ctx, "worker", 1, 7, 100, 1<<20); err != nil {
		t.Fatalf("a link from an encrypted My files: %v", err)
	}
	if _, err := e.d.CreatePublicLink(e.ctx, "worker", 1000, 7, 100, 1<<20); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("past an encrypted My files quota: %v", err)
	}
}

// Multi-tenant: no public links until seven days after the org's first payment, and none at
// all while KyIdentity has published no payment. Single-tenant has no warm-up.
func TestPublicLinkWarmUp(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	create := func() error {
		_, err := o.d.CreatePublicLink(o.ctx, "a1", 3, 7, 100, 1<<20)
		return err
	}
	reason := func() string {
		st, err := o.d.PublicSharing(o.ctx, "a1")
		noErr(t, "status", err)
		return st.Reason
	}
	if err := create(); !errors.Is(err, drive.ErrSharingOff) || reason() != "payment_required" {
		t.Fatalf("no payment: %v %q", err, reason())
	}
	if err := o.d.RecordFirstPayment(o.ctx, "org-a", time.Now().Unix()+60); !errors.Is(err, drive.ErrInvalid) {
		t.Fatalf("future payment: %v", err)
	}
	noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, "org-a", time.Now().Add(-6*24*time.Hour).Unix()))
	if err := create(); !errors.Is(err, drive.ErrSharingOff) || reason() != "warm_up" {
		t.Fatalf("day 6: %v %q", err, reason())
	}
	// Write-once: a later report never shortens the warm-up.
	noErr(t, "second payment", o.d.RecordFirstPayment(o.ctx, "org-a", time.Now().Add(-8*24*time.Hour).Unix()))
	if reason() != "warm_up" {
		t.Fatal("a second payment moved the first")
	}
	o.exec(t, `UPDATE drive_orgs SET first_payment_completed_at=? WHERE id='org-a'`, time.Now().Add(-7*24*time.Hour-time.Minute).Unix())
	if err := create(); err != nil || reason() != "" {
		t.Fatalf("after day 7: %v %q", err, reason())
	}
	if _, err := o.d.CreatePublicLink(o.ctx, "b1", 3, 7, 100, 1<<20); !errors.Is(err, drive.ErrSharingOff) {
		t.Fatalf("org-b has no payment: %v", err)
	}

	st, _, _ := fixture(t)
	if _, err := st.Drive().CreatePublicLink(context.Background(), "worker", 3, 7, 100, 1<<20); err != nil {
		t.Fatalf("single-tenant warm-up: %v", err)
	}
}

// Repeat infringers: strike 1 revokes the named link and warns; 2 revokes everything and stops
// sharing for 30 days; 3 closes the account. A counter-notice removes its strike, which then
// no longer counts, and restores the links it revoked once nothing else keeps sharing off.
func TestPublicLinkStrikes(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	d := e.d
	l1, l2, l3 := e.link("worker", "one", 7, 100), e.link("worker", "two", 7, 100), e.link("worker", "three", 7, 100)
	if _, err := d.RecordStrike(e.ctx, "admin", "worker", "", "bad notice!"); !errors.Is(err, drive.ErrInvalid) {
		t.Fatalf("malformed notice: %v", err)
	}
	s1, err := d.RecordStrike(e.ctx, "admin", "worker", l1.ID, "DMCA-1")
	if err != nil || s1.Step != 1 {
		t.Fatalf("strike 1: %+v %v", s1, err)
	}
	_, err = e.download(l1.ID)
	notFound(t, "strike 1 link", err)
	if got, err := e.download(l2.ID); err != nil || got != "two" {
		t.Fatalf("strike 1 left other links: %q %v", got, err)
	}
	status, err := d.PublicSharing(e.ctx, "worker")
	if err != nil || !status.Allowed || len(status.Warnings) != 1 || status.Warnings[0].Notice != "DMCA-1" {
		t.Fatalf("after strike 1: %+v %v", status, err)
	}
	noErr(t, "acknowledge", d.AcknowledgeStrike(e.ctx, "worker", s1.ID))
	notFound(t, "acknowledge another's", d.AcknowledgeStrike(e.ctx, "stranger", s1.ID))
	if status, _ = d.PublicSharing(e.ctx, "worker"); len(status.Warnings) != 0 {
		t.Fatalf("acknowledged warning still shown: %+v", status)
	}

	s2, err := d.RecordStrike(e.ctx, "admin", "worker", "", "DMCA-2")
	if err != nil || s2.Step != 2 {
		t.Fatalf("strike 2: %+v %v", s2, err)
	}
	for _, id := range []string{l2.ID, l3.ID} {
		_, err = e.download(id)
		notFound(t, "strike 2 revokes all", err)
	}
	if status, _ = d.PublicSharing(e.ctx, "worker"); status.Reason != "suspended" || status.Until < time.Now().Add(29*24*time.Hour).Unix() {
		t.Fatalf("after strike 2: %+v", status)
	}
	if _, err := d.CreatePublicLink(e.ctx, "worker", 3, 7, 100, 1<<20); !errors.Is(err, drive.ErrSharingOff) {
		t.Fatalf("create while suspended: %v", err)
	}

	e.exec(`INSERT INTO sessions(token_hash,user_id,expires_at,created_at) VALUES('sess-w','worker',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	s3, err := d.RecordStrike(e.ctx, "admin", "worker", "", "DMCA-3")
	if err != nil || s3.Step != 3 {
		t.Fatalf("strike 3: %+v %v", s3, err)
	}
	if status, _ = d.PublicSharing(e.ctx, "worker"); status.Reason != "closed" {
		t.Fatalf("after strike 3: %+v", status)
	}
	if n, _ := drive.QueryInt(e.ctx, e.d, `SELECT COUNT(*) FROM users WHERE id='worker' AND status='inactive'`); n != 1 {
		t.Fatal("strike 3 left the single-tenant account active")
	}
	if n, _ := drive.QueryInt(e.ctx, e.d, `SELECT COUNT(*) FROM sessions WHERE user_id='worker'`); n != 0 {
		t.Fatal("strike 3 left a session")
	}
	if len(events(t, d, "public_link.strike")) != 3 || len(events(t, d, "account.closed")) != 1 {
		t.Fatal("strikes not audited")
	}

	// Counter-notices: removing strike 3 still leaves strike 2's suspension; removing strike 2
	// then lifts it. Strike 3 deactivated the account, revoking its credentials, so neither
	// revives a link, even after reactivation (TestPublicLinkStrikeRestore covers revival).
	e.exec(`UPDATE users SET status='active' WHERE id='worker'`)
	if n, err := d.RestoreStrike(e.ctx, "admin", s3.ID, "CN-3"); err != nil || n != 0 {
		t.Fatalf("restore 3: %d %v", n, err)
	}
	if status, _ = d.PublicSharing(e.ctx, "worker"); status.Reason != "suspended" {
		t.Fatalf("after counter-notice 3: %+v", status)
	}
	if n, err := d.RestoreStrike(e.ctx, "admin", s2.ID, "CN-2"); err != nil || n != 0 {
		t.Fatalf("restore 2: %d %v", n, err)
	}
	_, err = e.download(l2.ID)
	notFound(t, "a link revoked with the account's credentials", err)
	_, err = d.RestoreStrike(e.ctx, "admin", s2.ID, "CN-2")
	notFound(t, "restore twice", err)
	if status, _ = d.PublicSharing(e.ctx, "worker"); !status.Allowed {
		t.Fatalf("after counter-notice 2: %+v", status)
	}
	// Removed strikes do not count: the next is strike 2, not 4.
	if s, err := d.RecordStrike(e.ctx, "admin", "worker", "", "DMCA-4"); err != nil || s.Step != 2 {
		t.Fatalf("next strike: %+v %v", s, err)
	}
	all, err := d.Strikes(e.ctx, "admin", "worker")
	removed := map[string]string{}
	for _, k := range all {
		removed[k.ID] = k.RemovedNotice
	}
	if err != nil || len(all) != 4 || removed[s3.ID] != "CN-3" || removed[s2.ID] != "CN-2" || removed[s1.ID] != "" {
		t.Fatalf("strikes %+v %v", all, err)
	}
}

// TestPublicLinkStrikeRestore: a counter-notice revives the unexpired links its strike revoked,
// but never one whose owner's credentials were revoked since (password change, reset,
// deactivation), which also lets the sweep release its blob.
func TestPublicLinkStrikeRestore(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	d := e.d
	l1, l2 := e.link("worker", "one", 7, 100), e.link("worker", "two", 7, 100)
	s1, err := d.RecordStrike(e.ctx, "admin", "worker", l1.ID, "DMCA-1")
	noErr(t, "strike", err)
	e.exec(`UPDATE drive_public_links SET expires=1 WHERE id=?`, l2.ID)
	if n, err := d.RestoreStrike(e.ctx, "admin", s1.ID, "CN-1"); err != nil || n != 1 {
		t.Fatalf("restore: %d %v", n, err)
	}
	if got, err := e.download(l1.ID); err != nil || got != "one" {
		t.Fatalf("restored link: %q %v", got, err)
	}

	l3 := e.link("worker", "three", 7, 100)
	s2, err := d.RecordStrike(e.ctx, "admin", "worker", l3.ID, "DMCA-2")
	noErr(t, "strike", err)
	tx, err := drive.DB(d).BeginTx(e.ctx, nil)
	noErr(t, "begin", err)
	noErr(t, "revoke credentials", d.RevokeUserCredentials(e.ctx, tx, "worker"))
	noErr(t, "commit", tx.Commit())
	if n, err := d.RestoreStrike(e.ctx, "admin", s2.ID, "CN-2"); err != nil || n != 0 {
		t.Fatalf("restore after a password change: %d %v", n, err)
	}
	_, err = e.download(l3.ID)
	notFound(t, "a strike link after a password change", err)
	if n, _ := drive.QueryInt(e.ctx, d, `SELECT COUNT(*) FROM drive_public_links WHERE id=? AND revoke_reason='credentials' AND strike=''`, l3.ID); n != 1 {
		t.Fatal("the strike link still waits for a counter-notice, so its blob is kept")
	}
}

// TestPublicLinkTakedownOutlivesStrike: a takedown of a link a strike already revoked, alone or
// with its account's, sticks when a counter-notice removes that strike.
func TestPublicLinkTakedownOutlivesStrike(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	d := e.d
	one, two := e.link("worker", "one", 7, 100), e.link("worker", "two", 7, 100)
	s1, err := d.RecordStrike(e.ctx, "admin", "worker", one.ID, "DMCA-1")
	noErr(t, "strike", err)
	if n, err := d.TakeDown(e.ctx, "admin", "", one.ID, "N2"); err != nil || n != 1 {
		t.Fatalf("takedown of a struck link: %d %v", n, err)
	}
	// Each strike is removed before the next, so it stays step 1 and sharing stays on: only the
	// takedown keeps its link down.
	if n, err := d.RestoreStrike(e.ctx, "admin", s1.ID, "CN-1"); err != nil || n != 0 {
		t.Fatalf("restore 1: %d %v", n, err)
	}
	s2, err := d.RecordStrike(e.ctx, "admin", "worker", two.ID, "DMCA-2")
	if err != nil || s2.Step != 1 {
		t.Fatalf("strike 2: %+v %v", s2, err)
	}
	if n, err := d.TakeDown(e.ctx, "admin", "worker", "", "N3"); err != nil || n != 1 {
		t.Fatalf("account takedown over a struck link: %d %v", n, err)
	}
	if n, err := d.RestoreStrike(e.ctx, "admin", s2.ID, "CN-2"); err != nil || n != 0 {
		t.Fatalf("restore 2: %d %v", n, err)
	}
	for _, l := range []drive.PublicLink{one, two} {
		_, err = e.download(l.ID)
		notFound(t, "a taken-down link after the counter-notice", err)
		if n, _ := drive.QueryInt(e.ctx, d, `SELECT COUNT(*) FROM drive_public_links WHERE id=? AND revoke_reason='takedown' AND strike='' AND revoked_by='admin'`, l.ID); n != 1 {
			t.Fatalf("link %s is not marked taken down", l.ID)
		}
	}
}

// Takedowns and strikes are staff-only and bound to the org staff act in.
func TestPublicLinkStaffOnly(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	e := newPublicEnv(t, st.Drive())
	l := e.link("worker", "one", 7, 100)
	for _, err := range []error{
		func() error { _, err := e.d.RecordStrike(e.ctx, "stranger", "worker", "", "N1"); return err }(),
		func() error { _, err := e.d.TakeDown(e.ctx, "stranger", "", l.ID, "N1"); return err }(),
		func() error { _, err := e.d.StaffPublicLinks(e.ctx, "worker", "worker"); return err }(),
		func() error { _, err := e.d.StaffPublicLink(e.ctx, "worker", l.ID); return err }(),
		func() error { _, err := e.d.Strikes(e.ctx, "stranger", "worker"); return err }(),
		func() error { _, err := e.d.RestoreStrike(e.ctx, "stranger", "x", "N1"); return err }(),
	} {
		if !errors.Is(err, drive.ErrDenied) {
			t.Errorf("a non-administrator: %v", err)
		}
	}
	if n, err := e.d.TakeDown(e.ctx, "admin", "", l.ID, "N1"); err != nil || n != 1 {
		t.Fatalf("takedown by link: %d %v", n, err)
	}
	list, err := e.d.StaffPublicLinks(e.ctx, "admin", "worker")
	if err != nil || len(list) != 1 || list[0].RevokeReason != "takedown" || list[0].RevokedBy != "admin" {
		t.Fatalf("staff list %+v %v", list, err)
	}
	if got := events(t, e.d, "public_link.takedown"); len(got) != 1 || !strings.Contains(got[0], "notice=N1") {
		t.Fatalf("takedown audit %v", got)
	}

	o := poolOrgs(t)
	noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, "org-b", time.Now().Add(-8*24*time.Hour).Unix()))
	lb, err := o.d.CreatePublicLink(o.ctx, "b1", 3, 7, 100, 1<<20)
	noErr(t, "org-b link", err)
	staff := drive.WithConfirmation(o.ctx)
	inA, inB := drive.WithOrg(staff, "org-a"), drive.WithOrg(staff, "org-b")
	if _, err := o.d.RecordStrike(inA, "staff", "b1", "", "N1"); !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("staff in org A strikes an org B account: %v", err)
	}
	if _, err := o.d.TakeDown(inA, "staff", "", lb.ID, "N1"); !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("staff in org A takes down an org B link: %v", err)
	}
	if _, err := o.d.RecordStrike(inB, "b2", "b1", "", "N1"); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("an org member strikes: %v", err)
	}
	for i := 1; i <= 3; i++ {
		if k, err := o.d.RecordStrike(inB, "staff", "b1", "", "N"+string(rune('0'+i))); err != nil || k.Step != int64(i) {
			t.Fatalf("strike %d: %+v %v", i, k, err)
		}
	}
	// Multi-tenant: KyDrive cannot close a KyIdentity account; it records the request.
	if n, _ := drive.QueryInt(o.ctx, o.d, `SELECT COUNT(*) FROM drive_events WHERE action='account.close_required' AND org_id='org-b' AND resource LIKE 'account=b1 %'`); n != 1 {
		t.Fatal("no account.close_required event")
	}
	if n, _ := drive.QueryInt(o.ctx, o.d, `SELECT COUNT(*) FROM users WHERE id='b1' AND status='active'`); n != 1 {
		t.Fatal("a multi-tenant strike 3 changed the KyIdentity account")
	}
	// Staff find a link in any org but a deleted one.
	if got, err := o.d.StaffPublicLink(o.ctx, "staff", lb.ID); err != nil || got.Org != "org-b" || got.Owner != "b1" {
		t.Fatalf("look-up: %+v %v", got, err)
	}
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	if got, err := o.d.StaffPublicLink(o.ctx, "staff", lb.ID); !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("a deleted org's link: %+v %v", got, err)
	}
}

// A member's erasure and an org's purge delete their links, usage and strikes and return the
// blobs.
func TestPublicLinksLeaveWithTheirOrgAndMember(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	for _, org := range []string{"org-a", "org-b"} {
		noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, org, time.Now().Add(-8*24*time.Hour).Unix()))
	}
	e := newPublicEnv(t, o.d)
	la, lb := e.link("a1", "erase me", 7, 100), e.link("b1", "purge me", 7, 100)
	for _, id := range []string{la.ID, lb.ID} {
		if _, err := e.download(id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := o.d.RecordStrike(drive.WithConfirmation(drive.WithOrg(o.ctx, "org-a")), "staff", "a1", "", "N1"); err != nil {
		t.Fatal(err)
	}
	if _, err := o.d.CreatePublicLink(o.ctx, "a1", 3, 7, 100, 1<<20); err != nil { // an upload in progress
		t.Fatal(err)
	}
	blobA, blobB := o.str(t, `SELECT blob FROM drive_public_links WHERE id=?`, la.ID), o.str(t, `SELECT blob FROM drive_public_links WHERE id=?`, lb.ID)
	blobs, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if !slices.Contains(blobs, drive.OrgBlob{Org: "org-a", ID: blobA}) {
		t.Fatalf("erasure blobs %v miss the link's", blobs)
	}
	for _, table := range []string{"drive_public_links WHERE owner='a1'", "drive_public_link_usage WHERE owner='a1'", "drive_public_strikes WHERE account='a1'"} {
		if n := o.count(t, `SELECT COUNT(*) FROM `+table); n != 0 {
			t.Errorf("erasure left %d in %s", n, table)
		}
	}
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	blobs, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	if !slices.Contains(blobs, drive.OrgBlob{Org: "org-b", ID: blobB}) {
		t.Fatalf("purge blobs %v miss the link's", blobs)
	}
	if left := o.orgLeft(t, "org-b"); len(left) > 0 {
		t.Fatalf("purge left %v", left)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_public_link_segments`); n != 0 {
		t.Fatalf("%d segments left", n)
	}
}

// The org poll records a first payment with the org that has it, in one transaction with the
// cursor that passes it: once, for a new org too, and never for the staff org.
func TestOrgPollRecordsTheFirstPayment(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	org := func(id string, rev int64) suitedir.Org {
		return suitedir.Org{ID: id, Status: suitedir.OrgActive, Enabled: true, Revision: rev, Quotas: []byte(`{}`)}
	}
	paid := func(id string) int64 {
		t.Helper()
		return int64(o.count(t, `SELECT COALESCE((SELECT first_payment_completed_at FROM drive_orgs WHERE id='`+id+`'),0)`))
	}
	now := time.Now().Unix()
	apply := func(p drive.FirstPayments, rev int64, orgs ...suitedir.Org) {
		t.Helper()
		if _, err := o.d.ApplyOrgs(o.ctx, orgs, rev, drive.OrgDates{Paid: p}); err != nil {
			t.Fatal(err)
		}
	}
	apply(drive.FirstPayments{"org-new": now - 100, "org-unlisted": now - 100}, 1001, org("org-a", 1000), org("org-new", 1001))
	if paid("org-a") != 0 || paid("org-new") != now-100 {
		t.Fatalf("org-a %d, org-new %d", paid("org-a"), paid("org-new"))
	}
	apply(drive.FirstPayments{"org-new": now - 50, "org-a": now + 3600}, 1003, org("org-new", 1002), org("org-a", 1003))
	if got := paid("org-new"); got != now-100 {
		t.Fatalf("a later payment moved the first to %d", got)
	}
	// KyIdentity's clock is ahead of this one: the payment counts, from now.
	if got := paid("org-a"); got < now || got > time.Now().Unix() {
		t.Fatalf("a payment a clock ahead: %d, want about %d", got, now)
	}
	apply(nil, 1004, org("org-a", 1004))
	if paid("org-a") == 0 {
		t.Fatal("a list without the field took the payment back")
	}
	if _, err := o.d.ApplyOrgPage(o.ctx, []suitedir.Org{org("org-page", 1005)}, 1005, drive.OrgDates{Paid: drive.FirstPayments{"org-page": now - 7}}); err != nil || paid("org-page") != now-7 {
		t.Fatalf("a page of a replay: %d %v", paid("org-page"), err)
	}
}
