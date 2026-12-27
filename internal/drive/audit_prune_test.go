package drive_test

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// Records go by age, over several batches, except the events of the newest second and a request to close an account.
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

	if n, err := o.d.PruneAudit(o.ctx, cutoff.Add(500*time.Microsecond)); err != nil || n != 2*old {
		t.Fatalf("removed %d, %v", n, err)
	}
	if got := strs(t, o.db, `SELECT action FROM audit_records ORDER BY action`); !slices.Equal(got, []string{"at", "later", "whole"}) {
		t.Fatal("audit records left: ", got)
	}
	if got := strs(t, o.db, `SELECT action FROM drive_events ORDER BY action`); !slices.Equal(got, []string{"account.close_required", "at", "later", "whole"}) {
		t.Fatal("events left: ", got)
	}

	// Long after, only the newest second and the request are left, and a second pass finds nothing.
	for _, want := range []int64{4, 0} {
		if n, err := o.d.PruneAudit(o.ctx, cutoff.AddDate(1, 0, 0)); err != nil || n != want {
			t.Fatalf("removed %d, want %d, %v", n, want, err)
		}
	}
	if got := fmt.Sprint(strs(t, o.db, `SELECT action FROM drive_events ORDER BY action`)); got != "[account.close_required later whole]" {
		t.Fatal("events left: ", got)
	}
}
