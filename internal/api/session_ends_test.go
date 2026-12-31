package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// endAnswer is what the page of these cookies hears from /api/auth/me.
type endAnswer struct {
	Authenticated bool
	Ended         string
	KeyUntil      time.Time `json:"key_until"`
}

func askMe(t *testing.T, srv *api.Server, cookies ...*http.Cookie) (out endAnswer) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := serve(srv, r)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("me: %d %s", w.Code, w.Body)
	}
	return out
}

// Only a sign-in that ran out by time, or that a logout token with ky_restored ended, tells its browser
// that it may keep its keyring key, for seven days from that end. Every other end, before or after it,
// tells it nothing.
func TestOnlyTwoEndsLetTheKeyStay(t *testing.T) { // not parallel: newFakeKySignOn
	for name, tc := range map[string]struct {
		ends string // "" for none, else what happens; several logouts are parted by a comma
		late bool   // it happens after the sign-in ran out, not instead of that
		kept bool
	}{
		"ran out":                             {"", true, true},
		"own sign-out":                        {"sign-out", false, false},
		"ran out, then own sign-out":          {"sign-out", true, false},
		"logout, no reason":                   {"logout:", false, false},
		"logout, access revoked":              {"logout:access_revoked", false, false},
		"logout, sign in again":               {"logout:sign_in_again", false, false},
		"logout, a reason not known here":     {"logout:something_new", false, false},
		"ran out, then a logout":              {"logout:", true, false},
		"ran out, then access revoked":        {"logout:access_revoked", true, false},
		"ran out, then all devices end":       {"devices:", true, false},
		"ran out, then the account is off":    {"off", true, false},
		"ran out, then the sweep":             {"sweep", true, true},
		"ran out, then all its sessions end":  {"sessions", true, false},
		"ran out, then its credentials do":    {"credentials", true, false},
		"restored":                            {"logout:sign_in_again+true", false, true},
		"restored, the whole account":         {"account:sign_in_again+true", false, true},
		"restored, devices too":               {"account:sign_in_again+true,devices:sign_in_again+true", false, true},
		"restored, no reason":                 {"logout:+true", false, true},
		"restored, access revoked":            {"logout:access_revoked+true", false, false},
		"not restored":                        {"logout:sign_in_again+false", false, false},
		"restored as text":                    {`logout:sign_in_again+"true"`, false, false},
		"restored as a number":                {"logout:sign_in_again+1", false, false},
		"restored as null":                    {"logout:sign_in_again+null", false, false},
		"restored as an object":               {"logout:sign_in_again+{}", false, false},
		"logout, then restored":               {"logout:,logout:sign_in_again+true", false, false},
		"restored, then a logout":             {"logout:sign_in_again+true,logout:sign_in_again", false, false},
		"restored, then access revoked":       {"logout:sign_in_again+true,account:access_revoked", false, false},
		"restored, then all devices end":      {"logout:sign_in_again+true,devices:sign_in_again", false, false},
		"restored, then the org is stopped":   {"logout:sign_in_again+true,logout:org_not_active", false, false},
		"restored, then a stopped account":    {"logout:sign_in_again+true,account:org_not_active", false, false},
		"ran out, then restored":              {"logout:sign_in_again+true", true, true},
		"logout, then account restored":       {"logout:,account:sign_in_again+true", false, false},
		"revoked, then account restored":      {"logout:access_revoked,account:sign_in_again+true", false, false},
		"account revoked, then restored":      {"account:access_revoked,account:sign_in_again+true", false, false},
		"account stopped, then restored":      {"account:org_not_active,account:sign_in_again+true", false, false},
		"account restored, then a logout":     {"account:sign_in_again+true,logout:", false, false},
		"account restored, then revoked":      {"account:sign_in_again+true,account:access_revoked", false, false},
		"account restored, access revoked":    {"account:access_revoked+true", false, false},
		"account restored twice":              {"account:sign_in_again+true,account:sign_in_again+true", false, true},
		"ran out, then account restored":      {"account:sign_in_again+true", true, true},
		"ran out, a logout, then restored":    {"logout:,account:sign_in_again+true", true, false},
		"ran out, then a logout and restored": {"logout:,logout:sign_in_again+true", true, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, f := multiSSO(t)
			f.org = "org-a"
			cur := time.Now().UTC().Truncate(time.Second)
			api.SetClockForTest(m.srv, func() time.Time { return cur })
			ctx := context.Background()
			in := ssoLogin(t, m.srv, f, "alice", "sid-1")
			session, end := sessionCookie(in), cookieByName(in, auth.EndCookieName)
			if session == nil || end == nil || !end.HttpOnly {
				t.Fatalf("cookies: %v %v", session, end)
			}
			if got := askMe(t, m.srv, session, end); !got.Authenticated || got.Ended != "" {
				t.Fatalf("signed in: %+v", got)
			}
			began, sent := cur, []*http.Cookie{session, end}
			runOut := func() {
				cur = began.Add(9 * time.Hour)
				if tc.ends != "sweep" {
					askMe(t, m.srv, session, end)
				}
				sent = sent[1:] // the browser drops a cookie that ran out
			}
			if tc.late {
				runOut()
			}
			hash := crypto.SHA256Hex([]byte(session.Value))
			what, _, _ := strings.Cut(tc.ends, ":")
			restored := false
			switch what {
			case "sign-out":
				r := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
				for _, c := range sent {
					r.AddCookie(c)
				}
				if !tc.late {
					api.SignCSRFForTest(m.srv, r)
				}
				w := serve(m.srv, r)
				if c := cookieByName(w, auth.EndCookieName); w.Code != http.StatusOK || c == nil || c.Value != "" {
					t.Fatalf("sign-out: %d %s %v", w.Code, w.Body, c)
				}
			case "logout", "account", "devices":
				for i, one := range strings.Split(tc.ends, ",") {
					what, claim, _ := strings.Cut(one, ":")
					reason, back, _ := strings.Cut(claim, "+")
					restored = restored || back == "true"
					claims := map[string]any{"sub": "alice", "sid": "sid-1", "org_id": "org-a", "jti": fmt.Sprint("j-", i, name), "iat": time.Now().Unix(),
						"events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}
					switch what {
					case "account":
						delete(claims, "sid")
					case "devices":
						claims["sid"] = fmt.Sprintf("devices.%d.r", time.Now().Unix())
					}
					if reason != "" {
						claims["ky_reason"] = reason
					}
					if back != "" {
						claims["ky_restored"] = json.RawMessage(back)
					}
					token := f.sign(t, "logout+jwt", claims)
					for range 2 { // the second is a replay
						if w := postLogout(m.srv, token); w.Code != http.StatusOK {
							t.Fatalf("%s: %d %s", one, w.Code, w.Body)
						}
					}
				}
			case "off":
				if _, err := m.db.Exec(`UPDATE users SET status='disabled' WHERE id=(SELECT user_id FROM session_ends WHERE token_hash=?)`, hash); err != nil {
					t.Fatal(err)
				}
			case "sessions", "credentials":
				var user string
				if err := m.db.QueryRow(`SELECT user_id FROM session_ends WHERE token_hash=?`, hash).Scan(&user); err != nil {
					t.Fatal(err)
				}
				err := m.st.Sessions().DeleteUserSessions(ctx, user)
				if what == "credentials" {
					err = m.st.Users().RevokeDirectoryCredentials(ctx, "alice", time.Now().Add(time.Second), "kysignon")
				}
				if err != nil {
					t.Fatal(err)
				}
			case "sweep":
				if err := m.st.Sessions().CleanExpiredSessions(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.late {
				runOut()
			}
			got := askMe(t, m.srv, sent...)
			want := ""
			if tc.kept {
				want = store.EndExpired
				if restored && !tc.late {
					want = store.EndRestored
				}
			}
			if got.Authenticated || got.Ended != want || tc.kept == got.KeyUntil.IsZero() {
				t.Fatalf("after it: %+v, kept %v", got, tc.kept)
			}
			if !tc.kept {
				return
			}
			// Seven days from the end, not from when anybody asked.
			until := began.Add(7 * 24 * time.Hour)
			if want == store.EndExpired {
				until = until.Add(8 * time.Hour)
			}
			if d := got.KeyUntil.Sub(until); d < -time.Minute || d > time.Minute {
				t.Fatalf("key until %v, want %v", got.KeyUntil, until)
			}
			if got := askMe(t, m.srv, &http.Cookie{Name: end.Name, Value: end.Value[:len(end.Value)-1]}); got.Ended != "" {
				t.Fatalf("a changed cookie: %+v", got)
			}
			if got := askMe(t, m.srv); got.Ended != "" {
				t.Fatalf("no cookie: %+v", got)
			}
			cur = until.Add(time.Minute)
			if got := askMe(t, m.srv, sent...); got.Ended != "" {
				t.Fatalf("after seven days: %+v", got)
			}
			if err := m.st.Sessions().CleanExpiredSessions(ctx); err != nil {
				t.Fatal(err)
			}
			if n := m.count(t, `SELECT COUNT(*) FROM session_ends WHERE sso_sid='sid-1'`); n != 0 {
				t.Fatalf("%d notes left after seven days", n)
			}
		})
	}
}

// The cookie that asks why a sign-in ended opens no route, while that sign-in lasts and after it. The
// answer to it names no account, is limited, and is gone once somebody signs in again.
func TestTheEndCookieOpensNothing(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	in := ssoLogin(t, m.srv, f, "alice", "sid-1")
	session, end := sessionCookie(in), cookieByName(in, auth.EndCookieName)
	if !end.HttpOnly || end.Secure != session.Secure || end.SameSite != session.SameSite || end.Path != session.Path || end.Domain != session.Domain {
		t.Fatalf("cookie %+v, the session's %+v", end, session)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	nothing := func(when string) {
		for _, route := range everyRoute(t) {
			method, path, _ := strings.Cut(route, " ")
			if path == "/api/auth/logout" { // ends the sign-in and answers no more than that
				continue
			}
			path = param.ReplaceAllString(strings.ReplaceAll(path, "{$}", ""), "x")
			body := ""
			if method != "GET" {
				body = "{}"
			}
			nobody, got := send(t, m.srv, method, path, body, nil, ""), send(t, m.srv, method, path, body, end, "")
			if got.Code != nobody.Code {
				t.Errorf("%s: %s: %d %s, nobody gets %d", when, route, got.Code, got.Body, nobody.Code)
			}
		}
	}
	nothing("signed in")
	if got := askMe(t, m.srv, end); got.Authenticated || got.Ended != "" {
		t.Fatalf("signed in, the end cookie alone: %+v", got)
	}
	hash := crypto.SHA256Hex([]byte(session.Value))
	if err := m.st.Sessions().ExpireSession(context.Background(), hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	nothing("ran out")
	w := do(t, m.srv, "GET", "/api/auth/me", end)
	var answer map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || len(answer) != 3 || answer["authenticated"] != false || answer["ended"] != store.EndExpired || answer["key_until"] == nil {
		t.Fatalf("answer: %d %s", w.Code, w.Body)
	}
	limited := false
	for range 100 {
		if w := do(t, m.srv, "GET", "/api/auth/me", end); w.Code == http.StatusTooManyRequests {
			limited = !strings.Contains(w.Body.String(), "authenticated") // the page takes it for an outage
			break
		}
	}
	if !limited {
		t.Fatal("no limit")
	}
	if n := m.count(t, `SELECT COUNT(*) FROM session_ends`); n != 1 {
		t.Fatalf("%d notes", n)
	}
	// Another sign-in of this browser.
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(end)
	user, err := store.DirectorySubject(context.Background(), m.st.Users(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := auth.NewSessionManager(m.st, m.cfg.Security).IssueSSOSession(context.Background(), httptest.NewRecorder(), r, user, "sid-2", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM session_ends`); n != 0 {
		t.Fatalf("%d notes after the next sign-in", n)
	}
}

// A logout without ky_restored leaves no note, whichever of it and what notes the same sign-in is first.
func TestALogoutBesideAnotherEndLeavesNoNote(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	ctx, st := context.Background(), m.st.Sessions()
	now := time.Now()
	for i := range 40 {
		sid := fmt.Sprint("race-", i)
		hash := crypto.SHA256Hex([]byte(sessionCookie(ssoLogin(t, m.srv, f, "alice", sid)).Value))
		other := func() error { return st.ExpireSession(ctx, hash, now) }
		if i%2 == 0 {
			other = func() error {
				_, err := st.EndSSOSession(ctx, sid, "org-a", now.Add(time.Hour), store.LogoutToken{JTI: "r-" + sid, Expires: now.Add(time.Hour), Restored: true})
				return err
			}
		}
		start, done := make(chan struct{}), make(chan error, 2)
		for _, end := range []func() error{other, func() error {
			_, err := st.EndSSOSession(ctx, sid, "org-a", now.Add(time.Hour), store.LogoutToken{JTI: "p-" + sid, Expires: now.Add(time.Hour)})
			return err
		}} {
			go func() { <-start; done <- end() }()
		}
		close(start)
		if err := errors.Join(<-done, <-done); err != nil {
			t.Fatal(err)
		}
		if n := m.count(t, `SELECT COUNT(*) FROM session_ends`) + m.count(t, `SELECT COUNT(*) FROM sessions WHERE sso_sid LIKE 'race-%'`); n != 0 {
			t.Fatalf("round %d: %d rows left", i, n)
		}
	}
}

// A sign-in that runs out while a logout has fenced it and not yet deleted it is that logout's to note.
func TestRunningOutDuringALogoutLeavesItsNote(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	ctx, st := context.Background(), m.st.Sessions()
	now := time.Now()
	defer api.SetAfterSSOLogoutFenceForTest(m.srv, nil)
	for i, restored := range []bool{true, false} {
		for _, account := range []bool{false, true} {
			sid := fmt.Sprint("late-", i, account)
			hash := crypto.SHA256Hex([]byte(sessionCookie(ssoLogin(t, m.srv, f, "alice", sid)).Value))
			var late error
			api.SetAfterSSOLogoutFenceForTest(m.srv, func() { late = st.ExpireSession(ctx, hash, now) })
			token := store.LogoutToken{JTI: "j-" + sid, Expires: now.Add(time.Hour), Restored: restored}
			var err error
			if account {
				err = st.EndSSOSubject(ctx, "kysignon", "alice", time.Now().Add(time.Second), now.Add(time.Hour), token)
			} else {
				_, err = st.EndSSOSession(ctx, sid, "org-a", now.Add(time.Hour), token)
			}
			if err = errors.Join(err, late); err != nil {
				t.Fatal(err)
			}
			want := 0
			if restored {
				want = 1
			}
			if n, left := m.count(t, `SELECT COUNT(*) FROM session_ends WHERE sso_sid='`+sid+`' AND reason='restored'`), m.count(t, `SELECT COUNT(*) FROM sessions WHERE sso_sid='`+sid+`'`); n != want || left != 0 {
				t.Fatalf("restored %v, account %v: %d notes, want %d; %d sessions", restored, account, n, want, left)
			}
			if _, err := m.db.Exec(`DELETE FROM sso_subject_logouts`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// An export-only sign-in never had a key, and a self-hosted server neither notes nor tells an end.
func TestNoNoteForAnExportOrASelfHostedServer(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	f.org = "org-a"
	ssoLogin(t, m.srv, f, "alice", "sid-0")
	if _, err := m.db.Exec(`DELETE FROM sessions`); err != nil {
		t.Fatal(err)
	}
	exportStatus(t, m, "deletion_scheduled")
	f.exportOnly = true
	in := ssoLogin(t, m.srv, f, "alice", "sid-1")
	if c := cookieByName(in, auth.EndCookieName); sessionCookie(in) == nil || c == nil || c.Value != "" {
		t.Fatalf("export-only sign-in: %d %v", in.Code, c)
	}
	if err := m.st.Sessions().ExpireSession(context.Background(), crypto.SHA256Hex([]byte(sessionCookie(in).Value)), time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM session_ends`) + m.count(t, `SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("%d rows after an export-only sign-in ran out", n)
	}

	srv, st, _ := setupTestServer(t)
	session := loginAs(t, srv, st, "home", "user")
	if err := st.Sessions().ExpireSession(context.Background(), crypto.SHA256Hex([]byte(session.Value)), time.Now()); err != nil {
		t.Fatal(err)
	}
	if w := do(t, srv, "GET", "/api/auth/me", session); strings.TrimSpace(w.Body.String()) != `{"authenticated":false}` {
		t.Fatalf("self-hosted: %d %s", w.Code, w.Body)
	}
}

const resealPath = "/api/vault-keyring-envelope"

// The envelope is replaced only by the page's own sign-in, its linked browser of the same account and
// a confirmation made for this, and nothing beside it changes.
func TestReplacingTheKeyringEnvelope(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	origin := api.DeviceOriginForTest(m.srv)
	m.cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public()}
	m.srv = api.NewServer(m.cfg, m.st)
	org := uuid.NewString() // signed records name an organisation by UUID
	f.org, f.orgs = org, orgList(org, "active", 1, `{}`)
	stepUp := func(session *http.Cookie, action string) {
		t.Helper()
		if err := m.st.Sessions().StepUp(context.Background(), crypto.SHA256Hex([]byte(session.Value)), time.Now(), action); err != nil {
			t.Fatal(err)
		}
	}
	link := func(sub, sid string) (*http.Cookie, *signer) {
		session := sessionCookie(ssoLogin(t, m.srv, f, sub, sid))
		stepUp(session, "approve")
		return session, linkVaultBrowserForTest(t, m.srv, session, origin, time.Now)
	}
	session, device := link("alice", "sid-1")
	otherSession, otherDevice := link("ann", "sid-2")
	var user string
	if err := m.db.QueryRow(`SELECT user_id FROM sessions WHERE token_hash=?`, crypto.SHA256Hex([]byte(session.Value))).Scan(&user); err != nil {
		t.Fatal(err)
	}
	identity, recovery := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateRecoveryKey())
	up := must(vaultclient.RegisterRecovery(org, user, identity, recovery))
	first := append([]byte{1}, make([]byte, 40)...)
	if err := m.st.Drive().CommitVaultRecovery(context.Background(), user, drive.VaultRecovery{Record: up.Record, Copy: up.Copy, Envelope: first}); err != nil {
		t.Fatal(err)
	}
	next := append([]byte{1}, make([]byte, 60)...)
	body := func(head string, envelope []byte) []byte {
		return []byte(`{"head":"` + head + `","keyring_envelope":"` + base64.StdEncoding.EncodeToString(envelope) + `"}`)
	}
	good := body(up.Record.Hash(), next)
	call := func(session *http.Cookie, csrf bool, device *signer, body []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, resealPath, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		if device != nil {
			r = device.request(http.MethodPut, resealPath, body, "Content-Type", "application/json")
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if session != nil {
			r.AddCookie(session)
			if csrf {
				api.SignCSRFForTest(m.srv, r)
			}
		}
		return serve(m.srv, r)
	}
	envelope := func() string {
		t.Helper()
		got, err := m.st.Drive().VaultRecoveryCopy(context.Background(), user)
		if err != nil || got.Record.Hash() != up.Record.Hash() || string(got.Copy) != string(up.Copy) {
			t.Fatalf("recovery copy: %v", err)
		}
		return string(got.Envelope)
	}
	refuse := func(what string, w *httptest.ResponseRecorder, code int, says string) {
		t.Helper()
		if w.Code != code || !strings.Contains(w.Body.String(), says) {
			t.Errorf("%s: %d %s, want %d %s", what, w.Code, w.Body, code, says)
		}
		if envelope() != string(first) {
			t.Fatalf("%s replaced the envelope", what)
		}
	}
	refuse("no confirmation", call(session, true, device, good), 403, `"action":"reseal"`)
	stepUp(session, "")
	refuse("the general confirmation", call(session, true, device, good), 403, "step_up_required")
	stepUp(session, "approve")
	refuse("a confirmation for a link", call(session, true, device, good), 403, "step_up_required")
	stepUp(session, "reseal")
	stepUp(otherSession, "reseal")
	refuse("no linked browser", call(session, true, nil, good), 401, "")
	refuse("no sign-in", call(nil, false, device, good), 401, "")
	refuse("no CSRF token", call(session, false, device, good), 403, "CSRF")
	refuse("another account's browser", call(session, true, otherDevice, good), 403, "")
	refuse("another account's sign-in", call(otherSession, true, device, good), 403, "")
	refuse("no envelope", call(session, true, device, body(up.Record.Hash(), nil)), 400, "")
	if w := call(session, true, device, good); w.Code != http.StatusNoContent || envelope() != string(next) {
		t.Fatalf("reseal: %d %s", w.Code, w.Body)
	}
	if w := call(session, true, device, good); w.Code != 403 || !strings.Contains(w.Body.String(), "step_up_required") {
		t.Errorf("the confirmation again: %d %s", w.Code, w.Body)
	}
	stepUp(session, "reseal")
	if w := call(session, true, device, body(strings.Repeat("0", 64), first)); w.Code != http.StatusConflict || envelope() != string(next) {
		t.Errorf("another record: %d %s", w.Code, w.Body)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM audit_records WHERE action='vault.recovery_reseal' AND details='result=ok'`); n != 1 {
		t.Errorf("%d audit entries", n)
	}
	// KyIdentity can be asked for this confirmation.
	if w := do(t, m.srv, "GET", "/api/sso/kysignon/login?step_up=1&action=reseal&return=/", session); w.Code != http.StatusFound {
		t.Errorf("step-up for it: %d %s", w.Code, w.Body)
	}

	srv, st, _ := setupTestServer(t)
	home := loginAs(t, srv, st, "home", "user")
	d := linkSigned(t, srv, home, api.DeviceOriginForTest(srv))
	r := d.request(http.MethodPut, resealPath, good)
	r.AddCookie(home)
	api.SignCSRFForTest(srv, r)
	if w := serve(srv, r); w.Code != http.StatusNotFound {
		t.Errorf("self-hosted: %d %s", w.Code, w.Body)
	}
}
