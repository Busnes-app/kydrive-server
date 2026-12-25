package drive_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// grant gives org a grant up to ceiling bytes, valid for an hour, as an answered report leaves it.
func grant(t *testing.T, db *sql.DB, org string, ceiling int64) {
	t.Helper()
	if _, err := db.Exec(`UPDATE drive_orgs SET grant_ceiling=?,grant_expires=unixepoch()+900,report_inflight=0 WHERE id=?`, ceiling, org); err != nil {
		t.Fatal(err)
	}
}

// freeze freezes the reports and returns org's.
func (o *orgs) freeze(t *testing.T, full bool, org string) (drive.PoolReport, bool) {
	t.Helper()
	reports, _, err := o.d.BeginReports(o.ctx, full, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reports {
		if r.OrgID == drive.TestStaffOrg {
			t.Fatal("the staff org was reported")
		}
		if r.OrgID == org {
			return r, true
		}
	}
	return drive.PoolReport{}, false
}

func okAnswer(r drive.PoolReport, room int64) suitedir.StorageResult {
	return suitedir.StorageResult{OrgID: r.OrgID, Result: "ok", Seq: r.Seq, CeilingBytes: r.UsedBytes + room, TTLSeconds: drive.GrantTTL}
}

func (o *orgs) apply(t *testing.T, results ...suitedir.StorageResult) []string {
	t.Helper()
	stale, err := o.d.ApplyReports(o.ctx, results)
	if err != nil {
		t.Fatal(err)
	}
	return stale
}

// put uploads size bytes as a new file.
func (o *orgs) put(user, workspace string, size int) error {
	o.puts++
	_, err := o.d.Publish(o.ctx, user, drive.File{Workspace: workspace, Name: fmt.Sprintf("put-%d.bin", o.puts)}, blob(o.t, o.root, strings.Repeat("x", size)), 0)
	return err
}

func wantQuota(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("%s: %v, want ErrQuota", what, err)
	}
}

func noErr(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func poolOrgs(t *testing.T) *orgs {
	o := multiTenant(t)
	o.t = t
	return o
}

// A write that adds bytes needs a grant with room, checked in its transaction. A new report's
// snapshot is the limit while its answer may still come.
func TestPoolGrantAdmitsGrowth(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	if _, err := o.db.Exec(`UPDATE drive_orgs SET grant_ceiling=NULL,grant_expires=0 WHERE seeded=0`); err != nil {
		t.Fatal(err)
	}
	noGrant := func(what string, want error) {
		t.Helper()
		if err := o.put("a1", o.teamA.ID, 10); !errors.Is(err, want) || errors.Is(err, drive.ErrQuota) == errors.Is(err, drive.ErrPoolRefreshing) {
			t.Fatalf("%s: %v, want %v", what, err, want)
		}
	}
	// Not answered yet is a wait. An answer without a grant is a refusal, and so is a stale one, after
	// which nothing is reported.
	noGrant("not answered yet", drive.ErrPoolPending)
	for what, set := range map[string]string{"unknown_org": "grant_ceiling=0", "stale": "report_stale=9"} {
		if _, err := o.db.Exec(`UPDATE drive_orgs SET ` + set + ` WHERE id='org-a'`); err != nil {
			t.Fatal(err)
		}
		noGrant(what, drive.ErrGrantMissing)
		if _, err := o.db.Exec(`UPDATE drive_orgs SET grant_ceiling=NULL,report_stale=0 WHERE id='org-a'`); err != nil {
			t.Fatal(err)
		}
	}
	r, ok := o.freeze(t, true, "org-a")
	if !ok || r.UsedBytes != 9 || r.Seq != 1 || r.WantBytes != 1<<30 {
		t.Fatalf("report %+v %v", r, ok)
	}
	if _, ok := o.freeze(t, false, "org-b"); !ok {
		t.Fatal("org-b's unanswered report is not sent again")
	}
	if again, _ := o.freeze(t, false, "org-a"); again != r {
		t.Fatalf("an unanswered report changed: %+v, then %+v", r, again)
	}
	o.apply(t, okAnswer(r, 15))
	noErr(t, "within the grant", o.put("a1", o.teamA.ID, 10))
	wantQuota(t, "past the ceiling", o.put("a2", o.teamA.ID, 10))
	noErr(t, "to the ceiling exactly", o.put("a2", o.teamA.ID, 5))
	// A late or repeated answer changes nothing.
	o.apply(t, okAnswer(r, 1000))
	wantQuota(t, "after a repeated answer", o.put("a1", o.teamA.ID, 1))
	// While the next report is unanswered, nothing may pass its snapshot, even with room left.
	grant(t, o.db, "org-a", 1<<30)
	old := r
	r, _ = o.freeze(t, true, "org-a")
	if err := o.put("a1", o.teamA.ID, 1); !errors.Is(err, drive.ErrPoolRefreshing) {
		t.Fatalf("past an unanswered snapshot: %v", err)
	}
	o.apply(t, okAnswer(old, 1000)) // a late answer to the earlier sequence
	if err := o.put("a1", o.teamA.ID, 1); !errors.Is(err, drive.ErrPoolRefreshing) {
		t.Fatalf("after a late answer to an earlier report: %v", err)
	}
	o.apply(t, okAnswer(r, 100))
	noErr(t, "after the answer", o.put("a1", o.teamA.ID, 1))
	// The other org's pool is its own.
	if err := o.put("b1", o.teamB.ID, 1); !errors.Is(err, drive.ErrPoolRefreshing) {
		t.Fatalf("org-b is still waiting for its first grant: %v", err)
	}
}

// answered makes the last answered report of org as old as ago, by database time, and an
// unanswered one after it, if any, a minute younger (an outage that began then).
func (o *orgs) answered(t *testing.T, org string, ago time.Duration) {
	t.Helper()
	sec := int64(ago / time.Second)
	if _, err := o.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()-?+?,report_sent=unixepoch()-?+CASE WHEN report_inflight=1 THEN 60 ELSE 0 END WHERE id=?`, sec, drive.GrantTTL, sec, org); err != nil {
		t.Fatal(err)
	}
}

func wantWaiting(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, drive.ErrPoolRefreshing) || errors.Is(err, drive.ErrQuota) {
		t.Fatalf("%s: %v, want ErrPoolRefreshing", what, err)
	}
}

// While KyIdentity answers no report, its last ceiling counts for OrgsMaxAge after the report
// it answered, and not a byte past it; then growth waits (503) and everything else goes on.
func TestPoolGrantOutlastsAnOutage(t *testing.T) {
	t.Parallel()
	for _, sent := range []bool{true, false} { // the next report is out, or was never frozen
		t.Run(fmt.Sprintf("unanswered=%v", sent), func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			r, _ := o.freeze(t, true, "org-a")
			long := okAnswer(r, 20)
			long.TTLSeconds = drive.GrantTTL + 1
			if _, err := o.d.ApplyReports(o.ctx, []suitedir.StorageResult{long}); err == nil {
				t.Fatal("a ttl over 900 s was accepted")
			}
			o.apply(t, okAnswer(r, 20))
			if sent {
				if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
					t.Fatal(err)
				}
				r, _ = o.freeze(t, false, "org-a")
			}
			o.answered(t, "org-a", 20*time.Minute)
			noErr(t, "20 minutes into the outage", o.put("a1", o.teamA.ID, 5))
			o.answered(t, "org-a", 23*time.Hour)
			wantQuota(t, "past the ceiling after 23 hours", o.put("a1", o.teamA.ID, 16))
			noErr(t, "after 23 hours", o.put("a1", o.teamA.ID, 5))
			o.answered(t, "org-a", drive.OrgsMaxAge-time.Minute)
			noErr(t, "a minute before the day is over", o.put("a1", o.teamA.ID, 5))
			for _, ago := range []time.Duration{drive.OrgsMaxAge, 25 * time.Hour, 90 * 24 * time.Hour} {
				o.answered(t, "org-a", ago)
				wantWaiting(t, "growth after "+ago.String(), o.put("a1", o.teamA.ID, 1))
			}
			moved, err := o.d.MoveFile(o.ctx, "a1", o.fileA.ID, o.fileA.Revision, drive.Location{Workspace: o.teamA.ID, Name: "moved.txt"})
			noErr(t, "move after the day", err)
			noErr(t, "trash after the day", o.d.SetTrash(o.ctx, "a1", moved.ID, moved.Revision, true))
			_, err = o.d.PurgeFile(o.ctx, "a1", moved.ID)
			noErr(t, "purge after the day", err)
			// KyIdentity is back. It answers the old report first; that answer is as old as its
			// report, so the org is due again on the next fast pass.
			if sent {
				if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=0 WHERE id='org-a'`); err != nil {
					t.Fatal(err) // the uploads above made it due themselves
				}
				o.apply(t, okAnswer(r, 100))
				wantWaiting(t, "a grant as old as its report", o.put("a1", o.teamA.ID, 1))
			}
			if r, ok := o.freeze(t, !sent, "org-a"); !ok {
				t.Fatal("not due right after the outage")
			} else {
				o.apply(t, okAnswer(r, 100))
			}
			noErr(t, "after the outage", o.put("a1", o.teamA.ID, 1))
		})
	}
}

// What KyIdentity answered last is what counts in an outage: a lower ceiling, none left, or
// no pool at all is never undone by an earlier, higher answer, and stays a refusal.
func TestPoolLastAnswerHoldsInAnOutage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		answer func(drive.PoolReport) suitedir.StorageResult
		room   int
	}{
		{"lower", func(r drive.PoolReport) suitedir.StorageResult { return okAnswer(r, 10) }, 10},
		{"none left", func(r drive.PoolReport) suitedir.StorageResult { return okAnswer(r, 0) }, 0},
		{"withdrawn", func(r drive.PoolReport) suitedir.StorageResult {
			return suitedir.StorageResult{OrgID: r.OrgID, Result: "unknown_org"}
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			due := func() drive.PoolReport {
				t.Helper()
				if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
					t.Fatal(err)
				}
				r, ok := o.freeze(t, false, "org-a")
				if !ok {
					t.Fatal("no report")
				}
				return r
			}
			first := due()
			o.apply(t, okAnswer(first, 1000))
			second := due()
			o.apply(t, c.answer(second))
			o.apply(t, okAnswer(first, 1000), okAnswer(second, 1000)) // late and repeated
			due()                                                     // the outage: never answered
			o.apply(t, okAnswer(first, 1000), okAnswer(second, 1000))
			o.answered(t, "org-a", 23*time.Hour)
			wantQuota(t, "past the last answer", o.put("a1", o.teamA.ID, c.room+1))
			if c.room > 0 {
				noErr(t, "to the last answer", o.put("a1", o.teamA.ID, c.room))
				wantQuota(t, "one more", o.put("a1", o.teamA.ID, 1))
			}
		})
	}
}

// A stale answer is an answer: that org's grant ends with its own expiry, not a day later.
func TestPoolStaleGrantHasNoOutage(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	r, _ := o.freeze(t, true, "org-a")
	o.apply(t, okAnswer(r, 100))
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	r, _ = o.freeze(t, false, "org-a")
	o.apply(t, suitedir.StorageResult{OrgID: "org-a", Result: "stale", Seq: r.Seq + 5, TTLSeconds: 900})
	noErr(t, "within the grant", o.put("a1", o.teamA.ID, 1))
	o.answered(t, "org-a", drive.GrantTTL*time.Second)
	if err := o.put("a1", o.teamA.ID, 1); !errors.Is(err, drive.ErrGrantExpired) {
		t.Fatalf("a stale org's expired grant: %v", err)
	}
}

// Over the pool (grant 0, the downgrade rule), writes that add bytes are refused and nothing
// else is: a move inside the org, trash and purge keep working.
func TestPoolOverPoolStillMovesAndFrees(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "a1")
	noErr(t, "My files", err)
	f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Name: "mine.txt"}, blob(t, o.root, "mine"), 0)
	noErr(t, "publish", err)
	grant(t, o.db, "org-a", 0)
	wantQuota(t, "upload over the pool", o.put("a1", o.teamA.ID, 1))
	_, err = o.d.MoveFile(o.ctx, "a1", f.ID, f.Revision, drive.Location{Workspace: o.teamA.ID, Name: "mine.txt"})
	noErr(t, "move over the pool", err)
	noErr(t, "trash", o.d.SetTrash(o.ctx, "a1", o.fileA.ID, o.fileA.Revision, true))
	_, err = o.d.PurgeFile(o.ctx, "a1", o.fileA.ID)
	noErr(t, "purge", err)
}

// The staff org holds no pool, and is never reported.
func TestPoolSkipsTheStaffOrg(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "staff")
	noErr(t, "staff My files", err)
	noErr(t, "staff upload without a grant", o.put("staff", mine, 10))
	o.freeze(t, true, "")
	if err := o.d.AdvanceReportSeq(o.ctx, drive.TestStaffOrg, 5); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("staff sequence advanced: %v", err)
	}
}

// A stale answer keeps the grant until it expires and fences the org's reports until the
// operator advances its sequence; unknown_org drops the grant.
func TestPoolStaleAndUnknownAnswers(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	a, _ := o.freeze(t, true, "org-a")
	b, _ := o.freeze(t, false, "org-b")
	stale := o.apply(t,
		suitedir.StorageResult{OrgID: "org-a", Result: "stale", Seq: a.Seq + 5, CeilingBytes: 0, TTLSeconds: 900},
		suitedir.StorageResult{OrgID: "org-b", Result: "unknown_org"})
	if len(stale) != 1 || stale[0] != "org-a" {
		t.Fatalf("stale %v", stale)
	}
	noErr(t, "a stale org keeps its grant", o.put("a1", o.teamA.ID, 1))
	wantQuota(t, "unknown_org drops the grant", o.put("b1", o.teamB.ID, 1))
	if _, ok := o.freeze(t, true, "org-a"); ok {
		t.Fatal("a stale org was reported again")
	}
	if r, ok := o.freeze(t, false, "org-b"); !ok || r.Seq != b.Seq+1 {
		t.Fatalf("org-b's next report %+v %v", r, ok)
	}
	list, err := o.d.StaleReports(o.ctx)
	if err != nil || len(list) != 1 || list[0] != (drive.StaleReport{Org: "org-a", Seq: a.Seq, Stale: a.Seq + 5}) {
		t.Fatalf("stale list %+v %v", list, err)
	}
	if err := o.d.AdvanceReportSeq(o.ctx, "org-a", a.Seq+4); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("advanced below KyIdentity's sequence: %v", err)
	}
	noErr(t, "advance", o.d.AdvanceReportSeq(o.ctx, "org-a", a.Seq+5))
	wantWaiting(t, "an advanced org asks again", o.put("a1", o.teamA.ID, 1))
	if r, ok := o.freeze(t, false, "org-a"); !ok || r.Seq != a.Seq+6 {
		t.Fatalf("org-a after advance %+v %v", r, ok)
	}
	if n, err := drive.QueryInt(o.ctx, o.d, `SELECT COUNT(*) FROM drive_events WHERE action='platform.storage_seq_advanced' AND org_id IS NULL`); err != nil || n != 1 {
		t.Fatalf("%d advance events: %v", n, err)
	}
}

// A restored database counts reports from the backup's number and KyIdentity holds a newer one.
// AdvanceReportSeqs takes every org past it at once: the next report applies, and uploads work.
func TestPoolReportsAgainAfterARestore(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	held := map[string]int64{"org-a": 400, "org-b": 7} // KyIdentity's, from after the backup
	kyidentity := func(r drive.PoolReport) suitedir.StorageResult {
		if r.Seq <= held[r.OrgID] {
			return suitedir.StorageResult{OrgID: r.OrgID, Result: "stale", Seq: held[r.OrgID]}
		}
		held[r.OrgID] = r.Seq
		return okAnswer(r, 100)
	}
	a, _ := o.freeze(t, true, "org-a") // answered stale before the operator acts, org-b's isn't
	if stale := o.apply(t, kyidentity(a)); len(stale) != 1 {
		t.Fatalf("stale %v", stale)
	}
	if n, err := o.d.AdvanceReportSeqs(o.ctx); err != nil || n != 2 {
		t.Fatalf("advanced %d: %v", n, err)
	}
	for org, put := range map[string]func() error{
		"org-a": func() error { return o.put("a1", o.teamA.ID, 10) },
		"org-b": func() error { return o.put("b1", o.teamB.ID, 10) },
	} {
		if err := put(); err == nil {
			t.Errorf("%s: an upload on the backup's grant", org)
		}
		r, ok := o.freeze(t, false, org)
		if !ok {
			t.Fatalf("%s is not reported", org)
		}
		if stale := o.apply(t, kyidentity(r)); len(stale) != 0 {
			t.Errorf("%s: the next report is stale", org)
		}
		noErr(t, org+": an upload after the answer", put())
	}
}

// A write that uses half the grant makes the org due at the next fast pass; a reply to a
// changed poll row does too.
func TestPoolHalfGrantIsDue(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	r, _ := o.freeze(t, true, "org-a")
	o.freeze(t, true, "org-b")
	o.apply(t, okAnswer(r, 20))
	noErr(t, "below half", o.put("a1", o.teamA.ID, 9))
	if _, ok := o.freeze(t, false, "org-a"); ok {
		t.Fatal("due below half the grant")
	}
	noErr(t, "half", o.put("a1", o.teamA.ID, 1))
	if _, ok := o.freeze(t, false, "org-a"); !ok {
		t.Fatal("not due at half the grant")
	}
	if _, err := o.d.ApplyOrgs(o.ctx, []suitedir.Org{{ID: "org-b", Status: suitedir.OrgActive, Revision: 9, Enabled: true}}, 9); err != nil {
		t.Fatal(err)
	}
	if n, err := drive.QueryInt(o.ctx, o.d, `SELECT report_due FROM drive_orgs WHERE id='org-b'`); err != nil || n != 1 {
		t.Fatalf("a changed org is due %d: %v", n, err)
	}
}

// Two replicas (independent pools on one PostgreSQL database) race uploads with room for one: exactly one
// lands. With room for all, every one lands (serialization aborts are retried).
func TestPoolRacingReplicasKeepTheGrant(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	d2 := o.d // SQLite has one writer and multi mode requires PostgreSQL
	if testdb.Postgres() {
		var err error
		d2, err = drive.OpenMulti(o.ctx, testdb.Open(t, o.cfg), testdb.Key)
		noErr(t, "second replica", err)
	}
	race := func(n, size int) (landed int) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for i := range n {
			d := []*drive.Store{o.d, d2}[i%2]
			v := blob(t, o.root, strings.Repeat("y", size))
			wg.Go(func() {
				_, err := d.Publish(o.ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: fmt.Sprintf("race-%d-%d.bin", size, i)}, v, 0)
				errs <- err
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			switch {
			case err == nil:
				landed++
			case !errors.Is(err, drive.ErrQuota):
				t.Fatal(err)
			}
		}
		return landed
	}
	grant(t, o.db, "org-a", 9+60) // the fixture holds 9 bytes
	if landed := race(2, 60); landed != 1 {
		t.Fatalf("%d of 2 uploads landed with room for one", landed)
	}
	if landed := race(8, 60); landed != 0 {
		t.Fatalf("%d uploads landed in a full grant", landed)
	}
	grant(t, o.db, "org-a", 1<<30)
	if landed := race(20, 10); landed != 20 {
		t.Fatalf("%d of 20 uploads landed with room for all", landed)
	}
	// In an outage too, both check the one last ceiling, and a day after it both stop. The
	// report is frozen by one replica and answered through the other.
	r, ok := o.freeze(t, true, "org-a")
	if !ok {
		t.Fatal("no report")
	}
	if _, err := d2.ApplyReports(o.ctx, []suitedir.StorageResult{okAnswer(r, 70)}); err != nil {
		t.Fatal(err)
	}
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	o.freeze(t, false, "org-a")
	o.answered(t, "org-a", 23*time.Hour)
	if landed := race(8, 61); landed != 1 {
		t.Fatalf("%d of 8 uploads landed in an outage with room for one", landed)
	}
	o.answered(t, "org-a", 25*time.Hour)
	for i, d := range []*drive.Store{o.d, d2} {
		_, err := d.Publish(o.ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: fmt.Sprintf("late-%d.bin", i)}, blob(t, o.root, "z"), 0)
		wantWaiting(t, "25 hours after the last answer", err)
	}
}

// Every path that adds file bytes ends in fits: publishTX adds versions, startUpload
// reserves sessions, and nothing adds removed viewing copies (D10).
func TestOnlyFitsAddsBytes(t *testing.T) {
	t.Parallel()
	files, err := os.ReadDir(".")
	noErr(t, "read dir", err)
	re := regexp.MustCompile(`INSERT INTO drive_(versions|upload_sessions|view_copies)\b`)
	found := map[string]int{}
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		src, err := os.ReadFile(f.Name())
		noErr(t, "read", err)
		for _, m := range re.FindAllString(string(src), -1) {
			found[f.Name()+" "+m]++
		}
	}
	want := map[string]int{"store.go INSERT INTO drive_versions": 1, "uploads.go INSERT INTO drive_upload_sessions": 1}
	if fmt.Sprint(found) != fmt.Sprint(want) {
		t.Fatalf("byte-adding inserts %v, want %v: a new one must call fits", found, want)
	}
}

// One org that cannot be reported (an exhausted sequence) does not stop the others: its
// error comes back beside their reports.
func TestPoolOneBadOrgDoesNotStarveTheRest(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	if _, err := o.db.Exec(`INSERT INTO drive_orgs(id,status,report_seq) VALUES('org-0','active',9223372036854775807)`); err != nil {
		t.Fatal(err)
	}
	reports, _, err := o.d.BeginReports(o.ctx, true, "")
	if err == nil || !strings.Contains(err.Error(), "org-0") {
		t.Fatalf("no error for the unreportable org: %v", err)
	}
	if len(reports) != 2 || reports[0].OrgID != "org-a" || reports[1].OrgID != "org-b" {
		t.Fatalf("reports %+v", reports)
	}
}

// Over the pool KyIdentity answers ok with no grant (ceiling = used): growth is refused, a
// move still passes. An answer outside its report's bounds drops the grant rather than
// leaving the report unanswered.
func TestPoolDowngradeThroughAnAnswer(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "a1")
	noErr(t, "My files", err)
	f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Name: "mine.txt"}, blob(t, o.root, "mine"), 0)
	noErr(t, "publish", err)
	r, _ := o.freeze(t, true, "org-a")
	o.apply(t, okAnswer(r, 0))
	wantQuota(t, "upload with a zero grant", o.put("a1", o.teamA.ID, 1))
	_, err = o.d.MoveFile(o.ctx, "a1", f.ID, f.Revision, drive.Location{Workspace: o.teamA.ID, Name: "mine.txt"})
	noErr(t, "move with a zero grant", err)
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	r, ok := o.freeze(t, true, "org-a")
	if !ok {
		t.Fatal("a due org was not reported")
	}
	below := okAnswer(r, 0)
	below.CeilingBytes = r.UsedBytes - 1
	o.apply(t, below)
	if n := o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-a' AND grant_ceiling IS NULL AND report_inflight=0 AND report_due=1`); n != 1 {
		t.Fatal("an answer below usage left the report unanswered or kept a grant")
	}
	wantWaiting(t, "after a bad answer, due again", o.put("a1", o.teamA.ID, 1))
}

func (o *orgs) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	n, err := drive.QueryInt(o.ctx, o.d, q, args...)
	if err != nil {
		t.Fatal(q, err)
	}
	return n
}

// An unanswered report is retryable when the freeze blocks the write or the grant is
// missing or expired. A write above a confirmed ceiling is still a quota refusal.
func TestPoolRefreshingError(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	// First grant: 1000 bytes of headroom above current usage (0).
	r, ok := o.freeze(t, true, "org-a")
	if !ok {
		t.Fatal("initial report missing")
	}
	o.apply(t, okAnswer(r, 1000))

	// Use 500 bytes (crosses half-grant, marks report_due=1) then freeze the report so
	// report_inflight=1, report_used=500, grant_ceiling=1000.
	noErr(t, "half grant write", o.put("a1", o.teamA.ID, 500))
	if _, ok := o.freeze(t, false, "org-a"); !ok {
		t.Fatal("due report not frozen")
	}

	// Fits in the unexpired ceiling but exceeds the frozen report's usage.
	err := o.put("a1", o.teamA.ID, 500)
	if !errors.Is(err, drive.ErrPoolRefreshing) || errors.Is(err, drive.ErrQuota) {
		t.Fatalf("blocked only by inflight report: want ErrPoolRefreshing, got %v", err)
	}

	// Genuinely over ceiling (500 + 501 > 1000) while report_inflight=1: plain ErrQuota only.
	err = o.put("a1", o.teamA.ID, 501)
	if !errors.Is(err, drive.ErrQuota) || errors.Is(err, drive.ErrPoolRefreshing) {
		t.Fatalf("over ceiling while inflight: want plain ErrQuota, got %v", err)
	}

	if _, err := o.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()-1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	wantWaiting(t, "expired grant while the answer may still come", o.put("a1", o.teamA.ID, 1))

	// Unanswered for longer than a request takes: an outage, so the last ceiling counts again.
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_sent=report_sent-10 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	wantQuota(t, "over the ceiling in an outage", o.put("a1", o.teamA.ID, 501))
	noErr(t, "within the ceiling in an outage", o.put("a1", o.teamA.ID, 400))

	if _, err := o.db.Exec(`UPDATE drive_orgs SET grant_ceiling=NULL,grant_expires=unixepoch()+900 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	if err := o.put("a1", o.teamA.ID, 1); !errors.Is(err, drive.ErrPoolRefreshing) {
		t.Fatalf("missing grant while inflight: want ErrPoolRefreshing, got %v", err)
	}

	// Over ceiling with report_inflight=0: plain ErrQuota only.
	grant(t, o.db, "org-a", 600)
	err = o.put("a1", o.teamA.ID, 101)
	if !errors.Is(err, drive.ErrQuota) || errors.Is(err, drive.ErrPoolRefreshing) {
		t.Fatalf("over ceiling without inflight: want plain ErrQuota, got %v", err)
	}
}

func TestCompleteUploadWaitsForGrantWithoutRewritingBlob(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
	u, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "resume.bin", Size: 4}, 4)
	noErr(t, "start", err)
	_, err = o.d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, 4, strings.NewReader("data"))
	noErr(t, "append", err)
	o.answered(t, "org-a", drive.OrgsMaxAge)
	rep, ok := o.freeze(t, true, "org-a")
	if !ok {
		t.Fatal("no report")
	}
	var writes int
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	close(release)
	blobs := completionStartStore{Store: objects.Dir(o.root), started: func() {
		writes++
		if writes == 1 {
			started <- struct{}{}
		}
	}, release: release}
	done := make(chan error, 1)
	go func() {
		_, err := o.d.CompleteUpload(o.ctx, staging, blobs, "a1", u.ID)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("completion before writing a blob: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("completion did not write a blob")
	}
	select {
	case err := <-done:
		t.Fatalf("completion before the grant landed: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	o.apply(t, okAnswer(rep, u.Size))
	noErr(t, "complete", <-done)
	if writes != 1 {
		t.Fatalf("one completion wrote %d blobs", writes)
	}
}

func TestRetryPool(t *testing.T) {
	t.Parallel()
	// Retries ErrPoolRefreshing until it clears.
	attempts := 0
	err := drive.RetryPool(context.Background(), func() error {
		attempts++
		if attempts < 3 {
			return drive.ErrPoolRefreshing
		}
		return nil
	})
	if err != nil || attempts != 3 {
		t.Fatalf("retry until clear: attempts=%d err=%v", attempts, err)
	}

	// Plain ErrQuota fails immediately without retrying or sleeping.
	attempts = 0
	start := time.Now()
	err = drive.RetryPool(context.Background(), func() error {
		attempts++
		return drive.ErrQuota
	})
	if !errors.Is(err, drive.ErrQuota) || attempts != 1 || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("plain ErrQuota: attempts=%d elapsed=%v err=%v", attempts, time.Since(start), err)
	}

	// Respects context cancellation while waiting.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start = time.Now()
	err = drive.RetryPool(ctx, func() error { return drive.ErrPoolRefreshing })
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 250*time.Millisecond {
		t.Fatalf("cancelled retry: elapsed=%v err=%v", time.Since(start), err)
	}
}

// An open vault upload reserves its size in the org pool until it commits or ends, as it does
// in a single-tenant workspace quota, so open sessions cannot together pass the grant.
func TestPoolCountsOpenVaultUploads(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	r, _ := o.freeze(t, true, "org-a")
	o.apply(t, okAnswer(r, 20))
	for _, q := range []string{
		`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a','pool-vault','pool-log',1,'h')`,
		`INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires) VALUES('pool-up','org-a','pool-vault','f',1,'a1','d','{}',15,unixepoch()+3600)`,
	} {
		if _, err := o.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	wantQuota(t, "past the grant with a session open", o.put("a1", o.teamA.ID, 10))
	if _, err := o.db.Exec(`DELETE FROM drive_vault_uploads WHERE id='pool-up'`); err != nil {
		t.Fatal(err)
	}
	noErr(t, "after the session ends", o.put("a1", o.teamA.ID, 10))
}

func TestPoolReconcilesUploadReservations(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
	r, ok := o.freeze(t, true, "org-a")
	if !ok {
		t.Fatal("no initial report")
	}
	o.apply(t, okAnswer(r, 1000))
	if _, ok := o.freeze(t, true, "org-a"); ok {
		t.Fatal("unchanged usage with a fresh grant did not stay idle")
	}
	u, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "reserve.bin", Size: 4}, 4)
	noErr(t, "start", err)
	if _, ok := o.freeze(t, false, "org-a"); ok {
		t.Fatal("sub-threshold reservation reported before reconciliation")
	}
	added, ok := o.freeze(t, true, "org-a")
	if !ok || added.UsedBytes != r.UsedBytes+4 {
		t.Fatalf("reconciliation missed the reservation: %+v", added)
	}
	o.apply(t, okAnswer(added, 0))
	noErr(t, "cancel", o.d.CancelUpload(o.ctx, staging, "a1", u.ID))
	u, err = o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "reuse.bin", Size: 4}, 4)
	noErr(t, "reuse cancelled reservation", err)
	_, err = o.db.Exec(`UPDATE drive_upload_sessions SET expires=0 WHERE id=?`, u.ID)
	noErr(t, "age session", err)
	if n, err := o.d.ExpireUploads(o.ctx, staging); n != 1 || err != nil {
		t.Fatalf("expire: %d, %v", n, err)
	}
	removed, ok := o.freeze(t, true, "org-a")
	if !ok || removed.UsedBytes != r.UsedBytes {
		t.Fatalf("reconciliation missed the release: %+v", removed)
	}
	o.apply(t, okAnswer(removed, 100))
	_, err = o.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()+? WHERE id='org-a'`, drive.GrantTTL/2)
	noErr(t, "age grant", err)
	if renew, ok := o.freeze(t, true, "org-a"); !ok || renew.UsedBytes != removed.UsedBytes {
		t.Fatalf("unchanged org near grant expiry was not renewed: %+v", renew)
	}
}

// When an outage ends, KyIdentity first answers the report frozen as it began. Its ceiling
// counts from what was stored then, so it can be below what is stored now. That is not a
// refusal of today's bytes: growth waits until the next report, due at once, is answered.
func TestPoolAnswerFromBeforeTheOutageIsNoRefusal(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	r, _ := o.freeze(t, true, "org-a")
	o.apply(t, okAnswer(r, 100))
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	old, _ := o.freeze(t, false, "org-a")
	o.answered(t, "org-a", 23*time.Hour)
	noErr(t, "stored in the outage", o.put("a1", o.teamA.ID, 60))
	wantQuota(t, "past the last ceiling in the outage", o.put("a1", o.teamA.ID, 41))
	o.apply(t, okAnswer(old, 30))
	wantWaiting(t, "after the old report's answer", o.put("a1", o.teamA.ID, 1))
	next, ok := o.freeze(t, false, "org-a")
	if !ok || next.UsedBytes < old.UsedBytes+60 {
		t.Fatalf("next report %+v, %v", next, ok)
	}
	wantWaiting(t, "while the next report is out", o.put("a1", o.teamA.ID, 1))
	o.apply(t, okAnswer(next, 5))
	noErr(t, "within the new ceiling", o.put("a1", o.teamA.ID, 5))
	wantQuota(t, "past the new ceiling", o.put("a1", o.teamA.ID, 1))
}

// The wait after an outage ends: with the next report's answer when that leaves no room, and,
// when KyIdentity is away again, once that report is out for longer than its request can take.
func TestPoolWaitAfterAnOutageEnds(t *testing.T) {
	t.Parallel()
	for _, answered := range []bool{true, false} {
		t.Run(fmt.Sprintf("answered=%v", answered), func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			r, _ := o.freeze(t, true, "org-a")
			o.apply(t, okAnswer(r, 60))
			if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
				t.Fatal(err)
			}
			old, _ := o.freeze(t, false, "org-a")
			o.answered(t, "org-a", 23*time.Hour)
			noErr(t, "to the last ceiling in the outage", o.put("a1", o.teamA.ID, 60))
			wantQuota(t, "a full ceiling in the outage", o.put("a1", o.teamA.ID, 1))
			o.apply(t, okAnswer(old, 0))
			wantWaiting(t, "after the old report's answer", o.put("a1", o.teamA.ID, 1))
			next, ok := o.freeze(t, false, "org-a")
			if !ok {
				t.Fatal("not due right after the outage")
			}
			if answered {
				o.apply(t, okAnswer(next, 0))
			} else if _, err := o.db.Exec(`UPDATE drive_orgs SET report_sent=report_sent-11 WHERE id='org-a'`); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				wantQuota(t, "once the wait is over", o.put("a1", o.teamA.ID, 1))
			}
		})
	}
}

// The database clock set back leaves a grant that expires further ahead than any answer makes
// it. Growth waits (503), it is not refused, and the next pass reports the org though nothing
// else is due. A report frozen before the step is answered with the same impossible time, so
// another follows it at once.
func TestPoolGrantFromAClockSetBackWaits(t *testing.T) {
	t.Parallel()
	for _, inflight := range []bool{false, true} {
		t.Run(fmt.Sprintf("inflight=%v", inflight), func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			r, _ := o.freeze(t, true, "org-a")
			o.apply(t, okAnswer(r, 100))
			o.exec(t, `UPDATE drive_orgs SET grant_expires=grant_expires+240 WHERE id='org-a'`)
			noErr(t, "a step of 4 minutes", o.put("a1", o.teamA.ID, 1))
			r, _ = o.freeze(t, true, "org-a") // nothing stored since the last report, below
			o.apply(t, okAnswer(r, 100))
			if inflight {
				o.exec(t, `UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`)
				r, _ = o.freeze(t, false, "org-a")
			}
			const step = 30 * 24 * 3600
			o.exec(t, `UPDATE drive_orgs SET grant_expires=grant_expires+?,report_sent=report_sent+? WHERE id='org-a'`, step, step)
			wantWaiting(t, "within the ceiling", o.put("a1", o.teamA.ID, 1))
			wantWaiting(t, "past the ceiling", o.put("a1", o.teamA.ID, 500))
			if inflight {
				o.apply(t, okAnswer(r, 100))
				wantWaiting(t, "after the answer to the old report", o.put("a1", o.teamA.ID, 1))
			}
			next, ok := o.freeze(t, !inflight, "org-a")
			if !ok || next.Seq == r.Seq {
				t.Fatalf("not reported again: %+v %v", next, ok)
			}
			o.apply(t, okAnswer(next, 100))
			noErr(t, "after the next answer", o.put("a1", o.teamA.ID, 100))
			wantQuota(t, "past the new ceiling", o.put("a1", o.teamA.ID, 1))
		})
	}
}

// A full ceiling in an outage is a refusal, but not at once: while a report is due, and for the
// first 10 seconds after it is sent, its answer may still raise the ceiling, so growth waits.
// After that it is refused for the rest of the outage, however often the report is sent again.
func TestPoolFullCeilingInAnOutage(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	r, _ := o.freeze(t, true, "org-a")
	o.apply(t, okAnswer(r, 60))
	noErr(t, "to the ceiling", o.put("a1", o.teamA.ID, 60)) // past half the grant: due
	o.answered(t, "org-a", 20*time.Minute)
	wantWaiting(t, "due and not sent", o.put("a1", o.teamA.ID, 1))
	sent, ok := o.freeze(t, false, "org-a")
	if !ok {
		t.Fatal("not reported")
	}
	wantWaiting(t, "just sent", o.put("a1", o.teamA.ID, 1))
	o.exec(t, `UPDATE drive_orgs SET report_sent=report_sent-11 WHERE id='org-a'`)
	for range 3 {
		wantQuota(t, "unanswered", o.put("a1", o.teamA.ID, 1))
		if again, _ := o.freeze(t, true, "org-a"); again.Seq != sent.Seq {
			t.Fatalf("a new report %+v while %+v is unanswered", again, sent)
		}
	}
	o.answered(t, "org-a", 23*time.Hour)
	wantQuota(t, "23 hours in", o.put("a1", o.teamA.ID, 1))
}

// A grant shorter than KyIdentity's usual 900 s ends the day of an outage as much sooner.
func TestPoolShortGrantInAnOutage(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	r, _ := o.freeze(t, true, "org-a")
	short := okAnswer(r, 100)
	short.TTLSeconds = 300
	o.apply(t, short)
	past := time.Duration(0)
	at := func(ago time.Duration) { // since the report it answers
		t.Helper()
		o.exec(t, `UPDATE drive_orgs SET grant_expires=grant_expires-?1,report_sent=report_sent-?1 WHERE id='org-a'`, int64((ago-past)/time.Second))
		past = ago
	}
	end := drive.OrgsMaxAge - (drive.GrantTTL-300)*time.Second // 10 minutes sooner
	at(end - time.Minute)
	noErr(t, "a minute before its end", o.put("a1", o.teamA.ID, 1))
	at(end + time.Minute)
	wantWaiting(t, "a minute after its end", o.put("a1", o.teamA.ID, 1))
}

// The editor's writes wait for a storage report too, but only as long as its gateway does.
func TestEditorWritesWaitForTheStorageReport(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	room, blob := strings.Repeat("c3", 16), strings.Repeat("a1", 24)
	g, used := historyFixture(t, o, []string{room}, []string{blob})
	root := objects.Dir(t.TempDir())
	for what, write := range map[string]func() error{
		"history": func() error { return o.d.ReserveVaultHistory(o.ctx, g, room, 4, time.Now) },
		"checkpoint": func() error {
			return o.d.WriteVaultCheckpoint(o.ctx, root, g, blob, 4, strings.NewReader("blob"), time.Now)
		},
	} {
		grant(t, o.db, g.Org, used+100)
		r, ok := o.freeze(t, true, g.Org)
		if !ok {
			t.Fatal("no report")
		}
		done := make(chan error, 1)
		go func() { done <- write() }()
		select {
		case err := <-done:
			t.Fatalf("%s did not wait: %v", what, err)
		case <-time.After(200 * time.Millisecond):
		}
		o.apply(t, okAnswer(r, 100))
		noErr(t, what, <-done)
	}
	if n := o.count(t, `SELECT history_pending FROM drive_vault_rooms WHERE room=?`, room); n != 4 {
		t.Fatalf("%d bytes of history reserved, want 4", n)
	}
	// Without an answer the refusal comes while the gateway still listens (scripts/vault-relay-authorize.mjs):
	// it gives a relay check 1.5 s and a checkpoint 15 s in all.
	if drive.HistoryPoolWait > time.Second || drive.CheckpointPoolWait > 5*time.Second {
		t.Fatalf("history waits %v and a checkpoint %v", drive.HistoryPoolWait, drive.CheckpointPoolWait)
	}
	if _, ok := o.freeze(t, true, g.Org); !ok {
		t.Fatal("no report")
	}
	other := strings.Repeat("a2", 24)
	o.exec(t, `INSERT INTO drive_vault_editor_blobs(blob,binding_id) VALUES(?,?)`, other, g.Binding)
	for _, c := range []struct {
		what  string
		limit time.Duration
		write func() error
	}{
		{"history", drive.HistoryPoolWait, func() error { return o.d.ReserveVaultHistory(o.ctx, g, room, 4, time.Now) }},
		{"a checkpoint", drive.CheckpointPoolWait, func() error {
			return o.d.WriteVaultCheckpoint(o.ctx, root, g, other, 4, strings.NewReader("blob"), time.Now)
		}},
	} {
		start := time.Now()
		wantWaiting(t, c.what+" without an answer", c.write())
		if d := time.Since(start); d < c.limit || d > c.limit+3*time.Second {
			t.Errorf("%s refused after %v, want %v", c.what, d, c.limit)
		}
	}
}
