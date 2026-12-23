package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// credentials is one person's session, linked phone and service token, and the requests that
// show whether each works.
type credentials struct {
	t       *testing.T
	m       *multiAPI
	cookie  *http.Cookie
	device  *signer
	service string
	files   string
}

func newCredentials(t *testing.T, m *multiAPI) *credentials {
	t.Helper()
	c := &credentials{t: t, m: m, cookie: m.session["a1"], service: strings.Repeat("h", 64)}
	stepUpSession(t, m.st, c.cookie, "approve")
	c.device = linkSigned(t, m.srv, c.cookie, api.DeviceOriginForTest(m.srv))
	workspace := m.ids["org-a"]["workspace"]
	if _, err := m.st.Drive().CreateServiceToken(context.Background(), "a1", workspace, "Robot", "reader", c.service); err != nil {
		t.Fatal(err)
	}
	c.files = "/api/drive/workspaces/" + workspace + "/files"
	return c
}

func (c *credentials) answers() map[string]*httptest.ResponseRecorder {
	c.t.Helper()
	get := func(path string) *httptest.ResponseRecorder { return send(c.t, c.m.srv, "GET", path, "", c.cookie, "") }
	return map[string]*httptest.ResponseRecorder{
		"session, files":      get(c.files),
		"session, workspaces": get("/api/drive/workspaces"),
		"session, me":         get("/api/auth/me"),
		"device, workspaces":  serve(c.m.srv, c.device.request("GET", "/api/drive/workspaces", nil)),
		"device, account":     serve(c.m.srv, c.device.request("GET", "/api/drive/device", nil)),
		"service token":       send(c.t, c.m.srv, "GET", c.files, "", nil, c.service),
	}
}

func (c *credentials) work(when string) {
	c.t.Helper()
	for what, got := range c.answers() {
		if got.Code != http.StatusOK || strings.Contains(got.Body.String(), `"authenticated":false`) {
			c.t.Fatalf("%s, %s: %d %s, want it to work", when, what, got.Code, got.Body.String())
		}
	}
}

// paused is every request answered 403 org_not_active with nothing ended.
func (c *credentials) paused(when string) {
	c.t.Helper()
	for what, got := range c.answers() {
		orgNotActive(c.t, when+", "+what, got)
	}
	if n := c.m.count(c.t, `SELECT (SELECT COUNT(*) FROM sessions WHERE token_hash=?)+(SELECT COUNT(*) FROM drive_devices WHERE hash=? AND revoked_at=0)+(SELECT COUNT(*) FROM drive_service_tokens WHERE token_hash=? AND revoked=false)`,
		crypto.SHA256Hex([]byte(c.cookie.Value)), crypto.SHA256Hex([]byte(c.device.token)), crypto.SHA256Hex([]byte(c.service))); n != 3 {
		c.t.Fatalf("%s: %d of the session, device and service token are left, want 3", when, n)
	}
}

func orgNotActive(t *testing.T, what string, got *httptest.ResponseRecorder) {
	t.Helper()
	var body struct{ Error, Code string }
	if got.Code != http.StatusForbidden || json.Unmarshal(got.Body.Bytes(), &body) != nil || body.Code != "org_not_active" || body.Error == "" || body.Error == "Document access denied" {
		t.Fatalf("%s: %d %s, want 403 org_not_active", what, got.Code, got.Body.String())
	}
}

func (m *multiAPI) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := m.db.Exec(q, args...); err != nil {
		t.Fatal(q, err)
	}
}

// An org that is not active, for whatever reason, pauses its people: every session, linked
// device and service token is refused with its own code and kept, and works again when the org
// does, with nothing signed in or linked anew. A deleted org ends them.
func TestStoppedOrgPausesItsPeople(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	c := newCredentials(t, m)
	c.work("before")
	for _, stop := range []struct{ name, on, off string }{
		{"suspended", `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`},
		{"deletion scheduled", `UPDATE drive_orgs SET status='deletion_scheduled' WHERE id='org-a'`, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`},
		{"turned off", `UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`, `UPDATE drive_orgs SET enabled=1 WHERE id='org-a'`},
		{"turned off for the person", `UPDATE users SET status='paused' WHERE id='a1'`, `UPDATE users SET status='active' WHERE id='a1'`},
	} {
		m.exec(t, stop.on)
		c.paused(stop.name)
		// The page can still show itself, and nothing of the account.
		if got := send(t, m.srv, "GET", "/api/settings", "", c.cookie, ""); got.Code != http.StatusOK || strings.Contains(got.Body.String(), "db_driver") {
			t.Fatalf("%s, settings: %d %s", stop.name, got.Code, got.Body.String())
		}
		m.exec(t, stop.off)
		c.work("after " + stop.name)
	}

	// The cell's own state wins: while it cannot trust its reading, it says so.
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	m.exec(t, `UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil)
	for what, got := range c.answers() {
		unavailable(t, "suspended while held, "+what, got)
	}
	m.exec(t, `UPDATE server_settings SET value=? WHERE key=?`, polledNow(), drive.OrgsFreshUntil)
	c.paused("suspended, fresh")

	m.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-a'`)
	for what, got := range c.answers() {
		if ended := got.Code == http.StatusUnauthorized || strings.Contains(got.Body.String(), `"authenticated":false`); !ended && what != "service token" || strings.Contains(got.Body.String(), "org_not_active") {
			t.Fatalf("deleted, %s: %d %s", what, got.Code, got.Body.String())
		}
	}
}

// A person whose own account is disabled is signed out, however their org stands.
func TestStoppedOrgDoesNotKeepADisabledAccount(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	c := newCredentials(t, m)
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	m.exec(t, `UPDATE users SET status='inactive' WHERE id='a1'`)
	for what, got := range c.answers() {
		if got.Code != http.StatusUnauthorized && !strings.Contains(got.Body.String(), `"authenticated":false`) {
			t.Fatalf("%s: %d %s, want signed out", what, got.Code, got.Body.String())
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sessions WHERE token_hash=?`, crypto.SHA256Hex([]byte(c.cookie.Value))); n != 0 {
		t.Fatal("a disabled account kept its session")
	}
}

// A paused session can sign out, and one in use through a long pause is not ended as idle.
func TestPausedSessionStaysInUseAndCanSignOut(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	c := newCredentials(t, m)
	cur := time.Now().UTC()
	clock := func() time.Time { return cur }
	api.SetClockForTest(m.srv, clock)
	m.st.Drive().SetClock(clock)
	c.device.now = clock
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	for range 2 { // twice nearly the session's idle limit (8 h)
		cur = cur.Add(8*time.Hour - time.Minute)
		orgNotActive(t, "session", send(t, m.srv, "GET", "/api/drive/workspaces", "", c.cookie, ""))
		orgNotActive(t, "device", serve(m.srv, c.device.request("GET", "/api/drive/workspaces", nil)))
	}
	for range 2 { // twice nearly the device's (14 days)
		cur = cur.Add(14*24*time.Hour - time.Hour)
		orgNotActive(t, "device", serve(m.srv, c.device.request("GET", "/api/drive/workspaces", nil)))
		if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
	}
	m.exec(t, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`)
	if got := serve(m.srv, c.device.request("GET", "/api/drive/workspaces", nil)); got.Code != http.StatusOK {
		t.Fatalf("device after a long pause: %d %s", got.Code, got.Body.String())
	}

	other := setupMultiServer(t)
	other.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	if got := send(t, other.srv, "POST", "/api/auth/logout", "", other.session["a1"], ""); got.Code != http.StatusOK {
		t.Fatalf("sign out while paused: %d %s", got.Code, got.Body.String())
	}
	if got := send(t, other.srv, "GET", "/api/auth/me", "", other.session["a1"], ""); !strings.Contains(got.Body.String(), `"authenticated":false`) {
		t.Fatalf("after signing out while paused: %d %s", got.Code, got.Body.String())
	}
}

// A sign-in to a stopped org is refused with its code; the browser flow lands on its retry page.
func TestSignInToAStoppedOrg(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	if got := ssoLogin(t, m.srv, f, "ann", "sid-1"); sessionCookie(got) == nil {
		t.Fatalf("sign-in: %d %s", got.Code, got.Body.String())
	}
	m.exec(t, `UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`)
	got := ssoLogin(t, m.srv, f, "ann", "sid-2")
	orgNotActive(t, "sign-in", got)
	if sessionCookie(got) != nil {
		t.Fatal("signed in to a stopped org")
	}
}

// reasonBody is scimBody with a ky_reason; raw is its JSON.
func reasonBody(sub string, active bool, rev int, org, raw string) string {
	return strings.TrimSuffix(scimBody(sub, active, rev, org), "}") + `,"ky_reason":` + raw + `}`
}

// An account update with active false revokes, unless its reason is that the app was turned off:
// then the person is refused and everything is kept until an update lifts it, or until one says
// their own access ended, although they counted as inactive already.
func TestAccountUpdateReason(t *testing.T) {
	setup := func(t *testing.T) (*multiAPI, *credentials, func(event string, active bool, rev int, reason string)) {
		m, _ := multiSSO(t)
		m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
		c := newCredentials(t, m)
		return m, c, func(event string, active bool, rev int, reason string) {
			t.Helper()
			body := scimBody("sub-a1", active, rev, "org-a")
			if reason != "" {
				body = reasonBody("sub-a1", active, rev, "org-a", reason)
			}
			if w := hook(t, m.srv, event, body); w.Code != http.StatusOK {
				t.Fatalf("%s at %d: %d %s", event, rev, w.Code, w.Body)
			}
		}
	}
	revoked := func(t *testing.T, when string, c *credentials) {
		t.Helper()
		for what, got := range c.answers() {
			body := got.Body.String()
			switch {
			case strings.HasPrefix(what, "device"):
				if got.Code != http.StatusUnauthorized || !strings.Contains(body, `"device_revoked"`) {
					t.Fatalf("%s, %s: %d %s, want device_revoked", when, what, got.Code, body)
				}
			case got.Code != http.StatusUnauthorized && !strings.Contains(body, `"authenticated":false`):
				t.Fatalf("%s, %s: %d %s, want ended", when, what, got.Code, body)
			}
		}
	}

	t.Run("app off, then on", func(t *testing.T) {
		_, c, send := setup(t)
		send("user.updated", false, 2, `"org_not_active"`)
		c.paused("app off")
		send("user.updated", false, 2, `"org_not_active"`) // redelivered
		c.paused("app off, twice")
		send("user.updated", true, 1, "") // late: older than the pause
		c.paused("app off, a late update")
		send("user.updated", true, 3, "")
		c.work("app on")
	})
	for name, reason := range map[string]string{"access ended": `"access_ended"`, "no reason": "", "unknown reason": `"new_reason"`, "wrong type": `7`, "null": `null`, "sign in again": `"sign_in_again"`} {
		t.Run(name, func(t *testing.T) {
			_, c, send := setup(t)
			send("user.updated", false, 2, reason)
			revoked(t, name, c)
		})
		t.Run(name+" while paused", func(t *testing.T) {
			_, c, send := setup(t)
			send("user.updated", false, 2, `"org_not_active"`)
			c.paused("app off")
			send("user.updated", false, 3, reason)
			revoked(t, name, c)
		})
	}
	t.Run("deleted while paused", func(t *testing.T) {
		_, c, send := setup(t)
		send("user.updated", false, 2, `"org_not_active"`)
		send("user.deleted", false, 3, `"org_not_active"`) // never has one; it would change nothing
		revoked(t, "deleted", c)
	})
	t.Run("ended stays ended", func(t *testing.T) {
		m, c, send := setup(t)
		send("user.updated", false, 2, `"access_ended"`)
		// The person is back while the app is off: what was revoked stays so, and the account is
		// served once the app is on.
		send("user.updated", false, 3, `"org_not_active"`)
		revoked(t, "app off after access ended", c)
		if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='a1' AND status='inactive'`); n != 1 {
			t.Fatal("a pause replaced an ended access")
		}
		send("user.updated", true, 4, "")
		revoked(t, "active again", c)
		if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='a1' AND status='active'`); n != 1 {
			t.Fatal("the account is not active again")
		}
	})
}

// reasonToken is a logout token with a ky_reason.
func (f *fakeKySignOn) reasonToken(t *testing.T, sub, sid, jti string, reason any) string {
	claims := map[string]any{"sub": sub, "sid": sid, "jti": jti, "ky_reason": reason, "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}
	if f.org != "" {
		claims["org_id"] = f.org
	}
	return f.sign(t, "logout+jwt", claims)
}

// A logout whose cause is the org ends nothing: KyDrive reads the org's status, says so, and
// acknowledges. If it cannot be read the token is refused with 503 and comes again. The same
// login's logout without a reason, sent when the person's own access ends, ends it.
func TestLogoutOfAStoppedOrg(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	cookie := sessionCookie(ssoLogin(t, m.srv, f, "ann", "sid-1"))
	me := func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", "/api/auth/me", "", cookie, "") }
	post := func(jti string, reason any) *httptest.ResponseRecorder {
		return postLogout(m.srv, f.reasonToken(t, "ann", "sid-1", jti, reason))
	}

	// KyIdentity does not answer: nothing is acknowledged and nothing ends.
	f.down = true
	unavailable(t, "logout, status unreadable", post("j1", "org_not_active"))
	f.down = false
	if !signedIn(t, m.srv, cookie) {
		t.Fatal("a logout that could not be judged ended the session")
	}

	// The mirror says active and KyIdentity says suspended: read before it is acknowledged.
	f.orgs = orgList("org-a", "suspended", 90, `{}`)
	polls := f.polls
	if w := post("j1", "org_not_active"); w.Code != http.StatusOK || f.polls != polls+1 {
		t.Fatalf("logout of a suspended org: %d %s, %d polls", w.Code, w.Body, f.polls-polls)
	}
	orgNotActive(t, "suspended", me())
	// The next logouts of the org are acknowledged from what is known, even in an outage.
	f.down, polls = true, f.polls
	if w := post("j2", "org_not_active"); w.Code != http.StatusOK || f.polls != polls {
		t.Fatalf("second logout: %d, %d polls", w.Code, f.polls-polls)
	}
	f.down = false
	// While the cell holds the org, its mirror is no answer.
	m.exec(t, `UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil)
	unavailable(t, "logout while held", post("j3", "org_not_active"))
	m.exec(t, `UPDATE server_settings SET value=? WHERE key=?`, polledNow(), drive.OrgsFreshUntil)

	// Active again: the login still works. A late logout of the pause changes nothing.
	f.orgs = orgList("org-a", "active", 91, `{}`)
	if w := post("j4", "org_not_active"); w.Code != http.StatusOK {
		t.Fatalf("late logout: %d", w.Code)
	}
	m.exec(t, `UPDATE drive_orgs SET status='active',revision=91 WHERE id='org-a'`)
	if !signedIn(t, m.srv, cookie) {
		t.Fatal("the login did not outlive its org's pause")
	}
	// The person signs out, or their own access ends: the same token ID even, without a reason.
	if w := postLogout(m.srv, f.sign(t, "logout+jwt", map[string]any{"sub": "ann", "sid": "sid-1", "jti": "j1", "org_id": "org-a", "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})); w.Code != http.StatusOK || signedIn(t, m.srv, cookie) {
		t.Fatalf("logout without a reason: %d, still signed in", w.Code)
	}
}

// Any other reason ends the login as a logout without one does.
func TestLogoutWithAnotherReason(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	for i, reason := range []any{"sign_in_again", "new_reason", 7, nil, ""} {
		sid := fmt.Sprintf("sid-%d", i)
		cookie := sessionCookie(ssoLogin(t, m.srv, f, "ann", sid))
		if w := postLogout(m.srv, f.reasonToken(t, "ann", sid, sid, reason)); w.Code != http.StatusOK || signedIn(t, m.srv, cookie) {
			t.Fatalf("reason %v: %d, still signed in", reason, w.Code)
		}
	}
}

// A single-tenant KyDrive has no org status to read: the logout is kept, and the account update
// that comes with an app turned off refuses the person.
func TestSingleTenantLogoutOfATurnedOffApp(t *testing.T) { // not parallel: newFakeKySignOn
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnHMACSecret, cfg.SSO.AutoProvision = f.issuer, "client", webhookSecret, true
	srv = api.NewServer(cfg, st)
	cookie := sessionCookie(ssoLogin(t, srv, f, "ann", "sid-1"))
	if w := postLogout(srv, f.reasonToken(t, "ann", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK || !signedIn(t, srv, cookie) || f.polls != 0 {
		t.Fatalf("logout: %d", w.Code)
	}
	if w := hook(t, srv, "user.updated", reasonBody("ann", false, 2, "", `"org_not_active"`)); w.Code != http.StatusOK {
		t.Fatalf("app off: %d %s", w.Code, w.Body)
	}
	orgNotActive(t, "app off", send(t, srv, "GET", "/api/auth/me", "", cookie, ""))
	if w := hook(t, srv, "user.updated", scimBody("ann", true, 3, "")); w.Code != http.StatusOK || !signedIn(t, srv, cookie) {
		t.Fatalf("app on: %d %s", w.Code, w.Body)
	}
}

// A linked device told to sign in again is refused as any expired token, never as revoked, which
// a phone answers by erasing its copy. A pause leaves it linked.
func TestLinkedDevicesByLogoutReason(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-b'`)
	stepUpSession(t, m.st, m.session["a1"], "")
	device := linkSigned(t, m.srv, m.session["a1"], api.DeviceOriginForTest(m.srv))
	ask := func() *httptest.ResponseRecorder {
		return serve(m.srv, device.request(http.MethodGet, "/api/drive/device", nil))
	}
	sid := "devices." + strconv.FormatInt(time.Now().Unix(), 10) + "."
	if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid+"a", "j1", "org_not_active")); w.Code != http.StatusOK || ask().Code != http.StatusOK {
		t.Fatalf("a stopped org's: %d, device %d", w.Code, ask().Code)
	}
	if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid+"b", "j2", "sign_in_again")); w.Code != http.StatusOK {
		t.Fatalf("sign in again: %d %s", w.Code, w.Body)
	}
	if got := ask(); got.Code != http.StatusUnauthorized || strings.Contains(got.Body.String(), "device_revoked") {
		t.Fatalf("device after sign_in_again: %d %s, want a plain 401", got.Code, got.Body.String())
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='device.expired' AND user_id='a1'`); n != 1 {
		t.Fatalf("%d device.expired events, want 1", n)
	}
}
