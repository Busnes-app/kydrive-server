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
	"sync"
	"sync/atomic"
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
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // what stops a full link is tested with one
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

// While its people are paused, a linked device's request for a workspace's changes or snapshot is a 503
// with no data: a pause ends no access, so the computer is to wait.
// Browsers keep the 403 and its code, a role taken away is still a 403, and a revocation comes first.
func TestPausedSyncIsAnOutage(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	c := newCredentials(t, m)
	workspace := m.ids["org-a"]["workspace"]
	base := "/api/drive/workspaces/" + workspace
	sync := []string{base + "/changes?after=0", base + "/snapshot"}
	device := func(path string) *httptest.ResponseRecorder {
		return serve(m.srv, c.device.request("GET", path, nil))
	}
	work := func(when string) {
		t.Helper()
		for _, path := range sync {
			if got := device(path); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), m.ids["org-a"]["file"]) {
				t.Fatalf("%s, %s: %d %s", when, path, got.Code, got.Body)
			}
		}
	}
	work("before")
	for _, stop := range []struct{ name, on, off string }{
		{"suspended", `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`},
		{"turned off", `UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`, `UPDATE drive_orgs SET enabled=1 WHERE id='org-a'`},
		{"turned off for the person", `UPDATE users SET status='paused' WHERE id='a1'`, `UPDATE users SET status='active' WHERE id='a1'`},
	} {
		m.exec(t, stop.on)
		for _, path := range sync {
			got := device(path)
			unavailable(t, stop.name+", "+path, got)
			if strings.Contains(got.Body.String(), m.ids["org-a"]["file"]) || got.Header().Get("Retry-After") == "" {
				t.Errorf("%s, %s: %v %s", stop.name, path, got.Header(), got.Body)
			}
			orgNotActive(t, stop.name+", browser, "+path, send(t, m.srv, "GET", path, "", c.cookie, ""))
		}
		orgNotActive(t, stop.name+", another route", device("/api/drive/workspaces"))
		m.exec(t, stop.off)
		work("after " + stop.name)
	}

	// The person's place in the workspace is taken away: that is no pause.
	m.exec(t, `DELETE FROM group_members WHERE group_id=? AND user_id='a1'`, m.ids["org-a"]["group"])
	for _, path := range sync {
		if got := device(path); got.Code != http.StatusForbidden && got.Code != http.StatusNotFound {
			t.Errorf("no role, %s: %d %s", path, got.Code, got.Body)
		}
	}

	// An ordered erase is told during a pause too.
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	m.exec(t, `UPDATE drive_devices SET revoked_at=?,wipe=1 WHERE hash=?`, time.Now().Unix(), crypto.SHA256Hex([]byte(c.device.token)))
	for _, path := range sync {
		if got := device(path); got.Code != http.StatusUnauthorized || strings.TrimSpace(got.Body.String()) != `{"error":"device_revoked","wipe":true}` {
			t.Errorf("revoked while suspended, %s: %d %s", path, got.Code, got.Body)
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
	// revoked also checks what every device route says: wipe the files, keep them, or no more than
	// to an unknown device.
	const wiped, kept, expired = `{"error":"device_revoked","wipe":true}`, `{"error":"device_revoked","wipe":false}`, `{"error":"Invalid device credential"}`
	revoked := func(t *testing.T, when string, c *credentials, want string) {
		t.Helper()
		for what, got := range c.answers() {
			body := got.Body.String()
			switch {
			case strings.HasPrefix(what, "device"):
				if got.Code != http.StatusUnauthorized || strings.TrimSpace(body) != want {
					t.Fatalf("%s, %s: %d %s, want %s", when, what, got.Code, body, want)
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
		if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 3, "org-a")); w.Code != http.StatusServiceUnavailable || status() != "paused at 2" {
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
	told := func(reason string) string {
		if reason == `"sign_in_again"` {
			return expired
		}
		return wiped
	}
	for name, reason := range map[string]string{"access ended": `"access_ended"`, "no reason": "", "unknown reason": `"new_reason"`, "wrong type": `7`, "null": `null`, "sign in again": `"sign_in_again"`} {
		t.Run(name, func(t *testing.T) {
			_, c, send := setup(t)
			send("user.updated", false, 2, reason)
			revoked(t, name, c, told(reason))
		})
		t.Run(name+" while paused", func(t *testing.T) {
			_, c, send := setup(t)
			send("user.updated", false, 2, `"org_not_active"`)
			c.paused("app off")
			send("user.updated", false, 3, reason)
			revoked(t, name, c, told(reason))
		})
	}
	t.Run("two-step reset", func(t *testing.T) {
		_, c, send := setup(t)
		send("user.mfa_reset", true, 1, "")
		revoked(t, "two-step reset", c, expired)
		send("user.updated", false, 2, `"access_ended"`)
		revoked(t, "disabled later", c, wiped)
	})
	// KyIdentity's servers each have their own clock: up to 10 s after the reset counts as before it.
	resetAt := func(t *testing.T, m *multiAPI, at time.Time) {
		t.Helper()
		body := strings.TrimSuffix(scimBody("sub-a1", true, 1, "org-a"), "}") + fmt.Sprintf(`,"ky_event_at":%d}`, at.Unix())
		if w := hook(t, m.srv, "user.mfa_reset", body); w.Code != http.StatusOK {
			t.Fatalf("reset: %d %s", w.Code, w.Body)
		}
	}
	t.Run("two-step reset, linked 9 s after", func(t *testing.T) {
		m, c, _ := setup(t)
		resetAt(t, m, time.Now().Add(-9*time.Second))
		revoked(t, "two-step reset", c, expired)
	})
	t.Run("two-step reset, linked 11 s after", func(t *testing.T) {
		at := time.Now().Add(-11 * time.Second)
		m, c, _ := setup(t)
		resetAt(t, m, at)
		c.work("a reset 11 s before")
	})
	t.Run("deleted while paused", func(t *testing.T) {
		_, c, send := setup(t)
		send("user.updated", false, 2, `"org_not_active"`)
		send("user.deleted", false, 3, `"org_not_active"`) // never has one; it would change nothing
		revoked(t, "deleted", c, wiped)
	})
	t.Run("erased", func(t *testing.T) { // more in TestPhoneOfAnErasedMember
		m, c, send := setup(t)
		send("user.erased", false, 2, "")
		if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
		revoked(t, "erased", c, wiped)
	})
	// Offline through both, the phone hears only that it must be linked again. The person reaches their
	// files (encrypted ones: TestEditorIsBackAfterBeingDisabled) and links it.
	t.Run("disabled, then enabled again", func(t *testing.T) {
		m, f := multiSSO(t)
		m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
		c, d := newCredentials(t, m), m.st.Drive()
		mine, err := d.EnsurePersonalWorkspace(t.Context(), "a1")
		if err != nil {
			t.Fatal(err)
		}
		for i, active := range []bool{false, true} {
			if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", active, 2+i, "org-a")); w.Code != http.StatusOK {
				t.Fatalf("active %v: %d %s", active, w.Code, w.Body)
			}
		}
		revoked(t, "enabled again", c, kept)
		f.org = "org-a"
		cookie := sessionCookie(ssoLogin(t, m.srv, f, "sub-a1", "sid-2"))
		if cookie == nil {
			t.Fatal("no sign-in")
		}
		for _, path := range []string{"/api/drive/workspaces/" + mine + "/files", "/api/drive/files/" + m.ids["org-a"]["file"]} {
			if got := send(t, m.srv, "GET", path, "", cookie, ""); got.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", path, got.Code, got.Body)
			}
		}
		stepUpSession(t, m.st, cookie, "")
		phone := linkSigned(t, m.srv, cookie, api.DeviceOriginForTest(m.srv))
		if got := serve(m.srv, phone.request("GET", "/api/drive/device", nil)); got.Code != http.StatusOK {
			t.Fatalf("linked again: %d %s", got.Code, got.Body)
		}
	})
	t.Run("whether the access is back cannot be read", func(t *testing.T) {
		m, c, send := setup(t)
		send("user.updated", false, 2, `"access_ended"`)
		held := func(when string) {
			t.Helper()
			for what, got := range c.answers() {
				if strings.HasPrefix(what, "device") {
					unavailable(t, when+", "+what, got)
				}
			}
		}
		m.exec(t, `UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil)
		held("the cell is held")
		m.exec(t, `UPDATE server_settings SET value=? WHERE key=?`, polledNow(), drive.OrgsFreshUntil)
		revoked(t, "read again", c, wiped)
		d := m.st.Drive()
		if err := d.HoldOrg(t.Context(), "org-a"); err != nil {
			t.Fatal(err)
		}
		held("the org is held")
		holds, err := d.OrgHolds(t.Context())
		if err == nil {
			err = d.ReleaseOrgs(t.Context(), holds)
		}
		if err != nil {
			t.Fatal(err)
		}
		revoked(t, "the org's status read again", c, wiped)
	})
	t.Run("ended stays ended", func(t *testing.T) {
		m, c, send := setup(t)
		send("user.updated", false, 2, `"access_ended"`)
		// The person is back while the app is off: what was revoked stays so, and the account is
		// served once the app is on.
		send("user.updated", false, 3, `"org_not_active"`)
		revoked(t, "app off after access ended", c, wiped)
		if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='a1' AND status='inactive'`); n != 1 {
			t.Fatal("a pause replaced an ended access")
		}
		send("user.updated", true, 4, "")
		revoked(t, "active again", c, kept)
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

// mayOpen is KyIdentity's answer about what a person may open: KyDrive, or nothing.
func mayOpen(t *testing.T, sub string, kydrive bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("sub"); got != sub {
			t.Errorf("asked about %q, want %q", got, sub)
		}
		if !kydrive {
			w.Write([]byte(`{"apps":[]}`))
			return
		}
		w.Write([]byte(`{"apps":[{"id":"kydrive","name":"KyDrive","url":"https://drive.example.test/"}]}`))
	}
}

// countingTransport counts the questions about a person under way: the most at once.
type countingTransport struct {
	http.RoundTripper
	running, most atomic.Int32
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/suite/apps" {
		n := c.running.Add(1)
		defer c.running.Add(-1)
		for {
			if old := c.most.Load(); n <= old || c.most.CompareAndSwap(old, n) {
				break
			}
		}
	}
	return c.RoundTripper.RoundTrip(r)
}

// The logout of a stopped org can come before the account's own update, without it, or late, and
// while KyIdentity's org list cannot be read. The person's sign-ins, computers, phones and service
// tokens are refused from the first notice on, together, and nothing is told that it was revoked.
func TestLogoutBeforeTheAccountUpdate(t *testing.T) { // not parallel: newFakeKySignOn
	setup := func(t *testing.T) (*multiAPI, *fakeKySignOn, *credentials) {
		m, f := multiSSO(t)
		f.org = "org-a"
		m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1',directory_rev=1 WHERE id='a1'`)
		c := newCredentials(t, m)
		m.exec(t, `UPDATE sessions SET sso_sid='sid-1' WHERE token_hash=?`, crypto.SHA256Hex([]byte(c.cookie.Value)))
		c.work("before")
		return m, f, c
	}
	// ended is every request refused as expired, and none as revoked.
	ended := func(t *testing.T, when string, c *credentials) {
		t.Helper()
		for what, got := range c.answers() {
			if strings.Contains(got.Body.String(), "device_revoked") || got.Code != http.StatusUnauthorized && !strings.Contains(got.Body.String(), `"authenticated":false`) {
				t.Fatalf("%s, %s: %d %s, want ended as expired", when, what, got.Code, got.Body)
			}
		}
	}
	held := func(t *testing.T, when string, c *credentials) {
		t.Helper()
		for what, got := range c.answers() {
			unavailable(t, when+", "+what, got)
		}
	}
	unspent := func(t *testing.T, m *multiAPI) {
		t.Helper()
		if n := m.count(t, `SELECT COUNT(*) FROM sso_logout_tokens WHERE jti='j1'`); n != 0 {
			t.Fatal("the notice was spent")
		}
	}
	badGateway := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }

	for _, sid := range []string{"sid-1", ""} {
		t.Run("off for everyone, sid "+sid, func(t *testing.T) {
			m, f, c := setup(t)
			f.access = mayOpen(t, "sub-a1", false)
			notice := f.reasonToken(t, "sub-a1", sid, "j1", "org_not_active")
			stop := time.Now() // the pause is no earlier, however slow the steps before the return are
			for range 2 {
				if w := postLogout(m.srv, notice); w.Code != http.StatusOK {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				c.paused("update withheld")
			}
			unspent(t, m)
			if got := ssoLogin(t, m.srv, f, "sub-a1", "sid-1"); sessionCookie(got) != nil {
				t.Fatal("signed in to a stopped app")
			}
			// The withheld update, then the one that lifts it; or only that one.
			if sid != "" {
				if w := hook(t, m.srv, "user.updated", reasonBody("sub-a1", false, 2, "org-a", `"org_not_active"`)); w.Code != http.StatusOK {
					t.Fatalf("the update: %d %s", w.Code, w.Body)
				}
				c.paused("the update")
			}
			back := func() *httptest.ResponseRecorder {
				return hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 3, "org-a"))
			}
			if sid == "" { // it may have been sent before the stop: for a minute it has to come again
				for _, after := range []time.Duration{0, 59 * time.Second} {
					api.SetClockForTest(m.srv, func() time.Time { return stop.Add(after) })
					w := back()
					unavailable(t, "the return, too soon", w)
					if w.Header().Get("Retry-After") != "60" {
						t.Fatalf("Retry-After %q", w.Header().Get("Retry-After"))
					}
					c.paused("the return, too soon")
				}
				api.SetClockForTest(m.srv, func() time.Time { return time.Now().Add(61 * time.Second) })
			} else if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 1, "org-a")); w.Code != http.StatusOK {
				t.Fatalf("an older update: %d %s", w.Code, w.Body)
			} else {
				c.paused("an older update")
			}
			if w := back(); w.Code != http.StatusOK {
				t.Fatalf("the return: %d %s", w.Code, w.Body)
			}
			c.work("app on again")
		})
	}
	t.Run("the person's own access ended after all", func(t *testing.T) {
		m, f, _ := setup(t)
		f.access = mayOpen(t, "sub-a1", false)
		if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if w := hook(t, m.srv, "user.updated", reasonBody("sub-a1", false, 2, "org-a", `"access_ended"`)); w.Code != http.StatusOK {
			t.Fatalf("the update: %d %s", w.Code, w.Body)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE revoked_at=0`); n != 0 {
			t.Fatal("a device outlived the person's access")
		}
	})
	for name, access := range map[string]http.HandlerFunc{
		"": mayOpen(t, "sub-a1", true),
		// Someone who may not open KyDrive gets an empty list, whatever else they may open.
		", KyDrive hidden in the launcher": func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"apps":[{"id":"kypost","name":"KyPost","url":"https://mail.example.test/"}]}`))
		},
	} {
		t.Run("late: the stop is over"+name, func(t *testing.T) {
			m, f, c := setup(t)
			f.access = access
			if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			c.work("a late notice")
			unspent(t, m)
		})
	}
	// An update that comes during the question can be older than the answer or newer: KyIdentity is
	// asked again, and what never settles has no answer.
	for name, tc := range map[string]struct {
		updates int
		open    bool
		want    func(*testing.T, string, *credentials)
	}{
		"newer":     {1, true, func(_ *testing.T, when string, c *credentials) { c.work(when) }},
		"older":     {1, false, func(_ *testing.T, when string, c *credentials) { c.paused(when) }},
		"every one": {99, false, ended},
	} {
		t.Run("an update comes during the question: "+name, func(t *testing.T) {
			m, f, c := setup(t)
			asked := 0
			f.access = func(w http.ResponseWriter, r *http.Request) {
				if asked++; asked <= tc.updates {
					if w := hook(t, m.srv, "user.updated", scimBody("sub-a1", true, 4+asked, "org-a")); w.Code != http.StatusOK {
						t.Errorf("the update: %d %s", w.Code, w.Body)
					}
				}
				mayOpen(t, "sub-a1", tc.open && asked > tc.updates)(w, r)
			}
			if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			tc.want(t, name, c)
			if want := min(tc.updates+1, 3); asked != want {
				t.Fatalf("asked %d times, want %d", asked, want)
			}
		})
	}
	// KyIdentity repeats a notice it got no answer to, each time as a new token. Once carried out,
	// a repeat ends nothing while KyIdentity cannot be asked: not what was kept, nor what was
	// signed in and linked since.
	for name, first := range map[string]http.HandlerFunc{"kept": mayOpen(t, "sub-a1", true), "ended": badGateway} {
		t.Run("repeated during an outage, first "+name, func(t *testing.T) {
			m, f, c := setup(t)
			post := func(sid, jti string) {
				t.Helper()
				if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid, jti, "org_not_active")); w.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", jti, w.Code, w.Body)
				}
			}
			f.access = first
			post("sid-1", "j1")
			if name == "ended" {
				ended(t, "the first", c)
				time.Sleep(1100 * time.Millisecond) // the logout's cutoff rounds up a second
				user, err := m.st.Users().GetUserByID(t.Context(), "a1")
				if err != nil {
					t.Fatal(err)
				}
				if m.session["a1"], err = api.IssueSessionForTest(m.srv, t.Context(), user); err != nil {
					t.Fatal(err)
				}
				m.exec(t, `DELETE FROM drive_service_tokens`)
				c = newCredentials(t, m)
				m.exec(t, `UPDATE sessions SET sso_sid='sid-2' WHERE token_hash=?`, crypto.SHA256Hex([]byte(c.cookie.Value)))
			}
			f.access = badGateway
			other := api.NewServer(m.cfg, m.st)
			for i := range 3 {
				if w := postLogout(other, f.reasonToken(t, "sub-a1", "sid-1", "again-"+strconv.Itoa(i), "org_not_active")); w.Code != http.StatusOK {
					t.Fatalf("repeat %d: %d %s", i, w.Code, w.Body)
				}
				c.work("repeated")
			}
			if name == "ended" { // another sign-in's notice is no repeat
				post("sid-2", "j2")
				ended(t, "another notice", c)
				return
			}
			// Nor is one that comes after KyIdentity gave up repeating.
			for _, late := range []struct {
				after time.Duration
				left  int
			}{{19 * time.Minute, 1}, {21 * time.Minute, 0}} {
				api.SetClockForTest(m.srv, func() time.Time { return time.Now().Add(late.after) })
				post("sid-1", "late-"+late.after.String())
				if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE revoked_at=0`); n != late.left {
					t.Fatalf("after %s: %d devices left, want %d", late.after, n, late.left)
				}
			}
		})
	}
	// Only a notice of the same kind is a repeat: one about the linked devices, the whole account and
	// one sign-in are three.
	for _, tc := range []struct {
		name, first, second string
		access              http.HandlerFunc // for the first
	}{
		{"devices ended, then the account", "devices", "", badGateway},
		{"devices kept, then the account", "devices", "", mayOpen(t, "sub-a1", true)},
		{"devices, then a sign-in", "devices", "sid-1", badGateway},
		{"the account, then a sign-in", "", "sid-1", mayOpen(t, "sub-a1", true)},
		{"a sign-in, then the account", "sid-1", "", mayOpen(t, "sub-a1", true)},
		{"the account, then devices", "", "devices", mayOpen(t, "sub-a1", true)},
		{"devices twice", "devices", "devices", mayOpen(t, "sub-a1", true)},
	} {
		t.Run("two kinds during an outage: "+tc.name, func(t *testing.T) {
			m, f, c := setup(t)
			f.access = tc.access
			for i, sid := range []string{tc.first, tc.second} {
				if sid == "devices" {
					sid = fmt.Sprintf("devices.%d.%d", time.Now().Unix(), i)
				}
				if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid, "j"+strconv.Itoa(i), "org_not_active")); w.Code != http.StatusOK {
					t.Fatalf("notice %d: %d %s", i, w.Code, w.Body)
				}
				f.access = badGateway
			}
			switch {
			case tc.name == "devices twice":
				c.work("a repeat")
			case tc.second == "devices":
				for what, got := range c.answers() {
					if session := strings.HasPrefix(what, "session"); (got.Code == http.StatusOK) != session {
						t.Fatalf("%s: %d %s", what, got.Code, got.Body)
					}
				}
			default:
				ended(t, tc.name, c)
			}
		})
	}
	// Many notices at once: few questions run together, and none holds its notice up for long.
	t.Run("many at once", func(t *testing.T) {
		m, f, c := setup(t)
		f.access = func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(20 * time.Second):
			}
		}
		// Counted where KyDrive asks: the handler above notices late that a question was given up,
		// when the next one may be there already.
		asking := &countingTransport{RoundTripper: http.DefaultTransport}
		http.DefaultTransport = asking
		t.Cleanup(func() { http.DefaultTransport = asking.RoundTripper })
		start := time.Now()
		var wg sync.WaitGroup
		for i := range 12 {
			notice := f.reasonToken(t, "sub-a1", "sid-1", "many-"+strconv.Itoa(i), "org_not_active")
			wg.Go(func() {
				if w := postLogout(m.srv, notice); w.Code != http.StatusOK {
					t.Errorf("%d %s", w.Code, w.Body)
				}
			})
		}
		wg.Wait()
		if took := time.Since(start); took > 8*time.Second || asking.most.Load() != 4 {
			t.Fatalf("took %s with %d questions at once, want about 3 s and 4", took, asking.most.Load())
		}
		ended(t, "not asked in time", c)
	})
	t.Run("another reading of the list hangs", func(t *testing.T) {
		m, f, _ := setup(t)
		reading, release := make(chan struct{}), make(chan struct{})
		f.orgFeed = func(w http.ResponseWriter, _ *http.Request) {
			close(reading)
			<-release
			w.Write([]byte(`{"orgs":[]}`))
		}
		done := make(chan error)
		go func() { done <- api.PollOrgsForTest(m.srv, context.Background()) }()
		<-reading
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if err := api.PollOrgsForTest(m.srv, ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%v, want it to stop waiting", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	// No sure answer, or an account no update would ever lift a pause of: it ends, as expired.
	for name, change := range map[string]func(*multiAPI, *fakeKySignOn){
		"the person cannot be read": func(_ *multiAPI, f *fakeKySignOn) { f.access = badGateway },
		"no updates come": func(m *multiAPI, f *fakeKySignOn) {
			f.access = mayOpen(t, "sub-a1", false)
			m.exec(t, `UPDATE users SET directory_rev=0 WHERE id='a1'`)
		},
	} {
		for _, sid := range []string{"sid-1", ""} {
			t.Run(name+", sid "+sid, func(t *testing.T) {
				m, f, c := setup(t)
				change(m, f)
				before := time.Now()
				if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid, "j1", "org_not_active")); w.Code != http.StatusOK {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				ended(t, name, c)
				if got := ssoLoginAt(t, m.srv, f, "sub-a1", "sid-1", before); sessionCookie(got) != nil {
					t.Fatal("the ended sign-in came back")
				}
				if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='a1' AND status='active'`); n != 1 {
					t.Fatal("the account was paused, and nothing would lift it")
				}
			})
		}
	}
	t.Run("the update comes meanwhile", func(t *testing.T) {
		m, f, c := setup(t)
		f.access = func(w http.ResponseWriter, _ *http.Request) {
			m.exec(t, `UPDATE users SET status='paused' WHERE id='a1'`)
			w.WriteHeader(http.StatusBadGateway)
		}
		if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		c.paused("paused during the notice")
	})

	// KyIdentity's org list cannot be read: the whole org is held, on every replica, whatever its
	// people use, until it can be. Nothing ends.
	for _, sid := range []string{"sid-1", "", "devices"} {
		for _, then := range []string{"active", "suspended"} {
			t.Run("org list down, then "+then+", sid "+sid, func(t *testing.T) {
				m, f, c := setup(t)
				other := api.NewServer(m.cfg, m.st)
				if sid == "devices" {
					sid += "." + strconv.FormatInt(time.Now().Unix(), 10) + ".a"
				}
				notice := f.reasonToken(t, "sub-a1", sid, "j1", "org_not_active")
				// KyIdentity gives up on the delivery while the list hangs.
				ctx, giveUp := context.WithCancel(t.Context())
				f.orgFeed = func(w http.ResponseWriter, _ *http.Request) { giveUp(); w.WriteHeader(http.StatusBadGateway) }
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader(url.Values{"logout_token": {notice}}.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				unavailable(t, "org list down", serve(m.srv, r))
				held(t, "org list down", c)
				unavailable(t, "the other replica", serve(other, c.device.request("GET", "/api/drive/workspaces", nil)))
				if got := ssoLogin(t, m.srv, f, "sub-a1", "sid-2"); sessionCookie(got) != nil {
					t.Fatal("signed in to an org that is held")
				}
				// Only this org, and not the staff's.
				for _, who := range []string{"b1", "staff"} {
					if got := send(t, m.srv, "GET", "/api/drive/workspaces", "", m.session[who], ""); got.Code != http.StatusOK {
						t.Fatalf("%s: %d %s", who, got.Code, got.Body)
					}
				}
				// Every repeat of the notice, and every poll that fails.
				for range 4 {
					unavailable(t, "repeated", postLogout(m.srv, notice))
					if err := api.PollOrgsForTest(m.srv, t.Context()); err == nil {
						t.Fatal("the list was read")
					}
					held(t, "repeated", c)
				}
				unspent(t, m)
				f.orgFeed, f.orgs, f.access = nil, orgList("org-a", then, 90, `{}`), mayOpen(t, "sub-a1", then == "active")
				if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
					t.Fatal(err)
				}
				for _, when := range []string{"read again", "the notice repeated"} {
					if then == "active" {
						c.work(when)
					} else {
						c.paused(when)
					}
					if w := postLogout(m.srv, notice); w.Code != http.StatusOK {
						t.Fatalf("%s: %d %s", when, w.Code, w.Body)
					}
				}
				if then == "suspended" {
					f.orgs = orgList("org-a", "active", 91, `{}`)
					if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
						t.Fatal(err)
					}
					c.work("active again")
				}
			})
		}
	}
	t.Run("a poll from before the notice releases nothing", func(t *testing.T) {
		m, f, c := setup(t)
		f.orgFeed = func(w http.ResponseWriter, _ *http.Request) {
			if err := m.st.Drive().HoldOrg(t.Context(), "org-a"); err != nil {
				t.Error(err)
			}
			w.Write([]byte(`{"orgs":[]}`))
		}
		for range 2 { // the second began with the first hold, which was made again meanwhile
			if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
				t.Fatal(err)
			}
			held(t, "an older answer", c)
		}
		f.orgFeed = nil
		if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
		c.work("a newer answer")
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

// The list of orgs does not decide the staff org, and a single-tenant install has none: there
// KyIdentity is asked about the person only.
func TestStoppedAppLogoutWithoutAnOrgList(t *testing.T) { // not parallel: newFakeKySignOn
	t.Run("staff", func(t *testing.T) {
		m, f := multiSSO(t)
		m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-staff',directory_rev=1 WHERE id='staff'`)
		if err := m.db.QueryRow(`SELECT org_id FROM users WHERE id='staff'`).Scan(&f.org); err != nil {
			t.Fatal(err)
		}
		f.down, f.access = true, mayOpen(t, "sub-staff", false)
		if w := postLogout(m.srv, f.reasonToken(t, "sub-staff", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		orgNotActive(t, "staff", send(t, m.srv, "GET", "/api/drive/workspaces", "", m.session["staff"], ""))
	})
	t.Run("single-tenant", func(t *testing.T) {
		srv, st, cfg := setupTestServer(t)
		f := newFakeKySignOn(t)
		cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = f.issuer, "client", "secret"
		cfg.SSO.KySignOnHMACSecret, cfg.SSO.AutoProvision = webhookSecret, true
		srv = api.NewServer(cfg, st)
		cookie := sessionCookie(ssoLogin(t, srv, f, "ann", "sid-1"))
		me := func() *httptest.ResponseRecorder { return send(t, srv, "GET", "/api/auth/me", "", cookie, "") }
		for _, on := range []int{2, 4} {
			api.SetClockForTest(srv, func() time.Time { return time.Now().Add(time.Duration(on) * time.Minute) })
			if w := hook(t, srv, "user.updated", scimBody("ann", true, on, "")); w.Code != http.StatusOK || !signedIn(t, srv, cookie) {
				t.Fatalf("app on at %d: %d %s", on, w.Code, w.Body)
			}
			f.access = mayOpen(t, "ann", false)
			if w := postLogout(srv, f.reasonToken(t, "ann", "sid-1", "j1", "org_not_active")); w.Code != http.StatusOK {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			orgNotActive(t, "app off", me())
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
	if err := v.st.Drive().CompleteVaultUpload(t.Context(), stage, blobs, "usr_upmgr", device, u.ID, v.signed(u.ID), drive.VaultIntent{}, v.cp, v.cfg.Vault.Witness, time.Now); !errors.Is(err, drive.ErrOrgNotActive) {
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

// What a linked device hears after a sign-out everywhere goes by the notice's reason. Told to sign in
// again, as after a password change, it is refused as any expired token, never as revoked. Access that
// somebody revoked on purpose erases its files, whether or not the link had expired. Any other notice
// only unlinks it. A pause leaves it linked.
func TestLinkedDevicesByLogoutReason(t *testing.T) { // not parallel: newFakeKySignOn
	const (
		plain    = "a plain 401"
		unlinked = `"wipe":false`
		erased   = `"wipe":true`
	)
	for name, c := range map[string]struct {
		reasons []any
		want    string
	}{
		"password change":                   {[]any{"sign_in_again"}, plain},
		"access revoked":                    {[]any{"access_revoked"}, erased},
		"password change, access revoked":   {[]any{"sign_in_again", "access_revoked"}, erased},
		"access revoked, password change":   {[]any{"access_revoked", "sign_in_again"}, erased},
		"no reason":                         {[]any{nil}, unlinked},
		"a reason this version can't know":  {[]any{"new_reason"}, unlinked},
		"password change, then no reason":   {[]any{"sign_in_again", nil}, unlinked},
		"no reason, then a password change": {[]any{nil, "sign_in_again"}, unlinked},
		"no reason, then access revoked":    {[]any{nil, "access_revoked"}, erased},
	} {
		for _, platform := range []string{"android", "windows"} {
			t.Run(name+", "+platform, func(t *testing.T) {
				m, f := multiSSO(t)
				drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
				f.org = "org-a"
				m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
				m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-b'`)
				jti := 0
				notice := func(reason any) {
					t.Helper()
					jti++
					// The token's own time: the next notice covers every link before it.
					sid := fmt.Sprintf("devices.%d.%d", time.Now().Unix(), jti)
					if w := postLogout(m.srv, f.reasonToken(t, "sub-a1", sid, fmt.Sprintf("j%d", jti), reason)); w.Code != http.StatusOK {
						t.Fatalf("reason %v: %d %s", reason, w.Code, w.Body)
					}
				}
				stepUpSession(t, m.st, m.session["a1"], "")
				device := linkSigned(t, m.srv, m.session["a1"], api.DeviceOriginForTest(m.srv))
				m.exec(t, `UPDATE drive_devices SET platform='`+platform+`'`)
				ask := func() *httptest.ResponseRecorder {
					return serve(m.srv, device.request(http.MethodGet, "/api/drive/device", nil))
				}
				m.exec(t, `UPDATE users SET status='paused' WHERE id='a1'`)
				notice("org_not_active")
				m.exec(t, `UPDATE users SET status='active' WHERE id='a1'`)
				if got := ask(); got.Code != http.StatusOK {
					t.Fatalf("after a stopped org's notice: %d", got.Code)
				}
				for _, reason := range c.reasons {
					notice(reason)
				}
				got := ask()
				revoked := strings.Contains(got.Body.String(), "device_revoked")
				if got.Code != http.StatusUnauthorized || revoked != (c.want != plain) || revoked && !strings.Contains(got.Body.String(), c.want) {
					t.Errorf("%d %s, want %s", got.Code, got.Body, c.want)
				}
			})
		}
	}
}
