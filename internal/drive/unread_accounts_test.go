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

// The day for a possible heir starts when KyIdentity can send them, not with the restore: a server
// that starts late, an organization that comes back late and an outage of KyIdentity each start it again. It
// all ends a month after the restore.
func TestTheDayForAnHeirStartsWhenTheyCanBeSent(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (o *orgs, pass func(time.Duration) time.Time, left func(string, int)) {
		o, _, _, _, _ = eraseFixture(t)
		o.exec(t, `DELETE FROM group_members`)
		now := time.Now()
		o.d.SetClock(func() time.Time { return now })
		o.fenced(t, now, int64(o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-a'`)-1))
		return o, func(d time.Duration) time.Time { now = now.Add(d); return now }, func(when string, want int) {
			t.Helper()
			_, err := o.d.EraseMembers(o.ctx)
			noErr(t, when, err)
			if n := o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`); n != want {
				t.Fatalf("%s: %d accounts left, want %d", when, n, want)
			}
		}
	}
	day := func(t *testing.T, pass func(time.Duration) time.Time, left func(string, int)) {
		t.Helper()
		left("at once", 1)
		pass(23 * time.Hour)
		left("23 hours later", 1)
		pass(2 * time.Hour)
		left("a day later", 0)
	}
	t.Run("late start", func(t *testing.T) {
		t.Parallel()
		o, pass, left := setup(t)
		o.exec(t, `DELETE FROM server_settings WHERE key=?`, drive.OrgsFreshUntil)
		o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,'1',CURRENT_TIMESTAMP)`, drive.RestoreReplaySetting)
		pass(25 * time.Hour)
		_, err := o.d.ApplyOrgPage(o.ctx, nil, 1)
		noErr(t, "a page of the replay", err)
		left("during the replay", 1)
		o.poll(t)
		day(t, pass, left)
	})
	t.Run("late organization", func(t *testing.T) {
		t.Parallel()
		for i, off := range []suitedir.Org{{ID: "org-a", Status: suitedir.OrgSuspended, Enabled: true}, {ID: "org-a", Status: suitedir.OrgActive}} {
			o, pass, left := setup(t)
			off.Revision = 1 << 39
			o.poll(t, off)
			pass(25 * time.Hour)
			left(fmt.Sprint("off ", i), 1)
			o.says(t, "org-a", suitedir.OrgActive, 1<<40)
			day(t, pass, left)
		}
	})
	t.Run("no other change", func(t *testing.T) {
		t.Parallel()
		o, pass, left := setup(t)
		pass(25 * time.Hour)
		o.says(t, "org-a", suitedir.OrgActive, 1<<40) // it was active before
		o.poll(t)
		left("a day later", 0)
	})
	t.Run("KyIdentity away", func(t *testing.T) {
		t.Parallel()
		o, pass, left := setup(t)
		o.polled(t, 2*drive.OrgsPurgeAge)
		pass(25 * time.Hour)
		o.poll(t)
		day(t, pass, left)
	})
	t.Run("not for ever", func(t *testing.T) {
		t.Parallel()
		o, pass, left := setup(t)
		v := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", "manager"})
		o.exec(t, `UPDATE drive_vaults SET restored=1 WHERE id=?`, v)
		for i := range int64(62) { // stopped and back every 12 hours
			o.says(t, "org-a", suitedir.OrgSuspended, 1<<40+2*i)
			pass(12 * time.Hour)
			o.says(t, "org-a", suitedir.OrgActive, 1<<40+2*i+1)
			if i < 59 {
				noErr(t, "prune", o.d.PruneDevices(o.ctx, pass(0)))
				left(fmt.Sprintf("after %d half days", i+1), 1)
			}
		}
		noErr(t, "prune", o.d.PruneDevices(o.ctx, pass(0)))
		left("after a month", 0)
		if n, _, err := o.d.UnreadAccounts(o.ctx); err != nil || n != 0 {
			t.Fatalf("after a month %d accounts still wait: %v", n, err)
		}
		o.says(t, "org-a", suitedir.OrgSuspended, 1<<41)
		o.says(t, "org-a", suitedir.OrgActive, 1<<41+1)
		if n := o.num(t, `SELECT MAX(resync_since) FROM drive_orgs`); n != 0 {
			t.Fatalf("it starts again at %d", n)
		}
	})
}

// Somebody added to an encrypted folder since the backup can give its records back for a day before
// the erasure of the last member the backup knows takes it away.
func TestErasureWaitsForAClosedFolder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		waits bool
		plant func(*orgs, string) string // a1's My files
	}{
		{"theirs alone", true, func(o *orgs, _ string) string {
			return plantVault(o.t, o.db, "org-a", o.teamA.ID, [2]string{"a1", "manager"})
		}},
		{"charged to their My files", true, func(o *orgs, mine string) string {
			return plantVault(o.t, o.db, "org-a", mine, [2]string{"a1", "manager"})
		}},
		{"in their My files", false, func(o *orgs, mine string) string {
			v := plantVault(o.t, o.db, "org-a", mine, [2]string{"a1", "manager"})
			o.exec(o.t, `INSERT INTO drive_workspace_vaults(org_id,workspace,vault_id) VALUES('org-a',?,?)`, mine, v)
			return v
		}},
		{"of others", false, func(o *orgs, _ string) string {
			return plantVault(o.t, o.db, "org-a", o.teamA.ID, [2]string{"a2", "manager"})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, shared, _, _, _ := eraseFixture(t)
			now := time.Now()
			o.d.SetClock(func() time.Time { return now })
			o.fenced(t, now, int64(o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-a'`)-1))
			o.exec(t, `DELETE FROM drive_unread_accounts`) // KyIdentity has sent everybody
			v := c.plant(o, shared.Workspace)
			o.exec(t, `UPDATE drive_vaults SET restored=1 WHERE id=?`, v)
			gone := func(when string, want bool) {
				t.Helper()
				_, err := o.d.EraseMembers(o.ctx)
				noErr(t, when, err)
				if n := o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`); (n == 0) != want {
					t.Fatalf("%s: %d accounts left", when, n)
				}
			}
			gone("at once", !c.waits)
			if !c.waits {
				return
			}
			now = now.Add(23 * time.Hour)
			gone("23 hours later", false)
			// Its records come back, and name somebody else too.
			o.exec(t, `UPDATE drive_vaults SET restored=0 WHERE id=?`, v)
			o.exec(t, `UPDATE drive_vault_records SET body=REPLACE(body,'"members":[','"members":[{"user":"a2","role":"manager"},') WHERE vault_id=?`, v)
			gone("open again", true)
			if o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, v) != 1 {
				t.Fatal("the folder went with them")
			}
		})
	}
	o, _, _, _, _ := eraseFixture(t)
	now := time.Now().Add(-25 * time.Hour)
	o.fenced(t, now, int64(o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-a'`)-1))
	v := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", "manager"})
	o.exec(t, `UPDATE drive_vaults SET restored=1 WHERE id=?`, v)
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "a day later", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`)+o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, v) != 0 {
		t.Fatal("a day with nobody: it still waits")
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
