package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

var errStoreDown = errors.New("store unavailable")

// faultStore fails, or runs a hook after, chosen reads of the store it wraps.
type faultStore struct {
	store.Store
	users          *faultUsers
	settings       *faultSettings
	installer      error  // InstallerAdministrator's error while set
	afterInstaller func() // runs once InstallerAdministrator has answered
}

type faultUsers struct {
	store.UserStore
	get      error  // GetUserByID's error while set
	afterGet func() // runs once GetUserByID has answered
}

func (u *faultUsers) GetUserByID(ctx context.Context, id string) (*store.User, error) {
	if u.get != nil {
		return nil, u.get
	}
	v, err := u.UserStore.GetUserByID(ctx, id)
	if u.afterGet != nil {
		u.afterGet()
	}
	return v, err
}

type faultSettings struct {
	store.SettingsStore
	prefix string // GetSetting fails for keys with this prefix while set
}

func (s *faultSettings) GetSetting(ctx context.Context, key string) (string, error) {
	if s.prefix != "" && strings.HasPrefix(key, s.prefix) {
		return "", errStoreDown
	}
	return s.SettingsStore.GetSetting(ctx, key)
}

func (s *faultStore) Users() store.UserStore        { return s.users }
func (s *faultStore) Settings() store.SettingsStore { return s.settings }
func (s *faultStore) InstallerAdministrator(ctx context.Context, id string) (bool, error) {
	if s.installer != nil {
		return false, s.installer
	}
	v, err := s.Store.InstallerAdministrator(ctx, id)
	if s.afterInstaller != nil {
		s.afterInstaller()
	}
	return v, err
}

// redeemVaultBrowser approves a vault browser as user (stepped up) and redeems its code.
func redeemVaultBrowser(t *testing.T, srv *api.Server, user *http.Cookie, origin string) *httptest.ResponseRecorder {
	t.Helper()
	digest := sha256.Sum256([]byte(linkVerifier))
	data, _ := json.Marshal(map[string]string{"redirect": origin + "/", "state": "s", "name": "Browser", "platform": "vault-browser",
		"challenge": base64.RawURLEncoding.EncodeToString(digest[:])})
	out := send(t, srv, "POST", "/api/devices/approve", string(data), user, "")
	var approval struct{ Redirect string }
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &approval) != nil {
		t.Fatalf("approval: %d %s", out.Code, out.Body)
	}
	callback, _ := url.Parse(approval.Redirect)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	form := url.Values{"code": {callback.Query().Get("code")}, "verifier": {linkVerifier}, "publicKey": {base64.StdEncoding.EncodeToString(spki)}}
	r := httptest.NewRequest("POST", "/api/vault-browser/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", origin)
	return serve(srv, r)
}

// faulty serves cfg over st through a faultStore.
func faulty(t *testing.T, cfg *config.Config, st store.Store) (*api.Server, *faultStore) {
	t.Helper()
	f := &faultStore{Store: st, users: &faultUsers{UserStore: st.Users()}, settings: &faultSettings{SettingsStore: st.Settings()}}
	srv := api.NewServer(cfg, f)
	t.Cleanup(srv.Close)
	return srv, f
}

// unavailable fails unless got is a 503 with Retry-After: a store error is never a refusal.
func unavailable(t *testing.T, what string, got *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" {
		t.Fatalf("%s: %d %s (Retry-After %q), want 503", what, got.Code, got.Body.String(), got.Header().Get("Retry-After"))
	}
}

// A guest link whose policy cannot be read is unavailable, not a link that does not exist.
func TestGuestLinksDuringAnOutage(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	srv, f := faulty(t, cfg, st)
	if got := send(t, srv, "POST", "/api/public/links/view", `{"token":"x"}`, nil, ""); got.Code != http.StatusNotFound {
		t.Fatalf("guest links off: %d, want 404", got.Code)
	}
	f.settings.prefix = "drive_guest"
	unavailable(t, "policy unreadable", send(t, srv, "POST", "/api/public/links/view", `{"token":"x"}`, nil, ""))
}

// A public link is refused to an installer administrator, and to an unreadable installer
// record, but a store error is unavailable.
func TestPublicLinkDuringAnOutage(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	srv, f := faulty(t, cfg, st)
	owner := loginAs(t, srv, st, "outsharer", "user")
	f.installer = errStoreDown
	unavailable(t, "installer check fails", send(t, srv, "POST", "/api/public-links", `{"size":5}`, owner, ""))
	f.installer = store.ErrInstallerRecord
	if got := send(t, srv, "POST", "/api/public-links", `{"size":5}`, owner, ""); got.Code != http.StatusForbidden {
		t.Fatalf("unreadable installer record: %d %s, want 403", got.Code, got.Body.String())
	}
	f.installer = nil
	if got := send(t, srv, "POST", "/api/public-links", `{"size":5}`, owner, ""); got.Code != http.StatusCreated && got.Code != http.StatusOK {
		t.Fatalf("store back: %d %s", got.Code, got.Body.String())
	}
}

// A vault browser whose org cannot be read after it redeemed its code gets no token and is
// told to try again, not that it may not link.
func TestVaultBrowserTokenDuringAnOutage(t *testing.T) { // not parallel: newFakeKySignOn
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 3600})
	srv, f := faulty(t, x.cfg, x.st)
	stepUpSession(t, x.st, x.user, "approve")
	f.users.afterGet = func() { rawDB(t, x.cfg, `ALTER TABLE users RENAME COLUMN org_id TO org_id_out`) }
	got := redeemVaultBrowser(t, srv, x.user, x.app)
	f.users.afterGet = nil
	rawDB(t, x.cfg, `ALTER TABLE users RENAME COLUMN org_id_out TO org_id`)
	unavailable(t, "org unreadable", got)
	if strings.Contains(got.Body.String(), "token") {
		t.Fatalf("a token in %s", got.Body.String())
	}
}

// The seen-heads token of an account the store cannot read is unavailable, never "sign in again".
func TestSeenTokenDuringAnOutage(t *testing.T) { // not parallel: newFakeKySignOn
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 3600})
	srv, f := faulty(t, x.cfg, x.st)
	if got := serve(srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)); got.Code != http.StatusOK {
		t.Fatalf("seen token: %d %s", got.Code, got.Body.String())
	}
	f.users.get = errStoreDown
	unavailable(t, "account unreadable", serve(srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)))
}
