package drive_test

import (
	"bufio"
	"crypto/elliptic"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// olderRelease is a process of an older release on the test's database (testdata/older-release).
type olderRelease struct {
	t   *testing.T
	in  func(string)
	out *bufio.Scanner
}

// startOlder starts one and returns it with its first answer: "open", or why it did not start.
func startOlder(t *testing.T, dsn string) (*olderRelease, string) {
	t.Helper()
	cmd := exec.Command(os.Getenv("KYDRIVE_OLDER_RELEASE"), dsn, drive.TestStaffOrg)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Wait()
	})
	o := &olderRelease{t: t, in: func(s string) { fmt.Fprintln(in, s) }, out: bufio.NewScanner(out)}
	return o, o.answer()
}

func (o *olderRelease) answer() string {
	o.t.Helper()
	if !o.out.Scan() {
		o.t.Fatal("the older release ended", o.out.Err())
	}
	return o.out.Text()
}

func (o *olderRelease) wants(want, command string, args ...any) {
	o.t.Helper()
	for _, a := range args {
		command += fmt.Sprint(" ", a)
	}
	o.in(command)
	if got := o.answer(); got != want {
		o.t.Fatalf("older release, %s: %q, want %q", command, got, want)
	}
}

// The release before phone sign-ins runs on while this one upgrades its database, and what it does then
// ends their sign-ins and tells their phones what this release would. It does not start on the upgraded
// database, except as docs/RESTORE.md says. scripts/test-older-release.sh runs this.
func TestRealOlderRelease(t *testing.T) {
	if os.Getenv("KYDRIVE_OLDER_RELEASE") == "" || !testdb.Postgres() {
		t.Skip("run by scripts/test-older-release.sh, on PostgreSQL")
	}
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg = drive.TenancyMulti, drive.TestStaffOrg
	older, said := startOlder(t, cfg.DSN)
	if said != "open" {
		t.Fatal(said)
	}
	before := 0
	if err := testdb.Open(t, cfg).QueryRow(`SELECT COUNT(*) FROM drive_schema`).Scan(&before); err != nil || before >= 67 {
		t.Fatalf("the older release has drive schema %d: %v", before, err)
	}
	older.wants("0", "devices", "a1") // its statements are prepared for the tables as they were

	p := phonesOn(t, multiTenantOn(t, cfg))
	drive.AdmitOlderProgramsForTest(p.d, true)
	laptop := p.device(t, "a1", "laptop", "linux", 0, 0)
	works := func(what string) {
		t.Helper()
		older.wants("a1", "auth", laptop)
		if _, err := p.d.DeviceAuth(p.ctx, laptop, anyKey); err != nil {
			t.Fatalf("%s: a computer: %v", what, err)
		}
	}
	works("upgraded")
	if _, said := startOlder(t, cfg.DSN); !strings.Contains(said, "schema half recorded") {
		t.Fatalf("started on the upgraded database: %q", said)
	}

	// phone links one that was signed in twice, so that it may hold either pair, with tokens.
	type phone struct {
		id, token, before string
		key, keyBefore    []byte
	}
	link := func(user, sid string) (f phone) {
		t.Helper()
		_, f.keyBefore = deviceKey(t, elliptic.P256())
		_, f.key = deviceKey(t, elliptic.P256())
		in := p.in(f.keyBefore, sid+"-before")
		in.User = user
		f.before, f.id = p.signIn(t, in)
		in = p.in(f.key, sid)
		in.User, in.Renew, in.RenewKey = user, f.id, parsed(t, f.keyBefore)
		f.token, _ = p.signIn(t, in)
		if err := p.d.SetLoginTokens(p.ctx, drive.PhoneSignInKey(f.token), "sealed"); err != nil {
			t.Fatal(err)
		}
		return f // no request with the new pair yet, which would retire the one before
	}
	over := func(what string, f phone) {
		t.Helper()
		if n := p.count(t, `SELECT COUNT(*) FROM drive_devices WHERE id=? AND identity_tokens<>''`, f.id); n != 0 {
			t.Fatalf("%s: tokens are left", what)
		}
		if _, err := p.d.ClaimPhoneBinding(p.ctx, f.token); !errors.Is(err, drive.ErrNotFound) {
			t.Fatalf("%s: the binding can be claimed: %v", what, err)
		}
	}
	told := func(what string, f phone, wipe bool) {
		t.Helper()
		over(what, f)
		p.revoked(t, what+", the pair before", f.before, f.keyBefore, wipe)
		p.revoked(t, what, f.token, f.key, wipe)
	}
	now, next, later := p.now.Unix(), p.now.Unix()+1, p.now.Unix()+2
	other := link("a2", "other")
	mine := link("a1", "mine")
	older.wants("error: "+drive.ErrDenied.Error(), "auth", mine.token) // it never takes one for a full link
	older.wants("2", "devices", "a1")

	p.signedIn(t, "signed in", mine.token, mine.key)
	older.wants("ok", "sign-out", "mine", "org-a", now)
	p.signedOut(t, "signed out", mine.token, mine.key)
	older.wants("ok", "prune", later) // the record of the sign-out runs out
	if n := p.count(t, `SELECT COUNT(*) FROM sso_logouts`); n != 0 {
		t.Fatal("the record is left")
	}
	p.signedOut(t, "signed out, its record gone", mine.token, mine.key)
	over("signed out", mine)

	mine = link("a1", "everywhere")
	older.wants("ok", "sign-out-everywhere", "sub-a1", next, now)
	p.signedOut(t, "signed out everywhere", mine.token, mine.key)
	older.wants("ok", "prune", later)
	if n := p.count(t, `SELECT COUNT(*) FROM sso_subject_logouts`); n != 0 {
		t.Fatal("the record is left")
	}
	p.signedOut(t, "signed out everywhere, its record gone", mine.token, mine.key)
	over("signed out everywhere", mine)
	works("after the sign-outs")

	mine = link("a1", "unlinked")
	older.wants("ok", "unlink", "a1", mine.id)
	told("unlinked", mine, false)
	p.wants(t, "somebody else", other.before, other.keyBefore, drive.ErrSignInAgain, drive.ErrSignInAgain, drive.ErrSignInAgain)

	lost := link("a2", "lost")
	older.wants("ok", "lost-devices", "sub-a2", "org-a", next)
	told("lost", lost, true)
	told("lost, the other phone", other, true)
	works("after the lost phones")

	p.now = p.now.Add(time.Minute) // a sign-in after the phones were lost
	deleted := link("a2", "deleted")
	older.wants("ok", "delete", "a2")
	told("deleted account", deleted, true)

	org := link("b1", "org")
	p.deleted(t, "org-b")
	older.wants("ok", "purge")
	if n := p.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-b'`); n != 0 {
		t.Fatal("the organisation is not purged")
	}
	told("deleted organisation", org, true)
	works("after the deletions")

	// The way back and forward again of docs/RESTORE.md.
	mine = link("a1", "back")
	p.exec(t, `CREATE TABLE drive_schema_later AS SELECT version FROM drive_schema WHERE version>?`, before)
	p.exec(t, `DELETE FROM drive_schema WHERE version>?`, before)
	back, said := startOlder(t, cfg.DSN)
	if said != "open" {
		t.Fatalf("the way back: %s", said)
	}
	back.wants("a1", "auth", laptop)
	back.wants("error: "+drive.ErrDenied.Error(), "auth", mine.token)
	back.wants("ok", "sign-out", "back", "org-a", now)
	back.wants("ok", "prune", later)
	if _, err := drive.OpenMulti(p.ctx, p.db, testdb.Key); err == nil {
		t.Fatal("this release upgraded the database a second time")
	}
	p.exec(t, `INSERT INTO drive_schema SELECT version FROM drive_schema_later`)
	p.exec(t, `DROP TABLE drive_schema_later`)
	if _, err := drive.OpenMulti(p.ctx, p.db, testdb.Key); err != nil {
		t.Fatalf("forward again: %v", err)
	}
	p.signedOut(t, "forward again", mine.token, mine.key)
	over("forward again", mine)
	works("forward again")
}
