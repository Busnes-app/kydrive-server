package api_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

const exportRefusal = "Only personal data export is available"

// exportVault is an uploadVault in an org of a multi-tenant server whose people sign in through a
// fake KyIdentity: usr_upmgr as "upmgr" and usr_upzed as "upzed".
type exportVault struct {
	*uploadVault
	m    *multiAPI
	f    *fakeKySignOn
	seen []string // the requests the seen-heads routes took
	file string
	body []byte
}

func newExportVault(t *testing.T) *exportVault {
	t.Helper()
	m, f := multiSSO(t)
	org := uuid.NewString()
	recordOrgs(t, m.st.Drive(), m.db, org)
	for _, name := range []string{"upmgr", "upzed"} {
		if _, err := m.db.Exec(`INSERT INTO users(id,username,email,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES(?,?,?,'user','active','kysignon',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, "usr_"+name, name, name+"@local.test", name, org); err != nil {
			t.Fatal(err)
		}
	}
	v := &exportVault{uploadVault: &uploadVault{t: t, kind: vault.Workspace, st: m.st, cfg: m.cfg, org: org}, m: m, f: f}
	v.configure()
	witness := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	t.Cleanup(witness.Close)
	m.cfg.Vault.WitnessURL, m.cfg.SSO.Enabled = witness.URL, true
	f.org = org
	f.seen = func(w http.ResponseWriter, r *http.Request) {
		v.seen = append(v.seen, r.Method+" "+r.Header.Get("Authorization"))
		if r.Method != http.MethodGet && r.Header.Get("Authorization") == "Bearer export-token" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized) // KyIdentity's docs/SEEN-HEADS.md
			return
		}
		_, _ = io.WriteString(w, `{"entries":[]}`)
	}
	m.srv = api.NewServer(m.cfg, m.st)
	v.srv = m.srv
	mgr, ed := v.session("upmgr"), v.session("upzed")
	stepUpSession(t, m.st, mgr, "")
	stepUpSession(t, m.st, ed, "")
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links stand in for the page that fills it
	v.found(mgr, ed)
	v.file, v.body = uuid.NewString(), v.seal([]byte("the plan"))
	v.place(v.file)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, v.file, 1, v.body)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), false)
	return v
}

func (v *exportVault) session(name string) *http.Cookie {
	v.t.Helper()
	c := sessionCookie(ssoLogin(v.t, v.srv, v.f, name, "sid-"+uuid.NewString()))
	if c == nil {
		v.t.Fatal("ordinary sign-in failed")
	}
	return c
}

// stop gives the org a status, with KyIdentity's permission to export or without.
func (v *exportVault) stop(status string, export bool) {
	v.t.Helper()
	if _, err := v.m.db.Exec(`UPDATE drive_orgs SET status=?,enabled=1,export_allowed=revision*? WHERE id=?`, status, map[bool]int{true: 1}[export], v.org); err != nil {
		v.t.Fatal(err)
	}
}

// exporter is name's export-only session, with the access token KyIdentity gives it.
func (v *exportVault) exporter(name string, ttl int) *http.Cookie {
	v.t.Helper()
	v.f.exportOnly, v.f.tokens = true, []map[string]any{{"access_token": "export-token", "expires_in": ttl}}
	w := ssoLogin(v.t, v.srv, v.f, name, "sid-"+uuid.NewString())
	v.f.exportOnly = false
	c := sessionCookie(w)
	if c == nil || w.Header().Get("Location") != "/" {
		v.t.Fatalf("export-only sign-in: %d %s", w.Code, w.Body)
	}
	return c
}

func (v *exportVault) browser(c *http.Cookie) *signer {
	v.t.Helper()
	return linkBrowserStepped(v.t, v.srv, c, api.DeviceOriginForTest(v.srv))
}

func (v *exportVault) version() string {
	return "/api/vaults/" + v.head.Vault + "/files/" + v.file + "/versions/1"
}

// TestExportOnlyBrowserReadsEncryptedFiles: a person whose org stopped, but may still export,
// links the browser they signed in from and reads what the download needs of their encrypted
// folders. It is the only such device, it reads and never writes, and it ends with its sign-in.
func TestExportOnlyBrowserReadsEncryptedFiles(t *testing.T) {
	v := newExportVault(t)
	drive.AdmitOlderProgramsForTest(v.st.Drive(), true)
	d := v.st.Drive()
	personal, err := d.EnsurePersonalWorkspace(t.Context(), "usr_upmgr")
	if err != nil {
		t.Fatal(err)
	}
	ordinary := v.session("upmgr")
	stepUpSession(t, v.st, ordinary, "approve")
	old := v.browser(ordinary)
	v.call(old, "GET", v.version(), nil, 200, "Origin", old.origin)

	// shared counts the entries that are folders people share: their ID is the vault's.
	shared := func(cookie *http.Cookie) (n int) {
		t.Helper()
		w := do(t, v.srv, "GET", "/api/export/workspaces", cookie)
		var list []drive.Workspace
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil {
			t.Fatalf("workspaces: %d %s", w.Code, w.Body)
		}
		for _, x := range list {
			if x.ID == x.Vault && x.Name == "" && x.Role == "manager" && x.Kind == "shared" {
				n++
			}
		}
		return n
	}
	for _, state := range []struct {
		status string
		export bool
	}{{"deletion_scheduled", false}, {"suspended", true}} {
		t.Run(state.status, func(t *testing.T) {
			v.stop(state.status, state.export)
			cookie := v.exporter("upmgr", 900)

			w := do(t, v.srv, "GET", "/api/auth/me", cookie)
			var me struct {
				ExportOnly bool            `json:"export_only"`
				Scope      json.RawMessage `json:"keyring_scope"`
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &me) != nil || !me.ExportOnly || !strings.Contains(string(me.Scope), v.org) {
				t.Fatalf("me: %d %s", w.Code, w.Body)
			}
			w = do(t, v.srv, "GET", "/api/export/workspaces", cookie)
			var list []drive.Workspace
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || !slices.ContainsFunc(list, func(x drive.Workspace) bool { return x.ID == personal }) {
				t.Fatalf("workspaces: %d %s", w.Code, w.Body)
			}
			if slices.ContainsFunc(list, func(x drive.Workspace) bool {
				return x.ID == v.m.ids["org-a"]["workspace"] || x.ID == v.m.ids["org-b"]["workspace"]
			}) {
				t.Fatalf("another person's workspaces are listed: %s", w.Body)
			}
			if got := shared(cookie); got != 0 {
				t.Fatalf("%d shared folders, want none", got)
			}
			// The folder the person is in is listed, one that was deleted or that they left is not.
			for _, q := range []string{
				`INSERT INTO drive_people_folders(org_id,vault_id,name,created) SELECT org_id,id,'sealed',1 FROM drive_vaults WHERE id='` + v.head.Vault + `'`,
				`INSERT INTO drive_people_members(org_id,vault_id,user_id,role) SELECT org_id,id,'usr_upmgr','manager' FROM drive_vaults WHERE id='` + v.head.Vault + `'`,
				`UPDATE drive_people_folders SET deleted_at=1`,
				`UPDATE drive_people_folders SET deleted_at=0`,
				`UPDATE drive_people_members SET left_at=1`,
			} {
				if _, err := v.m.db.Exec(q); err != nil {
					t.Fatal(err)
				}
				want := 0
				if strings.HasPrefix(q, "INSERT INTO drive_people_members") || strings.HasSuffix(q, "deleted_at=0") {
					want = 1
				}
				if got := shared(cookie); got != want {
					t.Fatalf("%d shared folders after %s, want %d", got, q, want)
				}
			}
			for _, table := range []string{"drive_people_members", "drive_people_folders"} {
				if _, err := v.m.db.Exec(`DELETE FROM ` + table); err != nil {
					t.Fatal(err)
				}
			}
			if w := do(t, v.srv, "GET", "/api/vault/config", cookie); w.Code != 200 {
				t.Fatalf("vault config: %d", w.Code)
			}

			b := v.browser(cookie)
			got := v.call(b, "GET", v.version(), nil, 200, "Origin", b.origin)
			if got.Body.String() != string(v.body) {
				t.Fatal("another ciphertext came back")
			}
			if n := v.count(`SELECT COUNT(*) FROM audit_records WHERE action='device.approve_export' AND user_id='usr_upmgr'`); n == 0 {
				t.Fatal("the link is not in the activity log")
			}
			// The devices of ordinary sign-ins stay stopped.
			for _, stopped := range []*signer{old, v.mgrA} {
				if w := serve(v.srv, stopped.request("GET", v.version(), nil, "Origin", stopped.origin)); w.Code < 400 {
					t.Fatalf("a device of an ordinary sign-in read a stopped org's file: %d", w.Code)
				}
			}

			t.Run("record", func(t *testing.T) {
				v.seen = nil
				headers := []string{"Origin", b.origin, "KyIdentity-Device-Key", "key", "KyIdentity-Date", "1", "KyIdentity-Nonce", "n", "KyIdentity-Signature", "s"}
				w := v.call(b, "GET", "/api/vault-seen-heads/token", nil, 200, headers...)
				if !strings.Contains(w.Body.String(), tokenHash("export-token")) {
					t.Fatalf("token: %s", w.Body)
				}
				v.call(b, "GET", "/api/vault-seen-heads?log=0&after=0", nil, 200, headers...)
				for _, path := range []string{"/api/vault-seen-heads", "/api/vault-seen-heads/pins/" + strings.Repeat("a", 32)} {
					if w := v.call(b, "PUT", path, []byte(`{}`), 403, headers...); !strings.Contains(w.Body.String(), exportRefusal) {
						t.Fatalf("PUT %s: %s", path, w.Body)
					}
				}
				if !slices.Equal(v.seen, []string{"GET Bearer export-token"}) {
					t.Fatalf("KyIdentity got %v", v.seen)
				}
				// The token cannot be refreshed: past its time the person signs in again.
				late := v.browser(v.exporter("upmgr", 1))
				time.Sleep(1100 * time.Millisecond)
				if w := v.call(late, "GET", "/api/vault-seen-heads?log=0&after=0", nil, 403, headers...); !strings.Contains(w.Body.String(), "sign_in_again") {
					t.Fatalf("expired token: %s", w.Body)
				}
			})

			// The link ends with the sign-in, and when the sign-in expires.
			if w := send(t, v.srv, "POST", "/api/auth/logout", `{}`, cookie, ""); w.Code != 200 {
				t.Fatal(w.Code)
			}
			v.call(b, "GET", v.version(), nil, 401, "Origin", b.origin)
			b = v.browser(v.exporter("upmgr", 900))
			b.now = func() time.Time { return time.Now().Add(time.Hour) }
			api.SetClockForTest(v.srv, b.now)
			defer api.SetClockForTest(v.srv, time.Now)
			v.call(b, "GET", v.version(), nil, 401, "Origin", b.origin)
		})
	}

	// Each state in which nobody may export ends the reads of a browser already linked.
	v.stop("suspended", true)
	cookie := v.exporter("upmgr", 900)
	b := v.browser(cookie)
	v.call(b, "GET", v.version(), nil, 200, "Origin", b.origin)
	for _, state := range []string{"suspended", "active", "deleted"} {
		v.stop(state, false)
		if w := serve(v.srv, b.request("GET", v.version(), nil, "Origin", b.origin)); w.Code < 400 {
			t.Fatalf("an export-only browser read in an org that is %s: %d", state, w.Code)
		}
		if w := do(t, v.srv, "GET", "/api/export/workspaces", cookie); w.Code < 400 {
			t.Fatalf("an export-only session listed workspaces in an org that is %s", state)
		}
		v.stop("suspended", true)
		if state == "suspended" {
			v.call(b, "GET", v.version(), nil, 200, "Origin", b.origin)
		} else {
			cookie = v.exporter("upmgr", 900)
			b = v.browser(cookie)
		}
	}

	// It never becomes an ordinary device, not even once its session's row is gone.
	v.stop("active", false)
	if _, err := v.m.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, crypto.SHA256Hex([]byte(cookie.Value))); err != nil {
		t.Fatal(err)
	}
	v.call(b, "GET", v.version(), nil, 401, "Origin", b.origin)
	v.stop("suspended", true)
	v.call(b, "GET", v.version(), nil, 401, "Origin", b.origin)

	// It opens only what the person is a member of.
	v.stop("active", false)
	v.remove()
	v.stop("suspended", true)
	left := v.browser(v.exporter("upzed", 900))
	v.call(left, "GET", v.version(), nil, 404, "Origin", left.origin)
}

// TestStoppedOrgLogoutEndsExportSignIns: a logout because the org is stopped ends the export-only sign-ins
// it names and what their browsers read, also while the org list here still allows the export, and one that
// is just being made. Ordinary sign-ins only pause.
func TestStoppedOrgLogoutEndsExportSignIns(t *testing.T) {
	v := newExportVault(t)
	me := func(c *http.Cookie) *httptest.ResponseRecorder {
		return do(t, v.srv, "GET", "/api/export/workspaces", c)
	}
	read := func(b *signer) int {
		return serve(v.srv, b.request("GET", v.version(), nil, "Origin", b.origin)).Code
	}
	ordinary := sessionCookie(ssoLogin(t, v.srv, v.f, "upmgr", "sid-ordinary"))
	at := func(sid string, iat time.Time) *http.Cookie {
		v.f.exportOnly = true
		defer func() { v.f.exportOnly = false }()
		return sessionCookie(ssoLoginAt(t, v.srv, v.f, "upmgr", sid, iat))
	}
	v.stop("suspended", true)
	for i, sid := range []string{"sid-0", ""} {
		t.Run("sid "+sid, func(t *testing.T) {
			old, own := time.Now().Add(-30*time.Second), "sid-"+strconv.Itoa(i)
			mine, other := at(own, old), at("sid-other", old)
			b := v.browser(mine)
			if got := me(mine).Code; got != 200 || me(other).Code != 200 || read(b) != 200 {
				t.Fatalf("before: %d", got)
			}
			paused, release := make(chan struct{}), make(chan struct{})
			api.SetAfterSSOLogoutFenceForTest(v.srv, sync.OnceFunc(func() { close(paused); <-release }))
			defer api.SetAfterSSOLogoutFenceForTest(v.srv, nil)
			done := make(chan int)
			go func() {
				done <- postLogout(v.srv, v.f.reasonToken(t, "upmgr", sid, "j"+strconv.Itoa(i), "org_not_active")).Code
			}()
			<-paused // the fence alone ends it already
			if me(mine).Code != 401 || read(b) != 401 {
				t.Fatal("still open behind the fence")
			}
			close(release)
			if code := <-done; code != 200 {
				t.Fatal(code)
			}
			if me(mine).Code != 401 || read(b) != 401 {
				t.Fatal("the export-only sign-in outlived the logout")
			}
			if n := v.count(`SELECT COUNT(*) FROM drive_devices WHERE export_only=1 AND wipe<>0`); n != 0 {
				t.Fatal("its browser was told to erase")
			}
			want := map[string]int{"sid-0": 200, "": 401}[sid]
			if got := me(other).Code; got != want {
				t.Fatalf("another export-only sign-in: %d, want %d", got, want)
			}
			// A sign-in whose callback comes late is refused; a new one is not.
			if at(own, old) != nil {
				t.Fatal("a sign-in from before the logout was let in after it")
			}
			if c := at("sid-new", time.Now().Add(2*time.Second)); c == nil || me(c).Code != 200 {
				t.Fatal("a new export-only sign-in was refused")
			}
			if n := v.count(`SELECT COUNT(*) FROM sessions WHERE sso_sid='sid-ordinary'`); n != 1 {
				t.Fatal("the ordinary sign-in ended")
			}
			orgNotActive(t, "ordinary sign-in", do(t, v.srv, "GET", "/api/drive/workspaces", ordinary))
		})
	}
	v.stop("active", false)
	if w := do(t, v.srv, "GET", "/api/drive/workspaces", ordinary); w.Code != 200 {
		t.Fatalf("the ordinary sign-in after the stop: %d %s", w.Code, w.Body)
	}
}

// TestLeftoverExportSessionGoesWithItsFence: one a server left behind when it died between making it and
// looking for a logout stays refused, and goes with the fence.
func TestLeftoverExportSessionGoesWithItsFence(t *testing.T) {
	v := newExportVault(t)
	v.stop("suspended", true)
	for _, sid := range []string{"sid-x", ""} {
		c := v.exporter("upmgr", 900)
		hash := crypto.SHA256Hex([]byte(c.Value))
		if _, err := v.m.db.Exec(`UPDATE sessions SET sso_sid='sid-x' WHERE token_hash=?`, hash); err != nil {
			t.Fatal(err)
		}
		fence := func(until time.Time) {
			t.Helper()
			q, args := `INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES(?,?,?) ON CONFLICT(sid,org_id) DO UPDATE SET expires_at=excluded.expires_at`, []any{drive.ExportFence(sid, v.org), v.org, until.UTC()}
			if sid == "" {
				q, args = `INSERT INTO sso_subject_logouts(provider,subject,cutoff,expires_at) VALUES(?,'upmgr',?,?) ON CONFLICT(provider,subject) DO UPDATE SET expires_at=excluded.expires_at`, []any{drive.ExportFence("", v.org), time.Now().Add(time.Minute).UTC(), until.UTC()}
			}
			if _, err := v.m.db.Exec(q, args...); err != nil {
				t.Fatal(err)
			}
		}
		fence(time.Now().Add(time.Hour))
		if w := do(t, v.srv, "GET", "/api/export/workspaces", c); w.Code != 401 {
			t.Fatalf("behind the fence: %d", w.Code)
		}
		fence(time.Now().Add(-time.Hour))
		if err := v.st.Drive().PruneDevices(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if n := v.count(`SELECT COUNT(*) FROM sessions WHERE token_hash='` + hash + `'`); n != 0 {
			t.Fatal("it is open again once the fence is gone")
		}
	}
}

// TestExportAllowedOnlyAtItsRevision: the permission is that of one entry of KyIdentity's list. An older
// server that writes a newer entry without it ends it.
func TestExportAllowedOnlyAtItsRevision(t *testing.T) {
	v := newExportVault(t)
	v.f.orgs = strings.Replace(orgList(v.org, "suspended", 900, `{}`), `"enabled"`, `"export":true,"enabled"`, 1)
	c := v.exporter("upmgr", 900)
	if n := v.count(`SELECT export_allowed-revision FROM drive_orgs WHERE id='` + v.org + `'`); n != 0 {
		t.Fatalf("kept as another revision: %d", n)
	}
	if w := do(t, v.srv, "GET", "/api/export/workspaces", c); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if _, err := v.m.db.Exec(`UPDATE drive_orgs SET revision=901 WHERE id=?`, v.org); err != nil {
		t.Fatal(err)
	}
	if w := do(t, v.srv, "GET", "/api/export/workspaces", c); w.Code != 403 {
		t.Fatalf("a newer entry without the permission: %d", w.Code)
	}
}

// TestExportOnlyBrowserRoutes: of every route a device may call, an export-only browser gets the
// reads of the download and is told of each other one that only the export is available.
func TestExportOnlyBrowserRoutes(t *testing.T) {
	v := newExportVault(t)
	v.stop("suspended", true)
	cookie := v.exporter("upmgr", 900)
	b := v.browser(cookie)
	id, item := v.head.Vault, "/api/vaults/"+v.head.Vault+"/files/"+v.file
	reads := []string{
		"GET /api/vault-keys/usr_upmgr", "GET /api/vaults/" + id + "/records", "GET " + item + "/versions/1",
		"GET /api/vaults/" + id + "/feed", "GET /api/vaults/" + id + "/feed/receipts?epoch=1&after=0", "GET /api/vaults/" + id + "/notices", "GET /api/vaults/" + id + "/purged",
		"GET /api/vault-recovery", "GET /api/vault-recovery/usr_upmgr/records",
		"GET /api/vault-witness/" + v.receipts[0].Log, "POST /api/vault-witness/" + v.receipts[0].Log,
		"GET /api/vault-seen-heads/token", "GET /api/vault-seen-heads?log=0&after=0", "GET /api/drive/people-folders",
	}
	refused := []string{
		"GET /api/vault/account", "PUT /api/vault-keys", "POST /api/vaults/" + id + "/records", "POST /api/vaults/" + id + "/replay", "POST /api/vaults/" + id + "/keys", "POST /api/vaults/" + id + "/check",
		"PUT " + item + "/versions/2", "POST " + item + "/uploads", "POST " + item + "/deletions", "GET /api/vaults/" + id + "/deletions",
		"GET /api/vault-uploads/x", "PUT /api/vault-uploads/x", "POST /api/vault-uploads/x/complete", "DELETE /api/vault-uploads/x",
		"POST /api/vaults/" + id + "/items/" + v.file, "POST /api/vaults/" + id + "/feed/restart", "POST /api/vaults/" + id + "/feed/confirm",
		"POST /api/vaults/" + id + "/intents/x/cancel", "PUT /api/vaults/" + id + "/turns/x", "DELETE /api/vaults/" + id + "/turns/x",
		"GET /api/vaults/" + id + "/tree", "GET /api/vaults/" + id + "/release", "GET /api/vaults/" + id + "/release/files/" + v.file + "/versions/1",
		"PUT " + item + "/editor", "GET " + item + "/editor", "POST " + item + "/editor/session",
		"PUT /api/vaults/" + id + "/workspace", "GET /api/vaults/" + id + "/workspace-members", "POST /api/vault-recovery",
		"POST /api/drive/people-folders", "GET /api/drive/people-folders/" + id + "/members", "PUT /api/drive/people-folders/" + id + "/name", "POST /api/drive/people-folders/" + id + "/leave",
		"DELETE /api/drive/people-folders/" + id, "POST /api/drive/people-folders/" + id + "/restore",
		"PUT /api/vault-seen-heads", "PUT /api/vault-seen-heads/pins/" + strings.Repeat("a", 32),
	}
	call := func(route string) *httptest.ResponseRecorder {
		method, path, _ := strings.Cut(route, " ")
		var body []byte
		if method != "GET" {
			body = []byte(`{}`)
		}
		return serve(v.srv, b.request(method, path, body, "Origin", b.origin, "KyDrive-Vault", id, "KyIdentity-Device-Key", "k", "KyIdentity-Date", "1", "KyIdentity-Nonce", "n", "KyIdentity-Signature", "s"))
	}
	for _, route := range reads {
		if w := call(route); strings.Contains(w.Body.String(), exportRefusal) || w.Code == 401 {
			t.Errorf("%s: %d %s", route, w.Code, w.Body)
		}
	}
	// The page checks the members and each feed epoch against the witness before it shows a file.
	for _, log := range []string{v.receipts[0].Log, vault.FeedLog(v.receipts[0].Log, 0)} {
		if w := call("GET /api/vault-witness/" + log); w.Code != 200 {
			t.Errorf("a witness log of the folder: %d %s", w.Code, w.Body)
		}
	}
	for _, route := range refused {
		if w := call(route); w.Code != 403 || !strings.Contains(w.Body.String(), exportRefusal) {
			t.Errorf("%s: %d %s", route, w.Code, w.Body)
		}
	}
	// A device token opens no ordinary route either, and the session links no other kind of device.
	for _, path := range []string{"/api/drive/workspaces", "/api/devices/self", "/api/drive/search?q=a"} {
		if w := serve(v.srv, b.request("GET", path, nil, "Origin", b.origin)); w.Code < 400 {
			t.Errorf("GET %s: %d", path, w.Code)
		}
	}
	for _, platform := range []string{"android", "ios", "macos", "windows", "linux", "web"} {
		body := vaultJSON(map[string]string{"redirect": "http://127.0.0.1:4000/", "state": "s", "name": "x", "platform": platform, "challenge": strings.Repeat("a", 43)})
		if w := send(t, v.srv, "POST", "/api/devices/approve", string(body), cookie, ""); w.Code != 403 {
			t.Errorf("an export-only session approved a %s device: %d %s", platform, w.Code, w.Body)
		}
	}
	if w := send(t, v.srv, "POST", "/api/devices/phone-code", `{}`, cookie, ""); w.Code != 403 {
		t.Errorf("an export-only session made a phone code: %d", w.Code)
	}
	// An ordinary session has GET /api/drive/workspaces instead.
	v.stop("active", false)
	if w := do(t, v.srv, "GET", "/api/export/workspaces", v.session("upmgr")); w.Code != 403 {
		t.Errorf("an ordinary session's export list: %d", w.Code)
	}
}

var anyRoute = regexp.MustCompile(`(?:HandleFunc|Handle)\("([^"]+)"`)

// everyRoute is every registered route, as "METHOD /path".
func everyRoute(t *testing.T) []string {
	t.Helper()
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
	return routes
}

// TestExportOnlySignInReachesNothingElse asks for every registered route with an export-only
// sign-in's cookie, and with the browser it linked. Each answer other than a refusal, and other
// than what somebody not signed in gets, is listed here.
func TestExportOnlySignInReachesNothingElse(t *testing.T) {
	v := newExportVault(t)
	v.stop("suspended", true)
	routes := everyRoute(t)
	fill := strings.NewReplacer("{id}", v.head.Vault, "{file}", v.file, "{item}", v.file, "{revision}", "1", "{user}", "usr_upmgr", "{log}", v.receipts[0].Log, "{$}", "")
	param := regexp.MustCompile(`\{[^}]+\}`)
	cookie := v.exporter("upmgr", 900)
	b := v.browser(cookie)
	var got []string
	for _, route := range routes {
		method, path, _ := strings.Cut(route, " ")
		if path == "/api/auth/logout" { // it would end the sign-in
			continue
		}
		path = param.ReplaceAllString(fill.Replace(path), "x")
		var body string
		if method != "GET" {
			body = `{}`
		}
		nobody := send(t, v.srv, method, path, body, nil, "").Code
		for who, code := range map[string]int{
			"session": send(t, v.srv, method, path, body, cookie, "").Code,
			"browser": serve(v.srv, b.request(method, path, []byte(body), "Origin", b.origin, "KyDrive-Vault", v.head.Vault)).Code,
		} {
			if code != http.StatusUnauthorized && code != http.StatusForbidden && code != nobody {
				got = append(got, fmt.Sprintf("%s: %s %d", who, route, code))
			}
		}
	}
	slices.Sort(got)
	want := []string{ // 400 and 404 are answers to this test's empty requests
		"browser: GET /api/drive/people-folders 200",
		"browser: GET /api/vault-keys/{user} 200",
		"browser: GET /api/vault-recovery 404",
		"browser: GET /api/vault-recovery/{user}/records 404",
		"browser: GET /api/vault-seen-heads 400",
		"browser: GET /api/vault-seen-heads/token 200",
		"browser: GET /api/vault-witness/{log} 200",
		"browser: GET /api/vaults/{id}/feed 200",
		"browser: GET /api/vaults/{id}/feed/receipts 200",
		"browser: GET /api/vaults/{id}/files/{file}/versions/{revision} 200",
		"browser: GET /api/vaults/{id}/notices 200",
		"browser: GET /api/vaults/{id}/purged 200",
		"browser: GET /api/vaults/{id}/records 200",
		"browser: POST /api/vault-browser/token 400", // trades the code of an approved link
		"browser: POST /api/vault-witness/{log} 200",
		"session: GET /api/export 200",
		"session: GET /api/export/workspaces 200",
		"session: GET /api/vault/config 200",
		"session: POST /api/auth/me 503", // a refusal: it answers only GET
		"session: POST /api/auth/sso/keyring-binding 404",
		"session: POST /api/devices/approve 400", // only for the browser itself, see TestExportOnlyBrowserRoutes
	}
	if !slices.Equal(got, want) {
		t.Fatalf("an export-only sign-in reaches\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestExportOnlySignInEndsWhenTheOrgWorksAgain: from the reading on that says so, the export-only sign-in and
// its browser are over, with no word of a wipe, and the ordinary sign-ins work, old and new.
func TestExportOnlySignInEndsWhenTheOrgWorksAgain(t *testing.T) {
	v := newExportVault(t)
	ordinary := v.session("upmgr")
	v.stop("suspended", true)
	cookie := v.exporter("upmgr", 900)
	b := v.browser(cookie)
	v.call(b, "GET", v.version(), nil, 200, "Origin", b.origin)

	v.stop("active", false)
	w := v.call(b, "GET", v.version(), nil, 401, "Origin", b.origin)
	if s := w.Body.String(); strings.Contains(s, "revoked") || strings.Contains(s, "wipe") {
		t.Fatalf("its browser was told more than that the sign-in is over: %s", s)
	}
	for range 2 {
		if w := do(t, v.srv, "GET", "/api/auth/me", cookie); w.Code != 200 || !strings.Contains(w.Body.String(), `"authenticated":false`) {
			t.Fatalf("the export-only sign-in: %d %s", w.Code, w.Body)
		}
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_devices WHERE export_only=1 AND wipe<>0`); n != 0 {
		t.Fatal("its browser was told to erase")
	}
	for _, c := range []*http.Cookie{ordinary, v.session("upmgr")} {
		if w := do(t, v.srv, "GET", "/api/drive/workspaces", c); w.Code != 200 {
			t.Fatalf("an ordinary sign-in: %d %s", w.Code, w.Body)
		}
	}
}
