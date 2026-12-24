package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

type groupCall struct{ replica, since, cursor, generation string }

func readGroupCall(t *testing.T, calls <-chan groupCall) groupCall {
	t.Helper()
	select {
	case c := <-calls:
		return c
	case <-time.After(20 * time.Second):
		t.Fatal("no suite group request")
		return groupCall{}
	}
}

// A hosted drive makes no folders for KyIdentity's groups and doesn't ask for them; a self-hosted
// one does.
func TestOnlySelfHostedFollowsGroups(t *testing.T) {
	for _, tenancy := range []string{"single", "multi"} {
		t.Run(tenancy, func(t *testing.T) {
			calls := make(chan string, 10)
			idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- r.URL.Path
				_, _ = w.Write([]byte(`{"groups":[],"restore_generation":"epoch"}`))
			}))
			t.Cleanup(idp.Close)
			t.Setenv("KY_DATA_DIR", t.TempDir())
			cfg, err := config.LoadFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			cfg.Database = testdb.Config(t)
			if cfg.Database.Tenancy = tenancy; tenancy == "multi" {
				cfg.Database.StaffOrg = "00000000-0000-0000-0000-000000000099"
			}
			cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer = true, idp.URL
			cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = "drive", "secret"
			st, err := store.Open(t.Context(), cfg.Database, testdb.Key)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { suiteGroupsJob(st, api.NewServer(cfg, st))(ctx); close(done) }()
			if tenancy == "single" {
				if got := <-calls; got != "/api/suite/groups" {
					t.Error("unexpected request", got)
				}
			} else {
				<-done // at once: nothing to wait for
			}
			cancel()
			<-done
			if tenancy == "multi" && len(calls) != 0 {
				t.Error("a hosted drive asked for", <-calls)
			}
		})
	}
}

// The elected poller makes one request per page. Killing its PostgreSQL lock session
// hands the next poller the stored position and restore generation, not a new scan.
func TestSuiteGroupPollingScalesWithNeitherReplicasNorOrgs(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("replica election needs PostgreSQL")
	}
	oldRetry := electRetry
	electRetry = 100 * time.Millisecond
	t.Cleanup(func() { electRetry = oldRetry })
	for _, replicas := range []int{1, 3} {
		for _, orgs := range []int{1, 100} {
			t.Run(fmt.Sprintf("replicas=%d/orgs=%d", replicas, orgs), func(t *testing.T) {
				calls := make(chan groupCall, 500)
				const staff = "00000000-0000-0000-0000-000000000099"
				idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/api/suite/groups" {
						http.NotFound(w, r)
						return
					}
					q := r.URL.Query()
					if q.Has("org_id") || q.Has("since") == q.Has("cursor") {
						t.Error("not a bulk groups request:", q)
						w.WriteHeader(400)
						return
					}
					id, _, _ := r.BasicAuth()
					calls <- groupCall{id, q.Get("since"), q.Get("cursor"), q.Get("restore_generation")}
					switch q.Get("cursor") {
					case "":
						fmt.Fprintf(w, `{"groups":[{"org_id":%q,"id":"one","name":"One","slug":"one","state":"active","members":[],"revision":1}],"next":"1.one","restore_generation":"epoch"}`, staff)
					case "1.one":
						fmt.Fprintf(w, `{"groups":[{"org_id":%q,"id":"two","name":"Two","slug":"two","state":"active","members":[],"revision":2}],"restore_generation":"epoch"}`, staff)
					default:
						_, _ = w.Write([]byte(`{"groups":[],"restore_generation":"epoch"}`))
					}
				}))
				t.Cleanup(idp.Close)

				t.Setenv("KY_DATA_DIR", t.TempDir())
				cfg, err := config.LoadFromEnv()
				if err != nil {
					t.Fatal(err)
				}
				db := testdb.Config(t)
				db.Tenancy, db.StaffOrg = "multi", staff
				// The seeded staff org is one of the orgs.
				ids := []string{db.StaffOrg}
				for i := 1; i < orgs; i++ {
					ids = append(ids, fmt.Sprintf("10000000-0000-4000-8000-%012d", i))
				}
				ctx, cancel := context.WithCancel(t.Context())
				var done [][]chan struct{}
				var stores []store.Store
				t.Cleanup(func() {
					cancel()
					for _, d := range done {
						<-d[0]
					}
					for _, st := range stores {
						_ = st.Close()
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
					stores = append(stores, st)
					if r == 0 {
						var list []suitedir.Org
						for _, id := range ids[1:] {
							list = append(list, suitedir.Org{ID: id, Status: suitedir.OrgActive, Revision: 1, Enabled: true})
						}
						if _, err := st.Drive().ApplyOrgs(ctx, list, 1); err != nil {
							t.Fatal(err)
						}
						if err := st.Settings().SetSetting(ctx, "orgs_fresh_until", strconv.FormatInt(time.Now().Add(drive.OrgsMaxAge).Unix(), 10)); err != nil {
							t.Fatal(err)
						}
					}
					rc := *cfg
					rc.Database = c
					rc.SSO.Enabled, rc.SSO.KySignOnIssuer = true, idp.URL
					rc.SSO.KySignOnClientID, rc.SSO.KySignOnSecret = fmt.Sprintf("replica-%d", r), "secret"
					done = append(done, startJobs(ctx, st, api.NewServer(&rc, st).RunSuiteGroups))
				}

				first := readGroupCall(t, calls)
				leader := first.replica
				if first != (groupCall{replica: leader, since: "0"}) {
					t.Fatalf("first request: %+v", first)
				}
				if second := readGroupCall(t, calls); second != (groupCall{replica: leader, cursor: "1.one", generation: "epoch"}) {
					t.Fatalf("second request: %+v", second)
				}
				select {
				case c := <-calls:
					t.Fatalf("extra request for two pages: %+v", c)
				case <-time.After(500 * time.Millisecond):
				}
				if replicas == 1 {
					return
				}
				var r int
				if _, err := fmt.Sscanf(leader, "replica-%d", &r); err != nil {
					t.Fatal(err)
				}
				raw := testdb.Open(t, db)
				var stopped bool
				if err := raw.QueryRowContext(ctx, `SELECT pg_terminate_backend(l.pid) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.application_name=? AND l.locktype='advisory' AND l.classid=3 AND l.granted`, apps[r]).Scan(&stopped); err != nil || !stopped {
					t.Fatalf("end elected test backend: %v, %v", stopped, err)
				}
				takeover := readGroupCall(t, calls)
				if takeover.replica == leader || takeover.cursor != "2.two" || takeover.generation != "epoch" || takeover.since != "" {
					t.Fatalf("takeover request: %+v (old leader %s)", takeover, leader)
				}
			})
		}
	}
}
