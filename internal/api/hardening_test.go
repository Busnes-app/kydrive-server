package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

func postLogin(srv *api.Server, ip string, body map[string]string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":40000"
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestLoginFailuresAreIndistinguishable(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	hash := testPasswordHash(t, "SuperSecretPass123!")
	for _, u := range []*store.User{
		{ID: "usr_on", Username: "on", PasswordHash: hash, Role: "user", Status: "active", SSOProvider: "local"},
		{ID: "usr_off", Username: "off", PasswordHash: hash, Role: "user", Status: "inactive", SSOProvider: "local"},
	} {
		if err := st.Users().CreateUser(context.Background(), u); err != nil {
			t.Fatal(err)
		}
	}
	var bodies []string
	for i, attempt := range []map[string]string{
		{"username": "nobody", "password": "SuperSecretPass123!"},
		{"username": "off", "password": "SuperSecretPass123!"},
		{"username": "on", "password": "WrongPassword123!"},
	} {
		w := postLogin(srv, "192.0.2."+strconv.Itoa(i+1), attempt)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: got %d %s", attempt["username"], w.Code, w.Body)
		}
		bodies = append(bodies, w.Body.String())
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Fatalf("login failures differ: %q", bodies)
	}
}

// The account window is per client (IPv6 by /64) and answers like a wrong password, so guessing
// from elsewhere never keeps the owner out (DECISIONS: login lockout).
func TestLoginLockoutIsPerClient(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	hash := testPasswordHash(t, "SuperSecretPass123!")
	if err := st.Users().CreateUser(context.Background(), &store.User{ID: "usr_t", Username: "target", PasswordHash: hash, Role: "user", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	right := map[string]string{"username": "target", "password": "SuperSecretPass123!"}
	for _, c := range []struct{ guesser, same, other string }{
		{"198.51.100.7", "198.51.100.7", "198.51.100.99"},
		{"[2001:db8:0:1::1]", "[2001:db8:0:1::2]", "[2001:db8:0:2::1]"},
	} {
		var wrong string
		for i := 1; i <= 10; i++ {
			w := postLogin(srv, c.guesser, map[string]string{"username": "Target", "password": "WrongPassword123!"})
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("guess %d: %d", i, w.Code)
			}
			wrong = w.Body.String()
		}
		if w := postLogin(srv, c.same, right); w.Code != http.StatusUnauthorized || w.Body.String() != wrong {
			t.Fatalf("right password from the guessing client %s: %d %s", c.same, w.Code, w.Body)
		}
		if w := postLogin(srv, c.other, right); w.Code != http.StatusOK {
			t.Fatalf("owner from another client %s: %d %s", c.other, w.Code, w.Body)
		}
	}
}

// Rate-limit windows run on the server's clock, so a test can hold or pass one at will instead
// of racing the wall clock on a loaded host.
func TestLimiterWindowsFollowTheServerClock(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	start := time.Now()
	api.SetClockForTest(srv, func() time.Time { return start })
	hit := func() int {
		return exemptCall(t, srv, "POST", "/api/auth/login", `{}`, "198.51.100.8:1", "", nil).Code
	}
	for i := 0; i < 20; i++ {
		hit()
	}
	if code := hit(); code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 answered %d, want 429", code)
	}
	api.SetClockForTest(srv, func() time.Time { return start.Add(61 * time.Second) })
	if code := hit(); code != http.StatusBadRequest {
		t.Fatalf("a minute later the window answered %d, want 400", code)
	}
}

func solvePoW(t *testing.T, srv *api.Server) string {
	t.Helper()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/api/auth/pow-challenge", nil))
	var c auth.PoWChallenge
	if err := json.Unmarshal(w.Body.Bytes(), &c); err != nil {
		t.Fatal(err)
	}
	return solveChallenge(t, c)
}

// solveChallenge answers a proof-of-work challenge the way a client does.
func solveChallenge(t *testing.T, c auth.PoWChallenge) string {
	t.Helper()
	for i := 1; i <= c.MaxNumber; i++ {
		h := sha256.Sum256([]byte(c.Salt + strconv.Itoa(i)))
		if hex.EncodeToString(h[:]) == c.Challenge {
			raw, _ := json.Marshal(auth.PoWSolution{Algorithm: c.Algorithm, Salt: c.Salt, Challenge: c.Challenge, Number: i, MaxNumber: c.MaxNumber, ExpiresAt: c.ExpiresAt, Signature: c.Signature})
			return base64.StdEncoding.EncodeToString(raw)
		}
	}
	t.Fatal("unsolvable challenge")
	return ""
}

func TestPoWSolutionIsSingleUse(t *testing.T) {
	srv, _, cfg := setupTestServer(t)
	cfg.Captcha.Provider = "pow"
	cfg.Captcha.DifficultyPoW = 2000
	token := solvePoW(t, srv)
	body := map[string]string{"username": "nobody", "password": "WrongPassword123!", "captcha_token": token}
	if w := postLogin(srv, "192.0.2.10", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("first use: %d %s", w.Code, w.Body)
	}
	if w := postLogin(srv, "192.0.2.11", body); w.Code != http.StatusForbidden {
		t.Fatalf("replayed solution: got %d, want 403", w.Code)
	}
}

func TestCredentialRoutesRefuseFormPosts(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	for _, path := range []string{"/api/auth/login"} {
		for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
			req := httptest.NewRequest("POST", path, strings.NewReader(`{"username":"a","password":"b"}`))
			if ct != "" {
				req.Header.Set("Content-Type", ct)
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("%s as %q: got %d, want 415", path, ct, w.Code)
			}
		}
	}
	req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("JSON with parameters: got %d, want 400", w.Code)
	}
}

func TestCrossSiteWritesAreRefused(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	session := loginAs(t, srv, st, "xsite", "admin")
	for _, tc := range []struct{ header, value string }{
		{"Origin", "https://evil.example"},
		{"Origin", "null"},
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "same-site"},
	} {
		for _, path := range []string{"/api/auth/login", "/api/settings/theme"} {
			req := httptest.NewRequest("POST", path, strings.NewReader(`{"theme":"oled"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(tc.header, tc.value)
			if path == "/api/settings/theme" {
				req.AddCookie(session)
				api.SignCSRFForTest(srv, req)
			}
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s with %s=%s: got %d, want 403", path, tc.header, tc.value, w.Code)
			}
		}
	}
	req := httptest.NewRequest("POST", "/api/settings/theme", strings.NewReader(`{"theme":"oled"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", cfg.Server.AppURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(session)
	api.SignCSRFForTest(srv, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("same-origin write: %d %s", w.Code, w.Body)
	}
	// The signed webhook is server-to-server: a foreign Origin still reaches the signature check.
	req = httptest.NewRequest("POST", "/api/sso/kysignon/sync", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://identity.example")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("webhook: got %d, want 401", w.Code)
	}
}

func TestCSRFTokenIsBoundToTheSession(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	hash := testPasswordHash(t, "SuperSecretPass123!")
	if err := st.Users().CreateUser(context.Background(), &store.User{ID: "usr_c", Username: "csrf", PasswordHash: hash, Role: "admin", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	login := postLogin(srv, "192.0.2.20", map[string]string{"username": "csrf", "password": "SuperSecretPass123!"})
	var session, csrf *http.Cookie
	for _, c := range login.Result().Cookies() {
		switch c.Name {
		case auth.SessionCookieName:
			session = c
		case auth.CSRFCookieName:
			csrf = c
		}
	}
	if session == nil || csrf == nil {
		t.Fatal("login set no session/CSRF cookies")
	}
	write := func(session *http.Cookie, cookie, header string) int {
		req := httptest.NewRequest("POST", "/api/settings/theme", strings.NewReader(`{"theme":"oled"}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(session)
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookieName, Value: cookie})
		req.Header.Set(auth.HeaderCSRF, header)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w.Code
	}
	if got := write(session, "tossed", "tossed"); got != http.StatusForbidden {
		t.Fatalf("planted cookie/header pair: got %d, want 403", got)
	}
	if got := write(session, csrf.Value, csrf.Value); got != http.StatusOK {
		t.Fatalf("issued token: got %d", got)
	}
	other := loginAs(t, srv, st, "other", "admin")
	if got := write(other, csrf.Value, csrf.Value); got != http.StatusForbidden {
		t.Fatalf("token from another session: got %d", got)
	}
	// /me re-issues the cookie for the presented session.
	me := httptest.NewRequest("GET", "/api/auth/me", nil)
	me.AddCookie(session)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, me)
	for _, c := range w.Result().Cookies() {
		if c.Name == auth.CSRFCookieName && c.Value == csrf.Value {
			return
		}
	}
	t.Fatal("/api/auth/me did not refresh the CSRF cookie")
}

func TestSSOErrorsDoNotLeakDetail(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/api/sso/kysignon/login", nil))
	if w.Code != http.StatusBadGateway || w.Body.String() != `{"error":"Sign-on provider unavailable"}`+"\n" {
		t.Fatalf("authorization URL failure: %d %s", w.Code, w.Body)
	}
}

func TestDirectoryWebhookStatusCodes(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	const secret = "hook-secret-16-bytes"
	cfg.SSO.KySignOnHMACSecret = secret
	srv := api.NewServer(cfg, st)
	call := func(body []byte, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/sso/kysignon/sync", bytes.NewReader(body))
		h, err := syncauth.Sign([]byte(key), time.Now(), "user.created", "evt-"+crypto.RandomHex(4), body)
		if err != nil {
			t.Fatal(err)
		}
		h.Apply(req)
		req.Header.Set("Content-Type", "application/scim+json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	user := func(id, name string) []byte {
		return []byte(fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":%q,"userName":%q,"active":true,"roles":[],"meta":{"resourceType":"User","version":"W/\"1\""}}`, id, name))
	}
	if w := call(user("s1", "web"), "wrong-secret-16-bytes"); w.Code != http.StatusUnauthorized || w.Body.String() != `{"error":"Invalid webhook signature or timestamp"}`+"\n" {
		t.Fatalf("bad signature: %d %s", w.Code, w.Body)
	}
	if w := call([]byte(`not json`), secret); w.Code != http.StatusBadRequest || w.Body.String() != `{"error":"Malformed webhook payload"}`+"\n" {
		t.Fatalf("malformed: %d %s", w.Code, w.Body)
	}
	if w := call(user("s1", "web"), secret); w.Code != http.StatusOK {
		t.Fatalf("valid: %d %s", w.Code, w.Body)
	}
	if u, err := st.Users().GetUserBySSO(context.Background(), "kysignon", "s1"); err != nil || u.Username != "web" {
		t.Fatalf("valid delivery not applied: %+v %v", u, err)
	}
	st.Close() // an outage is a 503, so KyIdentity sends the event again
	if w := call(user("s2", "web2"), secret); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("store outage: %d %s", w.Code, w.Body)
	}
}
