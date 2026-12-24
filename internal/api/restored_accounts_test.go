package api_test

import (
	"bytes"
	"fmt"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// restored fences the database as after a restore from a backup of this moment, starts a new server on it
// and has that read KyIdentity's lists from the start.
func (g *goneOrg) restored() {
	g.t.Helper()
	if err := g.m.st.ResetAfterRestore(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
	st, err := store.Open(g.t.Context(), g.m.cfg.Database, g.m.cfg.Security.EncryptionKey)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = st.Close() })
	g.m.st, g.m.srv = st, api.NewServer(g.m.cfg, st)
	g.t.Cleanup(g.m.srv.Close)
	g.poll("active")
}

// says delivers KyIdentity's signed notice about the member.
func (g *goneOrg) says(active bool, rev int, reason string) {
	g.t.Helper()
	body := scimBody("fay", active, rev, erasedOrg)
	if reason != "" {
		body = reasonBody("fay", active, rev, erasedOrg, `"`+reason+`"`)
	}
	if w := hook(g.t, g.m.srv, "user.updated", body); w.Code != http.StatusOK {
		g.t.Fatalf("user.updated at %d: %d %s", rev, w.Code, w.Body)
	}
}

// after moves the clock and cleans up as every hour. The poll's freshness goes by the database's clock.
func (g *goneOrg) after(days int) {
	g.t.Helper()
	now := time.Now().AddDate(0, 0, days)
	clock := func() time.Time { return now }
	api.SetClockForTest(g.m.srv, clock)
	g.phone.now, g.computer.now = clock, clock
	if err := g.m.st.Drive().PruneDevices(g.t.Context(), now); err != nil {
		g.t.Fatal(err)
	}
}

// After a restore a linked device, and one that wipes because its account was disabled, hear "try again"
// until KyIdentity has sent the account; whatever it says then, or that it never does, is an answer.
func TestDevicesWaitForTheAccountAfterARestore(t *testing.T) { // not parallel: newFakeKySignOn
	type step func(*goneOrg)
	says := func(active bool, rev int, reason string) step {
		return func(g *goneOrg) { g.says(active, rev, reason) }
	}
	signIn := func(g *goneOrg) {
		if sessionCookie(ssoLogin(g.t, g.m.srv, g.f, "fay", "sid-2")) == nil {
			g.t.Fatal("sign-in failed")
		}
	}
	orgIs := func(status string) step { return func(g *goneOrg) { g.poll(status) } }
	erased := func(g *goneOrg) { g.erased() }
	never := func(g *goneOrg) { g.after(31) }
	late := func(g *goneOrg) { g.after(29) }
	disabled := says(false, 5, "")
	for _, before := range []struct {
		name  string
		steps []step
		cases map[string]struct {
			steps           []step
			phone, computer string
		}
	}{
		{"linked", []step{says(true, 5, "")}, map[string]struct {
			steps           []step
			phone, computer string
		}{
			"nothing sent":                   {nil, "later", "later"},
			"sent, unchanged":                {[]step{says(true, 5, "")}, "refused", "refused"},
			"sent, changed":                  {[]step{says(true, 6, "")}, "refused", "refused"},
			"an older notice":                {[]step{says(true, 4, "")}, "later", "later"},
			"disabled since":                 {[]step{says(false, 6, "")}, "wipe", "wipe"},
			"disabled since, said twice":     {[]step{says(false, 6, ""), says(false, 6, "")}, "wipe", "wipe"},
			"disabled at the same revision":  {[]step{says(false, 5, "")}, "wipe", "wipe"},
			"asked to sign in again":         {[]step{says(false, 6, "sign_in_again")}, "refused", "refused"},
			"the app is off":                 {[]step{says(false, 6, "org_not_active")}, "later", "later"},
			"the app is off, then on":        {[]step{says(false, 6, "org_not_active"), says(true, 7, "")}, "refused", "refused"},
			"the app is off, then disabled":  {[]step{says(false, 6, "org_not_active"), says(false, 7, "")}, "wipe", "wipe"},
			"signed in":                      {[]step{signIn}, "later", "later"},
			"signed in, disabled":            {[]step{signIn, says(false, 6, "")}, "wipe", "wipe"},
			"erased":                         {[]step{erased}, "wipe", "keep"},
			"erased, then sent as it was":    {[]step{erased, says(true, 5, "")}, "wipe", "keep"},
			"sent as it was, then erased":    {[]step{says(true, 5, ""), erased}, "wipe", "keep"},
			"the organization is stopped":    {[]step{orgIs("suspended")}, "later", "later"},
			"the organization is deleted":    {[]step{orgIs("deleted")}, "wipe", "keep"},
			"sent, the organization deleted": {[]step{says(true, 5, ""), orgIs("deleted")}, "wipe", "keep"},
			"never sent":                     {[]step{never}, "refused", "refused"},
			"never sent, then disabled":      {[]step{never, says(false, 6, "")}, "wipe", "wipe"},
		}},
		{"disabled", []step{disabled}, map[string]struct {
			steps           []step
			phone, computer string
		}{
			"nothing sent":                {nil, "later", "later"},
			"sent, unchanged":             {[]step{disabled}, "wipe", "wipe"},
			"disabled again since":        {[]step{says(false, 7, "")}, "wipe", "wipe"},
			"active since":                {[]step{says(true, 6, "")}, "keep", "keep"},
			"sent, then active":           {[]step{disabled, says(true, 6, "")}, "keep", "keep"},
			"active, then disabled":       {[]step{says(true, 6, ""), says(false, 7, "")}, "wipe", "wipe"},
			"asked to sign in again":      {[]step{says(false, 6, "sign_in_again")}, "keep", "keep"},
			"the app is off":              {[]step{says(false, 6, "org_not_active")}, "later", "later"},
			"erased":                      {[]step{erased}, "wipe", "keep"},
			"sent, then erased":           {[]step{disabled, erased}, "wipe", "wipe"},
			"the organization is deleted": {[]step{orgIs("deleted")}, "wipe", "keep"},
			// Only the backup says that it is disabled, and an erase can't be undone.
			"never sent":                   {[]step{never}, "refused", "refused"},
			"the app is off, never sent":   {[]step{says(false, 6, "org_not_active"), never}, "refused", "refused"},
			"never sent, then as it was":   {[]step{never, disabled}, "wipe", "wipe"},
			"never sent, then disabled":    {[]step{never, says(false, 7, "")}, "wipe", "wipe"},
			"never sent, then active":      {[]step{never, says(true, 6, "")}, "refused", "refused"},
			"never sent, then erased":      {[]step{never, erased}, "wipe", "keep"},
			"sent as it was after 29 days": {[]step{late, disabled, never}, "wipe", "wipe"},
			"disabled again after 29 days": {[]step{late, says(false, 7, ""), never}, "wipe", "wipe"},
			"active after 29 days":         {[]step{late, says(true, 6, ""), never}, "keep", "keep"},
		}},
	} {
		for name, c := range before.cases {
			t.Run(before.name+", "+name, func(t *testing.T) {
				g := newGoneOrg(t)
				for _, s := range before.steps {
					s(g)
				}
				g.restored()
				for _, s := range c.steps {
					s(g)
				}
				g.told(name, g.phone, c.phone)
				g.told(name, g.computer, c.computer)
			})
		}
	}
}

// A wipe that somebody had only asked for before the backup can be confirmed at once, also while the
// device itself still hears "try again".
func TestQueuedWipeIsConfirmedAfterARestore(t *testing.T) { // not parallel: newFakeKySignOn
	for _, wasDisabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled meanwhile %v", wasDisabled), func(t *testing.T) {
			g := newGoneOrg(t)
			user := g.str(`SELECT id FROM users WHERE sso_subject='fay'`)
			phone := g.str(`SELECT id FROM drive_devices WHERE platform='android'`)
			if err := g.m.st.Drive().RevokeDevice(t.Context(), user, phone, false, true); err != nil {
				t.Fatal(err)
			}
			if wasDisabled {
				g.says(false, 5, "")
				g.says(true, 6, "")
			}
			g.restored()
			if got := serve(g.m.srv, g.phone.request(http.MethodGet, phoneRoutes[0], nil)); !wasDisabled && !strings.Contains(got.Body.String(), "device_wipe_pending") {
				t.Fatalf("before: %d %s", got.Code, got.Body)
			} else if wasDisabled {
				g.told("before", g.phone, "later")
			}
			cookie := sessionCookie(ssoLogin(t, g.m.srv, g.f, "fay", "sid-2"))
			if got := send(t, g.m.srv, "GET", "/api/devices/pending-wipes", "", cookie, ""); !strings.Contains(got.Body.String(), phone) {
				t.Fatalf("not listed: %d %s", got.Code, got.Body)
			}
			stepUpSession(t, g.m.st, cookie, "wipe:"+phone)
			if got := send(t, g.m.srv, "POST", "/api/devices/"+phone+"/wipe", "{}", cookie, ""); got.Code != http.StatusOK {
				t.Fatalf("confirm: %d %s", got.Code, got.Body)
			}
			g.told("confirmed", g.phone, "wipe")
			g.says(true, 6, "")
			g.told("confirmed, then sent", g.phone, "wipe")
		})
	}
}

func (g *goneOrg) str(q string, args ...any) (s string) {
	g.t.Helper()
	if err := g.m.db.QueryRow(q, args...).Scan(&s); err != nil {
		g.t.Fatal(q, err)
	}
	return s
}

// The server says every hour, from six hours after a restore, how many accounts KyIdentity has not sent;
// not those it has turned the app off for.
func TestAlertWhileAccountsWait(t *testing.T) { // not parallel: newFakeKySignOn, the log
	g := newGoneOrg(t)
	for i, sub := range []string{"gil", "hal"} {
		if w := hook(t, g.m.srv, "user.created", scimBody(sub, true, i+1, erasedOrg)); w.Code != http.StatusOK {
			t.Fatal(w.Code)
		}
	}
	var last time.Time
	alert := func(after time.Duration) string {
		t.Helper()
		var out bytes.Buffer
		now := time.Now().Add(after)
		api.SetClockForTest(g.m.srv, func() time.Time { return now })
		defer log.SetOutput(log.Writer())
		log.SetOutput(&out)
		api.AlertUnreadForTest(g.m.srv, t.Context(), &last)
		return out.String()
	}
	if got := alert(100 * time.Hour); got != "" {
		t.Fatalf("without a restore: %s", got)
	}
	g.restored()
	if w := hook(t, g.m.srv, "user.updated", reasonBody("gil", false, 2, erasedOrg, `"org_not_active"`)); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	last = time.Time{}
	for _, c := range []struct {
		after time.Duration
		want  bool
	}{{5 * time.Hour, false}, {6*time.Hour + time.Minute, true}, {7 * time.Hour, false}, {7*time.Hour + 2*time.Minute, true}} {
		if got := alert(c.after); strings.Contains(got, "ALERT restore: KyIdentity has not sent 2 accounts since the restore at ") != c.want {
			t.Fatalf("after %s: %q, want an alert: %v", c.after, got, c.want)
		}
	}
	g.says(true, 1, "")
	if w := hook(t, g.m.srv, "user.updated", scimBody("hal", true, 2, erasedOrg)); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if got := alert(20 * time.Hour); got != "" {
		t.Fatalf("all sent: %s", got)
	}
}
