package api_test

import (
	"bytes"
	"context"
	"errors"
	"log"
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
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	if _, err := m.db.Exec(`UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,org_id) SELECT 'svc','a1',id,'Robot','reader',?,?,org_id FROM drive_workspaces WHERE org_id='org-a' LIMIT 1`, "svc-hash", time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	tokens := func() int {
		return m.count(t, `SELECT COUNT(*) FROM drive_service_tokens WHERE id='svc' AND revoked=false`)
	}
	if tokens() != 1 {
		t.Fatal("no service token to end")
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
	if w := postLogout(m.srv, f.logoutToken(t, "sub-a1", sid+".b")); w.Code != http.StatusOK || works() != http.StatusOK || tokens() != 1 {
		t.Fatalf("another org's token: %d, device %d, %d service tokens", w.Code, works(), tokens())
	}
	// Nor does it hold up what the account issues in its own org, even in the same second.
	d := m.st.Drive()
	login := drive.WithLogin(context.Background(), drive.Login{TokenHash: crypto.SHA256Hex([]byte(m.session["a1"].Value))})
	approveEarlier := func() error { // as if before the sign-out
		d.SetClock(func() time.Time { return time.Now().Add(-time.Minute) })
		defer d.SetClock(nil)
		_, err := d.ApprovePhone(login, "a1")
		return err
	}
	if err := approveEarlier(); err != nil {
		t.Fatalf("another org's token refused a link: %v", err)
	}
	f.org = "org-a"
	if w := postLogout(m.srv, f.logoutToken(t, "sub-a1", sid+".a")); w.Code != http.StatusOK || works() != http.StatusUnauthorized || tokens() != 0 {
		t.Fatalf("its own org's token: %d, device %d, %d service tokens", w.Code, works(), tokens())
	}
	if err := approveEarlier(); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("a link approved before its own org's sign-out: %v, want ErrDenied", err)
	}
}

// A device logout that names another org than the account's own is recorded there without the account, and
// reported, also when the account has nothing left but an expired phone.
func TestDeviceLogoutNamingAnotherOrgIsReported(t *testing.T) { // not parallel: newFakeKySignOn, the log
	m, f := multiSSO(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
	stepUpSession(t, m.st, m.session["a1"], "")
	linkSigned(t, m.srv, m.session["a1"], api.DeviceOriginForTest(m.srv))
	m.exec(t, `UPDATE drive_devices SET platform='android',revoked_at=unixepoch(),wipe=7`)
	m.exec(t, `DELETE FROM drive_service_tokens`)
	own := func() int {
		return m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='auth.sso_backchannel_logout' AND resource='device' AND user_id='a1'`)
	}
	post := func(org string) string {
		t.Helper()
		var out bytes.Buffer
		defer log.SetOutput(log.Writer())
		log.SetOutput(&out)
		f.org = org
		if w := postLogout(m.srv, f.logoutToken(t, "sub-a1", "devices."+strconv.FormatInt(time.Now().Unix(), 10)+"."+org)); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", org, w.Code, w.Body)
		}
		return out.String()
	}
	if said := post("org-b"); !strings.Contains(said, "ALERT sso: back-channel logout for the devices of a1 names another org") || own() != 0 || m.mismatches(t, "logout") != 1 {
		t.Fatalf("another org: %q, %d records of the account, %d mismatches", said, own(), m.mismatches(t, "logout"))
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE wipe=7`); n != 1 {
		t.Fatal("another org's token reached the phone")
	}
	if said := post("org-a"); strings.Contains(said, "ALERT") || own() != 1 {
		t.Fatalf("its own org: %q, %d records of the account", said, own())
	}
}

// The notice counts whole seconds. A device linked a second before the sign-out or in the same
// second is disconnected, one linked a second later stays: its step-up from that second counts,
// not the older sign-in.
func TestDeviceLogoutCountsWholeSeconds(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer, "client", true
	srv = api.NewServer(cfg, st)
	c := sessionCookie(ssoLogin(t, srv, f, "alice", "sid-a1"))
	for _, tt := range []struct {
		name   string
		offset int64 // the sign-out, relative to the second the device was linked in
		want   int
	}{
		{"linked a second before the sign-out", 1, http.StatusUnauthorized},
		{"linked in the same second", 0, http.StatusUnauthorized},
		{"linked a second after the sign-out", -1, http.StatusOK},
	} {
		var device string
		var at int64
		for try := 0; device == ""; try++ { // step-up, approval and redemption within one second
			time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
			at = time.Now().Unix() // before the step-up: a second that starts after it must count as too slow
			stepUpSession(t, st, c, "approve")
			device = redeemToken(t, srv, approveStepped(t, srv, c))
			if time.Now().Unix() != at {
				if device = ""; try == 5 {
					t.Fatal("too slow to link a device within one second")
				}
			}
		}
		time.Sleep(time.Until(time.Unix(at+2, 0))) // the token's own iat must not be the limit
		if w := postLogout(srv, f.logoutToken(t, "alice", "devices."+strconv.FormatInt(at+tt.offset, 10)+".r")); w.Code != http.StatusOK {
			t.Fatalf("%s: logout %d", tt.name, w.Code)
		}
		if w := send(t, srv, http.MethodGet, "/api/drive/device", "", nil, device); w.Code != tt.want {
			t.Fatalf("%s: %d, want %d", tt.name, w.Code, tt.want)
		}
	}
}
