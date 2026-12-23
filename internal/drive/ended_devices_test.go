package drive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// ended is one account with linked devices, and what each is told when it asks.
type ended struct {
	t    *testing.T
	st   store.Store
	d    *drive.Store
	ann  approver
	user string
	rev  int64
}

func endedAccount(t *testing.T) *ended {
	t.Helper()
	st, _, _ := fixture(t)
	newSSOUser(t, st, "ann", "sub-ann")
	return &ended{t: t, st: st, d: st.Drive(), ann: signIn(t, st.Drive(), "ann", "sid-ann"), user: "ann", rev: 10}
}

func (e *ended) link(grant string) string {
	e.t.Helper()
	token, _, err := redeemFor(e.t, e.d, e.ann, grant)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

// directory applies an account update of the directory.
func (e *ended) directory(active bool) {
	e.t.Helper()
	e.rev++
	if _, err := e.st.Users().ApplyDirectoryUser(context.Background(), &store.DirectoryUser{ID: e.user, Provider: "kysignon", Subject: "sub-ann", Username: "ann", Email: "ann@local.test", Active: active, Revision: e.rev}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *ended) told(when, token string, wipe bool) {
	e.t.Helper()
	var got drive.ErrDeviceRevoked
	if _, err := e.d.DeviceUser(context.Background(), token, anyKey); !errors.As(err, &got) || got != (drive.ErrDeviceRevoked{Wipe: wipe}) {
		e.t.Fatalf("%s: %v %+v, want wipe %v", when, err, got, wipe)
	}
}

func (e *ended) unknown(when, token string) {
	e.t.Helper()
	if _, err := e.d.DeviceUser(context.Background(), token, anyKey); !errors.Is(err, drive.ErrDenied) || errors.As(err, new(drive.ErrDeviceRevoked)) {
		e.t.Fatalf("%s: %v, want an unknown token's answer", when, err)
	}
}

func (e *ended) prune(at time.Time) {
	e.t.Helper()
	if err := e.d.PruneDevices(context.Background(), at); err != nil {
		e.t.Fatal(err)
	}
}

// A disabled person's computers and phones wipe for as long as the person is disabled when they
// ask. Active again, they keep their files and are linked anew.
func TestDisabledAccountWipes(t *testing.T) {
	t.Parallel()
	e := endedAccount(t)
	laptop, phone := e.link("desktop"), e.link("phone")
	e.directory(false)
	e.told("disabled, laptop", laptop, true)
	e.told("disabled, phone", phone, true)
	e.told("disabled, asked again", laptop, true)
	e.directory(true)
	e.told("active again", laptop, false)
	e.directory(false)
	e.told("disabled again", laptop, true)
}

// The logout that disabling sends may arrive before the news of it, and links that way.
func TestDisabledAfterItsLogoutWipes(t *testing.T) {
	t.Parallel()
	e := endedAccount(t)
	laptop := e.link("desktop")
	before, now := e.link("desktop"), time.Now()
	if err := drive.ExecSQL(context.Background(), e.d, `UPDATE drive_devices SET revoked_at=? WHERE hash=?`, now.AddDate(0, 0, -31).Unix(), drive.TokenHash(before)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.Sessions().EndLinkedDevices(context.Background(), "kysignon", "sub-ann", "", now.Add(time.Second), false, store.LogoutToken{JTI: "j", Expires: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	e.told("signed out everywhere", laptop, false)
	e.directory(false)
	e.told("disabled then", laptop, true)
	e.unknown("a link that ended long before", before)
}

// What ends the devices but not the person's access never wipes, though a pause follows.
func TestOtherRevocationsDoNotWipe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, end := range map[string]func(e *ended) error{
		"second factor reset": func(e *ended) error { return e.st.Users().RevokeDirectoryCredentials(ctx, "ann") },
		"signed out everywhere": func(e *ended) error {
			_, err := e.st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", time.Now().Add(time.Second), false, store.LogoutToken{JTI: "j", Expires: time.Now().Add(time.Minute)})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := endedAccount(t)
			laptop := e.link("desktop")
			if err := end(e); err != nil {
				t.Fatal(err)
			}
			e.told(name, laptop, false)
			if err := drive.ExecSQL(ctx, e.d, `UPDATE users SET status='paused' WHERE id='ann'`); err != nil {
				t.Fatal(err)
			}
			e.told(name+", then paused", laptop, false)
		})
	}
}

// An administrator who forbids wipes forbids this one: the computer is only unlinked.
func TestDisabledAccountWipePolicy(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ def, locked, wipe bool }{{true, false, true}, {true, true, true}, {false, false, true}, {false, true, false}} {
		e := endedAccount(t)
		for k, v := range map[string]bool{drive.DeviceWipeDefaultSetting: c.def, drive.DeviceWipeLockedSetting: c.locked} {
			if err := e.st.Settings().SetSetting(context.Background(), k, map[bool]string{true: "true", false: "false"}[v]); err != nil {
				t.Fatal(err)
			}
		}
		laptop, gone := e.link("desktop"), e.link("desktop")
		e.directory(false)
		e.told("disabled", laptop, c.wipe)
		if err := e.st.Users().DeleteDirectoryUser(context.Background(), "ann", 0); err != nil {
			t.Fatal(err)
		}
		e.told("deleted", gone, c.wipe)
	}
}

// An account an administrator deletes leaves the answer for its devices for a year, and nothing
// that names the person. A browser's own device leaves none.
func TestDeletedAccountWipes(t *testing.T) {
	t.Parallel()
	e, ctx := endedAccount(t), context.Background()
	laptop, unlinked := e.link("desktop"), e.link("desktop")
	id := ""
	if _, err := e.d.DeviceUser(ctx, unlinked, func(got string, _ *drive.DeviceKey) error { id = got; return nil }); err != nil {
		t.Fatal(err)
	}
	code, err := e.d.ApproveLink(e.ann.ctx, "ann", "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), "")
	if err != nil {
		t.Fatal(err)
	}
	vault := drive.WithVaultBrowserDevice(ctx)
	browser, _, err := e.d.RedeemLink(vault, code, verifier, devKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.RevokeDevice(ctx, "ann", id, true, false); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Users().DeleteDirectoryUser(ctx, "ann", 0); err != nil {
		t.Fatal(err)
	}
	e.told("deleted", laptop, true)
	e.told("one the person had wiped", unlinked, true)
	for _, c := range []context.Context{ctx, vault} {
		if _, err := e.d.DeviceUser(c, browser, anyKey); !errors.Is(err, drive.ErrDenied) || errors.As(err, new(drive.ErrDeviceRevoked)) {
			t.Fatalf("the browser: %v", err)
		}
	}
	if _, err := e.d.DeviceUser(vault, laptop, anyKey); errors.As(err, new(drive.ErrDeviceRevoked)) {
		t.Fatalf("a computer's token from a browser: %v", err)
	}
	if n, err := drive.QueryInt(ctx, e.d, `SELECT COUNT(*) FROM drive_devices WHERE user_id='ann'`); err != nil || n != 0 {
		t.Fatalf("%d device rows of a deleted account: %v", n, err)
	}
	now := time.Now()
	e.prune(now.AddDate(0, 0, 364))
	e.told("after 364 days", laptop, true)
	e.d.SetClock(func() time.Time { return now.AddDate(0, 0, 366) })
	e.unknown("after 366 days, before the cleanup", laptop)
	e.prune(now.AddDate(0, 0, 366))
	if n, err := drive.QueryInt(ctx, e.d, `SELECT COUNT(*) FROM drive_ended_devices`); err != nil || n != 0 {
		t.Fatalf("%d records after a year: %v", n, err)
	}
}

// The rows of a disabled person's devices stay as long as they are to be told.
func TestDisabledAccountWipesForAYear(t *testing.T) {
	t.Parallel()
	e := endedAccount(t)
	laptop, now := e.link("desktop"), time.Now()
	e.directory(false)
	e.prune(now.AddDate(0, 0, 364))
	e.d.SetClock(func() time.Time { return now.AddDate(0, 0, 364) })
	e.told("after 364 days", laptop, true)
	e.d.SetClock(func() time.Time { return now.AddDate(0, 0, 366) })
	e.unknown("after 366 days", laptop)
	e.prune(now.AddDate(0, 0, 366))
	if n, err := drive.QueryInt(context.Background(), e.d, `SELECT COUNT(*) FROM drive_devices`); err != nil || n != 0 {
		t.Fatalf("%d rows after a year: %v", n, err)
	}
}

// A member's own deletion of their account, and that of a whole org, unlink the devices and leave
// their files (erasureWipes). Whoever was to wipe before that still is.
func TestErasedAccountKeepsFiles(t *testing.T) {
	t.Parallel()
	device := func(o *orgs, user, name string, revoked, wipe int64) string {
		token := "kyd_" + user + name
		o.exec(t, `INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used,revoked_at,wipe) SELECT ?,id,org_id,?,'linux',?,?,?,?,? FROM users WHERE id=?`,
			"dev-"+user+name, name, drive.TokenHash(token), time.Now().UTC().Format(time.RFC3339Nano), time.Now().Unix(), revoked, wipe, user)
		return token
	}
	check := func(o *orgs, when, token string, wipe bool) {
		t.Helper()
		(&ended{t: t, d: o.d}).told(when, token, wipe)
	}
	now := time.Now().Unix()
	t.Run("member", func(t *testing.T) {
		o, _, _, _, _ := eraseFixture(t)
		live, wiped, kept, other := device(o, "a1", "live", 0, 0), device(o, "a1", "wiped", now, 1), device(o, "a1", "kept", now, 0), device(o, "a2", "other", 0, 0)
		if _, err := o.d.EraseMembers(o.ctx); err != nil {
			t.Fatal(err)
		}
		if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='a1'`); n != 0 {
			t.Fatalf("%d device rows left", n)
		}
		check(o, "erased", live, false)
		check(o, "erased, told to wipe before", wiped, true)
		check(o, "erased, unlinked before", kept, false)
		if _, err := o.d.DeviceUser(o.ctx, other, anyKey); err != nil {
			t.Fatalf("a colleague's device: %v", err)
		}
	})
	t.Run("org", func(t *testing.T) {
		o := poolOrgs(t)
		live, disabled, other := device(o, "b1", "live", 0, 0), device(o, "b2", "disabled", now, 3), device(o, "a1", "other", 0, 0)
		o.exec(t, `UPDATE users SET status='inactive' WHERE id='b2'`)
		o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
		if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
			t.Fatal(err)
		}
		if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE org_id='org-b'`); n != 0 {
			t.Fatalf("%d device rows left", n)
		}
		check(o, "purged", live, false)
		check(o, "purged, disabled before", disabled, true)
		if _, err := o.d.DeviceUser(o.ctx, other, anyKey); err != nil {
			t.Fatalf("another org's device: %v", err)
		}
	})
}
