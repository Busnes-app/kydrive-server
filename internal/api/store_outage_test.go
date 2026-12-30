package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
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

// A store that cannot answer never reads as signed out: every way in answers 503 and never runs
// the handler, while a missing or revoked credential still gets its own answer. Clients sign
// out, relink or wipe only on those answers, never on a 503.
func TestStoreOutageIsNotASignOut(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServerWith(t, func(c *config.Config) {
		c.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), WitnessURL: "https://witness.example.test"}
	})
	ctx := context.Background()
	admin := loginAs(t, srv, st, "outadmin", "admin")
	user := loginAs(t, srv, st, "outuser", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "outgroup", DisplayName: "Out", Members: []string{"usr_outuser"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_outadmin", "Team", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_outadmin", w.ID, "outgroup", "manager"); err != nil {
		t.Fatal(err)
	}
	service := strings.Repeat("s", 64)
	if _, err = st.Drive().CreateServiceToken(ctx, "usr_outuser", w.ID, "Robot", "reader", service); err != nil {
		t.Fatal(err)
	}
	origin := strings.ToLower(strings.TrimRight(cfg.Server.AppURL, "/"))
	device := linkSigned(t, srv, user, origin)
	revoked := linkSigned(t, srv, user, origin)
	rawDB(t, cfg, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE hash=?`, time.Now().Unix(), crypto.SHA256Hex([]byte(revoked.token)))
	gone := loginAs(t, srv, st, "outgone", "user")
	rawDB(t, cfg, `DELETE FROM sessions WHERE user_id='usr_outgone'`)

	expect := func(what string, got *httptest.ResponseRecorder, code int, body string) {
		t.Helper()
		if got.Code != code || !strings.Contains(got.Body.String(), body) {
			t.Fatalf("%s: %d %s, want %d with %q", what, got.Code, got.Body.String(), code, body)
		}
	}
	files := "/api/drive/workspaces/" + w.ID + "/files"

	// While the store answers, a missing or ended credential is told so.
	expect("no session", send(t, srv, "GET", files, "", nil, ""), 401, "Authentication required")
	expect("revoked session", send(t, srv, "GET", files, "", gone, ""), 401, "Authentication required")
	expect("revoked session, me", send(t, srv, "GET", "/api/auth/me", "", gone, ""), 200, `"authenticated":false`)
	expect("unknown service token", send(t, srv, "GET", files, "", nil, strings.Repeat("u", 64)), 401, "Invalid service credential")
	expect("revoked device", serve(srv, revoked.request("GET", "/api/drive/workspaces", nil)), 401, `"device_revoked"`)
	expect("revoked device, vault", serve(srv, revoked.request("GET", "/api/vault/account", nil)), 401, `"device_revoked"`)
	expect("live device", serve(srv, device.request("GET", "/api/drive/workspaces", nil)), 200, "")

	// Then the database goes away.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	unavailable := func(what string, got *httptest.ResponseRecorder) {
		t.Helper()
		expect(what, got, http.StatusServiceUnavailable, "")
		if got.Header().Get("Retry-After") == "" {
			t.Fatalf("%s: no Retry-After", what)
		}
		var out struct{ Code string }
		if json.Unmarshal(got.Body.Bytes(), &out) == nil && out.Code != "" && out.Code != "unavailable" {
			t.Fatalf("%s: code %q", what, out.Code)
		}
	}
	unavailable("session", send(t, srv, "GET", files, "", user, ""))
	unavailable("session, me", send(t, srv, "GET", "/api/auth/me", "", user, ""))
	unavailable("session, settings", send(t, srv, "GET", "/api/settings", "", user, ""))
	unavailable("session, password", send(t, srv, "POST", "/api/auth/change-password", `{"current_password":"x","new_password":"yyyyyyyyyyyyyyyy"}`, user, ""))
	unavailable("administrator", send(t, srv, "GET", "/api/backup/status", "", admin, ""))
	unavailable("service token", send(t, srv, "GET", files, "", nil, service))
	unavailable("device", serve(srv, device.request("GET", "/api/drive/workspaces", nil)))
	unavailable("device, account", serve(srv, device.request("GET", "/api/drive/device", nil)))
	unavailable("device, vault", serve(srv, device.request("GET", "/api/vault/account", nil)))
	unavailable("revoked device", serve(srv, revoked.request("GET", "/api/drive/workspaces", nil)))
}

// endFailsOnce fails its first EndSession, as a store outage would.
type endFailsOnce struct {
	store.SessionStore
	failed bool
}

func (e *endFailsOnce) EndSession(ctx context.Context, tokenHash string) error {
	if !e.failed {
		e.failed = true
		return errors.New("store unavailable")
	}
	return e.SessionStore.EndSession(ctx, tokenHash)
}

type endFailsStore struct {
	store.Store
	sessions *endFailsOnce
}

func (s *endFailsStore) Sessions() store.SessionStore { return s.sessions }

// A sign-out the store could not record is not done: 503, the cookies stay and the session
// still works, so a retry really ends it.
func TestSignOutDuringAnOutageKeepsTheSession(t *testing.T) {
	t.Parallel()
	_, base, cfg := setupTestServer(t)
	srv := api.NewServer(cfg, &endFailsStore{Store: base, sessions: &endFailsOnce{SessionStore: base.Sessions()}})
	t.Cleanup(srv.Close)
	cookie := loginAs(t, srv, base, "outsignout", "user")
	signedIn := func() bool {
		var me struct{ Authenticated bool }
		out := send(t, srv, "GET", "/api/auth/me", "", cookie, "")
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &me) != nil {
			t.Fatalf("me %d %s", out.Code, out.Body.String())
		}
		return me.Authenticated
	}
	out := send(t, srv, "POST", "/api/auth/logout", "", cookie, "")
	if out.Code != http.StatusServiceUnavailable || len(out.Result().Cookies()) != 0 {
		t.Fatalf("failed sign-out: %d %s, cookies %v", out.Code, out.Body.String(), out.Result().Cookies())
	}
	if !signedIn() {
		t.Fatal("a sign-out that failed ended the session")
	}
	out = send(t, srv, "POST", "/api/auth/logout", "", cookie, "")
	if out.Code != 200 || len(out.Result().Cookies()) == 0 {
		t.Fatalf("retried sign-out: %d %s", out.Code, out.Body.String())
	}
	if signedIn() {
		t.Fatal("the retried sign-out left the session valid")
	}
}

// Sessions are cookie-only, so a sign-out carrying a bearer token too ends the cookie's
// session, with the vault-browser device it linked, and nothing else. Both end at one commit
// (the session's logout fence) before the cookies are cleared or success is answered; a
// failed sign-out leaves both working and the cookies set.
func TestSignOutWithABearerTokenEndsBothOrNeither(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	const origin = "https://vault.example.test"
	m.cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), BrowserOrigin: origin}
	srv := api.NewServer(m.cfg, &endFailsStore{Store: m.st, sessions: &endFailsOnce{SessionStore: m.st.Sessions()}})
	t.Cleanup(srv.Close)
	f.org = "org-a"
	cookie := sessionCookie(ssoLogin(t, srv, f, "alice", "sid-both"))
	for _, action := range []string{"approve", ""} {
		if err := m.st.Sessions().StepUp(t.Context(), crypto.SHA256Hex([]byte(cookie.Value)), time.Now().UTC(), action); err != nil {
			t.Fatal(err)
		}
	}
	browser := linkVaultBrowserForTest(t, srv, cookie, origin, time.Now)
	native := linkSigned(t, srv, cookie, api.DeviceOriginForTest(srv))
	signedIn := func() bool {
		var me struct{ Authenticated bool }
		out := send(t, srv, "GET", "/api/auth/me", "", cookie, "")
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &me) != nil {
			t.Fatalf("me %d %s", out.Code, out.Body.String())
		}
		return me.Authenticated
	}
	logout := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		req.AddCookie(cookie)
		api.SignCSRFForTest(srv, req)
		req.Header.Set("Authorization", "Bearer "+browser.token)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	out := logout()
	if out.Code != http.StatusServiceUnavailable || len(out.Result().Cookies()) != 0 {
		t.Fatalf("failed sign-out: %d %s, cookies %v", out.Code, out.Body.String(), out.Result().Cookies())
	}
	if !signedIn() || vaultBrowserAccount(srv, browser, origin).Code != http.StatusOK {
		t.Fatal("a failed sign-out ended the session or its browser device")
	}
	out = logout()
	if out.Code != http.StatusOK || len(out.Result().Cookies()) == 0 {
		t.Fatalf("sign-out: %d %s", out.Code, out.Body.String())
	}
	if signedIn() {
		t.Fatal("the cookie's session is still valid")
	}
	if got := vaultBrowserAccount(srv, browser, origin).Code; got != http.StatusUnauthorized {
		t.Fatalf("the session's browser device after sign-out: %d, want 401", got)
	}
	// A linked computer is not a session: web sign-out leaves it, as before.
	if got := serve(srv, native.request(http.MethodGet, "/api/drive/device", nil)).Code; got != http.StatusOK {
		t.Fatalf("native device after web sign-out: %d", got)
	}
}

// prefsUsers fails the preference read, or runs after once it has answered.
type prefsUsers struct {
	store.UserStore
	fail  bool
	after func()
}

func (u *prefsUsers) OpenInNewTab(ctx context.Context, id string) (bool, error) {
	if u.fail {
		return false, errors.New("store unavailable")
	}
	v, err := u.UserStore.OpenInNewTab(ctx, id)
	if u.after != nil {
		u.after()
	}
	return v, err
}

type prefsStore struct {
	store.Store
	users *prefsUsers
}

func (s *prefsStore) Users() store.UserStore { return s.users }

// /api/auth/me never answers a signed-in session without its keyring scope because the store
// failed part way: a preference or org read that fails after the session read gives 503, so
// the page keeps its scope instead of asking for the passphrase.
func TestMeDuringAnOutageKeepsTheKeyringScope(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	if _, err := m.db.Exec(`UPDATE users SET sso_subject='sub-a1' WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	users := &prefsUsers{UserStore: m.st.Users()}
	srv := api.NewServer(m.cfg, &prefsStore{Store: m.st, users: users})
	t.Cleanup(srv.Close)
	me := func() *httptest.ResponseRecorder {
		return send(t, srv, "GET", "/api/auth/me", "", m.session["a1"], "")
	}
	unavailable := func(what string, got *httptest.ResponseRecorder) {
		t.Helper()
		if got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" || strings.Contains(got.Body.String(), "authenticated") {
			t.Fatalf("%s: %d %s, Retry-After %q", what, got.Code, got.Body.String(), got.Header().Get("Retry-After"))
		}
	}
	if out := me(); out.Code != 200 || !strings.Contains(out.Body.String(), `"keyring_scope":[`) || !strings.Contains(out.Body.String(), `"org-a"`) {
		t.Fatalf("me: %d %s", out.Code, out.Body.String())
	}

	users.fail = true
	unavailable("preferences", me())

	// The org read comes after the preferences: the store goes away between them.
	users.fail, users.after = false, func() { _ = m.st.Close() }
	unavailable("org", me())
}

// phoneCode asks for a phone code as cookie.
func phoneCode(t *testing.T, srv *api.Server, cookie *http.Cookie) string {
	t.Helper()
	out := send(t, srv, "POST", "/api/devices/phone-code", `{}`, cookie, "")
	var qr struct{ Link string }
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &qr) != nil {
		t.Fatalf("phone code %d %s", out.Code, out.Body.String())
	}
	u, _ := url.Parse(qr.Link)
	return u.Query().Get("code")
}

// redeemPhone redeems a phone code with a fresh P-256 key.
func redeemPhone(srv *api.Server, code string) *httptest.ResponseRecorder {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	form := url.Values{"grant": {"qr"}, "code": {code}, "name": {"Pixel 9"}, "platform": {"android"}, "publicKey": {base64.StdEncoding.EncodeToString(der)}}
	r := httptest.NewRequest("POST", "/api/devices/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return serve(srv, r)
}

// A store error while a device redeems its code is an outage, never a refusal: 503 and no
// token. Before the device is committed the code stays usable; after it, the new device is
// taken back and the spent code is refused from then on.
func TestRedeemingDuringAnOutageGivesNoToken(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	cookie := loginAs(t, srv, st, "outredeem", "user")
	devices := func() int {
		t.Helper()
		db := testdb.Open(t, cfg.Database)
		defer db.Close()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM drive_devices WHERE user_id='usr_outredeem'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	unavailable := func(what string, got *httptest.ResponseRecorder) {
		t.Helper()
		if got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" || strings.Contains(got.Body.String(), "token") {
			t.Fatalf("%s: %d %s", what, got.Code, got.Body.String())
		}
	}

	// The device row cannot be written: nothing commits, so the same code works afterwards.
	code := phoneCode(t, srv, cookie)
	rawDB(t, cfg, `ALTER TABLE drive_devices RENAME TO drive_devices_out`)
	out := redeemPhone(srv, code)
	rawDB(t, cfg, `ALTER TABLE drive_devices_out RENAME TO drive_devices`)
	unavailable("insert fails", out)
	if out = redeemPhone(srv, code); out.Code != 200 || !strings.Contains(out.Body.String(), `"token"`) {
		t.Fatalf("retry: %d %s", out.Code, out.Body.String())
	}
	if n := devices(); n != 1 {
		t.Fatalf("%d devices after the retry, want 1", n)
	}

	// The approving sign-in cannot be checked again once the device committed.
	code = phoneCode(t, srv, cookie)
	st.Drive().SetAfterRedeemHook(func() { rawDB(t, cfg, `ALTER TABLE session_logouts RENAME TO session_logouts_out`) })
	out = redeemPhone(srv, code)
	st.Drive().SetAfterRedeemHook(nil)
	rawDB(t, cfg, `ALTER TABLE session_logouts_out RENAME TO session_logouts`)
	unavailable("second approver check fails", out)
	if n := devices(); n != 1 {
		t.Fatalf("%d devices after the failed check, want the new one taken back", n)
	}
	if out = redeemPhone(srv, code); out.Code != 400 {
		t.Fatalf("spent code: %d %s", out.Code, out.Body.String())
	}
}
