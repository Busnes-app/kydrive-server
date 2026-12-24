package drive_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// ssoManagers makes each SSO user (subject "sub-<id>") a manager of w.
func ssoManagers(t *testing.T, st store.Store, w drive.Workspace, users ...string) {
	t.Helper()
	for _, u := range users {
		newSSOUser(t, st, u, "sub-"+u)
	}
	g := &store.Group{ID: "leads", DisplayName: "Leads", ExternalID: "external-leads", Members: users}
	if err := st.Groups().ReplaceGroup(context.Background(), g, true); err != nil {
		t.Fatal(err)
	}
	if err := st.Drive().Grant(context.Background(), "admin", w.ID, "leads", "manager"); err != nil {
		t.Fatal(err)
	}
}

func signOutEverywhere(t *testing.T, st store.Store, user, jti string, cutoff time.Time) {
	t.Helper()
	token := store.LogoutToken{JTI: jti, Expires: time.Now().Add(time.Hour)}
	if _, err := st.Sessions().EndLinkedDevices(context.Background(), "kysignon", "sub-"+user, "", cutoff, drive.LinksRevoked, token); err != nil {
		t.Fatal(err)
	}
}

// Signing out everywhere revokes the service tokens the account made or renewed up to that
// second, expired ones too, each with its event. Tokens made later and other people's tokens in
// the same workspace stay, also when the notice is late or repeated.
func TestSignOutEverywhereRevokesServiceTokens(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	ssoManagers(t, st, w, "ann", "bob")
	signedOut := time.Now().Truncate(time.Second)
	clock := signedOut
	d.SetClock(func() time.Time { return clock })
	create := func(user, name string, at time.Time) string {
		t.Helper()
		clock = at
		id, err := d.CreateServiceToken(ctx, user, w.ID, name, "reader", name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return id
	}
	works := func(name string) bool {
		t.Helper()
		_, _, err := d.ServiceToken(ctx, name)
		if err != nil && !errors.Is(err, drive.ErrDenied) {
			t.Fatal(err)
		}
		return err == nil
	}
	expired := create("ann", "expired", signedOut.Add(-drive.ServiceTokenMaxTTL-time.Hour))
	before := create("ann", "before", signedOut.Add(-time.Second))
	same := create("ann", "same second", signedOut.Add(900*time.Millisecond))
	create("ann", "after", signedOut.Add(time.Second))
	create("bob", "bob's", signedOut.Add(-time.Hour))
	// The person who renews a token owns the new one from then on.
	taken := create("bob", "bob's, renewed by ann", signedOut.Add(-2*time.Hour))
	clock = signedOut.Add(-time.Minute)
	renewed, err := d.RenewServiceToken(ctx, "ann", taken, "renewed before")
	if err != nil {
		t.Fatal(err)
	}
	old := create("ann", "old", signedOut.Add(-time.Hour))
	clock = signedOut.Add(time.Second)
	if _, err := d.RenewServiceToken(ctx, "ann", old, "renewed after"); err != nil {
		t.Fatal(err)
	}

	clock = signedOut.Add(time.Hour) // a late notice
	cutoff := signedOut.Add(time.Second)
	signOutEverywhere(t, st, "ann", "first", cutoff)
	check := func(when string) {
		t.Helper()
		for name, want := range map[string]bool{"before": false, "same second": false, "renewed before": false, "after": true, "renewed after": true, "bob's": true} {
			if got := works(name); got != want {
				t.Errorf("%s: token %q works: %v, want %v", when, name, got, want)
			}
		}
		for _, id := range []string{expired, before, same, renewed.ID} {
			if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_events WHERE user_id='ann' AND action='service.token_revoked' AND resource=?`, id); err != nil || n != 1 {
				t.Errorf("%s: %d revocation events of %s, want 1: %v", when, n, id, err)
			}
		}
		if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_events WHERE action='service.token_revoked'`); err != nil || n != 4 {
			t.Errorf("%s: %d revocation events, want 4: %v", when, n, err)
		}
	}
	check("late notice")
	if _, err := d.RenewServiceToken(ctx, "ann", expired, "revived"); !errors.Is(err, drive.ErrInvalid) {
		t.Errorf("an expired token from before the sign-out was renewed: %v", err)
	}
	signOutEverywhere(t, st, "ann", "second", cutoff)
	check("repeated notice")
}

// A notice for another organisation counts the live tokens it left, not those that have expired
// or were revoked: they are no reason for an alert.
func TestSignOutElsewhereCountsLiveServiceTokens(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	ssoManagers(t, st, w, "ann")
	now := time.Now()
	elsewhere := func(jti string) int {
		t.Helper()
		d.SetClock(func() time.Time { return now })
		left, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "another-org", now, drive.LinksRevoked, store.LogoutToken{JTI: jti, Expires: now.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return left
	}
	create := func(name string, at time.Time) string {
		t.Helper()
		d.SetClock(func() time.Time { return at })
		id, err := d.CreateServiceToken(ctx, "ann", w.ID, name, "reader", name)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	create("expired", now.Add(-drive.ServiceTokenMaxTTL-time.Hour))
	if left := elsewhere("1"); left != 0 {
		t.Fatalf("%d left with only an expired token, want 0", left)
	}
	live := create("live", now.Add(-time.Hour))
	if left := elsewhere("2"); left != 1 {
		t.Fatalf("%d left with one live token, want 1", left)
	}
	if err := d.RevokeServiceToken(ctx, "ann", live); err != nil {
		t.Fatal(err)
	}
	if left := elsewhere("3"); left != 0 {
		t.Fatalf("%d left after the token was revoked, want 0", left)
	}
}

// A token of an older release was dated by this server's clock, which may have been ahead. It ends
// with any sign-out everywhere, however late its date; one of this release goes by its proof.
func TestSignOutEverywhereRevokesOlderServiceTokens(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	ssoManagers(t, st, w, "ann", "bob")
	limit := time.Now().Truncate(time.Second)
	for i, ahead := range []time.Duration{-time.Hour, 0, 5 * time.Minute, 24 * time.Hour} {
		for _, user := range []string{"ann", "bob"} {
			id := fmt.Sprintf("0c5f0e7e-0000-4000-8000-00000000000%d", i) // as uuid.NewString makes them
			if err := drive.ExecSQL(ctx, d, `INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,org_id) VALUES(?,?,?,'Old','reader',?,?,(SELECT org_id FROM drive_workspaces WHERE id=?))`, id+user, user, w.ID, id+user, limit.Add(ahead+drive.ServiceTokenMaxTTL).Unix(), w.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	later := signInAt(t, d, "ann", "sid-new", limit)
	if _, err := d.CreateServiceToken(later.ctx, "ann", w.ID, "New", "reader", "new"); err != nil {
		t.Fatal(err)
	}
	renewed, err := d.RenewServiceToken(later.ctx, "ann", "0c5f0e7e-0000-4000-8000-000000000000ann", "renewed")
	if err != nil {
		t.Fatal(err)
	}
	for _, jti := range []string{"first", "repeated"} {
		signOutEverywhere(t, st, "ann", jti, limit)
		for q, want := range map[string]int{
			`SELECT COUNT(*) FROM drive_service_tokens WHERE revoked=false AND user_id='ann' AND name='Old' AND id<>'` + renewed.ID + `'`: 0,
			`SELECT COUNT(*) FROM drive_service_tokens WHERE revoked=false AND user_id='ann'`:                                             2,
			`SELECT COUNT(*) FROM drive_service_tokens WHERE revoked=false AND user_id='bob'`:                                             4,
			`SELECT COUNT(*) FROM drive_events WHERE user_id='ann' AND action='service.token_revoked'`:                                    3,
		} {
			if n, err := drive.QueryInt(ctx, d, q); err != nil || n != want {
				t.Errorf("%s: %s: %d, want %d: %v", jti, q, n, want, err)
			}
		}
	}
	for _, token := range []string{"new", "renewed"} {
		if _, _, err := d.ServiceToken(ctx, token); err != nil {
			t.Errorf("%s, from after the sign-out: %v", token, err)
		}
	}
}

// An ordinary sign-out, of one login or of the account's browser sessions, ends no service token.
func TestOrdinarySignOutKeepsServiceTokens(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	ssoManagers(t, st, w, "ann")
	fence := time.Now().Add(store.SSOLogoutFence)
	for name, end := range map[string]func(a approver) error{
		"session": func(a approver) error { return st.Sessions().EndSession(ctx, a.hash) },
		"sid": func(a approver) error {
			_, err := st.Sessions().EndSSOSession(ctx, a.sid, "", fence, store.LogoutToken{})
			return err
		},
		"subject": func(a approver) error {
			return st.Sessions().EndSSOSubject(ctx, "kysignon", "sub-ann", time.Now(), fence, store.LogoutToken{})
		},
	} {
		a := signIn(t, d, "ann", "sid-"+name)
		if name == "subject" {
			a = signIn(t, d, "ann", "")
		}
		// Created outside a login: the subject fence of another case must not decide this one.
		if _, err := d.CreateServiceToken(ctx, "ann", w.ID, name, "reader", name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := end(a); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, _, err := d.ServiceToken(ctx, name); err != nil {
			t.Errorf("a sign-out by %s ended a service token: %v", name, err)
		}
	}
}

// issuers are the ways ann issues what a sign-out everywhere ends, through the sign-in in ctx.
func issuers(d *drive.Store, w drive.Workspace) map[string]func(ctx context.Context, n int) error {
	return map[string]func(ctx context.Context, n int) error{
		"create": func(ctx context.Context, n int) error {
			_, err := d.CreateServiceToken(ctx, "ann", w.ID, "Script", "reader", fmt.Sprint("created-", n))
			return err
		},
		// Bob's token: revoking ann's tokens does not touch its row.
		"renew": func(ctx context.Context, n int) error {
			_, err := d.RenewServiceToken(ctx, "ann", fmt.Sprint("bobs-", n), fmt.Sprint("renewed-", n))
			return err
		},
		"computer": func(ctx context.Context, _ int) error {
			_, err := d.ApproveLink(ctx, "ann", "Laptop", "linux", challengeOf(verifier), "http://127.0.0.1:8080/cb")
			return err
		},
		"phone": func(ctx context.Context, _ int) error { _, err := d.ApprovePhone(ctx, "ann"); return err },
	}
}

// grants are ann's issuers through a sign-in last proved at proved(), and alive counts what is
// left of a proof before limit.
func grants(t *testing.T, st store.Store, w drive.Workspace, proved func() time.Time) (names []string, issue map[string]func(n int) error, alive func(limit time.Time) int) {
	t.Helper()
	d, ctx := st.Drive(), context.Background()
	ssoManagers(t, st, w, "ann", "bob")
	ann := signIn(t, d, "ann", "sid-ann")
	issue = map[string]func(n int) error{}
	for name, f := range issuers(d, w) {
		issue[name] = func(n int) error {
			return f(drive.WithLogin(ctx, drive.Login{TokenHash: ann.hash, SSOSID: ann.sid, At: proved()}), n)
		}
	}
	return []string{"create", "renew", "computer", "phone"}, issue, func(limit time.Time) int {
		t.Helper()
		n, err := drive.QueryInt(ctx, d, `SELECT (SELECT COUNT(*) FROM drive_service_tokens WHERE user_id='ann' AND revoked=false AND expires-7776000<?)+(SELECT COUNT(*) FROM drive_device_codes WHERE user_id='ann' AND login_at<?)`, limit.Unix(), limit.Unix())
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
}

func bobsToken(t *testing.T, d *drive.Store, w drive.Workspace, n int) {
	t.Helper()
	if err := drive.ExecSQL(context.Background(), d, `INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,org_id) VALUES(?,'bob',?,'Bob','reader',?,?,(SELECT org_id FROM drive_workspaces WHERE id=?))`, fmt.Sprint("bobs-", n), w.ID, fmt.Sprint("bobs-", n), time.Now().Add(24*time.Hour).Unix(), w.ID); err != nil {
		t.Fatal(err)
	}
}

// A token or link code whose transaction is open while the sign-out is handled, held at each of
// its clock readings in turn, does not outlive it. SQLite has one connection, so there the
// sign-out waits for the open transaction; on PostgreSQL it commits first.
func TestSignOutEverywhereMeetsAnOpenGrant(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"create", "renew", "computer", "phone"} {
		for _, moves := range []bool{false, true} { // whether the clock has moved on when the grant goes on
			t.Run(fmt.Sprintf("%s/moves=%v", name, moves), func(t *testing.T) {
				t.Parallel()
				for held := int64(1); ; held++ {
					st, w, _ := fixture(t)
					d := st.Drive()
					at := time.Now().Truncate(time.Second)
					_, issue, alive := grants(t, st, w, func() time.Time { return at })
					bobsToken(t, d, w, 0)
					limit := at.Add(time.Second)
					var readings atomic.Int64
					var signedOut atomic.Bool
					entered, handled := make(chan struct{}), make(chan struct{})
					d.SetClock(func() time.Time {
						if readings.Add(1) == held {
							close(entered)
							select {
							case <-handled:
							case <-time.After(300 * time.Millisecond):
							}
							return at
						}
						if moves && signedOut.Load() {
							return at.Add(2 * time.Second)
						}
						return at
					})
					done := make(chan error, 1)
					go func() { done <- issue[name](0) }()
					select {
					case <-entered:
					case err := <-done: // fewer readings than held: every one has been tried
						if err != nil || held == 1 {
							t.Fatalf("grant alone, holding reading %d: %v", held, err)
						}
						return
					}
					signOutEverywhere(t, st, "ann", "everywhere", limit)
					signedOut.Store(true)
					close(handled)
					if err := <-done; err != nil && !errors.Is(err, drive.ErrDenied) {
						t.Fatalf("held at reading %d: %v", held, err)
					}
					if n := alive(limit); n != 0 {
						t.Fatalf("held at reading %d: %d grant(s) from before the sign-out are alive", held, n)
					}
				}
			})
		}
	}
}

// A sign-out's own second counts to its end: what the account issues in it after the notice was
// handled is refused, in the next second it works. Another account is not held up.
func TestSignOutEverywhereRefusesItsOwnSecond(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d := st.Drive()
	at := time.Now().Truncate(time.Second)
	limit, clock := at.Add(time.Second), at
	names, issue, alive := grants(t, st, w, func() time.Time { return clock })
	bobsToken(t, d, w, 0)
	d.SetClock(func() time.Time { return clock })
	signOutEverywhere(t, st, "ann", "everywhere", limit)
	signOutEverywhere(t, st, "ann", "an older one, late", limit.Add(-time.Hour))
	clock = limit.Add(-time.Millisecond)
	for _, name := range names {
		if err := issue[name](0); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s in the sign-out's second: %v, want ErrDenied", name, err)
		}
	}
	if _, err := d.CreateServiceToken(context.Background(), "bob", w.ID, "Bob", "reader", "bob"); err != nil {
		t.Errorf("another account: %v", err)
	}
	clock = limit
	for _, name := range names {
		if err := issue[name](0); err != nil {
			t.Errorf("%s in the next second: %v", name, err)
		}
	}
	if n := alive(limit); n != 0 {
		t.Errorf("%d grant(s) from before the sign-out are alive", n)
	}
	if n := alive(limit.Add(time.Second)); n != len(names) {
		t.Errorf("%d grants from after the sign-out are alive, want %d", n, len(names))
	}
}

// What a session issues counts from the last proof of who is behind it, so a session from before
// a sign-out everywhere leaves nothing behind, whether its own logout or the notice comes late.
// A session from after the sign-out works, and so does an older one confirmed again since. This
// server's clock, minutes ahead of KyIdentity's or behind it, changes none of that.
func TestSignOutEverywhereCoversOlderSessions(t *testing.T) {
	t.Parallel()
	for i := range 6 {
		noticeFirst, ahead := i%2 == 0, []time.Duration{0, 4 * time.Minute, -4 * time.Minute}[i/2]
		t.Run(fmt.Sprintf("noticeFirst=%v/clock=%v", noticeFirst, ahead), func(t *testing.T) {
			t.Parallel()
			st, w, _ := fixture(t)
			d, ctx := st.Drive(), context.Background()
			ssoManagers(t, st, w, "ann", "bob")
			limit := time.Now().Truncate(time.Second) // the end of the sign-out's second
			clock := limit.Add(-time.Minute)
			d.SetClock(func() time.Time { return clock.Add(ahead) })
			old := signInAt(t, d, "ann", "sid-old", limit.Add(-time.Hour))
			confirmed := drive.WithLogin(ctx, drive.Login{TokenHash: old.hash, SSOSID: old.sid, At: limit.Add(-time.Hour), Proved: limit.Add(-time.Second)})
			if noticeFirst {
				signOutEverywhere(t, st, "ann", "everywhere", limit)
			}
			clock = limit.Add(2 * time.Second)
			n := 0
			all := func(ctx context.Context, want error) {
				t.Helper()
				for name, f := range issuers(d, w) {
					n++
					bobsToken(t, d, w, n)
					if err := f(ctx, n); !errors.Is(err, want) {
						t.Errorf("%s: %v, want %v", name, err, want)
					}
				}
			}
			var denied error
			if noticeFirst {
				denied = drive.ErrDenied
			}
			all(old.ctx, denied)
			all(confirmed, denied)
			var linked []string
			if !noticeFirst {
				for _, grant := range []string{"desktop", "phone"} {
					token, _, err := redeemFor(t, d, old, grant)
					if err != nil {
						t.Fatal(err)
					}
					linked = append(linked, token)
				}
				// One linked before devices kept the time of their sign-in has 0.
				if err := drive.ExecSQL(ctx, d, `UPDATE drive_devices SET login_at=0 WHERE id=(SELECT MIN(id) FROM drive_devices WHERE user_id='ann')`); err != nil {
					t.Fatal(err)
				}
				signOutEverywhere(t, st, "ann", "everywhere", limit)
			}
			left := func() int {
				t.Helper()
				n, err := drive.QueryInt(ctx, d, `SELECT (SELECT COUNT(*) FROM drive_service_tokens WHERE user_id='ann' AND revoked=false)+(SELECT COUNT(*) FROM drive_device_codes WHERE user_id='ann')+(SELECT COUNT(*) FROM drive_devices WHERE user_id='ann' AND revoked_at=0)`)
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
			if n := left(); n != 0 {
				t.Errorf("%d grant(s) of the older session are alive", n)
			}
			for _, token := range linked {
				if _, err := d.DeviceUser(ctx, token, anyKey); !errors.As(err, new(drive.ErrDeviceRevoked)) {
					t.Errorf("a device the older session linked: %v, want revoked", err)
				}
			}
			all(drive.WithLogin(ctx, drive.Login{TokenHash: old.hash, SSOSID: old.sid, At: limit.Add(-time.Hour), Proved: limit}), nil)
			if n := left(); n != 4 {
				t.Errorf("%d grants after the older session was confirmed again, want 4", n)
			}
			signOutEverywhere(t, st, "ann", "repeated", limit)
			if n := left(); n != 4 {
				t.Errorf("%d of them after the notice was repeated, want 4", n)
			}
			if _, err := st.Sessions().EndSSOSession(ctx, "sid-old", "", time.Now().Add(store.SSOLogoutFence), store.LogoutToken{}); err != nil {
				t.Fatal(err)
			}
			all(old.ctx, drive.ErrDenied)
			later := signInAt(t, d, "ann", "sid-new", limit)
			all(later.ctx, nil)
			for _, grant := range []string{"desktop", "phone"} {
				token, _, err := redeemFor(t, d, later, grant)
				if err != nil {
					t.Fatal(err)
				}
				linked = append(linked, token)
			}
			signOutEverywhere(t, st, "ann", "again", limit)
			if n := left(); n != 10 { // two devices and their spent codes more; the logout took the confirmed session's two
				t.Errorf("%d grants, want 10", n)
			}
			for _, token := range linked[len(linked)-2:] {
				if _, err := d.DeviceUser(ctx, token, anyKey); err != nil {
					t.Errorf("a device linked after the sign-out: %v", err)
				}
			}
		})
	}
}

// The same with nothing held: grants made by several requests at once while sign-outs arrive.
func TestSignOutEverywhereRacesGrants(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d := st.Drive()
	names, issue, alive := grants(t, st, w, time.Now)
	const rounds, each = 4, 3
	for n := range rounds * each {
		bobsToken(t, d, w, n)
	}
	for round := range rounds {
		// Each round starts late in a second, so that grants fall on both sides of its end.
		time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1900 * time.Millisecond)))
		limit := time.Now().Truncate(time.Second).Add(time.Second)
		var wg sync.WaitGroup
		for _, name := range names {
			for i := range each {
				wg.Go(func() {
					time.Sleep(time.Duration(i) * 50 * time.Millisecond)
					if err := issue[name](round*each + i); err != nil && !errors.Is(err, drive.ErrDenied) {
						t.Errorf("%s: %v", name, err)
					}
				})
			}
		}
		wg.Go(func() { signOutEverywhere(t, st, "ann", fmt.Sprint("round-", round), limit) })
		wg.Wait()
		if n := alive(limit); n != 0 {
			t.Fatalf("round %d: %d grant(s) from before the sign-out are alive", round, n)
		}
	}
}

// A KyIdentity restored from a backup (expire) revokes them as well.
func TestSignInAgainRevokesServiceTokens(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d, ctx := st.Drive(), context.Background()
	ssoManagers(t, st, w, "ann")
	if _, err := d.CreateServiceToken(ctx, "ann", w.ID, "backup", "reader", "backup"); err != nil {
		t.Fatal(err)
	}
	token := store.LogoutToken{JTI: "restored", Expires: time.Now().Add(time.Hour)}
	if _, err := st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", time.Now().Add(2*time.Second), drive.LinksExpired, token); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.ServiceToken(ctx, "backup"); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("the token still works: %v", err)
	}
}
