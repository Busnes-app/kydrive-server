package scim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/scim"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

func setupSCIMServer(t *testing.T) (*scim.Server, *http.ServeMux, string) {
	t.Helper()
	st, err := store.Open(context.Background(), testdb.Config(t), testdb.Key)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	token := "scim-secret-bearer-token"
	srv := scim.NewServer(st, config.SCIMConfig{
		Enabled:     true,
		BearerToken: token,
	}, "http://localhost:8080")

	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	return srv, mux, token
}

func TestSCIMUserLifecycle(t *testing.T) {
	t.Parallel()
	srv, mux, token := setupSCIMServer(t)
	handler := srv.AuthMiddleware(mux)

	// 1. Create SCIM User
	userPayload := map[string]any{
		"schemas":     []string{scim.SchemaUser},
		"userName":    "scim_alice",
		"displayName": "Alice SCIM",
		"active":      true,
		"emails": []map[string]any{
			{"value": "scim_alice@busnes.app", "primary": true},
		},
	}
	body, _ := json.Marshal(userPayload)

	req := httptest.NewRequest("POST", "/scim/v2/Users", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", w.Code, w.Body.String())
	}

	var created struct {
		ID       string `json:"id"`
		UserName string `json:"userName"`
		Active   bool   `json:"active"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.UserName != "scim_alice" || !created.Active {
		t.Errorf("unexpected created SCIM user: %+v", created)
	}

	// 2. Query SCIM Users
	req = httptest.NewRequest("GET", "/scim/v2/Users?filter=userName%20eq%20%22scim_alice%22", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", w.Code)
	}

	var listResp struct {
		TotalResults int `json:"totalResults"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &listResp)
	if listResp.TotalResults != 1 {
		t.Errorf("expected 1 user result, got %d", listResp.TotalResults)
	}

	// 3. Patch SCIM User (Deactivate)
	patchPayload := map[string]any{
		"schemas": []string{scim.SchemaPatchOp},
		"Operations": []map[string]any{
			{"op": "replace", "path": "active", "value": false},
		},
	}
	patchBody, _ := json.Marshal(patchPayload)
	req = httptest.NewRequest("PATCH", "/scim/v2/Users/"+created.ID, bytes.NewReader(patchBody))
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK after patch, got %d: %s", w.Code, w.Body.String())
	}

	var patched struct {
		Active bool `json:"active"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &patched)
	if patched.Active {
		t.Errorf("expected user to be deactivated after patch")
	}

	// 4. Delete SCIM User
	req = httptest.NewRequest("DELETE", "/scim/v2/Users/"+created.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Errorf("expected 204 No Content, got %d", w.Code)
	}
}

func TestSCIMAuthEnforcement(t *testing.T) {
	t.Parallel()
	srv, mux, _ := setupSCIMServer(t)
	handler := srv.AuthMiddleware(mux)

	// Missing token -> 401
	req := httptest.NewRequest("GET", "/scim/v2/Users", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized for missing token, got %d", w.Code)
	}
}

func TestSCIMReadsHideNonSCIMAccounts(t *testing.T) {
	t.Parallel()
	st, err := store.Open(context.Background(), testdb.Config(t), testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	for _, u := range []*store.User{
		{ID: "local", Username: "breakglass", Role: "admin", Status: "active", SSOProvider: "local"},
		{ID: "oidc", Username: "signon", Role: "user", Status: "active", SSOProvider: "kysignon", SSOSubject: "k1"},
		{ID: "dir", Username: "provisioned", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "s1"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: "tok"}, "http://localhost")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	get := func(query string) string {
		req := httptest.NewRequest("GET", "/scim/v2/Users"+query, nil)
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		srv.AuthMiddleware(mux).ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body)
		}
		return w.Body.String()
	}
	list := get("")
	if !bytes.Contains([]byte(list), []byte("provisioned")) || bytes.Contains([]byte(list), []byte("breakglass")) || bytes.Contains([]byte(list), []byte("signon")) || !bytes.Contains([]byte(list), []byte(`"totalResults":1`)) {
		t.Fatalf("list exposes non-SCIM accounts: %s", list)
	}
	for _, name := range []string{"breakglass", "BREAKGLASS", "signon"} {
		if body := get("?filter=" + url.QueryEscape(`userName eq "`+name+`"`)); !bytes.Contains([]byte(body), []byte(`"totalResults":0`)) {
			t.Fatalf("filter found %s: %s", name, body)
		}
	}
}

// An IdP may name attributes by their full core-schema URN (RFC 7644 §3.10); a deactivation sent
// that way must deactivate, not answer 200 and change nothing (pass 4 O-R2).
func TestSCIMPatchAcceptsSchemaURNPaths(t *testing.T) {
	t.Parallel()
	srv, mux, token := setupSCIMServer(t)
	handler := srv.AuthMiddleware(mux)
	do := func(method, path string, payload any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	const urn = "urn:ietf:params:scim:schemas:core:2.0:User:"
	for name, op := range map[string]map[string]any{
		"urn path": {"op": "replace", "path": urn + "active", "value": false},
		"urn key":  {"op": "replace", "value": map[string]any{urn + "active": false}},
	} {
		w := do("POST", "/scim/v2/Users", map[string]any{"schemas": []string{scim.SchemaUser}, "userName": "urn_" + name[4:], "active": true})
		var created struct{ ID string }
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil {
			t.Fatalf("%s: create %d %s", name, w.Code, w.Body.String())
		}
		w = do("PATCH", "/scim/v2/Users/"+created.ID, map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []any{op}})
		var patched struct{ Active bool }
		if json.Unmarshal(w.Body.Bytes(), &patched) != nil || w.Code != http.StatusOK || patched.Active {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
}

// A PATCH or PUT that says nothing of active leaves an account KyIdentity turned the app off for
// as it is, with what it holds, and one that was disabled disabled; an explicit active decides.
func TestSCIMEditKeepsAPausedAccountPaused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t), testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: "tok"}, "http://localhost")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)
	user, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "scim", Subject: "ann", Username: "ann", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: user.ID, Paused: true}); err != nil {
		t.Fatal(err)
	}
	put := func(more map[string]any) map[string]any {
		body := map[string]any{"schemas": []string{scim.SchemaUser}, "userName": "ann", "externalId": "ann", "displayName": "Ann Two"}
		maps.Copy(body, more)
		return body
	}
	for _, c := range []struct {
		method string
		value  map[string]any
		want   string
	}{
		{"PATCH", map[string]any{"displayName": "Ann"}, "paused"}, {"PUT", put(nil), "paused"},
		{"PATCH", map[string]any{"active": false}, "inactive"},
		{"PATCH", map[string]any{"displayName": "Ann"}, "inactive"}, {"PUT", put(nil), "inactive"},
		{"PATCH", map[string]any{"active": true}, "active"}, {"PUT", put(nil), "active"},
		{"PUT", put(map[string]any{"active": false}), "inactive"}, {"PUT", put(map[string]any{"active": true}), "active"},
	} {
		value := c.value
		if c.method == "PATCH" {
			value = map[string]any{"schemas": []string{scim.SchemaPatchOp}, "Operations": []any{map[string]any{"op": "replace", "value": c.value}}}
		}
		body, _ := json.Marshal(value)
		req := httptest.NewRequest(c.method, "/scim/v2/Users/"+user.ID, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.AuthMiddleware(mux).ServeHTTP(w, req)
		if got, err := st.Users().GetUserByID(ctx, user.ID); w.Code != http.StatusOK || err != nil || got.Status != c.want {
			t.Fatalf("after %s %v: %d %s, status %q (%v), want %q", c.method, c.value, w.Code, w.Body, got.Status, err, c.want)
		}
	}
}

func TestSCIMUserCreateAuditUsesOpaqueUserID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, testdb.Config(t), testdb.Key)
	if err != nil {
		t.Fatalf("failed to open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := scim.NewServer(st, config.SCIMConfig{Enabled: true, BearerToken: "tok"}, "http://localhost")
	mux := http.NewServeMux()
	srv.RegisterRoutes(mux)

	const canaryUsername = "scim_canary_user_99"
	body, _ := json.Marshal(map[string]any{
		"schemas":     []string{scim.SchemaUser},
		"userName":    canaryUsername,
		"displayName": "Canary User",
		"active":      true,
	})
	req := httptest.NewRequest("POST", "/scim/v2/Users", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.AuthMiddleware(mux).ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("decode created: %v %s", err, w.Body.String())
	}

	records, n, err := st.Audit().ListAuditRecords(ctx, 0, 10)
	if err != nil || n != 1 {
		t.Fatalf("ListAuditRecords: n=%d err=%v", n, err)
	}
	rec := records[0]
	if rec.Action != "scim.user.create" || rec.Resource != created.ID {
		t.Fatalf("audit record = %+v, want action=scim.user.create resource=%q", rec, created.ID)
	}
	if rec.Resource == canaryUsername || rec.Details != "" || rec.IPAddress != "" {
		t.Fatalf("audit record leaked PII or IP: %+v", rec)
	}
}
