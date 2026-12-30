package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// unreadBody fails the test if a refused route reads its body.
type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("the refused route read its body")
	return 0, io.EOF
}

func unread(t *testing.T, srv *api.Server, method, path string, session *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, unreadBody{t})
	r.Header.Set("Content-Type", "application/json")
	if session != nil {
		r.AddCookie(session)
		api.SignCSRFForTest(srv, r)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

var passwordRoutes = [][2]string{
	{"GET", "/api/auth/pow-challenge"}, {"POST", "/api/auth/login"},
	{"POST", "/api/auth/change-password"}, {"POST", "/api/auth/step-up"},
}

// Nobody gets into a multi-tenant server with a password, a local administrator and the right
// one included, and a session cannot change or confirm one.
func TestHostedHasNoPasswords(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	before := m.count(t, `SELECT COUNT(*) FROM sessions`)
	for _, user := range []string{"staff", "a1", "no-such-user"} {
		w := postLogin(m.srv, "192.0.2.15", map[string]string{"username": user, "password": "SuperSecretPass123!"})
		if w.Code != http.StatusNotFound || sessionCookie(w) != nil {
			t.Errorf("password sign-in for %s: %d %s, want 404", user, w.Code, w.Body)
		}
	}
	for _, c := range passwordRoutes {
		for _, session := range []*http.Cookie{nil, m.session["staff"], m.session["a1"]} {
			if w := unread(t, m.srv, c[0], c[1], session); w.Code != http.StatusNotFound {
				t.Errorf("%s %s: %d %s, want 404", c[0], c[1], w.Code, w.Body)
			}
		}
	}
	// Nor does what is refused before a route on other paths tell that these exist.
	for name, change := range map[string]func(*http.Request){
		"text":          func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
		"cross-site":    func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"other origin":  func(r *http.Request) { r.Header.Set("Origin", "https://other.example") },
		"no CSRF token": func(r *http.Request) { r.AddCookie(m.session["staff"]) },
		"oversized":     func(r *http.Request) { r.ContentLength = 1 << 40 },
	} {
		for _, c := range passwordRoutes {
			for _, method := range []string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "DELETE"} {
				r := httptest.NewRequest(method, c[1], unreadBody{t})
				change(r)
				w := httptest.NewRecorder()
				if m.srv.ServeHTTP(w, r); w.Code != http.StatusNotFound {
					t.Errorf("%s, %s %s: %d %s, want 404", name, method, c[1], w.Code, w.Body)
				}
			}
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sessions`); n != before {
		t.Errorf("%d sessions, want %d", n, before)
	}
}

// A single-tenant server keeps its password routes, and what guards them.
func TestSelfHostedKeepsItsPasswordRoutes(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	for _, c := range []struct {
		method, path, kind string
		want               int
	}{
		{"GET", "/api/auth/pow-challenge", "", http.StatusOK},
		{"OPTIONS", "/api/auth/login", "", http.StatusOK},
		{"POST", "/api/auth/login", "text/plain", http.StatusUnsupportedMediaType},
		{"POST", "/api/auth/login", "application/json", http.StatusBadRequest},
		{"POST", "/api/auth/change-password", "application/json", http.StatusUnauthorized},
		{"POST", "/api/auth/step-up", "application/json", http.StatusUnauthorized},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{"))
		r.Header.Set("Content-Type", c.kind)
		w := httptest.NewRecorder()
		if srv.ServeHTTP(w, r); w.Code != c.want {
			t.Errorf("%s %s (%s): %d %s, want %d", c.method, c.path, c.kind, w.Code, w.Body, c.want)
		}
	}
}

var capsuleRoutes = [][2]string{
	{"POST", "/api/backup/pin-key"}, {"POST", "/api/backup/pair-remote"}, {"POST", "/api/backup/export-capsule"},
	{"POST", "/api/backup/deposit"}, {"POST", "/api/backup/drill"}, {"DELETE", "/api/backup/pairing"},
	{"PUT", "/api/backup/schedule"}, {"PUT", "/api/backup/bulk-retention"},
}

// hostedStepUp confirms session's account through KyIdentity, with the roles in f.roles.
func hostedStepUp(t *testing.T, srv *api.Server, f *fakeKySignOn, session *http.Cookie, sub string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&return=/", nil)
	r.AddCookie(session)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	loc, err := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusFound || err != nil {
		t.Fatalf("step-up redirect: %d %s", w.Code, w.Body)
	}
	claims := map[string]any{"sub": sub, "sid": "sid-step", "org_id": f.org, "nonce": loc.Query().Get("nonce"),
		"auth_time": time.Now().Unix(), "acr": "urn:kysignon:acr:mfa", "amr": []string{"pwd", "mfa", "otp"}}
	if f.roles != nil {
		claims["roles"] = f.roles
	}
	f.idToken = f.sign(t, "", claims)
	r = httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+loc.Query().Get("state"), nil)
	for _, c := range w.Result().Cookies() {
		r.AddCookie(c)
	}
	r.AddCookie(session)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

func isAdmin(t *testing.T, srv *api.Server, session *http.Cookie) bool {
	t.Helper()
	w := send(t, srv, "GET", "/api/settings/rate-limit-networks", "", session, "")
	if w.Code != http.StatusOK && w.Code != http.StatusForbidden {
		t.Fatalf("administrator route: %d %s", w.Code, w.Body)
	}
	return w.Code == http.StatusOK
}

// The whole way on an empty cell: no local account exists, the first administrator comes from
// KyIdentity, works, confirms with a second factor, and still gets no capsule and pins no key.
func TestEmptyCellGetsItsAdministratorFromKyIdentity(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSOWith(t, setupEmptyMultiServer(t))
	t.Cleanup(m.srv.Close)
	if _, err := m.db.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES('orgs_fresh_until',CAST(unixepoch()+86400 AS TEXT),CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`); err != nil {
		t.Fatal(err)
	}
	f.org, f.roles = testStaffOrg, []string{"kydrive.admin"}
	session := sessionCookie(ssoLogin(t, m.srv, f, "staff-sub", "sid-1"))
	if session == nil || !isAdmin(t, m.srv, session) {
		t.Fatal("the staff person with the role is no administrator")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_provider='local'`); n != 0 {
		t.Fatalf("%d local accounts", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='auth.role_from_identity' AND details='now admin'`); n != 1 {
		t.Fatalf("the new role is audited %d times", n)
	}
	refused := func(when string) {
		t.Helper()
		for _, c := range capsuleRoutes {
			w := unread(t, m.srv, c[0], c[1], session)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"capsules_off"`) {
				t.Errorf("%s: %s %s: %d %s", when, c[0], c[1], w.Code, w.Body)
			}
		}
	}
	refused("before a confirmation")
	if w := hostedStepUp(t, m.srv, f, session, "staff-sub"); w.Code != http.StatusFound {
		t.Fatalf("step-up: %d %s", w.Code, w.Body)
	}
	// Fresh: a route that needs the confirmation passes it now.
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true)
	if w := send(t, m.srv, "POST", "/api/devices/phone-code", `{}`, session, ""); w.Code != http.StatusOK {
		t.Fatalf("after the step-up: %d %s", w.Code, w.Body)
	}
	refused("after a confirmation")
	var status map[string]string
	w := send(t, m.srv, "GET", "/api/backup/status", "", session, "")
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil || w.Code != http.StatusOK || len(status) != 1 || !strings.Contains(status["off"], "multi-tenant") {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM server_settings WHERE key LIKE 'kyrecovery%' OR key LIKE 'backup%'`); n != 0 {
		t.Fatalf("%d capsule settings were stored", n)
	}
}

// The way a local administrator used to take (sign in, change the password, pin a key, take a
// capsule) ends at its first step, and an older session of theirs gets none of the later ones.
func TestLocalAdministratorGetsNoCapsule(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	if w := postLogin(m.srv, "192.0.2.17", map[string]string{"username": "staff", "password": "SuperSecretPass123!"}); w.Code != http.StatusNotFound || sessionCookie(w) != nil {
		t.Fatalf("first step: %d %s", w.Code, w.Body)
	}
	staff := m.session["staff"]
	if _, err := m.db.Exec(`UPDATE sessions SET step_up_at=CURRENT_TIMESTAMP WHERE user_id='staff'`); err != nil {
		t.Fatal(err)
	}
	if w := unread(t, m.srv, "POST", "/api/auth/change-password", staff); w.Code != http.StatusNotFound {
		t.Fatalf("change-password: %d %s", w.Code, w.Body)
	}
	for _, c := range capsuleRoutes {
		if w := unread(t, m.srv, c[0], c[1], staff); w.Code != http.StatusConflict {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	// The start of the server ends the session and the account; the account stays, disabled.
	if err := m.st.Users().EndLocalAccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if signedIn(t, m.srv, staff) {
		t.Error("the local administrator's session outlived the start")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='staff' AND status='inactive'`); n != 1 {
		t.Error("the local administrator's account is not kept as inactive")
	}
}

// A self-hosted server still answers its password and capsule routes itself.
func TestSelfHostedKeepsPasswordsAndCapsules(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	admin := loginAs(t, srv, st, "selfhost", "admin")
	for _, c := range append(passwordRoutes[:1:1], append(capsuleRoutes, [2]string{"GET", "/api/backup/status"})...) {
		w := send(t, srv, c[0], c[1], `{}`, admin, "")
		if w.Code == http.StatusNotFound || strings.Contains(w.Body.String(), "capsules_off") || strings.Contains(w.Body.String(), `"off"`) {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
}

// Only the staff org's people with exactly the role become administrators.
func TestOnlyStaffWithTheRoleAdminister(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	role := []string{"kydrive.admin"}
	for name, c := range map[string]struct {
		org    string
		roles  any
		export bool
		admin  bool
	}{
		"staff with the role":       {testStaffOrg, []string{"other", "kydrive.admin"}, false, true},
		"staff without roles":       {testStaffOrg, nil, false, false},
		"staff with another role":   {testStaffOrg, []string{"admin", "kydrive", "KyDrive.Admin", "kydrive.admin "}, false, false},
		"staff with a role string":  {testStaffOrg, "kydrive.admin", false, false},
		"staff with a role map":     {testStaffOrg, map[string]bool{"kydrive.admin": true}, false, false},
		"staff with a mixed list":   {testStaffOrg, []any{"kydrive.admin", 7}, false, false},
		"a customer with the role":  {"org-a", role, false, false},
		"another with the role":     {"org-b", role, false, false},
		"a customer without a role": {"org-a", nil, false, false},
	} {
		f.org, f.roles, f.exportOnly = c.org, c.roles, c.export
		sub := "sub-" + strings.ReplaceAll(name, " ", "-")
		w := ssoLogin(t, m.srv, f, sub, "sid-"+sub)
		session := sessionCookie(w)
		if session == nil {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
			continue
		}
		if got := isAdmin(t, m.srv, session); got != c.admin {
			t.Errorf("%s: administrator %v", name, got)
		}
		want := 0
		if c.admin {
			want = 1
		}
		if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject=? AND role='admin'`, sub); n != want {
			t.Errorf("%s: stored as administrator %d times", name, n)
		}
	}
	// A name a local account has is refused and never taken over, with the role or without.
	f.org, f.exportOnly = testStaffOrg, false
	for _, roles := range []any{role, nil} {
		f.roles = roles
		if w := ssoLogin(t, m.srv, f, "staff", "sid-taken"); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
			t.Errorf("a taken name: %d %s", w.Code, w.Body)
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='staff' AND sso_provider='local' AND COALESCE(sso_subject,'')='' AND role='admin'`); n != 1 {
		t.Error("the account that had the name changed")
	}
	// A disabled account gets neither a session nor the role.
	f.roles = nil
	if sessionCookie(ssoLogin(t, m.srv, f, "leaver", "sid-l1")) == nil {
		t.Fatal("first sign-in")
	}
	if _, err := m.db.Exec(`UPDATE users SET status='inactive' WHERE sso_subject='leaver'`); err != nil {
		t.Fatal(err)
	}
	f.roles = role
	if w := ssoLogin(t, m.srv, f, "leaver", "sid-l2"); sessionCookie(w) != nil {
		t.Error("a disabled account signed in")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='leaver' AND role='admin'`); n != 0 {
		t.Error("a disabled account got the role")
	}
}

// Taking the role away ends it in every open session of the person, at their next sign-in
// anywhere and at a confirmation, whichever is first.
func TestLosingTheRoleEndsItInOpenSessions(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	role := []string{"kydrive.admin"}
	f.org = testStaffOrg
	in := func(sid string) *http.Cookie {
		t.Helper()
		c := sessionCookie(ssoLogin(t, m.srv, f, "ops", sid))
		if c == nil {
			t.Fatal(sid, "no session")
		}
		return c
	}
	f.roles = role
	first, second := in("sid-1"), in("sid-2")
	if !isAdmin(t, m.srv, first) || !isAdmin(t, m.srv, second) {
		t.Fatal("no administrator")
	}
	f.roles = nil
	third := in("sid-3")
	for name, s := range map[string]*http.Cookie{"first": first, "second": second, "third": third} {
		if isAdmin(t, m.srv, s) {
			t.Errorf("%s session keeps the role after a sign-in without it", name)
		}
	}
	f.roles = role
	in("sid-4")
	if !isAdmin(t, m.srv, first) {
		t.Fatal("the role did not come back")
	}
	f.roles = nil
	if w := hostedStepUp(t, m.srv, f, first, "ops"); w.Code != http.StatusFound {
		t.Fatalf("step-up: %d %s", w.Code, w.Body)
	}
	if isAdmin(t, m.srv, first) || isAdmin(t, m.srv, second) {
		t.Error("a confirmation without the role left it in place")
	}
	// Someone else's token confirms nothing and changes no role, in either account.
	f.roles = role
	in("sid-5")
	if w := hostedStepUp(t, m.srv, f, first, "someone-else"); w.Code != http.StatusForbidden || !isAdmin(t, m.srv, first) {
		t.Errorf("another person's token: %d %s", w.Code, w.Body)
	}
}

// Every administrator's change asks for a fresh confirmation, which reads the role again. With the
// role gone and the session still open, the pages can be read until then, but nothing changes.
func TestAdministratorChangesNeedAConfirmation(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org, f.roles = testStaffOrg, []string{"kydrive.admin"}
	session := sessionCookie(ssoLogin(t, m.srv, f, "ops", "sid-1"))
	if session == nil {
		t.Fatal("no session")
	}
	asked := 0
	for route, class := range adminClass {
		method, path, found := strings.Cut(route, " ")
		if !found {
			method, path = "POST", route
		}
		if method == "GET" || class != "platformAdmin" && class != "orgAdmin" {
			continue
		}
		asked++
		if w := unread(t, m.srv, method, strings.ReplaceAll(path, "{id}", "x"), session); stepUpCode(w) != "sso" {
			t.Errorf("%s without a confirmation: %d %s", route, w.Code, w.Body)
		}
	}
	if asked < 9 {
		t.Fatalf("only %d routes were asked", asked)
	}
	change := func() *httptest.ResponseRecorder {
		return send(t, m.srv, "PUT", "/api/drive/trash-retention", `{"trash_days":7}`, session, "")
	}
	// The role is taken away in KyIdentity; this session has not heard of it.
	f.roles = nil
	if !isAdmin(t, m.srv, session) || stepUpCode(change()) != "sso" {
		t.Fatal("an open session should read, and be asked before a change")
	}
	if w := hostedStepUp(t, m.srv, f, session, "ops"); w.Code != http.StatusFound {
		t.Fatalf("step-up: %d %s", w.Code, w.Body)
	}
	if w := change(); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "Administrator role required") {
		t.Fatalf("a change after the role was taken away: %d %s", w.Code, w.Body)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM server_settings WHERE value='7'`); n != 0 {
		t.Fatal("the refused change was stored")
	}
	f.roles = []string{"kydrive.admin"}
	if w := hostedStepUp(t, m.srv, f, session, "ops"); w.Code != http.StatusFound {
		t.Fatalf("step-up: %d %s", w.Code, w.Body)
	}
	if w := change(); w.Code != http.StatusOK {
		t.Fatalf("with the role and a confirmation: %d %s", w.Code, w.Body)
	}
}

// The permissions of a workspace can be changed by its managers, by their own right, and by an
// administrator, who needs a fresh confirmation for it like for every other change.
func TestGrantNeedsAConfirmationFromAdministrators(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org, f.roles = testStaffOrg, []string{"kydrive.admin"}
	ops := sessionCookie(ssoLogin(t, m.srv, f, "ops", "sid-1"))
	f.roles = nil
	mia := sessionCookie(ssoLogin(t, m.srv, f, "mia", "sid-2"))
	if ops == nil || mia == nil {
		t.Fatal("no session")
	}
	m.exec(t, `INSERT INTO groups(id,display_name,external_id,created_at,updated_at,org_id) VALUES('g-lead','Lead','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'`+testStaffOrg+`'),('g-all','All','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'`+testStaffOrg+`')`)
	m.exec(t, `INSERT INTO group_members SELECT 'g-lead',id FROM users WHERE sso_subject='mia'`)
	m.exec(t, `INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES('w-staff','Staff',1048576,'`+testStaffOrg+`')`)
	m.exec(t, `INSERT INTO drive_grants VALUES('w-staff','g-lead','manager')`)
	grant := func(who *http.Cookie, role string) *httptest.ResponseRecorder {
		return send(t, m.srv, "PUT", "/api/drive/workspaces/w-staff/grants/g-all", `{"role":"`+role+`"}`, who, "")
	}
	has := func(when, want string) {
		t.Helper()
		if got := m.count(t, `SELECT COUNT(*) FROM drive_grants WHERE group_id='g-all'`); (got == 1) != (want != "") {
			t.Fatalf("%s: %d grants", when, got)
		}
		if want != "" && m.count(t, `SELECT COUNT(*) FROM drive_grants WHERE group_id='g-all' AND role=?`, want) != 1 {
			t.Fatalf("%s: not %s", when, want)
		}
	}
	// The role is gone in KyIdentity; this session has not heard of it.
	if !isAdmin(t, m.srv, ops) {
		t.Fatal("no administrator")
	}
	if w := grant(ops, "manager"); stepUpCode(w) != "sso" {
		t.Fatalf("without a confirmation: %d %s", w.Code, w.Body)
	}
	has("without a confirmation", "")
	if w := hostedStepUp(t, m.srv, f, ops, "ops"); w.Code != http.StatusFound {
		t.Fatalf("step-up: %d %s", w.Code, w.Body)
	}
	if w := grant(ops, "manager"); w.Code != http.StatusForbidden || stepUpCode(w) != "" {
		t.Fatalf("a confirmation without the role: %d %s", w.Code, w.Body)
	}
	has("after a confirmation without the role", "")
	if w := grant(mia, "reader"); w.Code != http.StatusOK {
		t.Fatalf("a manager by their own right: %d %s", w.Code, w.Body)
	}
	has("a manager by their own right", "reader")
	f.roles = []string{"kydrive.admin"}
	if w := hostedStepUp(t, m.srv, f, ops, "ops"); w.Code != http.StatusFound {
		t.Fatalf("step-up: %d %s", w.Code, w.Body)
	}
	if w := grant(ops, "editor"); w.Code != http.StatusOK {
		t.Fatalf("with the role and a confirmation: %d %s", w.Code, w.Body)
	}
	has("with the role and a confirmation", "editor")
}

// Ending the person's sessions in KyIdentity, or their account, ends administration at once, even
// with a confirmation from a moment ago. A new sign-in reads the role anew.
func TestEndingSessionsBeatsAConfirmation(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = testStaffOrg
	for name, end := range map[string]func(sub, sid string) *httptest.ResponseRecorder{
		"this sign-in ended": func(sub, sid string) *httptest.ResponseRecorder {
			return postLogout(m.srv, f.logoutToken(t, sub, sid))
		},
		"every sign-in ended": func(sub, _ string) *httptest.ResponseRecorder {
			return postLogout(m.srv, f.logoutToken(t, sub, ""))
		},
		"account disabled": func(sub, _ string) *httptest.ResponseRecorder {
			return hook(t, m.srv, "user.updated", scimBody(sub, false, 9, testStaffOrg))
		},
	} {
		t.Run(name, func(t *testing.T) {
			sub := strings.ReplaceAll(name, " ", "-")
			f.roles = []string{"kydrive.admin"}
			session := sessionCookie(ssoLogin(t, m.srv, f, sub, "sid-"+sub))
			if session == nil {
				t.Fatal("no session")
			}
			if w := hostedStepUp(t, m.srv, f, session, sub); w.Code != http.StatusFound {
				t.Fatalf("step-up: %d %s", w.Code, w.Body)
			}
			change := func(session *http.Cookie) *httptest.ResponseRecorder {
				return send(t, m.srv, "PUT", "/api/drive/trash-retention", `{"trash_days":7}`, session, "")
			}
			f.roles = nil // no sign-in or confirmation has told KyDrive
			if w := change(session); w.Code != http.StatusOK {
				t.Fatalf("within the five minutes: %d %s", w.Code, w.Body)
			}
			if w := end(sub, "sid-"+sub); w.Code != http.StatusOK {
				t.Fatalf("ending it: %d %s", w.Code, w.Body)
			}
			if w := change(session); w.Code != http.StatusUnauthorized {
				t.Fatalf("a change afterwards: %d %s", w.Code, w.Body)
			}
			if name == "account disabled" {
				return
			}
			again := sessionCookie(ssoLoginAt(t, m.srv, f, sub, "sid-again-"+sub, time.Now().Add(2*time.Second)))
			if again == nil || isAdmin(t, m.srv, again) {
				t.Fatal("a new sign-in without the role should work, as an ordinary user")
			}
			if w := change(again); w.Code != http.StatusForbidden {
				t.Fatalf("a change after the new sign-in: %d %s", w.Code, w.Body)
			}
		})
	}
}

// racingUsers runs before ahead of its first ApplyDirectoryUser.
type racingUsers struct {
	store.UserStore
	once   *sync.Once
	before func()
}

func (u racingUsers) ApplyDirectoryUser(ctx context.Context, d *store.DirectoryUser) (*store.User, error) {
	u.once.Do(u.before)
	return u.UserStore.ApplyDirectoryUser(ctx, d)
}

type racingStore struct {
	store.Store
	users racingUsers
}

func (s racingStore) Users() store.UserStore { return s.users }

// Two first sign-ins of one person at once make one account, and both get in with its role.
func TestTwoFirstSignInsMakeOneAccount(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org, f.roles = testStaffOrg, []string{"kydrive.admin"}
	var other *http.Cookie
	users := racingUsers{UserStore: m.st.Users(), once: new(sync.Once), before: func() {
		other = sessionCookie(ssoLogin(t, m.srv, f, "twin", "sid-other"))
	}}
	srv := api.NewServer(m.cfg, racingStore{m.st, users})
	t.Cleanup(srv.Close)
	w := ssoLogin(t, srv, f, "twin", "sid-this")
	mine := sessionCookie(w)
	if other == nil || mine == nil {
		t.Fatalf("both should be in: %d %s", w.Code, w.Body)
	}
	if !isAdmin(t, m.srv, other) || !isAdmin(t, m.srv, mine) {
		t.Error("one of them has no role")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='twin'`); n != 1 {
		t.Errorf("%d accounts", n)
	}
}
