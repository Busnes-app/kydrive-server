package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// A KyIdentity that cannot be read, or refuses the credentials, changes nothing: no archive,
// no member removed.
func TestSuiteGroupsWorkerChangesNothingOnFailure(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	if err := st.Users().CreateUser(ctx, &store.User{ID: "alice", Username: "alice", Email: "alice@local.test", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-alice"}); err != nil {
		t.Fatal(err)
	}
	var status, refused atomic.Int32
	status.Store(http.StatusOK)
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if r.URL.Path != "/api/suite/groups" || !ok || id != "kydrive" || secret != "suite-secret" {
			refused.Add(1)
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		if code := int(status.Load()); code != http.StatusOK {
			http.Error(w, "down", code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[{"id":"g1","name":"Sales","slug":"sales","state":"active","members":["sub-alice"]}]}`))
	}))
	t.Cleanup(idp.Close)
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = true, idp.URL, "kydrive", "suite-secret"

	start := time.Now()
	api.SyncSuiteGroupsForTest(srv, ctx)
	t.Logf("one poll and reconcile pass: %v", time.Since(start))
	alice := func() []string {
		t.Helper()
		ws, err := st.Drive().Workspaces(ctx, "alice", false)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range ws {
			if w.Kind == "shared" {
				out = append(out, w.Name+":"+w.Role)
			}
		}
		return out
	}
	if got := alice(); len(got) != 1 || got[0] != "Sales:editor" {
		t.Fatalf("after a good pass: %v", got)
	}

	status.Store(http.StatusInternalServerError)
	api.SyncSuiteGroupsForTest(srv, ctx)
	if got := alice(); len(got) != 1 || got[0] != "Sales:editor" {
		t.Fatalf("a 500 changed access: %v", got)
	}

	status.Store(http.StatusOK)
	cfg.SSO.KySignOnSecret = "wrong"
	api.SyncSuiteGroupsForTest(srv, ctx)
	if got := alice(); refused.Load() != 1 || len(got) != 1 || got[0] != "Sales:editor" {
		t.Fatalf("a 401 (%d refused) changed access: %v", refused.Load(), got)
	}

	// The loop stops with its context.
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); srv.RunSuiteGroups(run) }()
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("RunSuiteGroups did not stop")
	}
}

// The app is turned off and on again around the group pass: a linked computer's person keeps the
// workspace, unless they were taken out of the group meanwhile.
func TestSuiteGroupsKeepThePaused(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	for _, id := range []string{"alice", "bob"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: id, Username: id, Email: id + "@local.test", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "sub-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	revision := int64(0)
	set := func(active bool) {
		t.Helper()
		revision++
		for _, id := range []string{"alice", "bob"} {
			if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: id, Provider: "kysignon", Subject: "sub-" + id, Username: id, Email: id + "@local.test", Active: active, Paused: !active, Revision: revision}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var members string
	var during func()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := `{"groups":[{"id":"g1","name":"Sales","slug":"sales","state":"active","members":[` + members + `]}]}`
		if during != nil {
			during()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(idp.Close)
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = true, idp.URL, "kydrive", "suite-secret"
	pass := func(listed string) {
		members = listed
		api.SyncSuiteGroupsForTest(srv, ctx)
	}
	shared := func(id string, want int) {
		t.Helper()
		list, err := st.Drive().Workspaces(ctx, id, false)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, w := range list {
			if w.Kind == "shared" {
				n++
			}
		}
		if n != want {
			t.Fatalf("%s sees %d group workspaces, want %d", id, n, want)
		}
	}
	pass(`"sub-alice","sub-bob"`)
	shared("alice", 1)
	set(false)
	pass("")
	// On again before the next pass, and once more while a pass waits for its answer.
	set(true)
	shared("alice", 1)
	shared("bob", 1)
	set(false)
	during = func() { set(true) }
	pass("")
	during = nil
	shared("alice", 1)
	shared("bob", 1)
	pass(`"sub-alice"`)
	shared("alice", 1)
	shared("bob", 0)
}
