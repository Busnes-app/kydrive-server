package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Authentication caches nothing: each change that ends a signed-in user's access refuses the
// very next request, on SQLite and PostgreSQL, though the session, account and principal are
// now read in one statement.
func TestAccessChangesRefuseTheNextRequest(t *testing.T) {
	t.Parallel()
	far := time.Now().Add(time.Hour).UTC()
	for _, c := range []struct {
		name    string
		change  []string
		code    int
		deleted bool // the presented session is deleted too
	}{
		{"session revoked", []string{`DELETE FROM sessions WHERE user_id='a1'`}, http.StatusUnauthorized, true},
		{"account disabled", []string{`UPDATE users SET status='disabled' WHERE id='a1'`}, http.StatusUnauthorized, true},
		{"workspace access removed", []string{`DELETE FROM group_members WHERE user_id='a1'`}, http.StatusForbidden, false},
		{"org disabled", []string{`UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`}, http.StatusForbidden, false},
		{"app turned off for the person", []string{`UPDATE users SET status='paused' WHERE id='a1'`}, http.StatusForbidden, false},
		{"org suspended", []string{`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`}, http.StatusForbidden, false},
		{"org mirror stale", []string{`UPDATE server_settings SET value='1' WHERE key='orgs_fresh_until'`}, http.StatusServiceUnavailable, false},
		{"password replacement required", []string{`UPDATE users SET must_change_password=true WHERE id='a1'`}, http.StatusForbidden, false},
		{"sign-in ended by sid", []string{`UPDATE sessions SET sso_sid='sid-a1' WHERE user_id='a1'`, `INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES('sid-a1','',?)`}, http.StatusUnauthorized, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := setupMultiServer(t)
			path := "/api/drive/workspaces/" + m.ids["org-a"]["workspace"] + "/files"
			if w := m.call("a1", "", http.MethodGet, path); w.Code != http.StatusOK {
				t.Fatal("before", w.Code, w.Body.String())
			}
			for _, q := range c.change {
				var args []any
				if q[len(q)-2] == '?' {
					args = append(args, far)
				}
				if _, err := m.db.Exec(q, args...); err != nil {
					t.Fatal(q, err)
				}
			}
			if w := m.call("a1", "", http.MethodGet, path); w.Code != c.code {
				t.Fatal("after", w.Code, w.Body.String())
			}
			left := m.count(t, `SELECT COUNT(*) FROM sessions WHERE user_id='a1'`)
			if c.deleted && left != 0 {
				t.Fatal("the refused session was kept", left)
			}
			if (c.code == http.StatusServiceUnavailable || c.code == http.StatusForbidden) && left == 0 {
				t.Fatal("a refusal that is not the session's ended it")
			}
		})
	}
}

// afterAuthSessions runs after once its Authenticate read returns.
type afterAuthSessions struct {
	store.SessionStore
	after func()
}

func (a *afterAuthSessions) Authenticate(ctx context.Context, tokenHash string) (store.Authenticated, error) {
	got, err := a.SessionStore.Authenticate(ctx, tokenHash)
	if a.after != nil {
		a.after()
		a.after = nil
	}
	return got, err
}

type afterAuthStore struct {
	store.Store
	sessions *afterAuthSessions
}

func (s *afterAuthStore) Sessions() store.SessionStore { return s.sessions }

// What a request promises: a change committed before it starts is always honoured; a request
// already past the step that reads the change may finish. A session revoked once the request
// is authenticated does not stop that request, and stops the next; access removed after
// authentication but before the listing's transaction is refused by the listing.
func TestChangesBetweenAuthenticationAndTheListing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		change       string
		during, next int
	}{
		{"session revoked", `DELETE FROM sessions WHERE user_id='a1'`, http.StatusOK, http.StatusUnauthorized},
		{"workspace access removed", `DELETE FROM group_members WHERE user_id='a1'`, http.StatusForbidden, http.StatusForbidden},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := setupMultiServer(t)
			hooked := &afterAuthSessions{SessionStore: m.st.Sessions()}
			srv := api.NewServer(m.cfg, &afterAuthStore{Store: m.st, sessions: hooked})
			t.Cleanup(srv.Close)
			path := "/api/drive/workspaces/" + m.ids["org-a"]["workspace"] + "/files"
			call := func() int {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.AddCookie(m.session["a1"])
				api.SignCSRFForTest(srv, req)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				return w.Code
			}
			hooked.after = func() {
				if _, err := m.db.Exec(c.change); err != nil {
					t.Error(err)
				}
			}
			if got := call(); got != c.during {
				t.Fatalf("the request in flight: %d, want %d", got, c.during)
			}
			if got := call(); got != c.next {
				t.Fatalf("the next request: %d, want %d", got, c.next)
			}
		})
	}
}

// The installer-administrator answer is read with the session, so a dedicated account an
// installer (in any process) recorded is held to its allowlist on its very next request, and an
// unreadable installer record still fails drive requests closed.
func TestInstallerSeparationReadsWithTheSession(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	session := loginAs(t, srv, st, "operator", "admin")
	files := "/api/drive/workspaces/none/files"
	const separated = "Use your everyday identity"
	if w := do(t, srv, http.MethodGet, files, session); strings.Contains(w.Body.String(), separated) {
		t.Fatal("separated before it was recorded:", w.Code, w.Body.String())
	}
	// As ApplyInstaller writes it (json.Marshal of installerIdentity), from another process.
	record := `{"setupId":"271333e2-c221-4601-b249-563b3d828530","issuer":"https://identity.example.test","subject":"operator","userId":"usr_operator","role":"admin"}`
	if err := st.Settings().SetSetting(ctx, "installer.user.operator", record); err != nil {
		t.Fatal(err)
	}
	if w := do(t, srv, http.MethodGet, files, session); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), separated) {
		t.Fatal("the next request was not separated:", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodGet, "/api/drive/workspaces", session); w.Code != http.StatusOK {
		t.Fatal("an allowlisted route:", w.Code, w.Body.String())
	}
	if dedicated, err := st.InstallerAdministrator(ctx, "usr_operator"); err != nil || !dedicated {
		t.Fatal("InstallerAdministrator disagrees:", dedicated, err)
	}
	// An everyday installer account and an unrelated ID that contains this one are not dedicated.
	everyday := loginAs(t, srv, st, "daily", "user")
	if err := st.Settings().SetSetting(ctx, "installer.user.daily", `{"setupId":"s","issuer":"i","subject":"daily","userId":"usr_daily","role":"user"}`); err != nil {
		t.Fatal(err)
	}
	prefixed := loginAs(t, srv, st, "operator2", "admin")
	for _, c := range []*http.Cookie{everyday, prefixed} {
		if w := do(t, srv, http.MethodGet, files, c); strings.Contains(w.Body.String(), separated) {
			t.Fatal("separated without its own admin record:", w.Code, w.Body.String())
		}
	}
	if err := st.Settings().SetSetting(ctx, "installer.user.broken", `{"userId":`); err != nil {
		t.Fatal(err)
	}
	if w := do(t, srv, http.MethodGet, files, everyday); w.Code != http.StatusInternalServerError {
		t.Fatal("an unreadable installer record did not fail closed:", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodGet, "/api/auth/me", everyday); w.Code != http.StatusOK {
		t.Fatal("an unreadable installer record broke more than drive routes:", w.Code)
	}
}
