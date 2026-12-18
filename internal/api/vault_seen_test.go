package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// seenHit is one request the fake KyIdentity's seen-heads routes saw.
type seenHit struct {
	method, uri string
	header      http.Header
	body        []byte
}

// seenRelay is a web vault server whose KySignOn is a fake KyIdentity, with a vault browser
// linked from an SSO sign-in.
type seenRelay struct {
	t      *testing.T
	srv    *api.Server
	st     store.Store
	f      *fakeKySignOn
	cfg    *config.Config
	user   *http.Cookie
	d      *signer
	app    string
	mu     sync.Mutex
	hits   []seenHit
	answer string
}

func newSeenRelay(t *testing.T, tokens ...map[string]any) *seenRelay {
	t.Helper()
	_, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public()}
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = true, f.issuer, "client", true
	x := &seenRelay{t: t, srv: api.NewServer(cfg, st), st: st, f: f, cfg: cfg, answer: `{"entries":[]}`}
	f.seen = func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		x.mu.Lock()
		x.hits = append(x.hits, seenHit{r.Method, r.RequestURI, r.Header.Clone(), body})
		x.mu.Unlock()
		_, _ = io.WriteString(w, x.answer)
	}
	f.tokens = tokens
	x.user = sessionCookie(ssoLogin(t, x.srv, f, "seen-user", "sid-seen"))
	if x.user == nil {
		t.Fatal("SSO login issued no session")
	}
	x.app = api.DeviceOriginForTest(x.srv)
	stepUpSession(t, st, x.user, "approve")
	x.d = linkBrowserStepped(t, x.srv, x.user, x.app)
	return x
}

// send signs a vault browser request with the four KyIdentity headers, then the extra ones.
func (x *seenRelay) send(d *signer, method, target string, body []byte, extra ...string) (int, string) {
	headers := []string{"Origin", x.app, "KyIdentity-Device-Key", "key", "KyIdentity-Date", "1", "KyIdentity-Nonce", "nonce", "KyIdentity-Signature", "sig"}
	out := serve(x.srv, d.request(method, target, body, append(headers, extra...)...))
	return out.Code, out.Body.String()
}

func (x *seenRelay) taken() []seenHit {
	x.mu.Lock()
	defer x.mu.Unlock()
	hits := x.hits
	x.hits = nil
	return hits
}

func tokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// TestSeenHeadsRelay: a vault browser reaches KyIdentity's seen-heads routes through KyDrive,
// which attaches the sign-in's access token and forwards only the allowlisted URI, the
// KyIdentity-* headers, If-Match on an append and the body. The page learns only the token's hash.
func TestSeenHeadsRelay(t *testing.T) {
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 3600})
	out := serve(x.srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app))
	var got struct {
		Token string `json:"token_sha256"`
		Sub   string
	}
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil || got.Token != tokenHash("access-one") || got.Sub != "seen-user" || strings.Contains(out.Body.String(), "access-one") {
		t.Fatalf("token hash: %d %s", out.Code, out.Body)
	}
	if out.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("token hash cacheable: %q", out.Header().Get("Cache-Control"))
	}

	entry := []byte(`{"log_index":0}`)
	for _, c := range []struct {
		method, path string
		body         []byte
		extra        []string
		uri          string
	}{
		{"GET", "/api/vault-seen-heads?log=0&after=0", nil, nil, "/api/v1/drive/seen-heads?log=0&after=0"},
		{"GET", "/api/vault-seen-heads?log=12&after=511", nil, nil, "/api/v1/drive/seen-heads?log=12&after=511"},
		// A read carries the device's generation floor (KyIdentity #473 §7.2).
		{"GET", "/api/vault-seen-heads?log=3&after=1", nil, []string{"KyDrive-Seen-Generation-Floor", "17"}, "/api/v1/drive/seen-heads?log=3&after=1"},
		{"PUT", "/api/vault-seen-heads", entry, []string{"If-Match", "abc"}, "/api/v1/drive/seen-heads"},
		// An entry may be 2 MiB as stored, past the server's usual 1 MiB body.
		{"PUT", "/api/vault-seen-heads", bytes.Repeat([]byte("e"), 2<<20), []string{"If-Match", "abc"}, "/api/v1/drive/seen-heads"},
		{"PUT", "/api/vault-seen-heads/pins/" + strings.Repeat("ab", 16), entry, nil, "/api/v1/drive/seen-heads/pins/" + strings.Repeat("ab", 16)},
	} {
		code, body := x.send(x.d, c.method, c.path, c.body, c.extra...)
		hits := x.taken()
		if code != 200 || body != x.answer || len(hits) != 1 {
			t.Fatalf("%s %s: %d %s, %d upstream", c.method, c.path, code, body, len(hits))
		}
		h := hits[0]
		if h.method != c.method || h.uri != c.uri || !bytes.Equal(h.body, c.body) || h.header.Get("Authorization") != "Bearer access-one" {
			t.Errorf("%s %s relayed as %s %s %q auth %q", c.method, c.path, h.method, h.uri, h.body, h.header.Get("Authorization"))
		}
		for _, name := range []string{"KyIdentity-Device-Key", "KyIdentity-Date", "KyIdentity-Nonce", "KyIdentity-Signature"} {
			if len(h.header.Values(name)) != 1 {
				t.Errorf("%s %s: %s relayed %v", c.method, c.path, name, h.header.Values(name))
			}
		}
		if c.method == "PUT" && c.extra != nil && h.header.Get("If-Match") != "abc" || c.method == "PUT" && h.header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s: headers %v", c.method, c.path, h.header)
		}
		if want := map[bool]string{true: "17"}[c.extra != nil && c.method == "GET"]; h.header.Get("KyDrive-Seen-Generation-Floor") != want {
			t.Errorf("%s %s: generation floor relayed as %q", c.method, c.path, h.header.Get("KyDrive-Seen-Generation-Floor"))
		}
		// Only what KyIdentity needs crosses: no cookie, origin or KyDrive device credential.
		for name := range h.header {
			if name != "Authorization" && name != "Content-Type" && name != "If-Match" && name != "Content-Length" && name != "User-Agent" && name != "Accept-Encoding" && name != "Kydrive-Seen-Generation-Floor" && !strings.HasPrefix(name, "Kyidentity-") {
				t.Errorf("%s %s relayed header %s", c.method, c.path, name)
			}
		}
	}

	// Anything outside the allowlist never reaches KyIdentity.
	stepUpSession(t, x.st, x.user, "")
	native := linkSigned(t, x.srv, x.user, x.app)
	pin := "/api/vault-seen-heads/pins/" + strings.Repeat("ab", 16)
	dup := func(name string) func(*http.Request) { return func(r *http.Request) { r.Header.Add(name, "again") } }
	floor := func(v string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Add("KyDrive-Seen-Generation-Floor", v) }
	}
	drop := func(name string) func(*http.Request) { return func(r *http.Request) { r.Header.Del(name) } }
	for _, c := range []struct {
		name, method, path string
		body               []byte
		edit               func(*http.Request)
		code               int
	}{
		{"extra query", "GET", "/api/vault-seen-heads?log=0&after=0&x=1", nil, nil, 400},
		{"reordered query", "GET", "/api/vault-seen-heads?after=0&log=0", nil, nil, 400},
		{"leading zero", "GET", "/api/vault-seen-heads?log=01&after=0", nil, nil, 400},
		{"no query", "GET", "/api/vault-seen-heads", nil, nil, 400},
		{"query on append", "PUT", "/api/vault-seen-heads?log=0", entry, nil, 400},
		{"short pin device", "PUT", "/api/vault-seen-heads/pins/" + strings.Repeat("ab", 15), entry, nil, 400},
		{"upper-case pin device", "PUT", "/api/vault-seen-heads/pins/" + strings.Repeat("AB", 16), entry, nil, 400},
		{"missing signature", "GET", "/api/vault-seen-heads?log=0&after=0", nil, drop("KyIdentity-Signature"), 400},
		{"two nonces", "GET", "/api/vault-seen-heads?log=0&after=0", nil, dup("KyIdentity-Nonce"), 400},
		{"If-Match on a read", "GET", "/api/vault-seen-heads?log=0&after=0", nil, nil, 400},
		{"If-Match on a pin", "PUT", pin, entry, nil, 400},
		{"floor on an append", "PUT", "/api/vault-seen-heads", entry, floor("1"), 400},
		{"floor on a pin", "PUT", pin, entry, floor("1"), 400},
		{"floor not a number", "GET", "/api/vault-seen-heads?log=0&after=0", nil, floor("-1"), 400},
		{"floor with a leading zero", "GET", "/api/vault-seen-heads?log=0&after=0", nil, floor("01"), 400},
		{"floor too long", "GET", "/api/vault-seen-heads?log=0&after=0", nil, floor(strings.Repeat("9", 19)), 400},
		{"two floors", "GET", "/api/vault-seen-heads?log=0&after=0", nil, func(r *http.Request) { floor("1")(r); floor("2")(r) }, 400},
		{"delete", "DELETE", "/api/vault-seen-heads", nil, nil, 404},
		{"record-key rotation", "POST", "/api/vault-seen-heads/record-key", entry, nil, 404},
		{"too large", "PUT", "/api/vault-seen-heads", bytes.Repeat([]byte("a"), 2<<20+64<<10+1), nil, 413},
	} {
		headers := []string{"Origin", x.app, "KyIdentity-Device-Key", "key", "KyIdentity-Date", "1", "KyIdentity-Nonce", "nonce", "KyIdentity-Signature", "sig"}
		if strings.HasPrefix(c.name, "If-Match") {
			headers = append(headers, "If-Match", "x")
		}
		r := x.d.request(c.method, c.path, c.body, headers...)
		if c.edit != nil {
			c.edit(r)
		}
		if out := serve(x.srv, r); out.Code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, out.Code, out.Body, c.code)
		}
	}
	if code, _ := x.send(native, "GET", "/api/vault-seen-heads?log=0&after=0", nil); code/100 == 2 {
		t.Errorf("a native device reached the relay: %d", code)
	}
	r := x.d.request("GET", "/api/vault-seen-heads?log=0&after=0", nil, "Origin", x.app)
	r.Header.Del("Authorization")
	r.AddCookie(x.user)
	if out := serve(x.srv, r); out.Code != 401 {
		t.Errorf("a session cookie reached the relay: %d", out.Code)
	}
	if hits := x.taken(); len(hits) != 0 {
		t.Fatalf("refused requests reached KyIdentity: %v", hits)
	}

	// An answer past KyIdentity's largest page is not relayed.
	x.answer = strings.Repeat("a", 8<<20+64<<10+1)
	if code, _ := x.send(x.d, "GET", "/api/vault-seen-heads?log=0&after=0", nil); code != 502 {
		t.Errorf("an oversized answer: %d", code)
	}
	x.taken()

	// At rest the tokens are sealed: neither appears in the sessions row.
	db := testdb.Open(t, x.cfg.Database)
	var sealed string
	if err := db.QueryRow(`SELECT identity_tokens FROM sessions WHERE identity_tokens<>''`).Scan(&sealed); err != nil || strings.Contains(sealed, "access-one") || strings.Contains(sealed, "refresh-one") {
		t.Fatalf("sealed tokens %q: %v", sealed, err)
	}

	// An expired sign-in's tokens are not used, though its browser is still linked.
	if _, err := db.Exec(`UPDATE sessions SET expires_at=? WHERE identity_tokens<>''`, time.Now().Add(-time.Minute).UTC()); err != nil {
		t.Fatal(err)
	}
	if out := serve(x.srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)); out.Code/100 == 2 {
		t.Errorf("token for an expired sign-in: %d", out.Code)
	}
	if code, _ := x.send(x.d, "GET", "/api/vault-seen-heads?log=0&after=0", nil); code/100 == 2 || len(x.taken()) != 0 {
		t.Errorf("relay for an expired sign-in: %d", code)
	}
}

// TestSeenHeadsRelayRefreshes: an access token near its expiry is refreshed once, the rotated
// refresh token is kept, and the relay then attaches the new access token.
func TestSeenHeadsRelayRefreshes(t *testing.T) {
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 30},
		map[string]any{"access_token": "access-two", "refresh_token": "refresh-two", "expires_in": 3600})
	for range 2 {
		out := serve(x.srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app))
		if out.Code != 200 || !strings.Contains(out.Body.String(), tokenHash("access-two")) {
			t.Fatalf("token after refresh: %d %s", out.Code, out.Body)
		}
	}
	if got := strings.Join(x.f.grants, ","); got != "authorization_code ,refresh_token refresh-one" {
		t.Fatalf("grants %s", got)
	}
	if code, _ := x.send(x.d, "GET", "/api/vault-seen-heads?log=0&after=0", nil); code != 200 {
		t.Fatalf("relay after refresh: %d", code)
	}
	if hits := x.taken(); len(hits) != 1 || hits[0].header.Get("Authorization") != "Bearer access-two" {
		t.Fatalf("relayed %v", hits)
	}
}

// TestSeenHeadsRelayKeepsARefreshWhenTheRequestEnds: KyIdentity rotates the refresh token, so a
// refresh finishes and is stored even when the browser's request is cancelled during it.
func TestSeenHeadsRelayKeepsARefreshWhenTheRequestEnds(t *testing.T) {
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 30},
		map[string]any{"access_token": "access-two", "refresh_token": "refresh-two", "expires_in": 3600})
	ctx, cancel := context.WithCancel(context.Background())
	x.f.token = cancel
	serve(x.srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app).WithContext(ctx))
	x.f.token = nil
	out := serve(x.srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app))
	if out.Code != 200 || !strings.Contains(out.Body.String(), tokenHash("access-two")) {
		t.Fatalf("token after a cancelled refresh: %d %s", out.Code, out.Body)
	}
	if got := strings.Join(x.f.grants, ","); got != "authorization_code ,refresh_token refresh-one" {
		t.Fatalf("grants %s", got)
	}
}

// TestSeenHeadsRelayKeepsAnUnstoredRefresh: when the store refuses a refresh's tokens, the
// rotated refresh token is kept on this replica and stored later, never refreshed from again.
func TestSeenHeadsRelayKeepsAnUnstoredRefresh(t *testing.T) {
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 30},
		map[string]any{"access_token": "access-two", "refresh_token": "refresh-two", "expires_in": 30},
		map[string]any{"access_token": "access-three", "refresh_token": "refresh-three", "expires_in": 3600})
	raw := testdb.Open(t, x.cfg.Database)
	fail, unfail := `CREATE TRIGGER seen_fail BEFORE UPDATE OF identity_tokens ON sessions BEGIN SELECT RAISE(FAIL, 'refused'); END`, `DROP TRIGGER seen_fail`
	if testdb.Postgres() {
		fail = `CREATE FUNCTION seen_fail() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$ LANGUAGE plpgsql;
			CREATE TRIGGER seen_fail BEFORE UPDATE OF identity_tokens ON sessions FOR EACH ROW EXECUTE FUNCTION seen_fail()`
		unfail = `DROP TRIGGER seen_fail ON sessions; DROP FUNCTION seen_fail()`
	}
	token := func(want string) {
		t.Helper()
		if out := serve(x.srv, x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)); out.Code != 200 || !strings.Contains(out.Body.String(), tokenHash(want)) {
			t.Fatalf("token, want %s: %d %s", want, out.Code, out.Body)
		}
	}
	if _, err := raw.Exec(fail); err != nil {
		t.Fatal(err)
	}
	token("access-two")
	if code, _ := x.send(x.d, "GET", "/api/vault-seen-heads?log=0&after=0", nil); code != 200 {
		t.Fatalf("relay with unstored tokens: %d", code)
	}
	if hits := x.taken(); len(hits) != 1 || hits[0].header.Get("Authorization") != "Bearer access-two" {
		t.Fatalf("relayed %v", hits)
	}
	token("access-three") // refreshed again from refresh-two, not refresh-one
	sealed := func() (v string) {
		t.Helper()
		if err := raw.QueryRow(`SELECT identity_tokens FROM sessions WHERE identity_tokens <> ''`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := sealed()
	if _, err := raw.Exec(unfail); err != nil {
		t.Fatal(err)
	}
	token("access-three") // and now stored
	if sealed() == before {
		t.Fatal("the kept tokens were not stored")
	}
	token("access-three")
	if got := strings.Join(x.f.grants, ","); got != "authorization_code ,refresh_token refresh-one,refresh_token refresh-two" {
		t.Fatalf("grants %s", got)
	}
}

// TestSeenHeadsRelayNeedsAnSSOSignIn: a browser linked from a sign-in that kept no KyIdentity
// token (a local sign-in) gets no token hash and reaches nothing.
func TestSeenHeadsRelayNeedsAnSSOSignIn(t *testing.T) {
	x := newSeenRelay(t)
	local := loginAs(t, x.srv, x.st, "seenlocal", "user")
	d := linkBrowser(t, x.srv, local, x.app)
	if out := serve(x.srv, d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)); out.Code != 403 {
		t.Fatalf("token for a local sign-in: %d %s", out.Code, out.Body)
	}
	if code, _ := x.send(d, "GET", "/api/vault-seen-heads?log=0&after=0", nil); code != 403 {
		t.Fatalf("relay for a local sign-in: %d", code)
	}
	if hits := x.taken(); len(hits) != 0 {
		t.Fatalf("reached KyIdentity: %v", hits)
	}
}
