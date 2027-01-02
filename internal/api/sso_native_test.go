package api_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

const (
	nativeStart    = "/api/sso/kysignon/native/start"
	nativeExchange = "/api/sso/kysignon/native/exchange"
	nativeBinding  = "/api/sso/kysignon/native/binding"
	assetLinks     = `[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"com.example.drive","sha256_cert_fingerprints":["AA"]}}]`
)

// phoneSignIn runs the app's sign-in against an install with an encrypted workspace, of which upmgr
// and upzed are members.
type phoneSignIn struct {
	*exportVault
	pk, verifier string
	now          time.Time
	say          map[string]any // said in every ID token, over what begin says
	from         string         // the address post comes from, "" for the usual one
}

// phoneFlow is one sign-in between its start and its exchange.
type phoneFlow struct{ state, nonce, sid string }

func newPhoneSignIn(t *testing.T) *phoneSignIn {
	v := newExportVault(t) // the fake provider swaps http.DefaultTransport: no t.Parallel
	v.cfg.Server.AndroidAssetLinks = assetLinks
	v.m.srv = api.NewServer(v.cfg, v.st)
	v.srv = v.m.srv
	key, err := xwing.Generate()
	if err != nil {
		t.Fatal(err)
	}
	h := &phoneSignIn{exportVault: v, pk: base64.RawURLEncoding.EncodeToString(key.Public().Bytes()), verifier: strings.Repeat("v", 43), now: time.Now()}
	api.SetClockForTest(h.srv, func() time.Time { return h.now })
	return h
}

func phoneKey(h *phoneSignIn) *signer {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return &signer{key: key, origin: api.DeviceOriginForTest(h.srv), now: func() time.Time { return h.now }}
}

func (d *signer) public() string {
	der, _ := x509.MarshalPKIXPublicKey(&d.key.PublicKey)
	return base64.StdEncoding.EncodeToString(der)
}

func (h *phoneSignIn) post(path string, body map[string]any, headers ...string) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", path, bytes.NewReader(data))
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	if h.from != "" {
		r.RemoteAddr = h.from
	}
	return serve(h.srv, r)
}

func (h *phoneSignIn) startBody() map[string]any {
	sum := sha256.Sum256([]byte(h.verifier))
	return map[string]any{"keyring_pk": h.pk, "code_challenge": base64.RawURLEncoding.EncodeToString(sum[:]), "code_challenge_method": "S256"}
}

// begin starts a sign-in and has KyIdentity confirm it for subject.
func (h *phoneSignIn) begin(subject string) phoneFlow {
	h.t.Helper()
	w := h.post(nativeStart, h.startBody())
	var out struct {
		URL   string `json:"authorize_url"`
		State string `json:"state"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		h.t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	u, _ := url.Parse(out.URL)
	fl := phoneFlow{state: out.State, nonce: u.Query().Get("nonce"), sid: "sid-" + out.State[:8]}
	claims := map[string]any{"sub": subject, "preferred_username": subject, "sid": fl.sid, "nonce": fl.nonce, "org_id": h.org,
		"iat": h.now.Unix(), "exp": h.now.Add(time.Hour).Unix(),
		"keyring_handoff": map[string]any{"org_id": h.org, "keyring_version": keyringRingUUID, "key_version": 1, "delivered": true}}
	maps.Copy(claims, h.say)
	h.f.idToken = h.f.sign(h.t, "", claims)
	return fl
}

func (h *phoneSignIn) body(fl phoneFlow, d *signer) map[string]any {
	return map[string]any{"code": "code-" + fl.sid, "state": fl.state, "code_verifier": h.verifier, "keyring_pk": h.pk, "public_key": d.public(), "name": "Pixel 9", "platform": "android"}
}

type phoneAnswer struct {
	Token   string `json:"token"`
	Device  string `json:"device_id"`
	User    string `json:"user_id"`
	Org     string `json:"org_id"`
	Subject string `json:"subject"`
	Error   string `json:"error"`
	Code    string `json:"code"`
	Wipe    *bool  `json:"wipe"`
}

func phoneSaid(t *testing.T, w *httptest.ResponseRecorder, code int) (out phoneAnswer) {
	t.Helper()
	if w.Code != code || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("answer %d %s, want %d", w.Code, w.Body, code)
	}
	return out
}

// link signs subject in on a new phone.
func (h *phoneSignIn) link(subject string) (*signer, phoneAnswer) {
	h.t.Helper()
	d := phoneKey(h)
	out := phoneSaid(h.t, h.post(nativeExchange, h.body(h.begin(subject), d)), 200)
	d.token = out.Token
	return d, out
}

// renew exchanges fl for a renewal of device, signed by old, with next as the new key.
func (h *phoneSignIn) renew(fl phoneFlow, device string, old, next *signer) *httptest.ResponseRecorder {
	body := h.body(fl, next)
	body["device_id"] = device
	data, _ := json.Marshal(body)
	r := old.request("POST", nativeExchange, data)
	r.Header.Del("Authorization")
	return serve(h.srv, r)
}

func (h *phoneSignIn) ask(d *signer, method, path string, code int) phoneAnswer {
	h.t.Helper()
	w := serve(h.srv, d.request(method, path, nil))
	if w.Code != code {
		h.t.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
	}
	var out phoneAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func TestPhoneSignsInAndReads(t *testing.T) {
	h := newPhoneSignIn(t)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	w := h.post(nativeStart, h.startBody())
	var out map[string]string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out) != 2 || len(out["state"]) > 128 || w.Header().Get("Cache-Control") != "no-store" || len(w.Result().Cookies()) != 0 {
		t.Fatalf("start: %d %v %s", w.Code, w.Header(), w.Body)
	}
	u, _ := url.Parse(out["authorize_url"])
	q := u.Query()
	for name, want := range map[string]string{"client_id": h.cfg.SSO.KySignOnClientID, "redirect_uri": h.cfg.Server.AppURL + "/auth/android/callback", "state": out["state"],
		"code_challenge": h.startBody()["code_challenge"].(string), "code_challenge_method": "S256", "keyring_pk": h.pk, "response_type": "code"} {
		if got := q[name]; len(got) != 1 || got[0] != want {
			t.Errorf("authorize URL %s = %q, want %q", name, got, want)
		}
	}
	if !strings.HasPrefix(u.String(), h.f.issuer+"/authorize?") || len(q["nonce"]) != 1 || len(q.Get("nonce")) != 64 || strings.Contains(u.String(), h.verifier) {
		t.Errorf("authorize URL %s", u)
	}

	fl := h.begin("upmgr")
	d := phoneKey(h)
	in := phoneSaid(t, h.post(nativeExchange, h.body(fl, d)), 200)
	d.token = in.Token
	if in.User != "usr_upmgr" || in.Org != h.org || in.Subject != "upmgr" || in.Device == "" {
		t.Fatalf("exchange answers %+v", in)
	}
	r := d.request("POST", nativeBinding, nil)
	w = serve(h.srv, r)
	var b keyringhandoff.Binding
	want := keyringhandoff.Binding{HandoffExpected: true, Issuer: h.f.issuer, OrgID: h.org, UserID: "upmgr", ClientID: h.cfg.SSO.KySignOnClientID,
		RedirectURI: h.cfg.Server.AppURL + "/auth/android/callback", Code: "code-" + fl.sid, Nonce: fl.nonce, KeyringPK: h.pk}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &b) != nil || b != want || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("binding: %d %s", w.Code, w.Body)
	}
	h.ask(d, "POST", nativeBinding, 404) // once

	h.ask(d, "GET", "/api/drive/device", 200)
	h.ask(d, "GET", "/api/vault/account", 200)
	if w := serve(h.srv, d.request("GET", h.version(), nil)); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), h.exportVault.body) {
		t.Fatalf("the file: %d", w.Code)
	}
	if n := h.m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='sso.native_login' AND user_id='usr_upmgr' AND ip_address=''`); n != 1 {
		t.Errorf("%d sign-in records", n)
	}
	for _, secret := range []string{"code-" + fl.sid, fl.nonce, h.pk, h.verifier, in.Token} {
		if strings.Contains(logged.String(), secret) {
			t.Errorf("the log names %q", secret)
		}
	}
	// A day later the sign-in is over and the link is not.
	h.now = h.now.Add(24 * time.Hour)
	if e := h.ask(d, "GET", "/api/vault/account", 401); e.Error != "sign_in_again" || e.Wipe != nil {
		t.Errorf("after a day: %+v", e)
	}
	h.ask(d, "GET", "/api/drive/device", 200)
	h.ask(d, "DELETE", "/api/devices/self", 204)
	if e := h.ask(d, "GET", "/api/drive/device", 401); e.Error != "device_revoked" || e.Wipe == nil || *e.Wipe {
		t.Errorf("after signing out: %+v", e)
	}
}

func TestPhoneBindingRunsOut(t *testing.T) {
	h := newPhoneSignIn(t)
	d, _ := h.link("upmgr")
	h.now = h.now.Add(keyringhandoff.BindingTTL)
	h.ask(d, "POST", nativeBinding, 404)
}

func TestPhoneSignInOnlyForTheApp(t *testing.T) {
	h := newPhoneSignIn(t)
	cookie := h.session("upmgr")
	for _, path := range []string{nativeStart, nativeExchange, nativeBinding} {
		for _, header := range [][]string{{"Origin", h.cfg.Server.AppURL}, {"Sec-Fetch-Site", "same-origin"}, {"Sec-Fetch-Mode", "cors"}, {"Cookie", cookie.String()}} {
			if w := h.post(path, h.startBody(), header...); w.Code != 403 {
				t.Errorf("%s with %s: %d %s", path, header[0], w.Code, w.Body)
			}
		}
	}
	other := strings.Repeat("A", len(h.pk))
	for name, change := range map[string]map[string]any{
		"no key": {"keyring_pk": ""}, "a wrong key": {"keyring_pk": other[:100]}, "plain": {"code_challenge_method": "plain"},
		"a short challenge": {"code_challenge": "abc"}, "an unknown field": {"return": "/"},
	} {
		body := h.startBody()
		maps.Copy(body, change)
		if w := h.post(nativeStart, body); w.Code != 400 {
			t.Errorf("start with %s: %d", name, w.Code)
		}
	}
}

func TestPhoneSignInIsOffUnlessConfigured(t *testing.T) {
	h := newPhoneSignIn(t)
	paths := []string{"POST " + nativeStart, "POST " + nativeExchange, "POST " + nativeBinding, "GET /auth/android/callback", "GET /.well-known/assetlinks.json"}
	codes := func() (out []int) {
		for _, p := range paths {
			method, path, _ := strings.Cut(p, " ")
			out = append(out, send(t, h.srv, method, path, `{}`, nil, "").Code)
		}
		return out
	}
	if got := codes(); !slices.Equal(got, []int{400, 400, 401, 200, 200}) {
		t.Fatalf("on: %v", got)
	}
	off := []int{404, 404, 404, 404, 404}
	h.cfg.Server.AndroidAssetLinks = ""
	if got := codes(); !slices.Equal(got, off) {
		t.Errorf("without asset links: %v", got)
	}
	h.cfg.Server.AndroidAssetLinks, h.cfg.SSO.Enabled = assetLinks, false
	if got := codes(); !slices.Equal(got, off) {
		t.Errorf("without sign-on: %v", got)
	}
}

func TestPhoneCallbackPage(t *testing.T) {
	h := newPhoneSignIn(t)
	w := do(t, h.srv, "GET", "/auth/android/callback?code=secret-code&state=x", nil)
	page := w.Body.String()
	script := regexp.MustCompile(`(?s)<script>(.*)</script>`).FindStringSubmatch(page)
	if w.Code != 200 || script == nil || strings.Contains(page, "secret-code") {
		t.Fatalf("page: %d %s", w.Code, page)
	}
	sum := sha256.Sum256([]byte(script[1]))
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'; script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"';") {
		t.Errorf("CSP %q", csp)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || len(w.Result().Cookies()) != 0 {
		t.Errorf("headers %v", w.Header())
	}
	if w := do(t, h.srv, "GET", "/.well-known/assetlinks.json", nil); w.Body.String() != assetLinks || w.Header().Get("Content-Type") != "application/json" {
		t.Errorf("asset links: %v %s", w.Header(), w.Body)
	}
}

func TestPhoneExchangeRefuses(t *testing.T) {
	h := newPhoneSignIn(t)
	tries := 0
	links := func() int { return h.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE read_only=1`) }
	try := func(name string, change map[string]any, code int, want string) {
		t.Helper()
		tries++
		h.from = fmt.Sprintf("192.0.2.%d:1", tries) // each its own attempt limit
		body := h.body(h.begin("upmgr"), phoneKey(h))
		maps.Copy(body, change)
		w := h.post(nativeExchange, body)
		if w.Code != code || !strings.Contains(w.Body.String(), want) || links() != 0 {
			t.Errorf("%s: %d %s, want %d %s; %d links", name, w.Code, w.Body, code, want, links())
		}
	}
	key, _ := xwing.Generate()
	pk := base64.RawURLEncoding.EncodeToString(key.Public().Bytes())
	const invalid = "Invalid sign-in exchange request"
	try("no code", map[string]any{"code": ""}, 400, invalid)
	try("a long code", map[string]any{"code": strings.Repeat("c", 513)}, 400, invalid)
	try("a short verifier", map[string]any{"code_verifier": "v"}, 400, invalid)
	try("no request key", map[string]any{"public_key": ""}, 400, invalid)
	try("another platform", map[string]any{"platform": "vault-browser"}, 400, invalid)
	try("no name", map[string]any{"name": ""}, 400, invalid)
	try("an unknown field", map[string]any{"x": 1}, 400, invalid)
	grants := len(h.f.grants)
	try("another keyring key", map[string]any{"keyring_pk": pk}, 400, "Sign-in verification failed")
	try("another verifier", map[string]any{"code_verifier": strings.Repeat("w", 43)}, 400, "Sign-in verification failed")
	try("a made-up state", map[string]any{"state": "00.99999999999.00"}, 400, "Sign-in verification failed")
	fl := h.begin("upmgr")
	part := strings.Split(fl.state, ".")
	try("a longer expiry", map[string]any{"state": part[0] + ".99999999999." + part[2]}, 400, "Sign-in verification failed")
	h.now = h.now.Add(18 * time.Minute)
	try("an old state", map[string]any{"state": fl.state}, 404, "Invalid or expired sign-in state")
	if len(h.f.grants) != grants {
		t.Errorf("a refused exchange spent its code")
	}
	h.f.codeSpent = true
	try("a spent code", nil, 400, "code_expired")
	h.f.codeSpent = false

	claims := func(name string, say map[string]any, code int, want string) {
		t.Helper()
		h.say = say
		try(name, nil, code, want)
		h.say = nil
	}
	claims("another nonce", map[string]any{"nonce": "x"}, 401, "Sign-in failed")
	claims("no SID", map[string]any{"sid": ""}, 403, "can't sign in")
	claims("no org", map[string]any{"org_id": ""}, 403, "")
	claims("another org", map[string]any{"org_id": "org-b", "keyring_handoff": nil}, 403, "")
	claims("a handoff of another org", map[string]any{"keyring_handoff": map[string]any{"org_id": "org-b", "keyring_version": keyringRingUUID, "key_version": 1, "delivered": true}}, 403, "can't sign in")
	claims("staff", map[string]any{"sub": "staff-1", "preferred_username": "staff1", "org_id": testStaffOrg, "keyring_handoff": nil}, 403, "on the web")
	h.f.exportOnly = true
	claims("an export-only sign-in", map[string]any{"export_only": true}, 403, "can't sign in")
	h.f.exportOnly = false
	h.stop("suspended", false)
	try("a suspended org", nil, 403, "")
	claims("somebody new in a suspended org", map[string]any{"sub": "newcomer", "preferred_username": "newcomer"}, 403, "")
	if n := h.m.count(t, `SELECT COUNT(*) FROM users WHERE username='newcomer'`); n != 0 {
		t.Error("a suspended org got a new account")
	}
	h.stop("active", false)
	h.m.exec(t, `UPDATE users SET status='inactive' WHERE id='usr_upmgr'`)
	try("an inactive account", nil, 403, "")
}

func TestPhoneSignInEndedAtTheProvider(t *testing.T) {
	h := newPhoneSignIn(t)
	fl := h.begin("upmgr")
	h.f.token = func() { postLogout(h.srv, h.f.logoutToken(t, "upmgr", fl.sid)) }
	w := h.post(nativeExchange, h.body(fl, phoneKey(h)))
	h.f.token = nil
	if w.Code != 401 || !strings.Contains(w.Body.String(), "ended at the provider") || h.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE read_only=1`) != 0 {
		t.Fatalf("a sign-out during the exchange: %d %s", w.Code, w.Body)
	}

	// A later one ends the sign-in and never the link.
	fl = h.begin("upmgr")
	d := phoneKey(h)
	d.token = phoneSaid(t, h.post(nativeExchange, h.body(fl, d)), 200).Token
	h.ask(d, "GET", "/api/vault/account", 200)
	if w := postLogout(h.srv, h.f.logoutToken(t, "upmgr", fl.sid)); w.Code != 200 {
		t.Fatalf("logout: %d %s", w.Code, w.Body)
	}
	if e := h.ask(d, "GET", "/api/vault/account", 401); e.Error != "sign_in_again" {
		t.Errorf("after the sign-out: %+v", e)
	}
	h.ask(d, "POST", nativeBinding, 401)
	h.ask(d, "GET", "/api/drive/device", 200)
}

func TestPhoneRenews(t *testing.T) {
	h := newPhoneSignIn(t)
	first, in := h.link("upmgr")
	h.ask(first, "GET", "/api/vault/account", 200)
	h.now = h.now.Add(25 * time.Hour)

	// A wrong key costs neither the code nor the link.
	fl, grants, next := h.begin("upmgr"), len(h.f.grants), phoneKey(h)
	if e := phoneSaid(t, h.renew(fl, in.Device, phoneKey(h), next), 401); e.Error != "device_key" {
		t.Fatalf("a stranger's key: %+v", e)
	}
	if e := phoneSaid(t, h.renew(fl, "00000000-0000-0000-0000-000000000000", first, next), 401); e.Error != "device_key" {
		t.Fatalf("an unknown link: %+v", e)
	}
	unsigned := h.body(fl, next)
	unsigned["device_id"] = in.Device
	if e := phoneSaid(t, h.post(nativeExchange, unsigned), 401); e.Error != "device_key" {
		t.Fatalf("no signature: %+v", e)
	}
	slow := *first
	slow.now = func() time.Time { return h.now.Add(-time.Hour) }
	if e := phoneSaid(t, h.renew(fl, in.Device, &slow, next), 401); e.Error != "device_clock" {
		t.Fatalf("a wrong clock: %+v", e)
	}
	if len(h.f.grants) != grants {
		t.Fatal("a refused renewal spent its code")
	}

	out := phoneSaid(t, h.renew(fl, in.Device, first, next), 200)
	next.token = out.Token
	if out.Device != in.Device || out.Token == in.Token {
		t.Fatalf("renewed %+v from %+v", out, in)
	}
	// Until the phone uses the new pair, the old one is told to sign in and opens nothing.
	for _, path := range []string{"/api/drive/device", "/api/vault/account"} {
		if e := h.ask(first, "GET", path, 401); e.Error != "sign_in_again" {
			t.Errorf("the replaced pair on %s: %+v", path, e)
		}
	}
	h.ask(next, "POST", nativeBinding, 200)
	h.ask(next, "GET", "/api/vault/account", 200)

	// Another account can't take the link over.
	if e := phoneSaid(t, h.renew(h.begin("upzed"), in.Device, next, phoneKey(h)), 403); e.Code != "different_account" {
		t.Errorf("another account: %+v", e)
	}
	if n := h.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE read_only=1`); n != 1 {
		t.Errorf("%d links", n)
	}

	// A revoked phone is told, on the renewal as on the two routes, however old its sign-in, and stays revoked.
	h.now = h.now.Add(25 * time.Hour)
	if err := h.st.Drive().RevokeDevice(t.Context(), "usr_upmgr", in.Device, true, true); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/drive/device", "/api/vault/account"} {
		if e := h.ask(next, "GET", path, 401); e.Error != "device_revoked" || e.Wipe == nil || !*e.Wipe {
			t.Errorf("revoked, %s: %+v", path, e)
		}
	}
	if e := phoneSaid(t, h.renew(h.begin("upmgr"), in.Device, next, phoneKey(h)), 401); e.Error != "device_revoked" || e.Wipe == nil || !*e.Wipe {
		t.Errorf("renewing a revoked link: %+v", e)
	}
	if e := phoneSaid(t, h.renew(h.begin("upmgr"), in.Device, phoneKey(h), phoneKey(h)), 401); e.Error != "device_key" {
		t.Errorf("a stranger asking of a revoked link: %+v", e)
	}
}

// TestPhoneRenewsALinkThatRanOut: it gets a new link, and only that counts as one.
func TestPhoneRenewsALinkThatRanOut(t *testing.T) {
	h := newPhoneSignIn(t)
	d, in := h.link("upmgr")
	h.now = h.now.Add(31 * 24 * time.Hour)
	next := phoneKey(h)
	out := phoneSaid(t, h.renew(h.begin("upmgr"), in.Device, d, next), 200)
	next.token = out.Token
	if out.Device == in.Device {
		t.Fatal("the old link was renewed")
	}
	h.ask(next, "GET", "/api/vault/account", 200)
}

func TestPhoneLinkLimit(t *testing.T) {
	h := newPhoneSignIn(t)
	for range 20 - h.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='usr_upmgr'`) {
		h.link("upmgr")
		h.now = h.now.Add(4 * time.Second)
	}
	h.now = h.now.Add(time.Minute)
	if e := phoneSaid(t, h.post(nativeExchange, h.body(h.begin("upmgr"), phoneKey(h))), 409); e.Code != "too_many_devices" {
		t.Fatalf("the 21st phone: %+v", e)
	}
}

// TestReadOnlyLinkReachesNothingElse asks for every registered route with a phone's read-only link,
// while its sign-in lasts and after. Each answer other than a refusal, and other than what somebody
// not signed in gets, is listed here. A new route is refused until it is marked (readOnly).
func TestReadOnlyLinkReachesNothingElse(t *testing.T) {
	h := newPhoneSignIn(t)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var routes []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range anyRoute.FindAllStringSubmatch(string(src), -1) {
			if strings.Contains(m[1], " ") {
				routes = append(routes, m[1])
			} else {
				routes = append(routes, "GET "+m[1], "POST "+m[1])
			}
		}
	}
	if len(routes) < 170 {
		t.Fatalf("only %d routes found", len(routes))
	}
	fill := strings.NewReplacer("{id}", h.head.Vault, "{file}", h.file, "{item}", h.file, "{revision}", "1", "{user}", "usr_upmgr", "{log}", h.receipts[0].Log, "{$}", "")
	param := regexp.MustCompile(`\{[^}]+\}`)
	d, _ := h.link("upmgr")
	reached := func() (got []string) {
		for _, route := range routes {
			if route == "DELETE /api/devices/self" { // it would end the link
				continue
			}
			method, path, _ := strings.Cut(route, " ")
			path = param.ReplaceAllString(fill.Replace(path), "x")
			var body string
			if method != "GET" {
				body = `{}`
			}
			nobody := send(t, h.srv, method, path, body, nil, "").Code
			w := serve(h.srv, d.request(method, path, []byte(body), "KyDrive-Vault", h.head.Vault))
			if w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden && w.Code != nobody {
				got = append(got, fmt.Sprintf("%s %d", route, w.Code))
			}
		}
		slices.Sort(got)
		return got
	}
	want := []string{
		"GET /api/drive/device 200",
		"GET /api/drive/people-folders 200",
		"GET /api/drive/workspaces 200",
		"GET /api/vault-keys/{user} 200",
		"GET /api/vault-recovery 404",
		"GET /api/vault-recovery/{user}/records 404",
		"GET /api/vault-seen-heads 400",
		"GET /api/vault-seen-heads/token 200",
		"GET /api/vault-witness/{log} 200",
		"GET /api/vault/account 200",
		"GET /api/vaults/{id}/deletions 200",
		"GET /api/vaults/{id}/feed 200",
		"GET /api/vaults/{id}/feed/receipts 200",
		"GET /api/vaults/{id}/files/{file}/versions/{revision} 200",
		"GET /api/vaults/{id}/notices 200",
		"GET /api/vaults/{id}/purged 200",
		"GET /api/vaults/{id}/records 200",
		"GET /api/vaults/{id}/tree 200",
		"GET /api/vaults/{id}/workspace-members 404",
		"POST /api/sso/kysignon/native/binding 200",
		"POST /api/vault-witness/{log} 200",
		"PUT /api/vault-seen-heads 400",
		"PUT /api/vault-seen-heads/pins/{device} 400",
	}
	if got := reached(); !slices.Equal(got, want) {
		t.Errorf("a read-only link reaches\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	h.now = h.now.Add(25 * time.Hour)
	if got := reached(); !slices.Equal(got, []string{"GET /api/drive/device 200"}) {
		t.Errorf("after its sign-in it reaches\n%s", strings.Join(got, "\n"))
	}
}

// TestPhonePersonalVaultWrites verifies the hosted phone write trust boundary: a phone's read_only
// link can write ONLY to its caller's own bound personal encrypted workspace (My files), can never
// Purge, can never write to a shared or unbound vault (even as manager), and stops with
// sign_in_again once its 24h sign-in ends or device_revoked once revoked.
func TestPhonePersonalVaultWrites(t *testing.T) {
	h := newPhoneSignIn(t)
	mgrCookie := h.session("upmgr")
	// Ensure upmgr's personal workspace exists and read its ID.
	var wsResp []struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	w := do(t, h.srv, "GET", "/api/drive/workspaces", mgrCookie)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &wsResp) != nil {
		t.Fatalf("workspaces: %d %s", w.Code, w.Body)
	}
	var personalWS string
	for _, ws := range wsResp {
		if ws.Kind == "personal" {
			personalWS = ws.ID
		}
	}
	if personalWS == "" {
		t.Fatalf("no personal workspace for upmgr: %+v", wsResp)
	}

	// Create a personal vault with upmgr's enrolled identity and bind it to My files.
	drive.AdmitOlderProgramsForTest(h.m.st.Drive(), true)
	ml, ed := h.mgrKey.Seeds()
	id, err := vaultclient.RestoreIdentity(h.mgrAge.String(), ml, ed)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := vaultclient.NewSession("usr_upmgr", h.org, id)
	if err != nil {
		t.Fatal(err)
	}
	createRec, err := sess.CreateVault(vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	mine := createRec.Vault
	var receipt vault.Receipt
	if w := serve(h.srv, h.mgrA.request("POST", "/api/vaults/"+mine+"/records", vaultJSON(createRec))); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
		t.Fatalf("create personal vault: %d %s", w.Code, w.Body)
	}
	cp, err := h.witness.Advance(t.Context(), receipt.Log, []vault.Receipt{receipt})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.OpenHistory(vaultclient.HistoryInput{
		Kind:       vault.Workspace,
		Invite:     vaultclient.Invitation{Vault: mine, Owner: vaultclient.MemberPin{User: "usr_upmgr", Fingerprint: id.PublicKey().Fingerprint()}},
		Records:    []vault.Record{createRec},
		Keys:       map[string]vaultclient.MemberKey{"usr_upmgr": id.PublicKey()},
		Checkpoint: cp,
		WitnessKey: base64.StdEncoding.EncodeToString(h.cfg.Vault.Witness.Bytes()),
		FirstOpen:  true,
	}); err != nil {
		t.Fatal(err)
	}
	if w := serve(h.srv, h.mgrA.request("PUT", "/api/vaults/"+mine+"/workspace", vaultJSON(map[string]string{"workspace": personalWS}))); w.Code != 204 {
		t.Fatalf("bind personal vault: %d %s", w.Code, w.Body)
	}

	// Open an upload session on the non-personal vault (h.head.Vault) via mgrA to verify phone cannot touch it.
	sharedFile := uuid.NewString()
	sharedBody := h.seal([]byte("shared bytes"))
	var sharedUpload struct {
		ID string `json:"id"`
	}
	if w := serve(h.srv, h.mgrA.request("POST", "/api/vaults/"+h.head.Vault+"/files/"+sharedFile+"/uploads",
		vaultJSON(map[string]any{"number": 1, "size": len(sharedBody), "digest": vault.Digest(sharedBody)}))); w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &sharedUpload) != nil {
		t.Fatalf("shared upload start: %d %s", w.Code, w.Body)
	}
	drive.AdmitOlderProgramsForTest(h.m.st.Drive(), false)

	// Sign in a real hosted phone (read_only=1).
	phone, phoneInfo := h.link("upmgr")

	// 1. Personal vault turns, intent cancel, create/move/trash/restore, and resumable upload succeed.
	turnID := uuid.NewString()
	if w := serve(h.srv, phone.request("PUT", "/api/vaults/"+mine+"/turns/"+turnID, []byte(`{}`))); w.Code != 200 {
		t.Fatalf("personal turn PUT: %d %s", w.Code, w.Body)
	}
	if w := serve(h.srv, phone.request("DELETE", "/api/vaults/"+mine+"/turns/"+turnID, nil)); w.Code != 204 {
		t.Fatalf("personal turn DELETE: %d %s", w.Code, w.Body)
	}
	intentID, err := vaultclient.NewIntentID(h.now)
	if err != nil {
		t.Fatal(err)
	}
	if w := serve(h.srv, phone.request("POST", "/api/vaults/"+mine+"/intents/"+intentID+"/cancel", []byte(`{}`))); w.Code != 200 {
		t.Fatalf("personal intent cancel: %d %s", w.Code, w.Body)
	}

	tree := vaultclient.NewTree(mine)
	syncTree := func() {
		t.Helper()
		var page struct {
			Entries []vault.FeedEntry `json:"entries"`
		}
		w := serve(h.srv, phone.request("GET", "/api/vaults/"+mine+"/feed?after="+fmt.Sprintf("%d", tree.Cursor()), nil))
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatalf("feed: %d %s", w.Code, w.Body)
		}
		if err := sess.VerifyFeed(tree, page.Entries); err != nil {
			t.Fatal(err)
		}
	}
	syncTree()

	folderID := uuid.NewString()
	postOp := func(change vaultclient.TreeChange, want int) {
		t.Helper()
		syncTree()
		op, err := sess.SignTreeChange(tree, change)
		if err != nil {
			t.Fatal(err)
		}
		w := serve(h.srv, phone.request("POST", "/api/vaults/"+mine+"/items/"+change.Item, vaultJSON(map[string]any{"op": op, "checkpoint": cp})))
		if w.Code != want {
			t.Fatalf("op %s: %d %s, want %d", change.Action, w.Code, w.Body, want)
		}
	}
	postOp(vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: folderID, Name: "Photos"}, 204)
	postOp(vaultclient.TreeChange{Action: vaultclient.Move, Kind: vaultclient.FolderItem, Item: folderID, Name: "Camera"}, 204)
	postOp(vaultclient.TreeChange{Action: vaultclient.Trash, Kind: vaultclient.FolderItem, Item: folderID}, 204)
	// Purge is strictly refused (403) even on the caller's own personal workspace!
	postOp(vaultclient.TreeChange{Action: vaultclient.Purge, Kind: vaultclient.FolderItem, Item: folderID}, 403)
	// Restore succeeds.
	postOp(vaultclient.TreeChange{Action: vaultclient.Restore, Kind: vaultclient.FolderItem, Item: folderID}, 204)

	// Legacy /deletions and single-shot /versions remain refused (403) on personal vault.
	if w := serve(h.srv, phone.request("POST", "/api/vaults/"+mine+"/files/"+folderID+"/deletions", []byte(`{}`))); w.Code != 403 {
		t.Fatalf("personal legacy deletions: %d %s, want 403", w.Code, w.Body)
	}
	if w := serve(h.srv, phone.request("PUT", "/api/vaults/"+mine+"/files/"+uuid.NewString()+"/versions/1", []byte("x"))); w.Code != 403 {
		t.Fatalf("personal single-shot version: %d %s, want 403", w.Code, w.Body)
	}

	// Resumable upload on personal vault: start, status, append, complete, and cancel.
	fileID := uuid.NewString()
	sealed, err := sess.SealRevision(vaultclient.RevisionInput{File: fileID, Number: 1, Body: []byte("phone photo bytes")})
	if err != nil {
		t.Fatal(err)
	}
	var upResp struct {
		ID       string `json:"id"`
		Received int64  `json:"received"`
	}
	if w := serve(h.srv, phone.request("POST", "/api/vaults/"+mine+"/files/"+fileID+"/uploads",
		vaultJSON(map[string]any{"number": 1, "size": sealed.Manifest.Size, "digest": sealed.Manifest.Digest}))); w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &upResp) != nil {
		t.Fatalf("personal upload start: %d %s", w.Code, w.Body)
	}
	if w := serve(h.srv, phone.request("GET", "/api/vault-uploads/"+upResp.ID, nil)); w.Code != 200 {
		t.Fatalf("personal upload status: %d %s", w.Code, w.Body)
	}
	if w := serve(h.srv, phone.request("PUT", "/api/vault-uploads/"+upResp.ID, sealed.Body,
		"Content-Type", "application/octet-stream",
		"Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(sealed.Body)-1, len(sealed.Body)))); w.Code != 204 {
		t.Fatalf("personal upload append: %d %s", w.Code, w.Body)
	}
	syncTree()
	signedRev, err := sess.SignRevision(tree, sealed.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	hdr := func(v any) string { return base64.RawURLEncoding.EncodeToString(vaultJSON(v)) }
	if w := serve(h.srv, phone.request("POST", "/api/vault-uploads/"+upResp.ID+"/complete", nil,
		"KyDrive-Vault-Revision", hdr(signedRev), "KyDrive-Vault-Checkpoint", hdr(cp))); w.Code != 204 {
		t.Fatalf("personal upload complete: %d %s", w.Code, w.Body)
	}
	// Cancel a second personal upload session.
	var up2 struct {
		ID string `json:"id"`
	}
	if w := serve(h.srv, phone.request("POST", "/api/vaults/"+mine+"/files/"+uuid.NewString()+"/uploads",
		vaultJSON(map[string]any{"number": 1, "size": sealed.Manifest.Size, "digest": sealed.Manifest.Digest}))); w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &up2) != nil {
		t.Fatalf("personal upload2 start: %d %s", w.Code, w.Body)
	}
	if w := serve(h.srv, phone.request("DELETE", "/api/vault-uploads/"+up2.ID, nil)); w.Code != 204 {
		t.Fatalf("personal upload cancel: %d %s", w.Code, w.Body)
	}

	// 2. Non-personal vaults refuse all 9 write routes with 403: both the unbound shared vault
	// (h.head.Vault) AND a bound shared workspace where upmgr is a manager.
	sharedWS := uuid.NewString()
	if _, err := h.m.db.Exec(`INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES(?,?,?,?)`, sharedWS, "Team", 1<<30, h.org); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.db.Exec(`INSERT INTO groups(id,display_name,external_id,created_at,updated_at,org_id) VALUES(?,?,'',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, "grp_team", "Team", h.org); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.db.Exec(`INSERT INTO group_members(group_id,user_id) VALUES('grp_team','usr_upmgr')`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.m.db.Exec(`INSERT INTO drive_grants(workspace,group_id,role) VALUES(?,'grp_team','manager')`, sharedWS); err != nil {
		t.Fatal(err)
	}
	drive.AdmitOlderProgramsForTest(h.m.st.Drive(), true)
	sharedSess, err := vaultclient.NewSession("usr_upmgr", h.org, id)
	if err != nil {
		t.Fatal(err)
	}
	sharedCreate, err := sharedSess.CreateVault(vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	boundShared := sharedCreate.Vault
	if w := serve(h.srv, h.mgrA.request("POST", "/api/vaults/"+boundShared+"/records", vaultJSON(sharedCreate))); w.Code != 200 {
		t.Fatalf("create bound shared vault: %d %s", w.Code, w.Body)
	}
	if w := serve(h.srv, h.mgrA.request("PUT", "/api/vaults/"+boundShared+"/workspace", vaultJSON(map[string]string{"workspace": sharedWS}))); w.Code != 204 {
		t.Fatalf("bind shared vault: %d %s", w.Code, w.Body)
	}
	drive.AdmitOlderProgramsForTest(h.m.st.Drive(), false)

	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/vaults/" + h.head.Vault + "/turns/" + uuid.NewString(), `{}`},
		{"DELETE", "/api/vaults/" + h.head.Vault + "/turns/" + uuid.NewString(), ""},
		{"POST", "/api/vaults/" + h.head.Vault + "/intents/" + intentID + "/cancel", `{}`},
		{"POST", "/api/vaults/" + h.head.Vault + "/items/" + h.file, `{}`},
		{"POST", "/api/vaults/" + h.head.Vault + "/files/" + uuid.NewString() + "/uploads", `{}`},
		{"PUT", "/api/vaults/" + boundShared + "/turns/" + uuid.NewString(), `{}`},
		{"POST", "/api/vaults/" + boundShared + "/items/" + uuid.NewString(), `{}`},
		{"POST", "/api/vaults/" + boundShared + "/files/" + uuid.NewString() + "/uploads", `{}`},
		{"GET", "/api/vault-uploads/" + sharedUpload.ID, ""},
		{"PUT", "/api/vault-uploads/" + sharedUpload.ID, "x"},
		{"POST", "/api/vault-uploads/" + sharedUpload.ID + "/complete", ""},
		{"DELETE", "/api/vault-uploads/" + sharedUpload.ID, ""},
	} {
		var body []byte
		if tc.body != "" {
			body = []byte(tc.body)
		}
		if w := serve(h.srv, phone.request(tc.method, tc.path, body)); w.Code != 403 {
			t.Errorf("non-personal %s %s: %d %s, want 403", tc.method, tc.path, w.Code, w.Body)
		}
	}

	// 3. After 24h sign-in expiry, personal write routes return 401 sign_in_again.
	h.now = h.now.Add(25 * time.Hour)
	for _, tc := range []struct{ method, path string }{
		{"PUT", "/api/vaults/" + mine + "/turns/" + uuid.NewString()},
		{"POST", "/api/vaults/" + mine + "/items/" + folderID},
		{"POST", "/api/vaults/" + mine + "/files/" + uuid.NewString() + "/uploads"},
	} {
		if ans := h.ask(phone, tc.method, tc.path, 401); ans.Error != "sign_in_again" {
			t.Errorf("expired %s %s: %+v, want sign_in_again", tc.method, tc.path, ans)
		}
	}

	// 4. After revocation, personal write routes return 401 device_revoked.
	if w := send(t, h.srv, "DELETE", "/api/devices/"+phoneInfo.Device+"?wipe=false", "", h.session("upmgr"), ""); w.Code != 200 {
		t.Fatalf("revoke phone: %d %s", w.Code, w.Body)
	}
	if ans := h.ask(phone, "PUT", "/api/vaults/"+mine+"/turns/"+uuid.NewString(), 401); ans.Error != "device_revoked" {
		t.Errorf("revoked personal turn: %+v, want device_revoked", ans)
	}
}
