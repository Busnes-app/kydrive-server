package drive_test

import (
	"fmt"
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

// A page freezes only after each org's in-flight quota writer commits (the org's quota lock),
// so a frozen report counts what that writer added, as the one-org freeze did.
func TestBatchFreezeWaitsForAQuotaWriter(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("quota locks are PostgreSQL advisory locks")
	}
	o := poolOrgs(t)
	before, err := drive.OrgBytes(o.ctx, o.d, "org-a")
	noErr(t, "bytes", err)
	if _, err := o.db.Exec(`UPDATE drive_orgs SET report_due=CASE id WHEN 'org-a' THEN 1 ELSE 0 END`); err != nil {
		t.Fatal(err)
	}
	writer, err := o.db.BeginTx(o.ctx, nil)
	noErr(t, "writer", err)
	defer writer.Rollback()
	// As poolFits does: the org's quota lock, then the bytes it admits.
	if _, err := writer.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, "org-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(`INSERT INTO drive_org_usage_buckets(org_id,bucket,bytes) VALUES('org-a',63,500) ON CONFLICT(org_id,bucket) DO UPDATE SET bytes=drive_org_usage_buckets.bytes+500`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		reports []drive.PoolReport
		err     error
	}
	done := make(chan result, 1)
	go func() {
		reports, err := o.d.BeginReports(o.ctx, false, "")
		done <- result{reports, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("froze while the writer held the org's quota lock: %+v %v", r.reports, r.err)
	case <-time.After(500 * time.Millisecond):
	}
	noErr(t, "commit", writer.Commit())
	r := <-done
	if r.err != nil || len(r.reports) != 1 || r.reports[0].OrgID != "org-a" || r.reports[0].UsedBytes != before+500 {
		t.Fatalf("reports %+v (%v), want org-a with %d bytes", r.reports, r.err, before+500)
	}
}
