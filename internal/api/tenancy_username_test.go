package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

const usedTwice = "dave@example.com"

// namedBody is scimBody of a person whose username is not their ID, with more fields if any.
func namedBody(sub string, active bool, rev int, org, more string) string {
	return strings.Replace(scimBody(sub, active, rev, org), fmt.Sprintf(`"userName":%q`, sub), fmt.Sprintf(`"userName":%q%s`, usedTwice, more), 1)
}

// account is sub's row: ID, status, username and display name.
func (m *multiAPI) account(t *testing.T, sub string) (a [4]string) {
	t.Helper()
	if err := m.db.QueryRow(`SELECT id,status,username,display_name FROM users WHERE sso_subject=?`, sub).Scan(&a[0], &a[1], &a[2], &a[3]); err != nil {
		t.Fatalf("%s: %v", sub, err)
	}
	return a
}

// KyIdentity gives a username away again as soon as its person is deleted: mostly to the same
// person, who comes back with a new ID. The new account has nothing of the old one.
func TestUsernameOfADeletedPersonIsFree(t *testing.T) {
	for _, event := range []string{"user.deleted", "user.erased"} {
		for _, org := range []string{"org-a", "org-b"} {
			t.Run(event+" then "+org, func(t *testing.T) {
				m, f := multiSSO(t)
				f.org, f.username = "org-a", usedTwice
				hooked := func(event, body string, want int) {
					t.Helper()
					if w := hook(t, m.srv, event, body); w.Code != want {
						t.Fatalf("%s: %d %s, want %d", event, w.Code, w.Body, want)
					}
				}
				hooked("user.created", namedBody("old", true, 1, "org-a", ""), http.StatusOK)
				old := m.account(t, "old")
				ids, d := m.ids["org-a"], m.st.Drive()
				if _, err := d.Share(t.Context(), "a1", "file", ids["file"], "user", old[0], "reader"); err != nil {
					t.Fatal(err)
				}
				mine, err := d.EnsurePersonalWorkspace(t.Context(), old[0])
				if err != nil {
					t.Fatal(err)
				}
				get := func(c *http.Cookie, path string) *httptest.ResponseRecorder {
					t.Helper()
					if c == nil {
						t.Fatal("not signed in")
					}
					req := httptest.NewRequest(http.MethodGet, path, nil)
					req.AddCookie(c)
					w := httptest.NewRecorder()
					m.srv.ServeHTTP(w, req)
					return w
				}
				theirs := []string{"/api/drive/files/" + ids["file"], "/api/drive/workspaces/" + mine + "/files"}
				before := sessionCookie(ssoLogin(t, m.srv, f, "old", "sid-1"))
				for _, path := range theirs {
					if w := get(before, path); w.Code != http.StatusOK {
						t.Fatalf("before: %s: %d %s", path, w.Code, w.Body)
					}
				}

				// Whoever held the name that the row gets would hold up the removal, so no directory can give it.
				taken := strings.Replace(namedBody("rival", true, 1, org, ""), usedTwice, "removed:"+old[0], 1)
				hooked("user.created", taken, http.StatusBadRequest)
				// The new person first: KyIdentity sends it again.
				created := namedBody("new", true, 1, org, "")
				hooked("user.created", created, http.StatusServiceUnavailable)
				f.org = org
				if w := ssoLogin(t, m.srv, f, "new", "sid-2"); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
					t.Fatalf("a sign-in while the name is taken: %d", w.Code)
				}
				label := map[string]string{"user.deleted": usedTwice, "user.erased": "a removed account"}[event]
				gone := [4]string{old[0], "inactive", "removed:" + old[0], label}
				for range 2 {
					hooked(event, scimBody("old", false, 2, "org-a"), http.StatusOK)
					if got := m.account(t, "old"); got != gone {
						t.Fatalf("after the removal: %q, want %q", got, gone)
					}
				}
				if get(before, theirs[0]).Code != http.StatusUnauthorized {
					t.Fatal("the old session still works")
				}
				hooked("user.created", created, http.StatusOK)
				hooked(event, scimBody("old", false, 2, "org-a"), http.StatusOK) // once more, beside the new account
				if got := m.account(t, "old"); got != gone {
					t.Fatalf("after the new account: %q, want %q", got, gone)
				}
				now := m.account(t, "new")
				if now[0] == old[0] || now[1] != "active" || now[2] != usedTwice || m.state(t, "new") != "active/"+org {
					t.Fatalf("the new account: %q", now)
				}
				after := sessionCookie(ssoLogin(t, m.srv, f, "new", "sid-3"))
				for _, path := range theirs {
					if w := get(after, path); w.Code != http.StatusNotFound && w.Code != http.StatusForbidden {
						t.Fatalf("the new person: %s: %d %s", path, w.Code, w.Body)
					}
				}
				if w := get(after, "/api/drive/workspaces"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), mine) || strings.Contains(w.Body.String(), ids["workspace"]) {
					t.Fatalf("the new person's workspaces: %d %s", w.Code, w.Body)
				}
				if n := m.count(t, `SELECT COUNT(*) FROM drive_shares WHERE principal_id=?`, now[0]) + m.count(t, `SELECT COUNT(*) FROM group_members WHERE user_id=?`, now[0]); n != 0 {
					t.Fatalf("the new account has %d shares and groups", n)
				}
				// A colleague's search finds the new person only.
				found := m.call(map[string]string{"org-a": "a1", "org-b": "b1"}[org], "", http.MethodGet, "/api/drive/people?q=dave").Body.String()
				if !strings.Contains(found, now[0]) || strings.Contains(found, old[0]) {
					t.Fatalf("people: %s", found)
				}
			})
		}
	}
}

// Whoever can come back keeps the name, and what is theirs.
func TestUsernameStaysWithADisabledPerson(t *testing.T) {
	m, f := multiSSO(t)
	f.org, f.username = "org-a", usedTwice
	if sessionCookie(ssoLogin(t, m.srv, f, "dave", "sid-0")) == nil {
		t.Fatal("not signed in")
	}
	was, rev := m.account(t, "dave"), 1
	for _, reason := range []string{"", `,"ky_reason":"access_ended"`, `,"ky_reason":"org_not_active"`, `,"ky_reason":"sign_in_again"`} {
		for _, active := range []bool{false, true} {
			rev++
			if w := hook(t, m.srv, "user.updated", namedBody("dave", active, rev, "org-a", reason)); w.Code != http.StatusOK {
				t.Fatalf("%s active=%v: %d %s", reason, active, w.Code, w.Body)
			}
			got := m.account(t, "dave")
			if got[0] != was[0] || got[2] != was[2] || got[3] != was[3] || (got[1] == "active") != active {
				t.Fatalf("%s active=%v: %q, was %q", reason, active, got, was)
			}
			if w := hook(t, m.srv, "user.created", namedBody("other", true, 1, "org-a", "")); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("%s active=%v: the name went to somebody else: %d", reason, active, w.Code)
			}
		}
	}
}

// A single-tenant deletion deletes the row, and the name with it.
func TestUsernameIsFreeOnASingleTenantServer(t *testing.T) {
	_, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision, cfg.SSO.KySignOnHMACSecret = f.issuer, "client", true, webhookSecret
	m := &multiAPI{srv: api.NewServer(cfg, st), st: st, db: testdb.Open(t, cfg.Database)}
	f.username = usedTwice
	for i, step := range []struct {
		event, sub string
		active     bool
		want       int
	}{
		{"user.created", "old", true, http.StatusOK},
		{"user.created", "new", true, http.StatusServiceUnavailable},
		{"user.deleted", "old", false, http.StatusOK},
		{"user.created", "new", true, http.StatusOK},
	} {
		if w := hook(t, m.srv, step.event, namedBody(step.sub, step.active, i+1, "", "")); w.Code != step.want {
			t.Fatalf("%s of %s: %d %s", step.event, step.sub, w.Code, w.Body)
		}
	}
	if got := m.account(t, "new"); got[2] != usedTwice || m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='old'`) != 0 {
		t.Fatalf("the new account: %q", got)
	}
	if c := sessionCookie(ssoLogin(t, m.srv, f, "new", "sid-1")); c == nil || !signedIn(t, m.srv, c) {
		t.Fatal("cannot sign in")
	}
}
