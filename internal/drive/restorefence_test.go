package drive_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// While a bulk restore holds the fence, the live cell carries out no member erasure or org
// purge and hides no unresolved write; once its lease lapses, all three resume.
func TestRestoreFenceHoldsLiveErasures(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	var hidden int
	o.d.SetObjectStorage(fakeStorage{key: func(context.Context, string) (bool, error) { hidden++; return false, nil }}, 35*24*time.Hour)
	fence := func(expires time.Time) {
		o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			drive.RestoreFenceSetting, drive.RestoreFence{Holder: "restore-1", Expires: expires}.String())
	}
	fence(time.Now().Add(time.Hour))
	o.exec(t, `UPDATE drive_orgs SET status='deleted',home_region='e2e-1' WHERE id='org-b'`)
	noErr(t, "record", o.d.RecordPendingWrite(o.ctx, "cells/e2e-1/orgs/org-a/blobs/copy", time.Now().Add(-time.Hour)))
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	noErr(t, "reconcile", o.d.ReconcileWrites(o.ctx))
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 1 || o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-b' AND purged=1`) != 0 || hidden != 0 {
		t.Fatal("the live cell erased, purged or reconciled under the fence")
	}
	fence(time.Now().Add(-time.Second)) // the lease lapsed
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	noErr(t, "reconcile", o.d.ReconcileWrites(o.ctx))
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 || o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-b' AND purged=1`) != 1 || hidden != 1 {
		t.Fatal("the live cell did not resume after the lease lapsed")
	}
}

// A bulk restore that begins while an erasure or an org purge is between two transactions stops it
// there. Once the lease lapses, both go on.
func TestRestoreFenceStopsARunningPurge(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, still, left string
		run               func(*orgs) error
	}{
		{"erasure", `SELECT COUNT(*) FROM users WHERE id='a1'`, `SELECT COUNT(*) FROM drive_files f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE p.owner='a1'`,
			func(o *orgs) error { _, err := o.d.EraseMembers(o.ctx); return err }},
		{"org purge", `SELECT COUNT(*) FROM drive_orgs WHERE id='org-a' AND purged=0`, `SELECT COUNT(*) FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE w.org_id='org-a'`,
			func(o *orgs) error { _, err := o.d.PurgeOrgs(o.ctx); return err }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, _, _, _, _ := eraseFixture(t)
			if c.name == "org purge" {
				o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-a'`)
			}
			fence := func(expires time.Time) {
				o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
					drive.RestoreFenceSetting, drive.RestoreFence{Holder: "restore-1", Expires: expires}.String())
			}
			var left int
			o.d.SetPauseHook(func(string) {
				if left == 0 {
					fence(time.Now().Add(time.Hour))
					left = o.count(t, c.left)
				}
			})
			noErr(t, "begin", c.run(o))
			if left == 0 || o.count(t, c.left) != left || o.count(t, c.still) != 1 {
				t.Fatalf("%d files when the restore began, %d after", left, o.count(t, c.left))
			}
			o.d.SetPauseHook(nil)
			fence(time.Now().Add(-time.Second))
			noErr(t, "go on", c.run(o))
			if o.count(t, c.left) != 0 || o.count(t, c.still) != 0 {
				t.Fatal("it did not go on after the lease lapsed")
			}
		})
	}
}

// An org deleted while a bulk restore holds the fence is recorded at once: none of its
// accounts is served (an existing session's principal is refused), and only its purge waits.
// A database a restore superseded serves no org at all, the staff org included, and is not
// opened again.
func TestRestoreFenceBlocksDeletedAndSupersededOrgs(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	served := func(org string) bool {
		t.Helper()
		_, active, err := o.d.OrgActive(o.ctx, org)
		noErr(t, "org active", err)
		return active
	}
	principal := func(user string) bool {
		t.Helper()
		ok, err := o.d.ActivePrincipal(o.ctx, user)
		noErr(t, "principal", err)
		return ok
	}
	if !served("org-b") || !principal("b1") || !served("org-a") {
		t.Fatal("the fixture's orgs are not served")
	}
	setFence := func(f drive.RestoreFence) {
		o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			drive.RestoreFenceSetting, f.String())
	}
	setFence(drive.RestoreFence{Holder: "restore-1", Expires: time.Now().Add(time.Hour)})
	_, err := o.d.ApplyOrgs(o.ctx, []suitedir.Org{{ID: "org-b", HomeRegion: "", Status: suitedir.OrgDeleted, Revision: 1 << 40}}, 1<<40)
	noErr(t, "apply", err)
	if served("org-b") || principal("b1") || !served("org-a") {
		t.Fatal("an org deleted under the fence is still served, or another org stopped")
	}
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-b' AND status='deleted' AND purged=0`) != 1 {
		t.Fatal("the deletion was not recorded, or the purge did not wait for the fence")
	}
	setFence(drive.RestoreFence{Holder: "restore-1", Expires: time.Now().Add(time.Hour), Imported: true})
	if served("org-a") || principal("a1") || served(o.d.LocalOrg()) {
		t.Fatal("a superseded database still serves an org")
	}
	if _, err := drive.OpenMulti(o.ctx, o.db, testKey); err == nil {
		t.Fatal("a superseded database was opened")
	}
}

// While a restore's replay is under way no customer org is served, even on a fresh mirror;
// the ApplyOrgs that makes the mirror fresh at the feed's head ends the replay.
func TestRestoreReplayHoldsCustomerOrgs(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	served := func(org string) bool {
		t.Helper()
		_, active, err := o.d.OrgActive(o.ctx, org)
		noErr(t, "org active", err)
		return active
	}
	o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)`, drive.RestoreReplaySetting, "1")
	if _, replaying, err := o.d.RestoreReplay(o.ctx); err != nil || !replaying || served("org-a") || !served(o.d.LocalOrg()) {
		t.Fatal("a customer org is served during a restore's replay, or the staff org is not")
	}
	_, err := o.d.ApplyOrgPage(o.ctx, nil, 1)
	noErr(t, "page", err)
	if served("org-a") {
		t.Fatal("a page before the feed's head ended the replay")
	}
	_, err = o.d.ApplyOrgs(o.ctx, nil, 1)
	noErr(t, "head", err)
	if _, replaying, _ := o.d.RestoreReplay(o.ctx); replaying || !served("org-a") {
		t.Fatal("reaching the feed's head did not end the replay")
	}
}

// A restore fence that cannot be parsed may be one that marks the database superseded, so
// startup refuses it and says what to do; a well-formed fence still held opens as before.
func TestOpenRefusesAnUnreadableRestoreFence(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	setFence := func(v string) {
		o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			drive.RestoreFenceSetting, v)
	}
	for _, bad := range []string{"restore-1 imported", "restore-1 soon held", "restore-1 1 imported extra", "restore-1 123 imported "} {
		setFence(bad)
		_, err := drive.OpenMulti(o.ctx, o.db, testKey)
		if err == nil || !strings.Contains(err.Error(), "is malformed") || !strings.Contains(err.Error(), "serve the restored one") {
			t.Fatalf("fence %q: open = %v, want a refusal that says what to do", bad, err)
		}
	}
	setFence(drive.RestoreFence{Holder: "restore-1", Expires: time.Now().Add(time.Hour)}.String())
	if _, err := drive.OpenMulti(o.ctx, o.db, testKey); err != nil {
		t.Fatalf("a held fence: %v", err)
	}
}

// The fence that startup reads (ParseRestoreFence) and the one every request checks
// (orgServing) are one definition: written after startup, each value serves an org exactly
// when startup would open the database.
func TestRestoreFenceDefinitionsAgree(t *testing.T) {
	t.Parallel()
	fenceDefinitionsAgree(t, poolOrgs(t))
}

// A collation on server_settings.value that ignores case, or spaces and punctuation, changes
// neither answer: the SQL compares bytewise.
func TestRestoreFenceIgnoresTheCollation(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite compares server_settings.value bytewise unless a query says otherwise")
	}
	for name, locale := range map[string]string{"caseless": "und-u-ks-level2", "spaceless": "und-u-ka-shifted"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			o.exec(t, `CREATE COLLATION fence_`+name+` (provider = icu, locale = '`+locale+`', deterministic = false)`)
			o.exec(t, `ALTER TABLE server_settings ALTER COLUMN value TYPE TEXT COLLATE fence_`+name)
			// Pooled connections cached plans for the column's old type: start them afresh.
			o.db.SetMaxIdleConns(0)
			o.db.SetMaxIdleConns(2)
			fenceDefinitionsAgree(t, o)
		})
	}
}

func fenceDefinitionsAgree(t *testing.T, o *orgs) {
	t.Helper()
	values := []string{
		"", "restore-1 123 held", "restore-1 123 imported", "4f9c1d2e-8a7b-4c3d-9e0f-1a2b3c4d5e6f 1797933466000 held",
		"restore-1 123 imported ", "restore-1 123 held ", " restore-1 123 held", "restore-1  123 held", "restore-1 123  held",
		"restore-1\t123 held", "restore-1 123 held\n", "restore-1 123 imported\n", "Restore-1 123 held", "restore-1 123 HELD",
		"restore-1 123 Held", "restore-1 12a held", "restore-1 -1 held", "restore-1 +1 held", "restore-1 0 held",
		"restore-1 123456789012345678 held", "restore-1 1234567890123456789 held", "restore-1 held", "123 held", "held",
		"restore-1 123 held extra", "restore-1 123 heldx", "restore-1 123 xheld", "restore_1 123 held", "restore%1 123 held",
		"restore-1 1_3 held", " 123 held", "restore-1  held", "a 1 held", "- 0 held", "r\u00e9 1 held", "restore-1 123 imported held", "restore-1 1 2 held",
	}
	for _, v := range values {
		o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
			drive.RestoreFenceSetting, v)
		f, err := drive.ParseRestoreFence(v)
		serves := err == nil && !f.Imported
		_, active, err := o.d.OrgActive(o.ctx, "org-a")
		noErr(t, "org active", err)
		_, openErr := drive.OpenMulti(o.ctx, o.db, testKey)
		if active != serves || (openErr == nil) != serves {
			t.Errorf("fence %q: request check serves %v, startup opens %v (%v), want both %v", v, active, openErr == nil, openErr, serves)
		}
	}
}
