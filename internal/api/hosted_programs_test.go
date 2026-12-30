package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// programRefusal is the one answer for a program linked before hosted refused programs. It must stay a
// 401: a linked computer reads a 403 on a workspace's changes as lost access to it. It must never name device_revoked or a wipe.
const programRefusal = `{"error":"program_not_supported"}`

func notLinkable(t *testing.T, what string, got *httptest.ResponseRecorder) {
	t.Helper()
	var body struct{ Error, Code string }
	if got.Code != http.StatusForbidden || json.Unmarshal(got.Body.Bytes(), &body) != nil || body.Code != "program_not_supported" || body.Error == "" {
		t.Fatalf("%s: %d %s, want 403 program_not_supported", what, got.Code, got.Body)
	}
}

// qrCode makes the code of a QR code, as the page shows it.
func qrCode(t *testing.T, srv *api.Server, cookie *http.Cookie) string {
	t.Helper()
	w := send(t, srv, "POST", "/api/devices/phone-code", `{}`, cookie, "")
	var qr struct{ Link string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &qr) != nil {
		t.Fatalf("phone code: %d %s", w.Code, w.Body)
	}
	u, err := url.Parse(qr.Link)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("code")
}

// A hosted server links no program: not at the approval, whatever the program calls itself, not by a QR
// code, and not with a code from before the rule, which is burnt.
func TestHostedLinksNoProgram(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	cookie := m.session["a1"]
	for _, platform := range []string{"linux", "windows", "macos"} {
		stepUpSession(t, m.st, cookie, "approve")
		body := strings.Replace(approveBody("http://127.0.0.1:53682/cb"), `"linux"`, `"`+platform+`"`, 1)
		notLinkable(t, "approving "+platform, send(t, m.srv, "POST", "/api/devices/approve", body, cookie, ""))
	}
	stepUpSession(t, m.st, cookie, "")
	notLinkable(t, "a QR code", send(t, m.srv, "POST", "/api/devices/phone-code", `{}`, cookie, ""))
	if n := m.count(t, `SELECT COUNT(*) FROM drive_device_codes`); n != 0 {
		t.Fatalf("%d codes were made", n)
	}

	older := func(on bool) { drive.AdmitOlderProgramsForTest(m.st.Drive(), on) }
	older(true)
	stepUpSession(t, m.st, cookie, "approve")
	computer := approveStepped(t, m.srv, cookie)
	stepUpSession(t, m.st, cookie, "")
	forms := map[string]url.Values{
		"a computer": {"code": {computer}, "verifier": {linkVerifier}},
		"a phone":    {"grant": {"qr"}, "code": {qrCode(t, m.srv, cookie)}, "name": {"Pixel"}, "platform": {"android"}},
	}
	for what, form := range forms {
		older(false)
		notLinkable(t, "redeeming for "+what, redeemDevice(m.srv, form))
		older(true)
		if w := redeemDevice(m.srv, form); w.Code != http.StatusBadRequest {
			t.Errorf("the refused code for %s was not burnt: %d %s", what, w.Code, w.Body)
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 0 {
		t.Fatalf("%d devices were linked", n)
	}
}

// A program linked before gets the same 401 on every route, in the middle of a sync and while its
// organization is paused too. Its person still sees and revokes it, and it hears an ordered erase.
func TestHostedRefusesProgramsLinkedBefore(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	cookie, ids := m.session["a1"], m.ids["org-a"]
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true)
	stepUpSession(t, m.st, cookie, "approve")
	computer := redeemToken(t, m.srv, approveStepped(t, m.srv, cookie))
	stepUpSession(t, m.st, cookie, "")
	phone := linkSigned(t, m.srv, cookie, api.DeviceOriginForTest(m.srv))
	deviceSigners.Store(phone.token, phone)

	ws := "/api/drive/workspaces/" + ids["workspace"]
	list, changes := plaintextRoute{method: "GET", path: "/api/drive/workspaces"}, plaintextRoute{method: "GET", path: ws + "/changes?since=0"}
	routes := append([]plaintextRoute{
		list, changes,
		{method: "GET", path: ws + "/snapshot"},
		{method: "GET", path: ws + "/files"},
		{method: "GET", path: "/api/drive/device"},
		{method: "PUT", path: "/api/drive/files/" + ids["file"] + "/trash", body: `{"revision":1,"trashed":true}`},
		{method: "DELETE", path: "/api/devices/self"},
	}, plaintextRoutes(plaintextIDs{ws: ids["workspace"], folder: ids["folder"], file: ids["file"], revision: "1", sid: "x", guest: "x", drop: "x"})...)
	answers := func(when, token string, routes []plaintextRoute, want string) {
		t.Helper()
		for _, rt := range routes {
			w, _ := callPlaintext(m.srv, rt, nil, token)
			if w.Code != http.StatusUnauthorized || strings.TrimSpace(w.Body.String()) != want {
				t.Errorf("%s, %s %s: %d %s, want 401 %s", when, rt.method, rt.path, w.Code, w.Body, want)
			}
		}
	}
	for _, rt := range []plaintextRoute{list, changes} {
		if w, _ := callPlaintext(m.srv, rt, nil, computer); w.Code != http.StatusOK {
			t.Fatalf("before the rule, %s: %d %s", rt.path, w.Code, w.Body)
		}
	}

	drive.AdmitOlderProgramsForTest(m.st.Drive(), false)
	for _, token := range []string{computer, phone.token} {
		answers("linked before", token, routes, programRefusal)
	}
	m.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	answers("suspended", computer, routes, programRefusal)
	m.exec(t, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`)
	m.exec(t, `UPDATE users SET status='paused' WHERE id='a1'`)
	answers("the person paused", computer, routes, programRefusal)
	m.exec(t, `UPDATE users SET status='active' WHERE id='a1'`)

	// What the program says of itself changes nothing, and a wrong signature is told nothing.
	for _, h := range [][2]string{{"User-Agent", "Mozilla/5.0"}, {"Origin", m.cfg.Server.AppURL}, {"X-Platform", drive.VaultBrowserPlatform}} {
		if w := serve(m.srv, phone.request("GET", list.path, nil, h[0], h[1])); w.Code != http.StatusUnauthorized || strings.TrimSpace(w.Body.String()) != programRefusal {
			t.Errorf("with %s: %d %s", h[0], w.Code, w.Body)
		}
	}
	for _, rt := range []plaintextRoute{list, {method: "GET", path: "/api/drive/files/" + ids["file"] + "/download"}} {
		r := httptest.NewRequest(rt.method, rt.path, nil)
		r.Header.Set("Authorization", "Bearer "+computer)
		if w := serve(m.srv, r); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "program_not_supported") {
			t.Errorf("unsigned, %s: %d %s", rt.path, w.Code, w.Body)
		}
	}

	var devices []struct{ ID string }
	if w := send(t, m.srv, "GET", "/api/devices", "", cookie, ""); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &devices) != nil || len(devices) != 2 {
		t.Fatalf("the person's list: %d %s", w.Code, w.Body)
	}
	var id string
	if err := m.db.QueryRow(`SELECT id FROM drive_devices WHERE hash=?`, crypto.SHA256Hex([]byte(computer))).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if w := send(t, m.srv, "DELETE", "/api/devices/"+id+"?wipe=true", "", cookie, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"wipe_pending":true`) {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	answers("revoked, the erase not confirmed", computer, routes, `{"error":"device_wipe_pending"}`)
	stepUpSession(t, m.st, cookie, "wipe:"+id)
	if w := send(t, m.srv, "POST", "/api/devices/"+id+"/wipe", "", cookie, ""); w.Code != http.StatusOK {
		t.Fatalf("confirm the erase: %d %s", w.Code, w.Body)
	}
	answers("the erase ordered", computer, routes, `{"error":"device_revoked","wipe":true}`)
	answers("the other program", phone.token, routes, programRefusal)
}

// A made-up device token costs a plaintext route no more lookups than its address's budget. Somebody
// without one is still told that hosted keeps only encrypted files.
func TestHostedPlaintextLimitsDeviceLookups(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetVaultBudgetForTest(m.srv, api.VaultBudget{IP: 2, Device: 10, Org: 10})
	path := "/api/drive/files/" + m.ids["org-a"]["file"] + "/download"
	for i, want := range []int{http.StatusUnauthorized, http.StatusUnauthorized, http.StatusTooManyRequests} {
		w := send(t, m.srv, "GET", path, "", nil, drive.DevicePrefix+"made-up")
		if w.Code != want || (w.Header().Get("Retry-After") != "") != (want == http.StatusTooManyRequests) {
			t.Errorf("request %d: %d %s, want %d", i+1, w.Code, w.Body, want)
		}
	}
	if w := send(t, m.srv, "GET", path, "", nil, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "e2e_only") {
		t.Errorf("without a device token: %d %s", w.Code, w.Body)
	}
}

// noProgramRoutes are the routes no linked program is asked for on: they need a browser session or another
// secret, are public, or don't exist on hosted. A program gets what somebody not signed in gets.
var noProgramRoutes = strings.Split(strings.TrimSpace(`
/
GET /.well-known/assetlinks.json
/api/
/api/auth/change-password
/api/auth/login
/api/auth/logout
/api/auth/me
/api/auth/pow-challenge
PUT /api/auth/preferences
POST /api/auth/sso/keyring-binding
/api/auth/step-up
PUT /api/backup/bulk-retention
POST /api/backup/deposit
POST /api/backup/drill
POST /api/backup/export-capsule
POST /api/backup/pair-remote
DELETE /api/backup/pairing
POST /api/backup/pin-key
PUT /api/backup/schedule
GET /api/backup/status
GET /api/devices
POST /api/devices/approve
GET /api/devices/pending-wipes
POST /api/devices/phone-code
GET /api/devices/tls-pin
POST /api/devices/token
DELETE /api/devices/{id}
POST /api/devices/{id}/wipe
GET /api/drive/
POST /api/drive/
PUT /api/drive/
GET /api/drive/audit
GET /api/drive/deleted-workspaces
PUT /api/drive/device-policy
GET /api/drive/directory
GET /api/drive/erasure-status
PUT /api/drive/guest-links-policy
GET /api/drive/status
GET /api/drive/trash-retention
PUT /api/drive/trash-retention
POST /api/drive/workspaces
DELETE /api/drive/workspaces/{id}
PUT /api/drive/workspaces/{id}/name
PUT /api/drive/workspaces/{id}/quota
POST /api/drive/workspaces/{id}/restore
PUT /api/drive/workspaces/{id}/retention
GET /api/export
GET /api/export/workspaces
GET /api/public-links
POST /api/public-links
GET /api/public-links/status
POST /api/public-links/warnings/{id}/acknowledge
DELETE /api/public-links/{id}
POST /api/public-links/{id}/complete
GET /api/public-links/{id}/upload
PUT /api/public-links/{id}/upload
GET /api/public/{id}
GET /api/public/{id}/content
/api/settings
GET /api/settings/kypost
GET /api/settings/rate-limit-networks
PUT /api/settings/rate-limit-networks
/api/settings/theme
POST /api/sso/kysignon/backchannel-logout
/api/sso/kysignon/callback
/api/sso/kysignon/login
POST /api/sso/kysignon/native/binding
POST /api/sso/kysignon/native/exchange
POST /api/sso/kysignon/native/start
POST /api/sso/kysignon/start
/api/sso/kysignon/sync
POST /api/sso/route
GET /api/staff/public-links
GET /api/staff/public-links/{id}
POST /api/staff/public-links/takedown
GET /api/staff/public-strikes
POST /api/staff/public-strikes
POST /api/staff/public-strikes/{id}/restore
GET /api/staff/vault-releases
POST /api/staff/vault-releases
POST /api/staff/vault-releases/{id}/revoke
GET /api/suite/apps
POST /api/suite/kypost/status
POST /api/vault-browser/token
PUT /api/vault-keyring-envelope
POST /api/vault-relay/check
GET /api/vault-relay/checkpoint
PUT /api/vault-relay/checkpoint
POST /api/vault-relay/gateway
GET /api/vault-seen-witness/{log}
POST /api/vault-seen-witness/{log}
GET /api/vault/config
GET /auth/android/callback
GET /healthz
GET /livez
GET /readyz
/scim/
GET /whiteboard.html
`), "\n")

// TestHostedRefusesProgramsEverywhere asks for every registered route with a program linked before to
// a workspace with encrypted files. It gets its refusal from each but noProgramRoutes, so a route that
// stops looking at the link fails here, and a new one is refused or named above.
func TestHostedRefusesProgramsEverywhere(t *testing.T) {
	v := newExportVault(t)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fill := strings.NewReplacer("{id}", v.head.Vault, "{file}", v.file, "{item}", v.file, "{revision}", "1", "{user}", "usr_upmgr", "{log}", v.receipts[0].Log, "{$}", "")
	param := regexp.MustCompile(`\{[^}]+\}`)
	named := map[string]bool{}
	for _, route := range noProgramRoutes {
		named[route] = false
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range anyRoute.FindAllStringSubmatch(string(src), -1) {
			method, path, ok := strings.Cut(m[1], " ")
			if !ok {
				method, path = "GET", m[1]
			}
			path = param.ReplaceAllString(fill.Replace(path), "x")
			body := ""
			if method != "GET" {
				body = `{}`
			}
			w := serve(v.srv, v.mgrA.request(method, path, []byte(body), "KyDrive-Vault", v.head.Vault))
			if _, ok := named[m[1]]; !ok {
				if w.Code != http.StatusUnauthorized || strings.TrimSpace(w.Body.String()) != programRefusal {
					t.Errorf("%s: %d %.200s, want the refusal", m[1], w.Code, w.Body)
				}
				continue
			}
			named[m[1]] = true
			if nobody := send(t, v.srv, method, path, body, nil, ""); w.Code != nobody.Code || w.Code != http.StatusFound && w.Body.String() != nobody.Body.String() {
				t.Errorf("%s: %d %.200s, want the answer without a sign-in", m[1], w.Code, w.Body)
			}
		}
	}
	for route, seen := range named {
		if !seen {
			t.Errorf("%s is no route", route)
		}
	}
}

// A phone that signed in to read is no such program: the routes hosted doesn't serve say so to it.
func TestHostedAdmitsPhonesThatOnlyRead(t *testing.T) {
	h := newPhoneSignIn(t)
	d, _ := h.link("upmgr")
	h.ask(d, "GET", "/api/drive/workspaces", http.StatusOK)
	h.ask(d, "GET", "/api/vault/account", http.StatusOK)
	if e := h.ask(d, "GET", "/api/drive/files/x/download", http.StatusForbidden); e.Code != "e2e_only" {
		t.Errorf("a download: %+v", e)
	}
	h.ask(d, "DELETE", "/api/devices/self", http.StatusNoContent)
	if e := h.ask(d, "GET", "/api/drive/files/x/download", http.StatusUnauthorized); e.Error != "device_revoked" || e.Wipe == nil || *e.Wipe {
		t.Errorf("a download after signing out: %+v", e)
	}
}

// Self-hosted servers link computers and phones as before.
func TestSelfHostedLinksPrograms(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	cookie := loginAs(t, srv, st, "programs", "user")
	phone := linkSigned(t, srv, cookie, api.DeviceOriginForTest(srv))
	if w := serve(srv, phone.request("GET", "/api/drive/workspaces", nil)); w.Code != http.StatusOK {
		t.Errorf("a phone: %d %s", w.Code, w.Body)
	}
	if w := send(t, srv, "GET", "/api/drive/workspaces", "", nil, linkDevice(t, srv, cookie)); w.Code != http.StatusOK {
		t.Errorf("a computer: %d %s", w.Code, w.Body)
	}
}
