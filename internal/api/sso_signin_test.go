package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

const ssoStart = "/api/sso/kysignon/login"

func TestSSOEmailRoute(t *testing.T) {
	t.Setenv("KYDRIVE_SSO_EMAIL_DOMAINS", " Example.COM, suite.test ")
	srv, st, cfg := setupTestServer(t)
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
	for i := 0; i < 20; i++ {
		if w := route("unknown@example.com", "192.0.2.2:1"); w.Code != 200 {
			t.Fatalf("attempt %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	if w := route("known@example.com", "192.0.2.2:1"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21: %d", w.Code)
	}
	cfg.SSO.Enabled = false
	if w := route("known@example.com", "192.0.2.1:1"); w.Code != 404 {
		t.Fatalf("disabled: %d", w.Code)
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
	w := do(t, srv, http.MethodGet, "/api/settings", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"sso_required":true`) {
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
		})
	}
	t.Run("failed and repeated redirects need an explicit retry", func(t *testing.T) {
		w := open(start(board), nil)
		loc, err := url.Parse(w.Header().Get("Location"))
		if err != nil || w.Code != 302 || loc.Path != "/authorize" {
			t.Fatalf("initial start: %d %s", w.Code, w.Header().Get("Location"))
		}
		cookies := w.Result().Cookies()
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
	})
}
