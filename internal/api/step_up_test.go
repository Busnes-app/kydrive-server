package api_test

import (
	"context"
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
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// stepUpCode reports the 403 step-up refusal's method, or "" when w is not one.
func stepUpCode(w *httptest.ResponseRecorder) string {
	var body struct{ Code, Method string }
	if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != "step_up_required" {
		return ""
	}
	return body.Method
}

// TestStepUpGuardsSessionOutlivingCredentials pins Q2 and Q3: WebDAV passwords, agent tokens,
// service tokens, linked computers and guest links are minted only within five minutes of
// re-proving the user.
func TestStepUpGuardsSessionOutlivingCredentials(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	user := loginAs(t, srv, st, "stepper", "admin")
	// After the sign-in that set the step-up time, so at(d) is at least d past it however slowly
	// a loaded host runs the setup.
	start := time.Now()
	at := func(d time.Duration) { api.SetClockForTest(srv, func() time.Time { return start.Add(d) }) }
	w, err := st.Drive().CreateWorkspace(ctx, "usr_stepper", "Steps", 8<<20)
	if err == nil {
		err = st.Groups().ReplaceGroup(ctx, &store.Group{ID: "steppers", DisplayName: "Steppers", Members: []string{"usr_stepper"}}, true)
	}
	if err == nil {
		err = st.Drive().Grant(ctx, "usr_stepper", w.ID, "steppers", "manager")
	}
	var folder drive.Folder
	if err == nil {
		folder, err = st.Drive().AddFolder(ctx, "usr_stepper", w.ID, "", "Out")
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := send(t, srv, "PUT", "/api/drive/guest-links-policy", `{"enabled":true,"max_days":30}`, user, ""); got.Code != http.StatusOK {
		t.Fatalf("guest policy: %d", got.Code)
	}
	creates := []struct{ path, body string }{
		{"/api/drive/workspaces/" + w.ID + "/tokens", `{"name":"Robot","role":"editor"}`},
		{"/api/devices/approve", approveBody("http://127.0.0.1:53682/cb")},
		{"/api/devices/phone-code", `{}`},
		{"/api/drive/folders/" + folder.ID + "/guest-links", `{"days":7}`}, // Q3: a guest link outlives the session too
	}
	// A password sign-in is itself a fresh proof.
	for _, c := range creates {
		if got := send(t, srv, "POST", c.path, c.body, user, ""); got.Code/100 != 2 {
			t.Fatalf("fresh sign-in %s: %d %s", c.path, got.Code, got.Body.String())
		}
	}
	at(stepUpAge())
	for _, c := range creates {
		if got := send(t, srv, "POST", c.path, c.body, user, ""); stepUpCode(got) != "password" {
			t.Fatalf("stale session %s: %d %s", c.path, got.Code, got.Body.String())
		}
	}
	if got := send(t, srv, "POST", "/api/auth/step-up", `{"password":"wrong password here"}`, user, ""); got.Code != http.StatusForbidden {
		t.Fatalf("wrong password: %d %s", got.Code, got.Body.String())
	}
	if got := send(t, srv, "POST", "/api/auth/step-up", `{"password":"SuperSecretPass123!"}`, user, ""); got.Code != http.StatusOK {
		t.Fatalf("step-up: %d %s", got.Code, got.Body.String())
	}
	for _, c := range creates {
		if got := send(t, srv, "POST", c.path, c.body, user, ""); got.Code/100 != 2 {
			t.Fatalf("after step-up %s: %d %s", c.path, got.Code, got.Body.String())
		}
	}
	// Listing and revoking stay plain session routes.
	at(2 * stepUpAge())
	if got := send(t, srv, "GET", "/api/devices", "", user, ""); got.Code != http.StatusOK {
		t.Fatalf("list after the window: %d", got.Code)
	}
	// The step-up limit is the login limit: ten wrong passwords lock out the eleventh try.
	for i := 0; i < 10; i++ {
		send(t, srv, "POST", "/api/auth/step-up", `{"password":"wrong password here"}`, user, "")
	}
	if got := send(t, srv, "POST", "/api/auth/step-up", `{"password":"SuperSecretPass123!"}`, user, ""); got.Code != http.StatusTooManyRequests {
		t.Fatalf("step-up past the login limit: %d", got.Code)
	}
}

func stepUpAge() time.Duration { return 5*time.Minute + time.Second }

// TestSSOStepUp pins the KyIdentity step-up: max_age=0, a required fresh auth_time for the
// session's own subject, and a window dated from auth_time.
func TestSSOStepUp(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision = f.issuer, "client", true
	srv = api.NewServer(cfg, st)
	alice := sessionCookie(ssoLogin(t, srv, f, "alice", "sid-1"))
	sessionCookie(ssoLogin(t, srv, f, "bob", "sid-2"))
	if alice == nil {
		t.Fatal("no SSO session")
	}
	const create = `{}`
	// An SSO sign-in is not a proof of presence: KyIdentity may have reused its own session.
	if got := send(t, srv, "POST", "/api/devices/phone-code", create, alice, ""); stepUpCode(got) != "sso" {
		t.Fatalf("SSO session without step-up: %d %s", got.Code, got.Body.String())
	}
	if got := send(t, srv, "POST", "/api/auth/step-up", `{"password":"x"}`, alice, ""); got.Code != http.StatusConflict {
		t.Fatalf("password step-up for SSO account: %d", got.Code)
	}

	stepUpWith := func(claims map[string]any, back string, forge func(*http.Cookie)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&return="+url.QueryEscape(back), nil)
		req.AddCookie(alice)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		loc, err := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusFound || err != nil || loc.Query().Get("max_age") != "0" || loc.Query().Get("acr_values") != "urn:kysignon:acr:mfa" {
			t.Fatalf("step-up redirect: %d %s", w.Code, w.Header().Get("Location"))
		}
		claims["nonce"] = loc.Query().Get("nonce")
		f.idToken = f.sign(t, "", claims)
		req = httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+loc.Query().Get("state"), nil)
		for _, c := range w.Result().Cookies() {
			if strings.HasPrefix(c.Name, "ky_stepup_") && forge != nil {
				forge(c)
			}
			req.AddCookie(c)
		}
		req.AddCookie(alice)
		w = httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	stepUp := func(claims map[string]any, back string) *httptest.ResponseRecorder {
		t.Helper()
		return stepUpWith(claims, back, nil)
	}
	now := time.Now().Unix()
	// A browser cannot back-date the start so that a stale auth_time passes (orchestrator, PR #112).
	stale := map[string]any{"sub": "alice", "sid": "sid-1", "auth_time": now - 1800}
	// A genuine cookie from another flow started an hour ago: its MAC is good, but for another state.
	api.SetClockForTest(srv, func() time.Time { return time.Unix(now-3600, 0) })
	req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&return=/", nil)
	req.AddCookie(alice)
	early := httptest.NewRecorder()
	srv.ServeHTTP(early, req)
	api.SetClockForTest(srv, time.Now)
	var otherFlow string
	for _, c := range early.Result().Cookies() {
		if strings.HasPrefix(c.Name, "ky_stepup_") {
			otherFlow = c.Value
		}
	}
	// A genuine flow saved for an hour and completed now is refused, whatever auth_time says.
	api.SetClockForTest(srv, func() time.Time { return time.Unix(now-3600, 0) })
	if got := stepUpWith(stale, "/", func(*http.Cookie) { api.SetClockForTest(srv, time.Now) }); got.Code != http.StatusBadRequest {
		t.Fatalf("replayed old flow: %d %s", got.Code, got.Body.String())
	}
	for name, forge := range map[string]func(*http.Cookie){
		"another state's cookie": func(c *http.Cookie) { c.Value = otherFlow },
		"unsigned start": func(c *http.Cookie) {
			c.Value = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(now-3600, 10) + "|/"))
		},
		"re-signed start": func(c *http.Cookie) {
			_, mac, _ := strings.Cut(c.Value, ".")
			c.Value = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(now-3600, 10)+"|/")) + "." + mac
		},
	} {
		if got := stepUpWith(stale, "/", forge); got.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, got.Code, got.Body.String())
		}
	}
	for name, claims := range map[string]map[string]any{
		"no auth_time":    {"sub": "alice", "sid": "sid-1"},
		"stale auth_time": {"sub": "alice", "sid": "sid-1", "auth_time": now - 3600},
		"other subject":   {"sub": "bob", "sid": "sid-2", "auth_time": now},
	} {
		if got := stepUp(claims, "/"); got.Code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", name, got.Code, got.Body.String())
		}
		if got := send(t, srv, "POST", "/api/devices/phone-code", create, alice, ""); stepUpCode(got) != "sso" {
			t.Fatalf("%s granted a step-up: %d", name, got.Code)
		}
	}
	// An off-site return path falls back to the app, however it is disguised.
	for _, back := range []string{"//evil.example/x", "/\t/evil.example", "/\\evil.example", "https://evil.example/", "/\n/evil.example"} {
		if got := stepUp(map[string]any{"sub": "alice", "sid": "sid-1", "auth_time": now}, back); got.Code != http.StatusFound || got.Header().Get("Location") != "/" {
			t.Fatalf("off-site return %q: %d %q", back, got.Code, got.Header().Get("Location"))
		}
	}
	if got := send(t, srv, "POST", "/api/devices/phone-code", create, alice, ""); got.Code != http.StatusOK {
		t.Fatalf("after SSO step-up: %d %s", got.Code, got.Body.String())
	}
	// The window counts from auth_time, not from when the callback ran.
	api.SetClockForTest(srv, func() time.Time { return time.Unix(now, 0).Add(stepUpAge()) })
	if got := send(t, srv, "POST", "/api/devices/phone-code", create, alice, ""); stepUpCode(got) != "sso" {
		t.Fatalf("window outlived auth_time: %d", got.Code)
	}
	later := time.Now().Add(stepUpAge()).Unix()
	if got := stepUp(map[string]any{"sub": "alice", "sid": "sid-1", "auth_time": later}, "/settings?x=1"); got.Code != http.StatusFound || got.Header().Get("Location") != "/settings?x=1" {
		t.Fatalf("return path: %d %q", got.Code, got.Header().Get("Location"))
	}
	if got := send(t, srv, "POST", "/api/devices/phone-code", create, alice, ""); got.Code != http.StatusOK {
		t.Fatalf("after a second SSO step-up: %d %s", got.Code, got.Body.String())
	}
	records, _, err := st.Audit().ListAuditRecords(context.Background(), 0, 100)
	audited := 0
	for _, r := range records {
		if r.Action == "auth.step_up" && r.Details == "method=sso" {
			audited++
		}
	}
	if err != nil || audited != 6 { // five off-site returns and the second step-up
		t.Fatalf("SSO step-ups audited %d times: %v", audited, err)
	}
}

// TestRevokeWithWipeNeedsStepUp: a wipe erases a device's files, so a stale session cannot ask
// for one; a plain revoke only cuts access and stays open.
func TestRevokeWithWipeNeedsStepUp(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "wiper", "user")
	start := time.Now()
	devices := func() []string {
		var out []struct{ ID string }
		got := send(t, srv, "GET", "/api/devices", "", user, "")
		if err := json.Unmarshal(got.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(out))
		for i, d := range out {
			ids[i] = d.ID
		}
		return ids
	}
	linkDevice(t, srv, user)
	api.SetClockForTest(srv, func() time.Time { return start.Add(stepUpAge()) })
	id := devices()[0]
	got := send(t, srv, "DELETE", "/api/devices/"+id+"?wipe=true", "", user, "")
	if got.Code != http.StatusForbidden || stepUpCode(got) != "password" || len(devices()) != 1 {
		t.Fatalf("stale wipe: %d %s", got.Code, got.Body.String())
	}
	// A policy default of wipe, with no query, is a wipe too.
	if got = send(t, srv, "DELETE", "/api/devices/"+id, "", user, ""); got.Code != http.StatusForbidden || len(devices()) != 1 {
		t.Fatalf("stale default wipe: %d %s", got.Code, got.Body.String())
	}
	if got = send(t, srv, "POST", "/api/auth/step-up", `{"password":"SuperSecretPass123!"}`, user, ""); got.Code != http.StatusOK {
		t.Fatalf("step-up: %d %s", got.Code, got.Body.String())
	}
	if got = send(t, srv, "DELETE", "/api/devices/"+id+"?wipe=true", "", user, ""); got.Code != http.StatusOK {
		t.Fatalf("fresh wipe: %d %s", got.Code, got.Body.String())
	}
	// Without a wipe, a stale session still revokes.
	linkDevice(t, srv, user)
	api.SetClockForTest(srv, func() time.Time { return start.Add(2 * stepUpAge()) })
	if got = send(t, srv, "DELETE", "/api/devices/"+devices()[0]+"?wipe=false", "", user, ""); got.Code != http.StatusOK {
		t.Fatalf("stale plain revoke: %d %s", got.Code, got.Body.String())
	}
}
