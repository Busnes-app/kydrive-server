package drive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// However a phone's sign-in ends, its KyIdentity tokens go with it, and a refresh that was under way
// brings none back.
func TestPhoneTokensEndWithTheSignIn(t *testing.T) {
	t.Parallel()
	for what, end := range map[string]func(t *testing.T, p *phones, id string){
		"session logout": func(t *testing.T, p *phones, _ string) {
			p.exec(t, `INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES('sid','org-a',?)`, p.now.UTC())
			p.exec(t, `DELETE FROM sso_logouts`)
		},
		"unlinked": func(t *testing.T, p *phones, id string) {
			if err := p.d.RevokeDevice(p.ctx, "a1", id, false, false); err != nil {
				t.Fatal(err)
			}
		},
		"access ended": func(t *testing.T, p *phones, _ string) {
			if err := drive.EndAccess(p.ctx, p.d, "a1"); err != nil {
				t.Fatal(err)
			}
		},
		"ran out": func(t *testing.T, p *phones, _ string) {
			p.now = p.now.Add(drive.NativeSignInLife)
			if err := p.d.PruneDevices(p.ctx, p.now); err != nil {
				t.Fatal(err)
			}
		},
		"signed in again": func(t *testing.T, p *phones, _ string) {
			p.signIn(t, p.in(devKey, "next"))
		},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			p := newPhones(t)
			token, id := p.signIn(t, p.in(devKey, "sid"))
			login := drive.PhoneSignInKey(token)
			keep := func() {
				t.Helper()
				if err := p.d.SetLoginTokens(p.ctx, login, "sealed"); err != nil {
					t.Fatal(err)
				}
			}
			keep()
			if got, sealed, claimed, err := p.d.LoginTokens(p.ctx, "a1", id); err != nil || got != login || sealed != "sealed" || claimed {
				t.Fatalf("%q %q %v %v", got, sealed, claimed, err)
			}
			if _, _, _, err := p.d.LoginTokens(p.ctx, "a2", id); !errors.Is(err, drive.ErrDenied) {
				t.Fatalf("somebody else's: %v", err)
			}
			err := p.d.RefreshLoginTokens(p.ctx, login, time.Second, func(string) (bool, error) { return true, nil }, func(context.Context, string) (string, error) {
				end(t, p, id)
				return "late", nil
			})
			if !errors.Is(err, drive.ErrRefreshNotStored) {
				t.Errorf("the refresh under way: %v", err)
			}
			keep() // an exchange that is late
			if n := p.count(t, `SELECT COUNT(*) FROM drive_devices WHERE identity_tokens<>'' OR identity_refresh_state<>'idle'`); n != 0 {
				t.Error("tokens or a claim are left")
			}
			_, sealed, _, err := p.d.LoginTokens(p.ctx, "a1", id)
			if renewed := what == "signed in again"; sealed != "" || renewed && err != nil || !renewed && !errors.Is(err, drive.ErrDenied) {
				t.Errorf("afterwards: %q %v", sealed, err)
			}
		})
	}
}

// A logout that is only recorded so far covers a phone's tokens too.
func TestPhoneTokensBehindALogout(t *testing.T) {
	t.Parallel()
	p := newPhones(t)
	token, id := p.signIn(t, p.in(devKey, "sid"))
	if err := p.d.SetLoginTokens(p.ctx, drive.PhoneSignInKey(token), "sealed"); err != nil {
		t.Fatal(err)
	}
	p.exec(t, `INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES('sid','org-a',?)`, p.now.Add(time.Hour).UTC())
	if _, _, _, err := p.d.LoginTokens(p.ctx, "a1", id); !errors.Is(err, drive.ErrDenied) {
		t.Fatal(err)
	}
}
