package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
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

	action := ""
	stepUpWith := func(claims map[string]any, back string, forge func(*http.Cookie)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&action="+url.QueryEscape(action)+"&return="+url.QueryEscape(back), nil)
		req.AddCookie(alice)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		loc, err := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusFound || err != nil || loc.Query().Get("max_age") != "0" || loc.Query().Has("acr_values") { // self-hosted: no factor asked for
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
	// A step-up for the approval opens that and nothing else, and only once.
	action = "approve"
	api.SetClockForTest(srv, time.Now)
	now = time.Now().Unix()
	if got := stepUp(map[string]any{"sub": "alice", "sid": "sid-1", "auth_time": now}, "/"); got.Code != http.StatusFound {
		t.Fatalf("approve step-up: %d %s", got.Code, got.Body.String())
	}
	if got := stepUp(map[string]any{"sub": "alice", "sid": "sid-1", "auth_time": now}, "/"); got.Code != http.StatusFound {
		t.Fatalf("second approve step-up: %d %s", got.Code, got.Body.String())
	}
	if got := send(t, srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), alice, ""); got.Code != http.StatusOK {
		t.Fatalf("approve after its step-up: %d %s", got.Code, got.Body.String())
	}
	if got := send(t, srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), alice, ""); stepUpCode(got) != "sso" {
		t.Fatalf("a second approve reused the step-up: %d", got.Code)
	}
	// The browser cannot name an action the server does not know or smuggle cookie delimiters.
	for _, bogus := range []string{"anything", "wipe:", "wipe:dev1|https://evil.example/", "wipe:dev1 evil"} {
		req = httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&action="+url.QueryEscape(bogus)+"&return=/", nil)
		req.AddCookie(alice)
		bad := httptest.NewRecorder()
		srv.ServeHTTP(bad, req)
		if bad.Code != http.StatusBadRequest {
			t.Fatalf("bad action %q: %d", bogus, bad.Code)
		}
	}
	records, _, err := st.Audit().ListAuditRecords(context.Background(), 0, 100)
	audited := 0
	for _, r := range records {
		if r.Action == "auth.step_up" && strings.HasPrefix(r.Details, "method=sso") {
			audited++
		}
	}
	if err != nil || audited != 8 { // five off-site returns, the second step-up and two approve step-ups
		t.Fatalf("SSO step-ups audited %d times: %v", audited, err)
	}
}

// TestWipeStepUpIsBoundAndSingleUse: a wipe needs a step-up for that device, spent by it; a
// revoke never waits for one, so a lost phone can always be cut off.
func TestWipeStepUpIsBoundAndSingleUse(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "wiper", "user")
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
	revokedAs := func(token string) string {
		return strings.TrimSpace(send(t, srv, "GET", "/api/drive/workspaces", "", nil, token).Body.String())
	}
	tokens := []string{linkDevice(t, srv, user), linkDevice(t, srv, user), linkDevice(t, srv, user)}
	ids := devices()
	if len(ids) != 3 {
		t.Fatalf("devices: %v", ids)
	}
	del := func(id string) *httptest.ResponseRecorder {
		return send(t, srv, "DELETE", "/api/devices/"+id+"?wipe=true", "", user, "")
	}
	body := func(w *httptest.ResponseRecorder) string { return strings.TrimSpace(w.Body.String()) }

	// Without a step-up the revoke still happens, unwiped, and says the wipe is pending.
	if got := del(ids[0]); got.Code != http.StatusOK || body(got) != `{"wipe":false,"wipe_pending":true}` || len(devices()) != 2 {
		t.Fatalf("revoke without step-up: %d %s", got.Code, got.Body.String())
	}
	if got := revokedAs(tokens[0]); got != `{"error":"device_wipe_pending"}` {
		t.Fatalf("revoked with queued wipe should report device_wipe_pending, got: %s", got)
	}
	if got := send(t, srv, "GET", "/api/devices/pending-wipes", "", user, ""); !strings.Contains(got.Body.String(), ids[0]) || strings.Contains(got.Body.String(), ids[1]) {
		t.Fatalf("pending wipes: %s", got.Body.String())
	}
	// The wipe itself needs the step-up, for that device.
	wipe := func(id string) *httptest.ResponseRecorder {
		return send(t, srv, "POST", "/api/devices/"+id+"/wipe", `{}`, user, "")
	}
	if got := wipe(ids[0]); got.Code != http.StatusForbidden || stepUpCode(got) != "password" {
		t.Fatalf("wipe without step-up: %d %s", got.Code, got.Body.String())
	}
	// A general step-up and one for another action or device open nothing.
	for _, action := range []string{"", "approve", "wipe:" + ids[1]} {
		stepUpFor(t, srv, user, action)
		if got := wipe(ids[0]); got.Code != http.StatusForbidden {
			t.Fatalf("step-up for %q wiped: %d %s", action, got.Code, got.Body.String())
		}
	}
	stepUpFor(t, srv, user, "wipe:"+ids[0])
	if got := wipe(ids[0]); got.Code != http.StatusOK {
		t.Fatalf("wipe with its step-up: %d %s", got.Code, got.Body.String())
	}
	if got := revokedAs(tokens[0]); got != `{"error":"device_revoked","wipe":true}` {
		t.Fatalf("wipe not delivered: %s", got)
	}
	// Single use: the same step-up does not wipe again, nor another device.
	if got := wipe(ids[0]); got.Code != http.StatusForbidden {
		t.Fatalf("a spent step-up wiped: %d", got.Code)
	}
	// A live device cannot be wiped through this route.
	stepUpFor(t, srv, user, "wipe:"+ids[1])
	if got := wipe(ids[1]); got.Code != http.StatusForbidden && got.Code != http.StatusNotFound {
		t.Fatalf("wipe of a live device: %d %s", got.Code, got.Body.String())
	}
	if len(devices()) != 2 {
		t.Fatal("wiping a live device revoked it")
	}
	// With the step-up in hand the revoke wipes at once, and uses it up.
	stepUpFor(t, srv, user, "wipe:"+ids[1])
	if got := del(ids[1]); got.Code != http.StatusOK || body(got) != `{"wipe":true,"wipe_pending":false}` {
		t.Fatalf("revoke with step-up: %d %s", got.Code, got.Body.String())
	}
	if got := revokedAs(tokens[1]); got != `{"error":"device_revoked","wipe":true}` {
		t.Fatalf("revoke with step-up did not wipe: %s", got)
	}
	if got := del(ids[2]); body(got) != `{"wipe":false,"wipe_pending":true}` {
		t.Fatalf("a spent step-up wiped the next device: %d %s", got.Code, got.Body.String())
	}
	// The window still bounds it: a step-up older than five minutes opens nothing.
	stepUpFor(t, srv, user, "wipe:"+ids[2])
	api.SetClockForTest(srv, func() time.Time { return time.Now().Add(stepUpAge()) })
	if got := wipe(ids[2]); got.Code != http.StatusForbidden {
		t.Fatalf("an expired step-up wiped: %d", got.Code)
	}
}

// TestApproveStepUpIsBoundAndSingleUse: approving a linked device, which can enrol a first
// vault key, takes a step-up for that action alone, once.
func TestApproveStepUpIsBoundAndSingleUse(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "approver", "user")
	try := func() int {
		return send(t, srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), user, "").Code
	}
	// The sign-in's own general step-up, and one for another action, do not approve.
	if got := try(); got != http.StatusForbidden {
		t.Fatalf("approve on a general step-up: %d", got)
	}
	stepUpFor(t, srv, user, "wipe:x")
	if got := try(); got != http.StatusForbidden {
		t.Fatalf("approve on a wipe step-up: %d", got)
	}
	stepUpFor(t, srv, user, "approve")
	if got := try(); got != http.StatusOK {
		t.Fatalf("approve on its step-up: %d", got)
	}
	if got := try(); got != http.StatusForbidden {
		t.Fatalf("a second approve reused the step-up: %d", got)
	}
	for _, bogus := range []string{"nonsense", "wipe:", "wipe:dev1|https://evil.example/", "wipe:dev1 evil"} {
		body, _ := json.Marshal(map[string]string{"password": "SuperSecretPass123!", "action": bogus})
		if got := send(t, srv, "POST", "/api/auth/step-up", string(body), user, ""); got.Code != http.StatusBadRequest {
			t.Fatalf("bad action %q: %d", bogus, got.Code)
		}
	}
}

// TestQueuedWipeDeliverableAfterInterimPoll exercises a device sync client across a queued wipe:
// queuing a wipe denies access immediately with device_wipe_pending (not final device_revoked
// with wipe=false) so an interim poll retains its credential and receives the wipe instruction
// once step-up confirms it, removing synced files. A non-wipe revoke still returns final
// device_revoked with wipe=false immediately.
func TestQueuedWipeDeliverableAfterInterimPoll(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "wiper-client", "user")
	tokens := []string{linkDevice(t, srv, user), linkDevice(t, srv, user)}
	var listed []struct{ ID string }
	if err := json.Unmarshal(send(t, srv, "GET", "/api/devices", "", user, "").Body.Bytes(), &listed); err != nil || len(listed) != 2 {
		t.Fatalf("list devices: %v %v", listed, err)
	}

	// Simulate a sync client holding its credential in the keyring and synced files on disk.
	type syncClient struct {
		token      string
		syncedFile string
		stopped    bool
	}
	poll := func(c *syncClient) (int, string) {
		if c.token == "" {
			t.Fatal("client polled after deleting its credential")
		}
		got := send(t, srv, "GET", "/api/drive/workspaces", "", nil, c.token)
		if got.Code == http.StatusUnauthorized {
			var resp struct {
				Error string `json:"error"`
				Wipe  bool   `json:"wipe"`
			}
			_ = json.Unmarshal(got.Body.Bytes(), &resp)
			switch resp.Error {
			case "device_revoked":
				c.stopped = true
				c.token = ""
				if resp.Wipe {
					_ = os.Remove(c.syncedFile)
				}
			case "device_wipe_pending":
				// Access is denied, but a wipe confirmation is pending: stop syncing and keep
				// the credential so a subsequent poll receives the confirmed wipe.
				c.stopped = true
			}
		}
		return got.Code, strings.TrimSpace(got.Body.String())
	}

	dir := t.TempDir()
	queuedFile := filepath.Join(dir, "synced.txt")
	if err := os.WriteFile(queuedFile, []byte("sensitive synced copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &syncClient{token: tokens[0], syncedFile: queuedFile}

	// Sanity check: before revocation the client can sync.
	if code, body := poll(client); code != http.StatusOK {
		t.Fatalf("live device poll: %d %s", code, body)
	}

	// Queue a wipe without step-up: device is revoked immediately and wipe_pending=true.
	if got := send(t, srv, "DELETE", "/api/devices/"+listed[0].ID+"?wipe=true", "", user, ""); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"wipe":false,"wipe_pending":true}` {
		t.Fatalf("queue wipe: %d %s", got.Code, got.Body.String())
	}

	// Interim poll before step-up confirmation: access is denied with device_wipe_pending,
	// credential is retained, and DELETE /api/devices/self cannot clear the pending wipe.
	if code, body := poll(client); code != http.StatusUnauthorized || body != `{"error":"device_wipe_pending"}` {
		t.Fatalf("interim poll: %d %s", code, body)
	}
	if !client.stopped || client.token == "" {
		t.Fatalf("interim poll should stop syncing while retaining credential: %+v", client)
	}
	if got := send(t, srv, "DELETE", "/api/devices/self", "", nil, client.token); got.Code != http.StatusUnauthorized || strings.TrimSpace(got.Body.String()) != `{"error":"device_wipe_pending"}` {
		t.Fatalf("self-unlink during pending wipe: %d %s", got.Code, got.Body.String())
	}

	// Confirm the wipe with a bound step-up.
	stepUpFor(t, srv, user, "wipe:"+listed[0].ID)
	if got := send(t, srv, "POST", "/api/devices/"+listed[0].ID+"/wipe", `{}`, user, ""); got.Code != http.StatusOK {
		t.Fatalf("confirm wipe: %d %s", got.Code, got.Body.String())
	}

	// Next poll with the retained credential delivers final device_revoked with wipe=true and removes synced files.
	if code, body := poll(client); code != http.StatusUnauthorized || body != `{"error":"device_revoked","wipe":true}` {
		t.Fatalf("post-confirmation poll: %d %s", code, body)
	}
	if client.token != "" {
		t.Fatal("client kept credential after final device_revoked")
	}
	if _, err := os.Stat(queuedFile); !os.IsNotExist(err) {
		t.Fatalf("synced file still present after confirmed wipe: %v", err)
	}

	// Contrast: a plain non-wipe revoke immediately returns final device_revoked with wipe=false,
	// deleting the credential while preserving synced files.
	keepFile := filepath.Join(dir, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("keep local copy"), 0o600); err != nil {
		t.Fatal(err)
	}
	nonWipe := &syncClient{token: tokens[1], syncedFile: keepFile}
	if got := send(t, srv, "DELETE", "/api/devices/"+listed[1].ID+"?wipe=false", "", user, ""); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"wipe":false,"wipe_pending":false}` {
		t.Fatalf("non-wipe revoke: %d %s", got.Code, got.Body.String())
	}
	if code, body := poll(nonWipe); code != http.StatusUnauthorized || body != `{"error":"device_revoked","wipe":false}` {
		t.Fatalf("non-wipe revoke poll: %d %s", code, body)
	}
	if nonWipe.token != "" {
		t.Fatal("non-wipe revoke should drop credential immediately")
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("non-wipe revoke removed local copy: %v", err)
	}
}

// TestHostedPasswordStepUpRefused verifies that in multi-tenant mode a password alone never
// satisfies a step-up (including approve and wipe:<id>), so hosted local break-glass accounts
// cannot approve devices or confirm wipes, while single-tenant password step-up keeps working.
func TestHostedPasswordStepUpRefused(t *testing.T) {
	m := setupMultiServer(t)
	w := postLogin(m.srv, "192.0.2.55", map[string]string{"username": "staff", "password": "SuperSecretPass123!"})
	staffCookie := sessionCookie(w)
	if w.Code != http.StatusOK || staffCookie == nil {
		t.Fatalf("break-glass login: %d %s", w.Code, w.Body.String())
	}

	// Give the break-glass account a revoked device with a queued wipe via the store so we can
	// verify POST /api/devices/{id}/wipe stays refused even after a password step-up attempt.
	login := drive.WithLogin(t.Context(), drive.Login{TokenHash: crypto.SHA256Hex([]byte(staffCookie.Value)), At: time.Now()})
	code, err := m.st.Drive().ApproveLink(login, "staff", "Recovery laptop", "linux", linkChallenge(), "http://127.0.0.1:53682/cb")
	if err != nil {
		t.Fatal(err)
	}
	if out := redeem(m.srv, code, linkVerifier); out.Code != http.StatusOK {
		t.Fatalf("redeem device: %d %s", out.Code, out.Body.String())
	}
	var devs []struct{ ID string }
	if err := json.Unmarshal(send(t, m.srv, "GET", "/api/devices", "", staffCookie, "").Body.Bytes(), &devs); err != nil || len(devs) != 1 {
		t.Fatalf("list devices: %v %v", devs, err)
	}
	if got := send(t, m.srv, "DELETE", "/api/devices/"+devs[0].ID+"?wipe=true", "", staffCookie, ""); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"wipe":false,"wipe_pending":true}` {
		t.Fatalf("queue wipe: %d %s", got.Code, got.Body.String())
	}

	for _, action := range []string{"", "approve", "wipe:" + devs[0].ID} {
		body, _ := json.Marshal(map[string]string{"password": "SuperSecretPass123!", "action": action})
		got := send(t, m.srv, "POST", "/api/auth/step-up", string(body), staffCookie, "")
		if got.Code != http.StatusForbidden {
			t.Fatalf("hosted password step-up for %q: got %d %s, want 403", action, got.Code, got.Body.String())
		}
		var resp struct{ Code, Error string }
		if json.Unmarshal(got.Body.Bytes(), &resp) != nil || resp.Code != "step_up_mfa_required" || resp.Error == "" {
			t.Fatalf("hosted password step-up body for %q: %s", action, got.Body.String())
		}
	}
	sess, err := m.st.Sessions().GetSession(t.Context(), crypto.SHA256Hex([]byte(staffCookie.Value)))
	if err != nil {
		t.Fatal(err)
	}
	if sess.StepUpAction != "" || !sess.BoundStepUpAt.IsZero() {
		t.Fatalf("refused password step-up wrote bound step-up state: %+v", sess)
	}
	if got := send(t, m.srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), staffCookie, ""); got.Code != http.StatusForbidden {
		t.Fatalf("hosted break-glass approve: got %d %s, want 403", got.Code, got.Body.String())
	}
	if got := send(t, m.srv, "POST", "/api/devices/"+devs[0].ID+"/wipe", `{}`, staffCookie, ""); got.Code != http.StatusForbidden {
		t.Fatalf("hosted break-glass wipe: got %d %s, want 403", got.Code, got.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&action=approve&return=/", nil)
	req.AddCookie(staffCookie)
	ssoStart := httptest.NewRecorder()
	m.srv.ServeHTTP(ssoStart, req)
	if ssoStart.Code != http.StatusForbidden {
		t.Fatalf("hosted break-glass SSO step-up start: got %d %s, want 403", ssoStart.Code, ssoStart.Body.String())
	}

	// Single-tenant/self-hosted password step-up still works for general, approve and wipe:<id>.
	singleSrv, singleSt, _ := setupTestServer(t)
	localUser := loginAs(t, singleSrv, singleSt, "selfhost", "admin")
	stepUpFor(t, singleSrv, localUser, "")
	token := linkDevice(t, singleSrv, localUser) // uses password step-up for "approve"
	var singleDevs []struct{ ID string }
	if err := json.Unmarshal(send(t, singleSrv, "GET", "/api/devices", "", localUser, "").Body.Bytes(), &singleDevs); err != nil || len(singleDevs) != 1 {
		t.Fatalf("single-tenant devices: %v %v", singleDevs, err)
	}
	stepUpFor(t, singleSrv, localUser, "wipe:"+singleDevs[0].ID)
	if got := send(t, singleSrv, "DELETE", "/api/devices/"+singleDevs[0].ID+"?wipe=true", "", localUser, ""); got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != `{"wipe":true,"wipe_pending":false}` {
		t.Fatalf("single-tenant wipe with password step-up: %d %s", got.Code, got.Body.String())
	}
	if got := strings.TrimSpace(send(t, singleSrv, "GET", "/api/drive/workspaces", "", nil, token).Body.String()); got != `{"error":"device_revoked","wipe":true}` {
		t.Fatalf("single-tenant wiped device poll: %s", got)
	}
}

// TestBoundStepUpSpendRejectsStalledExpiry verifies that a request validated just before the
// five-minute window expires cannot stall and spend the proof after the window has closed.
func TestBoundStepUpSpendRejectsStalledExpiry(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "staller", "user")
	start := time.Now().UTC().Truncate(time.Second)
	api.SetClockForTest(srv, func() time.Time { return start })
	stepUpFor(t, srv, user, "approve")

	// First two s.now() calls (stepUpFresh in requireStepUpOrKeyring and takeStepUp) see 4m59s
	// (fresh); the third s.now() call when calling SpendStepUp sees 5m01s (just past the window).
	var calls atomic.Int32
	api.SetClockForTest(srv, func() time.Time {
		if calls.Add(1) <= 2 {
			return start.Add(5*time.Minute - time.Second)
		}
		return start.Add(5*time.Minute + time.Second)
	})
	if got := send(t, srv, "POST", "/api/devices/approve", approveBody("http://127.0.0.1:53682/cb"), user, ""); got.Code != http.StatusForbidden {
		t.Fatalf("stalled approve past step-up window: got %d %s, want 403", got.Code, got.Body.String())
	}
	if got := calls.Load(); got < 3 {
		t.Fatalf("expected SpendStepUp to be reached after stepUpFresh passed, got %d clock reads", got)
	}
}
