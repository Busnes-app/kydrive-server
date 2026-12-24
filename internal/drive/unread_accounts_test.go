package drive_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/google/uuid"
)

func (o *orgs) tx(t *testing.T, f func(*sql.Tx) error) {
	t.Helper()
	tx, err := o.db.BeginTx(o.ctx, nil)
	noErr(t, "begin", err)
	defer tx.Rollback()
	noErr(t, "transaction", f(tx))
	noErr(t, "commit", tx.Commit())
}

// fenced marks org-a's people as a restore at that time does, all from KyIdentity. want are unread then.
func (o *orgs) fenced(t *testing.T, at time.Time, want int64) {
	t.Helper()
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-'||id WHERE org_id='org-a'`)
	o.tx(t, func(tx *sql.Tx) error {
		n, err := drive.FenceAccounts(o.ctx, tx, at)
		if err == nil && n != want {
			err = fmt.Errorf("%d accounts unread, want %d", n, want)
		}
		return err
	})
}

// Whoever shared their files with somebody still unread is erased once KyIdentity has sent that one, or
// after a day without them. Nobody else waits, and a second restore starts the day anew.
func TestErasureWaitsForAnUnreadHeir(t *testing.T) {
	t.Parallel()
	const all = `SELECT COUNT(*) FROM users WHERE id='a1'`
	owner := func(o *orgs, file drive.File) string {
		return o.str(t, `SELECT p.owner FROM drive_files f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE f.id=?`, file.ID)
	}
	erase := func(o *orgs, when string, left int) {
		t.Helper()
		_, err := o.d.EraseMembers(o.ctx)
		noErr(t, when, err)
		if n := o.count(t, all); n != left {
			t.Fatalf("%s: %d accounts left, want %d", when, n, left)
		}
	}
	read := func(o *orgs, user string) {
		t.Helper()
		o.tx(t, func(tx *sql.Tx) error { return o.d.AccessRead(o.ctx, tx, user) })
	}
	setup := func() (*orgs, drive.File) {
		o, _, inside, _, _ := eraseFixture(t)
		o.exec(t, `DELETE FROM group_members`) // ForgetGroups
		o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a-gone','org-a',2)`)
		o.fenced(t, time.Now(), int64(o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-a'`)-2)) // the two erased ones aren't
		return o, inside
	}

	o, inside := setup()
	erase(o, "nobody sent", 1)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a-gone'`) != 0 {
		t.Fatal("the erasure of somebody without a possible heir waited too")
	}
	read(o, "a0")
	erase(o, "one of two sent", 1)
	read(o, "a2")
	erase(o, "both sent", 0)
	if got := owner(o, inside); got == "a1" {
		t.Fatalf("a shared file belongs to %q", got)
	}

	// a2 never is: a0, who may only read, has it after a day.
	o, inside = setup()
	read(o, "a0")
	now := time.Now()
	o.d.SetClock(func() time.Time { return now })
	now = now.Add(23 * time.Hour)
	erase(o, "23 hours", 1)
	o.fenced(t, now, int64(o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-a'`)-1))
	read(o, "a0")
	now = now.Add(2 * time.Hour)
	erase(o, "2 hours after a second restore", 1)
	now = now.Add(23 * time.Hour)
	erase(o, "a day after it", 0)
	if got := owner(o, inside); got != "a0" {
		t.Fatalf("the shared file went to %q, want a0", got)
	}

	// With nobody sent it hands on nothing, and still ends.
	o, inside = setup()
	now = time.Now().Add(25 * time.Hour)
	o.d.SetClock(func() time.Time { return now })
	erase(o, "a day with nobody sent", 0)
	if n := o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=?`, inside.ID); n != 0 {
		t.Fatal("a file went to somebody nobody knows is still there")
	}
}

// Nothing is purged from an encrypted folder that a restore closed: what happened to it since the backup
// is lost until a manager's device gives it back. A deleted workspace with one has all its days again.
// An org deleted for good, and a member who deleted their account, go as ever.
func TestClosedFolderIsNotPurged(t *testing.T) {
	t.Parallel()
	o, _, left := expiring(t)
	var gone string
	noErr(t, "gone", o.db.QueryRow(`SELECT id FROM drive_workspaces WHERE name='Gone'`).Scan(&gone))
	if gone == "" { // the name can be sealed
		t.Fatal("no deleted workspace")
	}
	o.exec(t, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES('org-a',?,'gone-log',1,'h',?)`, uuid.NewString(), gone)
	now := time.Now()
	run := func(at time.Time) string {
		t.Helper()
		_, err := o.d.ApplyVaultRetention(o.ctx, at, 1)
		noErr(t, "vault retention", err)
		_, err = o.d.PurgeDeletedWorkspaces(o.ctx, at, 1)
		noErr(t, "deleted workspaces", err)
		_, err = o.d.PurgeOrgs(o.ctx)
		noErr(t, "org purge", err)
		_, err = o.d.EraseMembers(o.ctx)
		noErr(t, "erasure", err)
		return strings.Join(left(), " ")
	}
	o.exec(t, `UPDATE drive_vaults SET restored=?,feed_restored=?`, now.UnixMilli(), now.UnixMilli())
	if got := run(now.Add(23 * time.Hour)); got != "file folder version workspace vault file" {
		t.Fatalf("closed: %q left", got)
	}
	o.exec(t, `UPDATE drive_vaults SET restored=0`)
	if got := run(now.Add(23 * time.Hour)); got != "file folder version workspace vault file" {
		t.Fatalf("members confirmed: %q left", got)
	}
	if got := run(now.Add(25 * time.Hour)); got != "file folder version vault file" {
		t.Fatalf("a day later: %q left", got)
	}
	o.exec(t, `UPDATE drive_vaults SET feed_restored=0`)
	if got := run(now.Add(25 * time.Hour)); got != "file folder version" {
		t.Fatalf("open again: %q left", got)
	}
}

// An org that the list brings for the first time can be one a restore lost, so its reports are numbered
// from the clock.
func TestNewOrgReportsFromTheClock(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	before := time.Now().UnixMilli()
	org := suitedir.Org{ID: "org-new", Status: suitedir.OrgActive, Enabled: true, Revision: 1}
	o.poll(t, org)
	first := o.num(t, `SELECT report_seq FROM drive_orgs WHERE id='org-new'`)
	if first < before {
		t.Fatalf("it reports from %d", first)
	}
	org.Revision = 2
	o.poll(t, org)
	if again := o.num(t, `SELECT report_seq FROM drive_orgs WHERE id='org-new'`); again != first {
		t.Fatalf("a later change moved it to %d", again)
	}
}

func (o *orgs) num(t *testing.T, q string, args ...any) (n int64) {
	t.Helper()
	noErr(t, q, o.db.QueryRow(q, args...).Scan(&n))
	return n
}
