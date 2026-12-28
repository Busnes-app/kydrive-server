package drive_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// A purged org whose storage was confirmed empty is not looked at on every pass: every six hours,
// a minute's worth a pass when the storage is slow, until it was found empty after its storage date. A failed
// look is repeated without holding up the others, and a restart looks at every org anew.
func TestConfirmedOrgsAreRecheckedNowAndThen(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	const orgs = 1000
	start := time.Unix(1_800_000_000, 0)
	clock := start
	due := start.Add(32 * 24 * time.Hour)
	for i := range orgs {
		o.exec(t, `INSERT INTO drive_orgs(id,status,home_region,purged,purged_at,storage_erasure_due) VALUES(?,'deleted','e2e-1',1,?,?)`,
			fmt.Sprintf("gone-%04d", i), start.UnixMilli(), due.Unix())
	}
	var takes time.Duration
	looks := map[string]int{}
	failing := ""
	storage := fakeStorage{
		hide: func(_ context.Context, org string) (bool, error) {
			t.Errorf("%s was hidden again", org)
			return true, nil
		},
		empty: func(ctx context.Context, org string) (bool, error) {
			if end, ok := ctx.Deadline(); !ok || time.Until(end) > time.Minute {
				t.Errorf("a look without a limit of a minute: %v", end)
			}
			clock = clock.Add(takes)
			looks[org]++
			if org == failing {
				return false, errors.New("s3 list: timeout")
			}
			return true, nil
		}}
	watch := func(d *drive.Store) {
		d.SetClock(func() time.Time { return clock })
		d.SetObjectStorage(storage, 32*24*time.Hour)
	}
	watch(o.d)
	pass := func(want int) {
		t.Helper()
		clear(looks)
		_, err := o.d.PurgeOrgs(o.ctx)
		if (err != nil) != (looks[failing] > 0) {
			t.Fatalf("the pass: %v", err)
		}
		if len(looks) != want {
			t.Fatalf("%d orgs looked at, want %d", len(looks), want)
		}
	}
	pass(orgs)
	clock = clock.Add(time.Minute)
	pass(0)
	clock = start.Add(6 * time.Hour)
	failing = "gone-0000"
	pass(orgs)
	pass(1) // the failed one alone
	failing = ""
	pass(1)
	pass(0)

	// Slow storage: a pass ends after a minute, and the next ones go on where it stopped, though
	// the first org fails every time.
	clock = clock.Add(6 * time.Hour)
	takes, failing = time.Second, "gone-0000"
	seen := map[string]bool{}
	for range 20 {
		before := clock
		clear(looks)
		_, _ = o.d.PurgeOrgs(o.ctx)
		if took := clock.Sub(before); took > time.Minute+2*time.Second {
			t.Fatalf("a pass took %s", took)
		}
		for org := range looks {
			seen[org] = true
		}
	}
	if len(seen) != orgs {
		t.Fatalf("%d of %d orgs looked at in 20 slow passes", len(seen), orgs)
	}
	takes, failing = 0, ""

	// The last look is after the date, and then none; but one that failed goes on until it succeeds.
	clock, failing = due.Add(time.Hour), "gone-0000"
	pass(orgs)
	clock = due.Add(72 * time.Hour)
	pass(1)
	failing = ""
	pass(1)
	clock = clock.Add(72 * time.Hour)
	pass(0)
	o.exec(t, `UPDATE drive_orgs SET storage_erasure_due=? WHERE id='gone-0000'`, clock.Unix()-1) // another replica dated it anew
	pass(1)
	pass(0)
	o.exec(t, `UPDATE drive_orgs SET storage_erasure_due=? WHERE id='gone-0000'`, due.Unix())
	restarted, err := drive.OpenMulti(o.ctx, o.db, testdb.Key)
	noErr(t, "restart", err)
	o.d = restarted
	watch(o.d)
	pass(orgs)
	if n := o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id LIKE 'gone-%' AND storage_erasure_due=?`, due.Unix()); n != orgs {
		t.Fatalf("%d dates kept, want %d", n, orgs)
	}
}
