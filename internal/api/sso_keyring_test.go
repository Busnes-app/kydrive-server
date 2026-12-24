package api_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
)

const (
	keyringStart    = "/api/sso/kysignon/start"
	keyringBinding  = "/api/auth/sso/keyring-binding"
	keyringRingUUID = "0b6f2c6e-1d1a-4f5b-8f55-3d6d6b7d9a11"
)

type keyringHarness struct {
	t   *testing.T
	srv *api.Server
	f   *fakeKySignOn
	pk  string
	now time.Time
	n   int
	sub string         // the subject of the latest sign-in
	say map[string]any // said in every ID token, over what signIn says
}

func newKeyringHarness(t *testing.T) *keyringHarness {
	t.Helper()
	m := setupMultiServer(t)
	f := newFakeKySignOn(t)
	m.cfg.SSO.Enabled, m.cfg.SSO.KySignOnIssuer, m.cfg.SSO.KySignOnClientID = true, f.issuer, "client"
	m.cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public()}
	srv := api.NewServer(m.cfg, m.st)
	key, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	h := &keyringHarness{t: t, srv: srv, f: f, pk: base64.RawURLEncoding.EncodeToString(key.Public().Bytes()), now: time.Now()}
	api.SetClockForTest(srv, func() time.Time { return h.now })
	return h
}

func (h *keyringHarness) start(body map[string]any) *httptest.ResponseRecorder {
	h.t.Helper()
	data, _ := json.Marshal(body)
	return exemptCall(h.t, h.srv, http.MethodPost, keyringStart, string(data), "192.0.2.1:1", "", nil)
}

// signIn runs start and callback; claim is the ID token's keyring_handoff claim (nil for none).
func (h *keyringHarness) signIn(back string, claim map[string]any) (session *http.Cookie, cb *httptest.ResponseRecorder) {
	h.t.Helper()
	w := h.start(map[string]any{"keyring_pk": h.pk, "return": back, "retry": true})
	if w.Code != 200 {
		h.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var out struct{ URL string }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		h.t.Fatal(err)
	}
	u, _ := url.Parse(out.URL)
	q := u.Query()
	h.n++
	h.sub = "browser-" + strconv.Itoa(h.n)
	claims := map[string]any{"sub": h.sub, "preferred_username": h.sub, "sid": q.Get("state"), "nonce": q.Get("nonce"), "org_id": "org-a"}
	if claim != nil {
		claims["keyring_handoff"] = claim
	}
	maps.Copy(claims, h.say)
	h.f.idToken = h.f.sign(h.t, "", claims)
	r := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=local&state="+q.Get("state"), nil)
	for _, c := range w.Result().Cookies() {
		r.AddCookie(c)
	}
	cb = serve(h.srv, r)
	return sessionCookie(cb), cb
}

func keyringClaim(delivered bool) map[string]any {
	return map[string]any{"org_id": "org-a", "keyring_version": keyringRingUUID, "key_version": 1, "delivered": delivered}
}

func (h *keyringHarness) claim(session *http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	return send(h.t, h.srv, http.MethodPost, keyringBinding, "", session, "")
}

func (h *keyringHarness) approve(session *http.Cookie, platform string) *httptest.ResponseRecorder {
	h.t.Helper()
	digest := sha256.Sum256([]byte(linkVerifier))
	origin := api.DeviceOriginForTest(h.srv)
	data, _ := json.Marshal(map[string]string{"redirect": origin + "/", "state": "s", "name": "Browser", "platform": platform, "challenge": base64.RawURLEncoding.EncodeToString(digest[:])})
	return send(h.t, h.srv, http.MethodPost, "/api/devices/approve", string(data), session, "")
}

func wantStepUp(t *testing.T, w *httptest.ResponseRecorder, why string) {
	t.Helper()
	if w.Code != 403 || !strings.Contains(w.Body.String(), "step_up_required") {
		t.Fatalf("%s: %d %s, want the step-up error", why, w.Code, w.Body)
	}
}

// Flow-start hardening (spec 7, item 9).
func TestKeyringStartHardening(t *testing.T) {
	h := newKeyringHarness(t) // the fake provider swaps http.DefaultTransport: no t.Parallel
	t.Run("a GET start refuses keyring_pk", func(t *testing.T) {
		w := do(t, h.srv, http.MethodGet, ssoStart+"?web=1&keyring_pk="+h.pk, nil)
		if w.Code != 400 || len(w.Result().Cookies()) != 0 || w.Header().Get("Location") != "" {
			t.Fatalf("GET with keyring_pk: %d %v", w.Code, w.Header())
		}
	})
	t.Run("only an X-Wing key is accepted", func(t *testing.T) {
		for name, pk := range map[string]string{"empty": "", "P-256": strings.Repeat("A", 87), "short": h.pk[:100], "padded": h.pk + "=", "not base64": strings.Repeat("!", 1622)} {
			if w := h.start(map[string]any{"keyring_pk": pk, "return": "/"}); w.Code != 400 {
				t.Fatalf("%s key: %d", name, w.Code)
			}
		}
	})
	t.Run("returnTo must be a same-origin path", func(t *testing.T) {
		for _, back := range []string{"", "https://offsite.test/", "//offsite.test/", `/\offsite.test`, "/%2foffsite.test/", "/#/settings/devices", "relative", "/api/files", "/a\nb"} {
			if w := h.start(map[string]any{"keyring_pk": h.pk, "return": back}); w.Code != 400 {
				t.Fatalf("return %q: %d %s", back, w.Code, w.Body)
			}
		}
	})
	t.Run("the start answers the authorize URL with the key and keeps its cookies for ten minutes", func(t *testing.T) {
		w := h.start(map[string]any{"keyring_pk": h.pk, "return": "/?view=files", "retry": true})
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Location") != "" {
			t.Fatalf("start: %d %v", w.Code, w.Header())
		}
		var out struct{ URL string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		u, err := url.Parse(out.URL)
		if err != nil || !strings.HasPrefix(out.URL, h.f.issuer+"/authorize?") || len(u.Query()["keyring_pk"]) != 1 || u.Query().Get("keyring_pk") != h.pk {
			t.Fatalf("authorize URL %q", out.URL)
		}
		total, seen := 0, map[string]bool{}
		for _, c := range w.Result().Cookies() {
			if strings.HasPrefix(c.Name, "ky_pkce_") || strings.HasPrefix(c.Name, "ky_nonce_") || strings.HasPrefix(c.Name, "ky_kpk_") || strings.HasPrefix(c.Name, "ky_sso_return_") {
				if c.MaxAge != 600 || !c.HttpOnly {
					t.Fatalf("%s: max-age %d http-only %v, want 600 and true", c.Name, c.MaxAge, c.HttpOnly)
				}
				seen[strings.SplitN(c.Name, "_", 3)[1]] = true
				total += len(c.String())
				if len(c.String()) > 4096 {
					t.Fatalf("%s is %d bytes", c.Name, len(c.String()))
				}
			}
		}
		if len(seen) != 4 || total > 4096*2 {
			t.Fatalf("flow cookies %v, %d bytes", seen, total)
		}
		if strings.Contains(w.Body.String(), "kh=") {
			t.Fatal("start leaked a fragment")
		}
	})
	t.Run("a plain start keeps its five minutes", func(t *testing.T) {
		w := do(t, h.srv, http.MethodGet, ssoStart+"?web=1&return=%2F&retry=1", nil)
		for _, c := range w.Result().Cookies() {
			if strings.HasPrefix(c.Name, "ky_pkce_") && c.MaxAge != 300 {
				t.Fatalf("plain start cookie max-age %d", c.MaxAge)
			}
			if strings.HasPrefix(c.Name, "ky_kpk_") {
				t.Fatal("plain start set a keyring cookie")
			}
		}
	})
	t.Run("a swapped keyring cookie is refused at the callback", func(t *testing.T) {
		w := h.start(map[string]any{"keyring_pk": h.pk, "return": "/", "retry": true})
		var out struct{ URL string }
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		u, _ := url.Parse(out.URL)
		other, _ := xwing.Generate()
		swapped := base64.RawURLEncoding.EncodeToString(other.Public().Bytes())
		r := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=local&state="+u.Query().Get("state"), nil)
		for _, c := range w.Result().Cookies() {
			if strings.HasPrefix(c.Name, "ky_kpk_") {
				c.Value = swapped + c.Value[strings.Index(c.Value, "."):]
			}
			r.AddCookie(c)
		}
		h.f.idToken = h.f.sign(t, "", map[string]any{"sub": "browser-alice", "sid": u.Query().Get("state"), "nonce": u.Query().Get("nonce"), "org_id": "org-a"})
		if cb := serve(h.srv, r); sessionCookie(cb) != nil || cb.Code != 303 {
			t.Fatalf("swapped key: %d, session %v", cb.Code, sessionCookie(cb))
		}
	})
}

// #kh= follows a fragment-free Location, so a return cookie that carries a fragment is stripped.
func TestKeyringCallbackDropsFragment(t *testing.T) {
	h := newKeyringHarness(t) // the fake provider swaps http.DefaultTransport: no t.Parallel
	w := h.start(map[string]any{"keyring_pk": h.pk, "return": "/", "retry": true})
	var out struct{ URL string }
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	u, _ := url.Parse(out.URL)
	r := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=local&state="+u.Query().Get("state"), nil)
	for _, c := range w.Result().Cookies() {
		if strings.HasPrefix(c.Name, "ky_sso_return_") {
			c.Value = base64.RawURLEncoding.EncodeToString([]byte("/#/settings/devices"))
		}
		r.AddCookie(c)
	}
	h.f.idToken = h.f.sign(t, "", map[string]any{"sub": "browser-alice", "sid": u.Query().Get("state"), "nonce": u.Query().Get("nonce"), "org_id": "org-a", "keyring_handoff": keyringClaim(true)})
	if cb := serve(h.srv, r); cb.Code != 302 || cb.Header().Get("Location") != "/" {
		t.Fatalf("callback: %d %q", cb.Code, cb.Header().Get("Location"))
	}
}

// The binding is single-use, short-lived and carries the server's own coordinates.
func TestKeyringBinding(t *testing.T) {
	h := newKeyringHarness(t) // the fake provider swaps http.DefaultTransport: no t.Parallel
	session, cb := h.signIn("/?view=files", keyringClaim(true))
	if cb.Code != 302 || cb.Header().Get("Location") != "/?view=files" || session == nil {
		t.Fatalf("callback: %d %q", cb.Code, cb.Header().Get("Location"))
	}
	if strings.Contains(cb.Header().Get("Location"), "#") {
		t.Fatal("the redirect carries a fragment, which would replace #kh=")
	}
	if w := send(t, h.srv, http.MethodPost, keyringBinding, "", nil, ""); w.Code != 401 {
		t.Fatalf("claim without a session: %d", w.Code)
	}
	w := h.claim(session)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("claim: %d %v", w.Code, w.Header())
	}
	var b keyringhandoff.Binding
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if !b.HandoffExpected || b.Issuer != h.f.issuer || b.OrgID != "org-a" || b.UserID != h.sub || b.ClientID != "client" ||
		b.RedirectURI != api.DeviceOriginForTest(h.srv)+"/api/sso/kysignon/callback" || b.Code != "local" || b.Nonce == "" || b.KeyringPK != h.pk {
		t.Fatalf("binding %+v", b)
	}
	if w := h.claim(session); w.Code != 404 {
		t.Fatalf("a replayed claim: %d", w.Code)
	}

	t.Run("expires after sixty seconds", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(true))
		h.now = h.now.Add(keyringhandoff.BindingTTL + time.Second)
		if w := h.claim(session); w.Code != 404 {
			t.Fatalf("late claim: %d", w.Code)
		}
	})
	t.Run("an admin or staff sign-in expects no handoff", func(t *testing.T) {
		session, _ := h.signIn("/", nil)
		var b keyringhandoff.Binding
		w := h.claim(session)
		if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || w.Code != 200 || b.HandoffExpected {
			t.Fatalf("no claim: %d %+v", w.Code, b)
		}
	})
	t.Run("a claim for another org signs no one in", func(t *testing.T) {
		other := keyringClaim(true)
		other["org_id"] = "org-b"
		if session, cb := h.signIn("/", other); session != nil || cb.Code == 302 {
			t.Fatalf("org mismatch: %d", cb.Code)
		}
	})
	t.Run("claims are rate limited per session", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(true))
		var last *httptest.ResponseRecorder
		for range 12 {
			last = h.claim(session)
		}
		if last.Code != 429 || last.Header().Get("Retry-After") == "" {
			t.Fatalf("after 12 claims: %d %v", last.Code, last.Header())
		}
	})
}

// The approve-only flag (spec 1.3 and 7, items 8 and 12).
func TestKeyringApproveFlag(t *testing.T) {
	h := newKeyringHarness(t) // the fake provider swaps http.DefaultTransport: no t.Parallel
	const vb = "vault-browser"

	t.Run("delivered opens one vault-browser approval", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(true))
		wantStepUp(t, h.approve(session, vb), "before the binding is claimed")
		if w := h.claim(session); w.Code != 200 {
			t.Fatal(w.Code)
		}
		if w := h.approve(session, vb); w.Code != 200 {
			t.Fatalf("approve with the flag: %d %s", w.Code, w.Body)
		}
		wantStepUp(t, h.approve(session, vb), "a second approve")
	})
	t.Run("expires after sixty seconds", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(true))
		h.claim(session)
		h.now = h.now.Add(61 * time.Second)
		wantStepUp(t, h.approve(session, vb), "after the window")
	})
	t.Run("covers only the vault browser", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(true))
		h.claim(session)
		wantStepUp(t, h.approve(session, "linux"), "a computer")
		wantStepUp(t, send(t, h.srv, http.MethodPost, "/api/devices/phone-code", `{}`, session, ""), "a phone code")
		wantStepUp(t, send(t, h.srv, http.MethodPost, "/api/public-links", `{}`, session, ""), "a public link")
		wantStepUp(t, send(t, h.srv, http.MethodPost, "/api/drive/workspaces/w/tokens", `{}`, session, ""), "a service token")
		if w := h.approve(session, vb); w.Code != 200 {
			t.Fatalf("the refused requests spent the flag: %d", w.Code)
		}
	})
	t.Run("an undelivered sign-in takes the normal step-up", func(t *testing.T) {
		for name, claim := range map[string]map[string]any{"continued without a key": keyringClaim(false), "no handoff at all": nil} {
			session, _ := h.signIn("/", claim)
			h.claim(session)
			wantStepUp(t, h.approve(session, vb), name)
		}
	})
	t.Run("a client-sent delivered flag is ignored", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(false))
		send(t, h.srv, http.MethodPost, keyringBinding, `{"delivered":true}`, session, "")
		wantStepUp(t, h.approve(session, vb), "a forged flag")
	})
	t.Run("a refused approval keeps the window", func(t *testing.T) {
		session, _ := h.signIn("/", keyringClaim(true))
		h.claim(session)
		bad := send(t, h.srv, http.MethodPost, "/api/devices/approve", `{"redirect":"https://evil.example/","state":"s","name":"Browser","platform":"vault-browser","challenge":"x"}`, session, "")
		if bad.Code < 400 || bad.Code == 403 && strings.Contains(bad.Body.String(), "step_up_required") {
			t.Fatalf("the bad approval: %d %s", bad.Code, bad.Body)
		}
		if w := h.approve(session, vb); w.Code != 200 {
			t.Fatalf("a refused request burned the window: %d %s", w.Code, w.Body)
		}
		wantStepUp(t, h.approve(session, vb), "after the successful approval")
	})
}

// The role this sign-in gives decides, not the one the account had before it: an administrator has no
// handoff from the first sign-in on, and somebody who is none any more has one again.
func TestKeyringFollowsTheRoleOfThisSignIn(t *testing.T) {
	h := newKeyringHarness(t)
	ring := keyringClaim(true)
	ring["org_id"] = testStaffOrg
	signIn := func(want bool, roles ...string) *http.Cookie {
		t.Helper()
		h.say = map[string]any{"sub": "staff-1", "preferred_username": "staff-1", "org_id": testStaffOrg, "roles": roles}
		session, cb := h.signIn("/", ring)
		if cb.Code != 302 || session == nil {
			t.Fatalf("sign-in: %d %s", cb.Code, cb.Body)
		}
		var b keyringhandoff.Binding
		if w := h.claim(session); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &b) != nil || b.HandoffExpected != want {
			t.Fatalf("with roles %v: %d %s, want a handoff %v", roles, w.Code, w.Body, want)
		}
		return session
	}
	wantStepUp(t, h.approve(signIn(false, "kydrive.admin"), "vault-browser"), "a new administrator")
	if w := h.approve(signIn(true), "vault-browser"); w.Code != 200 {
		t.Fatalf("no administrator any more: %d %s", w.Code, w.Body)
	}
	wantStepUp(t, h.approve(signIn(false, "kydrive.admin"), "vault-browser"), "an administrator again")
}

// A member who still holds a session cookie (a locked screen, a stale cookie) must be able to
// start the keyring sign-in: the route sends no CSRF token and acts on no session.
func TestKeyringStartIgnoresSessionCookie(t *testing.T) {
	h := newKeyringHarness(t)
	session, _ := h.signIn("/", keyringClaim(true))
	data, _ := json.Marshal(map[string]any{"keyring_pk": h.pk, "return": "/"})
	req := httptest.NewRequest(http.MethodPost, keyringStart, strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.1:1"
	req.AddCookie(session)
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"url"`) {
		t.Fatalf("start with a session cookie and no CSRF token: %d %s", w.Code, w.Body)
	}
}
