package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

const linkVerifier = "M25iVXpKU3puUjFaYWg3T1NDTDQtcW1ROUY5YXlwalNoc0hhakxifmZHag"

func linkChallenge() string {
	h := sha256.Sum256([]byte(linkVerifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func approveBody(redirect string) string {
	b, _ := json.Marshal(map[string]string{"redirect": redirect, "challenge": linkChallenge(), "state": "st-123", "name": "Work laptop", "platform": "linux"})
	return string(b)
}

// approve returns the code the server put in the loopback redirect.
// stepUpFor re-proves a local test user's password for one bound action.
func stepUpFor(t *testing.T, srv *api.Server, cookie *http.Cookie, action string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": "SuperSecretPass123!", "action": action})
	if got := send(t, srv, "POST", "/api/auth/step-up", string(body), cookie, ""); got.Code != http.StatusOK {
		t.Fatalf("step-up for %q: %d %s", action, got.Code, got.Body.String())
	}
}

// sendApprove posts a device approval after the single-use step-up it needs.
func sendApprove(t *testing.T, srv *api.Server, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	stepUpFor(t, srv, cookie, "approve")
	return send(t, srv, "POST", "/api/devices/approve", body, cookie, "")
}

func approve(t *testing.T, srv *api.Server, cookie *http.Cookie) string {
	t.Helper()
	stepUpFor(t, srv, cookie, "approve")
	return approveStepped(t, srv, cookie)
}

// approveStepped approves with a step-up the caller already made.
func approveStepped(t *testing.T, srv *api.Server, cookie *http.Cookie) string {
	t.Helper()
	out := send(t, srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), cookie, "")
	var got struct{ Redirect string }
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil {
		t.Fatalf("approve %d %s", out.Code, out.Body.String())
	}
	u, err := url.Parse(got.Redirect)
	if err != nil || u.Host != "127.0.0.1:53682" || u.Path != "/cb" || u.Query().Get("state") != "st-123" || u.Query().Get("code") == "" || u.Fragment != "" {
		t.Fatalf("redirect %q", got.Redirect)
	}
	return u.Query().Get("code")
}

func redeem(srv *api.Server, code, verifier string) *httptest.ResponseRecorder {
	return redeemDevice(srv, url.Values{"code": {code}, "verifier": {verifier}})
}

// stepUpSession records a bound step-up on cookie's session directly in the store for
// multi-tenant fixture tests that do not exercise the SSO callback itself.
func stepUpSession(t *testing.T, st store.Store, cookie *http.Cookie, action string) {
	t.Helper()
	if err := st.Sessions().StepUp(t.Context(), crypto.SHA256Hex([]byte(cookie.Value)), time.Now().UTC(), action); err != nil {
		t.Fatalf("seed step-up %q: %v", action, err)
	}
}

func linkDevice(t *testing.T, srv *api.Server, cookie *http.Cookie) string {
	t.Helper()
	return redeemToken(t, srv, approve(t, srv, cookie))
}

func redeemToken(t *testing.T, srv *api.Server, code string) string {
	t.Helper()
	out := redeem(srv, code, linkVerifier)
	var got struct {
		Token, User string
		DevicesURL  string `json:"devices_url"`
	}
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil || !strings.HasPrefix(got.Token, "kyd_") || got.User == "" || got.DevicesURL == "" {
		t.Fatalf("token %d %s", out.Code, out.Body.String())
	}
	return got.Token
}

func rawDB(t *testing.T, cfg *config.Config, q string, args ...any) {
	t.Helper()
	db := testdb.Open(t, cfg.Database)
	defer db.Close()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func TestDeviceLink(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	user := loginAs(t, srv, st, "linker", "user")
	expect := func(got *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if got.Code != code {
			t.Fatalf("%s: %d, want %d: %s", what, got.Code, code, got.Body.String())
		}
	}

	// Approval needs a session and its CSRF token; nothing approves on a GET.
	expect(send(t, srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), nil, ""), 401, "no session")
	noCSRF := httptest.NewRequest("POST", "/api/devices/approve", strings.NewReader(approveBody("http://127.0.0.1:53682/cb")))
	noCSRF.AddCookie(user)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, noCSRF)
	expect(rec, 403, "no CSRF token")
	crossSite := httptest.NewRequest("POST", "/api/devices/approve", strings.NewReader(approveBody("http://127.0.0.1:53682/cb")))
	crossSite.AddCookie(user)
	api.SignCSRFForTest(srv, crossSite)
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, crossSite)
	expect(rec, 403, "cross-site")
	if got := send(t, srv, "GET", "/api/devices/approve?"+url.Values{"redirect": {"http://127.0.0.1:53682/cb"}}.Encode(), "", user, ""); got.Code == 200 {
		t.Fatalf("GET approved: %s", got.Body.String())
	}

	for _, redirect := range []string{"http://localhost:53682/cb", "http://127.0.0.1/cb", "http://[::1]/cb", "http://evil.example:53682/cb", "http://user@127.0.0.1:53682/cb", "http://127.0.0.1:53682/cb#x", "https://127.0.0.1:53682/cb"} {
		expect(sendApprove(t, srv, approveBody(redirect), user), 400, redirect)
	}
	expect(sendApprove(t, srv, strings.Replace(approveBody("http://127.0.0.1:53682/cb"), `"state":"st-123"`, `"state":""`, 1), user), 400, "no state")

	// Wrong verifier, reuse and expiry are refused; a wrong verifier also burns the code.
	code := approve(t, srv, user)
	expect(redeem(srv, code, strings.Repeat("A", 43)), 400, "wrong verifier")
	expect(redeem(srv, code, linkVerifier), 400, "after wrong verifier")
	code = approve(t, srv, user)
	expect(redeem(srv, code, linkVerifier), 200, "redeem")
	expect(redeem(srv, code, linkVerifier), 400, "reused code")
	code = approve(t, srv, user)
	rawDB(t, cfg, `UPDATE drive_device_codes SET expires=? WHERE used=0`, time.Now().Add(-time.Second).Unix())
	expect(redeem(srv, code, linkVerifier), 400, "expired code")

	// The code travels in a form body, never the URL.
	code = approve(t, srv, user)
	inURL := httptest.NewRequest("POST", "/api/devices/token?"+url.Values{"code": {code}, "verifier": {linkVerifier}}.Encode(), nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, inURL)
	expect(rec, 400, "code in URL")

	// Redemption is limited per client like login.
	for i := 0; i < 30; i++ {
		rec = redeem(srv, "guess", linkVerifier)
	}
	expect(rec, 429, "token guessing")
}

func TestDeviceToken(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	admin := loginAs(t, srv, st, "devadmin", "admin")
	user := loginAs(t, srv, st, "devuser", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "devgroup", DisplayName: "Dev", Members: []string{"usr_devuser"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_devadmin", "Team", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_devadmin", w.ID, "devgroup", "editor"); err != nil {
		t.Fatal(err)
	}
	expect := func(got *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if got.Code != code {
			t.Fatalf("%s: %d, want %d: %s", what, got.Code, code, got.Body.String())
		}
	}
	token := linkDevice(t, srv, user)

	// The token works as Bearer on the drive API, without CSRF.
	got := send(t, srv, "GET", "/api/drive/workspaces", "", nil, token)
	expect(got, 200, "workspaces")
	if !strings.Contains(got.Body.String(), w.ID) {
		t.Fatalf("workspace missing: %s", got.Body.String())
	}
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/folders", `{"name":"Synced","parent":""}`, nil, token), 201, "add folder")

	// Never a session: account, device and admin routes refuse it.
	expect(send(t, srv, "GET", "/api/devices", "", nil, token), 401, "device list")
	adminToken := linkDevice(t, srv, admin)
	expect(send(t, srv, "GET", "/api/drive/status", "", nil, adminToken), 401, "requireAdmin route")
	expect(send(t, srv, "PUT", "/api/drive/device-policy", `{"wipe_default":false,"wipe_locked":false}`, nil, adminToken), 401, "policy write")
	expect(send(t, srv, "GET", "/api/drive/workspaces?admin=true", "", nil, adminToken), 403, "administrative listing")
	expect(send(t, srv, "PUT", "/api/drive/workspaces/"+w.ID+"/grants/devgroup", `{"role":"manager"}`, nil, adminToken), 403, "admin grant change")
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/tokens", `{"name":"Robot","role":"reader"}`, nil, token), 403, "service token mint")

	// Revocation: the policy default applies, and a lock overrides the request.
	expect(send(t, srv, "GET", "/api/drive/device-policy", "", nil, token), 200, "policy read")
	if got := send(t, srv, "GET", "/api/drive/device-policy", "", user, ""); !strings.Contains(got.Body.String(), `"wipe_default":true`) || !strings.Contains(got.Body.String(), `"wipe_locked":false`) {
		t.Fatalf("default policy %s", got.Body.String())
	}
	expect(send(t, srv, "PUT", "/api/drive/device-policy", `{"wipe_default":true,"wipe_locked":true}`, user, ""), 403, "user policy write")
	expect(send(t, srv, "PUT", "/api/drive/device-policy", `{"wipe_default":true}`, admin, ""), 400, "partial policy")
	expect(send(t, srv, "PUT", "/api/drive/device-policy", `{"wipe_default":true,"wipe_locked":true}`, admin, ""), 200, "lock policy")
	var devices []struct{ ID, Name, Platform string }
	list := send(t, srv, "GET", "/api/devices", "", user, "")
	if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &devices) != nil || len(devices) != 1 || devices[0].Name != "Work laptop" || devices[0].Platform != "linux" || strings.Contains(list.Body.String(), token) {
		t.Fatalf("devices %d %s", list.Code, list.Body.String())
	}
	other := loginAs(t, srv, st, "devother", "user")
	expect(send(t, srv, "DELETE", "/api/devices/"+devices[0].ID+"?wipe=false", "", other, ""), 403, "another user's device")
	stepUpFor(t, srv, user, "wipe:"+devices[0].ID)
	expect(send(t, srv, "DELETE", "/api/devices/"+devices[0].ID+"?wipe=false", "", user, ""), 200, "revoke")
	for _, path := range []string{"/api/drive/workspaces"} {
		got = send(t, srv, "GET", path, "", nil, token)
		expect(got, 401, "revoked")
		if strings.TrimSpace(got.Body.String()) != `{"error":"device_revoked","wipe":true}` {
			t.Fatalf("locked policy ignored: %s", got.Body.String())
		}
	}

	// Unlocked, the request decides.
	expect(send(t, srv, "PUT", "/api/drive/device-policy", `{"wipe_default":true,"wipe_locked":false}`, admin, ""), 200, "unlock policy")
	second := linkDevice(t, srv, user)
	list = send(t, srv, "GET", "/api/devices", "", user, "")
	if json.Unmarshal(list.Body.Bytes(), &devices) != nil || len(devices) != 1 {
		t.Fatalf("devices %s", list.Body.String())
	}
	expect(send(t, srv, "DELETE", "/api/devices/"+devices[0].ID+"?wipe=false", "", user, ""), 200, "revoke unlocked")
	if got = send(t, srv, "GET", "/api/drive/workspaces", "", nil, second); strings.TrimSpace(got.Body.String()) != `{"error":"device_revoked","wipe":false}` {
		t.Fatalf("unlocked revoke: %s", got.Body.String())
	}

	// After 30 days a revoked token is a plain 401, after 365 one that is to wipe; so is one idle for 90 days.
	for days, want := range map[int]map[string]bool{31: {token: true, second: false}, 366: {token: false, second: false}} {
		rawDB(t, cfg, `UPDATE drive_devices SET revoked_at=? WHERE revoked_at>0`, time.Now().AddDate(0, 0, -days).Unix())
		for device, told := range want {
			got = send(t, srv, "GET", "/api/drive/workspaces", "", nil, device)
			expect(got, 401, "old revocation")
			if strings.Contains(got.Body.String(), "device_revoked") != told {
				t.Fatalf("%d days after the revocation, told %v: %s", days, told, got.Body.String())
			}
		}
	}
	idle := linkDevice(t, srv, user)
	rawDB(t, cfg, `UPDATE drive_devices SET last_used=? WHERE revoked_at=0`, time.Now().Add(-91*24*time.Hour).Unix())
	expect(send(t, srv, "GET", "/api/drive/workspaces", "", nil, idle), 401, "idle 90 days")

	// Deactivation: a plain 401 without wipe.
	live := linkDevice(t, srv, user)
	u, err := st.Users().GetUserByID(ctx, "usr_devuser")
	if err != nil {
		t.Fatal(err)
	}
	u.Status = "inactive"
	if err = st.Users().UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	for _, got := range []*httptest.ResponseRecorder{send(t, srv, "GET", "/api/drive/workspaces", "", nil, live)} {
		expect(got, 401, "deactivated")
		if strings.Contains(got.Body.String(), "wipe") {
			t.Fatalf("deactivation wipes: %s", got.Body.String())
		}
	}

}

// A device token syncs files; it never creates a share or link, so revoking it leaves nothing
// that still works.
func TestDeviceTokenCreatesNoAccess(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	admin := loginAs(t, srv, st, "accadmin", "admin")
	user := loginAs(t, srv, st, "accuser", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "accgroup", DisplayName: "Acc", Members: []string{"usr_accuser"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_accadmin", "Team", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_accadmin", w.ID, "accgroup", "manager"); err != nil {
		t.Fatal(err)
	}
	if got := send(t, srv, "PUT", "/api/drive/guest-links-policy", `{"enabled":true,"max_days":30}`, admin, ""); got.Code != 200 {
		t.Fatalf("guest policy %d", got.Code)
	}
	expect := func(got *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if got.Code != code {
			t.Fatalf("%s: %d, want %d: %s", what, got.Code, code, got.Body.String())
		}
	}
	token := linkDevice(t, srv, user)

	up := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/uploads?name=plan.docx&revision=0", "hello", nil, token)
	expect(up, 201, "device upload")
	var f struct{ ID string }
	if json.Unmarshal(up.Body.Bytes(), &f) != nil || f.ID == "" {
		t.Fatalf("upload body %s", up.Body.String())
	}
	files := "/api/drive/files/" + f.ID
	expect(send(t, srv, "PUT", files+"/shares", `{"principal_kind":"group","principal_id":"accgroup","role":"reader"}`, nil, token), 403, "device share")
	expect(send(t, srv, "POST", files+"/guest-links", `{"days":7}`, nil, token), 403, "device guest link")
	expect(send(t, srv, "PUT", "/api/drive/workspaces/"+w.ID+"/sharing", `{"editors_share":true}`, nil, token), 403, "device editors_share")
	expect(send(t, srv, "PUT", "/api/drive/workspaces/"+w.ID+"/grants/accgroup", `{"role":"manager"}`, nil, token), 403, "device grant change")

	// The same requests from the user's session succeed, so the device is what is refused.
	expect(send(t, srv, "POST", files+"/guest-links", `{"days":7}`, user, ""), 201, "session guest link")
}

func TestDeviceSelfUnlink(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "unlinker", "user")
	expect := func(got *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if got.Code != code {
			t.Fatalf("%s: %d, want %d: %s", what, got.Code, code, got.Body.String())
		}
	}
	mine, other := linkDevice(t, srv, user), linkDevice(t, srv, user)

	// Only the device's own Bearer token unlinks it: a session, or a service token cannot.
	expect(send(t, srv, "DELETE", "/api/devices/self", "", user, ""), 401, "session")
	expect(send(t, srv, "DELETE", "/api/devices/self", "", nil, "0123456789abcdef0123456789abcdef"), 401, "service-style token")
	expect(send(t, srv, "DELETE", "/api/devices/self", "", nil, ""), 401, "no credential")
	crossSite := httptest.NewRequest("DELETE", "/api/devices/self", nil)
	crossSite.Header.Set("Authorization", "Bearer "+mine)
	crossSite.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, crossSite)
	expect(rec, 403, "cross-site")

	// The presenting device is revoked without wipe whatever the request asks; the other keeps working.
	expect(send(t, srv, "DELETE", "/api/devices/self?wipe=true", "", nil, mine), 204, "self unlink")
	if got := send(t, srv, "GET", "/api/drive/workspaces", "", nil, mine); got.Code != 401 || strings.TrimSpace(got.Body.String()) != `{"error":"device_revoked","wipe":false}` {
		t.Fatalf("unlinked token: %d %s", got.Code, got.Body.String())
	}
	expect(send(t, srv, "GET", "/api/drive/workspaces", "", nil, other), 200, "other device")
	var devices []struct{ ID string }
	if list := send(t, srv, "GET", "/api/devices", "", user, ""); json.Unmarshal(list.Body.Bytes(), &devices) != nil || len(devices) != 1 {
		t.Fatalf("devices after unlink: %s", list.Body.String())
	}

	// A second call answers like any revoked token.
	got := send(t, srv, "DELETE", "/api/devices/self", "", nil, mine)
	if got.Code != 401 || strings.TrimSpace(got.Body.String()) != `{"error":"device_revoked","wipe":false}` {
		t.Fatalf("second unlink: %d %s", got.Code, got.Body.String())
	}
	expect(send(t, srv, "DELETE", "/api/devices/self", "", nil, "kyd_unknown"), 401, "unknown token")
}

// TestDeviceAccount pins kydrive-desktop Q6/Q7: the token exchange names the account's immutable
// ID, and GET /api/drive/device tells a device token, and only a device token, whose it is.
func TestDeviceAccount(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "acct", "user")
	type account struct {
		UserID      string `json:"user_id"`
		User        string
		Token       string
		IdentityKey string `json:"identity_key"`
	}
	out := redeem(srv, approve(t, srv, user), linkVerifier)
	var got account
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil || got.UserID != "usr_acct" || got.User != "acct" {
		t.Fatalf("token reply %d %s", out.Code, out.Body.String())
	}
	me := send(t, srv, "GET", "/api/drive/device", "", nil, got.Token)
	var who account
	if me.Code != 200 || json.Unmarshal(me.Body.Bytes(), &who) != nil || who.UserID != "usr_acct" || who.User != "acct" {
		t.Fatalf("device account %d %s", me.Code, me.Body.String())
	}
	// Both pinned-channel replies carry the TLS pin identity key (32-byte Ed25519, std base64).
	if raw, err := base64.StdEncoding.DecodeString(got.IdentityKey); err != nil || len(raw) != 32 || who.IdentityKey != got.IdentityKey {
		t.Fatalf("identity_key token %q device %q", got.IdentityKey, who.IdentityKey)
	}
	if got := send(t, srv, "GET", "/api/drive/device", "", user, ""); got.Code != 401 {
		t.Fatalf("a session asked whose device: %d %s", got.Code, got.Body.String())
	}
	expect := send(t, srv, "DELETE", "/api/devices/self", "", nil, got.Token)
	if expect.Code != 204 {
		t.Fatalf("unlink %d", expect.Code)
	}
	if got := send(t, srv, "GET", "/api/drive/device", "", nil, got.Token); got.Code != 401 || !strings.Contains(got.Body.String(), "device_revoked") {
		t.Fatalf("a revoked token: %d %s", got.Code, got.Body.String())
	}
}

func TestPhoneQRLink(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	user := loginAs(t, srv, st, "phoner", "user")
	expect := func(got *httptest.ResponseRecorder, code int, what string) {
		t.Helper()
		if got.Code != code {
			t.Fatalf("%s: %d, want %d: %s", what, got.Code, code, got.Body.String())
		}
	}
	phoneCode := func() string {
		t.Helper()
		out := send(t, srv, "POST", "/api/devices/phone-code", `{}`, user, "")
		var got struct {
			Link      string
			ExpiresIn int `json:"expires_in"`
		}
		expect(out, 200, "phone code")
		if json.Unmarshal(out.Body.Bytes(), &got) != nil || got.ExpiresIn != 120 {
			t.Fatalf("phone code body %s", out.Body.String())
		}
		u, err := url.Parse(got.Link)
		if err != nil || u.Scheme != "kydrive" || u.Host != "link" || u.Query().Get("srv") != cfg.Server.AppURL || u.Query().Get("code") == "" {
			t.Fatalf("link %q", got.Link)
		}
		return u.Query().Get("code")
	}
	redeemPhone := func(code, name, platform string) *httptest.ResponseRecorder {
		return redeemDevice(srv, url.Values{"grant": {"qr"}, "code": {code}, "name": {name}, "platform": {platform}})
	}

	// Showing a code needs a session; nothing is minted on a GET.
	expect(send(t, srv, "POST", "/api/devices/phone-code", `{}`, nil, ""), 401, "no session")
	if got := send(t, srv, "GET", "/api/devices/phone-code", "", user, ""); got.Code == 200 {
		t.Fatalf("GET minted a code: %s", got.Body.String())
	}

	code := phoneCode()
	expect(redeemPhone(code, "Pixel 9", "linux"), 400, "computer platform")
	expect(redeem(srv, code, linkVerifier), 400, "phone code as a computer's")
	expect(redeemPhone(code, "Pixel 9", "android"), 400, "burned by the computer attempt")

	code = phoneCode()
	out := redeemPhone(code, "Pixel 9", "android")
	expect(out, 200, "redeem phone")
	var got struct{ Token, User string }
	if json.Unmarshal(out.Body.Bytes(), &got) != nil || !strings.HasPrefix(got.Token, "kyd_") || got.User != "phoner" {
		t.Fatalf("token body %s", out.Body.String())
	}
	expect(redeemPhone(code, "Pixel 9", "android"), 400, "reused phone code")
	expect(send(t, srv, "GET", "/api/drive/device", "", nil, got.Token), 200, "device account")
	list := send(t, srv, "GET", "/api/devices", "", user, "")
	expect(list, 200, "devices")
	if !strings.Contains(list.Body.String(), `"platform":"android"`) || !strings.Contains(list.Body.String(), "Pixel 9") {
		t.Fatalf("devices %s", list.Body.String())
	}

	// The phone's code travels in a form body, never the URL.
	code = phoneCode()
	inURL := httptest.NewRequest("POST", "/api/devices/token?"+url.Values{"grant": {"qr"}, "code": {code}, "name": {"Pixel"}, "platform": {"android"}}.Encode(), nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, inURL)
	expect(rec, 400, "code in URL")
}

// Both authenticated endpoints expose the exact same directory identity. The local ID
// remains for older clients; an org is reported only when the store owns that binding.
func TestDeviceDirectoryClaims(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	m.cfg.SSO.KySignOnIssuer = "https://identity.e2e.test/tenant/"
	for _, row := range []struct{ id, sub, org string }{{"a1", "Exact:Alice", "org-a"}, {"b1", "Exact:Bob", "org-b"}} {
		stepUpSession(t, m.st, m.session[row.id], "approve")
		if _, err := m.db.Exec(`UPDATE users SET sso_provider='kysignon',sso_subject=? WHERE id=?`, row.sub, row.id); err != nil {
			t.Fatal(err)
		}
		out := redeem(m.srv, approveStepped(t, m.srv, m.session[row.id]), linkVerifier)
		var got map[string]string
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil {
			t.Fatalf("token: %d %s", out.Code, out.Body)
		}
		for key, want := range map[string]string{"issuer": strings.TrimRight(m.cfg.SSO.KySignOnIssuer, "/"), "sub": row.sub, "org_id": row.org, "user_id": row.id} {
			if got[key] != want {
				t.Errorf("token %s=%q want %q", key, got[key], want)
			}
		}
		me := send(t, m.srv, "GET", "/api/drive/device", "", nil, got["token"])
		var account map[string]string
		if me.Code != 200 || json.Unmarshal(me.Body.Bytes(), &account) != nil {
			t.Fatalf("device: %d %s", me.Code, me.Body)
		}
		for _, key := range []string{"issuer", "sub", "org_id", "user_id"} {
			if account[key] != got[key] {
				t.Errorf("device %s differs", key)
			}
		}
	}
}

// The identity on the wire must match the verified ID token, even when the operator's
// configured spelling ends in a slash (oauthFlow trims it before discovery/verification).
func TestDeviceIssuerMatchesVerifiedOIDCIssuer(t *testing.T) {
	_, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer+"/", "client", true
	srv := api.NewServer(cfg, st)
	cookie := sessionCookie(ssoLogin(t, srv, f, "ExactSubject", "sid-device"))
	if cookie == nil {
		t.Fatal("OIDC login failed")
	}
	user, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "ExactSubject")
	if err != nil {
		t.Fatal(err)
	}
	login := drive.WithLogin(context.Background(), drive.Login{TokenHash: crypto.SHA256Hex([]byte(cookie.Value)), SSOSID: "sid-device", At: time.Now()})
	code, err := st.Drive().ApproveLink(login, user.ID, "Work laptop", "linux", linkChallenge(), "http://127.0.0.1:53682/cb")
	if err != nil {
		t.Fatal(err)
	}
	out := redeem(srv, code, linkVerifier)
	var got map[string]string
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil || got["issuer"] != f.issuer || got["sub"] != "ExactSubject" || got["org_id"] != "" {
		t.Fatalf("device claims do not match ID token: %d %s", out.Code, out.Body)
	}
	me := send(t, srv, "GET", "/api/drive/device", "", nil, got["token"])
	var account map[string]string
	if me.Code != 200 || json.Unmarshal(me.Body.Bytes(), &account) != nil || account["issuer"] != f.issuer || account["sub"] != "ExactSubject" {
		t.Fatalf("account claims: %d %s", me.Code, me.Body)
	}
}
