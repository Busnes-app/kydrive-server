package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// A state of the cell or of its directory reading is never an answer about a person: while the
// org mirror is stale, a restore replays or the restore fence does not let the cell serve,
// every session, linked device and service token is answered 503 and kept, and once the hold
// ends each works again with nothing signed in or linked anew. An org the next fresh reading
// shows suspended is refused as such then, and only then.
func TestCellHoldEndsNothing(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	ctx := context.Background()
	user, staff := m.session["a1"], m.session["staff"]
	stepUpSession(t, m.st, user, "approve")
	device := linkSigned(t, m.srv, user, strings.ToLower(strings.TrimRight(m.cfg.Server.AppURL, "/")))
	service := strings.Repeat("h", 64)
	workspace := m.ids["org-a"]["workspace"]
	if _, err := m.st.Drive().CreateServiceToken(ctx, "a1", workspace, "Robot", "reader", service); err != nil {
		t.Fatal(err)
	}
	files := "/api/drive/workspaces/" + workspace + "/files"
	set := func(key, value string) {
		t.Helper()
		if _, err := m.db.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	unset := func(key string) {
		t.Helper()
		if _, err := m.db.Exec(`DELETE FROM server_settings WHERE key=?`, key); err != nil {
			t.Fatal(err)
		}
	}
	requests := map[string]func() *httptest.ResponseRecorder{
		"session, files":      func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", files, "", user, "") },
		"session, workspaces": func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", "/api/drive/workspaces", "", user, "") },
		"session, me":         func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", "/api/auth/me", "", user, "") },
		"device, workspaces": func() *httptest.ResponseRecorder {
			return serve(m.srv, device.request("GET", "/api/drive/workspaces", nil))
		},
		"device, account": func() *httptest.ResponseRecorder {
			return serve(m.srv, device.request("GET", "/api/drive/device", nil))
		},
		"service token": func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", files, "", nil, service) },
	}
	works := func(when string) {
		t.Helper()
		for what, req := range requests {
			if got := req(); got.Code != http.StatusOK || strings.Contains(got.Body.String(), `"authenticated":false`) {
				t.Fatalf("%s, %s: %d %s", when, what, got.Code, got.Body.String())
			}
		}
	}
	kept := func(when string) {
		t.Helper()
		var sessions, devices int
		if err := m.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash=?`, crypto.SHA256Hex([]byte(user.Value))).Scan(&sessions); err != nil {
			t.Fatal(err)
		}
		if err := m.db.QueryRow(`SELECT COUNT(*) FROM drive_devices WHERE hash=? AND revoked_at=0`, crypto.SHA256Hex([]byte(device.token))).Scan(&devices); err != nil {
			t.Fatal(err)
		}
		if sessions != 1 || devices != 1 {
			t.Fatalf("%s: %d sessions, %d live devices, want both kept", when, sessions, devices)
		}
	}
	held := func(when string) {
		t.Helper()
		for what, req := range requests {
			unavailable(t, when+", "+what, req())
		}
		kept(when)
	}
	// A public link of the org's is unavailable while the cell holds, not gone.
	if _, err := m.db.Exec(`UPDATE drive_orgs SET first_payment_completed_at=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	stepUpSession(t, m.st, user, "")
	link := publicUpload(t, m.srv, user, "cipher", "")
	requests["public link"] = func() *httptest.ResponseRecorder { return anonymous(m.srv, "GET", "/api/public/"+link) }
	works("before")

	for _, hold := range []struct {
		name      string
		on, off   func()
		staffHeld bool
	}{
		{"stale directory reading", func() { set(drive.OrgsFreshUntil, "1") }, func() { set(drive.OrgsFreshUntil, polledNow()) }, false},
		{"restore replay", func() { set(drive.RestoreReplaySetting, "1") }, func() { unset(drive.RestoreReplaySetting) }, false},
		{"groups not applied after a restore", func() { set("groups_unread:org-a", "1") }, func() { unset("groups_unread:org-a") }, false},
		{"malformed restore fence", func() { set(drive.RestoreFenceSetting, "restore-1 123 HELD") }, func() { unset(drive.RestoreFenceSetting) }, true},
		{"superseded database", func() { set(drive.RestoreFenceSetting, "restore-1 123 imported") }, func() { unset(drive.RestoreFenceSetting) }, true},
	} {
		hold.on()
		held(hold.name)
		// Staff are held only by the fence: their org is not read from the directory.
		if got := send(t, m.srv, "GET", "/api/drive/workspaces", "", staff, ""); (got.Code == http.StatusServiceUnavailable) != hold.staffHeld {
			t.Fatalf("%s, staff: %d %s", hold.name, got.Code, got.Body.String())
		}
		hold.off()
		works("after a " + hold.name)
	}

	// Suspended while the reading is stale: still held, since the reading cannot say so; the
	// first fresh reading refuses the account, and only then does its session end.
	set(drive.OrgsFreshUntil, "1")
	if _, err := m.db.Exec(`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	// A public link answers as the last reading says: its org is suspended, so it is gone,
	// as it would be without the hold. Sessions and devices are still only held.
	if got := requests["public link"](); got.Code != http.StatusNotFound {
		t.Fatalf("suspended during a stale reading, public link: %d %s, want 404", got.Code, got.Body.String())
	}
	delete(requests, "public link")
	held("suspended during a stale reading")
	set(drive.OrgsFreshUntil, polledNow())
	orgNotActive(t, "suspended, fresh", send(t, m.srv, "GET", files, "", user, ""))
	orgNotActive(t, "suspended, fresh, device", serve(m.srv, device.request("GET", "/api/drive/workspaces", nil)))
	kept("suspended, fresh")
}

// A hold, or a pause, that begins between a request's authentication and its read is still
// never a refusal: each check that would refuse, or list nothing, reads it too.
func TestCellHoldIsNeverARefusalInTheStore(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	ctx := context.Background()
	d := m.st.Drive()
	ids := m.ids["org-a"]
	upload, err := d.StartUpload(ctx, "a1", drive.UploadSession{Workspace: ids["workspace"], Name: "mine.txt", Size: 4}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	calls := map[string]func() error{
		"authorize":      func() error { return d.Authorize(ctx, "a1", ids["workspace"], 1) },
		"files":          func() error { _, err := d.Files(ctx, "a1", ids["workspace"], false); return err },
		"workspaces":     func() error { _, err := d.Workspaces(ctx, "a1", false); return err },
		"shared with me": func() error { _, err := d.SharedWithMe(ctx, "a2"); return err },
		"my files":       func() error { _, err := d.EnsurePersonalWorkspace(ctx, "a1"); return err },
		"share":          func() error { _, err := d.Share(ctx, "a2", "file", ids["file"], "user", "a1", "reader"); return err },
		"export":         func() error { _, err := d.PersonalExport(ctx, "a1", 1<<20); return err },
		// What a linked desktop asks: a refusal here would have it remove its copies.
		"changes":  func() error { _, _, _, err := d.Changes(ctx, "a1", ids["workspace"], 0, 10); return err },
		"snapshot": func() error { _, _, _, _, err := d.Snapshot(ctx, "a1", ids["workspace"], "", 10); return err },
		"file":     func() error { _, err := d.File(ctx, "a1", ids["file"], 1); return err },
		"new folder": func() error {
			_, err := d.AddFolder(ctx, "a1", ids["workspace"], "", "New")
			return err
		},
		"upload": func() error {
			_, err := d.StartUpload(ctx, "a1", drive.UploadSession{Workspace: ids["workspace"], Name: "new.txt", Size: 4}, 1<<20)
			return err
		},
		"upload status": func() error { _, err := d.Upload(ctx, "a1", upload.ID); return err },
		"move file": func() error {
			_, err := d.MoveFile(ctx, "a1", ids["file"], 1, drive.Location{Workspace: ids["workspace"], Name: "moved.txt"})
			return err
		},
		"move folder":  func() error { _, err := d.MoveFolder(ctx, "a1", ids["folder"], "", "Renamed"); return err },
		"trash file":   func() error { return d.SetTrash(ctx, "a1", ids["file"], 1, true) },
		"trash folder": func() error { return d.SetFolderTrash(ctx, "a1", ids["folder"], true) },
		"vault key":    func() error { _, err := d.VaultUserKey(ctx, "a1", "a2"); return err },
		"vault relay":  func() error { return d.CheckVaultRelay(ctx, "org-a", "v", "f", "a1", "d", "b", "r", "", false) },
	}
	for _, bar := range []struct {
		on, off string
		want    error
	}{
		{`UPDATE server_settings SET value='1' WHERE key='` + drive.OrgsFreshUntil + `'`, `UPDATE server_settings SET value=CAST(unixepoch()+86400 AS TEXT) WHERE key='` + drive.OrgsFreshUntil + `'`, drive.ErrHeld},
		{`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`, drive.ErrOrgNotActive},
		{`UPDATE users SET status='paused' WHERE id IN ('a1','a2')`, `UPDATE users SET status='active' WHERE id IN ('a1','a2')`, drive.ErrOrgNotActive},
	} {
		m.exec(t, bar.on)
		for what, call := range calls {
			if err := call(); !errors.Is(err, bar.want) {
				t.Errorf("%s after %s: %v, want %v", what, bar.on, err, bar.want)
			}
		}
		m.exec(t, bar.off)
	}
	// Someone else's workspace is still refused as such once nothing bars its people.
	if err := d.Authorize(ctx, "b1", ids["workspace"], 1); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("another org's workspace: %v, want ErrDenied", err)
	}
}

// A session or device that keeps asking through a hold is in use: neither the idle limit nor
// the device prune ends it for a hold it could not get past. One idle before the hold is not
// revived.
func TestCellHoldKeepsWhatIsInUse(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	user := m.session["a1"]
	stepUpSession(t, m.st, user, "approve")
	device := linkSigned(t, m.srv, user, strings.ToLower(strings.TrimRight(m.cfg.Server.AppURL, "/")))
	cur := time.Now().UTC()
	clock := func() time.Time { return cur }
	api.SetClockForTest(m.srv, clock)
	m.st.Drive().SetClock(clock)
	device.now = clock
	if _, err := m.db.Exec(`UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil); err != nil {
		t.Fatal(err)
	}
	session := func() *httptest.ResponseRecorder { return send(t, m.srv, "GET", "/api/drive/workspaces", "", user, "") }
	linked := func() *httptest.ResponseRecorder {
		return serve(m.srv, device.request("GET", "/api/drive/workspaces", nil))
	}
	// Twice nearly the session's idle limit (8 h), each step answered and recorded.
	for range 2 {
		cur = cur.Add(8*time.Hour - time.Minute)
		unavailable(t, "held session", session())
		unavailable(t, "held device", linked())
	}
	// Twice nearly the device's idle limit (14 days), within its 30-day ceiling.
	for range 2 {
		cur = cur.Add(14*24*time.Hour - time.Hour)
		unavailable(t, "held device", linked())
		if err := m.st.Drive().PruneDevices(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.db.Exec(`UPDATE server_settings SET value=CAST(unixepoch()+86400 AS TEXT) WHERE key=?`, drive.OrgsFreshUntil); err != nil {
		t.Fatal(err)
	}
	if got := linked(); got.Code != http.StatusOK {
		t.Fatalf("device after a long hold: %d %s", got.Code, got.Body.String())
	}
}

// A sign-in while the cell holds the org is told to try again, not that the account is
// inactive; once the reading is fresh it signs in.
func TestSignInDuringACellHold(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	if _, err := m.db.Exec(`UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil); err != nil {
		t.Fatal(err)
	}
	if got := ssoLogin(t, m.srv, f, "held-sub", "sid-held-1"); got.Code != http.StatusServiceUnavailable || sessionCookie(got) != nil {
		t.Fatalf("sign-in while held: %d %s", got.Code, got.Body.String())
	}
	if _, err := m.db.Exec(`UPDATE server_settings SET value=CAST(unixepoch()+86400 AS TEXT) WHERE key=?`, drive.OrgsFreshUntil); err != nil {
		t.Fatal(err)
	}
	if got := ssoLogin(t, m.srv, f, "held-sub", "sid-held-2"); sessionCookie(got) == nil {
		t.Fatalf("sign-in once fresh: %d %s", got.Code, got.Body.String())
	}
	// A suspended org, read fresh, is still refused as such.
	if _, err := m.db.Exec(`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	if got := ssoLogin(t, m.srv, f, "held-sub", "sid-held-3"); got.Code != http.StatusForbidden {
		t.Fatalf("suspended org: %d %s", got.Code, got.Body.String())
	}
}

// Staff password recovery while the restore fence holds the cell is told to try again, not
// that the credentials are wrong; it signs in once the fence serves.
func TestStaffRecoveryDuringACellHold(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	credentials := map[string]string{"username": "staff", "password": "SuperSecretPass123!"}
	if _, err := m.db.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,'restore-1 123 HELD',CURRENT_TIMESTAMP)`, drive.RestoreFenceSetting); err != nil {
		t.Fatal(err)
	}
	if got := postLogin(m.srv, "192.0.2.16", credentials); got.Code != http.StatusServiceUnavailable || sessionCookie(got) != nil {
		t.Fatalf("staff recovery while held: %d %s", got.Code, got.Body.String())
	}
	if _, err := m.db.Exec(`DELETE FROM server_settings WHERE key=?`, drive.RestoreFenceSetting); err != nil {
		t.Fatal(err)
	}
	if got := postLogin(m.srv, "192.0.2.16", credentials); got.Code != http.StatusOK || sessionCookie(got) == nil {
		t.Fatalf("staff recovery once served: %d %s", got.Code, got.Body.String())
	}
}

// KyPost asking for a member of a held org is told the cell is unavailable, never that the
// account does not exist; a fresh reading of a suspended org answers org_not_active.
func TestKyPostDuringACellHold(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	m.cfg.SSO.KySignOnIssuer = kypostIssuer
	m.srv = api.NewServer(m.cfg, m.st)
	api.SetKyPostForTest(m.srv, kypostOrigin, kypostSecret, "kyidentity")
	if _, err := m.db.Exec(`UPDATE users SET sso_provider='kysignon',sso_subject='sub-'||id WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	w := &kypostWorld{t: t, srv: m.srv, st: m.st, cfg: m.cfg}
	status := func() *httptest.ResponseRecorder {
		return w.signed("/api/suite/kypost/status", "kypost.drive.status", "", map[string]any{"sub": "sub-a1", "issuer": kypostIssuer, "org_id": "org-a"}, kypostSecret)
	}
	fresh := func(until string) {
		t.Helper()
		if _, err := m.db.Exec(`UPDATE server_settings SET value=? WHERE key=?`, until, drive.OrgsFreshUntil); err != nil {
			t.Fatal(err)
		}
	}
	fresh("1")
	code(t, status(), http.StatusServiceUnavailable, "unavailable")
	// The hold ends right after the account's standing is read: still the hold, never no_user.
	pauseOnce(t, m.st.Drive(), "standing", func() { fresh(polledNow()) })
	code(t, status(), http.StatusServiceUnavailable, "unavailable")
	if rec := status(); rec.Code != http.StatusOK {
		t.Fatalf("once fresh: %d %s", rec.Code, rec.Body)
	}
	if _, err := m.db.Exec(`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	code(t, status(), http.StatusForbidden, "org_not_active")
	m.exec(t, `UPDATE users SET status='inactive' WHERE id='a1'`)
	code(t, status(), http.StatusNotFound, "no_user")
}

// A hold that begins between an administrator's authentication and the role check is answered
// as the hold, not as a missing role.
func TestAdminRouteWhenAHoldBegins(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	hooked := &afterAuthSessions{SessionStore: m.st.Sessions()}
	srv := api.NewServer(m.cfg, &afterAuthStore{Store: m.st, sessions: hooked})
	t.Cleanup(srv.Close)
	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/settings/kypost", nil)
		req.AddCookie(m.session["staff"])
		api.SignCSRFForTest(srv, req)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	if w := call(); w.Code != http.StatusOK {
		t.Fatal("before:", w.Code, w.Body.String())
	}
	hooked.after = func() {
		if _, err := m.db.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,'restore-1 123 HELD',CURRENT_TIMESTAMP)`, drive.RestoreFenceSetting); err != nil {
			t.Error(err)
		}
	}
	unavailable(t, "a hold begun after authentication", call())
	if _, err := m.db.Exec(`DELETE FROM server_settings WHERE key=?`, drive.RestoreFenceSetting); err != nil {
		t.Fatal(err)
	}
	if w := call(); w.Code != http.StatusOK {
		t.Fatal("after:", w.Code, w.Body.String())
	}
}

// pauseOnce runs f the first time d reaches its pause point at, then nothing more.
func pauseOnce(t *testing.T, d *drive.Store, at string, f func()) {
	t.Helper()
	var once sync.Once
	d.SetPauseHook(func(got string) {
		if got == at {
			once.Do(f)
		}
	})
	t.Cleanup(func() { d.SetPauseHook(nil) })
}

// A hold that ends between authentication and the role check, or right after the check reads
// the role, is answered as the hold, never as a missing role: role and hold are one read.
func TestAdminRouteWhenAHoldEnds(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	hooked := &afterAuthSessions{SessionStore: m.st.Sessions()}
	srv := api.NewServer(m.cfg, &afterAuthStore{Store: m.st, sessions: hooked})
	t.Cleanup(srv.Close)
	call := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/settings/kypost", nil)
		req.AddCookie(m.session["staff"])
		api.SignCSRFForTest(srv, req)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	fence := func(on bool) {
		q := `DELETE FROM server_settings WHERE key=?`
		if on {
			q = `INSERT INTO server_settings(key,value,updated_at) VALUES(?,'restore-1 123 HELD',CURRENT_TIMESTAMP)`
		}
		if _, err := m.db.Exec(q, drive.RestoreFenceSetting); err != nil {
			t.Error(err)
		}
	}
	// Authenticated before the fence; the fence lifts as soon as the role check has read.
	hooked.after = func() { fence(true) }
	pauseOnce(t, m.st.Drive(), "standing", func() { fence(false) })
	unavailable(t, "a hold that ended after the role check read", call())
	if w := call(); w.Code != http.StatusOK {
		t.Fatal("after:", w.Code, w.Body.String())
	}
}

// Password sign-in proves the password before anything about the account or the cell is
// said: a wrong password is "Invalid credentials" whatever the hold, and the right one for an
// account the reading shows inactive is 503 while the cell holds its org (a restore replay may
// not have brought its row back yet), even when the hold ends right after that read; once the
// hold is over the status counts.
func TestPasswordSignInDuringAHold(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := m.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	ip := 0
	login := func(user, pass string) *httptest.ResponseRecorder {
		ip++ // a fresh client each time: the guess windows are not under test
		return postLogin(m.srv, fmt.Sprintf("192.0.2.%d", 100+ip), map[string]string{"username": user, "password": pass})
	}
	refused := login("nobody", "SuperSecretPass123!")
	if refused.Code != http.StatusUnauthorized {
		t.Fatalf("unknown account: %d %s", refused.Code, refused.Body.String())
	}
	same := func(what string, got *httptest.ResponseRecorder) {
		t.Helper()
		if got.Code != refused.Code || got.Body.String() != refused.Body.String() || got.Header().Get("Retry-After") != "" || sessionCookie(got) != nil {
			t.Fatalf("%s: %d %s, want the unknown account's %d %s", what, got.Code, got.Body.String(), refused.Code, refused.Body.String())
		}
	}
	held := func(what string, got *httptest.ResponseRecorder) {
		t.Helper()
		unavailable(t, what, got)
		if sessionCookie(got) != nil {
			t.Fatalf("%s: a session", what)
		}
	}
	for _, c := range []struct{ user, hold, set, clear string }{
		// A customer account during a restore replay.
		{"a1", "replay", `INSERT INTO server_settings(key,value,updated_at) VALUES('` + drive.RestoreReplaySetting + `','123',CURRENT_TIMESTAMP)`, `DELETE FROM server_settings WHERE key='` + drive.RestoreReplaySetting + `'`},
		// Staff recovery while the restore fence holds every org.
		{"staff", "fence", `INSERT INTO server_settings(key,value,updated_at) VALUES('` + drive.RestoreFenceSetting + `','restore-1 123 HELD',CURRENT_TIMESTAMP)`, `DELETE FROM server_settings WHERE key='` + drive.RestoreFenceSetting + `'`},
	} {
		exec(`UPDATE users SET status='inactive' WHERE id=?`, c.user)
		exec(c.set)
		same(c.hold+": wrong password", login(c.user, "WrongPassword123!"))
		held(c.hold+": right password", login(c.user, "SuperSecretPass123!"))
		pauseOnce(t, m.st.Drive(), "standing", func() { exec(c.clear) })
		held(c.hold+": the hold ended after the read", login(c.user, "SuperSecretPass123!"))
		m.st.Drive().SetPauseHook(nil)
		same(c.hold+": inactive once the hold is over", login(c.user, "SuperSecretPass123!"))
		exec(`UPDATE users SET status='active' WHERE id=?`, c.user)
	}
	if got := login("staff", "SuperSecretPass123!"); got.Code != http.StatusOK || sessionCookie(got) == nil {
		t.Fatalf("staff once served: %d %s", got.Code, got.Body.String())
	}
}

// SSO sign-in reads its org's standing, then the account's, each with its hold in one read: a
// hold that ends right after either read is answered 503 with Retry-After, never "inactive".
func TestSignInWhenAHoldEnds(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	fresh := func(until string) {
		if _, err := m.db.Exec(`UPDATE server_settings SET value=? WHERE key=?`, until, drive.OrgsFreshUntil); err != nil {
			t.Error(err)
		}
	}
	if got := ssoLogin(t, m.srv, f, "ends-sub", "sid-ends-0"); sessionCookie(got) == nil {
		t.Fatalf("first sign-in: %d %s", got.Code, got.Body.String())
	}
	d := m.st.Drive()
	// Held at the org's read, served right after it.
	fresh("1")
	pauseOnce(t, d, "org-standing", func() { fresh(polledNow()) })
	unavailable(t, "the org's hold ended after its read", ssoLogin(t, m.srv, f, "ends-sub", "sid-ends-1"))
	// Served at the org's read, held at the account's, served right after that.
	var once sync.Once
	d.SetPauseHook(func(at string) {
		switch at {
		case "org-standing":
			once.Do(func() { fresh("1") })
		case "standing":
			fresh(polledNow())
		}
	})
	unavailable(t, "the account's hold ended after its read", ssoLogin(t, m.srv, f, "ends-sub", "sid-ends-2"))
	d.SetPauseHook(nil)
	if got := ssoLogin(t, m.srv, f, "ends-sub", "sid-ends-3"); sessionCookie(got) == nil {
		t.Fatalf("once served: %d %s", got.Code, got.Body.String())
	}
}
