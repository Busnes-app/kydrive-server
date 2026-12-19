package api_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
)

const ssoStart = "/api/sso/kysignon/login"

// setupEnvTestServer loads config from the test's environment variables (used by tests that
// exercise environment-variable parsing alongside HTTP routing).
func setupEnvTestServer(t *testing.T) (*api.Server, store.Store, *config.Config) {
	t.Helper()
	singleTenantOnly(t)
	dir, err := os.MkdirTemp("", "drive-api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("KY_DATA_DIR", dir)
	db := migrated.Single(t)
	if db.Driver == "sqlite" {
		t.Setenv("KY_ENCRYPTION_KEY", "")
		if err := os.WriteFile(filepath.Join(dir, "encryption.key"), []byte(hex.EncodeToString(testdb.Key)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	db.DataDir = cfg.Database.DataDir
	cfg.Database = db
	cfg.Captcha.Provider = "none"
	st, err := store.Open(t.Context(), cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return api.NewServer(cfg, st), st, cfg
}

func TestSSOEmailRoute(t *testing.T) {
	t.Setenv("KYDRIVE_SSO_EMAIL_DOMAINS", " Example.COM, suite.test ")
	srv, st, cfg := setupEnvTestServer(t)
	if err := st.Users().CreateUser(t.Context(), &store.User{
		ID: "known", Username: "known", Email: "known@example.com", Role: "user", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID = true, "https://identity.test", "client"
	srv = api.NewServer(cfg, st)
	route := func(email, ip string) *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]string{"email": email})
		if err != nil {
			t.Fatal(err)
		}
		return exemptCall(t, srv, http.MethodPost, "/api/sso/route", string(body), ip, "", nil)
	}
	known := route("known@example.com", "192.0.2.1:1")
	unknown := route("unknown@EXAMPLE.COM", "192.0.2.1:1")
	if known.Code != 200 || known.Body.String() != "{\"sso\":true}\n" || unknown.Code != known.Code ||
		unknown.Body.String() != known.Body.String() || known.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("same domain: known %d %s, unknown %d %s", known.Code, known.Body, unknown.Code, unknown.Body)
	}
	for _, address := range []string{"known@outside.test", "known@other.example.com"} {
		if w := route(address, "192.0.2.1:1"); w.Code != 200 || w.Body.String() != "{\"sso\":false}\n" {
			t.Fatalf("password route: %d %s", w.Code, w.Body)
		}
	}
	if w := route("Not an email", "192.0.2.1:1"); w.Code != 400 {
		t.Fatalf("invalid email: %d %s", w.Code, w.Body)
	}
	// An office behind one address: 200 people (and 100 retries) route in the minute; past the
	// KY_RATE_LIMIT_SSO_START_PER_MINUTE default of 300 a flood is refused.
	for i := 0; i < config.DefaultSSOStartPerMinute; i++ {
		if w := route("unknown@example.com", "192.0.2.2:1"); w.Code != 200 {
			t.Fatalf("attempt %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	if w := route("known@example.com", "192.0.2.2:1"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 301: %d", w.Code)
	}
	// Password sign-in keeps its own 20-a-minute per-address window.
	login := func() int {
		return exemptCall(t, srv, http.MethodPost, "/api/auth/login", `{"username":"nobody","password":"wrong-password"}`, "192.0.2.2:1", "", nil).Code
	}
	for i := 0; i < 20; i++ {
		if code := login(); code == http.StatusTooManyRequests {
			t.Fatalf("password sign-in %d shared the routing budget", i+1)
		}
	}
	if code := login(); code != http.StatusTooManyRequests {
		t.Fatalf("password sign-in 21 answered %d, want 429", code)
	}
	// IPv6: one /64 is one address however its host bits rotate.
	for i := 0; i < config.DefaultSSOStartPerMinute; i++ {
		if w := route("unknown@example.com", fmt.Sprintf("[2001:db8:7:8::%x]:1", i+1)); w.Code != 200 {
			t.Fatalf("v6 attempt %d: %d", i+1, w.Code)
		}
	}
	if w := route("unknown@example.com", "[2001:db8:7:8:ffff::1]:1"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("a rotated host in a spent /64: %d, want 429", w.Code)
	}
	if w := route("unknown@example.com", "[2001:db8:7:9::1]:1"); w.Code != 200 {
		t.Fatalf("another /64: %d", w.Code)
	}
	cfg.SSO.Enabled = false
	if w := route("known@example.com", "192.0.2.1:1"); w.Code != 404 {
		t.Fatalf("disabled: %d", w.Code)
	}
}

func TestSelfHostedSSODirectoryDomains(t *testing.T) {
	for _, tc := range []struct {
		name, body, override string
		status               int
		routing, match       bool
	}{
		{"configured at KyIdentity", `{"domains":["xn--bcher-kva.test"]}`, "", 200, true, true},
		{"override wins", `{"domains":["xn--bcher-kva.test"]}`, "other.test", 200, true, false},
		{"older KyIdentity", "", "", 404, false, false},
		{"empty list", `{"domains":[]}`, "", 200, false, false},
		{"unavailable", "", "", 503, false, false},
		{"unreadable", `{"domains":["xn--bcher-kva.test",1]}`, "", 200, false, false},
		{"redirect refused", "", "", 302, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan struct{}, 4)
			idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- struct{}{}
				if id, secret, ok := r.BasicAuth(); r.Method != http.MethodGet || r.URL.String() != "/api/suite/email-domains" || !ok || id != "drive" || secret != "test-secret" {
					w.WriteHeader(http.StatusBadRequest)
					t.Error("expected the directory request with app credentials and no user input")
					return
				}
				if tc.status == http.StatusFound {
					w.Header().Set("Location", "/other")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(idp.Close)
			t.Setenv("KYDRIVE_SSO_EMAIL_DOMAINS", tc.override)
			_, st, cfg := setupEnvTestServer(t)
			cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = true, idp.URL, "drive", "test-secret"
			srv := api.NewServer(cfg, st)
			plain := do(t, srv, http.MethodGet, "/api/settings", nil)
			if len(calls) != 0 || strings.Contains(plain.Body.String(), "sso_domain_routing") {
				t.Fatal("ordinary settings should not consult the directory")
			}
			settings := do(t, srv, http.MethodGet, "/api/settings?sso_route=1", nil)
			if settings.Code != 200 || !strings.Contains(settings.Body.String(), `"sso_enabled":true`) ||
				strings.Contains(settings.Body.String(), `"sso_domain_routing":true`) != tc.routing || strings.Contains(settings.Body.String(), "xn--bcher") {
				t.Fatalf("login settings: %d %s", settings.Code, settings.Body)
			}
			w := exemptCall(t, srv, http.MethodPost, "/api/sso/route", `{"email":"member@bücher.test"}`, "192.0.2.1:1", "", nil)
			want, _ := json.Marshal(map[string]bool{"sso": tc.match})
			if w.Code != 200 || w.Body.String() != string(want)+"\n" {
				t.Fatalf("route: %d %s; want %s", w.Code, w.Body, want)
			}
			wantCalls := 1
			if tc.override != "" {
				wantCalls = 0
			}
			if len(calls) != wantCalls {
				t.Fatalf("directory calls: %d, want %d", len(calls), wantCalls)
			}
		})
	}
}

func TestSSOEmailHintUsesExistingStart(t *testing.T) {
	_, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID = true, f.issuer, "client"
	cfg.SSO.EmailDomains = "suite.test"
	srv := api.NewServer(cfg, st)
	for _, tc := range []struct{ email, hint string }{
		{"local+work@Suite.Test", "local+work@Suite.Test"},
		{"local@outside.test", ""},
	} {
		t.Run(tc.email, func(t *testing.T) {
			w := do(t, srv, http.MethodGet, ssoStart+"?login_hint="+url.QueryEscape(tc.email), nil)
			loc, err := url.Parse(w.Header().Get("Location"))
			if err != nil || w.Code != 302 || loc.Path != "/authorize" || loc.Query().Get("login_hint") != tc.hint ||
				loc.Query().Get("code_challenge_method") != "S256" {
				t.Fatalf("OIDC start: %d %s (%v)", w.Code, w.Header().Get("Location"), err)
			}
		})
	}
}

func TestHostedSSOBrowserFlow(t *testing.T) {
	m := setupMultiServer(t)
	f := newFakeKySignOn(t)
	m.cfg.SSO.Enabled, m.cfg.SSO.KySignOnIssuer, m.cfg.SSO.KySignOnClientID = true, f.issuer, "client"
	srv := api.NewServer(m.cfg, m.st)
	w := do(t, srv, http.MethodGet, "/api/settings?sso_route=1", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"sso_required":true`) || strings.Contains(w.Body.String(), "sso_domain_routing") {
		t.Fatalf("public hosted mode: %d %s", w.Code, w.Body)
	}
	if w := exemptCall(t, srv, http.MethodPost, "/api/sso/route", `{"email":"a@suite.test"}`, "192.0.2.1:1", "", nil); w.Code != 404 {
		t.Fatalf("hosted email routing is exposed: %d", w.Code)
	}
	open := func(target string, cookies []*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		return serve(srv, r)
	}
	start := func(back string) string {
		return ssoStart + "?web=1&return=" + url.QueryEscape(back)
	}
	redirectCookie := func(w *httptest.ResponseRecorder) *http.Cookie {
		for _, c := range w.Result().Cookies() {
			if c.Name == "__Host-ky_sso_recent" {
				return c
			}
		}
		return nil
	}
	const board = "/whiteboard.html?file=test-file"
	if w := open(board, nil); w.Code != 302 || w.Header().Get("Location") != "/login?return="+url.QueryEscape(board) {
		t.Fatalf("whiteboard sign-in entry: %d %s", w.Code, w.Header().Get("Location"))
	}
	for _, tc := range []struct {
		name, back, want string
	}{
		{"hash route", "/?view=files%2Fmine#/settings/devices", "/?view=files%2Fmine#/settings/devices"},
		{"fragment is not a path segment", "/#/settings/../devices", "/#/settings/../devices"},
		{"whiteboard", board, board},
		{"absolute URL is refused", "https://offsite.test/", "/"},
		{"network-path URL is refused", "//offsite.test/", "/"},
		{"encoded authority is refused", "/%2foffsite.test/", "/"},
		{"sign-in recursion is refused", ssoStart, "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := open(start(tc.back), nil)
			loc, err := url.Parse(w.Header().Get("Location"))
			if err != nil || w.Code != 302 || loc.Path != "/authorize" {
				t.Fatalf("SSO start: %d %s", w.Code, w.Header().Get("Location"))
			}
			q, cookies := loc.Query(), w.Result().Cookies()
			f.idToken = f.sign(t, "", map[string]any{
				"sub": "browser-alice", "preferred_username": "browser-alice", "sid": q.Get("state"),
				"nonce": q.Get("nonce"), "org_id": "org-a",
			})
			w = open("/api/sso/kysignon/callback?code=local&state="+q.Get("state"), cookies)
			if w.Code != 302 || w.Header().Get("Location") != tc.want || sessionCookie(w) == nil {
				t.Fatalf("SSO callback: %d %s %s, want session and %s", w.Code, w.Header().Get("Location"), w.Body, tc.want)
			}
			if marker := redirectCookie(w); marker == nil || marker.MaxAge >= 0 {
				t.Fatal("successful sign-in did not clear the redirect marker")
			}
		})
	}
	t.Run("failed and repeated redirects need an explicit retry", func(t *testing.T) {
		started := time.Now()
		api.SetClockForTest(srv, func() time.Time { return started })
		w := open(start(board), nil)
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != 302 || loc.Path != "/authorize" {
			t.Fatalf("initial start: %d %s", w.Code, w.Header().Get("Location"))
		}
		cookies := w.Result().Cookies()
		marker := redirectCookie(w)
		if marker == nil || !marker.Secure || !marker.HttpOnly || marker.Domain != "" || marker.Path != "/" ||
			marker.MaxAge != int(ssoroute.LoopWindow/time.Second) || marker.SameSite != http.SameSiteLaxMode {
			t.Fatalf("redirect marker: %+v", marker)
		}
		cb := "/api/sso/kysignon/callback?error=access_denied&state=" + loc.Query().Get("state")
		wantError := "/login?return=" + url.QueryEscape(board) + "&sso_failed=1"
		for _, target := range []string{start(board), cb} {
			if w := open(target, cookies); w.Code != 303 || w.Header().Get("Location") != wantError || sessionCookie(w) != nil {
				t.Fatalf("guard: %d %s", w.Code, w.Header().Get("Location"))
			}
		}
		if w := open(cb, nil); w.Code != 303 || !strings.HasSuffix(w.Header().Get("Location"), "&sso_failed=1") {
			t.Fatalf("callback without cookies: %d %s", w.Code, w.Header().Get("Location"))
		}
		if w := open(start(board)+"&retry=1", cookies); w.Code != 302 || !strings.HasPrefix(w.Header().Get("Location"), f.issuer+"/authorize?") {
			t.Fatalf("retry: %d %s", w.Code, w.Header().Get("Location"))
		}
		api.SetClockForTest(srv, func() time.Time { return started.Add(ssoroute.LoopWindow) })
		if w := open(start(board), cookies); w.Code != 302 || !strings.HasPrefix(w.Header().Get("Location"), f.issuer+"/authorize?") {
			t.Fatalf("expired marker: %d %s", w.Code, w.Header().Get("Location"))
		}
	})
}
