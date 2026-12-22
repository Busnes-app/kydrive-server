package drive_test

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// BeginReports freezes a page of orgs in one transaction: every candidate, in ID order, 500
// a call, each report frozen once and sent again unchanged while unanswered.
func TestBeginReportsFreezesPages(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=0`); err != nil { // org-a and org-b hold answered grants
		t.Fatal(err)
	}
	var values []string
	for i := range 1201 {
		values = append(values, fmt.Sprintf("('org-x%04d','active')", i))
	}
	if _, err := o.db.Exec(`INSERT INTO drive_orgs(id,status) VALUES ` + strings.Join(values, ",")); err != nil { // new rows start due
		t.Fatal(err)
	}
	var all []drive.PoolReport
	for after := ""; ; {
		reports, err := o.d.BeginReports(o.ctx, false, after)
		if err != nil {
			t.Fatal(err)
		}
		if len(reports) > 500 {
			t.Fatalf("%d reports in one call", len(reports))
		}
		all = append(all, reports...)
		if len(reports) < 500 {
			break
		}
		after = reports[len(reports)-1].OrgID
	}
	if len(all) != 1201 {
		t.Fatalf("%d reports, want 1201", len(all))
	}
	for i, r := range all {
		if want := fmt.Sprintf("org-x%04d", i); r.OrgID != want || r.Seq != 1 || r.UsedBytes != 0 || r.WantBytes != 1<<30 || r.Sent == 0 {
			t.Fatalf("report %d: %+v, want %s frozen once", i, r, want)
		}
	}
	var inflight int
	if err := o.db.QueryRow(`SELECT COUNT(*) FROM drive_orgs WHERE id LIKE 'org-x%' AND report_inflight=1 AND report_due=0 AND report_seq=1`).Scan(&inflight); err != nil || inflight != 1201 {
		t.Fatalf("%d frozen rows: %v", inflight, err)
	}
	again, err := o.d.BeginReports(o.ctx, false, "")
	if err != nil || len(again) != 500 {
		t.Fatalf("resend: %d, %v", len(again), err)
	}
	for i, r := range again {
		if r != all[i] {
			t.Fatalf("an unanswered report changed: %+v, was %+v", r, all[i])
		}
	}
}

// The grouped usage BeginReports reads is orgBytes for every org.
func TestReportUsageIsOrgBytes(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	noErr(t, "put", o.put("a1", o.teamA.ID, 1000))
	noErr(t, "put", o.put("b1", o.teamB.ID, 70))
	if _, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "reserved.bin", Size: 4096}, 4096); err != nil {
		t.Fatal(err)
	}
	if _, err := o.db.Exec(`INSERT INTO drive_orgs(id,status) VALUES('org-empty','active')`); err != nil {
		t.Fatal(err)
	}
	usages, err := drive.OrgUsages(o.ctx, o.d)
	if err != nil {
		t.Fatal(err)
	}
	for _, org := range []string{"org-a", "org-b", "org-empty", drive.TestStaffOrg} {
		want, err := drive.OrgBytes(o.ctx, o.d, org)
		if err != nil {
			t.Fatal(err)
		}
		if usages[org] != want {
			t.Errorf("%s: grouped %d, orgBytes %d", org, usages[org], want)
		}
	}
	if usages["org-a"] <= 1000 {
		t.Fatalf("org-a's reservation is not counted: %d", usages["org-a"])
	}
	// A page's read is limited to its orgs and gives each the same sum.
	page, err := drive.OrgUsages(o.ctx, o.d, "org-a", "org-empty")
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page["org-a"] != usages["org-a"] || page["org-empty"] != 0 {
		t.Fatalf("page read %v, full read %v", page, usages)
	}
}

// holdOrg begins a quota writer on org that adds 500 bytes holding only the org's quota lock,
// as lockWorkspaceQuotaScope's writers do, or (row) only its drive_orgs row. poolFits holds both.
func holdOrg(t *testing.T, o *orgs, org string, row bool) *sql.Tx {
	t.Helper()
	writer, err := o.db.BeginTx(o.ctx, nil)
	noErr(t, "writer", err)
	t.Cleanup(func() { _ = writer.Rollback() })
	if !row {
		if _, err := writer.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, org); err != nil {
			t.Fatal(err)
		}
	}
	if row {
		if _, err := writer.Exec(`SELECT id FROM drive_orgs WHERE id=? FOR SHARE`, org); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Exec(`INSERT INTO drive_org_usage_buckets(org_id,bucket,bytes) VALUES(?,63,500) ON CONFLICT(org_id,bucket) DO UPDATE SET bytes=drive_org_usage_buckets.bytes+500`, org); err != nil {
		t.Fatal(err)
	}
	return writer
}

type beginResult struct {
	reports []drive.PoolReport
	err     error
}

func beginReports(o *orgs) <-chan beginResult {
	done := make(chan beginResult, 1)
	go func() {
		reports, err := o.d.BeginReports(o.ctx, false, "")
		done <- beginResult{reports, err}
	}()
	return done
}

// dueOnly leaves exactly orgs due, every other org answered.
func dueOnly(t *testing.T, o *orgs, orgs ...string) {
	t.Helper()
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=0`); err != nil {
		t.Fatal(err)
	}
	for _, org := range orgs {
		if _, err := o.db.Exec(`INSERT INTO drive_orgs(id,status,report_due) VALUES(?,'active',1) ON CONFLICT(id) DO UPDATE SET report_due=1`, org); err != nil {
			t.Fatal(err)
		}
	}
}

// A page never waits while it holds other orgs' locks: an org whose quota lock or row a writer
// holds is left out of the page, the rest are frozen and their locks released at once, and the
// busy org is frozen on its own once its writer commits, counting what that writer added. The
// reports still come in org ID order.
func TestBatchFreezeSkipsABusyOrg(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("quota locks are PostgreSQL advisory locks")
	}
	for _, row := range []bool{false, true} {
		t.Run(map[bool]string{false: "quota lock", true: "row lock"}[row], func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			dueOnly(t, o, "org-a", "org-b", "org-c")
			before, err := drive.OrgBytes(o.ctx, o.d, "org-b")
			noErr(t, "bytes", err)
			writer := holdOrg(t, o, "org-b", row)
			done := beginReports(o)
			// org-a's page commits while org-b's writer still runs.
			deadline := time.Now().Add(2 * time.Second)
			for {
				var frozen int
				noErr(t, "org-a", o.db.QueryRow(`SELECT report_inflight FROM drive_orgs WHERE id='org-a'`).Scan(&frozen))
				if frozen == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("org-a was not frozen while org-b's writer ran")
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Nothing holds org-a's quota lock while org-b is waited for.
			other, err := o.db.BeginTx(o.ctx, nil)
			noErr(t, "other", err)
			var free bool
			noErr(t, "try org-a", other.QueryRow(`SELECT pg_try_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, "org-a").Scan(&free))
			noErr(t, "release", other.Rollback())
			if !free {
				t.Fatal("org-a's quota lock is held while org-b is waited for")
			}
			select {
			case r := <-done:
				t.Fatalf("returned before org-b's writer committed: %+v %v", r.reports, r.err)
			default:
			}
			noErr(t, "commit", writer.Commit())
			r := <-done
			if r.err != nil || len(r.reports) != 3 || r.reports[0].OrgID != "org-a" || r.reports[1].OrgID != "org-b" || r.reports[2].OrgID != "org-c" || r.reports[1].UsedBytes != before+500 {
				t.Fatalf("reports %+v (%v), want org-a, org-b with %d bytes, then org-c", r.reports, r.err, before+500)
			}
		})
	}
	// Writers one after another, each briefly holding the lock, never starve the report: its
	// wait queues behind the writer holding the lock, not behind the writers after it.
	t.Run("a stream of writers", func(t *testing.T) {
		t.Parallel()
		o := poolOrgs(t)
		dueOnly(t, o, "org-b")
		stop := make(chan struct{})
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-stop:
					return
				default:
				}
				tx, err := o.db.BeginTx(o.ctx, nil)
				if err != nil {
					return
				}
				_, _ = tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, "org-b")
				time.Sleep(50 * time.Millisecond)
				_ = tx.Commit()
			}
		}()
		time.Sleep(100 * time.Millisecond)
		reports, err := o.d.BeginReports(o.ctx, false, "")
		close(stop)
		<-stopped
		if err != nil || len(reports) != 1 || reports[0].OrgID != "org-b" {
			t.Fatalf("reports %+v (%v), want org-b", reports, err)
		}
	})
}

// Busy orgs are waited for within one cap per call. Those still busy are returned as BusyOrgs,
// apart from failures, untouched: still due, they are reported on the next pass.
func TestBusyOrgsWaitWithinTheCap(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("quota locks are PostgreSQL advisory locks")
	}
	o := poolOrgs(t)
	busy := []string{"org-b", "org-c", "org-d", "org-e"}
	dueOnly(t, o, append([]string{"org-a"}, busy...)...)
	var writers []*sql.Tx
	for i, org := range busy {
		writers = append(writers, holdOrg(t, o, org, i%2 == 1))
	}
	start := time.Now()
	reports, err := o.d.BeginReports(o.ctx, false, "")
	took := time.Since(start)
	if took > drive.BusyBudget+1500*time.Millisecond {
		t.Fatalf("waited %v on busy orgs, cap %v", took, drive.BusyBudget)
	}
	var left drive.BusyOrgs
	if !errors.As(err, &left) || !slices.Equal(left, busy) {
		t.Fatalf("error %v, want busy %v", err, busy)
	}
	if len(reports) != 1 || reports[0].OrgID != "org-a" {
		t.Fatalf("reports %+v, want org-a", reports)
	}
	var untouched int
	noErr(t, "untouched", o.db.QueryRow(`SELECT COUNT(*) FROM drive_orgs WHERE id IN ('org-b','org-c','org-d','org-e') AND report_due=1 AND report_inflight=0`).Scan(&untouched))
	if untouched != len(busy) {
		t.Fatalf("%d busy orgs left due, want %d", untouched, len(busy))
	}
	for _, w := range writers {
		noErr(t, "commit", w.Commit())
	}
	reports, err = o.d.BeginReports(o.ctx, false, "")
	if err != nil || len(reports) != 5 {
		t.Fatalf("next pass: %+v (%v), want org-a resent and the four busy orgs", reports, err)
	}
	for i, r := range reports {
		if want := append([]string{"org-a"}, busy...)[i]; r.OrgID != want || (i > 0 && r.UsedBytes < 500) {
			t.Fatalf("report %d: %+v, want %s with its writer's bytes", i, r, want)
		}
	}
}

// A page whose batched statement fails is frozen an org at a time, so the healthy orgs are
// still reported.
func TestFailedPageFallsBackPerOrg(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("statement-level trigger")
	}
	o := poolOrgs(t)
	dueOnly(t, o, "org-a", "org-b", "org-c")
	for _, q := range []string{
		`CREATE FUNCTION refuse_batch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF (SELECT COUNT(*) FROM changed) > 1 THEN RAISE EXCEPTION 'one org at a time'; END IF; RETURN NULL; END $$`,
		`CREATE TRIGGER refuse_batch AFTER UPDATE ON drive_orgs REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION refuse_batch()`,
	} {
		if _, err := o.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	reports, err := o.d.BeginReports(o.ctx, false, "")
	if err != nil || len(reports) != 3 || reports[0].OrgID != "org-a" || reports[2].OrgID != "org-c" {
		t.Fatalf("reports %+v (%v), want org-a, org-b and org-c", reports, err)
	}
	var frozen int
	noErr(t, "frozen", o.db.QueryRow(`SELECT COUNT(*) FROM drive_orgs WHERE id IN ('org-a','org-b','org-c') AND report_inflight=1 AND report_seq=1`).Scan(&frozen))
	if frozen != 3 {
		t.Fatalf("%d orgs frozen, want 3", frozen)
	}
}
