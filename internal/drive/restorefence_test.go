package drive_test

import (
	"context"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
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
