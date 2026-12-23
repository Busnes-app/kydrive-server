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
		g.told("a member's erasure arrived first", g.phone, "later")
		g.f.orgFeed = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }
		if err := api.PollOrgsForTest(g.m.srv, t.Context()); err == nil {
			t.Fatal("the poll read nothing and succeeded")
		}
		g.purge()
		g.told("the org list can't be read", g.phone, "later")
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
	// No notice about the member came before the list did, and the org was active until then.
	for _, before := range []string{"active", "suspended"} {
		t.Run("from "+before+" straight to deleted", func(t *testing.T) {
			g := newGoneOrg(t)
			g.poll(before)
			g.f.erased = fmt.Sprintf(`{"subjects":[{"sub":"fay","org_id":%q,"revision":5}]}`, erasedOrg)
			g.poll("deleted")
			g.told("deleted", g.phone, "wipe")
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

// A member who deletes only their own account keeps their files, but the phone hears it once the
// org list, asked for after the erasure, has shown that the org is still there.
func TestPhoneOfAnErasedMember(t *testing.T) { // not parallel: newFakeKySignOn
	t.Run("the org is still there", func(t *testing.T) {
		g := newGoneOrg(t)
		g.erased()
		g.purge()
		g.told("erased", g.phone, "later")
		g.told("erased", g.computer, "keep")
		g.poll("active")
		g.told("the org is active", g.phone, "keep")
		g.purge()
		if n := g.m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='fay'`); n != 0 {
			t.Fatal("the account was not erased")
		}
		g.told("erased for good", g.phone, "keep")
	})
	t.Run("listed by the poll itself", func(t *testing.T) {
		g := newGoneOrg(t)
		g.f.erased = fmt.Sprintf(`{"subjects":[{"sub":"fay","org_id":%q,"revision":5}]}`, erasedOrg)
		g.poll("active")
		g.told("one poll", g.phone, "keep")
	})
	t.Run("while the orgs are being read", func(t *testing.T) {
		g := newGoneOrg(t)
		list := orgList(erasedOrg, "active", 11, `{}`)
		g.f.orgFeed = func(w http.ResponseWriter, _ *http.Request) {
			g.erased() // the answer is from before it
			w.Write([]byte(list))
		}
		if err := api.PollOrgsForTest(g.m.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
		g.purge()
		g.told("an older answer", g.phone, "later")
		g.f.orgFeed, g.rev = nil, 11
		g.poll("deleted")
		g.told("the next one", g.phone, "wipe")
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
