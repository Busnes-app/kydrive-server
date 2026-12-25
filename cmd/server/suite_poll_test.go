package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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

// groupsConfig is a server's config with KyIdentity at issuer. It does not come from the
// environment: the hosted build loads only multi, with its own issuers.
func groupsConfig(t *testing.T, tenancy, issuer string) *config.Config {
	t.Helper()
	cfg := &config.Config{Database: testdb.Config(t)}
	if cfg.Database.Tenancy = tenancy; tenancy == "multi" {
		cfg.Database.StaffOrg = "00000000-0000-0000-0000-000000000099"
	}
	cfg.Database.DataDir, cfg.Security.SessionSecret = t.TempDir(), strings.Repeat("s", 32)
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer = true, issuer
	cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = "drive", "secret"
	return cfg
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
			cfg := groupsConfig(t, tenancy, idp.URL)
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

// KyIdentity reports the groups of a hosted drive as archived. A folder one already has stays as
// it is, down to the last row, and is the same folder with the same people once groups are
// followed again, whether or not the archiving was read then.
func TestHostedKeepsAnArchivedGroupsFolder(t *testing.T) {
	const org = "10000000-0000-4000-8000-000000000001"
	var entry atomic.Pointer[suitedir.GroupChange]
	report := func(revision int64, state string) {
		members := []string{"sub-ann"}
		if state == suitedir.GroupArchived {
			members = []string{}
		}
		entry.Store(&suitedir.GroupChange{OrgID: org, Revision: revision, Group: suitedir.Group{ID: "family", Name: "Family", Slug: "family", State: state, Members: members}})
	}
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"groups": []suitedir.GroupChange{*entry.Load()}, "restore_generation": "epoch"})
	}))
	t.Cleanup(idp.Close)
	cfg := groupsConfig(t, "multi", idp.URL)
	st, err := store.Open(t.Context(), cfg.Database, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.Drive().ApplyOrgs(t.Context(), []suitedir.Org{{ID: org, Status: suitedir.OrgActive, Revision: 1, Enabled: true}}, 1); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"orgs_fresh_until": strconv.FormatInt(time.Now().Add(drive.OrgsMaxAge).Unix(), 10),
		"test_groups":      "on", // as if a hosted server followed them
	} {
		if err := st.Settings().SetSetting(t.Context(), key, value); err != nil {
			t.Fatal(err)
		}
	}
	ann, err := st.Users().ApplyDirectoryUser(t.Context(), &store.DirectoryUser{Provider: "kysignon", Subject: "sub-ann", Username: "ann", Email: "ann@local.test", Active: true, Revision: 1, OrgID: org})
	if err != nil {
		t.Fatal(err)
	}
	srv, raw := api.NewServer(cfg, st), testdb.Open(t, cfg.Database)
	// folder is the group's folder, when it was deleted, and how many people it has.
	folder := func() (id, deleted string, people int) {
		t.Helper()
		err := raw.QueryRow(`SELECT s.workspace,w.deleted_at,(SELECT COUNT(*) FROM group_members m WHERE m.group_id=s.grp) FROM drive_suite_groups s JOIN drive_workspaces w ON w.id=s.workspace WHERE s.kyid='family'`).Scan(&id, &deleted, &people)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		return id, deleted, people
	}
	follow := func(when string, done func() bool) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { srv.RunSuiteGroups(ctx); close(stopped) }()
		defer func() { cancel(); <-stopped }()
		for end := time.Now().Add(20 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(when)
			}
		}
	}
	live := func() bool { id, deleted, people := folder(); return id != "" && deleted == "" && people == 1 }
	contents := func() (out []string) {
		t.Helper()
		for _, table := range []string{"drive_suite_groups", "drive_suite_feed", "drive_suite_subjects", "groups", "group_members", "drive_grants", "drive_workspaces", "drive_workspace_vaults", "drive_vaults", "audit_records", "server_settings"} {
			rows, err := raw.Query(`SELECT * FROM ` + table)
			if err != nil {
				t.Fatal(table, err)
			}
			cols, err := rows.Columns()
			for err == nil && rows.Next() {
				row, at := make([]any, len(cols)), make([]any, len(cols))
				for i := range row {
					at[i] = &row[i]
				}
				err = rows.Scan(at...)
				out = append(out, fmt.Sprint(table, row))
			}
			if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
				t.Fatal(table, err)
			}
		}
		slices.Sort(out)
		return out
	}

	report(1, suitedir.GroupActive)
	follow("no folder for the group", live)
	first, _, _ := folder()
	if list, err := st.Drive().Workspaces(t.Context(), ann.ID, false); err != nil || len(list) != 1 || list[0].ID != first {
		t.Fatalf("the member's folders: %v %v", list, err)
	}

	report(2, suitedir.GroupArchived)
	before := contents()
	suiteGroupsJob(st, srv)(t.Context())
	if after := contents(); !slices.Equal(after, before) {
		t.Fatalf("a hosted drive changed the archived group's folder:\n%s\nwas\n%s", after, before)
	}

	report(3, suitedir.GroupActive)
	follow("the folder is gone", live)
	report(4, suitedir.GroupArchived)
	follow("the archiving wasn't read", func() bool { _, deleted, _ := folder(); return deleted != "" })
	report(5, suitedir.GroupActive)
	follow("the folder did not come back", live)
	if again, _, _ := folder(); again != first {
		t.Fatalf("another folder came back: %s, was %s", again, first)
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
