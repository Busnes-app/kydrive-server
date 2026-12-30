package api_test

import (
	"context"
	stdcrypto "crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// fakeKySignOn is a TLS identity provider whose token endpoint returns the next ID token.
type fakeKySignOn struct {
	key        *rsa.PrivateKey
	issuer     string
	idToken    string
	exportOnly bool             // export_only in the next ID token
	roles      any              // roles in the next ID token, when set
	org        string           // org_id in the next ID and logout tokens, as a multi-tenant KyIdentity sends
	username   string           // preferred_username in the next ID token, else the subject
	orgs       string           // the /api/suite/orgs answer
	polls      int              // /api/suite/orgs calls
	orgFeed    http.HandlerFunc // answers /api/suite/orgs instead of orgs, when set
	groupFeed  http.HandlerFunc
	access     http.HandlerFunc // answers /api/suite/apps, else 404
	standing   http.HandlerFunc // answers /api/suite/standing, else 404

	erased     string                          // the /api/suite/erased answer (its entries after since), else none
	erasedFeed func(since, limit int64) string // the /api/suite/erased answer, when set
	asked      []string                        // each /api/suite/erased call's since
	down       bool                            // /api/suite/erased fails
	stored     int                             // reports in /api/suite/storage calls, each answered ok
	storage    http.HandlerFunc

	tokens    []map[string]any // fields the next /token answers add, in turn; else only access token "a"
	grants    []string         // each /token call's grant_type and refresh_token
	seen      http.HandlerFunc // the /api/v1/drive/seen-heads routes
	token     func()           // run as a /token call arrives, before its answer
	authorize http.HandlerFunc // answers /authorize, where a browser is sent, else 404
	// refresh, when set, answers every refresh_token grant instead (and grants does not record it).
	refresh http.HandlerFunc
	// codeSpent answers every code as one that ran out or was used.
	codeSpent bool
}

func newFakeKySignOn(t *testing.T) *fakeKySignOn {
	t.Helper()
	// It swaps http.DefaultTransport below, so no test using it may run in parallel: Setenv
	// panics in a parallel test, and a parallel test panics once Setenv was called.
	t.Setenv("KYDRIVE_TEST_FAKE_KYSIGNON", "1")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeKySignOn{key: key}
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if f.seen != nil && strings.HasPrefix(r.URL.Path, "/api/v1/drive/seen-heads") {
			f.seen(w, r)
			return
		}
		switch r.URL.Path {
		case "/authorize":
			if f.authorize == nil {
				http.NotFound(w, r)
				return
			}
			w.Header().Del("Content-Type")
			f.authorize(w, r)
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer": f.issuer, "authorization_endpoint": f.issuer + "/authorize",
				"token_endpoint": f.issuer + "/token", "jwks_uri": f.issuer + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"},
			})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
				"kty": "RSA", "alg": "RS256", "kid": "k",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB",
			}}})
		case "/api/suite/groups":
			if f.groupFeed != nil {
				f.groupFeed(w, r)
				return
			}
			_, _ = w.Write([]byte(`{"groups":[]}`))
		case "/api/suite/apps":
			if f.access == nil {
				http.NotFound(w, r)
				return
			}
			f.access(w, r)
		case "/api/suite/standing":
			if f.standing == nil {
				http.NotFound(w, r)
				return
			}
			f.standing(w, r)
		case "/api/suite/erased":
			f.asked = append(f.asked, r.URL.Query().Get("since"))
			since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
			limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)
			body := `{"subjects":[]}`
			if f.erasedFeed != nil {
				body = f.erasedFeed(since, limit)
			} else if f.erased != "" {
				body = after(f.erased, "subjects", since)
			}
			if f.down {
				w.WriteHeader(http.StatusBadGateway)
			}
			_, _ = w.Write([]byte(body))
		case "/api/suite/storage":
			if f.storage != nil {
				f.storage(w, r)
				return
			}
			f.answerStorage(w, r)
		case "/api/suite/orgs":
			f.polls++
			if f.orgFeed != nil {
				f.orgFeed(w, r)
				return
			}
			since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
			_, _ = w.Write([]byte(after(f.orgs, "orgs", since)))
		case "/token":
			_ = r.ParseForm()
			if f.refresh != nil && r.PostForm.Get("grant_type") == "refresh_token" {
				f.refresh(w, r)
				return
			}
			if f.codeSpent && r.PostForm.Get("grant_type") == "authorization_code" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"said by the provider"}`))
				return
			}
			f.grants = append(f.grants, r.PostForm.Get("grant_type")+" "+r.PostForm.Get("refresh_token"))
			if f.token != nil {
				f.token()
			}
			answer := map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": f.idToken}
			if len(f.tokens) > 0 {
				for k, v := range f.tokens[0] {
					answer[k] = v
				}
				f.tokens = f.tokens[1:]
			}
			_ = json.NewEncoder(w).Encode(answer)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)
	f.issuer = idp.URL
	// The server reaches the provider through the default client; trust the test CA.
	old := http.DefaultTransport
	http.DefaultTransport = idp.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
	return f
}

func (f *fakeKySignOn) sign(t *testing.T, typ string, claims map[string]any) string {
	t.Helper()
	claims["iss"], claims["aud"] = f.issuer, "client"
	claims["exp"] = time.Now().Add(2 * time.Minute).Unix()
	if _, ok := claims["iat"]; !ok {
		claims["iat"] = time.Now().Unix()
	}
	header := map[string]string{"alg": "RS256", "kid": "k"}
	if typ != "" {
		header["typ"] = typ
	}
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	digest := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, stdcrypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (f *fakeKySignOn) logoutToken(t *testing.T, sub, sid string) string {
	claims := map[string]any{"sub": sub, "jti": sid + sub, "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}
	if sid != "" {
		claims["sid"] = sid
	}
	if f.org != "" {
		claims["org_id"] = f.org
	}
	return f.sign(t, "logout+jwt", claims)
}

// ssoLogin runs the KySignOn login and callback for sub/sid and returns the callback response.
func ssoLogin(t *testing.T, srv *api.Server, f *fakeKySignOn, sub, sid string) *httptest.ResponseRecorder {
	return ssoLoginAt(t, srv, f, sub, sid, time.Now())
}

// ssoLoginAt is ssoLogin with an ID token the provider issued at iat.
func ssoLoginAt(t *testing.T, srv *api.Server, f *fakeKySignOn, sub, sid string, iat time.Time) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login", nil))
	loc, err := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusFound || err != nil {
		t.Fatalf("login redirect: %d %s", w.Code, w.Body.String())
	}
	q := loc.Query()
	claims := map[string]any{"sub": sub, "sid": sid, "nonce": q.Get("nonce"), "preferred_username": sub, "iat": iat.Unix()}
	if f.username != "" {
		claims["preferred_username"] = f.username
	}
	if f.org != "" {
		claims["org_id"] = f.org
	}
	if f.exportOnly {
		claims["export_only"] = true
	}
	if f.roles != nil {
		claims["roles"] = f.roles
	}
	f.idToken = f.sign(t, "", claims)
	req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+q.Get("state"), nil)
	for _, c := range w.Result().Cookies() {
		req.AddCookie(c)
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func postLogout(srv *api.Server, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader(url.Values{"logout_token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestBackchannelLogoutEndsTheSSOLogin(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer, "client", true
	srv = api.NewServer(cfg, st)

	ended := sessionCookie(ssoLogin(t, srv, f, "alice", "sid-a1"))
	kept := sessionCookie(ssoLogin(t, srv, f, "alice", "sid-a2"))
	if ended == nil || kept == nil || !signedIn(t, srv, ended) || !signedIn(t, srv, kept) {
		t.Fatal("SSO login did not issue working sessions")
	}

	// An ID token is not a logout token, even when signed by the provider.
	if w := postLogout(srv, f.idToken); w.Code != http.StatusBadRequest {
		t.Fatalf("ID token as logout token: got %d", w.Code)
	}
	w := postLogout(srv, f.logoutToken(t, "alice", "sid-a1"))
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("logout: got %d %q %s", w.Code, w.Header().Get("Cache-Control"), w.Body.String())
	}
	if signedIn(t, srv, ended) {
		t.Fatal("session survived its back-channel logout")
	}
	if !signedIn(t, srv, kept) {
		t.Fatal("logout of one login ended another login of the same user")
	}
	// A body over 16 KiB is refused even when it carries a valid token.
	big := url.Values{"logout_token": {f.logoutToken(t, "alice", "sid-a2")}, "pad": {strings.Repeat("x", 16<<10)}}.Encode()
	req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !signedIn(t, srv, kept) {
		t.Fatalf("oversized logout body: got %d", w.Code)
	}
	// A replay is harmless and still acknowledged.
	if w := postLogout(srv, f.logoutToken(t, "alice", "sid-a1")); w.Code != http.StatusOK {
		t.Fatalf("replayed logout: got %d", w.Code)
	}

	// A logout that lands before the callback finishes fences that login.
	if w := postLogout(srv, f.logoutToken(t, "alice", "sid-late")); w.Code != http.StatusOK {
		t.Fatalf("early logout: got %d", w.Code)
	}
	if w := ssoLogin(t, srv, f, "alice", "sid-late"); w.Code != http.StatusUnauthorized || sessionCookie(w) != nil {
		t.Fatalf("callback revived an ended login: %d", w.Code)
	}

	// A subject-wide token ends the user's logins issued by then, and nobody else's.
	bob := sessionCookie(ssoLogin(t, srv, f, "bob", "sid-b1"))
	if w := postLogout(srv, f.logoutToken(t, "alice", "")); w.Code != http.StatusOK {
		t.Fatalf("subject-wide logout: got %d", w.Code)
	}
	if signedIn(t, srv, kept) || !signedIn(t, srv, bob) {
		t.Fatal("subject-wide logout ended the wrong sessions")
	}
	// A SCIM-provisioned account signs in through KySignOn too; a subject-wide token finds it.
	if _, err := st.Users().ApplyDirectoryUser(context.Background(), &store.DirectoryUser{Provider: "scim", Subject: "carol", Username: "carol", Active: true}); err != nil {
		t.Fatal(err)
	}
	carol := sessionCookie(ssoLogin(t, srv, f, "carol", "sid-c1"))
	if carol == nil || !signedIn(t, srv, carol) {
		t.Fatal("SCIM account did not sign in")
	}
	if w := postLogout(srv, f.logoutToken(t, "carol", "")); w.Code != http.StatusOK || signedIn(t, srv, carol) {
		t.Fatalf("subject-wide logout of a SCIM account: got %d", w.Code)
	}
	if w := postLogout(srv, f.logoutToken(t, "nobody", "")); w.Code != http.StatusOK {
		t.Fatalf("logout for an unknown subject: got %d", w.Code)
	}

	// A subject-wide logout fences a callback already holding an ID token issued before
	// it, even for a subject not yet provisioned here; a later login still works.
	daveLogout := f.sign(t, "logout+jwt", map[string]any{"sub": "dave", "jti": "dave", "iat": time.Now().Add(-30 * time.Second).Unix(),
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})
	if w := postLogout(srv, daveLogout); w.Code != http.StatusOK {
		t.Fatalf("subject-wide logout of an unprovisioned subject: got %d", w.Code)
	}
	if w := ssoLoginAt(t, srv, f, "dave", "sid-d1", time.Now().Add(-time.Minute)); w.Code != http.StatusUnauthorized || sessionCookie(w) != nil {
		t.Fatalf("pending callback survived a subject-wide logout: %d", w.Code)
	}
	if w := ssoLoginAt(t, srv, f, "dave", "sid-d2", time.Now().Add(5*time.Second)); w.Code != http.StatusFound || !signedIn(t, srv, sessionCookie(w)) {
		t.Fatalf("login issued after the subject-wide logout was refused: %d", w.Code)
	}

	var audits int
	recs, _, err := st.Audit().ListAuditRecords(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Action == "auth.sso_backchannel_logout" {
			audits++
		}
	}
	if audits == 0 {
		t.Fatal("back-channel logout was not audited")
	}
}

// On a secure host-only deployment the PKCE verifier and nonce ride in __Host- cookies, so a
// sibling subdomain cannot plant a pair for its own code and sign this browser into its account
// (pass 4 R3).
func TestSSOFlowCookiesAreHostOnly(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer, "client", true
	cfg.Security.CookieSecure = true
	srv = api.NewServer(cfg, st)
	signedIn := func(w *httptest.ResponseRecorder) bool {
		for _, c := range w.Result().Cookies() {
			if c.Name == "__Host-"+auth.SessionCookieName && c.Value != "" {
				return true
			}
		}
		return false
	}
	if got := ssoLogin(t, srv, f, "alice", "sid-1"); got.Code != http.StatusFound || !signedIn(got) {
		t.Fatalf("host-only sign-in: %d %s", got.Code, got.Body.String())
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login", nil))
	q := func() url.Values { u, _ := url.Parse(w.Header().Get("Location")); return u.Query() }()
	f.idToken = f.sign(t, "", map[string]any{"sub": "mallory", "sid": "sid-m", "nonce": q.Get("nonce"), "preferred_username": "mallory", "iat": time.Now().Unix()})
	req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+q.Get("state"), nil)
	for _, c := range w.Result().Cookies() {
		if !strings.HasPrefix(c.Name, "__Host-") || !c.Secure || c.Path != "/" || c.Domain != "" {
			t.Fatalf("flow cookie %s is not host-only: %+v", c.Name, c)
		}
		// A cookie set for the parent domain reaches the server without the prefix.
		req.AddCookie(&http.Cookie{Name: strings.TrimPrefix(c.Name, "__Host-"), Value: c.Value})
	}
	got := httptest.NewRecorder()
	srv.ServeHTTP(got, req)
	if got.Code != http.StatusBadRequest || signedIn(got) {
		t.Fatalf("planted flow cookies: %d %s", got.Code, got.Body.String())
	}
}

// A logout token acts once: delivered again, it answers 200 as before, ends nothing new and
// writes no second audit row.
func TestBackchannelLogoutTokenActsOnce(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer, "client", true
	srv = api.NewServer(cfg, st)
	ssoLogin(t, srv, f, "alice", "sid-1")
	token := f.logoutToken(t, "alice", "sid-1")
	for i := range 2 {
		if w := postLogout(srv, token); w.Code != http.StatusOK {
			t.Fatalf("delivery %d: %d %s", i+1, w.Code, w.Body.String())
		}
	}
	recs, _, err := st.Audit().ListAuditRecords(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range recs {
		if r.Action == "auth.sso_backchannel_logout" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d logout audit rows, want 1", n)
	}
}

// after is a feed answer with only the entries of list after revision since, as KyIdentity
// answers a read from since.
func after(body, list string, since int64) string {
	var page map[string]json.RawMessage
	if body == "" || json.Unmarshal([]byte(body), &page) != nil {
		return body
	}
	var entries []map[string]any
	if json.Unmarshal(page[list], &entries) != nil {
		return body
	}
	kept := []map[string]any{}
	for _, e := range entries {
		if rev, _ := e["revision"].(float64); int64(rev) > since {
			kept = append(kept, e)
		}
	}
	page[list], _ = json.Marshal(kept)
	if len(kept) == 0 {
		delete(page, "next")
	}
	out, _ := json.Marshal(page)
	return string(out)
}

// answerStorage grants every report in the request what it asks for.
func (f *fakeKySignOn) answerStorage(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reports []struct {
			OrgID string `json:"org_id"`
			Used  int64  `json:"used_bytes"`
			Seq   int64  `json:"seq"`
			Want  int64  `json:"want_bytes"`
		} `json:"reports"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	var out []map[string]any
	for _, x := range req.Reports {
		f.stored++
		out = append(out, map[string]any{"org_id": x.OrgID, "result": "ok", "seq": x.Seq, "ceiling_bytes": x.Used + x.Want,
			"ttl_seconds": 900, "pool_bytes": 1 << 40, "org_used_bytes": x.Used, "over_since": nil})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"results": out})
}
