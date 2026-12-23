package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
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
	t.Run("the return fails, then comes again", func(t *testing.T) {
		m, c, send := setup(t)
		status := func() string {
			var status string
			var rev int
			if err := m.db.QueryRow(`SELECT status, directory_rev FROM users WHERE id='a1'`).Scan(&status, &rev); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("%s at %d", status, rev)
		}
		send("user.updated", false, 2, `"org_not_active"`)
		// The write fails: another account has the name for now.
		m.exec(t, `UPDATE users SET username='sub-a1' WHERE id='a2'`)
		if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 3, "org-a")); w.Code != http.StatusInternalServerError || status() != "paused at 2" {
			t.Fatalf("a return that cannot be written: %d, %s", w.Code, status())
		}
		m.exec(t, `UPDATE users SET username='a2' WHERE id='a2'`)
		send("user.updated", true, 3, "")
		c.work("the same return, sent again")
		send("user.updated", false, 4, `"org_not_active"`)
		send("user.updated", true, 3, "") // repeated: it is no news about the newer pause
		c.paused("a newer pause, the old return repeated")
		if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 5, "org-b")); w.Code != http.StatusBadRequest || status() != "paused at 4" {
			t.Fatalf("a return that names another org: %d, %s", w.Code, status())
		}
		send("user.updated", true, 5, "")
		c.work("its own org's return")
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
// acknowledges. The same login's logout without a reason, sent when the person's own access ends,
// ends it.
func TestLogoutOfAStoppedOrg(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	cookie := sessionCookie(ssoLogin(t, m.srv, f, "ann", "sid-1"))
	me := func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", "/api/auth/me", "", cookie, "") }
	post := func(jti string, reason any) *httptest.ResponseRecorder {
		return postLogout(m.srv, f.reasonToken(t, "ann", "sid-1", jti, reason))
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

	// Active again: the login still works.
	f.orgs = orgList("org-a", "active", 91, `{}`)
	m.exec(t, `UPDATE drive_orgs SET status='active',revision=91 WHERE id='org-a'`)
	if !signedIn(t, m.srv, cookie) {
		t.Fatal("the login did not outlive its org's pause")
	}
	// The person signs out, or their own access ends: the same token ID even, without a reason.
	if w := postLogout(m.srv, f.sign(t, "logout+jwt", map[string]any{"sub": "ann", "sid": "sid-1", "jti": "j1", "org_id": "org-a", "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})); w.Code != http.StatusOK || signedIn(t, m.srv, cookie) {
		t.Fatalf("logout without a reason: %d, still signed in", w.Code)
	}
}

// The logout of a stopped org can come before the account's own update, or without it. While
// KyDrive still serves the account, the sign-in it names ends at once, as expired, and cannot come
// back. The computers and service tokens it does not name go on, so it is not taken as done until
// the update pauses them. Nothing is told that it was revoked.
func TestLogoutBeforeTheAccountUpdate(t *testing.T) { // not parallel: newFakeKySignOn
	setup := func(t *testing.T) (*multiAPI, *fakeKySignOn, *credentials) {
		m, f := multiSSO(t)
		f.org = "org-a"
		m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
		c := newCredentials(t, m)
		m.exec(t, `UPDATE sessions SET sso_sid='sid-1' WHERE token_hash=?`, crypto.SHA256Hex([]byte(c.cookie.Value)))
		c.work("before")
		return m, f, c
	}
	// left checks the answers: a session that ended, and devices and service tokens as want says.
	left := func(t *testing.T, when string, c *credentials, want func(what string, got *httptest.ResponseRecorder)) {
		t.Helper()
		for what, got := range c.answers() {
			if strings.Contains(got.Body.String(), "device_revoked") {
				t.Fatalf("%s, %s is told that it was revoked: %s", when, what, got.Body)
			}
			if !strings.HasPrefix(what, "session") {
				want(when+", "+what, got)
			} else if got.Code != http.StatusUnauthorized && !strings.Contains(got.Body.String(), `"authenticated":false`) {
				t.Fatalf("%s, %s: %d %s, want signed out", when, what, got.Code, got.Body)
			}
		}
	}
	served := func(t *testing.T) func(string, *httptest.ResponseRecorder) {
		return func(what string, got *httptest.ResponseRecorder) {
			if got.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", what, got.Code, got.Body)
			}
		}
	}

	t.Run("its sign-in", func(t *testing.T) {
		m, f, c := setup(t)
		first := f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")
		unavailable(t, "with a computer linked", postLogout(m.srv, first))
		left(t, "update withheld", c, served(t))
		unavailable(t, "the same token again", postLogout(m.srv, first))
		if n := m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='auth.sso_backchannel_logout'`); n != 1 {
			t.Fatalf("%d records of one logout", n)
		}
		if got := ssoLogin(t, m.srv, f, "sub-a1", "sid-1"); sessionCookie(got) != nil {
			t.Fatal("the ended sign-in came back")
		}
		if w := hook(t, m.srv, "user.updated", reasonBody("sub-a1", false, 2, "org-a", `"org_not_active"`)); w.Code != http.StatusOK {
			t.Fatalf("the update: %d %s", w.Code, w.Body)
		}
		if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j2", "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("after the update: %d %s", w.Code, w.Body)
		}
		left(t, "paused", c, func(what string, got *httptest.ResponseRecorder) { orgNotActive(t, what, got) })
		if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 3, "org-a")); w.Code != http.StatusOK {
			t.Fatalf("the return: %d %s", w.Code, w.Body)
		}
		left(t, "app on again", c, served(t))
	})
	for _, c := range []struct {
		left   string // of what works without a browser
		change []string
		code   int
	}{
		{"nothing", []string{`UPDATE drive_devices SET revoked_at=1`, `UPDATE drive_service_tokens SET revoked=true`}, http.StatusOK},
		{"an expired service token", []string{`DELETE FROM drive_devices`, `UPDATE drive_service_tokens SET expires=1`}, http.StatusOK},
		{"the browser's own vault device", []string{`UPDATE drive_devices SET platform='vault-browser'`, `DELETE FROM drive_service_tokens`}, http.StatusOK},
		{"a computer", []string{`DELETE FROM drive_service_tokens`}, http.StatusServiceUnavailable},
		{"a service token", []string{`DELETE FROM drive_devices`}, http.StatusServiceUnavailable},
	} {
		t.Run("its sign-in, with "+c.left, func(t *testing.T) {
			m, f, creds := setup(t)
			for _, q := range c.change {
				m.exec(t, q)
			}
			if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")); w.Code != c.code || signedIn(t, m.srv, creds.cookie) {
				t.Fatalf("%d, want %d and signed out", w.Code, c.code)
			}
		})
	}
	t.Run("the update comes meanwhile", func(t *testing.T) {
		m, f, c := setup(t)
		f.orgFeed = func(w http.ResponseWriter, _ *http.Request) {
			m.exec(t, `UPDATE users SET status='paused' WHERE id='a1'`)
			w.Write([]byte(f.orgs))
		}
		if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		c.paused("paused during the notice")
	})
	// KyIdentity's org list cannot be read either: the sign-in ends all the same and the notice
	// waits, unspent. Repeated, it ends nothing more: not the next sign-in, not a device or token.
	for _, names := range []string{"one sign-in", "every earlier sign-in"} {
		t.Run("org list down, "+names, func(t *testing.T) {
			m, f, c := setup(t)
			sid := "sid-1"
			if names != "one sign-in" {
				sid = ""
			}
			sent := time.Now()
			notice := f.reasonToken(t, "sub-a1", sid, "j1", "org_not_active")
			// KyIdentity gives up on the delivery while the list hangs.
			ctx, giveUp := context.WithCancel(t.Context())
			f.orgFeed = func(_ http.ResponseWriter, r *http.Request) { giveUp(); <-r.Context().Done() }
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader(url.Values{"logout_token": {notice}}.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			unavailable(t, "org list hangs", serve(m.srv, r))
			f.orgFeed = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
			left(t, "org list down", c, served(t))
			if got := ssoLoginAt(t, m.srv, f, "sub-a1", "sid-1", sent); sessionCookie(got) != nil {
				t.Fatal("the ended sign-in came back")
			}
			next := sessionCookie(ssoLoginAt(t, m.srv, f, "sub-a1", "sid-2", time.Now().Add(2*time.Second)))
			for range 2 {
				unavailable(t, "repeated", postLogout(m.srv, notice))
			}
			left(t, "repeated", c, served(t))
			if !signedIn(t, m.srv, next) {
				t.Fatal("the repeat ended a later sign-in")
			}
			if n := m.count(t, `SELECT COUNT(*) FROM sso_logout_tokens`); n != 0 {
				t.Fatal("the notice was spent")
			}
			f.orgFeed, f.orgs = nil, orgList("org-a", "suspended", 90, `{}`)
			if w := postLogout(m.srv, notice); w.Code != http.StatusOK {
				t.Fatalf("org list back: %d %s", w.Code, w.Body)
			}
			left(t, "suspended", c, func(what string, got *httptest.ResponseRecorder) { orgNotActive(t, what, got) })
			f.orgs = orgList("org-a", "active", 91, `{}`)
			if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
				t.Fatal(err)
			}
			left(t, "active again", c, served(t))
			if !signedIn(t, m.srv, next) {
				t.Fatal("the later sign-in did not outlive the pause")
			}
		})
	}
	t.Run("org list down, account paused already", func(t *testing.T) {
		m, f, c := setup(t)
		m.exec(t, `UPDATE users SET status='paused' WHERE id='a1'`)
		f.down = true
		unavailable(t, "org list down", postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")))
		c.paused("org list down")
	})
	t.Run("org list down, its devices", func(t *testing.T) {
		m, f, c := setup(t)
		f.down = true
		sid := "devices." + strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10) + ".a"
		unavailable(t, "org list down", postLogout(m.srv, f.reasonToken(t, "sub-a1", sid, "j1", "org_not_active")))
		c.work("org list down")
	})
	t.Run("its devices", func(t *testing.T) {
		m, f, c := setup(t)
		sid := "devices." + strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10) + ".a"
		if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid, "j1", "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		for what, got := range c.answers() {
			if session := strings.HasPrefix(what, "session"); (got.Code == http.StatusOK) != session || strings.Contains(got.Body.String(), "device_revoked") {
				t.Fatalf("%s: %d %s", what, got.Code, got.Body)
			}
		}
	})
}

// Only the account's own org can pause it. A logout that names another org, or an account KyDrive
// does not know, is judged as one without a reason, and so is an account update.
func TestPauseIsForTheAccountsOwnOrg(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-b'`)
	kept := func() int {
		return m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='auth.sso_backchannel_logout' AND details LIKE '%kept%'`)
	}
	login := func(sid string) *http.Cookie {
		f.org = "org-a"
		return sessionCookie(ssoLogin(t, m.srv, f, "ann", sid))
	}
	post := func(org, sub, sid, jti string) {
		t.Helper()
		f.org = org
		if w := postLogout(m.srv, f.reasonToken(t, sub, sid, jti, "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", jti, w.Code, w.Body)
		}
	}
	spent := func(jti string) bool {
		return m.count(t, `SELECT COUNT(*) FROM sso_logout_tokens WHERE jti=?`, jti) == 1
	}

	cookie := login("sid-1")
	m.exec(t, `UPDATE users SET status='paused' WHERE sso_subject='ann'`)
	post("org-a", "ann", "sid-1", "own")
	m.exec(t, `UPDATE users SET status='active' WHERE sso_subject='ann'`)
	if kept() != 1 || spent("own") || !signedIn(t, m.srv, cookie) {
		t.Fatalf("its own org: %d kept, spent %v, signed in %v", kept(), spent("own"), signedIn(t, m.srv, cookie))
	}
	post("org-b", "ann", "sid-1", "of-login")
	if kept() != 1 || !spent("of-login") || !signedIn(t, m.srv, cookie) { // the mismatch rule: another org's login is left alone
		t.Fatalf("another org, one login: %d kept, spent %v, signed in %v", kept(), spent("of-login"), signedIn(t, m.srv, cookie))
	}
	if w := hook(t, m.srv, "user.updated", reasonBody("ann", false, 50, "org-b", `"org_not_active"`)); w.Code != http.StatusBadRequest || !signedIn(t, m.srv, cookie) {
		t.Fatalf("an account update that names another org: %d %s", w.Code, w.Body)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='ann' AND status='active'`); n != 1 {
		t.Fatal("another org's update changed the account")
	}
	post("org-b", "ann", "devices."+strconv.FormatInt(time.Now().Unix(), 10)+".a", "of-devices")
	post("org-a", "nobody", "sid-2", "of-nobody")
	if kept() != 1 || !spent("of-devices") || !spent("of-nobody") {
		t.Fatalf("devices or an unknown account: %d kept", kept())
	}
	post("org-b", "ann", "", "of-account")
	if kept() != 1 || !spent("of-account") || signedIn(t, m.srv, cookie) { // the mismatch rule: it still ends the account's logins
		t.Fatalf("another org, the account: %d kept, spent %v", kept(), spent("of-account"))
	}
}

// A stop during an upload fails nothing: each step is refused with 403 org_not_active, the parts
// stay, and the upload goes on where it was.
func TestUploadGoesOnAfterAPause(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	cookie := m.session["a1"]
	do := func(method, path, body string) *httptest.ResponseRecorder {
		return send(t, m.srv, method, path, body, cookie, "")
	}
	var u struct {
		ID       string `json:"id"`
		Received int64  `json:"received"`
	}
	if w := do("POST", "/api/drive/workspaces/"+m.ids["org-a"]["workspace"]+"/upload-sessions", `{"name":"big.bin","size":10}`); json.Unmarshal(w.Body.Bytes(), &u) != nil || u.ID == "" {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	path := "/api/drive/upload-sessions/" + u.ID
	stopped := func(when string, received int) {
		t.Helper()
		m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
		orgNotActive(t, when+", status", do("GET", path, ""))
		orgNotActive(t, when+", chunk", putChunk(t, m.srv, cookie, u.ID, "bytes 5-9/10", "world"))
		orgNotActive(t, when+", complete", do("POST", path+"/complete", ""))
		orgNotActive(t, when+", cancel", do("DELETE", path, ""))
		if n := m.count(t, `SELECT COALESCE(SUM(size),0) FROM drive_upload_segments WHERE session=?`, u.ID); n != received {
			t.Fatalf("%s: %d bytes are staged, want %d", when, n, received)
		}
		m.exec(t, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`)
	}
	if w := putChunk(t, m.srv, cookie, u.ID, "bytes 0-4/10", "hello"); w.Code != http.StatusNoContent {
		t.Fatalf("chunk: %d %s", w.Code, w.Body)
	}
	stopped("half sent", 5)
	if w := do("GET", path, ""); json.Unmarshal(w.Body.Bytes(), &u) != nil || u.Received != 5 {
		t.Fatalf("after the return: %d %s", w.Code, w.Body)
	}
	if w := putChunk(t, m.srv, cookie, u.ID, "bytes 5-9/10", "world"); w.Code != http.StatusNoContent {
		t.Fatalf("the rest: %d %s", w.Code, w.Body)
	}
	stopped("all sent", 10)
	var f struct{ ID string }
	if w := do("POST", path+"/complete", ""); w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &f) != nil {
		t.Fatalf("complete: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/api/drive/files/"+f.ID+"/download", ""); w.Body.String() != "helloworld" {
		t.Fatalf("saved: %d %q", w.Code, w.Body)
	}
}

// pausingStage stops the person's access when a completion first reads the staged parts.
type pausingStage struct {
	objects.Tree
	pause func()
}

type pausingParts struct {
	objects.Store
	pause func()
}

func (s pausingStage) Sub(id string) objects.Store { return pausingParts{s.Tree.Sub(id), s.pause} }

func (s pausingParts) Open(ctx context.Context, name string) (objects.Object, error) {
	s.pause()
	return s.Store.Open(ctx, name)
}

// The same for an encrypted upload, also with the stop in the middle of its completion: the
// commit is refused, the claim given back, and the completion after the return saves the file.
func TestVaultUploadGoesOnAfterAPause(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	db := testdb.Open(t, v.cfg.Database)
	status := func(to string) {
		if _, err := db.Exec(`UPDATE users SET status=? WHERE id='usr_upmgr'`, to); err != nil {
			t.Error(err)
		}
	}
	body := v.seal([]byte("half of it, then the rest"))
	size, half := int64(len(body)), int64(len(body)/2)
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), size), 201)
	path := "/api/vault-uploads/" + u.ID
	v.chunk(v.mgrA, u.ID, 0, body[:half], size, 204)
	status(drive.UserPaused)
	orgNotActive(t, "status", v.call(v.mgrA, "GET", path, nil, 403))
	orgNotActive(t, "chunk", v.chunk(v.mgrA, u.ID, half, body[half:], size, 403))
	orgNotActive(t, "complete", v.call(v.mgrA, "POST", path+"/complete", nil, 403, "KyDrive-Vault-Checkpoint", header(v.cp)))
	orgNotActive(t, "cancel", v.call(v.mgrA, "DELETE", path, nil, 403))
	status("active")
	var got drive.VaultUpload
	if json.Unmarshal(v.call(v.mgrA, "GET", path, nil, 200).Body.Bytes(), &got) != nil || got.Received != half {
		t.Fatalf("after the return: %d received, want %d", got.Received, half)
	}
	v.chunk(v.mgrA, u.ID, half, body[half:], size, 204)

	var device string
	if err := db.QueryRow(`SELECT device FROM drive_vault_uploads WHERE id=?`, u.ID).Scan(&device); err != nil {
		t.Fatal(err)
	}
	stage := pausingStage{objects.DirTree(filepath.Join(v.cfg.Database.DataDir, "staging")), func() { status(drive.UserPaused) }}
	blobs := objects.Dir(filepath.Join(v.cfg.Database.DataDir, "blobs"))
	if err := v.st.Drive().CompleteVaultUpload(t.Context(), stage, blobs, "usr_upmgr", device, u.ID, drive.VaultIntent{}, v.cp, v.cfg.Vault.Witness, time.Now); !errors.Is(err, drive.ErrOrgNotActive) {
		t.Fatalf("stopped during the completion: %v", err)
	}
	status("active")
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 0 {
		t.Fatal("saved for a stopped org")
	}
	v.complete(v.mgrA, u.ID, 204)

	// A plain upload stopped in the middle of its completion.
	cookie := loginAsExisting(t, v.srv, v.st, "upmgr")
	w := send(t, v.srv, "GET", "/api/drive/workspaces", "", cookie, "")
	var ws []struct{ ID string }
	if json.Unmarshal(w.Body.Bytes(), &ws) != nil || len(ws) == 0 {
		t.Fatalf("workspaces: %d %s", w.Code, w.Body)
	}
	if w = send(t, v.srv, "POST", "/api/drive/workspaces/"+ws[0].ID+"/upload-sessions", `{"name":"plain.txt","size":5}`, cookie, ""); w.Code != http.StatusCreated {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var p struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if w = putChunk(t, v.srv, cookie, p.ID, "bytes 0-4/5", "hello"); w.Code != http.StatusNoContent {
		t.Fatalf("chunk: %d %s", w.Code, w.Body)
	}
	if _, err := v.st.Drive().CompleteUpload(t.Context(), stage, blobs, "usr_upmgr", p.ID); !errors.Is(err, drive.ErrOrgNotActive) {
		t.Fatalf("plain, stopped during the completion: %v", err)
	}
	status("active")
	if w = send(t, v.srv, "POST", "/api/drive/upload-sessions/"+p.ID+"/complete", "", cookie, ""); w.Code != http.StatusCreated {
		t.Fatalf("plain, after the return: %d %s", w.Code, w.Body)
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

// A single-tenant KyDrive has no org status to read, so the account's update alone says whether a
// logout for an app turned off is kept.
func TestSingleTenantLogoutOfATurnedOffApp(t *testing.T) { // not parallel: newFakeKySignOn
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnHMACSecret, cfg.SSO.AutoProvision = f.issuer, "client", webhookSecret, true
	srv = api.NewServer(cfg, st)
	cookie := sessionCookie(ssoLogin(t, srv, f, "ann", "sid-1"))
	if w := postLogout(srv, f.reasonToken(t, "ann", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK || signedIn(t, srv, cookie) || f.polls != 0 {
		t.Fatalf("logout before the update: %d, still signed in", w.Code)
	}
	cookie = sessionCookie(ssoLogin(t, srv, f, "ann", "sid-2"))
	if w := hook(t, srv, "user.updated", reasonBody("ann", false, 2, "", `"org_not_active"`)); w.Code != http.StatusOK {
		t.Fatalf("app off: %d %s", w.Code, w.Body)
	}
	if w := postLogout(srv, f.reasonToken(t, "ann", "sid-2", "j2", "org_not_active")); w.Code != http.StatusOK {
		t.Fatalf("logout after the update: %d", w.Code)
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
	m.exec(t, `UPDATE users SET status='paused' WHERE id='a1'`)
	w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid+"a", "j1", "org_not_active"))
	m.exec(t, `UPDATE users SET status='active' WHERE id='a1'`)
	if w.Code != http.StatusOK || ask().Code != http.StatusOK {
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
