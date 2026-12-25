package drive_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Who only has to sign in again loses what a password change in KyIdentity ends, and nothing they
// made: their guest and public links stay, with their contents. The end of the account takes them.
func TestSignInAgainKeepsLinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	apply := func(e *ended, d store.DirectoryUser) {
		e.t.Helper()
		e.rev++
		d.ID, d.Provider, d.Subject, d.Username, d.Email, d.Revision = "ann", "kysignon", "sub-ann", "ann", "ann@local.test", e.rev
		if _, err := e.st.Users().ApplyDirectoryUser(ctx, &d); err != nil {
			e.t.Fatal(err)
		}
	}
	// password runs change on an account with a local password, which a test alone turns back.
	password := func(change func(*ended) error) func(*ended) {
		return func(e *ended) {
			e.t.Helper()
			noErr(e.t, "local account", drive.ExecSQL(ctx, e.d, `UPDATE users SET sso_provider='local',password_hash='old' WHERE id='ann'`))
			noErr(e.t, "password", change(e))
			noErr(e.t, "directory account", drive.ExecSQL(ctx, e.d, `UPDATE users SET sso_provider='kysignon',password_hash='' WHERE id='ann'`))
		}
	}
	for name, c := range map[string]struct {
		end      func(e *ended)
		inactive bool // until KyIdentity sends the account again
	}{
		"two-step reset": {end: func(e *ended) {
			if err := e.mfaReset(); err != nil {
				e.t.Fatal(err)
			}
		}},
		"changed local password":  {end: password(func(e *ended) error { return e.st.Users().CompletePasswordChange(ctx, "ann", "old", "new", "") })},
		"reset local password":    {end: password(func(e *ended) error { return e.st.Users().ResetAdminPassword(ctx, "ann", "reset") })},
		"KyIdentity was restored": {end: func(e *ended) { apply(e, store.DirectoryUser{KeepFiles: true}) }, inactive: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := endedAccount(t)
			p := newPublicEnv(t, e.d)
			mine, err := e.d.EnsurePersonalWorkspace(ctx, "ann")
			noErr(t, "my files", err)
			folder, err := e.d.AddFolder(ctx, "ann", mine, "", "Out")
			noErr(t, "folder", err)
			_, guest, err := e.d.CreateGuestLink(ctx, "ann", "folder", folder.ID, time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
			noErr(t, "guest link", err)
			public, struck := p.link("ann", "public", 7, 100), p.link("ann", "struck", 7, 100)
			strike, err := e.d.RecordStrike(ctx, "admin", "ann", struck.ID, "DMCA-1")
			noErr(t, "strike", err)

			laptop, phone := e.link("desktop"), e.link("android")
			vault := drive.WithVaultBrowserDevice(ctx)
			code, err := e.d.ApproveLink(e.ann.ctx, "ann", "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), "")
			noErr(t, "approve the browser", err)
			browser, _, err := e.d.RedeemLink(vault, code, verifier, devKey)
			noErr(t, "link the browser", err)
			approveFor(t, e.d, e.ann, "desktop") // and waits
			const token = "svc_sign_in_again_test_token_0123456789012345"
			_, err = e.d.CreateServiceToken(ctx, "ann", mine, "Robot", "editor", token)
			noErr(t, "service token", err)
			gone, err := e.d.CreateServiceToken(ctx, "ann", mine, "Old robot", "editor", token+"-gone")
			noErr(t, "revoked service token", err)
			noErr(t, "revoke it", e.d.RevokeServiceToken(ctx, "ann", gone))
			count := func(q string) int {
				t.Helper()
				n, err := drive.QueryInt(ctx, e.d, q)
				noErr(t, q, err)
				return n
			}

			c.end(e)

			e.unknown("the laptop", laptop)
			e.unknown("the phone", phone)
			if _, err = e.d.DeviceUser(vault, browser, anyKey); err == nil {
				t.Fatal("the browser is still linked")
			}
			if _, _, err = e.d.ServiceToken(ctx, token); err == nil {
				t.Fatal("the service token still works")
			}
			if n := count(`SELECT COUNT(*) FROM drive_device_codes WHERE user_id='ann'`); n != 0 {
				t.Fatalf("%d codes still wait", n)
			}
			for action, want := range map[string]int{"device.expired": 2, "service.token_revoked": 2 /* one by its owner */, "device.revoked": 0} {
				if n := count(fmt.Sprintf(`SELECT COUNT(*) FROM drive_events WHERE user_id='ann' AND action='%s'`, action)); n != want {
					t.Fatalf("%d events %s, want %d", n, action, want)
				}
			}

			if n := count(`SELECT COUNT(*) FROM drive_devices WHERE platform='vault-browser' AND revoked_at>0 AND wipe=0`); n != 1 {
				t.Fatal("the browser is told more than that it is unlinked")
			}

			swept, err := e.d.SweepPublicLinks(ctx, p.staging)
			if err != nil || len(swept) != 0 {
				t.Fatalf("the sweep released %v: %v", swept, err)
			}
			serves := func(when string) {
				t.Helper()
				if _, err := e.d.GuestView(ctx, guest, "", ""); err != nil {
					t.Fatalf("%s: guest link: %v", when, err)
				}
				if got, err := p.download(public.ID); err != nil || got != "public" {
					t.Fatalf("%s: public link: %q %v", when, got, err)
				}
			}
			refuses := func(when string) {
				t.Helper()
				_, err := e.d.GuestView(ctx, guest, "", "")
				notFound(t, when+": guest link", err)
				_, err = p.download(public.ID)
				notFound(t, when+": public link", err)
			}
			if c.inactive {
				refuses("not back yet")
				apply(e, store.DirectoryUser{Active: true})
			}
			serves("signed in again")
			if n, err := e.d.RestoreStrike(ctx, "admin", strike.ID, "CN-1"); err != nil || n != 1 {
				t.Fatalf("the strike's link: %d %v", n, err)
			}

			// The end of the account reaches all of it.
			apply(e, store.DirectoryUser{})
			e.told("disabled: the laptop", laptop, true)
			apply(e, store.DirectoryUser{Active: true})
			refuses("disabled since")
			if swept, err = e.d.SweepPublicLinks(ctx, p.staging); err != nil || len(swept) != 2 {
				t.Fatalf("the sweep after the end released %v: %v", swept, err)
			}
		})
	}
}

// The upload of a public link that the sign-in's end leaves open can only be finished by its owner,
// signed in again: from then on the link serves.
func TestPublicLinkIsFinishedByALiveSignIn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := endedAccount(t)
	p := newPublicEnv(t, e.d)
	l, err := e.d.CreatePublicLink(e.ann.ctx, "ann", 4, 7, 100, 1<<20)
	noErr(t, "create", err)
	_, err = e.d.AppendPublicLink(e.ann.ctx, p.staging, "ann", l.ID, 0, 4, strings.NewReader("body"))
	noErr(t, "append", err)
	complete := func(a approver) error {
		_, err := e.d.CompletePublicLink(a.ctx, p.staging, p.blobs, "ann", l.ID)
		return err
	}
	noErr(t, "reset", e.mfaReset())
	if err = complete(e.ann); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("the ended sign-in: %v", err)
	}
	again := signInAt(t, e.d, "ann", "sid-again", time.Now().Add(2*time.Second))
	status := func(s string) {
		t.Helper()
		noErr(t, s, drive.ExecSQL(ctx, e.d, `UPDATE users SET status=? WHERE id='ann'`, s))
	}
	for _, s := range []string{"inactive", "paused"} {
		status(s)
		if err = complete(again); !errors.Is(err, drive.ErrDenied) {
			t.Fatalf("while %s: %v", s, err)
		}
	}
	if _, err = p.download(l.ID); err == nil {
		t.Fatal("the link serves")
	}
	status("active")
	noErr(t, "signed in again", complete(again))
	if got, err := p.download(l.ID); err != nil || got != "body" {
		t.Fatalf("the finished link: %q %v", got, err)
	}
}

// A reset ends what KyIdentity's clock puts before it, once. Whatever this server's clock says, an older
// sign-in ends or is refused, a newer one stays, and a repeat of the same event ends nothing more.
func TestTwoStepResetGoesByKyIdentitysClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, ahead := range map[string]time.Duration{"clocks agree": 0, "this server is 5 s behind": 5 * time.Second, "this server is 2 min ahead": -2 * time.Minute} {
		t.Run(name, func(t *testing.T) {
			e := endedAccount(t)
			at := time.Now().Add(ahead)
			noErr(t, "forget the fixture's sign-in", drive.ExecSQL(ctx, e.d, `DELETE FROM sessions`))
			held := func(what string, a approver, want int) {
				t.Helper()
				n, err := drive.QueryInt(ctx, e.d, `SELECT COUNT(*) FROM sessions WHERE token_hash='`+a.hash+`'`)
				noErr(t, what, err)
				if n != want {
					t.Fatalf("%s: %d sessions, want %d", what, n, want)
				}
			}
			login := func(hash string, issued time.Time) error {
				return e.st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: "ann", SSOSID: hash, CreatedAt: issued, ExpiresAt: time.Now().Add(time.Hour)}, "", false)
			}
			token := func(a approver, name string) string {
				t.Helper()
				mine, err := e.d.EnsurePersonalWorkspace(ctx, "ann")
				noErr(t, "my files", err)
				raw := "svc_reset_clock_test_token_0123456789012345_" + name
				_, err = e.d.CreateServiceToken(a.ctx, "ann", mine, name, "editor", raw)
				noErr(t, "service token", err)
				return raw
			}

			before := signInAt(t, e.d, "ann", "sid-before", at.Add(-2*time.Second))
			old, _, err := redeemFor(t, e.d, before, "desktop")
			noErr(t, "link before", err)
			noErr(t, "reset", e.st.Users().RevokeDirectoryCredentials(ctx, "sub-ann", at, "evt-1"))
			held("signed in before", before, 0)
			e.unknown("linked before", old)
			if err := login("in-flight", at.Add(-time.Second)); !errors.Is(err, store.ErrSSOSessionEnded) {
				t.Fatalf("a sign-in from before that arrives after: %v", err)
			}

			noErr(t, "sign in after", login("after", at.Add(2*time.Second)))
			after := signInAt(t, e.d, "ann", "sid-after", at.Add(2*time.Second))
			device, _, err := redeemFor(t, e.d, after, "desktop")
			noErr(t, "link after", err)
			robot := token(after, "after")
			for _, later := range []time.Duration{0, time.Minute, 4 * time.Hour} {
				noErr(t, "the same event again", e.st.Users().RevokeDirectoryCredentials(ctx, "sub-ann", at.Add(later), "evt-1"))
			}
			held("signed in after", after, 1)
			if _, err = e.d.DeviceUser(ctx, device, anyKey); err != nil {
				t.Fatalf("linked after: %v", err)
			}
			if _, _, err = e.d.ServiceToken(ctx, robot); err != nil {
				t.Fatalf("service token made after: %v", err)
			}

			noErr(t, "another reset", e.st.Users().RevokeDirectoryCredentials(ctx, "sub-ann", at.Add(10*time.Second), "evt-2"))
			held("signed in before the second reset", after, 0)
			e.unknown("linked before the second reset", device)
		})
	}
}

// KeepFiles only means something with an account that ends: with an active one a removal that the
// person asked for goes on.
func TestSignInAgainForAnActiveAccountKeepsTheAskedRemoval(t *testing.T) {
	t.Parallel()
	e := endedAccount(t)
	laptop := e.link("desktop")
	devices, err := e.d.Devices(context.Background(), "ann")
	noErr(t, "devices", err)
	noErr(t, "revoke with the files", e.d.RevokeDevice(context.Background(), "ann", devices[0].ID, true, false))
	e.rev++
	_, err = e.st.Users().ApplyDirectoryUser(context.Background(), &store.DirectoryUser{ID: "ann", Provider: "kysignon", Subject: "sub-ann", Username: "ann", Email: "ann@local.test", Active: true, KeepFiles: true, Revision: e.rev})
	noErr(t, "update", err)
	e.told("still asked for", laptop, true)
}
