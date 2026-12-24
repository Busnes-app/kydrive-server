package drive_test

import (
	"context"
	"fmt"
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
			if err := e.st.Users().RevokeDirectoryCredentials(ctx, "ann"); err != nil {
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
			for action, want := range map[string]int{"device.expired": 2, "service.token_revoked": 1, "device.revoked": 0} {
				if n := count(fmt.Sprintf(`SELECT COUNT(*) FROM drive_events WHERE user_id='ann' AND action='%s'`, action)); n != want {
					t.Fatalf("%d events %s, want %d", n, action, want)
				}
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
