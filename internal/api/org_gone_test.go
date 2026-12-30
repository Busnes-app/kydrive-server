package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// phoneRoutes are the two routes KyDrive for Android asks before it erases anything (Api.probe).
var phoneRoutes = []string{"/api/drive/device", "/api/drive/workspaces"}

// goneOrg is an org with one member who has a phone and a computer, and KyIdentity's feeds.
type goneOrg struct {
	t               *testing.T
	m               *multiAPI
	f               *fakeKySignOn
	phone, computer *signer
	rev             int64
}

func newGoneOrg(t *testing.T) *goneOrg {
	t.Helper()
	m, f := multiSSO(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // what a full link hears is tested with one
	// The org's ID and the member's are as KyIdentity's erased list carries them.
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	if w := hook(t, m.srv, "user.created", scimBody("fay", true, 1, erasedOrg)); w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	f.org = erasedOrg
	cookie := sessionCookie(ssoLogin(t, m.srv, f, "fay", "sid-1"))
	if cookie == nil {
		t.Fatal("sign-in failed")
	}
	stepUpSession(t, m.st, cookie, "")
	g := &goneOrg{t: t, m: m, f: f, rev: 10}
	g.computer = linkSigned(t, m.srv, cookie, api.DeviceOriginForTest(m.srv))
	m.exec(t, `UPDATE drive_devices SET platform='windows'`)
	g.phone = linkSigned(t, m.srv, cookie, api.DeviceOriginForTest(m.srv))
	return g
}

// poll sets KyIdentity's org list to a newer entry with status and polls.
func (g *goneOrg) poll(status string) {
	g.t.Helper()
	g.rev++
	g.f.orgs = orgList(erasedOrg, status, g.rev, `{}`)
	if err := api.PollOrgsForTest(g.m.srv, g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

func (g *goneOrg) erased() {
	g.t.Helper()
	if w := hook(g.t, g.m.srv, "user.erased", scimBody("fay", false, 2, erasedOrg)); w.Code != http.StatusOK {
		g.t.Fatalf("user.erased: %d %s", w.Code, w.Body)
	}
}

func (g *goneOrg) purge() { api.PurgeLifecycleForTest(g.m.srv, g.t.Context()) }

// told checks what both routes answer a device: "wipe", "keep", "stopped" (the org's pause),
// "later" (503) or "refused" (the plain 401).
func (g *goneOrg) told(when string, device *signer, want string) {
	g.t.Helper()
	for _, route := range phoneRoutes {
		got := serve(g.m.srv, device.request(http.MethodGet, route, nil))
		what, body := when+", "+route, strings.TrimSpace(got.Body.String())
		switch want {
		case "wipe", "keep":
			if got.Code != http.StatusUnauthorized || body != fmt.Sprintf(`{"error":"device_revoked","wipe":%v}`, want == "wipe") {
				g.t.Fatalf("%s: %d %s, want %s", what, got.Code, body, want)
			}
		case "stopped":
			orgNotActive(g.t, what, got)
		case "later":
			unavailable(g.t, what, got)
		case "refused":
			if got.Code != http.StatusUnauthorized || strings.Contains(body, "revoked") {
				g.t.Fatalf("%s: %d %s, want a plain 401", what, got.Code, body)
			}
		case "served":
			if got.Code != http.StatusOK {
				g.t.Fatalf("%s: %d %s, want 200", what, got.Code, body)
			}
		}
	}
}

// Once an organization is deleted for good, both routes tell its phones to erase their files, from
// before the purge until long after it. Its computers are only unlinked. Whatever else stops an
// org, or hides its state, never tells a phone that.
func TestPhonesOfADeletedOrganization(t *testing.T) { // not parallel: newFakeKySignOn
	stranger := func(g *goneOrg, token string) *signer {
		return &signer{key: g.phone.key, token: token, origin: g.phone.origin, now: time.Now}
	}
	t.Run("scheduled, then deleted", func(t *testing.T) {
		g := newGoneOrg(t)
		for _, status := range []string{"suspended", "deletion_scheduled"} {
			g.poll(status)
			g.purge()
			g.told(status, g.phone, "stopped")
		}
		g.erased()
		g.told("a member's erasure arrived first", g.phone, "wipe")
		g.f.orgFeed = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
		if err := api.PollOrgsForTest(g.m.srv, t.Context()); err == nil {
			t.Fatal("the poll read nothing and succeeded")
		}
		g.purge()
		g.told("the org list can't be read", g.phone, "wipe")
		g.f.orgFeed = nil
		g.poll("deleted")
		check := func(when string) {
			t.Helper()
			g.told(when, g.phone, "wipe")
			g.told(when, g.computer, "keep")
			g.told(when+", a wrong secret", stranger(g, "kyd_wrong"), "refused")
		}
		check("deleted")
		other := *g.phone
		other.key = g.computer.key
		g.told("deleted, another key", &other, "refused")
		g.m.exec(t, `UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil)
		check("deleted, then an outage")
		g.poll("active") // KyIdentity restored from a backup
		check("deleted, then listed as active")
		g.purge()
		if n := g.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE org_id=?`, erasedOrg); n != 0 {
			t.Fatalf("%d devices after the purge", n)
		}
		check("purged")
		g.purge()
		g.poll("active")
		check("purged, then listed as active")
		g.m.exec(t, `ALTER TABLE drive_ended_devices RENAME TO unreadable`)
		g.told("the records can't be read", g.phone, "later")
	})
	// KyIdentity's word about a member still arrives, and is not answered with an error, which it would
	// send again: the org takes no more log rows, but the sessions and tokens end.
	for name, word := range map[string]struct {
		event, body string
	}{
		"two-step reset": {"user.mfa_reset", scimBody("fay", true, 2, erasedOrg)},
		"sign in again":  {"user.updated", reasonBody("fay", false, 2, erasedOrg, `"sign_in_again"`)},
	} {
		t.Run(name+" between the deletion and the purge", func(t *testing.T) {
			g := newGoneOrg(t)
			g.poll("deleted")
			g.m.exec(t, `UPDATE drive_devices SET revoked_at=0,wipe=0 WHERE platform='windows'`) // still linked, as on an old server
			if w := hook(t, g.m.srv, word.event, word.body); w.Code != http.StatusOK {
				t.Fatalf("%s: %d %s", word.event, w.Code, w.Body)
			}
			if n := g.m.count(t, `SELECT COUNT(*) FROM sessions WHERE user_id IN (SELECT id FROM users WHERE org_id=?)`, erasedOrg); n != 0 {
				t.Fatalf("%d sessions left", n)
			}
			if n := g.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE org_id=? AND revoked_at=0`, erasedOrg); n != 0 {
				t.Fatalf("%d devices still linked", n)
			}
			g.told(word.event, g.phone, "wipe")
		})
	}
	// Nothing was said about the member; the org list alone tells.
	for _, before := range []string{"active", "suspended"} {
		t.Run("from "+before+" straight to deleted", func(t *testing.T) {
			g := newGoneOrg(t)
			g.poll(before)
			g.poll("deleted")
			g.told("deleted", g.phone, "wipe")
			g.poll("active") // KyIdentity restored from a backup
			g.told("deleted, then listed as active", g.phone, "wipe")
			g.purge()
			g.told("purged", g.phone, "wipe")
			g.told("purged", g.computer, "keep")
		})
	}
	t.Run("only missing from the list", func(t *testing.T) {
		g := newGoneOrg(t)
		g.f.orgs = `{"orgs":[]}`
		if err := api.PollOrgsForTest(g.m.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
		g.purge()
		g.told("missing", g.phone, "served")
	})
}

// A member who deletes their own account: their phones erase at once and for good, whether or not the
// org goes on and whatever the server's removal policy. Their computers are only unlinked.
func TestPhoneOfAnErasedMember(t *testing.T) { // not parallel: newFakeKySignOn
	check := func(g *goneOrg, when string) {
		g.t.Helper()
		g.told(when, g.phone, "wipe")
		g.told(when, g.computer, "keep")
	}
	t.Run("its own notice", func(t *testing.T) {
		g := newGoneOrg(t)
		for k, v := range map[string]string{drive.DeviceWipeDefaultSetting: "false", drive.DeviceWipeLockedSetting: "true"} {
			g.m.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v)
		}
		g.erased()
		check(g, "erased")
		g.m.exec(t, `UPDATE server_settings SET value='1' WHERE key=?`, drive.OrgsFreshUntil)
		check(g, "erased, then an outage")
		g.poll("active")
		check(g, "the org is active")
		g.purge()
		if n := g.m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='fay'`); n != 0 {
			t.Fatal("the account was not erased")
		}
		check(g, "erased for good")
	})
	t.Run("listed", func(t *testing.T) {
		g := newGoneOrg(t)
		g.f.erased = fmt.Sprintf(`{"subjects":[{"sub":"fay","org_id":%q,"revision":5}]}`, erasedOrg)
		g.poll("active")
		check(g, "one poll")
	})
}

// /readyz says that KyIdentity's orgs were not read for five minutes by any replica, and stays
// ready. A single-tenant server has nothing to read.
func TestReadyzTellsOfAFailingSync(t *testing.T) { // not parallel: newFakeKySignOn
	m, _ := multiSSO(t)
	now := time.Now()
	api.SetClockForTest(m.srv, func() time.Time { return now })
	ready := func(when, want string) {
		t.Helper()
		now = now.Add(time.Second)
		if code, body := probe(t, m.srv, "GET", "/readyz"); code != 200 || body != want {
			t.Fatalf("%s: %d %s, want %s", when, code, body, want)
		}
	}
	const well, failing = `{"status":"ready"}`, `{"status":"ready","tenancy_sync":"failing"}`
	m.lastPoll(t, 4*time.Minute)
	ready("4 minutes", well)
	m.lastPoll(t, 6*time.Minute)
	ready("6 minutes", failing)
	if err := api.PollOrgsForTest(m.srv, context.Background()); err != nil {
		t.Fatal(err)
	}
	ready("read again", well)
	m.exec(t, `DELETE FROM server_settings WHERE key=?`, drive.OrgsFreshUntil)
	ready("never read", failing)
	m.srv.Drain()
	if code, body := probe(t, m.srv, "GET", "/readyz"); code != 503 || body != `{"status":"unready"}` {
		t.Fatalf("draining: %d %s", code, body)
	}
}
