package drive_test

import (
	"context"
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
		reports, next, err := o.d.BeginReports(o.ctx, false, after)
		if err != nil {
			t.Fatal(err)
		}
		if len(reports) > 500 {
			t.Fatalf("%d reports in one call", len(reports))
		}
		all = append(all, reports...)
		if next == "" {
			break
		}
		if next != reports[len(reports)-1].OrgID {
			t.Fatalf("next %q after a whole batch, want its last org %q", next, reports[len(reports)-1].OrgID)
		}
		after = next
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
	again, _, err := o.d.BeginReports(o.ctx, false, "")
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

// The PostgreSQL tests below share one database with every parallel test, and advisory locks
// are per database, so each uses org IDs of its own; they wait on lock state (pg_locks,
// pg_blocking_pids), not on a clock.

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
	// Each kind of writer has its own bucket, so two writers on one org never wait for each other.
	bucket := 63
	if row {
		bucket = 62
	}
	if _, err := writer.Exec(`INSERT INTO drive_org_usage_buckets(org_id,bucket,bytes) VALUES(?,?,500) ON CONFLICT(org_id,bucket) DO UPDATE SET bytes=drive_org_usage_buckets.bytes+500`, org, bucket); err != nil {
		t.Fatal(err)
	}
	return writer
}

// backend is tx's server process.
func backend(t *testing.T, tx *sql.Tx) int {
	t.Helper()
	var pid int
	noErr(t, "pid", tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid))
	return pid
}

// until polls the database until cond holds, failing after a generous minute: the tests'
// bounds are measured, never this.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

// blockedBy reports whether some backend waits for a lock pid holds.
func blockedBy(t *testing.T, o *orgs, pid int) bool {
	t.Helper()
	var blocked bool
	noErr(t, "blocked", o.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked))
	return blocked
}

// quotaHeld reports whether any backend holds org's quota advisory lock.
func quotaHeld(t *testing.T, o *orgs, org string) bool {
	t.Helper()
	var held bool
	noErr(t, "quota held", o.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_locks l, (SELECT hashtextextended('kydrive quota org '||?,0) k) h
WHERE l.locktype='advisory' AND l.granted AND l.objsubid=1 AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())
AND l.classid::bigint=((h.k>>32)&4294967295) AND l.objid::bigint=(h.k&4294967295))`, org).Scan(&held))
	return held
}

type beginResult struct {
	reports []drive.PoolReport
	err     error
	took    time.Duration
}

func beginReportsCtx(ctx context.Context, o *orgs) <-chan beginResult {
	done := make(chan beginResult, 1)
	go func() {
		start := time.Now()
		reports, _, err := o.d.BeginReports(ctx, false, "")
		done <- beginResult{reports, err, time.Since(start)}
	}()
	return done
}

func beginReports(o *orgs) <-chan beginResult { return beginReportsCtx(o.ctx, o) }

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

func ids(reports []drive.PoolReport) []string {
	var out []string
	for _, r := range reports {
		out = append(out, r.OrgID)
	}
	return out
}

func pgOnly(t *testing.T) {
	t.Helper()
	if !testdb.Postgres() {
		t.Skip("quota locks are PostgreSQL advisory locks")
	}
}

// A page never waits while it holds other orgs' locks: an org whose quota lock or row a writer
// holds is left out of the page, the rest are frozen and their locks released at once, and the
// busy org is frozen on its own once its writer commits, counting what that writer added. The
// reports still come in org ID order.
func TestBatchFreezeSkipsABusyOrg(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	for _, row := range []bool{false, true} {
		name := map[bool]string{false: "quota lock", true: "row lock"}[row]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			p := map[bool]string{false: "skipq-", true: "skipr-"}[row]
			a, b, c := p+"a", p+"b", p+"c"
			dueOnly(t, o, a, b, c)
			before, err := drive.OrgBytes(o.ctx, o.d, b)
			noErr(t, "bytes", err)
			writer := holdOrg(t, o, b, row)
			done := beginReports(o)
			// The page has committed once b's own freeze waits for its writer.
			until(t, "b's freeze waits for its writer", func() bool { return blockedBy(t, o, backend(t, writer)) })
			var frozen int
			noErr(t, "a", o.db.QueryRow(`SELECT report_inflight FROM drive_orgs WHERE id=?`, a).Scan(&frozen))
			if frozen != 1 || quotaHeld(t, o, a) || quotaHeld(t, o, c) {
				t.Fatalf("while b is waited for: a frozen %d, a's quota lock held %v, c's %v", frozen, quotaHeld(t, o, a), quotaHeld(t, o, c))
			}
			select {
			case r := <-done:
				t.Fatalf("returned before b's writer committed: %+v %v", r.reports, r.err)
			default:
			}
			noErr(t, "commit", writer.Commit())
			r := <-done
			if r.err != nil || !slices.Equal(ids(r.reports), []string{a, b, c}) || r.reports[1].UsedBytes != before+500 {
				t.Fatalf("reports %+v (%v), want a, b with %d bytes, then c", r.reports, r.err, before+500)
			}
		})
	}
	// Writers one after another, each briefly holding the lock, never starve the report: its
	// wait queues behind the writer holding the lock, not behind the writers after it.
	t.Run("a stream of writers", func(t *testing.T) {
		t.Parallel()
		o := poolOrgs(t)
		dueOnly(t, o, "stream-b")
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
				_, _ = tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, "stream-b")
				time.Sleep(50 * time.Millisecond)
				_ = tx.Commit()
			}
		}()
		until(t, "a writer holds stream-b", func() bool { return quotaHeld(t, o, "stream-b") })
		reports, _, err := o.d.BeginReports(o.ctx, false, "")
		close(stop)
		<-stopped
		if err != nil || !slices.Equal(ids(reports), []string{"stream-b"}) {
			t.Fatalf("reports %+v (%v), want stream-b", reports, err)
		}
	})
}

// A statement in the page that waits anyway (a table lock taken by a migration, say) holds
// the page's quota locks for at most pageWait: the page rolls back, its locks are gone, and
// its orgs are frozen one at a time.
func TestPageDeadlineReleasesItsLocks(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	o := poolOrgs(t)
	dueOnly(t, o, "table-a", "table-b")
	locker, err := o.db.BeginTx(o.ctx, nil)
	noErr(t, "locker", err)
	defer locker.Rollback()
	if _, err := locker.Exec(`LOCK TABLE drive_vault_editor_blobs IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := beginReports(o)
	until(t, "the page waits for the table", func() bool { return blockedBy(t, o, backend(t, locker)) })
	waiting := time.Now()
	if !quotaHeld(t, o, "table-b") {
		t.Fatal("the waiting page does not hold table-b's quota lock")
	}
	// table-a's own freeze takes its lock next and waits for the table too; table-b's is free.
	until(t, "the page lets table-b's quota lock go", func() bool { return !quotaHeld(t, o, "table-b") })
	if held := time.Since(waiting); held > drive.PageWait+3*time.Second {
		t.Fatalf("the page held its quota locks %v after it began to wait, deadline %v", held, drive.PageWait)
	}
	noErr(t, "unlock", locker.Commit())
	r := <-done
	if r.err != nil || !slices.Equal(ids(r.reports), []string{"table-a", "table-b"}) {
		t.Fatalf("reports %+v (%v), want table-a and table-b", r.reports, r.err)
	}
	if quotaHeld(t, o, "table-a") || quotaHeld(t, o, "table-b") {
		t.Fatal("a quota lock outlived the call")
	}
	again, _, err := o.d.BeginReports(o.ctx, false, "")
	if err != nil || len(again) != 2 || again[0] != r.reports[0] || again[1] != r.reports[1] {
		t.Fatalf("after the deadline the pool answers %+v (%v), want the same reports", again, err)
	}
}

// A page slow for any other reason (no lock to time out) ends at pageWait too: the context
// deadline cancels the statement, the server rolls the page back, and its orgs are frozen one
// at a time on a working connection.
func TestSlowPageEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	o := poolOrgs(t)
	dueOnly(t, o, "slow-a", "slow-b")
	for _, q := range []string{
		`CREATE FUNCTION slow_batch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF (SELECT COUNT(*) FROM changed) > 1 THEN PERFORM pg_sleep(10); END IF; RETURN NULL; END $$`,
		`CREATE TRIGGER slow_batch AFTER UPDATE ON drive_orgs REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION slow_batch()`,
	} {
		if _, err := o.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	r := <-beginReports(o)
	if r.err != nil || !slices.Equal(ids(r.reports), []string{"slow-a", "slow-b"}) {
		t.Fatalf("reports %+v (%v), want slow-a and slow-b", r.reports, r.err)
	}
	if r.took > drive.PageWait+5*time.Second { // the statement sleeps 10 s
		t.Fatalf("a slow page took %v, deadline %v", r.took, drive.PageWait)
	}
	if quotaHeld(t, o, "slow-a") || quotaHeld(t, o, "slow-b") {
		t.Fatal("a quota lock outlived the call")
	}
	again, _, err := o.d.BeginReports(o.ctx, false, "")
	if err != nil || len(again) != 2 || again[0] != r.reports[0] || again[1] != r.reports[1] {
		t.Fatalf("after the deadline the pool answers %+v (%v), want the same reports", again, err)
	}
}

// One busy org's freeze ends within busyWait however many locks it waits for in turn: here
// its quota lock for most of that time, then its row.
func TestBusyOrgStaysWithinItsCap(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	o := poolOrgs(t)
	dueOnly(t, o, "twice-x")
	quota := holdOrg(t, o, "twice-x", false)
	row := holdOrg(t, o, "twice-x", true)
	done := beginReports(o)
	until(t, "the freeze waits for the quota lock", func() bool { return blockedBy(t, o, backend(t, quota)) })
	time.Sleep(drive.BusyWait * 3 / 4)
	noErr(t, "release the quota lock", quota.Rollback())
	r := <-done
	var busy drive.BusyOrgs
	if !errors.As(r.err, &busy) || !slices.Equal(busy, drive.BusyOrgs{"twice-x"}) || len(r.reports) != 0 {
		t.Fatalf("reports %+v (%v), want twice-x busy", r.reports, r.err)
	}
	if r.took > drive.BusyWait+2*time.Second {
		t.Fatalf("one org's freeze took %v, cap %v", r.took, drive.BusyWait)
	}
	noErr(t, "release the row", row.Rollback())
}

// Busy orgs are waited for within one cap per call. Those still busy are returned as BusyOrgs,
// apart from failures, untouched: still due, they are reported on the next pass. A cancelled
// call is a cancellation, never busy orgs.
func TestBusyOrgsWaitWithinTheCap(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	o := poolOrgs(t)
	busy := []string{"cap-b", "cap-c", "cap-d", "cap-e"}
	dueOnly(t, o, append([]string{"cap-a"}, busy...)...)
	var writers []*sql.Tx
	for i, org := range busy {
		writers = append(writers, holdOrg(t, o, org, i%2 == 1))
	}
	r := <-beginReports(o)
	if r.took > drive.BusyBudget+2*time.Second {
		t.Fatalf("waited %v on busy orgs, cap %v", r.took, drive.BusyBudget)
	}
	var left drive.BusyOrgs
	if !errors.As(r.err, &left) || !slices.Equal(left, busy) {
		t.Fatalf("error %v, want busy %v", r.err, busy)
	}
	if !slices.Equal(ids(r.reports), []string{"cap-a"}) {
		t.Fatalf("reports %+v, want cap-a", r.reports)
	}
	var untouched int
	noErr(t, "untouched", o.db.QueryRow(`SELECT COUNT(*) FROM drive_orgs WHERE id IN ('cap-b','cap-c','cap-d','cap-e') AND report_due=1 AND report_inflight=0`).Scan(&untouched))
	if untouched != len(busy) {
		t.Fatalf("%d busy orgs left due, want %d", untouched, len(busy))
	}

	ctx, cancel := context.WithCancel(o.ctx)
	done := beginReportsCtx(ctx, o)
	until(t, "the call waits for cap-b", func() bool { return blockedBy(t, o, backend(t, writers[0])) })
	cancel()
	r = <-done
	if !errors.Is(r.err, context.Canceled) || errors.As(r.err, &left) {
		t.Fatalf("a cancelled call answered %v", r.err)
	}

	for _, w := range writers {
		noErr(t, "commit", w.Commit())
	}
	reports, _, err := o.d.BeginReports(o.ctx, false, "")
	if err != nil || !slices.Equal(ids(reports), append([]string{"cap-a"}, busy...)) {
		t.Fatalf("next pass: %+v (%v), want cap-a resent and the four busy orgs", reports, err)
	}
	for _, r := range reports[1:] {
		if r.UsedBytes < 500 {
			t.Fatalf("%+v lacks its writer's bytes", r)
		}
	}
}

// Two calls at once, as two replicas' workers would make them, freeze each org once: both
// answer every org, with the same report.
func TestConcurrentBeginReports(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	o := poolOrgs(t)
	var orgs []string
	for i := range 250 {
		orgs = append(orgs, fmt.Sprintf("both-%03d", i))
	}
	dueOnly(t, o, orgs...)
	first, second := beginReports(o), beginReports(o)
	r1, r2 := <-first, <-second
	if r1.err != nil || r2.err != nil || len(r1.reports) != 250 || len(r2.reports) != 250 {
		t.Fatalf("calls answered %d (%v) and %d (%v), want 250 each", len(r1.reports), r1.err, len(r2.reports), r2.err)
	}
	for i := range r1.reports {
		if r1.reports[i] != r2.reports[i] || r1.reports[i].Seq != 1 {
			t.Fatalf("org %d: %+v and %+v, want one report frozen once", i, r1.reports[i], r2.reports[i])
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
	reports, _, err := o.d.BeginReports(o.ctx, false, "")
	if err != nil || len(reports) != 3 || reports[0].OrgID != "org-a" || reports[2].OrgID != "org-c" {
		t.Fatalf("reports %+v (%v), want org-a, org-b and org-c", reports, err)
	}
	var frozen int
	noErr(t, "frozen", o.db.QueryRow(`SELECT COUNT(*) FROM drive_orgs WHERE id IN ('org-a','org-b','org-c') AND report_inflight=1 AND report_seq=1`).Scan(&frozen))
	if frozen != 3 {
		t.Fatalf("%d orgs frozen, want 3", frozen)
	}
}

// slowCommit makes every commit that updated one of orgs' drive_orgs rows spend 10 s in COMMIT
// itself: a deferred constraint trigger sleeps there. The first such transaction's
// transaction_timeout is kept in the sequence commit_timeout (in ms; sequences ignore
// rollback), whose is_called is false until then.
func slowCommit(t *testing.T, o *orgs, orgs ...string) (drop func()) {
	t.Helper()
	in := "'" + strings.Join(orgs, "','") + "'"
	for _, q := range []string{
		`CREATE SEQUENCE commit_timeout`,
		`CREATE FUNCTION slow_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
IF NOT (SELECT is_called FROM commit_timeout) THEN
 PERFORM setval('commit_timeout', GREATEST(1, CAST(EXTRACT(epoch FROM CAST(COALESCE(current_setting('transaction_timeout', true), '0') AS interval))*1000 AS BIGINT)));
END IF;
PERFORM pg_sleep(10); RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER slow_commit AFTER UPDATE ON drive_orgs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.id IN (` + in + `)) EXECUTE FUNCTION slow_commit()`,
	} {
		noErr(t, q, func() error { _, err := o.db.Exec(q); return err }())
	}
	return func() {
		noErr(t, "drop slow_commit", func() error { _, err := o.db.Exec(`DROP TRIGGER slow_commit ON drive_orgs`); return err }())
	}
}

// commitTimeout is the transaction_timeout slowCommit saw first, in ms; 0 when it saw none.
func commitTimeout(t *testing.T, o *orgs) time.Duration {
	t.Helper()
	var ms int64
	var called bool
	noErr(t, "commit_timeout", o.db.QueryRow(`SELECT last_value,is_called FROM commit_timeout`).Scan(&ms, &called))
	if !called || ms == 1 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

func serverVersion(t *testing.T, o *orgs) int {
	t.Helper()
	var v int
	noErr(t, "version", o.db.QueryRow(`SELECT CAST(current_setting('server_version_num') AS INTEGER)`).Scan(&v))
	return v
}

// A page whose time runs out in COMMIT (a deferred trigger) ends at its deadline too: COMMIT
// runs under the context BeginTx was given, so pgx cancels it and the server rolls back. Each
// org's own freeze then ends the same way within busyWait, the call within pageWait and
// busyBudget, its quota locks go at once, and the next call answers fresh reports. Run with
// the server's transaction_timeout off, so the client's deadline alone is proved, and on, where
// the server has it (PostgreSQL 17 and later), which a page sets a little past pageWait.
func TestPageCommitEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	for _, server := range []bool{false, true} {
		t.Run(fmt.Sprintf("transaction_timeout=%v", server), func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			drive.SetTxTimeoutForTest(o.d, server)
			// Advisory lock keys are the database's, shared by every test schema in it.
			a, b := fmt.Sprintf("commit-a-%v", server), fmt.Sprintf("commit-b-%v", server)
			dueOnly(t, o, a, b)
			drop := slowCommit(t, o, a, b)
			r := <-beginReports(o)
			if bound := drive.PageWait + drive.BusyBudget + 2*time.Second; r.took > bound { // each commit sleeps 10 s
				t.Fatalf("the call took %v, bound %v", r.took, bound)
			}
			var busy drive.BusyOrgs
			if !errors.As(r.err, &busy) || !slices.Equal(busy, drive.BusyOrgs{a, b}) || len(r.reports) != 0 {
				t.Fatalf("reports %+v (%v), want both orgs busy", r.reports, r.err)
			}
			soon(t, "the quota locks go", func() bool { return !quotaHeld(t, o, a) && !quotaHeld(t, o, b) })
			if want := drive.PageWait + drive.TxGrace; server && serverVersion(t, o) >= 170000 {
				if got := commitTimeout(t, o); got != want {
					t.Fatalf("the page's transaction_timeout %v, want %v", got, want)
				}
			} else if got := commitTimeout(t, o); got != 0 {
				t.Fatalf("transaction_timeout %v while off", got)
			}
			drop()
			reports, _, err := o.d.BeginReports(o.ctx, false, "")
			if err != nil || !slices.Equal(ids(reports), []string{a, b}) || reports[0].Seq != 1 || reports[1].Seq != 1 {
				t.Fatalf("next call: %+v (%v), want both frozen once", reports, err)
			}
		})
	}
}

// One org's freeze whose time runs out in COMMIT ends within its own wait the same way, and
// sets its transaction_timeout a little past that wait.
func TestOrgCommitEndsAtItsDeadline(t *testing.T) {
	t.Parallel()
	pgOnly(t)
	for _, server := range []bool{false, true} {
		t.Run(fmt.Sprintf("transaction_timeout=%v", server), func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			drive.SetTxTimeoutForTest(o.d, server)
			a, b := fmt.Sprintf("solo-a-%v", server), fmt.Sprintf("solo-b-%v", server)
			dueOnly(t, o, a, b)
			drop := slowCommit(t, o, b)
			// b's writer keeps it out of the page; it is frozen on its own once the writer ends.
			writer := holdOrg(t, o, b, false)
			done := beginReports(o)
			until(t, "b's freeze waits for its writer", func() bool { return blockedBy(t, o, backend(t, writer)) })
			noErr(t, "end the writer", writer.Rollback())
			r := <-done
			if bound := drive.PageWait + drive.BusyWait + 2*time.Second; r.took > bound {
				t.Fatalf("the call took %v, bound %v", r.took, bound)
			}
			var busy drive.BusyOrgs
			if !errors.As(r.err, &busy) || !slices.Equal(busy, drive.BusyOrgs{b}) || !slices.Equal(ids(r.reports), []string{a}) {
				t.Fatalf("reports %+v (%v), want %s, and %s busy", r.reports, r.err, a, b)
			}
			soon(t, "b's quota lock goes", func() bool { return !quotaHeld(t, o, b) })
			if want := drive.BusyWait + drive.TxGrace; server && serverVersion(t, o) >= 170000 {
				if got := commitTimeout(t, o); got != want {
					t.Fatalf("the org's transaction_timeout %v, want %v", got, want)
				}
			} else if got := commitTimeout(t, o); got != 0 {
				t.Fatalf("transaction_timeout %v while off", got)
			}
			drop()
			reports, _, err := o.d.BeginReports(o.ctx, false, "")
			if err != nil || !slices.Equal(ids(reports), []string{a, b}) || reports[0] != r.reports[0] || reports[1].Seq != 1 {
				t.Fatalf("next call: %+v (%v), want a unchanged and b frozen once", reports, err)
			}
		})
	}
}

// soon polls the database for what must follow within a couple of seconds.
func soon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(2 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not soon: %s", what)
		}
	}
}

// A call tries at most PageAttempts pages, however many fail, and its next names the last org
// it tried, so a caller's next pass begins after it and the orgs past it get their turn.
func TestPageAttemptsAreCapped(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	dueOnly(t, o)
	var values []string
	for i := range 700 {
		values = append(values, fmt.Sprintf("('cap-x%04d','active')", i))
	}
	if _, err := o.db.Exec(`INSERT INTO drive_orgs(id,status) VALUES ` + strings.Join(values, ",")); err != nil { // new rows start due
		t.Fatal(err)
	}
	// None of the first 600 can be reported: each page fails every org, and freezes nothing.
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_seq=9223372036854775807 WHERE id LIKE 'cap-x%' AND id<'cap-x0600'`); err != nil {
		t.Fatal(err)
	}
	reports, next, err := o.d.BeginReports(o.ctx, false, "")
	last := fmt.Sprintf("cap-x%04d", drive.PageAttempts*100-1)
	if len(reports) != 0 || next != last || err == nil || !strings.Contains(err.Error(), "org "+last+":") || strings.Contains(err.Error(), fmt.Sprintf("cap-x%04d", drive.PageAttempts*100)) {
		t.Fatalf("first call: %d reports, next %q (%v), want none and next %q", len(reports), next, err, last)
	}
	reports, next, err = o.d.BeginReports(o.ctx, false, next)
	if next != "" || len(reports) != 100 || reports[0].OrgID != "cap-x0600" || err == nil {
		t.Fatalf("after %s: %d reports from %v, next %q (%v), want cap-x0600 on, then none left", last, len(reports), ids(reports[:min(1, len(reports))]), next, err)
	}
}
