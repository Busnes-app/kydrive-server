package drive_test

import (
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A release goes with the person it was for, and 90 days after its end with its reason.
func TestVaultReleasesAreRemoved(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	team := uuid.NewString()
	o.exec(t, `INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES(?,'Team',1048576,'org-a')`, team)
	now, day, hour := time.Now().UnixMilli(), (24 * time.Hour).Milliseconds(), time.Hour.Milliseconds()
	ids := map[string]string{}
	for _, r := range []struct {
		name, user   string
		until, ended int64
	}{
		{"open", "a2", now + day, 0},
		{"ended just under 90 days ago", "a2", now - 89*day, now - 90*day + hour},
		{"ended just over 90 days ago", "a2", now - 89*day, now - 90*day - hour},
		{"ran out just under 90 days ago", "a2", now - 90*day + hour, 0},
		{"ran out just over 90 days ago", "a2", now - 90*day - hour, 0},
		{"the erased person's", "a1", now + day, 0},
	} {
		ids[r.name] = uuid.NewString()
		id := plantVault(t, o.db, "org-a", team, [2]string{"a2", vault.Manager}, [2]string{"a1", vault.Manager})
		o.exec(t, `INSERT INTO drive_vault_releases(org_id,vault_id,release_id,user_id,staff,confirmed_by,reason,restored,feed_restored,opened,until,ended) VALUES('org-a',?,?,?,'s','b','why',1,1,1,?,?)`, id, ids[r.name], r.user, r.until, r.ended)
	}
	expect := func(when string, kept ...string) {
		t.Helper()
		for _, name := range kept {
			if o.count(t, `SELECT COUNT(*) FROM drive_vault_releases WHERE release_id=?`, ids[name]) != 1 {
				t.Errorf("%s: %q is gone", when, name)
			}
		}
		if n := o.count(t, `SELECT COUNT(*) FROM drive_vault_releases`); n != len(kept) {
			t.Errorf("%s: %d releases, want %d", when, n, len(kept))
		}
	}
	noErr(t, "sweep", o.d.SweepVaultReleases(o.ctx))
	expect("swept", "open", "ended just under 90 days ago", "ran out just under 90 days ago", "the erased person's")
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	expect("erased", "open", "ended just under 90 days ago", "ran out just under 90 days ago")
}
