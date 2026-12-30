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
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/google/uuid"
)

func cookieByName(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func authCheck(t *testing.T, srv *api.Server, cookie *http.Cookie) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/drive/workspaces", nil)
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Code
}

func TestHostedWebSessionCeiling(t *testing.T) {
	t.Run("multi-tenant enforces 24h absolute, 8h sliding idle, 1h export-only, and legacy rows", func(t *testing.T) {
		m, f := multiSSO(t)
		f.org = "org-a"
		cur := time.Now().UTC().Truncate(time.Second)
		api.SetClockForTest(m.srv, func() time.Time { return cur })

		// 1. Cookie Expires <= 24h on both session and CSRF cookies, even if config.SessionTTL was 7d.
		loginResp := ssoLogin(t, m.srv, f, "alice", "sid-idle-1")
		sessCookie := cookieByName(loginResp, auth.SessionCookieName)
		csrfCookie := cookieByName(loginResp, auth.CSRFCookieName)
		if sessCookie == nil || csrfCookie == nil {
			t.Fatalf("missing cookies: sess=%v csrf=%v", sessCookie, csrfCookie)
		}
		if d := sessCookie.Expires.Sub(cur); d <= 0 || d > 24*time.Hour {
			t.Fatalf("hosted session cookie lifetime = %v, want (0, 24h]", d)
		}
		if d := csrfCookie.Expires.Sub(cur); d <= 0 || d > 24*time.Hour {
			t.Fatalf("hosted csrf cookie lifetime = %v, want (0, 24h]", d)
		}

		// 2. Idle boundary: untouched session expires at exact 8h.
		cur = cur.Add(8*time.Hour - time.Second)
		// Fresh untouched session at t0+8h-1s is valid, AND slides last_active_at.
		if code := authCheck(t, m.srv, sessCookie); code != http.StatusOK {
			t.Fatalf("at 8h-1s idle: got %d, want 200", code)
		}
		// Because it slid at t0+8h-1s, it stays alive for another 8h-1s (until t0+16h-2s).
		cur = cur.Add(8*time.Hour - time.Second)
		if code := authCheck(t, m.srv, sessCookie); code != http.StatusOK {
			t.Fatalf("after idle slide at +8h-1s: got %d, want 200", code)
		}
		// Now stay idle for exact 8h: must expire and delete the row.
		cur = cur.Add(8 * time.Hour)
		if code := authCheck(t, m.srv, sessCookie); code != http.StatusUnauthorized {
			t.Fatalf("at exact 8h idle: got %d, want 401", code)
		}
		hash := crypto.SHA256Hex([]byte(sessCookie.Value))
		if n := m.count(t, `SELECT COUNT(*) FROM sessions WHERE token_hash=?`, hash); n != 0 {
			t.Fatalf("expired idle session row still present: %d", n)
		}

		// 3. Untouched session expires at exact 8h without any intermediate request.
		cur = time.Now().UTC().Truncate(time.Second)
		untouched := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-idle-2"))
		cur = cur.Add(8 * time.Hour)
		if code := authCheck(t, m.srv, untouched); code != http.StatusUnauthorized {
			t.Fatalf("untouched session at exact 8h: got %d, want 401", code)
		}

		// 4. Absolute 24h cap cannot be bypassed by continuous sliding activity.
		cur = time.Now().UTC().Truncate(time.Second)
		active := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-abs-1"))
		for _, step := range []time.Duration{6 * time.Hour, 6 * time.Hour, 6 * time.Hour, 5*time.Hour + 59*time.Minute + 59*time.Second} {
			cur = cur.Add(step)
			if code := authCheck(t, m.srv, active); code != http.StatusOK {
				t.Fatalf("active session before 24h cap (+%v): got %d, want 200", step, code)
			}
		}
		// One second later is exact 24h: must expire despite activity 1s ago.
		cur = cur.Add(time.Second)
		if code := authCheck(t, m.srv, active); code != http.StatusUnauthorized {
			t.Fatalf("active session at exact 24h absolute cap: got %d, want 401", code)
		}

		// 5. Legacy pre-migration row (NULL hard_expires_at/last_active_at, 7d expires_at) is still capped in multi mode.
		cur = time.Now().UTC().Truncate(time.Second)
		legacy := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-legacy"))
		legacyHash := crypto.SHA256Hex([]byte(legacy.Value))
		if _, err := m.db.Exec(`UPDATE sessions SET created_at=?, expires_at=?, hard_expires_at=NULL, last_active_at=NULL WHERE token_hash=?`, cur, cur.Add(7*24*time.Hour), legacyHash); err != nil {
			t.Fatal(err)
		}
		cur = cur.Add(8 * time.Hour)
		if code := authCheck(t, m.srv, legacy); code != http.StatusUnauthorized {
			t.Fatalf("legacy 7d row at 8h idle in multi mode: got %d, want 401", code)
		}

		// 6. Export-only session keeps 1h absolute cap and never slides past 1h.
		cur = time.Now().UTC().Truncate(time.Second)
		exportStatus(t, m, "deletion_scheduled")
		f.exportOnly = true
		expResp := ssoLogin(t, m.srv, f, "alice", "sid-export")
		expCookie := cookieByName(expResp, auth.SessionCookieName)
		if expCookie == nil {
			t.Fatalf("missing export session cookie: %d %s", expResp.Code, expResp.Body)
		}
		if d := expCookie.Expires.Sub(cur); d <= 0 || d > time.Hour {
			t.Fatalf("export cookie lifetime = %v, want (0, 1h]", d)
		}
		cur = cur.Add(30 * time.Minute)
		if w := do(t, m.srv, http.MethodGet, "/api/auth/me", expCookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"export_only":true`) {
			t.Fatalf("export session at 30m: %d %s", w.Code, w.Body)
		}
		cur = cur.Add(29*time.Minute + 59*time.Second)
		if w := do(t, m.srv, http.MethodGet, "/api/auth/me", expCookie); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"export_only":true`) {
			t.Fatalf("export session at 59m59s: %d %s", w.Code, w.Body)
		}
		cur = cur.Add(time.Second)
		if w := do(t, m.srv, http.MethodGet, "/api/auth/me", expCookie); !strings.Contains(w.Body.String(), `"authenticated":false`) {
			t.Fatalf("export session at exact 1h: %d %s", w.Code, w.Body)
		}
	})

	t.Run("single-tenant keeps 7d fixed session with no idle timeout", func(t *testing.T) {
		t.Parallel()
		srv, st, _ := setupTestServer(t)
		cur := time.Now().UTC().Truncate(time.Second)
		api.SetClockForTest(srv, func() time.Time { return cur })

		cookie := loginAs(t, srv, st, "singleuser", "user")
		if d := cookie.Expires.Sub(cur); d < 7*24*time.Hour-time.Minute || d > 7*24*time.Hour+time.Minute {
			t.Fatalf("single-tenant cookie lifetime = %v, want ~7d", d)
		}
		// Untouched past 8h and past 24h stays valid in single mode.
		for _, age := range []time.Duration{9 * time.Hour, 25 * time.Hour, 6*24*time.Hour + 23*time.Hour} {
			cur = time.Now().UTC().Truncate(time.Second).Add(age)
			if code := authCheck(t, srv, cookie); code != http.StatusOK {
				t.Fatalf("single-tenant session at +%v: got %d, want 200", age, code)
			}
		}
		cur = time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
		if code := authCheck(t, srv, cookie); code != http.StatusUnauthorized {
			t.Fatalf("single-tenant session at 7d: got %d, want 401", code)
		}
	})
}

func linkVaultBrowserForTest(t *testing.T, srv *api.Server, session *http.Cookie, origin string, clock func() time.Time) *signer {
	t.Helper()
	digest := sha256.Sum256([]byte(linkVerifier))
	body, _ := json.Marshal(map[string]string{
		"redirect":  origin + "/",
		"state":     "vb-state-" + uuid.NewString(),
		"name":      "Web browser",
		"platform":  drive.VaultBrowserPlatform,
		"challenge": base64.RawURLEncoding.EncodeToString(digest[:]),
	})
	out := send(t, srv, http.MethodPost, "/api/devices/approve", string(body), session, "")
	var approval struct{ Redirect string }
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &approval) != nil {
		t.Fatalf("approve vault-browser: %d %s", out.Code, out.Body)
	}
	u, err := url.Parse(approval.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{
		"code":      {u.Query().Get("code")},
		"verifier":  {linkVerifier},
		"publicKey": {base64.StdEncoding.EncodeToString(spki)},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/vault-browser/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	tokResp := serve(srv, req)
	var tok struct{ Token string }
	if tokResp.Code != http.StatusOK || json.Unmarshal(tokResp.Body.Bytes(), &tok) != nil || tok.Token == "" {
		t.Fatalf("redeem vault-browser: %d %s", tokResp.Code, tokResp.Body)
	}
	return &signer{key: key, token: tok.Token, origin: api.DeviceOriginForTest(srv), now: clock}
}

func vaultBrowserAccount(srv *api.Server, s *signer, origin string) *httptest.ResponseRecorder {
	req := s.request(http.MethodGet, "/api/vault/account", nil)
	req.Header.Set("Origin", origin)
	return serve(srv, req)
}

func TestHostedVaultBrowserDeviceCeilingAndBackchannelLogout(t *testing.T) {
	t.Run("multi-tenant caps vault-browser at 8h idle / 24h abs and revokes on logout", func(t *testing.T) {
		m, f := multiSSO(t)
		const origin = "https://vault.example.test"
		m.cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), BrowserOrigin: origin}
		m.srv = api.NewServer(m.cfg, m.st)
		f.org = "org-a"

		cur := time.Now().UTC().Truncate(time.Second)
		clock := func() time.Time { return cur }
		api.SetClockForTest(m.srv, clock)

		stepUpSession := func(cookie *http.Cookie, action string) {
			t.Helper()
			hash := crypto.SHA256Hex([]byte(cookie.Value))
			if err := m.st.Sessions().StepUp(context.Background(), hash, cur, action); err != nil {
				t.Fatal(err)
			}
		}

		// Sign in twice (two SSO sids) + link one native desktop device.
		s1 := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-vb-1"))
		s2 := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-vb-2"))
		stepUpSession(s1, "approve")
		stepUpSession(s1, "")
		stepUpSession(s2, "approve")
		drive.AdmitOlderProgramsForTest(m.st.Drive(), true)

		vb1 := linkVaultBrowserForTest(t, m.srv, s1, origin, clock)
		vb2 := linkVaultBrowserForTest(t, m.srv, s2, origin, clock)
		native := linkSigned(t, m.srv, s1, api.DeviceOriginForTest(m.srv))
		native.now = clock

		if w := vaultBrowserAccount(m.srv, vb1, origin); w.Code != http.StatusOK {
			t.Fatalf("vb1 initial: %d %s", w.Code, w.Body)
		}

		// 1. Back-channel logout by sid revokes only vb1, leaving vb2 and native device working.
		if w := postLogout(m.srv, f.logoutToken(t, "alice", "sid-vb-1")); w.Code != http.StatusOK {
			t.Fatalf("back-channel logout sid-vb-1: %d %s", w.Code, w.Body)
		}
		if w := vaultBrowserAccount(m.srv, vb1, origin); w.Code != http.StatusUnauthorized {
			t.Fatalf("vb1 after sid back-channel logout: got %d, want 401", w.Code)
		}
		if w := vaultBrowserAccount(m.srv, vb2, origin); w.Code != http.StatusOK {
			t.Fatalf("vb2 affected by sid-vb-1 logout: got %d, want 200", w.Code)
		}
		if w := serve(m.srv, native.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("native device affected by sid-vb-1 logout: got %d, want 200", w.Code)
		}

		// 2. Pending vault-browser approval code is deleted/refused if back-channel logout arrives before redemption.
		sRace := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-vb-race"))
		stepUpSession(sRace, "approve")
		digest := sha256.Sum256([]byte(linkVerifier))
		approveBody, _ := json.Marshal(map[string]string{
			"redirect": origin + "/", "state": "race", "name": "Web browser",
			"platform": drive.VaultBrowserPlatform, "challenge": base64.RawURLEncoding.EncodeToString(digest[:]),
		})
		appResp := send(t, m.srv, http.MethodPost, "/api/devices/approve", string(approveBody), sRace, "")
		var app struct{ Redirect string }
		if appResp.Code != http.StatusOK || json.Unmarshal(appResp.Body.Bytes(), &app) != nil {
			t.Fatalf("approve race code: %d %s", appResp.Code, appResp.Body)
		}
		raceURL, _ := url.Parse(app.Redirect)
		if w := postLogout(m.srv, f.logoutToken(t, "alice", "sid-vb-race")); w.Code != http.StatusOK {
			t.Fatalf("logout race sid: %d", w.Code)
		}
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
		form := url.Values{"code": {raceURL.Query().Get("code")}, "verifier": {linkVerifier}, "publicKey": {base64.StdEncoding.EncodeToString(spki)}}
		req := httptest.NewRequest(http.MethodPost, "/api/vault-browser/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		if tokResp := serve(m.srv, req); tokResp.Code != http.StatusBadRequest {
			t.Fatalf("redeeming vault-browser code after sid logout: got %d, want 400", tokResp.Code)
		}

		// 3. Web sign-out (/api/auth/logout) revokes that session's vault-browser device, leaving native device alive.
		sOut := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-vb-signout"))
		stepUpSession(sOut, "approve")
		vbOut := linkVaultBrowserForTest(t, m.srv, sOut, origin, clock)
		if w := vaultBrowserAccount(m.srv, vbOut, origin); w.Code != http.StatusOK {
			t.Fatalf("vbOut before sign-out: %d", w.Code)
		}
		if w := do(t, m.srv, http.MethodPost, "/api/auth/logout", sOut); w.Code != http.StatusOK {
			t.Fatalf("logout: %d %s", w.Code, w.Body)
		}
		if w := vaultBrowserAccount(m.srv, vbOut, origin); w.Code != http.StatusUnauthorized {
			t.Fatalf("vbOut after web sign-out: got %d, want 401", w.Code)
		}
		if w := serve(m.srv, native.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("native device affected by web sign-out: got %d, want 200", w.Code)
		}

		// 4. Subject-wide back-channel logout revokes vault-browser devices before cutoff, leaving native alive.
		if w := postLogout(m.srv, f.logoutToken(t, "alice", "")); w.Code != http.StatusOK {
			t.Fatalf("sub back-channel logout: %d %s", w.Code, w.Body)
		}
		if w := vaultBrowserAccount(m.srv, vb2, origin); w.Code != http.StatusUnauthorized {
			t.Fatalf("vb2 after subject back-channel logout: got %d, want 401", w.Code)
		}
		if w := serve(m.srv, native.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("native device affected by subject back-channel logout: got %d, want 200", w.Code)
		}

		// 5. Idle boundary (8h) and absolute boundary (24h) on vault-browser.
		cur = time.Now().UTC().Truncate(time.Second).Add(15 * time.Minute) // past 10m logout fence
		sIdle := sessionCookie(ssoLogin(t, m.srv, f, "bob", "sid-vb-idle"))
		stepUpSession(sIdle, "approve")
		vbIdle := linkVaultBrowserForTest(t, m.srv, sIdle, origin, clock)
		stepUpSession(sIdle, "approve")
		vbAbs := linkVaultBrowserForTest(t, m.srv, sIdle, origin, clock)

		// Advance 7h59m59s: vbAbs touches and slides; vbIdle stays untouched.
		cur = cur.Add(8*time.Hour - time.Second)
		if w := vaultBrowserAccount(m.srv, vbAbs, origin); w.Code != http.StatusOK {
			t.Fatalf("vbAbs at 8h-1s: got %d, want 200", w.Code)
		}
		// Advance 1s -> exact 8h: vbIdle expires, vbAbs stays valid!
		cur = cur.Add(time.Second)
		if w := vaultBrowserAccount(m.srv, vbIdle, origin); w.Code != http.StatusUnauthorized {
			t.Fatalf("vbIdle at exact 8h idle: got %d, want 401", w.Code)
		}
		if w := vaultBrowserAccount(m.srv, vbAbs, origin); w.Code != http.StatusOK {
			t.Fatalf("vbAbs after idle slide at 8h: got %d, want 200", w.Code)
		}
		// Keep vbAbs active up to 24h-1s, then verify refusal at exact 24h.
		for _, step := range []time.Duration{6 * time.Hour, 6 * time.Hour, 3*time.Hour + 59*time.Minute + 59*time.Second} {
			cur = cur.Add(step)
			if w := vaultBrowserAccount(m.srv, vbAbs, origin); w.Code != http.StatusOK {
				t.Fatalf("vbAbs before 24h cap (+%v): got %d, want 200", step, w.Code)
			}
		}
		cur = cur.Add(time.Second)
		if w := vaultBrowserAccount(m.srv, vbAbs, origin); w.Code != http.StatusUnauthorized {
			t.Fatalf("vbAbs at exact 24h absolute cap: got %d, want 401", w.Code)
		}

		// 6. vault-browser approved mid-session never outlives its approving SSO session's 24h cap.
		cur = time.Now().UTC().Truncate(time.Second).Add(30 * time.Minute)
		sLate := sessionCookie(ssoLogin(t, m.srv, f, "bob", "sid-vb-late"))
		// Slide sLate through 10h, then step up and link vault-browser.
		cur = cur.Add(5 * time.Hour)
		if code := authCheck(t, m.srv, sLate); code != http.StatusOK {
			t.Fatalf("sLate at +5h: %d", code)
		}
		cur = cur.Add(5 * time.Hour)
		if code := authCheck(t, m.srv, sLate); code != http.StatusOK {
			t.Fatalf("sLate at +10h: %d", code)
		}
		stepUpSession(sLate, "approve")
		vbLate := linkVaultBrowserForTest(t, m.srv, sLate, origin, clock)
		// Advance 6h (session +16h), touch, advance 6h (session +22h), touch, advance 1h59m59s (session +23h59m59s).
		for _, step := range []time.Duration{6 * time.Hour, 6 * time.Hour, 1*time.Hour + 59*time.Minute + 59*time.Second} {
			cur = cur.Add(step)
			if w := vaultBrowserAccount(m.srv, vbLate, origin); w.Code != http.StatusOK {
				t.Fatalf("vbLate before session hard cap (+%v): got %d, want 200", step, w.Code)
			}
		}
		// At session +24h (only 14h after vbLate linked), vbLate must expire with its SSO session.
		cur = cur.Add(time.Second)
		if w := vaultBrowserAccount(m.srv, vbLate, origin); w.Code != http.StatusUnauthorized {
			t.Fatalf("vbLate outlived approving SSO session 24h cap: got %d, want 401", w.Code)
		}
	})

	t.Run("single-tenant vault-browser keeps 90d idle with no 24h cap", func(t *testing.T) {
		t.Parallel()
		_, st, cfg := setupTestServer(t)
		const origin = "https://editor.example.test"
		cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), BrowserOrigin: origin}
		srv := api.NewServer(cfg, st)
		cur := time.Now().UTC().Truncate(time.Second)
		clock := func() time.Time { return cur }
		api.SetClockForTest(srv, clock)

		user := loginAs(t, srv, st, "singlevb", "user")
		if err := st.Sessions().StepUp(context.Background(), crypto.SHA256Hex([]byte(user.Value)), cur, "approve"); err != nil {
			t.Fatal(err)
		}
		vb := linkVaultBrowserForTest(t, srv, user, origin, clock)
		cur = cur.Add(36 * time.Hour) // past both 8h and 24h
		if w := vaultBrowserAccount(srv, vb, origin); w.Code != http.StatusOK {
			t.Fatalf("single-tenant vault-browser at +36h: got %d, want 200", w.Code)
		}
	})
}

func TestHostedNativeDeviceCeiling(t *testing.T) {
	t.Run("multi-tenant caps native devices at 14d idle / 30d absolute and prunes them", func(t *testing.T) {
		t.Parallel()
		m := setupMultiServer(t)
		cur := time.Now().UTC().Truncate(time.Second)
		clock := func() time.Time { return cur }
		api.SetClockForTest(m.srv, clock)

		drive.AdmitOlderProgramsForTest(m.st.Drive(), true)
		// Step up a1's session so we can link devices.
		a1Cookie := m.session["a1"]
		if err := m.st.Sessions().StepUp(context.Background(), crypto.SHA256Hex([]byte(a1Cookie.Value)), cur, ""); err != nil {
			t.Fatal(err)
		}
		devIdle := linkSigned(t, m.srv, a1Cookie, api.DeviceOriginForTest(m.srv))
		devIdle.now = clock
		devAbs := linkSigned(t, m.srv, a1Cookie, api.DeviceOriginForTest(m.srv))
		devAbs.now = clock

		// Also link a phone via QR code to cover mobile platforms.
		phoneResp := send(t, m.srv, http.MethodPost, "/api/devices/phone-code", `{}`, a1Cookie, "")
		var phoneLink struct{ Link string }
		if phoneResp.Code != http.StatusOK || json.Unmarshal(phoneResp.Body.Bytes(), &phoneLink) != nil {
			t.Fatalf("phone-code: %d %s", phoneResp.Code, phoneResp.Body)
		}
		pu, _ := url.Parse(phoneLink.Link)
		pKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		pSPKI, _ := x509.MarshalPKIXPublicKey(&pKey.PublicKey)
		pForm := url.Values{"grant": {"qr"}, "code": {pu.Query().Get("code")}, "name": {"Pixel"}, "platform": {"android"}, "publicKey": {base64.StdEncoding.EncodeToString(pSPKI)}}
		pReq := httptest.NewRequest(http.MethodPost, "/api/devices/token", strings.NewReader(pForm.Encode()))
		pReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		pTokResp := serve(m.srv, pReq)
		var pTok struct{ Token string }
		if pTokResp.Code != http.StatusOK || json.Unmarshal(pTokResp.Body.Bytes(), &pTok) != nil {
			t.Fatalf("redeem phone: %d %s", pTokResp.Code, pTokResp.Body)
		}
		phone := &signer{key: pKey, token: pTok.Token, origin: api.DeviceOriginForTest(m.srv), now: clock}

		// 1. At 14d - 1s: devAbs and phone touch (slide); devIdle stays untouched.
		cur = cur.Add(14*24*time.Hour - time.Second)
		if w := serve(m.srv, devAbs.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("native devAbs at 14d-1s: got %d, want 200", w.Code)
		}
		if w := serve(m.srv, phone.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("phone at 14d-1s: got %d, want 200", w.Code)
		}
		// 2. At exact 14d: untouched devIdle expires (401), active devAbs & phone remain valid.
		cur = cur.Add(time.Second)
		if w := serve(m.srv, devIdle.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusUnauthorized {
			t.Fatalf("untouched native device at exact 14d: got %d, want 401", w.Code)
		}
		if w := serve(m.srv, devAbs.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("slid native device at 14d: got %d, want 200", w.Code)
		}
		// Devices() in multi mode omits the expired devIdle.
		devs, err := m.st.Drive().Devices(context.Background(), "a1")
		if err != nil {
			t.Fatal(err)
		}
		if len(devs) != 2 {
			t.Fatalf("live Devices() after devIdle expired: got %d, want 2", len(devs))
		}

		// 3. Slide active devices past 28d up to 30d-1s, then verify refusal at exact 30d.
		cur = cur.Add(10 * 24 * time.Hour) // t0 + 24d
		if w := serve(m.srv, devAbs.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("native devAbs at 24d: got %d, want 200", w.Code)
		}
		if w := serve(m.srv, phone.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("phone at 24d: got %d, want 200", w.Code)
		}
		cur = cur.Add(6*24*time.Hour - time.Second) // t0 + 30d - 1s
		if w := serve(m.srv, devAbs.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("native devAbs at 30d-1s: got %d, want 200", w.Code)
		}
		if w := serve(m.srv, phone.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("phone at 30d-1s: got %d, want 200", w.Code)
		}
		cur = cur.Add(time.Second) // exact t0 + 30d
		if w := serve(m.srv, devAbs.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusUnauthorized {
			t.Fatalf("native devAbs at exact 30d absolute cap: got %d, want 401", w.Code)
		}
		if w := serve(m.srv, phone.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusUnauthorized {
			t.Fatalf("phone at exact 30d absolute cap: got %d, want 401", w.Code)
		}

		// 4. PruneDevices ends all three as expired in multi mode, and keeps their rows for a later revocation.
		if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='a1' AND revoked_at>0 AND wipe=7`); n != 3 {
			t.Fatalf("PruneDevices ended %d hosted devices as expired, want 3", n)
		}
	})

	t.Run("single-tenant native device keeps 90d idle and no 30d hard cap", func(t *testing.T) {
		t.Parallel()
		srv, st, _ := setupTestServer(t)
		cur := time.Now().UTC().Truncate(time.Second)
		clock := func() time.Time { return cur }
		api.SetClockForTest(srv, clock)

		user := loginAs(t, srv, st, "singledesk", "user")
		dev := linkSigned(t, srv, user, api.DeviceOriginForTest(srv))
		dev.now = clock

		// Untouched for 35 days (past both 14d and 30d) stays valid in single mode.
		cur = cur.Add(35 * 24 * time.Hour)
		if w := serve(srv, dev.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
			t.Fatalf("single-tenant native device at +35d: got %d, want 200", w.Code)
		}
	})
}

func TestLogoutFencesConcurrentVaultBrowserRequest(t *testing.T) {
	m, f := multiSSO(t)
	const origin = "https://vault.example.test"
	m.cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), BrowserOrigin: origin}
	m.srv = api.NewServer(m.cfg, m.st)
	f.org = "org-a"

	cur := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return cur }
	api.SetClockForTest(m.srv, clock)

	loginResp := ssoLogin(t, m.srv, f, "alice", "sid-vb-fence")
	sess := cookieByName(loginResp, auth.SessionCookieName)
	csrf := cookieByName(loginResp, auth.CSRFCookieName)
	if sess == nil || csrf == nil {
		t.Fatalf("missing session or csrf cookie")
	}
	sessHash := crypto.SHA256Hex([]byte(sess.Value))
	if err := m.st.Sessions().StepUp(context.Background(), sessHash, cur, "approve"); err != nil {
		t.Fatal(err)
	}
	vb := linkVaultBrowserForTest(t, m.srv, sess, origin, clock)
	if w := vaultBrowserAccount(m.srv, vb, origin); w.Code != http.StatusOK {
		t.Fatalf("vb before logout: got %d, want 200", w.Code)
	}

	// Pause EndSession after the fence and session deletion commit, before device revocation runs.
	paused := make(chan struct{})
	release := make(chan struct{})
	api.SetAfterEndSessionDeleteForTest(m.srv, func() {
		close(paused)
		<-release
	})

	logoutCtx, cancelLogout := context.WithCancel(context.Background())
	logoutDone := make(chan struct{})
	go func() {
		defer close(logoutDone)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil).WithContext(logoutCtx)
		req.AddCookie(sess)
		req.Header.Set(auth.HeaderCSRF, csrf.Value)
		w := httptest.NewRecorder()
		m.srv.ServeHTTP(w, req)
	}()
	released := false
	defer func() {
		cancelLogout()
		if !released {
			close(release)
		}
		<-logoutDone
		api.SetAfterEndSessionDeleteForTest(m.srv, nil)
	}()

	<-paused

	// 1. Session is deleted, device row is NOT yet marked revoked, yet fence immediately refuses with 401.
	if n := m.count(t, `SELECT COUNT(*) FROM sessions WHERE token_hash=?`, sessHash); n != 0 {
		t.Fatalf("session still present while paused after deletion: %d", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE session_hash=? AND revoked_at=0`, sessHash); n != 1 {
		t.Fatalf("expected unrevoked device row before phase-2 revocation: %d", n)
	}
	if w := vaultBrowserAccount(m.srv, vb, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("bound vault-browser during paused logout: got %d, want 401", w.Code)
	}

	// 2. Cancel the logout request so phase-2 revocation fails; resume and wait for logout to return.
	cancelLogout()
	released = true
	close(release)
	<-logoutDone
	api.SetAfterEndSessionDeleteForTest(m.srv, nil)

	// 3. After cancellation, the device row is still unrevoked, yet fence keeps returning 401.
	if w := vaultBrowserAccount(m.srv, vb, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("bound vault-browser after cancelled logout: got %d, want 401", w.Code)
	}

	// 4. The prune keeps the fence while it lasts, so the stranded row stays refused; once the
	// fence expires the prune reconciles the row and drops the fence.
	if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM session_logouts WHERE token_hash=?`, sessHash); n != 1 {
		t.Fatalf("prune dropped an unexpired sign-out fence: %d left", n)
	}
	if w := vaultBrowserAccount(m.srv, vb, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("bound vault-browser after a prune before fence expiry: got %d, want 401", w.Code)
	}
	cur = cur.Add(drive.HostedVaultBrowserHard + time.Hour + time.Minute)
	if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE session_hash=? AND revoked_at=0`, sessHash); n != 0 {
		t.Fatalf("PruneDevices left %d unrevoked fenced vault-browser rows", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM session_logouts WHERE token_hash=?`, sessHash); n != 0 {
		t.Fatalf("prune left the expired sign-out fence: %d", n)
	}
}

func TestBackchannelLogoutFenceSurvivesInterruptedDeviceRevocation(t *testing.T) {
	m, f := multiSSO(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	const origin = "https://vault.example.test"
	m.cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), BrowserOrigin: origin}
	m.srv = api.NewServer(m.cfg, m.st)
	f.org = "org-a"

	base := time.Now().UTC().Truncate(time.Second)
	cur := base
	clock := func() time.Time { return cur }
	api.SetClockForTest(m.srv, clock)

	stepUp := func(cookie *http.Cookie, action string) {
		t.Helper()
		if err := m.st.Sessions().StepUp(context.Background(), crypto.SHA256Hex([]byte(cookie.Value)), cur, action); err != nil {
			t.Fatal(err)
		}
	}
	postLogoutWithCtx := func(ctx context.Context, tok string) *httptest.ResponseRecorder {
		form := url.Values{"logout_token": {tok}}.Encode()
		req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/backchannel-logout", strings.NewReader(form)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		m.srv.ServeHTTP(w, req)
		return w
	}

	checkSession := func(stage string, cookie *http.Cookie, want int) {
		t.Helper()
		if got := authCheck(t, m.srv, cookie); got != want {
			t.Errorf("%s: browser session got %d, want %d", stage, got, want)
		}
	}

	// --- Part 1: SID back-channel logout ---
	s1 := sessionCookie(ssoLoginAt(t, m.srv, f, "alice", "sid-bc-fence-1", base.Add(-10*time.Second)))
	s2 := sessionCookie(ssoLoginAt(t, m.srv, f, "alice", "sid-bc-fence-2", base.Add(-10*time.Second)))
	stepUp(s1, "approve")
	stepUp(s1, "")
	stepUp(s2, "approve")
	vb1 := linkVaultBrowserForTest(t, m.srv, s1, origin, clock)
	vb2 := linkVaultBrowserForTest(t, m.srv, s2, origin, clock)
	native := linkSigned(t, m.srv, s1, api.DeviceOriginForTest(m.srv))
	native.now = clock
	// Also stage an unredeemed vault-browser code under sid-bc-fence-1.
	stepUp(s1, "approve")
	digest := sha256.Sum256([]byte(linkVerifier))
	codeBody, _ := json.Marshal(map[string]string{
		"redirect": origin + "/", "state": "bc-pending-1", "name": "Pending browser",
		"platform": drive.VaultBrowserPlatform, "challenge": base64.RawURLEncoding.EncodeToString(digest[:]),
	})
	if appResp := send(t, m.srv, http.MethodPost, "/api/devices/approve", string(codeBody), s1, ""); appResp.Code != http.StatusOK {
		t.Fatalf("approve pending sid code: %d %s", appResp.Code, appResp.Body)
	}

	paused := make(chan struct{})
	release := make(chan struct{})
	api.SetAfterSSOLogoutFenceForTest(m.srv, func() {
		close(paused)
		<-release
	})
	logoutCtx, cancelLogout := context.WithCancel(context.Background())
	logoutDone := make(chan struct{})
	go func() {
		defer close(logoutDone)
		postLogoutWithCtx(logoutCtx, f.logoutToken(t, "alice", "sid-bc-fence-1"))
	}()
	released := false
	defer func() {
		cancelLogout()
		if !released {
			close(release)
		}
		<-logoutDone
		api.SetAfterSSOLogoutFenceForTest(m.srv, nil)
	}()

	<-paused

	checkSession("paused SID logout", s1, http.StatusUnauthorized)
	checkSession("other SID", s2, http.StatusOK)
	// 1a. Device row is still unrevoked, yet live sso_logouts fence rejects vb1 immediately while keeping vb2 & native working.
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-bc-fence-1' AND revoked_at=0`); n != 1 {
		t.Fatalf("expected unrevoked sid device row while paused: %d", n)
	}
	if w := vaultBrowserAccount(m.srv, vb1, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vb1 during paused sid back-channel logout: got %d, want 401", w.Code)
	}
	if w := vaultBrowserAccount(m.srv, vb2, origin); w.Code != http.StatusOK {
		t.Fatalf("unrelated sid vb2 affected: got %d, want 200", w.Code)
	}
	if w := serve(m.srv, native.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
		t.Fatalf("native device affected by sid fence: got %d, want 200", w.Code)
	}

	// 1b. Cancel the back-channel logout so phase-2 revocation fails; fence still refuses vb1.
	cancelLogout()
	released = true
	close(release)
	<-logoutDone
	api.SetAfterSSOLogoutFenceForTest(m.srv, nil)

	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-bc-fence-1' AND revoked_at=0`); n != 1 {
		t.Fatalf("expected stranded unrevoked sid device row after cancellation: %d", n)
	}
	if w := vaultBrowserAccount(m.srv, vb1, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vb1 after cancelled sid back-channel logout: got %d, want 401", w.Code)
	}

	checkSession("cancelled SID logout", s1, http.StatusUnauthorized)

	// 1c. Advance past SSOLogoutFence (10m) before PruneDevices runs: vb1 must stay rejected,
	// and PruneDevices must reconcile the stranded device and pending code before removing the expired fence.
	cur = cur.Add(store.SSOLogoutFence + 5*time.Minute)
	checkSession("expired SID fence", s1, http.StatusUnauthorized)
	if w := vaultBrowserAccount(m.srv, vb1, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vb1 past fence expires_at before pruning: got %d, want 401", w.Code)
	}
	if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-bc-fence-1' AND revoked_at=0`); n != 0 {
		t.Fatalf("PruneDevices left %d unrevoked sid-fenced vault-browser rows", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_device_codes WHERE sso_sid='sid-bc-fence-1'`); n != 0 {
		t.Fatalf("PruneDevices left %d sid-fenced device codes", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sessions WHERE sso_sid='sid-bc-fence-1'`); n != 0 {
		t.Errorf("pruned SID fence: %d session rows left", n)
	}
	checkSession("pruned SID fence", s1, http.StatusUnauthorized)
	if n := m.count(t, `SELECT COUNT(*) FROM sso_logouts WHERE sid='sid-bc-fence-1'`); n != 0 {
		t.Fatalf("PruneDevices left %d expired sso_logouts rows", n)
	}
	if w := vaultBrowserAccount(m.srv, vb1, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vb1 after PruneDevices removed expired sso_logouts fence: got %d, want 401", w.Code)
	}
	if w := vaultBrowserAccount(m.srv, vb2, origin); w.Code != http.StatusOK {
		t.Fatalf("vb2 after PruneDevices: got %d, want 200", w.Code)
	}

	// --- Part 2: Subject-wide back-channel logout ---
	// Reset cur to base. The logout token is issued at base too, not when this line runs, so its
	// cutoff falls between bob's two logins however long the test takes.
	cur = base
	bobLogout := f.sign(t, "logout+jwt", map[string]any{"sub": "bob", "jti": "bob", "org_id": f.org, "iat": base.Unix(),
		"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}})
	sBobOld := sessionCookie(ssoLoginAt(t, m.srv, f, "bob", "sid-sub-old", base.Add(-10*time.Second)))
	stepUp(sBobOld, "approve")
	stepUp(sBobOld, "")
	vbBobOld := linkVaultBrowserForTest(t, m.srv, sBobOld, origin, clock)
	nativeBob := linkSigned(t, m.srv, sBobOld, api.DeviceOriginForTest(m.srv))
	nativeBob.now = clock
	stepUp(sBobOld, "approve")
	if appResp := send(t, m.srv, http.MethodPost, "/api/devices/approve", string(codeBody), sBobOld, ""); appResp.Code != http.StatusOK {
		t.Fatalf("approve pending subject code: %d %s", appResp.Code, appResp.Body)
	}

	subPaused := make(chan struct{})
	subRelease := make(chan struct{})
	api.SetAfterSSOLogoutFenceForTest(m.srv, func() {
		close(subPaused)
		<-subRelease
	})
	subCtx, cancelSub := context.WithCancel(context.Background())
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		postLogoutWithCtx(subCtx, bobLogout)
	}()
	subReleased := false
	defer func() {
		cancelSub()
		if !subReleased {
			close(subRelease)
		}
		<-subDone
		api.SetAfterSSOLogoutFenceForTest(m.srv, nil)
	}()

	<-subPaused

	checkSession("paused subject logout", sBobOld, http.StatusUnauthorized)
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-sub-old' AND revoked_at=0`); n != 1 {
		t.Fatalf("expected unrevoked subject device row while paused: %d", n)
	}
	if w := vaultBrowserAccount(m.srv, vbBobOld, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vbBobOld during paused subject back-channel logout: got %d, want 401", w.Code)
	}
	if w := serve(m.srv, nativeBob.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
		t.Fatalf("nativeBob affected by subject fence: got %d, want 200", w.Code)
	}

	cancelSub()
	subReleased = true
	close(subRelease)
	<-subDone
	api.SetAfterSSOLogoutFenceForTest(m.srv, nil)

	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-sub-old' AND revoked_at=0`); n != 1 {
		t.Fatalf("expected stranded unrevoked subject device row after cancellation: %d", n)
	}
	if w := vaultBrowserAccount(m.srv, vbBobOld, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vbBobOld after cancelled subject back-channel logout: got %d, want 401", w.Code)
	}

	checkSession("cancelled subject logout", sBobOld, http.StatusUnauthorized)

	// A fresh post-cutoff SSO login for bob succeeds and its vault-browser device works while vbBobOld stays fenced.
	cur = cur.Add(5 * time.Second)
	sBobNew := sessionCookie(ssoLoginAt(t, m.srv, f, "bob", "sid-sub-new", cur))
	stepUp(sBobNew, "approve")
	vbBobNew := linkVaultBrowserForTest(t, m.srv, sBobNew, origin, clock)
	if w := vaultBrowserAccount(m.srv, vbBobNew, origin); w.Code != http.StatusOK {
		t.Fatalf("post-cutoff vbBobNew: got %d, want 200", w.Code)
	}
	if w := vaultBrowserAccount(m.srv, vbBobOld, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vbBobOld after bob's new login: got %d, want 401", w.Code)
	}

	// Advance past SSOLogoutFence and prune: stranded pre-cutoff device + code are reconciled,
	// expired subject fence is removed, and post-cutoff vbBobNew stays usable.
	cur = cur.Add(store.SSOLogoutFence + 5*time.Minute)
	checkSession("expired subject fence", sBobOld, http.StatusUnauthorized)
	if w := vaultBrowserAccount(m.srv, vbBobOld, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vbBobOld past subject fence expires_at before pruning: got %d, want 401", w.Code)
	}
	if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-sub-old' AND revoked_at=0`); n != 0 {
		t.Fatalf("PruneDevices left %d unrevoked subject-fenced vault-browser rows", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_device_codes WHERE sso_sid='sid-sub-old'`); n != 0 {
		t.Fatalf("PruneDevices left %d subject-fenced device codes", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sessions WHERE sso_sid='sid-sub-old'`); n != 0 {
		t.Errorf("pruned subject fence: %d session rows left", n)
	}
	checkSession("pruned subject fence", sBobOld, http.StatusUnauthorized)
	checkSession("post-cutoff login after pruning", sBobNew, http.StatusOK)
	if n := m.count(t, `SELECT COUNT(*) FROM sso_subject_logouts WHERE subject='bob'`); n != 0 {
		t.Fatalf("PruneDevices left %d expired sso_subject_logouts rows", n)
	}
	if w := vaultBrowserAccount(m.srv, vbBobOld, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vbBobOld after PruneDevices removed expired subject fence: got %d, want 401", w.Code)
	}
	if w := vaultBrowserAccount(m.srv, vbBobNew, origin); w.Code != http.StatusOK {
		t.Fatalf("post-cutoff vbBobNew after PruneDevices: got %d, want 200", w.Code)
	}
	if w := serve(m.srv, nativeBob.request(http.MethodGet, "/api/drive/device", nil)); w.Code != http.StatusOK {
		t.Fatalf("nativeBob after PruneDevices: got %d, want 200", w.Code)
	}

	// --- Part 3: Expired SSO fence pruned by a subsequent logout reconciles first ---
	cur = base
	s3 := sessionCookie(ssoLoginAt(t, m.srv, f, "alice", "sid-bc-fence-3", base.Add(-10*time.Second)))
	stepUp(s3, "approve")
	vb3 := linkVaultBrowserForTest(t, m.srv, s3, origin, clock)

	p3 := make(chan struct{})
	r3 := make(chan struct{})
	api.SetAfterSSOLogoutFenceForTest(m.srv, func() {
		close(p3)
		<-r3
	})
	ctx3, cancel3 := context.WithCancel(context.Background())
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		postLogoutWithCtx(ctx3, f.logoutToken(t, "alice", "sid-bc-fence-3"))
	}()
	<-p3
	cancel3()
	close(r3)
	<-done3
	api.SetAfterSSOLogoutFenceForTest(m.srv, nil)

	// Advance past the fence's expiry and log out an unrelated SID. That logout touches only its
	// own rows: the stranded device stays unrevoked, and stays refused because the expired
	// fence is still there until the prune reconciles it.
	cur = cur.Add(store.SSOLogoutFence + 5*time.Minute)
	if w := postLogout(m.srv, f.logoutToken(t, "alice", "sid-bc-unrelated")); w.Code != http.StatusOK {
		t.Fatalf("unrelated sid logout: %d %s", w.Code, w.Body)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-bc-fence-3' AND revoked_at=0`); n != 1 {
		t.Fatalf("an unrelated logout reconciled another sid's stranded device: %d unrevoked, want 1", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sso_logouts WHERE sid='sid-bc-fence-3'`); n != 1 {
		t.Fatalf("an unrelated logout pruned another sid's expired fence: %d left, want 1", n)
	}
	if w := vaultBrowserAccount(m.srv, vb3, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vb3 behind its expired fence after an unrelated logout: got %d, want 401", w.Code)
	}
	if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sso_sid='sid-bc-fence-3' AND revoked_at=0`); n != 0 {
		t.Fatalf("prune dropped the expired fence without reconciling the stranded device: %d unrevoked", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sso_logouts WHERE sid='sid-bc-fence-3'`); n != 0 {
		t.Fatalf("prune left the expired fence: %d", n)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM sessions WHERE sso_sid='sid-bc-fence-3'`); n != 0 {
		t.Errorf("prune left %d session rows of the fenced sid", n)
	}
	checkSession("prune of the expired fence", s3, http.StatusUnauthorized)
	if w := vaultBrowserAccount(m.srv, vb3, origin); w.Code != http.StatusUnauthorized {
		t.Fatalf("vb3 after the prune: got %d, want 401", w.Code)
	}
}

func TestServiceTokensListRenewAndExpiryReason(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	cur := time.Now().UTC().Truncate(time.Second)
	api.SetClockForTest(m.srv, func() time.Time { return cur })

	wsA := m.ids["org-a"]["workspace"]
	wsB := m.ids["org-b"]["workspace"]
	a1 := m.session["a1"]
	stepUpA1 := func() {
		t.Helper()
		if err := m.st.Sessions().StepUp(context.Background(), crypto.SHA256Hex([]byte(a1.Value)), cur, ""); err != nil {
			t.Fatal(err)
		}
	}
	stepUpA1()

	// 1. Create service token -> returns expires capped at 90d, counted from the step-up.
	wantExp := cur.Add(drive.ServiceTokenMaxTTL).Unix()
	cur = cur.Add(2 * time.Second)
	createResp := send(t, m.srv, http.MethodPost, "/api/drive/workspaces/"+wsA+"/tokens", `{"name":"CI runner","role":"reader"}`, a1, "")
	var created struct {
		ID      string `json:"id"`
		Token   string `json:"token"`
		Expires int64  `json:"expires"`
	}
	if createResp.Code != http.StatusCreated || json.Unmarshal(createResp.Body.Bytes(), &created) != nil || created.ID == "" || created.Token == "" {
		t.Fatalf("create token: %d %s", createResp.Code, createResp.Body)
	}
	if created.Expires != wantExp {
		t.Fatalf("created expires = %d, want %d (90d)", created.Expires, wantExp)
	}

	// 2. List service tokens -> shows active token with expiry and expired=false.
	listResp := send(t, m.srv, http.MethodGet, "/api/drive/workspaces/"+wsA+"/tokens", "", a1, "")
	var list []drive.ServiceTokenInfo
	if listResp.Code != http.StatusOK || json.Unmarshal(listResp.Body.Bytes(), &list) != nil || len(list) != 1 || list[0].ID != created.ID || list[0].Expired || list[0].Expires != wantExp {
		t.Fatalf("list tokens: %d %s", listResp.Code, listResp.Body)
	}

	// 3. Valid at 90d - 1s.
	callWithToken := func(tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/drive/workspaces", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		m.srv.ServeHTTP(w, req)
		return w
	}
	cur = time.Unix(wantExp-1, 0).UTC()
	if w := callWithToken(created.Token); w.Code != http.StatusOK {
		t.Fatalf("token at 90d-1s: %d %s", w.Code, w.Body)
	}

	// 4. At exact 90d: refused with visible expiry reason (code=service_token_expired), never silent.
	cur = cur.Add(time.Second)
	expCall := callWithToken(created.Token)
	if expCall.Code != http.StatusUnauthorized || !strings.Contains(expCall.Body.String(), `"service_token_expired"`) {
		t.Fatalf("token at exact 90d: got %d %s, want 401 with service_token_expired", expCall.Code, expCall.Body)
	}

	// Fresh session for a1 at t0+90d to inspect list and renew.
	uA1, err := m.st.Users().GetUserByID(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	a1, err = api.IssueSessionForTest(m.srv, context.Background(), uA1)
	if err != nil {
		t.Fatal(err)
	}
	// List still shows the expired token with expired=true.
	listResp = send(t, m.srv, http.MethodGet, "/api/drive/workspaces/"+wsA+"/tokens", "", a1, "")
	if listResp.Code != http.StatusOK || json.Unmarshal(listResp.Body.Bytes(), &list) != nil || len(list) != 1 || !list[0].Expired {
		t.Fatalf("list expired token: %d %s", listResp.Code, listResp.Body)
	}

	// 5. Renew requires step-up (403 step_up_mfa_required for hosted local fixture when stale).
	cur = cur.Add(6 * time.Minute)
	if w := send(t, m.srv, http.MethodPost, "/api/drive/tokens/"+created.ID+"/renew", `{}`, a1, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"step_up_mfa_required"`) {
		t.Fatalf("renew without fresh step-up: %d %s", w.Code, w.Body)
	}
	stepUpA1()
	renewResp := send(t, m.srv, http.MethodPost, "/api/drive/tokens/"+created.ID+"/renew", `{}`, a1, "")
	var renewed struct {
		ID      string `json:"id"`
		Token   string `json:"token"`
		Name    string `json:"name"`
		Role    string `json:"role"`
		Expires int64  `json:"expires"`
	}
	if renewResp.Code != http.StatusCreated || json.Unmarshal(renewResp.Body.Bytes(), &renewed) != nil || renewed.ID == "" || renewed.ID == created.ID || renewed.Token == "" || renewed.Token == created.Token {
		t.Fatalf("renew token: %d %s", renewResp.Code, renewResp.Body)
	}
	if renewed.Name != "CI runner" || renewed.Role != "reader" || renewed.Expires != cur.Add(drive.ServiceTokenMaxTTL).Unix() {
		t.Fatalf("renewed metadata mismatch: %+v", renewed)
	}
	// Old token is now revoked (plain invalid credential), new token works immediately.
	if w := callWithToken(created.Token); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "service_token_expired") {
		t.Fatalf("old token after renew: %d %s", w.Code, w.Body)
	}
	if w := callWithToken(renewed.Token); w.Code != http.StatusOK {
		t.Fatalf("renewed token: %d %s", w.Code, w.Body)
	}

	// 6. Cross-org isolation: org A manager cannot list or renew org B's tokens.
	tokB, err := m.st.Drive().CreateServiceToken(context.Background(), "b1", wsB, "OrgB bot", "reader", strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	missList := send(t, m.srv, http.MethodGet, "/api/drive/workspaces/"+uuid.NewString()+"/tokens", "", a1, "")
	crossList := send(t, m.srv, http.MethodGet, "/api/drive/workspaces/"+wsB+"/tokens", "", a1, "")
	if crossList.Code != missList.Code || crossList.Body.String() != missList.Body.String() {
		t.Fatalf("cross-org list tokens: %d %s vs missing %d %s", crossList.Code, crossList.Body, missList.Code, missList.Body)
	}
	missRenew := send(t, m.srv, http.MethodPost, "/api/drive/tokens/"+uuid.NewString()+"/renew", `{}`, a1, "")
	crossRenew := send(t, m.srv, http.MethodPost, "/api/drive/tokens/"+tokB+"/renew", `{}`, a1, "")
	if crossRenew.Code != missRenew.Code || crossRenew.Body.String() != missRenew.Body.String() {
		t.Fatalf("cross-org renew token: %d %s vs missing %d %s", crossRenew.Code, crossRenew.Body, missRenew.Code, missRenew.Body)
	}
	if w := callWithToken(strings.Repeat("b", 64)); w.Code != http.StatusOK {
		t.Fatalf("org B token was disturbed by org A renew attempt: %d", w.Code)
	}
}
