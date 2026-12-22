package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
)

// KyIdentity's sign-out everywhere disconnects the account's linked devices; the sign-out of
// one login never does, and a device logout never ends a login.
func TestSignOutEverywhereDisconnectsLinkedDevices(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer, "client", true
	srv = api.NewServer(cfg, st)
	login := func(sub, sid string) *http.Cookie {
		t.Helper()
		c := sessionCookie(ssoLogin(t, srv, f, sub, sid))
		if c == nil {
			t.Fatalf("%s did not sign in", sub)
		}
		return c
	}
	link := func(c *http.Cookie) string {
		t.Helper()
		stepUpSession(t, st, c, "approve")
		return redeemToken(t, srv, approveStepped(t, srv, c))
	}
	alice, bob := login("alice", "sid-a1"), login("bob", "sid-b1")
	device, bobs := link(alice), link(bob)
	account := func(token string) *httptest.ResponseRecorder {
		return send(t, srv, http.MethodGet, "/api/drive/device", "", nil, token)
	}

	if w := postLogout(srv, f.logoutToken(t, "alice", "sid-a1")); w.Code != http.StatusOK || signedIn(t, srv, alice) {
		t.Fatalf("logout of one login: %d", w.Code)
	}
	if w := account(device); w.Code != http.StatusOK {
		t.Fatalf("an ordinary sign-out disconnected the device: %d %s", w.Code, w.Body)
	}

	alice = login("alice", "sid-a2")
	now := time.Now().Unix()
	for _, sid := range []string{"devices.", "devices.x.r", "devices.0.r", "devices.-5.r", "devices." + strconv.FormatInt(now, 10), "devices." + strconv.FormatInt(now, 10) + "."} {
		if w := postLogout(srv, f.logoutToken(t, "alice", sid)); w.Code != http.StatusBadRequest {
			t.Fatalf("sid %q: %d, want 400", sid, w.Code)
		}
	}
	at := func(when int64) string { return "devices." + strconv.FormatInt(when, 10) + ".r" }
	if w := postLogout(srv, f.logoutToken(t, "", at(now))); w.Code != http.StatusBadRequest {
		t.Fatalf("no subject: %d, want 400", w.Code)
	}
	// A late delivery speaks for the moment of the sign-out, so a device linked since stays.
	if w := postLogout(srv, f.logoutToken(t, "alice", at(now-3600))); w.Code != http.StatusOK || account(device).Code != http.StatusOK {
		t.Fatalf("a sign-out before the device was linked: %d", w.Code)
	}
	if w := postLogout(srv, f.logoutToken(t, "alice", at(now))); w.Code != http.StatusOK {
		t.Fatalf("sign-out everywhere: %d %s", w.Code, w.Body)
	}
	if w := account(device); w.Code != http.StatusUnauthorized || w.Body.String() != "{\"error\":\"device_revoked\",\"wipe\":false}\n" {
		t.Fatalf("the linked device: %d %q, want device_revoked without a wipe", w.Code, w.Body)
	}
	if !signedIn(t, srv, alice) || account(bobs).Code != http.StatusOK {
		t.Fatal("a device logout ended a login or another account's device")
	}
	recs, _, err := st.Audit().ListAuditRecords(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range recs {
		if r.Action == "auth.sso_backchannel_logout" && r.Resource == "device" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d device logout audit rows, want 2", n)
	}
}

// In multi-tenant mode a device logout reaches only the org its token names.
func TestDeviceLogoutStaysInItsOrg(t *testing.T) {
	m, f := multiSSO(t)
	if _, err := m.db.Exec(`UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	stepUpSession(t, m.st, m.session["a1"], "")
	device := linkSigned(t, m.srv, m.session["a1"], api.DeviceOriginForTest(m.srv))
	works := func() int {
		return serve(m.srv, device.request(http.MethodGet, "/api/drive/device", nil)).Code
	}
	sid := "devices." + strconv.FormatInt(time.Now().Unix(), 10)
	if w := postLogout(m.srv, f.logoutToken(t, "sub-a1", sid+".none")); w.Code != http.StatusBadRequest {
		t.Fatalf("no org: %d, want 400", w.Code)
	}
	f.org = "org-b"
	if w := postLogout(m.srv, f.logoutToken(t, "sub-a1", sid+".b")); w.Code != http.StatusOK || works() != http.StatusOK {
		t.Fatalf("another org's token: %d, device %d", w.Code, works())
	}
	f.org = "org-a"
	if w := postLogout(m.srv, f.logoutToken(t, "sub-a1", sid+".a")); w.Code != http.StatusOK || works() != http.StatusUnauthorized {
		t.Fatalf("its own org's token: %d, device %d", w.Code, works())
	}
}
