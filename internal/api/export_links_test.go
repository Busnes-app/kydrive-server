package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// approveExport asks for the link of a vault browser from an export-only sign-in.
func (v *exportVault) approveExport(c *http.Cookie, platform string) *httptest.ResponseRecorder {
	v.t.Helper()
	return send(v.t, v.srv, "POST", "/api/devices/approve", string(vaultJSON(map[string]string{
		"redirect": api.DeviceOriginForTest(v.srv) + "/", "state": "s", "name": "Browser", "platform": platform, "challenge": strings.Repeat("A", 43)})), c, "")
}

// TestExportOnlyBrowserLinks: a person with every place for a device taken still links the browser of
// their export-only sign-in, which has one at a time and asks for only so many; the activity log
// names the links that were approved.
func TestExportOnlyBrowserLinks(t *testing.T) {
	v := newExportVault(t)
	for i := range 20 {
		if _, err := v.m.db.Exec(`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey,org_id) SELECT ?,user_id,name,'windows',?,created,last_used,pubkey,org_id FROM drive_devices WHERE user_id='usr_upmgr' ORDER BY id LIMIT 1`,
			fmt.Sprintf("full-%d", i), fmt.Sprintf("full-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	ordinary := v.session("upmgr")
	stepUpSession(t, v.st, ordinary, "approve")
	if w := v.approveExport(ordinary, "vault-browser"); w.Code != 413 {
		t.Fatalf("an ordinary sign-in linked a device too many: %d %s", w.Code, w.Body)
	}
	v.stop("suspended", true)
	cookie := v.exporter("upmgr", 900)
	audited := func() int {
		return v.count(`SELECT COUNT(*) FROM audit_records WHERE action='device.approve_export' AND user_id='usr_upmgr'`)
	}
	exports := func() int { return v.count(`SELECT COUNT(*) FROM drive_devices WHERE export_only=1`) }
	// 1 and 2: one browser for a sign-in, and the newer one takes the older one's place.
	first := v.browser(cookie)
	v.call(first, "GET", v.version(), nil, 200, "Origin", first.origin)
	second := v.browser(cookie)
	v.call(second, "GET", v.version(), nil, 200, "Origin", second.origin)
	v.call(first, "GET", v.version(), nil, 401, "Origin", first.origin)
	if exports() != 1 || audited() != 2 {
		t.Fatalf("%d export browsers, %d in the activity log", exports(), audited())
	}
	// Another sign-in of the same person keeps its own.
	other := v.exporter("upmgr", 900)
	third := v.browser(other)
	v.call(second, "GET", v.version(), nil, 200, "Origin", second.origin)
	v.call(third, "GET", v.version(), nil, 200, "Origin", third.origin)
	// 4: a refused link is no approval in the activity log.
	if w := v.approveExport(cookie, "windows"); w.Code != 403 || audited() != 3 {
		t.Fatalf("a computer: %d, %d in the activity log", w.Code, audited())
	}
	for i := 5; i <= 10; i++ {
		if w := v.approveExport(cookie, "vault-browser"); w.Code != 200 {
			t.Fatalf("link %d: %d %s", i, w.Code, w.Body)
		}
	}
	n := audited()
	if w := v.approveExport(cookie, "vault-browser"); w.Code != 429 || w.Header().Get("Retry-After") == "" || audited() != n {
		t.Fatalf("link 11 within a minute: %d", w.Code)
	}
	// Once the organization runs again, the browsers of the export take nobody's place.
	v.stop("active", false)
	if _, err := v.m.db.Exec(`DELETE FROM drive_devices WHERE id='full-0' OR id='full-1' OR id='full-2' OR id='full-3' OR export_only=0 AND platform='vault-browser'`); err != nil {
		t.Fatal(err)
	}
	stepUpSession(t, v.st, ordinary, "approve")
	if w := v.approveExport(ordinary, "vault-browser"); w.Code != 200 {
		t.Fatalf("an ordinary link beside export browsers: %d %s", w.Code, w.Body)
	}
}

// TestExportOnlyRestoredFolder: a folder that a restore closed is closed at its feed for an
// export-only browser, a manager's too: nothing of it can be opened again there.
func TestExportOnlyRestoredFolder(t *testing.T) {
	v := newExportVault(t)
	drive.AdmitOlderProgramsForTest(v.st.Drive(), true)
	feed, records := "/api/vaults/"+v.head.Vault+"/feed", "/api/vaults/"+v.head.Vault+"/records"
	for _, only := range []string{"restored", "feed_restored"} {
		if _, err := v.m.db.Exec(`UPDATE drive_vaults SET restored=0,feed_restored=0`); err != nil {
			t.Fatal(err)
		}
		if _, err := v.m.db.Exec(`UPDATE drive_vaults SET ` + only + `=1`); err != nil {
			t.Fatal(err)
		}
		v.stop("active", false)
		v.call(v.mgrA, "GET", feed, nil, 200) // it can repair the folder
		v.call(v.mgrA, "GET", records, nil, 200)
		v.stop("suspended", true)
		b := v.browser(v.exporter("upmgr", 900))
		v.call(b, "GET", records, nil, 409, "Origin", b.origin)
		v.call(b, "GET", feed, nil, 409, "Origin", b.origin)
		v.call(b, "GET", v.version(), nil, 409, "Origin", b.origin)
	}
}

// TestExportOnlyWithoutWorkspaces: a person with nothing here gets an empty list, not a refusal.
func TestExportOnlyWithoutWorkspaces(t *testing.T) {
	v := newExportVault(t)
	v.stop("suspended", true)
	if _, err := v.m.db.Exec(`DELETE FROM drive_personal_workspaces WHERE owner='usr_upzed'`); err != nil {
		t.Fatal(err)
	}
	cookie := v.exporter("upzed", 900)
	if w := do(t, v.srv, "GET", "/api/export/workspaces", cookie); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("no workspaces: %d %s", w.Code, w.Body)
	}
	v.stop("suspended", false)
	if w := do(t, v.srv, "GET", "/api/export/workspaces", cookie); w.Code != 403 {
		t.Fatalf("an org that may not export: %d %s", w.Code, w.Body)
	}
}

// TestExportOnlySignInRightAfterTheClosing: KyIdentity signs in for the export before this server's
// next poll of the org list. The sign-in asks once more; a list that still does not say so refuses it.
func TestExportOnlySignInRightAfterTheClosing(t *testing.T) {
	v := newExportVault(t)
	list := func(rev int, rest string) {
		v.f.orgs = fmt.Sprintf(`{"orgs":[{"id":%q,"revision":%d,%s,"quotas":{}}]}`, v.org, rev, rest)
	}
	signIn := func() *httptest.ResponseRecorder {
		v.f.exportOnly = true
		defer func() { v.f.exportOnly = false }()
		return ssoLogin(t, v.srv, v.f, "upmgr", "sid-"+uuid.NewString())
	}
	polls := v.f.polls
	if w := signIn(); w.Code != 403 || sessionCookie(w) != nil || v.f.polls != polls+1 {
		t.Fatalf("an active org: %d, %d polls", w.Code, v.f.polls-polls)
	}
	list(1000, `"status":"suspended","enabled":true`)
	if w := signIn(); w.Code != 403 || sessionCookie(w) != nil {
		t.Fatalf("suspended without the export: %d %s", w.Code, w.Body)
	}
	// Turned off is no reason to export, whatever else the list says.
	list(1001, `"status":"suspended","enabled":false,"export":true`)
	if w := signIn(); w.Code != 403 || sessionCookie(w) != nil {
		t.Fatalf("the app turned off: %d %s", w.Code, w.Body)
	}
	until := time.Now().Add(20 * 24 * time.Hour).Unix()
	list(1002, fmt.Sprintf(`"status":"deletion_scheduled","enabled":true,"export":true,"delete_after":%d`, until))
	w := signIn()
	cookie := sessionCookie(w)
	if w.Code != 302 || cookie == nil {
		t.Fatalf("right after the closing: %d %s", w.Code, w.Body)
	}
	var me struct {
		Until time.Time `json:"export_until"`
	}
	if w := do(t, v.srv, "GET", "/api/auth/me", cookie); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &me) != nil || me.Until.Unix() != until {
		t.Fatalf("the day of the deletion: %d %s", w.Code, w.Body)
	}
	polls = v.f.polls
	if w := signIn(); w.Code != 302 || v.f.polls != polls {
		t.Fatalf("a sign-in the list allows polled: %d", w.Code)
	}
	// A plan paused for non-payment has no such day, and an org that runs again none either.
	for rev, rest := range []string{`"status":"suspended","enabled":true,"export":true`, `"status":"active","enabled":true,"delete_after":5`} {
		list(1003+rev, rest)
		if err := api.PollOrgsForTest(v.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
		if at, err := v.st.Drive().ExportUntil(t.Context(), "usr_upmgr"); err != nil || !at.IsZero() {
			t.Fatalf("%s: %v %v", rest, at, err)
		}
	}
}

// TestExportOnlyCallerWritesNoVault: the store's own write methods refuse an export-only caller,
// whichever route it came by.
func TestExportOnlyCallerWritesNoVault(t *testing.T) {
	v := newExportVault(t)
	v.stop("suspended", true)
	d, now := v.st.Drive(), time.Now
	ctx := drive.WithExportReads(drive.WithExport(t.Context()))
	if _, err := d.VaultRecords(ctx, "usr_upmgr", v.head.Vault, 0); err != nil {
		t.Fatalf("a read: %v", err)
	}
	r := v.revision("usr_upmgr", v.mgrKey, v.file, 2, strings.Repeat("a", 64), 4)
	witness := v.cfg.Vault.Witness
	for name, write := range map[string]func() error{
		"CommitVaultRecord": func() error { _, err := d.CommitVaultRecord(ctx, "usr_upmgr", v.head); return err },
		"BindVaultWorkspace": func() error {
			return d.BindVaultWorkspace(ctx, objects.DirTree(t.TempDir()), "usr_upmgr", v.head.Vault, v.m.ids["org-a"]["workspace"])
		},
		"CancelVaultIntent": func() error {
			_, err := d.CancelVaultIntent(ctx, "usr_upmgr", v.head.Vault, intentAt(t, vault.Head{}, time.Now()).ID)
			return err
		},
		"StartVaultUpload": func() error {
			_, err := d.StartVaultUpload(ctx, "usr_upmgr", "device", r, 1<<20)
			return err
		},
		"ConfirmVaultFeed": func() error { return d.ConfirmVaultFeed(ctx, "usr_upmgr", v.head.Vault, "", v.cp, witness, now) },
		"GiveVaultKeys": func() error {
			return d.GiveVaultKeys(ctx, "usr_upmgr", v.head.Vault, []drive.GivenKey{{User: "usr_upzed"}})
		},
		"LeavePeopleFolder": func() error {
			_, err := d.LeavePeopleFolder(ctx, "usr_upmgr", v.head.Vault)
			return err
		},
		"SetPeopleFolderDeleted": func() error { return d.SetPeopleFolderDeleted(ctx, "usr_upmgr", v.head.Vault, true) },
		"RenamePeopleFolder": func() error {
			return d.RenamePeopleFolder(ctx, "usr_upmgr", vault.FolderName{Vault: v.head.Vault})
		},
	} {
		if err := write(); !errors.Is(err, vault.ErrDenied) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_uploads`); n != 0 {
		t.Errorf("%d uploads began", n)
	}
}
