package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// groupsDirectory is a KyIdentity that answers every /api/suite/groups call with no groups and
// records which replica (its client ID) asked for which org.
type groupsDirectory struct {
	mu    sync.Mutex
	calls [][2]string // client ID, org_id
}

func (g *groupsDirectory) snapshot() [][2]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// waitCalls waits for n calls, then a little longer, and returns every call seen.
func (g *groupsDirectory) waitCalls(t *testing.T, n int) [][2]string {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); len(g.snapshot()) < n; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d directory calls", len(g.snapshot()), n)
		}
	}
	time.Sleep(500 * time.Millisecond) // a pass that kept going, or a second replica, shows here
	return g.snapshot()
}

// One interval's suite group polling costs KyIdentity the same however many replicas run, and
// at most api.SuiteGroupsBudget calls however many orgs there are. When the polling replica
// fails, the next one carries on after the last org read: no org is read twice or skipped.
func TestSuiteGroupPollingScalesWithNeitherReplicasNorOrgs(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("replica election needs PostgreSQL")
	}
	electRetry = 100 * time.Millisecond
	for _, replicas := range []int{1, 3} {
		for _, orgs := range []int{1, 10, 100} {
			t.Run(fmt.Sprintf("replicas=%d/orgs=%d", replicas, orgs), func(t *testing.T) {
				dir := &groupsDirectory{}
				idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					id, _, _ := r.BasicAuth()
					if r.URL.Path != "/api/suite/groups" {
						http.NotFound(w, r)
						return
					}
					dir.mu.Lock()
					dir.calls = append(dir.calls, [2]string{id, r.URL.Query().Get("org_id")})
					dir.mu.Unlock()
					_, _ = w.Write([]byte(`{"groups":[]}`))
				}))
				t.Cleanup(idp.Close)

				t.Setenv("KY_DATA_DIR", t.TempDir())
				cfg, err := config.LoadFromEnv()
				if err != nil {
					t.Fatal(err)
				}
				db := testdb.Config(t)
				db.Tenancy, db.StaffOrg = "multi", "00000000-0000-0000-0000-000000000099"
				// The seeded staff org is one of the orgs.
				ids := []string{db.StaffOrg}
				for i := 1; i < orgs; i++ {
					ids = append(ids, fmt.Sprintf("10000000-0000-4000-8000-%012d", i))
				}
				ctx, cancel := context.WithCancel(t.Context())
				var done [][]chan struct{}
				t.Cleanup(func() {
					cancel()
					for _, d := range done {
						<-d[0]
					}
				})
				apps := make([]string, replicas)
				for r := range replicas {
					c := db
					apps[r] = fmt.Sprintf("kydrive_poll_%d", r)
					c.DSN += "&application_name=" + apps[r]
					st, err := store.Open(t.Context(), c, testdb.Key)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { st.Close() })
					if r == 0 {
						var list []suitedir.Org
						for _, id := range ids[1:] {
							list = append(list, suitedir.Org{ID: id, Status: suitedir.OrgActive, Revision: 1, Enabled: true})
						}
						if _, err := st.Drive().ApplyOrgs(ctx, list, 1); err != nil {
							t.Fatal(err)
						}
						if err := st.Settings().SetSetting(ctx, "orgs_fresh_until", "99999999999"); err != nil {
							t.Fatal(err)
						}
					}
					rc := *cfg
					rc.Database = c
					rc.SSO.Enabled, rc.SSO.KySignOnIssuer = true, idp.URL
					rc.SSO.KySignOnClientID, rc.SSO.KySignOnSecret = fmt.Sprintf("replica-%d", r), "secret"
					done = append(done, startJobs(ctx, st, api.NewServer(&rc, st).RunSuiteGroups))
				}

				per := min(orgs, api.SuiteGroupsBudget)
				calls := dir.waitCalls(t, per)
				if len(calls) != per {
					t.Fatalf("%d directory calls in one interval, want %d", len(calls), per)
				}
				leader := calls[0][0]
				for _, c := range calls {
					if c[0] != leader {
						t.Fatalf("replicas %s and %s both polled", leader, c[0])
					}
				}
				var asked []string
				for _, c := range calls {
					asked = append(asked, c[1])
				}
				if !slices.Equal(asked, ids[:per]) {
					t.Fatalf("first pass asked %v", asked)
				}
				if replicas == 1 || orgs <= api.SuiteGroupsBudget {
					return
				}

				// The polling replica's session dies; another takes over and reads the next orgs.
				var r int
				fmt.Sscanf(leader, "replica-%d", &r)
				raw := testdb.Open(t, db)
				if _, err := raw.ExecContext(ctx, `SELECT pg_terminate_backend(l.pid) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.application_name=? AND l.locktype='advisory' AND l.classid=3 AND l.granted`, apps[r]); err != nil {
					t.Fatal(err)
				}
				calls = dir.waitCalls(t, 2*per)
				if len(calls) != 2*per {
					t.Fatalf("%d directory calls over two passes, want %d", len(calls), 2*per)
				}
				asked = asked[:0]
				for _, c := range calls[per:] {
					if c[0] == leader || c[0] != calls[per][0] {
						t.Fatalf("second pass by %s after %s failed", c[0], leader)
					}
					asked = append(asked, c[1])
				}
				if !slices.Equal(asked, ids[per:2*per]) {
					t.Fatalf("second pass asked %v, want the next %d orgs", asked, per)
				}
			})
		}
	}
}
