package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

const webhookSecret = "hook-secret-16-bytes"

// multiSSO is the multi-tenant server signed on to a fake multi-tenant KyIdentity. Auto-
// provisioning is left off: multi-tenant mode forces it.
func multiSSO(t *testing.T) (*multiAPI, *fakeKySignOn) {
	t.Helper()
	return multiSSOWith(t, setupMultiServer(t))
}

func multiSSOWith(t *testing.T, m *multiAPI) (*multiAPI, *fakeKySignOn) {
	t.Helper()
	f := newFakeKySignOn(t)
	f.orgs = `{"orgs":[]}`
	m.cfg.SSO.KySignOnIssuer, m.cfg.SSO.KySignOnClientID, m.cfg.SSO.KySignOnSecret = f.issuer, "client", "secret"
	m.cfg.SSO.KySignOnHMACSecret, m.cfg.SSO.AutoProvision = webhookSecret, false
	m.srv = api.NewServer(m.cfg, m.st)
	return m, f
}

func (m *multiAPI) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := m.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (m *multiAPI) mismatches(t *testing.T, entry string) int {
	return m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='tenancy.org_mismatch' AND details=?`, "entry="+entry)
}

// orgList is a /api/suite/orgs page listing one org.
func orgList(id, status string, rev int64, quotas string) string {
	return fmt.Sprintf(`{"orgs":[{"id":%q,"status":%q,"revision":%d,"enabled":true,"quotas":%s}]}`, id, status, rev, quotas)
}

func TestMultiTenantSignInBindsTheOrg(t *testing.T) {
	m, f := multiSSO(t)
	accounts := func(sub string) int {
		return m.count(t, `SELECT COUNT(*) FROM users WHERE sso_provider='kysignon' AND sso_subject=?`, sub)
	}

	// No org_id: refused before any lookup, and nothing created.
	if w := ssoLogin(t, m.srv, f, "carol", "sid-1"); w.Code != http.StatusForbidden || sessionCookie(w) != nil || accounts("carol") != 0 {
		t.Fatalf("no org_id: %d %s", w.Code, w.Body)
	}
	// An org the poll does not list, or lists as suspended, signs nobody in or up.
	f.org = "org-c"
	if w := ssoLogin(t, m.srv, f, "carol", "sid-2"); w.Code != http.StatusForbidden || accounts("carol") != 0 || f.polls != 1 {
		t.Fatalf("unknown org: %d %s, %d polls", w.Code, w.Body, f.polls)
	}
	f.orgs = orgList("org-c", "suspended", 3, `{}`)
	if w := ssoLogin(t, m.srv, f, "carol", "sid-3"); w.Code != http.StatusForbidden || accounts("carol") != 0 {
		t.Fatalf("suspended org: %d %s", w.Code, w.Body)
	}
	// A new org is registered by the poll the sign-in makes, and the account created in it,
	// with auto-provisioning off in the configuration.
	f.orgs = orgList("org-c", "active", 4, `{"storage_bytes":1000}`)
	// The suspended row is known, so the sign-in does not poll; the background poll applies it.
	if w := ssoLogin(t, m.srv, f, "carol", "sid-4"); w.Code != http.StatusForbidden {
		t.Fatalf("known suspended org: %d %s", w.Code, w.Body)
	}
	if err := api.PollOrgsForTest(m.srv, context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-c' AND status='active' AND storage_bytes=1000 AND revision=4`); n != 1 {
		t.Fatal("poll did not apply org-c")
	}
	polls := f.polls
	carol := sessionCookie(ssoLogin(t, m.srv, f, "carol", "sid-5"))
	if carol == nil || !signedIn(t, m.srv, carol) || f.polls != polls {
		t.Fatalf("active org sign-in: %v, %d polls", carol, f.polls-polls)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='carol' AND org_id='org-c' AND role='user'`); n != 1 {
		t.Fatal("account not created in the token's org")
	}
	// A known subject arriving with another org is refused and audited.
	f.org = "org-b"
	if w := ssoLogin(t, m.srv, f, "carol", "sid-6"); w.Code != http.StatusForbidden || sessionCookie(w) != nil || m.mismatches(t, "sign-in") != 1 {
		t.Fatalf("other org: %d %s", w.Code, w.Body)
	}
}

func TestMultiTenantStepUpChecksTheOrg(t *testing.T) {
	m, f := multiSSO(t)
	f.org = "org-a"
	alice := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-1"))
	if alice == nil {
		t.Fatal("no session")
	}
	stepUp := func(claims map[string]any) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/login?step_up=1&return=/", nil)
		req.AddCookie(alice)
		w := httptest.NewRecorder()
		m.srv.ServeHTTP(w, req)
		loc, err := url.Parse(w.Header().Get("Location"))
		// A hosted install asks KyIdentity for the second factor; a self-hosted one does not.
		if w.Code != http.StatusFound || err != nil || loc.Query().Get("acr_values") != "urn:kysignon:acr:mfa" {
			t.Fatalf("step-up redirect: %d %s", w.Code, w.Header().Get("Location"))
		}
		claims["nonce"], claims["sub"], claims["sid"], claims["auth_time"] = loc.Query().Get("nonce"), "alice", "sid-1", time.Now().Unix()
		f.idToken = f.sign(t, "", claims)
		req = httptest.NewRequest(http.MethodGet, "/api/sso/kysignon/callback?code=c&state="+loc.Query().Get("state"), nil)
		for _, c := range w.Result().Cookies() {
			req.AddCookie(c)
		}
		req.AddCookie(alice)
		w = httptest.NewRecorder()
		m.srv.ServeHTTP(w, req)
		return w.Code
	}
	if code := stepUp(map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("step-up without org_id: %d", code)
	}
	if code := stepUp(map[string]any{"org_id": "org-b"}); code != http.StatusForbidden || m.mismatches(t, "step-up") != 2 {
		t.Fatalf("step-up with another org: %d", code)
	}
	if code := stepUp(map[string]any{"org_id": "org-a", "export_only": true}); code != http.StatusForbidden {
		t.Fatalf("export-only claim stepped up: %d", code)
	}
	// A fresh sign-in is not enough on a hosted install: it needs a second factor.
	for name, c := range map[string]map[string]any{
		"no acr or amr":     {},
		"password only":     {"acr": "urn:kysignon:acr:password", "amr": []string{"pwd"}},
		"mfa without otp":   {"acr": "urn:kysignon:acr:mfa", "amr": []string{"pwd", "mfa"}},
		"recovery code":     {"acr": "urn:kysignon:acr:mfa", "amr": []string{"pwd", "mfa", "otp", "urn:kysignon:amr:recovery"}},
		"mfa acr, no mfa":   {"acr": "urn:kysignon:acr:mfa", "amr": []string{"pwd", "otp"}},
		"factor, wrong acr": {"acr": "urn:kysignon:acr:password", "amr": []string{"pwd", "mfa", "otp"}},
	} {
		c["org_id"] = "org-a"
		if code := stepUp(c); code != http.StatusForbidden {
			t.Fatalf("%s stepped up: %d", name, code)
		}
	}
	if code := stepUp(map[string]any{"org_id": "org-a", "acr": "urn:kysignon:acr:mfa", "amr": []string{"pwd", "mfa", "otp"}}); code != http.StatusFound {
		t.Fatalf("step-up in the account's org: %d", code)
	}
}

func TestMultiTenantLogoutNeedsTheOrg(t *testing.T) {
	m, f := multiSSO(t)
	f.org = "org-a"
	s1 := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-1"))
	s2 := sessionCookie(ssoLogin(t, m.srv, f, "alice", "sid-2"))
	f.org = ""
	if w := postLogout(m.srv, f.logoutToken(t, "alice", "sid-1")); w.Code != http.StatusBadRequest || !signedIn(t, m.srv, s1) {
		t.Fatalf("logout without org_id: %d", w.Code)
	}
	f.org = "org-a"
	if w := postLogout(m.srv, f.logoutToken(t, "alice", "sid-1")); w.Code != http.StatusOK || signedIn(t, m.srv, s1) || !signedIn(t, m.srv, s2) {
		t.Fatalf("logout in the org: %d", w.Code)
	}
	// A subject-wide logout naming another org still ends the sessions, and is audited.
	f.org = "org-b"
	if w := postLogout(m.srv, f.logoutToken(t, "alice", "")); w.Code != http.StatusOK || signedIn(t, m.srv, s2) || m.mismatches(t, "logout") != 1 {
		t.Fatalf("logout naming another org: %d", w.Code)
	}
}

// hook posts a signed suite webhook event.
func hook(t *testing.T, srv *api.Server, event, body string) *httptest.ResponseRecorder {
	t.Helper()
	return hookIn(context.Background(), t, srv, event, body)
}

func hookIn(ctx context.Context, t *testing.T, srv *api.Server, event, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/sso/kysignon/sync", strings.NewReader(body))
	h, err := syncauth.Sign([]byte(webhookSecret), time.Now(), event, "evt-"+crypto.RandomHex(4), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	h.Apply(req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// scimBody is a suite webhook user at revision rev, with org_id when org is not "".
func scimBody(sub string, active bool, rev int, org string) string {
	extra := ""
	if org != "" {
		extra = fmt.Sprintf(`,"org_id":%q`, org)
	}
	return fmt.Sprintf(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"id":%q,"userName":%q,"active":%t,"meta":{"version":"W/\"%d\""}%s}`, sub, sub, active, rev, extra)
}

func TestMultiTenantWebhookBindsTheOrg(t *testing.T) {
	m, _ := multiSSO(t)
	status := func(sub string) (s string) {
		_ = m.db.QueryRow(`SELECT status||'/'||org_id FROM users WHERE sso_subject=?`, sub).Scan(&s)
		return s
	}
	if w := hook(t, m.srv, "user.created", scimBody("dave", true, 1, "")); w.Code != http.StatusBadRequest || status("dave") != "" {
		t.Fatalf("no org_id: %d %s", w.Code, w.Body)
	}
	if w := hook(t, m.srv, "user.created", scimBody("dave", true, 1, "org-a")); w.Code != http.StatusOK || status("dave") != "active/org-a" {
		t.Fatalf("create in org-a: %d %s %q", w.Code, w.Body, status("dave"))
	}
	// Another org may neither change nor delete the account.
	for i, event := range []string{"user.updated", "user.deleted"} {
		if w := hook(t, m.srv, event, scimBody("dave", false, 2+i, "org-b")); w.Code != http.StatusBadRequest || status("dave") != "active/org-a" || m.mismatches(t, "webhook") != i+1 {
			t.Fatalf("%s from org-b: %d %s %q", event, w.Code, w.Body, status("dave"))
		}
	}
	if w := hook(t, m.srv, "user.updated", scimBody("dave", false, 4, "org-a")); w.Code != http.StatusOK || status("dave") != "inactive/org-a" {
		t.Fatalf("update in org-a: %d %s", w.Code, w.Body)
	}
}

// KyIdentity can name an org before the poll lists it. The webhook then reads the orgs itself, once
// for many people, and answers 503 while the org is unknown: KyIdentity sends the event again after
// that, and holds the person's updates, a removal included, after a 500.
func TestWebhookNamesAnUnknownOrg(t *testing.T) {
	m, f := multiSSO(t)
	clock := time.Now()
	api.SetClockForTest(m.srv, func() time.Time { return clock })
	send := func(when, event, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := hook(t, m.srv, event, body)
		if w.Code != want {
			t.Fatalf("%s: %d %s, want %d", when, w.Code, w.Body, want)
		}
		return w
	}
	status := func(sub, want string) {
		t.Helper()
		got := "none"
		if err := m.db.QueryRow(`SELECT status||'/'||org_id FROM users WHERE sso_subject=?`, sub).Scan(&got); err != nil && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s is %s, want %s", sub, got, want)
		}
	}
	for i, sub := range []string{"dave", "erin"} {
		w := send("unknown org", "user.created", scimBody(sub, true, 1, "org-new"), http.StatusServiceUnavailable)
		if after, _ := strconv.Atoi(w.Header().Get("Retry-After")); after <= 60 {
			t.Fatalf("Retry-After %q does not cover the poll", w.Header().Get("Retry-After"))
		}
		if f.polls != 1 {
			t.Fatalf("%d polls for %d people", f.polls, i+1)
		}
		status(sub, "none")
	}

	// The poll lists it: what is sent again applies. A new org is read at once.
	f.orgs = orgList("org-new", "active", 5, `{}`)
	clock = clock.Add(11 * time.Second)
	send("the org is known", "user.created", scimBody("dave", true, 1, "org-new"), http.StatusOK)
	status("dave", "active/org-new")
	send("the org was read", "user.created", scimBody("erin", true, 1, "org-new"), http.StatusOK)
	if f.polls != 2 {
		t.Fatalf("%d polls", f.polls)
	}

	// Disabled before the create was applied: nothing local. The org is not read for that.
	send("disabled first", "user.updated", scimBody("frank", false, 2, "org-later"), http.StatusOK)
	send("deleted first", "user.deleted", scimBody("frank", false, 3, "org-later"), http.StatusOK)
	send("erased first", "user.erased", scimBody("gina", false, 3, "org-later"), http.StatusOK)
	send("the erased person's create", "user.created", scimBody("gina", true, 4, "org-new"), http.StatusOK)
	status("frank", "none")
	status("gina", "none")

	// A deleted org has no members, and never will: the create is done with.
	m.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-new'`)
	send("deleted org", "user.created", scimBody("hans", true, 1, "org-new"), http.StatusOK)
	status("hans", "none")
	send("a removal in a deleted org", "user.updated", scimBody("dave", false, 2, "org-new"), http.StatusOK)
	status("dave", "inactive/org-new")
	if f.polls != 2 {
		t.Fatalf("%d polls at the end", f.polls)
	}
}

// The person signs in, which creates the account, and links a device while their create waits for a
// 503's repeat. Whatever comes first then, the disabling holds.
func TestDisabledWhileTheCreateWaits(t *testing.T) {
	for _, late := range []string{"before", "after", "never"} {
		t.Run("the create comes "+late, func(t *testing.T) {
			m, f := multiSSO(t)
			drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
			send := func(event string, active bool, rev, want int) {
				t.Helper()
				if w := hook(t, m.srv, event, scimBody("dave", active, rev, "org-new")); w.Code != want {
					t.Fatalf("%s at %d: %d %s, want %d", event, rev, w.Code, w.Body, want)
				}
			}
			send("user.created", true, 1, http.StatusServiceUnavailable)
			f.orgs, f.org = orgList("org-new", "active", 5, `{}`), "org-new"
			cookie := sessionCookie(ssoLogin(t, m.srv, f, "dave", "sid-1"))
			if cookie == nil || !signedIn(t, m.srv, cookie) {
				t.Fatal("not signed in")
			}
			stepUpSession(t, m.st, cookie, "")
			device := linkSigned(t, m.srv, cookie, api.DeviceOriginForTest(m.srv))
			if late == "before" {
				send("user.created", true, 1, http.StatusOK)
			}
			send("user.updated", false, 2, http.StatusOK)
			if late == "after" {
				send("user.created", true, 1, http.StatusOK)
			}
			got := serve(m.srv, device.request("GET", "/api/drive/workspaces", nil))
			if signedIn(t, m.srv, cookie) || got.Code != http.StatusUnauthorized || !strings.Contains(got.Body.String(), `"device_revoked"`) ||
				m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject='dave' AND status='inactive'`) != 1 {
				t.Fatal("still has access")
			}
		})
	}
}

// KyIdentity sends again what was not applied, so a person's create can come after their removal,
// which found nobody. It makes no account; what is newer than the removal does.
func TestCreateAfterTheRemoval(t *testing.T) {
	for _, multi := range []bool{true, false} {
		m, f, org := (*multiAPI)(nil), (*fakeKySignOn)(nil), "org-a"
		if multi {
			m, f = multiSSO(t)
		} else {
			_, st, cfg := setupTestServer(t)
			f, org = newFakeKySignOn(t), ""
			cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision, cfg.SSO.KySignOnHMACSecret = f.issuer, "client", true, webhookSecret
			m = &multiAPI{srv: api.NewServer(cfg, st), st: st, db: testdb.Open(t, cfg.Database)}
		}
		f.org = org
		send := func(event, sub string, active bool, rev int) {
			t.Helper()
			if w := hook(t, m.srv, event, scimBody(sub, active, rev, org)); w.Code != http.StatusOK {
				t.Fatalf("%s of %s at %d: %d %s", event, sub, rev, w.Code, w.Body)
			}
		}
		is := func(sub, want string) {
			t.Helper()
			got := "none"
			if err := m.db.QueryRow(`SELECT status FROM users WHERE sso_subject=?`, sub).Scan(&got); err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("multi=%v: %s is %s, want %s", multi, sub, got, want)
			}
		}
		send("user.updated", "dave", false, 5)
		send("user.deleted", "erin", false, 5)
		send("user.deleted", "dave", false, 3) // an older one, sent again: the newer goes on counting
		for _, sub := range []string{"dave", "erin"} {
			send("user.created", sub, true, 1)
			send("user.updated", sub, true, 5)
			is(sub, "none")
			send("user.updated", sub, true, 6)
			is(sub, "active")
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_removals`); n != 0 {
			t.Fatalf("%d removals are kept beside an account", n)
		}
		// Back again, and in through a sign-in that comes before the update that says so.
		send("user.updated", "fay", false, 5)
		time.Sleep(1100 * time.Millisecond) // a token's time has whole seconds
		if c := sessionCookie(ssoLogin(t, m.srv, f, "fay", "sid-1")); c == nil || !signedIn(t, m.srv, c) {
			t.Fatal("cannot sign in after the access is back")
		}
		is("fay", "active")
		// The account goes on from the removal: that one again, or one before it, is not for this account.
		for _, rev := range []int{3, 5} {
			send("user.updated", "fay", false, rev)
			is("fay", "active")
		}
		send("user.updated", "fay", false, 6)
		is("fay", "inactive")
		// A sign-in that KyIdentity signed before the removal.
		send("user.updated", "ivy", false, 5)
		if w := ssoLoginAt(t, m.srv, f, "ivy", "sid-2", time.Now().Add(-time.Minute)); w.Code != http.StatusForbidden || sessionCookie(w) != nil {
			t.Fatalf("a sign-in from before the removal: %d", w.Code)
		}
		is("ivy", "none")
		// An account made over SCIM forgets the removal too.
		if _, err := m.st.Users().ApplyDirectoryUser(t.Context(), &store.DirectoryUser{Provider: "scim", Subject: "ivy", Username: "ivy", Active: true, OrgID: org}); err != nil {
			t.Fatal(err)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_removals WHERE subject=?`, subjectHash("ivy")); n != 0 {
			t.Fatal("a removal is kept beside a SCIM account")
		}
		// Deleted with an account. Only a multi-tenant server keeps its row.
		send("user.created", "gina", true, 1)
		send("user.deleted", "gina", false, 2)
		send("user.created", "gina", true, 1)
		is("gina", map[bool]string{true: "inactive", false: "none"}[multi])
		// Nothing names the person, and it ends.
		send("user.updated", "hans", false, 5)
		if n := m.count(t, `SELECT COUNT(*) FROM drive_removals WHERE subject=? AND revision=5`, subjectHash("hans")); n != 1 {
			t.Fatalf("%d removals of hans", n)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_removals WHERE subject='hans'`); n != 0 {
			t.Fatal("a subject is stored")
		}
		soon := time.Now().Add(89 * 24 * time.Hour)
		for i, want := range []string{"none", "active"} {
			at := soon.Add(time.Duration(i) * 48 * time.Hour)
			m.st.Drive().SetClock(func() time.Time { return at })
			if i == 0 {
				if err := m.st.Drive().PruneDevices(t.Context(), at); err != nil {
					t.Fatal(err)
				}
			}
			if !multi { // a multi-tenant server refuses everybody without KyIdentity for so long
				send("user.created", "hans", true, 1)
				is("hans", want)
			}
		}
		if err := m.st.Drive().PruneDevices(t.Context(), soon.Add(48*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM drive_removals`); n != 0 {
			t.Fatalf("%d removals are kept for good", n)
		}
	}
}

func subjectHash(subject string) string {
	sum := sha256.Sum256([]byte(subject))
	return hex.EncodeToString(sum[:])
}

// A removal and a sign-in are compared by KyIdentity's own times, whatever Drive's clock says. A sign-in
// in the same second is refused. The removal sent again, with a new time, refuses nobody who has access
// since; a newer removal does.
func TestRemovalAndSignInOnOneClock(t *testing.T) {
	for _, ahead := range []time.Duration{-time.Hour, 0, time.Hour} {
		m, _ := multiSSO(t)
		m.st.Drive().SetClock(func() time.Time { return time.Now().Add(ahead) })
		users, end := m.st.Users(), time.Unix(time.Now().Unix(), 0)
		signIn := func(sub string, at time.Time) error {
			_, err := users.ApplyDirectoryUser(t.Context(), &store.DirectoryUser{Provider: "kysignon", Subject: sub, Username: sub, Active: true, OrgID: "org-a", SignedIn: at})
			return err
		}
		remove := func(sub string, rev int64, at time.Time) {
			t.Helper()
			if err := users.RemoveBeforeCreate(t.Context(), sub, rev, at); err != nil {
				t.Fatal(err)
			}
		}
		for _, sub := range []string{"dave", "erin"} {
			remove(sub, 5, end.Add(700*time.Millisecond))
			for _, before := range []time.Duration{2 * time.Second, time.Second, 0} {
				if err := signIn(sub, end.Add(-before)); !errors.Is(err, store.ErrStale) {
					t.Fatalf("Drive %s ahead: a sign-in %s before the end: %v", ahead, before, err)
				}
			}
		}
		remove("dave", 5, end.Add(time.Minute))
		if err := signIn("dave", end.Add(time.Second)); err != nil {
			t.Fatalf("Drive %s ahead: a sign-in after the end: %v", ahead, err)
		}
		remove("erin", 6, end.Add(time.Minute))
		if err := signIn("erin", end.Add(time.Minute)); !errors.Is(err, store.ErrStale) {
			t.Fatalf("Drive %s ahead: a sign-in before the newer end: %v", ahead, err)
		}
	}
}

// Ignored for its lower revision, an event leaves one line, with the opaque ID: with KyIdentity's
// clock set back every event has one. An event that is only sent again leaves none.
func TestLowerRevisionsAreLogged(t *testing.T) {
	m, _ := multiSSO(t)
	var logs syncBuffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	send := func(event, sub string, active bool, rev int) {
		t.Helper()
		if w := hook(t, m.srv, event, scimBody(sub, active, rev, "org-a")); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", event, w.Code, w.Body)
		}
	}
	send("user.created", "known", true, 5)
	send("user.updated", "unknown", false, 5)
	for _, sub := range []string{"known", "unknown"} {
		send("user.updated", sub, sub == "known", 5)
		if got := logs.String(); strings.Contains(got, "ignored") {
			t.Fatalf("the same event again: %s", got)
		}
	}
	for i, sub := range []string{"known", "unknown"} {
		for j, active := range []bool{true, false} {
			send("user.updated", sub, active, 3)
			want := `ignored revision 3 of "` + sub + `", a higher one is applied`
			if got := logs.String(); strings.Count(got, "ignored revision") != 2*i+j+1 || strings.Count(got, want) != j+1 {
				t.Fatalf("active=%v: %s", active, got)
			}
		}
	}
}

// The create and the removal at the same moment: whichever ends first, the removal holds. A sign-in
// that KyIdentity signed before the removal makes no account either.
func TestCreateBesideTheRemoval(t *testing.T) {
	m, _ := multiSSO(t)
	for i := range 12 {
		sub, begin := fmt.Sprintf("sub-%d", i), make(chan struct{})
		var both sync.WaitGroup
		for _, active := range []bool{true, false} {
			both.Go(func() {
				<-begin
				event, rev := "user.created", 1
				if !active {
					event, rev = []string{"user.updated", "user.deleted", "user.erased"}[i%3], 2
				}
				if w := hook(t, m.srv, event, scimBody(sub, active, rev, "org-a")); w.Code != http.StatusOK {
					t.Errorf("%s: %d %s", event, w.Code, w.Body)
				}
			})
		}
		close(begin)
		both.Wait()
		if n := m.count(t, `SELECT COUNT(*) FROM users WHERE sso_subject=? AND status<>'inactive'`, sub); n != 0 {
			t.Fatalf("%s has access", sub)
		}
	}
	signed := time.Now()
	if w := hook(t, m.srv, "user.updated", scimBody("late", false, 2, "org-a")); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if _, err := m.st.Users().ApplyDirectoryUser(t.Context(), &store.DirectoryUser{Provider: "kysignon", Subject: "late", Username: "late", Active: true, OrgID: "org-a", SignedIn: signed}); !errors.Is(err, store.ErrStale) {
		t.Fatalf("a sign-in from before the removal: %v", err)
	}
}

// Whatever fails in the store is a 503: every event may be sent again, or come late.
func TestWebhookWhenTheDatabaseFails(t *testing.T) {
	m, _ := multiSSO(t)
	m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-'||id WHERE id IN ('a1','a2')`)
	want := func(when, event, body string, code int) {
		t.Helper()
		if w := hook(t, m.srv, event, body); w.Code != code {
			t.Fatalf("%s: %d %s, want %d", when, w.Code, w.Body, code)
		}
	}
	if !testdb.Postgres() { // the trigger is SQLite's
		m.exec(t, `CREATE TABLE commit_fails(id TEXT REFERENCES groups(id) DEFERRABLE INITIALLY DEFERRED)`)
		m.exec(t, `CREATE TRIGGER fail_insert AFTER INSERT ON users BEGIN INSERT INTO commit_fails VALUES('none'); END`)
		m.exec(t, `CREATE TRIGGER fail_update AFTER UPDATE ON users BEGIN INSERT INTO commit_fails VALUES('none'); END`)
		want("a create without an outcome", "user.created", scimBody("dave", true, 1, "org-a"), http.StatusServiceUnavailable)
		want("an update without an outcome", "user.updated", scimBody("sub-a1", true, 1, "org-a"), http.StatusServiceUnavailable)
		want("a disabling without an outcome", "user.updated", scimBody("sub-a1", false, 2, "org-a"), http.StatusServiceUnavailable)
		m.exec(t, `DROP TRIGGER fail_insert`)
		m.exec(t, `DROP TRIGGER fail_update`)
		want("the disabling again", "user.updated", scimBody("sub-a1", false, 2, "org-a"), http.StatusOK)
	}
	want("a create that fails before its commit: the name is taken", "user.created", scimBody("staff", true, 1, "org-a"), http.StatusServiceUnavailable)
	if err := m.st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"user.created", "user.updated", "user.deleted", "user.erased", "user.mfa_reset"} {
		for _, active := range []bool{true, false} {
			want(event+" without a database", event, scimBody("sub-a2", active, 3, "org-a"), http.StatusServiceUnavailable)
		}
	}
}

// KyIdentity waits five seconds, and holds the person's updates without an answer.
func TestWebhookAnswersInTime(t *testing.T) {
	m, f := multiSSO(t)
	stuck := make(chan struct{})
	f.orgFeed = func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stuck:
		case <-r.Context().Done():
		}
	}
	defer close(stuck)
	start := time.Now()
	if w := hook(t, m.srv, "user.created", scimBody("dave", true, 1, "org-new")); w.Code != http.StatusServiceUnavailable || time.Since(start) > 4900*time.Millisecond {
		t.Fatalf("%d after %s", w.Code, time.Since(start))
	}
	// A removal is carried out although nobody waits for the answer any more.
	m.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	hookIn(gone, t, m.srv, "user.updated", scimBody("sub-a1", false, 2, "org-a"))
	if n := m.count(t, `SELECT COUNT(*) FROM users WHERE id='a1' AND status='inactive'`); n != 1 {
		t.Fatal("not disabled")
	}
}

// A single-tenant install ignores org_id wherever KyIdentity sends it.
func TestSingleTenantIgnoresOrgClaims(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	f := newFakeKySignOn(t)
	f.org = "org-x"
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.AutoProvision, cfg.SSO.KySignOnHMACSecret = f.issuer, "client", true, webhookSecret
	srv = api.NewServer(cfg, st)
	if c := sessionCookie(ssoLogin(t, srv, f, "alice", "sid-1")); c == nil || !signedIn(t, srv, c) {
		t.Fatal("sign-in with an org claim refused")
	}
	if w := hook(t, srv, "user.created", scimBody("bob", true, 1, "org-x")); w.Code != http.StatusOK {
		t.Fatalf("webhook with org_id: %d %s", w.Code, w.Body)
	}
	if f.polls != 0 {
		t.Fatal("single-tenant polled orgs")
	}
}

func TestMultiTenantRefusesTheInstaller(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	if _, err := m.srv.ApplyInstaller(context.Background(), []byte(`{}`), true); err == nil || !bytes.Contains([]byte(err.Error()), []byte("single-tenant")) {
		t.Fatalf("installer on a multi-tenant install: %v", err)
	}
}

// A multi-tenant KyPost names the account's org in every signed body; KyDrive acts only for an
// account in that org.
func TestMultiTenantKyPostChecksTheOrg(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	m.cfg.SSO.KySignOnIssuer = kypostIssuer
	m.srv = api.NewServer(m.cfg, m.st)
	api.SetKyPostForTest(m.srv, kypostOrigin, kypostSecret, "kyidentity")
	if _, err := m.db.Exec(`UPDATE users SET sso_provider='kysignon',sso_subject='sub-'||id WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	w := &kypostWorld{t: t, srv: m.srv, st: m.st, cfg: m.cfg}
	status := func(org string) *httptest.ResponseRecorder {
		body := map[string]any{"sub": "sub-a1", "issuer": kypostIssuer}
		if org != "" {
			body["org_id"] = org
		}
		return w.signed("/api/suite/kypost/status", "kypost.drive.status", "", body, kypostSecret)
	}
	code(t, status(""), 400, "bad_body")
	code(t, status("org-b"), 404, "no_user")
	if m.mismatches(t, "kypost") != 1 {
		t.Fatal("org mismatch not audited")
	}
	if rec := status("org-a"); rec.Code != http.StatusOK {
		t.Fatalf("own org: %d %s", rec.Code, rec.Body)
	}
}

// A single-tenant KyDrive ignores org_id in a KyPost body.
func TestSingleTenantKyPostIgnoresTheOrg(t *testing.T) {
	t.Parallel()
	w := newKyPostWorld(t, "kyidentity")
	rec := w.signed("/api/suite/kypost/status", "kypost.drive.status", "", map[string]any{"sub": "sub-alice", "issuer": kypostIssuer, "org_id": "org-x"}, kypostSecret)
	if rec.Code != http.StatusOK {
		t.Fatalf("status with org_id: %d %s", rec.Code, rec.Body)
	}
}

// A storage report pass sends every org's report even when one org cannot be reported, and
// records the grants KyIdentity answers.
func TestStorageReportsSurviveABadOrg(t *testing.T) {
	m, f := multiSSO(t)
	const bad, good = "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"
	if _, err := m.db.Exec(`INSERT INTO drive_orgs(id,status,report_seq) VALUES(?,'active',9223372036854775807),(?,'active',0)`, bad, good); err != nil {
		t.Fatal(err)
	}
	err := api.ReportStorageForTest(m.srv, context.Background())
	if err == nil || !strings.Contains(err.Error(), bad) {
		t.Fatalf("the bad org's failure was not reported: %v", err)
	}
	if f.stored != 1 || m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id=? AND grant_ceiling=? AND report_inflight=0`, good, 1<<30) != 1 {
		t.Fatalf("%d reports sent; the good org has no grant (%v)", f.stored, err)
	}
}

// A pass whose call stops at its page cap leaves the rest for the next pass, which begins after
// the last org tried, so orgs past a run of failing ones still get their reports.
func TestStorageReportsResumeAfterThePageCap(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_due=0`); err != nil {
		t.Fatal(err)
	}
	var values []string
	for i := range 600 {
		seq := "0"
		if i < 500 { // five pages that cannot be reported
			seq = "9223372036854775807"
		}
		values = append(values, fmt.Sprintf("('00000000-0000-4000-8000-%012d','active',%s)", i, seq))
	}
	if _, err := m.db.Exec(`INSERT INTO drive_orgs(id,status,report_seq) VALUES ` + strings.Join(values, ",")); err != nil { // new rows start due
		t.Fatal(err)
	}
	if err := api.ReportStorageForTest(m.srv, context.Background()); err == nil || f.stored != 0 {
		t.Fatalf("first pass: %d sent (%v), want none and the failures", f.stored, err)
	}
	_ = api.ReportStorageForTest(m.srv, context.Background())
	if f.stored != 100 || m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id>='00000000-0000-4000-8000-000000000500' AND id LIKE '00000000-%' AND grant_ceiling IS NOT NULL AND report_inflight=0`) != 100 {
		t.Fatalf("second pass sent %d reports, want the 100 orgs past the cap", f.stored)
	}
}

// manyOrgs adds 1,100 orgs, three batches of reports, whose grants have the given time left.
func manyOrgs(t *testing.T, m *multiAPI, due, left int) {
	t.Helper()
	var values []string
	for i := range 1100 {
		values = append(values, fmt.Sprintf("('00000000-0000-4000-8000-%012d','active',0,%d,0,10,10)", i, due))
	}
	if _, err := m.db.Exec(`INSERT INTO drive_orgs(id,status,report_inflight,report_due,grant_ceiling,grant_expires,report_want) VALUES ` + strings.Join(values, ",")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()+? WHERE id LIKE '00000000-0000-4000-8000-%'`, left); err != nil {
		t.Fatal(err)
	}
}

// While KyIdentity cannot be reached every due report is frozen within three passes, also with
// more orgs than one call carries: a full org whose report stayed due would answer 503, not
// 413, for the whole outage. When it is back every org has a new grant within two passes.
func TestStorageReportsAllFreezeInAnOutage(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_due=0`); err != nil {
		t.Fatal(err)
	}
	calls := 0
	f.storage = func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusServiceUnavailable) }
	manyOrgs(t, m, 1, -3600)
	for i := range 3 {
		if err := api.ReportStorageTickForTest(m.srv, context.Background(), i); err == nil {
			t.Fatal("a pass in the outage reports no error")
		}
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id LIKE '00000000-0000-4000-8000-%' AND report_inflight=0`); n != 0 || calls != 3 {
		t.Fatalf("%d orgs have no report frozen after %d calls, want 0 after 3", n, calls)
	}
	for i := range 4 { // the passes begin again from the first org
		_ = api.ReportStorageTickForTest(m.srv, context.Background(), 3+i)
	}
	f.storage = nil
	for i := range 2 {
		_ = api.ReportStorageTickForTest(m.srv, context.Background(), 7+i) // names org-a and org-b, no UUIDs
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id LIKE '00000000-0000-4000-8000-%' AND (report_inflight=1 OR grant_expires<unixepoch()+800)`); n != 0 {
		t.Fatalf("%d orgs have no new grant after the outage", n)
	}
}

// A batch KyIdentity refuses each time, without an outage, keeps no org outside it from its
// renewals: the check of every org goes on past the refused batch.
func TestStorageReportsPassARefusedBatch(t *testing.T) { // not parallel: newFakeKySignOn
	for _, tc := range []struct {
		org        int // in the first, a middle and the last batch
		unrecorded bool
	}{{org: 0}, {org: 600}, {org: 1099}, {org: 0, unrecorded: true}} {
		t.Run(fmt.Sprintf("%d unrecorded=%v", tc.org, tc.unrecorded), func(t *testing.T) {
			m, f := multiSSO(t)
			id, sent := fmt.Sprintf("00000000-0000-4000-8000-%012d", tc.org), 0
			f.storage = func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), id) {
					sent++
				}
				if !tc.unrecorded && strings.Contains(string(body), id) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				f.answerStorage(w, r)
			}
			if tc.unrecorded { // the database refuses the org's answer, and with it its batch's
				refuse := []string{`CREATE TRIGGER refuse_grant BEFORE UPDATE OF grant_ceiling ON drive_orgs WHEN NEW.id='` + id + `' BEGIN SELECT RAISE(ABORT,'refused'); END`}
				if testdb.Postgres() {
					refuse = []string{`CREATE FUNCTION refuse_grant() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`,
						`CREATE TRIGGER refuse_grant BEFORE UPDATE OF grant_ceiling ON drive_orgs FOR EACH ROW WHEN (NEW.id='` + id + `') EXECUTE FUNCTION refuse_grant()`}
				}
				for _, q := range refuse {
					if _, err := m.db.Exec(q); err != nil {
						t.Fatal(err)
					}
				}
			}
			manyOrgs(t, m, 0, 100) // granted and not due: only the check of every org renews them
			for round := range 3 {
				before := sent
				for i := range 6 {
					_ = api.ReportStorageTickForTest(m.srv, context.Background(), 6*round+i)
				}
				// Every org outside the refused batch of 500 has a new grant.
				if n := m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id LIKE '00000000-0000-4000-8000-%' AND grant_expires<unixepoch()+800`); n > 500 {
					t.Fatalf("round %d: %d orgs were not renewed, want at most the refused batch", round, n)
				}
				if sent < before+2 {
					t.Fatalf("round %d: the refused batch was sent %d times, want it tried again", round, sent-before)
				}
				if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()+100 WHERE id LIKE '00000000-0000-4000-8000-%'`); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A check of every org begins at the first org, also when the pass before it stopped halfway,
// and ends at the last: the passes until the next one send only due reports.
func TestStorageReportsFullCheckCoversEveryOrgOnce(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_due=0`); err != nil {
		t.Fatal(err)
	}
	const first, all = "00000000-0000-4000-8000-000000000000", `'00000000-0000-4000-8000-%'`
	manyOrgs(t, m, 1, 100)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_due=0 WHERE id=?`, first); err != nil {
		t.Fatal(err)
	}
	f.storage = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }
	if err := api.ReportStorageTickForTest(m.srv, context.Background(), 5); err == nil { // stops after 500 due orgs
		t.Fatal("a failed pass reports no error")
	}
	f.storage = nil
	_ = api.ReportStorageTickForTest(m.srv, context.Background(), 6)
	if n := m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id LIKE `+all+` AND grant_expires<unixepoch()+800`); n != 0 || f.stored != 1100 {
		t.Fatalf("%d orgs not renewed by %d reports, want 0 by 1100", n, f.stored)
	}
	if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()+100 WHERE id LIKE ` + all); err != nil {
		t.Fatal(err)
	}
	_ = api.ReportStorageTickForTest(m.srv, context.Background(), 7)
	if f.stored != 1100 {
		t.Fatalf("a pass for due reports sent %d that were not due", f.stored-1100)
	}
}

// A concurrent HTTP upload arriving while a storage-pool report is in flight waits for
// ApplyReports to clear report_inflight and succeeds with 201 instead of returning a spurious
// 413. A genuinely full org still fails immediately with 413 without waiting.
func TestConcurrentWriteWaitsOutInflightStorageReport(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	ctx := context.Background()
	ws := m.ids["org-a"]["workspace"]
	upload := func(name, payload string) *httptest.ResponseRecorder {
		return m.callBody("a1", "", http.MethodPost, "/api/drive/workspaces/"+ws+"/uploads?name="+url.QueryEscape(name)+"&revision=0", payload)
	}

	// Freeze an in-flight report for org-a while keeping plenty of unexpired ceiling headroom.
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	reports, _, err := m.st.Drive().BeginReports(ctx, false, "")
	if err != nil {
		t.Fatal(err)
	}
	var rep drive.PoolReport
	for _, r := range reports {
		if r.OrgID == "org-a" {
			rep = r
		}
	}
	if rep.OrgID == "" {
		t.Fatal("org-a report was not frozen")
	}

	// Start concurrent writes while report_inflight=1: both a direct upload and a chunked
	// upload session start must wait out the refresh without losing request fields or 413'ing.
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- upload("during-refresh.txt", "hello during refresh")
	}()
	sessionDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		sessionDone <- m.callBody("a1", "", http.MethodPost, "/api/drive/workspaces/"+ws+"/upload-sessions", `{"name":"resumable.bin","size":4096,"revision":0}`)
	}()

	select {
	case rec := <-done:
		t.Fatalf("upload did not wait out in-flight report: %d %s", rec.Code, rec.Body.String())
	case rec := <-sessionDone:
		t.Fatalf("upload-session start did not wait out in-flight report: %d %s", rec.Code, rec.Body.String())
	case <-time.After(60 * time.Millisecond):
	}

	// Clear report_inflight via ApplyReports with a refreshed grant.
	if _, err := m.st.Drive().ApplyReports(ctx, []suitedir.StorageResult{{
		OrgID: rep.OrgID, Result: "ok", Seq: rep.Seq,
		CeilingBytes: rep.UsedBytes + 1<<20, TTLSeconds: drive.GrantTTL,
	}}); err != nil {
		t.Fatal(err)
	}

	select {
	case rec := <-done:
		if rec.Code != http.StatusCreated {
			t.Fatalf("concurrent upload after report landed: want 201, got %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent upload did not complete after ApplyReports cleared report_inflight")
	}
	select {
	case rec := <-sessionDone:
		if rec.Code != http.StatusCreated {
			t.Fatalf("concurrent upload-session start after report landed: want 201, got %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent upload-session start did not complete after ApplyReports cleared report_inflight")
	}

	// A genuinely full org (zero remaining ceiling) must fail immediately with 413 even when
	// report_inflight=1, without burning retry backoff (poolRetryCap is 1500ms).
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	reports, _, err = m.st.Drive().BeginReports(ctx, false, "")
	if err != nil {
		t.Fatal(err)
	}
	rep = drive.PoolReport{}
	for _, r := range reports {
		if r.OrgID == "org-a" {
			rep = r
		}
	}
	if rep.OrgID == "" {
		t.Fatal("second org-a report was not frozen")
	}
	// Shrink ceiling to current usage (0 headroom) while report_inflight=1.
	if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_ceiling=? WHERE id='org-a'`, rep.UsedBytes); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	rec := upload("over-ceiling.txt", "too full")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("genuinely full org: want 413, got %d %s", rec.Code, rec.Body.String())
	}
	if elapsed := time.Since(start); elapsed >= 1200*time.Millisecond {
		t.Fatalf("genuinely full org waited %v instead of failing without retry backoff", elapsed)
	}
}

func TestUploadDuringSlowStorageGrant(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		name := "delayed"
		if stalled {
			name = "stalled"
		}
		t.Run(name, func(t *testing.T) {
			m, f := multiSSOWith(t, setupEmptyMultiServer(t))
			api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
			f.org = "00000000-0000-4000-8000-00000000000a"
			recordOrgs(t, m.st.Drive(), m.db, f.org)
			login := ssoLogin(t, m.srv, f, "member", "login")
			m.session["member"] = sessionCookie(login)
			if m.session["member"] == nil {
				t.Fatalf("sign-in: %d %s", login.Code, login.Body)
			}
			var user string
			if err := m.db.QueryRow(`SELECT id FROM users WHERE sso_subject=?`, "member").Scan(&user); err != nil {
				t.Fatal(err)
			}
			ws, err := m.st.Drive().EnsurePersonalWorkspace(t.Context(), user)
			if err != nil {
				t.Fatal(err)
			}
			const payload = "data"
			answer, requested := make(chan struct{}), make(chan struct{})
			f.storage = func(w http.ResponseWriter, r *http.Request) {
				var in struct{ Reports []suitedir.StorageReport }
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Reports) != 1 {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				close(requested)
				select {
				case <-answer:
				case <-r.Context().Done():
					return
				}
				rep := in.Reports[0]
				_ = json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{{
					"org_id": rep.OrgID, "result": "ok", "seq": rep.Seq, "ceiling_bytes": rep.UsedBytes + int64(len(payload)),
					"ttl_seconds": drive.GrantTTL, "pool_bytes": len(payload), "org_used_bytes": rep.UsedBytes,
				}}})
			}
			ctx, cancel := context.WithCancel(t.Context())
			reportDone := make(chan error, 1)
			go func() { reportDone <- api.ReportStorageForTest(m.srv, ctx) }()
			t.Cleanup(func() {
				cancel()
				<-reportDone
			})
			select {
			case <-requested:
			case <-time.After(5 * time.Second):
				t.Fatal("KyIdentity never received the frozen report")
			}
			used := func() int {
				return m.count(t, `SELECT COALESCE(SUM(v.size),0) FROM drive_versions v JOIN drive_files f ON f.id=v.file_id WHERE f.workspace=?`, ws)
			}
			upload := func(filename string) *httptest.ResponseRecorder {
				return m.callBody("member", "", http.MethodPost, "/api/drive/workspaces/"+ws+"/uploads?revision=0&name="+filename, payload)
			}
			if stalled {
				// The last ceiling counts again once the request must have failed, within one
				// upload's wait, and not a byte past it.
				set := func(room int) {
					t.Helper()
					if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_ceiling=report_used+? WHERE id=?`, room, f.org); err != nil {
						t.Fatal(err)
					}
				}
				set(len(payload))
				start := time.Now()
				if rec := upload("stalled.txt"); rec.Code != http.StatusCreated {
					t.Errorf("unanswered report: want 201 within the last ceiling, got %d %s", rec.Code, rec.Body)
				}
				if waited := time.Since(start); waited < 5*time.Second {
					t.Errorf("waited %v for the answer", waited)
				}
				start = time.Now()
				if rec := upload("past.txt"); rec.Code != http.StatusRequestEntityTooLarge {
					t.Errorf("past the last ceiling: want 413, got %d %s", rec.Code, rec.Body)
				}
				set(2 * len(payload))
				if rec := upload("second.txt"); rec.Code != http.StatusCreated {
					t.Errorf("later in the outage: want 201, got %d %s", rec.Code, rec.Body)
				}
				if waited := time.Since(start); waited > 8*time.Second {
					t.Errorf("waited %v again for the same report", waited)
				}
				if n := used(); n != 2*len(payload) {
					t.Errorf("published %d bytes", n)
				}
				return
			}
			results := make(chan *httptest.ResponseRecorder, 2)
			go func() { results <- upload("first.txt") }()
			go func() { results <- upload("second.txt") }()
			timer := time.NewTimer(2300 * time.Millisecond)
			defer timer.Stop()
			select {
			case rec := <-results:
				t.Errorf("upload ended before the delayed grant: %d %s", rec.Code, rec.Body)
				close(answer)
				<-results
				return
			case <-timer.C:
				close(answer)
			}
			a, b := <-results, <-results
			if min(a.Code, b.Code) != http.StatusCreated || max(a.Code, b.Code) != http.StatusRequestEntityTooLarge {
				t.Fatalf("grant has room for one upload: got %d %s and %d %s", a.Code, a.Body, b.Code, b.Body)
			}
			if n := used(); n != len(payload) {
				t.Fatalf("published %d bytes with a %d-byte ceiling", n, len(payload))
			}
		})
	}
}

func TestHostedResumableUploadReservesQuota(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	ws := m.ids["org-a"]["workspace"]
	const payload = "data"
	const sessions = "/api/drive/upload-sessions/"
	set := func(sql string, args ...any) {
		t.Helper()
		if _, err := m.db.Exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	set(`UPDATE drive_orgs SET grant_ceiling=? WHERE id='org-a'`, 2*len("secret plan of org-a")+len(payload))
	start := func(name string, size int64) *httptest.ResponseRecorder {
		return m.callBody("a1", "", "POST", "/api/drive/workspaces/"+ws+"/upload-sessions", fmt.Sprintf(`{"name":%q,"size":%d}`, name, size))
	}
	stage := func(open *httptest.ResponseRecorder) drive.UploadSession {
		t.Helper()
		var u drive.UploadSession
		if err := json.Unmarshal(open.Body.Bytes(), &u); err != nil || u.ID == "" {
			t.Fatalf("session: %v %s", err, open.Body)
		}
		chunk := httptest.NewRequest("PUT", sessions+u.ID, strings.NewReader(payload))
		chunk.Header.Set("Content-Range", "bytes 0-3/4")
		chunk.AddCookie(m.session["a1"])
		api.SignCSRFForTest(m.srv, chunk)
		staged := httptest.NewRecorder()
		m.srv.ServeHTTP(staged, chunk)
		if staged.Code != 204 {
			t.Fatalf("append: %d %s", staged.Code, staged.Body)
		}
		return u
	}
	complete := func(u drive.UploadSession) *httptest.ResponseRecorder {
		return m.call("a1", "", "POST", sessions+u.ID+"/complete")
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	go func() { results <- start("first.bin", int64(len(payload))) }()
	go func() { results <- start("second.bin", int64(len(payload))) }()
	a, b := <-results, <-results
	if a.Code == 201 && b.Code == 201 {
		// Establish where a baseline accepting both starts actually fails.
		x, y := stage(a), stage(b)
		first, second := complete(x), complete(y)
		t.Fatalf("both sessions accepted start and chunks; completion returned %d and %d (%s)", first.Code, second.Code, second.Body)
	}
	if a.Code == 413 {
		a, b = b, a
	}
	if a.Code != 201 || b.Code != 413 {
		t.Fatalf("room for one session: got %d %s and %d %s", a.Code, a.Body, b.Code, b.Body)
	}
	reason := func(r *httptest.ResponseRecorder, want string) {
		t.Helper()
		var body map[string]string
		if err := json.Unmarshal(r.Body.Bytes(), &body); r.Code != 413 || err != nil || body["reason"] != want {
			t.Errorf("want 413 %s, got %d %s", want, r.Code, r.Body)
		}
	}
	reason(b, "storage_grant_exhausted")
	reason(start("too-large.bin", m.cfg.Drive.MaxFileSize+1), "file_size_limit")
	u := stage(a)
	other := m.callBody("a1", "", "POST", "/api/drive/workspaces/"+ws+"/uploads?name=direct.bin&revision=0", payload)
	reason(other, "storage_grant_exhausted")
	set(`UPDATE drive_orgs SET report_due=1 WHERE id='org-a'`)
	reports, _, err := m.st.Drive().BeginReports(t.Context(), false, "")
	if err != nil || len(reports) == 0 || reports[0].OrgID != "org-a" || reports[0].UsedBytes != int64(2*len("secret plan of org-a")+len(payload)) {
		t.Fatalf("frozen report must include staged bytes: %+v %v", reports, err)
	}
	for _, tc := range []struct{ stale, ceiling, expires, want string }{
		{"0", "0", "0", "storage_grant_missing"}, // answered unknown_org
		{"9", "report_used", "unixepoch()-1", "storage_grant_expired"},
	} {
		set(`UPDATE drive_orgs SET report_inflight=0,report_stale=` + tc.stale + `,grant_ceiling=` + tc.ceiling + `,grant_expires=` + tc.expires + ` WHERE id='org-a'`)
		reason(complete(u), tc.want)
	}
	set(`UPDATE drive_orgs SET report_stale=0,report_inflight=1,report_sent=unixepoch(),grant_ceiling=report_used,grant_expires=unixepoch()+900 WHERE id='org-a'`)
	if out := complete(u); out.Code != 201 {
		t.Fatalf("complete with exactly the reserved space during a freeze: %d %s", out.Code, out.Body)
	}
	if n := m.count(t, `SELECT count(*) FROM drive_upload_sessions WHERE id=?`, u.ID); n != 0 {
		t.Fatal("completed session still charges a reservation")
	}
	reason(start("no-double-spend.bin", 1), "storage_grant_exhausted")

	for i := range 8 {
		if out := start(fmt.Sprintf("empty-%d.bin", i), 0); out.Code != 201 {
			t.Fatalf("empty session %d: %d %s", i, out.Code, out.Body)
		}
	}
	reason(start("one-too-many.bin", 0), "upload_session_limit")
	chunk := httptest.NewRequest("PUT", sessions+u.ID, nil)
	chunk.Header.Set("Content-Range", "bytes 0-67108864/67108865")
	chunk.AddCookie(m.session["a1"])
	api.SignCSRFForTest(m.srv, chunk)
	staged := httptest.NewRecorder()
	m.srv.ServeHTTP(staged, chunk)
	reason(staged, "chunk_size_limit")
}
