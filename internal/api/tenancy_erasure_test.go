package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// erasedOrg is a registered org with a KyIdentity-style ID, as the erased list carries.
const erasedOrg = "e7a5ed00-0000-4000-8000-000000000001"

func (m *multiAPI) state(t *testing.T, sub string) (s string) {
	t.Helper()
	_ = m.db.QueryRow(`SELECT status||'/'||org_id FROM users WHERE sso_provider='kysignon' AND sso_subject=?`, sub).Scan(&s)
	return s
}

func (m *multiAPI) sessions(t *testing.T, sub string) int {
	return m.count(t, `SELECT COUNT(*) FROM sessions WHERE user_id IN (SELECT id FROM users WHERE sso_subject=?)`, sub)
}

// A multi-tenant KyIdentity's user.deleted disables: the account and its revision stay, so
// an older event cannot bring it back, and a newer one can.
func TestUserDeletedDisablesInMultiTenant(t *testing.T) {
	m, f := multiSSO(t)
	f.org = "org-a"
	if c := sessionCookie(ssoLogin(t, m.srv, f, "dave", "sid-1")); c == nil {
		t.Fatal("sign-in failed")
	}
	if w := hook(t, m.srv, "user.deleted", scimBody("dave", false, 2, "org-a")); w.Code != http.StatusOK || m.state(t, "dave") != "inactive/org-a" || m.sessions(t, "dave") != 0 {
		t.Fatalf("user.deleted: %d %s %q", w.Code, w.Body, m.state(t, "dave"))
	}
	if w := hook(t, m.srv, "user.updated", scimBody("dave", true, 1, "org-a")); w.Code != http.StatusOK || m.state(t, "dave") != "inactive/org-a" {
		t.Fatalf("an older update reactivated: %d %q", w.Code, m.state(t, "dave"))
	}
	if w := hook(t, m.srv, "user.updated", scimBody("dave", true, 3, "org-a")); w.Code != http.StatusOK || m.state(t, "dave") != "active/org-a" {
		t.Fatalf("a newer update did not reactivate: %d %q", w.Code, m.state(t, "dave"))
	}
}

// user.erased is final: the account is disabled, its sessions end, and neither a newer
// update nor a sign-in brings it back. An erased subject never seen is never created.
func TestUserErasedIsFinal(t *testing.T) {
	m, f := multiSSO(t)
	f.org = "org-a"
	if c := sessionCookie(ssoLogin(t, m.srv, f, "dave", "sid-1")); c == nil {
		t.Fatal("sign-in failed")
	}
	erasures := func(sub string) int { return m.count(t, `SELECT COUNT(*) FROM drive_erasures WHERE subject=?`, sub) }
	// Another org cannot erase the account.
	if w := hook(t, m.srv, "user.erased", scimBody("dave", false, 2, "org-b")); w.Code != http.StatusBadRequest || m.state(t, "dave") != "active/org-a" || erasures("dave") != 0 {
		t.Fatalf("erase from org-b: %d %q", w.Code, m.state(t, "dave"))
	}
	for range 2 { // a redelivery changes nothing
		if w := hook(t, m.srv, "user.erased", scimBody("dave", false, 2, "org-a")); w.Code != http.StatusOK || m.state(t, "dave") != "inactive/org-a" || m.sessions(t, "dave") != 0 || erasures("dave") != 1 {
			t.Fatalf("user.erased: %d %s %q", w.Code, w.Body, m.state(t, "dave"))
		}
	}
	if w := hook(t, m.srv, "user.updated", scimBody("dave", true, 9, "org-a")); w.Code != http.StatusOK || m.state(t, "dave") != "inactive/org-a" {
		t.Fatalf("an update reactivated an erased account: %d %q", w.Code, m.state(t, "dave"))
	}
	if w := ssoLogin(t, m.srv, f, "dave", "sid-2"); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
		t.Fatalf("erased account signed in: %d %s", w.Code, w.Body)
	}
	if w := hook(t, m.srv, "user.erased", scimBody("zed", false, 1, "org-a")); w.Code != http.StatusOK || erasures("zed") != 1 {
		t.Fatalf("erase of an unknown subject: %d %s", w.Code, w.Body)
	}
	for _, try := range []func() int{
		func() int { return ssoLogin(t, m.srv, f, "zed", "sid-3").Code },
		func() int { return hook(t, m.srv, "user.created", scimBody("zed", true, 2, "org-a")).Code },
	} {
		if code := try(); m.state(t, "zed") != "" {
			t.Fatalf("an erased subject was provisioned (%d): %q", code, m.state(t, "zed"))
		}
	}
}

// The list of erasures is not what ends an erased person's access: KyIdentity sends user.erased for
// each, and that alone ends their session, computer and service token, with the list unreadable.
// One poll reads the list past its page of 500, too.
func TestErasedPersonLosesAccessAtOnce(t *testing.T) { // not parallel: newFakeKySignOn
	t.Run("its own notice", func(t *testing.T) {
		m, f := multiSSO(t)
		m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
		c := newCredentials(t, m)
		c.work("before")
		f.down = true
		if w := hook(t, m.srv, "user.erased", scimBody("sub-a1", false, 2, "org-a")); w.Code != http.StatusOK {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		for what, got := range c.answers() {
			if strings.HasPrefix(what, "device") {
				unavailable(t, what, got) // a phone hears why only once the org list was read (wipeErased)
			} else if got.Code != http.StatusUnauthorized && !strings.Contains(got.Body.String(), `"authenticated":false`) {
				t.Fatalf("%s: %d %s, want ended", what, got.Code, got.Body)
			}
		}
		if len(f.asked) != 0 {
			t.Fatal("the list was read")
		}
	})
	t.Run("the 501st of the list", func(t *testing.T) {
		m, f := multiSSO(t)
		recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
		f.org = erasedOrg
		cookie := sessionCookie(ssoLogin(t, m.srv, f, "fay", "sid-1"))
		if !signedIn(t, m.srv, cookie) {
			t.Fatal("not signed in")
		}
		f.erasedFeed = func(since, limit int64) string {
			var page []string
			for rev := since + 1; rev <= 501 && int64(len(page)) < limit; rev++ {
				sub := fmt.Sprint("gone-", rev)
				if rev == 501 {
					sub = "fay"
				}
				page = append(page, fmt.Sprintf(`{"sub":%q,"org_id":%q,"revision":%d}`, sub, erasedOrg, rev))
			}
			next := ""
			if int64(len(page)) == limit {
				next = fmt.Sprintf(`,"next":"%d"`, since+limit)
			}
			return `{"subjects":[` + strings.Join(page, ",") + `]` + next + `}`
		}
		if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_erasures`); n != 501 {
			t.Fatalf("%d erasures after one poll, want 501", n)
		}
		if signedIn(t, m.srv, cookie) {
			t.Fatal("still signed in")
		}
	})
}

// The poll reads KyIdentity's erased list before the orgs, applies each entry, and resumes
// after the last revision. An entry naming an account in another org is not applied, and a
// failed read stops the poll before the orgs.
func TestErasedListIsApplied(t *testing.T) {
	m, f := multiSSO(t)
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	for _, u := range [][2]string{{"fay", erasedOrg}, {"gus", "org-a"}} {
		if w := hook(t, m.srv, "user.created", scimBody(u[0], true, 1, u[1])); w.Code != http.StatusOK {
			t.Fatalf("create %s: %d %s", u[0], w.Code, w.Body)
		}
	}
	entry := func(sub string, rev int) string {
		return fmt.Sprintf(`{"sub":%q,"org_id":%q,"revision":%d}`, sub, erasedOrg, rev)
	}
	f.erased = `{"subjects":[` + entry("fay", 5) + `,` + entry("gus", 6) + `,` + entry("hal", 7) + `]}`
	ctx := context.Background()
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil {
		t.Fatal(err)
	}
	if m.state(t, "fay") != "inactive/"+erasedOrg || m.state(t, "gus") != "active/org-a" {
		t.Fatalf("after the poll: fay %q, gus %q", m.state(t, "fay"), m.state(t, "gus"))
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_erasures WHERE subject IN ('fay','hal')`); n != 2 || m.count(t, `SELECT COUNT(*) FROM drive_erasures`) != 2 {
		t.Fatalf("erasures recorded: %d", n)
	}
	if v, err := m.st.Settings().GetSetting(ctx, store.ErasedSince); err != nil || v != "7" {
		t.Fatalf("erased_since %q, %v", v, err)
	}
	f.erased = `{"subjects":[]}`
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil || f.asked[len(f.asked)-1] != "7" {
		t.Fatalf("second read asked since %v: %v", f.asked, err)
	}
	f.down = true
	polls := f.polls
	if err := api.PollOrgsForTest(m.srv, ctx); err == nil || f.polls != polls {
		t.Fatalf("a failed erased read still polled the orgs: %v, %d polls", err, f.polls-polls)
	}
}

// An applied erasure deletes the account, and a restore from before it erases it again: the
// reset makes the next poll read the erased list from the start.
func TestRestoreReplaysErasures(t *testing.T) {
	m, f := multiSSO(t)
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	create := func() {
		t.Helper()
		if w := hook(t, m.srv, "user.created", scimBody("fay", true, 1, erasedOrg)); w.Code != http.StatusOK {
			t.Fatalf("create fay: %d %s", w.Code, w.Body)
		}
	}
	create()
	f.erased = fmt.Sprintf(`{"subjects":[{"sub":"fay","org_id":%q,"revision":5}]}`, erasedOrg)
	ctx := context.Background()
	erase := func(what string) {
		t.Helper()
		if err := api.PollOrgsForTest(m.srv, ctx); err != nil {
			t.Fatal(err)
		}
		api.PurgeLifecycleForTest(m.srv, ctx)
		if s := m.state(t, "fay"); s != "" {
			t.Fatalf("%s: fay is %q", what, s)
		}
	}
	erase("first erasure")
	// The restored database predates the erasure: the account is back and the record is not.
	if _, err := m.db.Exec(`DELETE FROM drive_erasures WHERE subject='fay'`); err != nil {
		t.Fatal(err)
	}
	create()
	if err := m.st.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	asked := len(f.asked)
	erase("after the restore")
	// It reads from the start, then on to the head.
	if f.asked[asked] != "0" || f.asked[len(f.asked)-1] != "5" {
		t.Fatalf("the read after the restore asked since %v", f.asked)
	}
}

// A restored cell reads KyIdentity's erasures from the start, and serves no customer org until
// it has replayed every one, past the client's page cap (100 pages of 500): here the feed holds
// more than 50,000 entries, the erasure of a member comes after the cap, and the read past the
// cap fails once. The org stays unserved, and the member active only on the unserved mirror,
// until a poll reaches the feed's head.
func TestRestoredCellServesNoOrgUntilTheReplayIsComplete(t *testing.T) {
	m, f := multiSSO(t)
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	if w := hook(t, m.srv, "user.created", scimBody("fay", true, 1, erasedOrg)); w.Code != http.StatusOK {
		t.Fatalf("create fay: %d %s", w.Code, w.Body)
	}
	ctx := context.Background()
	const total = 50_500
	var failPastCap atomic.Bool
	failPastCap.Store(true)
	f.erasedFeed = func(since, limit int64) string {
		if since >= 50_000 && failPastCap.Load() {
			f.down = true
		}
		var b strings.Builder
		b.WriteString(`{"subjects":[`)
		last := min(since+limit, total)
		for rev := since + 1; rev <= last; rev++ {
			sub := "gone"
			if rev == total {
				sub = "fay"
			}
			if rev > since+1 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"sub":%q,"org_id":%q,"revision":%d}`, sub, erasedOrg, rev)
		}
		b.WriteString(`]`)
		if last < total {
			fmt.Fprintf(&b, `,"next":"%d"`, last)
		}
		b.WriteString(`}`)
		return b.String()
	}
	if err := m.st.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	served := func() bool {
		t.Helper()
		_, active, err := m.st.Drive().OrgActive(ctx, erasedOrg)
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	if err := api.PollOrgsForTest(m.srv, ctx); err == nil {
		t.Fatal("a poll that could not read past the page cap succeeded")
	}
	if served() || m.state(t, "fay") != "active/"+erasedOrg {
		t.Fatalf("the org was served before the replay finished (fay %q)", m.state(t, "fay"))
	}
	// A restart mid-replay: the replay state is durable, so the new server keeps the org
	// unserved and goes on from the saved progress.
	m.srv = api.NewServer(m.cfg, m.st)
	if m.count(t, `SELECT COUNT(*) FROM server_settings WHERE key='restore_replay'`) != 1 || served() {
		t.Fatal("the replay state did not survive a restart")
	}
	if v, err := m.st.Settings().GetSetting(ctx, store.ErasedSince); err != nil || v != "50000" {
		t.Fatalf("replay progress not saved: %q %v", v, err)
	}
	f.down = false
	failPastCap.Store(false)
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil {
		t.Fatal(err)
	}
	if !served() || m.state(t, "fay") != "inactive/"+erasedOrg || m.count(t, `SELECT COUNT(*) FROM server_settings WHERE key='restore_replay'`) != 0 {
		t.Fatalf("after the replay: served %t, fay %q", served(), m.state(t, "fay"))
	}
}

// A live cell (no restore replay) keeps serving through a slow or failing KyIdentity feed:
// each routine poll applies what it reads and renews the org mirror's freshness, and a poll
// that fails leaves the freshness it had. Here the erased feed holds more than one read's worth
// (the client's page cap) and the read past it fails.
func TestLiveCellKeepsServingThroughAFailingFeed(t *testing.T) {
	m, f := multiSSO(t)
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	ctx := context.Background()
	const total = 50_500
	f.erasedFeed = func(since, limit int64) string {
		if since >= 50_000 {
			f.down = true // the tail fails
		}
		var b strings.Builder
		b.WriteString(`{"subjects":[`)
		last := min(since+limit, total)
		for rev := since + 1; rev <= last; rev++ {
			if rev > since+1 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"sub":"gone","org_id":%q,"revision":%d}`, erasedOrg, rev)
		}
		b.WriteString(`]`)
		if last < total {
			fmt.Fprintf(&b, `,"next":"%d"`, last)
		}
		b.WriteString(`}`)
		return b.String()
	}
	// The mirror is about to expire.
	if _, err := m.db.Exec(`UPDATE server_settings SET value=? WHERE key='orgs_fresh_until'`, strconv.FormatInt(time.Now().Add(5*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	freshFor := func() time.Duration {
		t.Helper()
		v, err := m.st.Settings().GetSetting(ctx, "orgs_fresh_until")
		if err != nil {
			t.Fatal(err)
		}
		unix, _ := strconv.ParseInt(v, 10, 64)
		return time.Until(time.Unix(unix, 0))
	}
	served := func() bool {
		t.Helper()
		_, active, err := m.st.Drive().OrgActive(ctx, erasedOrg)
		if err != nil {
			t.Fatal(err)
		}
		return active
	}
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil {
		t.Fatal("a routine poll that read up to the page cap:", err)
	}
	if !served() || freshFor() < 30*time.Minute {
		t.Fatalf("a routine poll did not renew the mirror: served %t, fresh for %s", served(), freshFor())
	}
	before := freshFor()
	if err := api.PollOrgsForTest(m.srv, ctx); err == nil {
		t.Fatal("a poll whose read failed succeeded")
	}
	if !served() || freshFor() > before {
		t.Fatalf("a failed poll took the cell out of service or renewed it: served %t", served())
	}
}

// A routine poll reads the org feed to its head, past the client's cap of 100 pages, before the
// mirror counts as fresh; what it read is kept when the rest fails.
func TestRoutinePollReadsTheOrgFeedToItsHead(t *testing.T) {
	m, f := multiSSO(t)
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	ctx := context.Background()
	const first, last = 1001, 1120 // one org a page; the last page suspends erasedOrg
	down := true
	f.orgFeed = func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
		if since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64); after == 0 {
			after = max(since, first-1)
		}
		rev, id, status := after+1, fmt.Sprintf("org-%d", after+1), "active"
		if down && rev > first+100 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		next := fmt.Sprint(rev)
		if rev >= last {
			id, status, next = erasedOrg, "suspended", ""
		}
		if rev > last {
			_, _ = w.Write([]byte(`{"orgs":[]}`))
			return
		}
		fmt.Fprintf(w, `{"orgs":[{"id":%q,"status":%q,"revision":%d,"enabled":true,"quotas":{}}],"next":%q}`, id, status, rev, next)
	}
	m.exec(t, `UPDATE server_settings SET value='1' WHERE key='orgs_fresh_until'`)
	fresh := func() bool {
		return m.count(t, `SELECT COUNT(*) FROM server_settings WHERE key='orgs_fresh_until' AND CAST(value AS BIGINT)>?`, time.Now().Unix()) == 1
	}
	if err := api.PollOrgsForTest(m.srv, ctx); err == nil || fresh() || m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-1100'`) != 1 {
		t.Fatalf("the tail fails: %v, fresh %t", err, fresh())
	}
	down = false
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil || !fresh() {
		t.Fatalf("the rest: %v, fresh %t", err, fresh())
	}
	// And all of it in one poll.
	m.exec(t, `UPDATE server_settings SET value='1000' WHERE key='orgs_since'`)
	m.exec(t, `UPDATE drive_orgs SET status='active',revision=1 WHERE id=?`, erasedOrg)
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil || m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id=? AND status='suspended'`, erasedOrg) != 1 {
		t.Fatalf("a suspension past the page cap was not read: %v", err)
	}
}

// While a bulk restore holds the fence, a poll closes every account its batch erases, not
// just the first, records none of the erasures and keeps the feed's cursor. An active
// directory update cannot reopen a held account; once the fence lifts, the next poll records
// the erasures and the hold goes.
func TestFencedErasuresHoldEveryAccountClosed(t *testing.T) {
	m, f := multiSSO(t)
	recordOrgs(t, m.st.Drive(), m.db, erasedOrg)
	for _, u := range []string{"fay", "gus"} {
		if w := hook(t, m.srv, "user.created", scimBody(u, true, 1, erasedOrg)); w.Code != http.StatusOK {
			t.Fatalf("create %s: %d %s", u, w.Code, w.Body)
		}
	}
	ctx := context.Background()
	fence := drive.RestoreFence{Holder: "restore-1", Expires: time.Now().Add(time.Hour)}.String()
	if _, err := m.db.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)`, drive.RestoreFenceSetting, fence); err != nil {
		t.Fatal(err)
	}
	f.erased = fmt.Sprintf(`{"subjects":[{"sub":"fay","org_id":%q,"revision":5},{"sub":"gus","org_id":%q,"revision":6}]}`, erasedOrg, erasedOrg)
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil {
		t.Fatal(err)
	}
	if m.state(t, "fay") != "inactive/"+erasedOrg || m.state(t, "gus") != "inactive/"+erasedOrg {
		t.Fatalf("a held erasure left an account open: fay %q, gus %q", m.state(t, "fay"), m.state(t, "gus"))
	}
	if _, err := m.st.Settings().GetSetting(ctx, store.ErasedSince); !errors.Is(err, store.ErrNotFound) || m.count(t, `SELECT COUNT(*) FROM drive_erasures`) != 0 {
		t.Fatal("a held erasure was recorded, or the cursor moved past it")
	}
	if w := hook(t, m.srv, "user.updated", scimBody("gus", true, 9, erasedOrg)); m.state(t, "gus") != "inactive/"+erasedOrg {
		t.Fatalf("an active directory update reopened a held account: %d %q", w.Code, m.state(t, "gus"))
	}
	if _, err := m.db.Exec(`DELETE FROM server_settings WHERE key=?`, drive.RestoreFenceSetting); err != nil {
		t.Fatal(err)
	}
	if err := api.PollOrgsForTest(m.srv, ctx); err != nil {
		t.Fatal(err)
	}
	if m.count(t, `SELECT COUNT(*) FROM drive_erasures WHERE subject IN ('fay','gus')`) != 2 || m.count(t, `SELECT COUNT(*) FROM server_settings WHERE key LIKE 'held_erasure:%'`) != 0 {
		t.Fatal("the erasures were not recorded once the fence lifted, or a hold stayed")
	}
}
