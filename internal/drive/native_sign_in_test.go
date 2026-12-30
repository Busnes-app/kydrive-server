package drive_test

import (
	"crypto/elliptic"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// phones is an org-a member who signs in on phones, with the server's clock in the test's hands.
type phones struct {
	*orgs
	st  store.Store
	now time.Time
}

func newPhones(t *testing.T) *phones {
	t.Helper()
	return phonesOn(t, poolOrgs(t))
}

func phonesOn(t *testing.T, o *orgs) *phones {
	t.Helper()
	o.t = t
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-'||id WHERE org_id<>?`, drive.TestStaffOrg)
	st, err := store.Open(o.ctx, o.cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &phones{orgs: o, st: st, now: time.Now().Truncate(time.Second)}
	clock := func() time.Time { return p.now }
	o.d.SetClock(clock)
	st.Drive().SetClock(clock)
	return p
}

func (p *phones) in(key []byte, sid string) drive.PhoneSignIn {
	return drive.PhoneSignIn{User: "a1", SID: sid, IssuedAt: p.now, Name: "Pixel", Platform: "android", Key: key,
		Binding: "binding of " + sid, BindingUntil: p.now.Add(5 * time.Minute)}
}

func (p *phones) signIn(t *testing.T, in drive.PhoneSignIn) (token, id string) {
	t.Helper()
	token, id, err := p.d.SignInPhone(p.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return token, id
}

func parsed(t *testing.T, der []byte) *drive.DeviceKey {
	t.Helper()
	k, err := drive.ParseDeviceKey(der)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// signedWith accepts a request only if the row holds this key.
func signedWith(t *testing.T, der []byte) func(string, *drive.DeviceKey) error {
	want := parsed(t, der)
	return func(_ string, have *drive.DeviceKey) error {
		if have == nil || !have.Equal(want) {
			return errWrongKey
		}
		return nil
	}
}

var errWrongKey = errors.New("wrong key")

// says is the answer to a request with token and key: on an ordinary route, on one that reads, and on
// one that also answers once the sign-in is over.
func (p *phones) says(t *testing.T, token string, key []byte) [3]error {
	t.Helper()
	var out [3]error
	verify := signedWith(t, key)
	_, out[0] = p.d.DeviceAuth(p.ctx, token, verify)
	_, out[1] = p.d.DeviceAuth(drive.WithReadOnly(p.ctx), token, verify)
	_, out[2] = p.d.DeviceAuth(drive.WithReadOnlySignedOut(p.ctx), token, verify)
	return out
}

func (p *phones) wants(t *testing.T, what, token string, key []byte, want ...error) {
	t.Helper()
	for i, err := range p.says(t, token, key) {
		if !errors.Is(err, want[i]) {
			t.Fatalf("%s, route %d: %v, want %v", what, i, err, want[i])
		}
	}
}

func (p *phones) signedIn(t *testing.T, what, token string, key []byte) {
	t.Helper()
	p.wants(t, what, token, key, drive.ErrReadOnly, nil, nil)
}

func (p *phones) signedOut(t *testing.T, what, token string, key []byte) {
	t.Helper()
	p.wants(t, what, token, key, drive.ErrReadOnly, drive.ErrSignInAgain, nil)
}

func (p *phones) revoked(t *testing.T, what, token string, key []byte, wipe bool) {
	t.Helper()
	for i, err := range p.says(t, token, key) {
		var r drive.ErrDeviceRevoked
		if !errors.As(err, &r) || r.Wipe != wipe {
			t.Fatalf("%s, route %d: %v, want revoked, wipe %v", what, i, err, wipe)
		}
	}
}

// A sign-in opens files for a day. The link outlives it, so the phone is still told of a revocation.
func TestPhoneSignInLastsADay(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	_, key := deviceKey(t, elliptic.P256())
	start := p.now
	in := p.in(key, "sid")
	in.IssuedAt = start.Add(-time.Hour) // counted from KyIdentity's time of it
	token, id := p.signIn(t, in)
	p.signedIn(t, "new", token, key)
	who, err := p.d.DeviceAuth(drive.WithReadOnly(p.ctx), token, anyKey)
	if err != nil || who.UserID != "a1" || who.DeviceID != id || who.OrgID != "org-a" || !who.ReadOnly || who.ExportOnly || !who.SignInUntil.Equal(start.Add(23*time.Hour)) {
		t.Fatalf("%+v %v", who, err)
	}
	if _, err := p.d.DeviceAuth(drive.WithExportReads(p.ctx), token, anyKey); !errors.Is(err, drive.ErrReadOnly) {
		t.Fatalf("an export route opened: %v", err)
	}
	p.now = start.Add(23*time.Hour - time.Second)
	p.signedIn(t, "a second before the end", token, key)
	p.now = start.Add(23 * time.Hour)
	p.signedOut(t, "at the end", token, key)
	if who, err = p.d.DeviceAuth(drive.WithReadOnlySignedOut(p.ctx), token, anyKey); err != nil || !who.SignInUntil.IsZero() {
		t.Fatalf("%+v %v", who, err)
	}
	p.now = start.Add(5 * 24 * time.Hour)
	p.signedOut(t, "days later", token, key)
	if err := p.d.RevokeDevice(p.ctx, "a1", id, true, false); err != nil {
		t.Fatal(err)
	}
	p.revoked(t, "revoked long after its sign-in", token, key, true)
}

func TestPhoneSignInRefuses(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	_, p384 := deviceKey(t, elliptic.P384())
	for what, change := range map[string]func(*drive.PhoneSignIn){
		"key": func(in *drive.PhoneSignIn) { in.Key = p384 }, "no SID": func(in *drive.PhoneSignIn) { in.SID = "" },
		"no time": func(in *drive.PhoneSignIn) { in.IssuedAt = time.Time{} }, "platform": func(in *drive.PhoneSignIn) { in.Platform = "linux" },
		"browser": func(in *drive.PhoneSignIn) { in.Platform = drive.VaultBrowserPlatform }, "name": func(in *drive.PhoneSignIn) { in.Name = "" },
	} {
		in := p.in(devKey, "sid")
		change(&in)
		if _, _, err := p.d.SignInPhone(p.ctx, in); !errors.Is(err, drive.ErrInvalid) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	in := p.in(devKey, "sid")
	in.User = "a-gone"
	if _, _, err := p.d.SignInPhone(p.ctx, in); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("an inactive member: %v", err)
	}
	if n := p.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 0 {
		t.Fatalf("%d links made", n)
	}
	st, _, _ := fixture(t)
	if _, _, err := st.Drive().SignInPhone(p.ctx, p.in(devKey, "sid")); !errors.Is(err, drive.ErrInvalid) {
		t.Fatalf("self-hosted: %v", err)
	}
}

// Thirty daily sign-ins stay one device. The limits of the link start anew, its date does not.
func TestPhoneRenewsItsLink(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	_, key := deviceKey(t, elliptic.P256())
	token, id := p.signIn(t, p.in(key, "sid"))
	created := p.str(t, `SELECT created FROM drive_devices`)
	for range 40 {
		p.now = p.now.Add(24 * time.Hour)
		p.signedOut(t, "the next day", token, key)
		who, have, err := p.d.RenewablePhone(p.ctx, id, signedWith(t, key))
		if err != nil || who.UserID != "a1" || who.DeviceID != id || !have.Equal(parsed(t, key)) {
			t.Fatalf("%+v %v", who, err)
		}
		_, next := deviceKey(t, elliptic.P256())
		in := p.in(next, "sid-"+p.now.String())
		in.Renew, in.RenewKey = id, have
		newToken, same := p.signIn(t, in)
		if same != id {
			t.Fatal("a second device")
		}
		p.wants(t, "the token before", token, key, drive.ErrSignInAgain, drive.ErrSignInAgain, drive.ErrSignInAgain)
		p.wants(t, "the token before with the new key", token, next, errWrongKey, errWrongKey, errWrongKey)
		p.wants(t, "the new token with the key before", newToken, key, errWrongKey, errWrongKey, errWrongKey)
		p.signedIn(t, "renewed", newToken, next)
		p.wants(t, "the token before, once the new one was used", token, key, drive.ErrDenied, drive.ErrDenied, drive.ErrDenied)
		token, key = newToken, next
	}
	if got := p.str(t, `SELECT created FROM drive_devices`); got != created {
		t.Fatalf("the link's date moved from %s to %s", created, got)
	}
	if n := p.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='device.linked'`); n != 1 {
		t.Fatalf("%d links in the activity", n)
	}
}

// The answer to a renewal is lost. The phone still has its token and key from before: they open
// nothing, but tell it of a revocation, and it signs in again on the same link with either key.
func TestPhoneRenewalAnswerLost(t *testing.T) {
	t.Parallel()
	for _, tries := range []int{1, 2} {
		p := newPhones(t)
		_, key := deviceKey(t, elliptic.P256())
		token, id := p.signIn(t, p.in(key, "sid"))
		held := key
		for i := range tries {
			_, next := deviceKey(t, elliptic.P256())
			in := p.in(next, "lost-"+string(rune('a'+i)))
			in.Renew, in.RenewKey = id, parsed(t, held)
			p.signIn(t, in)
			held = next
		}
		p.wants(t, "the pair from before", token, key, drive.ErrSignInAgain, drive.ErrSignInAgain, drive.ErrSignInAgain)
		if _, _, err := p.d.RenewablePhone(p.ctx, id, signedWith(t, key)); !errors.Is(err, errWrongKey) {
			t.Fatalf("the key from before renews: %v", err)
		}
		// Without naming the link, the same key finds it.
		again, same := p.signIn(t, p.in(held, "again"))
		if same != id || p.count(t, `SELECT COUNT(*) FROM drive_devices`) != 1 {
			t.Fatal("a second device")
		}
		p.wants(t, "still the pair from before", token, key, drive.ErrSignInAgain, drive.ErrSignInAgain, drive.ErrSignInAgain)
		if err := p.d.RevokeDevice(p.ctx, "a1", id, true, false); err != nil {
			t.Fatal(err)
		}
		p.revoked(t, "revoked, asked with the pair from before", token, key, true)
		p.revoked(t, "revoked", again, held, true)
		var r drive.ErrDeviceRevoked
		if _, _, err := p.d.RenewablePhone(p.ctx, id, signedWith(t, held)); !errors.As(err, &r) || !r.Wipe {
			t.Fatalf("a revoked link renews: %v", err)
		}
		if _, _, err := p.d.RenewablePhone(p.ctx, id, signedWith(t, devKey)); !errors.Is(err, errWrongKey) {
			t.Fatalf("anybody is told of a revocation: %v", err)
		}
		in := p.in(held, "after")
		in.Renew, in.RenewKey = id, parsed(t, held) // revoked since RenewablePhone
		if _, _, err := p.d.SignInPhone(p.ctx, in); !errors.Is(err, drive.ErrSignInAgain) {
			t.Fatalf("a revoked link was renewed: %v", err)
		}
		// Both pairs are still told once the account and its rows are gone.
		p.now = p.now.Add(40 * 24 * time.Hour)
		if err := p.st.Users().DeleteDirectoryUser(p.ctx, "a1", 0, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if n := p.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 0 {
			t.Fatalf("%d rows left", n)
		}
		p.revoked(t, "deleted, the pair from before", token, key, true)
		p.revoked(t, "deleted", again, held, true)
	}
}

func TestPhoneRenewalNeedsItsLink(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	_, key := deviceKey(t, elliptic.P256())
	_, id := p.signIn(t, p.in(key, "sid"))
	other := p.device(t, "a1", "laptop", "linux", 0, 0)
	for _, unknown := range []string{"", "nothing", other} {
		if _, _, err := p.d.RenewablePhone(p.ctx, unknown, anyKey); !errors.Is(err, drive.ErrNotFound) {
			t.Fatalf("%q: %v", unknown, err)
		}
	}
	// Renewed since: the key the request was verified with is not the link's any more.
	in := p.in(devKey, "late")
	in.Renew, in.RenewKey = id, parsed(t, devKey)
	if _, _, err := p.d.SignInPhone(p.ctx, in); !errors.Is(err, drive.ErrSignInAgain) {
		t.Fatalf("renewed with another key: %v", err)
	}
	// Another account's sign-in never takes the link over.
	in = p.in(key, "a2")
	in.User, in.Renew, in.RenewKey = "a2", id, parsed(t, key)
	if _, got := p.signIn(t, in); got == id {
		t.Fatal("a2 has a1's link")
	}
	// Its time is up: the next sign-in makes a new one.
	p.now = p.now.Add(drive.HostedNativeDeviceHard)
	who, have, err := p.d.RenewablePhone(p.ctx, id, signedWith(t, key))
	if err != nil || who != (drive.DevicePrincipal{}) || have != nil {
		t.Fatalf("%+v %v", who, err)
	}
	in = p.in(key, "new")
	in.Renew, in.RenewKey = id, parsed(t, key)
	if _, got := p.signIn(t, in); got == id {
		t.Fatal("a link that ran out was renewed")
	}
}

// KyIdentity's logouts end the sign-in and never the link, also when they race the exchange.
func TestLogoutEndsThePhoneSignIn(t *testing.T) {
	t.Parallel()
	for what, end := range map[string]func(p *phones) error{
		"session": func(p *phones) error {
			_, err := p.st.Sessions().EndSSOSession(p.ctx, "sid", "org-a", p.now.Add(time.Minute), store.LogoutToken{})
			return err
		},
		"subject": func(p *phones) error {
			return p.st.Sessions().EndSSOSubject(p.ctx, "kysignon", "sub-a1", p.now.Add(500*time.Millisecond), p.now.Add(time.Minute), store.LogoutToken{})
		},
	} {
		t.Run(what, func(t *testing.T) {
			p := newPhones(t)
			_, key := deviceKey(t, elliptic.P256())
			token, id := p.signIn(t, p.in(key, "sid"))
			in := p.in(devKey, "sid-2")
			in.User = "a2"
			others, _ := p.signIn(t, in)
			if err := end(p); err != nil {
				t.Fatal(err)
			}
			p.signedOut(t, "signed out", token, key)
			if _, err := p.d.ClaimPhoneBinding(p.ctx, token); !errors.Is(err, drive.ErrNotFound) {
				t.Fatalf("its keyring binding is left: %v", err)
			}
			p.signedIn(t, "somebody else", others, devKey)
			// The fence is gone, and the sign-in stays over.
			p.now = p.now.Add(time.Hour)
			if err := p.d.PruneDevices(p.ctx, p.now); err != nil {
				t.Fatal(err)
			}
			p.signedOut(t, "after the fence", token, key)
			in = p.in(key, "sid-3")
			in.Renew, in.RenewKey = id, parsed(t, key)
			again, _ := p.signIn(t, in)
			p.signedIn(t, "signed in again", again, key)
		})
		t.Run(what+" before the exchange", func(t *testing.T) {
			p := newPhones(t)
			if err := end(p); err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.d.SignInPhone(p.ctx, p.in(devKey, "sid")); !errors.Is(err, drive.ErrSignInAgain) {
				t.Fatalf("%v", err)
			}
			if n := p.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 0 {
				t.Fatalf("%d links", n)
			}
		})
		t.Run(what+" during the exchange", func(t *testing.T) {
			p := newPhones(t)
			_, key := deviceKey(t, elliptic.P256())
			during := func(in drive.PhoneSignIn) {
				t.Helper()
				p.d.SetAfterRedeemHook(func() {
					if err := end(p); err != nil {
						t.Error(err)
					}
				})
				if _, _, err := p.d.SignInPhone(p.ctx, in); !errors.Is(err, drive.ErrSignInAgain) {
					t.Fatalf("%v", err)
				}
				p.d.SetAfterRedeemHook(nil)
			}
			during(p.in(key, "sid"))
			if n := p.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 0 {
				t.Fatalf("%d links", n)
			}
			p.exec(t, `DELETE FROM sso_logouts`)
			p.exec(t, `DELETE FROM sso_subject_logouts`)
			token, id := p.signIn(t, p.in(key, "first"))
			_, next := deviceKey(t, elliptic.P256())
			in := p.in(next, "sid")
			in.Renew, in.RenewKey = id, parsed(t, key)
			during(in)
			p.wants(t, "the pair before", token, key, drive.ErrSignInAgain, drive.ErrSignInAgain, drive.ErrSignInAgain)
			if n := p.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sign_in_until=0 AND sign_in_binding=''`); n != 1 {
				t.Fatal("the renewed sign-in is open")
			}
		})
	}
}

// A release before schema 67 may share the database while replicas are replaced. It looks tokens up by
// their bare hash, and deletes the record of a logout without ending the sign-ins it covers.
func TestOlderReleaseAndPhoneLinks(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	drive.AdmitOlderProgramsForTest(p.d, true)
	_, key := deviceKey(t, elliptic.P256())
	_, next := deviceKey(t, elliptic.P256())
	token, id := p.signIn(t, p.in(key, "first"))
	in := p.in(next, "second")
	in.Renew, in.RenewKey = id, parsed(t, key)
	renewed, _ := p.signIn(t, in)
	unseen := func(when, table string) {
		t.Helper()
		for _, tok := range []string{token, renewed} {
			if n := p.count(t, `SELECT COUNT(*) FROM `+table+` WHERE hash=?`, drive.TokenHash(tok)); n != 0 {
				t.Fatalf("%s: an older release finds the link", when)
			}
		}
	}
	unseen("renewed", "drive_devices")
	laptop := p.device(t, "a1", "laptop", "linux", 0, 0)
	for what, c := range map[string]struct{ made, gone string }{
		"session": {`INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES('SID','org-a',?)`, `DELETE FROM sso_logouts`},
		"any org": {`INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES('SID','',?)`, `DELETE FROM sso_logouts`},
		"subject": {`INSERT INTO sso_subject_logouts(provider,subject,cutoff,expires_at) VALUES('kysignon','sub-a1',?,?)`, `DELETE FROM sso_subject_logouts`},
	} {
		sid := "sid-" + what
		in := p.in(next, sid)
		in.Renew, in.RenewKey = id, parsed(t, next)
		renewed, _ = p.signIn(t, in)
		in = p.in(devKey, "other-"+what)
		in.User = "a2"
		others, _ := p.signIn(t, in)
		p.signedIn(t, what, renewed, next)
		args := []any{p.now.UTC()}
		if what == "subject" {
			args = []any{p.now.Add(500 * time.Millisecond).UTC(), p.now.UTC()}
		}
		p.exec(t, strings.ReplaceAll(c.made, "SID", sid), args...)
		p.signedOut(t, what+", recorded", renewed, next)
		p.exec(t, c.gone)
		p.signedOut(t, what+", its record deleted", renewed, next)
		if _, err := p.d.ClaimPhoneBinding(p.ctx, renewed); !errors.Is(err, drive.ErrNotFound) {
			t.Fatalf("%s: the binding is left: %v", what, err)
		}
		p.signedIn(t, what+", somebody else", others, devKey)
		// A sign-in from after the logout is not covered by it.
		if what == "subject" {
			p.exec(t, c.made, p.now.Add(-time.Minute).UTC(), p.now.UTC())
			p.exec(t, c.gone)
			p.signedIn(t, "signed in after the logout", others, devKey)
			in := p.in(next, "later")
			in.Renew, in.RenewKey = id, parsed(t, next)
			renewed, _ = p.signIn(t, in)
			p.exec(t, c.made, p.now.Add(-time.Minute).UTC(), p.now.UTC())
			p.exec(t, c.gone)
			p.signedIn(t, "signed in after the logout", renewed, next)
		}
	}
	if _, err := p.d.DeviceAuth(p.ctx, laptop, func(string, *drive.DeviceKey) error { return nil }); err != nil {
		t.Fatalf("a computer was touched: %v", err)
	}
	if err := p.st.Users().DeleteDirectoryUser(p.ctx, "a1", 0, time.Time{}); err != nil {
		t.Fatal(err)
	}
	unseen("deleted", "drive_ended_devices")
	p.revoked(t, "deleted", renewed, next, true)
}

// That release records a deleted device under its token only. The phone may hold just the one before it,
// if the answer to its renewal was lost.
func TestOlderReleaseDeletesARenewedPhone(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		record string
		said   bool
		wipe   bool
	}{
		"wiped":      {`INSERT INTO drive_ended_devices(hash,ended,wipe) SELECT hash,CAST(? AS BIGINT),1 FROM drive_devices WHERE id=?`, true, true},
		"kept":       {`INSERT INTO drive_ended_devices(hash,ended,wipe) SELECT hash,CAST(? AS BIGINT),0 FROM drive_devices WHERE id=?`, true, false},
		"unrecorded": {``, false, false},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			p := newPhones(t)
			_, key := deviceKey(t, elliptic.P256())
			_, next := deviceKey(t, elliptic.P256())
			token, id := p.signIn(t, p.in(key, "first"))
			in := p.in(next, "second")
			in.Renew, in.RenewKey = id, parsed(t, key)
			renewed, _ := p.signIn(t, in)
			in = p.in(devKey, "other")
			in.User = "a2"
			others, _ := p.signIn(t, in)
			if c.record != "" {
				p.exec(t, c.record, p.now.Unix(), id)
			}
			p.exec(t, `DELETE FROM drive_devices WHERE id=?`, id)
			if c.said {
				p.revoked(t, "the pair before", token, key, c.wipe)
				p.revoked(t, "the new pair", renewed, next, c.wipe)
			} else {
				p.wants(t, "the pair before", token, key, drive.ErrDenied, drive.ErrDenied, drive.ErrDenied)
				p.wants(t, "the new pair", renewed, next, drive.ErrDenied, drive.ErrDenied, drive.ErrDenied)
			}
			p.signedIn(t, "somebody else", others, devKey)
		})
	}
}

// Whatever ends an account's access reaches a phone whose sign-in is long over.
func TestPhoneIsToldWhenTheAccountEnds(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	_, key := deviceKey(t, elliptic.P256())
	token, _ := p.signIn(t, p.in(key, "sid"))
	p.now = p.now.Add(3 * 24 * time.Hour)
	p.exec(t, `UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	p.wants(t, "suspended", token, key, drive.ErrOrgNotActive, drive.ErrOrgNotActive, drive.ErrOrgNotActive)
	p.exec(t, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`)
	p.signedOut(t, "active again", token, key)
	if err := drive.EndAccess(p.ctx, p.d, "a1"); err != nil {
		t.Fatal(err)
	}
	p.exec(t, `UPDATE users SET status='inactive' WHERE id='a1'`)
	p.revoked(t, "disabled", token, key, true)
}

func TestPhoneBindingIsClaimedOnce(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	token, _ := p.signIn(t, p.in(devKey, "sid"))
	if got, err := p.d.ClaimPhoneBinding(p.ctx, token); err != nil || got != "binding of sid" {
		t.Fatalf("%q %v", got, err)
	}
	gone := func(what, token string) {
		t.Helper()
		if _, err := p.d.ClaimPhoneBinding(p.ctx, token); !errors.Is(err, drive.ErrNotFound) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	gone("claimed", token)
	gone("unknown", "kyd_x")
	late, _ := p.signIn(t, p.in(devKey, "sid-2"))
	p.now = p.now.Add(5 * time.Minute)
	gone("too late", late)
	if err := p.d.PruneDevices(p.ctx, p.now); err != nil {
		t.Fatal(err)
	}
	if n := p.count(t, `SELECT COUNT(*) FROM drive_devices WHERE sign_in_binding<>''`); n != 0 {
		t.Fatal("an expired binding is kept")
	}
	in := p.in(devKey, "sid-3")
	in.Binding, in.BindingUntil = "", time.Time{}
	none, _ := p.signIn(t, in)
	gone("no handoff", none)
}
