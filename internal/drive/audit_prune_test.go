package drive_test

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// Records go by age, over several batches, except the events of the newest second and a request to close an account,
// which stays a year.
func TestPruneAuditByAge(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := o.db.ExecContext(o.ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM drive_events`)
	exec(`DELETE FROM audit_records`)
	cutoff := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	add := func(name string, at time.Time) {
		t.Helper()
		exec(`INSERT INTO audit_records(user_id,action,created_at,org_id) VALUES('a1',?,?,'org-a')`, name, at)
		exec(`INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,'a1',?,'',?,'org-a')`, name+at.Format(time.RFC3339Nano), name, at.Format(time.RFC3339Nano))
	}
	const old = 1100 // three batches
	for i := range old {
		add("old", cutoff.Add(-time.Second-time.Duration(i)*time.Millisecond))
	}
	add("at", cutoff)
	add("later", cutoff.Add(1500*time.Millisecond))
	add("whole", cutoff.Add(time.Second)) // the same second, and its text sorts after the later one
	exec(`INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES('close','staff','account.close_required','account=a1','2026-01-01T00:00:00Z','org-a')`)

	const day = 24 * time.Hour
	if n, err := o.d.PruneAudit(o.ctx, cutoff.Add(day+500*time.Microsecond), day); err != nil || n != 2*old {
		t.Fatalf("removed %d, %v", n, err)
	}
	if got := strs(t, o.db, `SELECT action FROM audit_records ORDER BY action`); !slices.Equal(got, []string{"at", "later", "whole"}) {
		t.Fatal("audit records left: ", got)
	}
	if got := strs(t, o.db, `SELECT action FROM drive_events ORDER BY action`); !slices.Equal(got, []string{"account.close_required", "at", "later", "whole"}) {
		t.Fatal("events left: ", got)
	}

	// Long after, only the newest second is left, and a second pass finds nothing.
	for _, want := range []int64{5, 0} {
		if n, err := o.d.PruneAudit(o.ctx, cutoff.AddDate(1, 0, 0), day); err != nil || n != want {
			t.Fatalf("removed %d, want %d, %v", n, want, err)
		}
	}
	if got := fmt.Sprint(strs(t, o.db, `SELECT action FROM drive_events ORDER BY action`)); got != "[later whole]" {
		t.Fatal("events left: ", got)
	}
}

// A request to close an account stays a year, or as long as the other records when their period is longer.
func TestPruneAuditKeepsCloseRequestsAYear(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	year := time.Date(2025, 12, 31, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	add := func(id, action string, at time.Time) {
		t.Helper()
		if _, err := o.db.ExecContext(o.ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,'staff',?,'account=a1',?,'org-a')`, id, action, at.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		keep time.Duration
		want string
	}{
		{"a day", day, "[close-at close-new close-within now]"},
		{"two years", 2 * 365 * day, "[close-at close-new close-older close-within now other-new other-old]"},
	} {
		if _, err := o.db.ExecContext(o.ctx, `DELETE FROM drive_events`); err != nil {
			t.Fatal(err)
		}
		add("close-ancient", "account.close_required", now.AddDate(-3, 0, 0))
		add("close-older", "account.close_required", year.Add(-time.Second))
		add("close-at", "account.close_required", year)
		add("close-within", "account.close_required", year.Add(time.Second))
		add("close-new", "account.close_required", now.Add(-2*day))
		add("other-old", "file.create", year.Add(time.Second))
		add("other-new", "file.create", now.Add(-2*day))
		add("now", "file.create", now)
		if _, err := o.d.PruneAudit(o.ctx, now, c.keep); err != nil {
			t.Fatal(c.name, err)
		}
		if got := fmt.Sprint(strs(t, o.db, `SELECT id FROM drive_events ORDER BY id`)); got != c.want {
			t.Fatalf("kept %s: left %s, want %s", c.name, got, c.want)
		}
	}

	// The newest event stays whatever its age, a request too.
	if _, err := o.db.ExecContext(o.ctx, `DELETE FROM drive_events`); err != nil {
		t.Fatal(err)
	}
	add("close-last", "account.close_required", now.AddDate(-3, 0, 0))
	if n, err := o.d.PruneAudit(o.ctx, now, day); err != nil || n != 0 {
		t.Fatalf("removed %d, %v", n, err)
	}
}
