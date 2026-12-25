package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

const (
	feedOrgA = "10000000-0000-4000-8000-000000000001"
	feedOrgB = "10000000-0000-4000-8000-000000000002"
)

type groupResponse struct {
	Groups     []suitedir.GroupChange `json:"groups"`
	Next       string                 `json:"next,omitempty"`
	Generation string                 `json:"restore_generation,omitempty"`
}

func groupChange(org, id string, rev int64, subs ...string) suitedir.GroupChange {
	return suitedir.GroupChange{OrgID: org, Revision: rev, Group: suitedir.Group{
		ID: id, Name: "Team " + id, Slug: id, State: suitedir.GroupActive, Members: append([]string{}, subs...),
	}}
}

type feedRequest struct{ since, cursor, generation string }

func groupFeed(t *testing.T, f *fakeKySignOn) func(func(url.Values, http.ResponseWriter)) []feedRequest {
	t.Helper()
	var mu sync.Mutex
	var calls []feedRequest
	var reply func(url.Values, http.ResponseWriter)
	f.groupFeed = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		q := r.URL.Query()
		if q.Has("org_id") || q.Has("since") == q.Has("cursor") {
			t.Error("not a bulk groups request:", q)
			w.WriteHeader(400)
			return
		}
		calls = append(calls, feedRequest{q.Get("since"), q.Get("cursor"), q.Get("restore_generation")})
		reply(q, w)
	}
	return func(next func(url.Values, http.ResponseWriter)) []feedRequest {
		mu.Lock()
		defer mu.Unlock()
		reply = next
		return slices.Clone(calls)
	}
}

func feedReply(p groupResponse) func(url.Values, http.ResponseWriter) {
	if p.Groups == nil {
		p.Groups = []suitedir.GroupChange{}
	}
	return func(_ url.Values, w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(p) }
}

func feedWorkspace(t *testing.T, m *multiAPI, group string) string {
	t.Helper()
	var ws string
	if err := m.db.QueryRow(`SELECT workspace FROM drive_suite_groups WHERE kyid=?`, group).Scan(&ws); err != nil {
		t.Fatal(err)
	}
	return ws
}

func feedLogin(t *testing.T, m *multiAPI, f *fakeKySignOn, org, user string) string {
	t.Helper()
	f.org = org
	w := ssoLogin(t, m.srv, f, user, "feed-"+user)
	if c := sessionCookie(w); c == nil || !signedIn(t, m.srv, c) {
		t.Fatalf("sign-in for %s: %d %s", user, w.Code, w.Body)
	}
	u, err := m.st.Users().GetUserByUsername(t.Context(), user)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestBulkGroupsStagesBeforeOrgAndMemberExist(t *testing.T) {
	for _, eligibility := range []string{"missing", "suspended", "disabled"} {
		t.Run(eligibility, func(t *testing.T) {
			m, f := multiSSOWith(t, setupEmptyMultiServer(t))
			ctx := t.Context()
			d := m.st.Drive()
			m.exec(t, testGroups)
			mirror := func(status string, enabled bool, rev int64) {
				t.Helper()
				if _, err := d.ApplyOrgs(ctx, []suitedir.Org{{ID: feedOrgA, Status: status, Enabled: enabled, Revision: rev}}, rev); err != nil {
					t.Fatal(err)
				}
			}
			if eligibility != "missing" {
				status := suitedir.OrgActive
				if eligibility == "suspended" {
					status = suitedir.OrgSuspended
				}
				mirror(status, eligibility != "disabled", 1)
			}
			reply := groupFeed(t, f)
			reply(feedReply(groupResponse{Groups: []suitedir.GroupChange{groupChange(feedOrgA, "family", 1, "late", "removed", "erased")}}))
			syncGroups := func() { api.SyncSuiteGroupsForTest(m.srv, ctx) }
			syncGroups()
			if n := m.count(t, `SELECT COUNT(*) FROM drive_suite_groups WHERE kyid='family'`); n != 0 {
				t.Fatalf("ineligible org got %d groups", n)
			}
			mirror(suitedir.OrgActive, true, 2)
			reply(feedReply(groupResponse{}))
			syncGroups()
			ws := feedWorkspace(t, m, "family")
			if err := m.st.Users().EraseDirectoryUser(ctx, "erased", feedOrgA, 1); err != nil {
				t.Fatal(err)
			}
			if n := m.count(t, `SELECT COUNT(*) FROM drive_suite_subjects WHERE org_id=? AND subject='erased'`, feedOrgA); n != 0 {
				t.Fatalf("erasure left %d staged subjects", n)
			}
			late := feedLogin(t, m, f, feedOrgA, "late")
			syncGroups()
			if err := d.Authorize(ctx, late, ws, 2); err != nil {
				t.Fatalf("unchanged group omitted the late sign-in: %v", err)
			}
			// A fresh entry replaces the whole desired set before local processing runs.
			reply(feedReply(groupResponse{Groups: []suitedir.GroupChange{groupChange(feedOrgA, "family", 2, "erased")}}))
			syncGroups()
			removed := feedLogin(t, m, f, feedOrgA, "removed")
			f.org = feedOrgA
			if w := ssoLogin(t, m.srv, f, "erased", "erased"); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
				t.Fatalf("erased identity signed back in: %d", w.Code)
			}
			reply(feedReply(groupResponse{}))
			syncGroups()
			for _, id := range []string{late, removed} {
				if err := d.Authorize(ctx, id, ws, 1); err == nil {
					t.Fatalf("revoked membership reappeared for %s", id)
				}
			}
			if n := m.count(t, `SELECT COUNT(*) FROM drive_suite_subjects WHERE org_id=?`, feedOrgA); n != 0 {
				t.Fatalf("retained %d ineligible subjects", n)
			}
		})
	}
}

func TestBulkGroupsRescansAndOnlyExplicitlyArchives(t *testing.T) {
	m, f := multiSSOWith(t, setupEmptyMultiServer(t))
	ctx := t.Context()
	recordOrgs(t, m.st.Drive(), m.db, feedOrgA, feedOrgB)
	if err := m.st.Users().CreateUser(ctx, &store.User{ID: "staff", Username: "staff", Role: "admin", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	alice := feedLogin(t, m, f, feedOrgA, "alice")
	bob := feedLogin(t, m, f, feedOrgB, "bob")
	reply := groupFeed(t, f)
	reply(feedReply(groupResponse{Groups: []suitedir.GroupChange{
		groupChange(feedOrgA, "archive", 12, "alice", "bob"), groupChange(feedOrgA, "absent", 13, "alice", "future"),
	}}))
	api.SyncSuiteGroupsForTest(m.srv, ctx)
	archived := feedWorkspace(t, m, "archive")
	absent := feedWorkspace(t, m, "absent")
	var groupID string
	if err := m.db.QueryRow(`SELECT grp FROM drive_suite_groups WHERE kyid='archive'`).Scan(&groupID); err != nil {
		t.Fatal(err)
	}
	staffCtx := drive.WithConfirmation(drive.WithOrg(ctx, feedOrgA))
	for _, role := range []string{"manager", ""} {
		if err := m.st.Drive().Grant(staffCtx, "staff", archived, groupID, role); !errors.Is(err, drive.ErrDenied) {
			t.Fatalf("staff changed the directory editor grant to %q: %v", role, err)
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM group_members gm JOIN drive_suite_groups g ON g.grp=gm.group_id WHERE g.kyid='archive' AND gm.user_id=?`, bob); n != 0 {
		t.Fatal("foreign subject became a member")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_events WHERE org_id=? AND action='tenancy.org_mismatch' AND resource LIKE '%entry=suite_group%'`, feedOrgA); n != 1 {
		t.Fatalf("foreign subject was audited %d times", n)
	}
	tombstone := groupChange(feedOrgA, "archive", 1)
	tombstone.State = suitedir.GroupArchived
	reply(func(q url.Values, w http.ResponseWriter) {
		switch q.Get("cursor") {
		case "13.absent":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"org_resync_required","restore_generation":"restored"}`))
		case "":
			feedReply(groupResponse{Groups: []suitedir.GroupChange{tombstone}, Next: "1.archive", Generation: "restored"})(q, w)
		case "1.archive":
			// A group ID already bound to another org must not move or change that workspace.
			feedReply(groupResponse{Groups: []suitedir.GroupChange{groupChange(feedOrgB, "absent", 2, "bob")}, Generation: "restored"})(q, w)
		default:
			t.Error("unexpected rescan request:", q)
			w.WriteHeader(400)
		}
	})
	api.SyncSuiteGroupsForTest(m.srv, ctx)
	calls := reply(feedReply(groupResponse{Generation: "restored"}))
	want := []feedRequest{{since: "0"}, {cursor: "13.absent"}, {since: "0", generation: "restored"}, {cursor: "1.archive", generation: "restored"}}
	if !slices.Equal(calls, want) {
		t.Fatalf("restore requests: %+v, want %+v", calls, want)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_workspaces WHERE id=? AND deleted_at<>''`, archived); n != 1 {
		t.Fatal("explicit tombstone did not archive the workspace")
	}
	if err := m.st.Drive().RestoreWorkspace(staffCtx, "staff", archived); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("staff could override a directory archive: %v", err)
	}
	if err := m.st.Drive().Authorize(ctx, alice, absent, 2); err != nil {
		t.Fatalf("absence or foreign entry changed materialized membership: %v", err)
	}
	future := feedLogin(t, m, f, feedOrgA, "future")
	api.SyncSuiteGroupsForTest(m.srv, ctx)
	if err := m.st.Drive().Authorize(ctx, future, absent, 1); err == nil {
		t.Fatal("pre-restore staged membership was regranted")
	}
	if v, err := m.st.Drive().SuiteFeedCursor(ctx); err != nil || v != (drive.SuiteFeedCursor{Position: "2.absent", Generation: "restored"}) {
		t.Fatalf("resume cursor: %+v, %v", v, err)
	}
	reply(feedReply(groupResponse{Groups: []suitedir.GroupChange{groupChange(feedOrgA, "archive", 3, "alice")}, Generation: "restored"}))
	api.SyncSuiteGroupsForTest(m.srv, ctx)
	if err := m.st.Drive().Authorize(ctx, alice, archived, 2); err != nil {
		t.Fatalf("directory did not unarchive the same workspace: %v", err)
	}
	if _, err := m.db.Exec(`UPDATE drive_workspaces SET deleted_at='already trashed',deleted_by='staff' WHERE id=? AND org_id=?`, archived, feedOrgA); err != nil {
		t.Fatal(err)
	}
	tombstone.Revision = 4
	reply(feedReply(groupResponse{Groups: []suitedir.GroupChange{tombstone}, Generation: "restored"}))
	api.SyncSuiteGroupsForTest(m.srv, ctx)
	if err := m.st.Drive().RestoreWorkspace(staffCtx, "staff", archived); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("directory archive retained the local override on an already trashed workspace: %v", err)
	}
}

func TestBulkGroupsRetriesFetchStageAndApply(t *testing.T) {
	m, f := multiSSOWith(t, setupEmptyMultiServer(t))
	recordOrgs(t, m.st.Drive(), m.db, feedOrgA)
	ctx := t.Context()
	reply := groupFeed(t, f)
	poll := func(position string) {
		t.Helper()
		api.SyncSuiteGroupsForTest(m.srv, ctx)
		if c, err := m.st.Drive().SuiteFeedCursor(ctx); err != nil || c.Position != position {
			t.Fatalf("cursor after pass: %+v, %v, want %q", c, err, position)
		}
	}
	recordOrgs(t, m.st.Drive(), m.db, feedOrgB)
	first := groupChange(feedOrgB, "first", 1)
	second := groupChange(feedOrgA, "second", 2)
	reply(func(q url.Values, w http.ResponseWriter) {
		if q.Get("since") == "0" {
			feedReply(groupResponse{Groups: []suitedir.GroupChange{first}, Next: "1.first"})(q, w)
			return
		}
		w.WriteHeader(503)
	})
	poll("1.first")
	if n := m.count(t, `SELECT COUNT(*) FROM drive_suite_groups WHERE kyid='first'`); n != 0 {
		t.Fatal("failed read let unconfirmed staged access apply")
	}
	alter := func(table, from, to string) {
		t.Helper()
		if _, err := m.db.Exec(fmt.Sprintf("ALTER TABLE %s RENAME COLUMN %s TO %s", table, from, to)); err != nil {
			t.Fatal(err)
		}
	}
	reply(feedReply(groupResponse{Groups: []suitedir.GroupChange{second}}))
	alter("drive_suite_feed", "slug", "unavailable_slug")
	poll("1.first")
	alter("drive_suite_feed", "unavailable_slug", "slug")
	if _, err := m.db.Exec(`WITH RECURSIVE names(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM names WHERE n<100)
 INSERT INTO drive_workspaces(id,name,quota,org_id)
 SELECT 'clash-'||CAST(n AS TEXT),CASE WHEN n=1 THEN 'Team second' ELSE 'Team second ('||CAST(n AS TEXT)||')' END,1,CAST(? AS TEXT) FROM names`, feedOrgA); err != nil {
		t.Fatal(err)
	}
	poll("2.second")
	feedWorkspace(t, m, "first")
	if n := m.count(t, `SELECT COUNT(*) FROM drive_suite_feed WHERE org_id=? AND kyid='second' AND pending`, feedOrgA); n != 1 {
		t.Fatal("failed apply did not retain the staged group")
	}
	if _, err := m.db.Exec(`DELETE FROM drive_workspaces WHERE id='clash-1' AND org_id=?`, feedOrgA); err != nil {
		t.Fatal(err)
	}
	calls := reply(feedReply(groupResponse{}))
	poll("2.second")
	for _, kyid := range []string{"first", "second"} {
		feedWorkspace(t, m, kyid)
	}
	if want := []feedRequest{{since: "0"}, {cursor: "1.first"}, {cursor: "1.first"}, {cursor: "1.first"}}; !slices.Equal(calls, want) {
		t.Fatalf("retry requests: %+v, want %+v", calls, want)
	}
}

func TestSingleTenantReadsSuiteGroupsOnce(t *testing.T) {
	_, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	calls := make(chan string, 2)
	f.groupFeed = func(w http.ResponseWriter, r *http.Request) {
		calls <- r.URL.RawQuery
		_, _ = w.Write([]byte(`{"groups":[]}`))
	}
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = f.issuer, "client", "secret"
	api.SyncSuiteGroupsForTest(api.NewServer(cfg, st), t.Context())
	if len(calls) != 1 {
		t.Fatalf("made %d calls, want one", len(calls))
	}
	if q := <-calls; q != "" {
		t.Fatalf("single-tenant groups request had query %q", q)
	}
}
