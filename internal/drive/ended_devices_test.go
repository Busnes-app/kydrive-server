package drive_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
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

// mfaReset is KyIdentity's word, signed now, that the person's second factor was reset.
func (e *ended) mfaReset() error {
	now := time.Now()
	return e.st.Users().RevokeDirectoryCredentials(context.Background(), "sub-ann", now, fmt.Sprint(now.UnixNano()))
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

// A link past its idle or hard limit counts like any other, before and after the clean-up: the
// synced copies of a disabled account go. Active again before the device asks, it only hears that
// its link ended.
func TestDisabledAccountWipesAnExpiredLink(t *testing.T) {
	t.Parallel()
	now := time.Now()
	t.Run("not used for 91 days", func(t *testing.T) {
		e := endedAccount(t)
		expire := func(token string) {
			if err := drive.ExecSQL(context.Background(), e.d, `UPDATE drive_devices SET last_used=? WHERE hash=?`, now.AddDate(0, 0, -91).Unix(), drive.TokenHash(token)); err != nil {
				t.Fatal(err)
			}
		}
		laptop, cleaned := e.link("desktop"), e.link("desktop")
		expire(cleaned)
		e.prune(now)
		expire(laptop)
		e.unknown("the account is active", laptop)
		e.unknown("cleaned up, the account is active", cleaned)
		e.directory(false)
		e.told("disabled", laptop, true)
		e.told("cleaned up before", cleaned, true)
		e.directory(true)
		e.told("active again", laptop, false)
	})
	t.Run("past its hard limit", func(t *testing.T) { // only a hosted server has one
		o := poolOrgs(t)
		e := &ended{t: t, d: o.d}
		laptop, cleaned := o.device(t, "a1", "laptop", "linux", 0, 0), o.device(t, "a1", "cleaned", "linux", 0, 0)
		o.exec(t, `UPDATE drive_devices SET hard_expires_at=? WHERE hash=?`, now.Add(-time.Hour).Unix(), drive.TokenHash(cleaned))
		e.prune(now)
		o.exec(t, `UPDATE drive_devices SET hard_expires_at=? WHERE hash=?`, now.Add(-time.Hour).Unix(), drive.TokenHash(laptop))
		e.unknown("the account is active", laptop)
		e.unknown("cleaned up, the account is active", cleaned)
		if err := drive.EndAccess(o.ctx, o.d, "a1"); err != nil {
			t.Fatal(err)
		}
		e.told("disabled", laptop, true)
		e.told("cleaned up before", cleaned, true)
		o.exec(t, `UPDATE users SET status='active' WHERE id='a1'`)
		e.told("active again", laptop, false)
	})
}

// A link that ended only to have its person sign in again is no device any more: it takes no slot, is
// not listed, and can be neither unlinked nor removed. Linked again, the same phone is a new device,
// which nothing said to the old one reaches, and what is said to the account reaches both.
func TestExpiredLinkIsNoDevice(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := endedAccount(t)
	jti := 0
	signOut := func(end drive.LinksEnd, cutoff time.Time) {
		t.Helper()
		jti++
		if _, err := e.st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", cutoff, end, store.LogoutToken{JTI: fmt.Sprint(jti), Expires: time.Now().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	const full = 20 // an account can link no more
	old := make([]string, full)
	for i := range old {
		old[i] = e.link("phone")
	}
	id := mustDevices(t, e.d, "ann")[0].ID
	changed := time.Now().Add(time.Second)
	signOut(drive.LinksExpired, changed)
	if n, _ := drive.QueryInt(ctx, e.d, `SELECT COUNT(*) FROM drive_events WHERE action='device.expired'`); n != full {
		t.Fatalf("%d events, want %d", n, full)
	}
	if list := mustDevices(t, e.d, "ann"); len(list) != 0 {
		t.Fatalf("%d devices listed", len(list))
	}
	if err := e.d.UnlinkDevice(ctx, "ann", old[0]); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("unlinked itself: %v", err)
	}
	if err := e.d.RevokeDevice(ctx, "ann", id, true, false); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("removed: %v", err)
	}
	e.unknown("asked to sign in again", old[0])
	// Its new sign-in is later than the password change.
	e.d.SetClock(func() time.Time { return changed.Add(time.Minute) })
	e.ann = signInAt(t, e.d, "ann", "sid-new", changed.Add(time.Second))
	again := e.link("phone")
	linked := func(when string) {
		t.Helper()
		if _, err := e.d.DeviceUser(ctx, again, anyKey); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
	}
	e.prune(changed.Add(time.Minute))
	linked("linked again")
	signOut(drive.LinksExpired, changed)
	linked("the old notice came late once more")
	signOut(drive.LinksWiped, changed)
	linked("access revoked as of the password change")
	e.told("access revoked", old[0], true)
	e.told("access revoked", old[full-1], true)
	signOut(drive.LinksExpired, changed)
	e.told("another password change", old[0], true)
	signOut(drive.LinksWiped, changed.Add(time.Hour))
	e.told("access revoked again", again, true)
}

// A browser past its limit follows its sign-in and is told nothing, so its row goes; a phone's stays.
func TestExpiredBrowserRowGoes(t *testing.T) {
	t.Parallel()
	now := time.Now()
	check := func(t *testing.T, d *drive.Store, exec func(string, ...any), idle time.Duration) {
		t.Helper()
		exec(`UPDATE drive_devices SET last_used=? WHERE name<>'in use'`, now.Add(-idle).Unix())
		if err := d.PruneDevices(context.Background(), now); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]int{"browser": 0, "in use": 1, "phone": 1} {
			if n, err := drive.QueryInt(context.Background(), d, `SELECT COUNT(*) FROM drive_devices WHERE name=?`, name); err != nil || n != want {
				t.Errorf("%s: %d rows, want %d, %v", name, n, want, err)
			}
		}
	}
	t.Run("hosted", func(t *testing.T) {
		t.Parallel()
		o := poolOrgs(t)
		o.device(t, "a1", "browser", drive.VaultBrowserPlatform, 0, 0)
		o.device(t, "a1", "in use", drive.VaultBrowserPlatform, 0, 0)
		o.device(t, "a1", "phone", "android", 0, 0)
		check(t, o.d, func(q string, args ...any) { o.exec(t, q, args...) }, drive.HostedNativeDeviceIdle+time.Minute)
	})
	t.Run("self-hosted", func(t *testing.T) {
		t.Parallel()
		e := endedAccount(t)
		exec := func(q string, args ...any) {
			t.Helper()
			if err := drive.ExecSQL(context.Background(), e.d, q, args...); err != nil {
				t.Fatal(err)
			}
		}
		for name, platform := range map[string]string{"browser": drive.VaultBrowserPlatform, "in use": drive.VaultBrowserPlatform, "phone": "android"} {
			exec(`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used) VALUES(?,'ann',?,?,?,?,?)`, name, name, platform, name, now.UTC().Format(time.RFC3339Nano), now.Unix())
		}
		check(t, e.d, exec, 91*24*time.Hour)
	})
}

// Nothing that ends an expired link tells it to wipe while the account is active, or when the
// account only has to sign in again: a mark left by an earlier disabling does not come back.
func TestExpiredLinkKeepsFilesOfAnActiveAccount(t *testing.T) {
	t.Parallel()
	ctx, now := context.Background(), time.Now()
	signInAgain := func(e *ended) error {
		e.rev++
		_, err := e.st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: e.user, Provider: "kysignon", Subject: "sub-ann", Username: "ann", Email: "ann@local.test", KeepFiles: true, Revision: e.rev})
		return err
	}
	pause := func(e *ended) error {
		e.rev++
		_, err := e.st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: e.user, Provider: "kysignon", Subject: "sub-ann", Username: "ann", Email: "ann@local.test", Paused: true, Revision: e.rev})
		return err
	}
	ends := map[string]func(e *ended, id string) error{
		"removed without a wipe": func(e *ended, id string) error { return e.d.RevokeDevice(ctx, "ann", id, false, false) },
		"second factor reset":    func(e *ended, _ string) error { return e.mfaReset() },
		"signed out everywhere": func(e *ended, _ string) error {
			_, err := e.st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", now.Add(time.Second), drive.LinksRevoked, store.LogoutToken{JTI: "j", Expires: now.Add(time.Minute)})
			return err
		},
		"sign in again": func(e *ended, _ string) error { return signInAgain(e) },
		"paused":        func(e *ended, _ string) error { return pause(e) },
	}
	keeps := func(e *ended, when, token string) {
		e.t.Helper()
		var got drive.ErrDeviceRevoked
		if _, err := e.d.DeviceUser(ctx, token, anyKey); err == nil || errors.As(err, &got) && got.Wipe {
			e.t.Fatalf("%s: %v, wipe %v, want none", when, err, got.Wipe)
		}
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			e := endedAccount(t)
			disabled := e.link("desktop") // disabled and active again before it asked
			e.directory(false)
			e.directory(true)
			e.ann = signIn(t, e.d, "ann", "sid-2")
			laptop, id := e.link("desktop"), ""
			if _, err := e.d.DeviceUser(ctx, laptop, func(got string, _ *drive.DeviceKey) error { id = got; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := drive.ExecSQL(ctx, e.d, `UPDATE drive_devices SET last_used=? WHERE hash=?`, now.AddDate(0, 0, -91).Unix(), drive.TokenHash(laptop)); err != nil {
				t.Fatal(err)
			}
			if err := end(e, id); err != nil {
				t.Fatal(err)
			}
			keeps(e, "expired", laptop)
			keeps(e, "disabled once, active since", disabled)
		})
	}
	t.Run("disabled, then sign in again", func(t *testing.T) {
		e := endedAccount(t)
		laptop := e.link("desktop")
		e.directory(false)
		if err := signInAgain(e); err != nil {
			t.Fatal(err)
		}
		e.told("still disabled", laptop, true)
		e.directory(true)
		e.told("active again", laptop, false)
	})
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
	if _, err := e.st.Sessions().EndLinkedDevices(context.Background(), "kysignon", "sub-ann", "", now.Add(time.Second), drive.LinksRevoked, store.LogoutToken{JTI: "j", Expires: now.Add(time.Minute)}); err != nil {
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
	for name, c := range map[string]struct {
		end  func(e *ended) error
		told func(e *ended, when, token string)
	}{
		"second factor reset": {(*ended).mfaReset, (*ended).unknown},
		"signed out everywhere": {func(e *ended) error {
			_, err := e.st.Sessions().EndLinkedDevices(ctx, "kysignon", "sub-ann", "", time.Now().Add(time.Second), drive.LinksRevoked, store.LogoutToken{JTI: "j", Expires: time.Now().Add(time.Minute)})
			return err
		}, func(e *ended, when, token string) { e.told(when, token, false) }},
	} {
		t.Run(name, func(t *testing.T) {
			e := endedAccount(t)
			laptop := e.link("desktop")
			if err := c.end(e); err != nil {
				t.Fatal(err)
			}
			c.told(e, name, laptop)
			if err := drive.ExecSQL(ctx, e.d, `UPDATE users SET status='paused' WHERE id='ann'`); err != nil {
				t.Fatal(err)
			}
			c.told(e, name+", then paused", laptop)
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
		if err := e.st.Users().DeleteDirectoryUser(context.Background(), "ann", 0, time.Time{}); err != nil {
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
	if err := e.st.Users().DeleteDirectoryUser(ctx, "ann", 0, time.Time{}); err != nil {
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

// device links a device of user as platform and returns its token.
func (o *orgs) device(t *testing.T, user, name, platform string, revoked, wipe int64) string {
	t.Helper()
	token := "kyd_" + user + name
	o.exec(t, `INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used,revoked_at,wipe) SELECT ?,id,org_id,?,?,?,?,?,?,? FROM users WHERE id=?`,
		"dev-"+user+name, name, platform, drive.TokenHash(token), time.Now().UTC().Format(time.RFC3339Nano), time.Now().Unix(), revoked, wipe, user)
	return token
}

// A member's own deletion of their account, and that of a whole org, unlink the computers and
// leave their files. Whoever was to wipe before that still is. The phones: TestErasedAccountPhones,
// TestDeletedOrgErasesPhones.
func TestErasedAccountKeepsFiles(t *testing.T) {
	t.Parallel()
	device := func(o *orgs, user, name string, revoked, wipe int64) string {
		return o.device(t, user, name, "linux", revoked, wipe)
	}
	check := func(o *orgs, when, token string, wipe bool) {
		t.Helper()
		(&ended{t: t, d: o.d}).told(when, token, wipe)
	}
	now := time.Now().Unix()
	t.Run("member", func(t *testing.T) {
		o, _, _, _, _ := eraseFixture(t)
		drive.AdmitOlderProgramsForTest(o.d, true)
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
		drive.AdmitOlderProgramsForTest(o.d, true)
		live, disabled, other := device(o, "b1", "live", 0, 0), device(o, "b2", "disabled", now, 3), device(o, "a1", "other", 0, 0)
		o.exec(t, `UPDATE users SET status='inactive' WHERE id='b2'`)
		o.deleted(t, "org-b")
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

// deleted has KyIdentity say that org is deleted for good.
func (o *orgs) deleted(t *testing.T, org string) {
	t.Helper()
	o.says(t, org, suitedir.OrgDeleted, 1<<40)
}

// says has KyIdentity say what org is.
func (o *orgs) says(t *testing.T, org, status string, revision int64) {
	t.Helper()
	home := o.str(t, `SELECT home_region FROM drive_orgs WHERE id=?`, org)
	if _, err := o.d.ApplyOrgs(o.ctx, []suitedir.Org{{ID: org, HomeRegion: home, Status: status, Revision: revision, Enabled: true}}, revision); err != nil {
		t.Fatal(err)
	}
}

// A member's own deletion of their account erases their phones, and only theirs, whatever was said
// about them before and whatever the wipe policy.
func TestErasedAccountPhones(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	drive.AdmitOlderProgramsForTest(o.d, true)
	o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,'false',CURRENT_TIMESTAMP),(?,'true',CURRENT_TIMESTAMP)`, drive.DeviceWipeDefaultSetting, drive.DeviceWipeLockedSetting)
	now := time.Now()
	ago := func(days int) int64 { return now.AddDate(0, 0, -days).Unix() }
	phones := map[string]string{
		"in use":                o.device(t, "a1", "live", "android", 0, 0),
		"unlinked before":       o.device(t, "a1", "kept", "ios", ago(29), 0),
		"wipe not confirmed":    o.device(t, "a1", "queued", "android", ago(29), 2),
		"disabled long before":  o.device(t, "a1", "disabled", "android", ago(300), 3),
		"told to wipe long ago": o.device(t, "a1", "wiped", "ios", ago(300), 1),
	}
	computer, before, other := o.device(t, "a1", "computer", "windows", 0, 0), o.device(t, "a1", "before", "ios", ago(31), 0), o.device(t, "a2", "other", "android", 0, 0)
	if err := drive.EraseAccess(o.ctx, o.d, "a1", true); err != nil {
		t.Fatal(err)
	}
	e := &ended{t: t, d: o.d}
	check := func(when string) {
		t.Helper()
		for what, token := range phones {
			e.told(when+", "+what, token, true)
		}
		e.told(when+", a computer", computer, false)
		if _, err := o.d.DeviceUser(o.ctx, other, anyKey); err != nil {
			t.Fatalf("a colleague's phone: %v", err)
		}
	}
	check("erased")
	e.unknown("a link that ended long before", before)
	if _, err := o.d.EraseMembers(o.ctx); err != nil {
		t.Fatal(err)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='a1'`); n != 0 {
		t.Fatalf("%d device rows left", n)
	}
	check("erased for good")
}

// Every phone of a deleted org is told to erase its files, whatever was said about it before and
// whatever the wipe policy, for a year from the day the org is deleted.
func TestDeletedOrgErasesPhones(t *testing.T) {
	t.Parallel()
	o, start := poolOrgs(t), time.Now()
	drive.AdmitOlderProgramsForTest(o.d, true)
	for k, v := range map[string]string{drive.DeviceWipeDefaultSetting: "false", drive.DeviceWipeLockedSetting: "true"} {
		o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)`, k, v)
	}
	long := start.AddDate(0, 0, -29).Unix()
	phones := map[string]string{
		"in use":             o.device(t, "b1", "live", "android", 0, 0),
		"unlinked long ago":  o.device(t, "b1", "kept", "ios", long, 0),
		"wipe not confirmed": o.device(t, "b1", "queued", "android", long, 2),
		"of a disabled one":  o.device(t, "b2", "disabled", "ios", long, 3),
	}
	computer, other := o.device(t, "b1", "computer", "darwin", 0, 0), o.device(t, "a1", "other", "android", 0, 0)
	check := func(when string) {
		t.Helper()
		e := &ended{t: t, d: o.d}
		for what, token := range phones {
			e.told(when+", "+what, token, true)
		}
		e.told(when+", a computer", computer, false)
	}
	o.deleted(t, "org-b")
	for what, token := range phones {
		(&ended{t: t, d: o.d}).told("before the purge, "+what, token, true)
	}
	if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
		t.Fatal(err)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE org_id='org-b'`) + o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-b'`); n != 0 {
		t.Fatalf("%d devices and people left", n)
	}
	check("purged")
	if _, err := o.d.DeviceUser(o.ctx, other, anyKey); err != nil {
		t.Fatalf("another org's phone: %v", err)
	}
	o.d.SetClock(func() time.Time { return start.AddDate(0, 0, 364) })
	if err := o.d.PruneDevices(o.ctx, start.AddDate(0, 0, 364)); err != nil {
		t.Fatal(err)
	}
	for what, token := range phones {
		(&ended{t: t, d: o.d}).told("364 days later, "+what, token, true)
	}
}

// A release before schema 59 can have read the deletion and told the phones nothing. They hear it all
// the same, for a year from the purge, and a purge that has to be repeated starts no new year. A
// confirmed wipe keeps its date.
func TestPhonesOfAnOrgAnOlderReleaseReadAsDeleted(t *testing.T) {
	t.Parallel()
	o, start := poolOrgs(t), time.Now()
	drive.AdmitOlderProgramsForTest(o.d, true)
	day := func(n int) time.Time { return start.AddDate(0, 0, n) }
	live, unlinked, confirmed := o.device(t, "b1", "live", "android", 0, 0), o.device(t, "b1", "unlinked", "ios", day(-20).Unix(), 0), o.device(t, "b1", "confirmed", "ios", day(-100).Unix(), 1)
	over, computer := o.device(t, "b1", "over", "android", day(-31).Unix(), 0), o.device(t, "b1", "computer", "darwin", 0, 0)
	other := o.device(t, "a1", "other", "android", 0, 0)
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	// The first purge fails after the records.
	o.exec(t, `ALTER TABLE drive_org_keys RENAME TO unwritable`)
	if _, err := o.d.PurgeOrgs(o.ctx); err == nil {
		t.Fatal("purged without its key")
	}
	o.exec(t, `ALTER TABLE unwritable RENAME TO drive_org_keys`)
	o.d.SetClock(func() time.Time { return day(5) })
	if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
		t.Fatal(err)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE org_id='org-b'`); n != 0 {
		t.Fatalf("%d devices left", n)
	}
	e := &ended{t: t, d: o.d}
	e.told("purged, a computer", computer, false)
	e.told("purged, over long before", over, false)
	if _, err := o.d.DeviceUser(o.ctx, other, anyKey); err != nil {
		t.Fatalf("another org's phone: %v", err)
	}
	o.d.SetClock(func() time.Time { return day(264) })
	e.told("a wipe confirmed 100 days before", confirmed, true)
	o.d.SetClock(func() time.Time { return day(266) })
	e.unknown("a year after it was confirmed", confirmed)
	o.d.SetClock(func() time.Time { return day(364) })
	e.told("364 days later", live, true)
	e.told("364 days later, unlinked before", unlinked, true)
	o.d.SetClock(func() time.Time { return day(366) })
	e.unknown("a year later", live)
}

// While the purge of a deleted org waits, the rows of its devices stay, as they are to be told for a
// year. A link that had only run out counts like any other. One that was unlinked before, and is past
// what it was told, tells no phone to erase its files, however late the clean-up, nor does one in an
// org that goes on.
func TestDeletedOrgPhoneOutlivesItsRow(t *testing.T) {
	t.Parallel()
	start := time.Now()
	ago := func(days int) time.Time { return start.AddDate(0, 0, -days) }
	prune := func(o *orgs) error { return o.d.PruneDevices(o.ctx, start) }
	signInAgain := func(o *orgs) error {
		tx, err := o.db.BeginTx(o.ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := o.d.RevokeLinkedDevices(o.ctx, tx, "kysignon", "sub-b1", "org-b", start.Add(time.Second), drive.LinksExpired); err != nil {
			return err
		}
		return tx.Commit()
	}
	for name, c := range map[string]struct {
		set  string
		arg  any
		goes func(*orgs) error
		over bool // unlinked, and told so for long enough, before the org is deleted
	}{
		"idle for 15 days":            {`last_used=?`, ago(15).Unix(), prune, false},
		"at its 30-day end":           {`created=?`, ago(31).UTC().Format(time.RFC3339Nano), prune, false},
		"at the end its row names":    {`hard_expires_at=?`, ago(1).Unix(), prune, false},
		"unlinked 31 days ago":        {`revoked_at=?`, ago(31).Unix(), prune, true},
		"disabled more than a year":   {`wipe=3,revoked_at=?`, ago(366).Unix(), prune, true},
		"told to sign in again":       {`last_used=?`, start.Unix(), signInAgain, false},
		"idle, then to sign in again": {`last_used=?`, ago(15).Unix(), signInAgain, false},
	} {
		for _, gone := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, org gone %v", name, gone), func(t *testing.T) {
				o := poolOrgs(t)
				o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-b1' WHERE id='b1'`)
				phone, computer := o.device(t, "b1", "phone", "android", 0, 0), o.device(t, "b1", "computer", "linux", 0, 0)
				o.exec(t, `UPDATE drive_devices SET `+c.set, c.arg)
				e := &ended{t: t, d: o.d}
				if gone {
					o.deleted(t, "org-b")
					o.polled(t, 2*time.Hour)
					if c.over {
						e.unknown("deleted, over before", phone)
					} else {
						e.told("deleted", phone, true)
					}
				}
				if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
					t.Fatal(err)
				}
				if n := o.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 2 {
					t.Fatalf("the purge did not wait: %d devices", n)
				}
				if err := c.goes(o); err != nil {
					t.Fatal(err)
				}
				want := 2
				if c.over {
					want = 0
				}
				if n := o.count(t, `SELECT COUNT(*) FROM drive_devices`); n != want {
					t.Fatalf("%d devices left, want %d", n, want)
				}
				if !gone {
					e.unknown("the org goes on", phone)
					e.unknown("the org goes on", computer)
					if n := o.count(t, `SELECT COUNT(*) FROM drive_ended_devices`); n != 0 {
						t.Fatalf("%d records", n)
					}
					return
				}
				if !c.over {
					e.told("afterwards", phone, true)
					return
				}
				for _, days := range []int{0, 364} {
					o.d.SetClock(func() time.Time { return start.AddDate(0, 0, days) })
					for _, token := range []string{phone, computer} {
						var told drive.ErrDeviceRevoked
						if _, err := o.d.DeviceUser(o.ctx, token, anyKey); err == nil || errors.As(err, &told) && told.Wipe {
							t.Fatalf("%d days later: %v", days, err)
						}
					}
				}
			})
		}
	}
	// The older release told them nothing, and the clean-up comes before the purge can.
	t.Run("an older release read the deletion", func(t *testing.T) {
		o := poolOrgs(t)
		phone, computer := o.device(t, "b1", "phone", "android", 0, 0), o.device(t, "b1", "computer", "linux", 0, 0)
		o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
		o.exec(t, `UPDATE drive_devices SET last_used=?`, ago(15).Unix())
		o.polled(t, 2*time.Hour)
		if err := prune(o); err != nil {
			t.Fatal(err)
		}
		e := &ended{t: t, d: o.d}
		e.told("cleaned up", phone, true)
		o.polled(t, 0)
		if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
			t.Fatal(err)
		}
		e.told("purged", phone, true)
		e.told("purged, a computer", computer, false)
	})
	t.Run("nothing goes without the record", func(t *testing.T) {
		o := poolOrgs(t)
		o.device(t, "b1", "computer", "linux", 0, 0)
		o.exec(t, `UPDATE drive_devices SET last_used=?`, ago(15).Unix())
		o.deleted(t, "org-b")
		o.exec(t, `ALTER TABLE drive_ended_devices RENAME TO unwritable`)
		if err := prune(o); err == nil {
			t.Fatal("pruned without the record")
		}
		if n := o.count(t, `SELECT COUNT(*) FROM drive_devices`); n != 1 {
			t.Fatalf("%d devices left", n)
		}
	})
}

// While the records can't be written, nothing of the org is deleted, and its phones are told to
// erase their files all the same.
func TestNoPurgeWithoutTheDeviceRecords(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	phone := o.device(t, "b1", "live", "android", 0, 0)
	rows := func() (n int) {
		for _, table := range []string{"drive_workspaces", "drive_devices", "users", "drive_org_keys"} {
			n += o.count(t, `SELECT COUNT(*) FROM `+table+` WHERE org_id='org-b'`)
		}
		return n + o.count(t, `SELECT COUNT(*) FROM drive_files`)
	}
	o.deleted(t, "org-b")
	before := rows()
	o.exec(t, `ALTER TABLE drive_ended_devices RENAME TO unwritable`)
	if blobs, err := o.d.PurgeOrgs(o.ctx); err == nil || len(blobs) != 0 {
		t.Fatalf("purged without the records: %d blobs, %v", len(blobs), err)
	}
	if n := rows(); n != before {
		t.Fatalf("%d rows, %d before", n, before)
	}
	(&ended{t: t, d: o.d}).told("not purged", phone, true)
	o.exec(t, `ALTER TABLE unwritable RENAME TO drive_ended_devices`)
	if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
		t.Fatal(err)
	}
	(&ended{t: t, d: o.d}).told("purged", phone, true)
}

// What a computer is told is what holds when its row goes, not when the purge began: its account can be
// disabled, or active again, while the purge is under way.
func TestAccountChangesDuringThePurge(t *testing.T) {
	t.Parallel()
	for _, disabled := range []bool{true, false} {
		o := poolOrgs(t)
		computer := o.device(t, "b1", "computer", "linux", 0, 0)
		if !disabled {
			o.exec(t, `UPDATE users SET status='inactive' WHERE id='b1'`)
			o.exec(t, `UPDATE drive_devices SET wipe=3,revoked_at=?`, time.Now().Unix())
		}
		o.deleted(t, "org-b")
		o.exec(t, `ALTER TABLE drive_org_keys RENAME TO unwritable`)
		if _, err := o.d.PurgeOrgs(o.ctx); err == nil {
			t.Fatal("purged without its key")
		}
		o.exec(t, `ALTER TABLE unwritable RENAME TO drive_org_keys`)
		if disabled {
			if err := drive.EndAccess(o.ctx, o.d, "b1"); err != nil {
				t.Fatal(err)
			}
			o.exec(t, `UPDATE users SET status='inactive' WHERE id='b1'`)
		} else {
			o.exec(t, `UPDATE users SET status='active' WHERE id='b1'`)
		}
		if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
			t.Fatal(err)
		}
		(&ended{t: t, d: o.d}).told("purged", computer, disabled)
	}
}

// A phone being linked while its org is deleted gets no link, so it holds nothing.
func TestNoPhoneIsLinkedToADeletedOrg(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	drive.AdmitOlderProgramsForTest(o.d, true)
	b1 := signIn(t, o.d, "b1", "sid-b1")
	code := approveFor(t, o.d, b1, "phone")
	o.deleted(t, "org-b")
	if token, _, err := spend(o.d, "phone", code); !errors.Is(err, drive.ErrDenied) || token != "" {
		t.Fatalf("linked: %q, %v", token, err)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE org_id='org-b'`); n != 0 {
		t.Fatalf("%d devices", n)
	}
}

// Whoever is told to wipe is told for a year from the moment that says so (the end of the access, the
// confirmation of a queued wipe), not from an earlier end of the link. A record without a wipe keeps the date of the link's end.
func TestWipesLastAYearFromTheEndOfAccess(t *testing.T) {
	t.Parallel()
	start := time.Now()
	ago := func(days int) int64 { return start.AddDate(0, 0, -days).Unix() }
	after := func(e *ended, days int) {
		e.t.Helper()
		at := start.AddDate(0, 0, days)
		e.prune(at)
		e.d.SetClock(func() time.Time { return at })
	}
	t.Run("a member's own deletion", func(t *testing.T) {
		o, _, _, _, _ := eraseFixture(t)
		phone, computer := o.device(t, "a1", "phone", "ios", ago(29), 0), o.device(t, "a1", "computer", "linux", ago(29), 0)
		if err := drive.EraseAccess(o.ctx, o.d, "a1", true); err != nil {
			t.Fatal(err)
		}
		if _, err := o.d.EraseMembers(o.ctx); err != nil {
			t.Fatal(err)
		}
		if n := o.count(t, `SELECT ended FROM drive_ended_devices WHERE hash=?`, drive.TokenHash(computer)); int64(n) != ago(29) {
			t.Errorf("the computer's record is dated %d, want %d", n, ago(29))
		}
		e := &ended{t: t, d: o.d}
		after(e, 340)
		e.told("340 days later", phone, true)
		e.unknown("340 days later, a computer", computer)
		after(e, 366)
		e.unknown("a year later", phone)
	})
	// The member's data can wait for its purge: their organization is suspended, or a restore holds
	// the cell. An erasure that is read again meanwhile does not start the year anew.
	t.Run("a member's own deletion, not purged yet", func(t *testing.T) {
		o, _, _, _, _ := eraseFixture(t)
		phone := o.device(t, "a1", "phone", "ios", ago(29), 0)
		for _, days := range []int{0, 20, 40} {
			at := start.AddDate(0, 0, days)
			o.d.SetClock(func() time.Time { return at })
			if err := drive.EraseAccess(o.ctx, o.d, "a1", days == 0); err != nil {
				t.Fatal(err)
			}
		}
		e := &ended{t: t, d: o.d}
		after(e, 340)
		e.told("340 days later", phone, true)
		after(e, 366)
		e.unknown("a year later", phone)
	})
	// A wipe confirmed long before starts its year anew with what ends the access.
	t.Run("an older wipe, then a member's own deletion", func(t *testing.T) {
		for _, held := range []bool{false, true} { // by a bulk restore's fence
			o, _, _, _, _ := eraseFixture(t)
			st, err := store.Open(o.ctx, o.cfg, testdb.Key)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			o.exec(t, `DELETE FROM drive_erasures`) // not read yet
			e := &ended{t: t, st: st, d: st.Drive()}
			phone, computer := o.device(t, "a1", "phone", "ios", ago(0), 1), o.device(t, "a1", "computer", "linux", ago(0), 1)
			for i, days := range []int{300, 340, 640} { // read again until the purge
				after(e, days)
				e.told(fmt.Sprint(days, " days later"), phone, true)
				if held && i > 0 {
					o.exec(t, `DELETE FROM drive_erasures`)
					o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES('held_erasure:sub-a1','org-a',CURRENT_TIMESTAMP) ON CONFLICT(key) DO NOTHING`)
				}
				if err := st.Users().EraseDirectoryUser(o.ctx, "sub-a1", "org-a", 2); err != nil {
					t.Fatal(err)
				}
			}
			after(e, 664)
			e.told("364 days after the deletion", phone, true)
			e.unknown("a computer", computer)
			after(e, 666)
			e.unknown("a year after the deletion", phone)
		}
	})
	t.Run("a wipe confirmed later", func(t *testing.T) {
		e, ctx := endedAccount(t), context.Background()
		laptop := e.link("desktop")
		id := mustDevices(t, e.d, "ann")[0].ID
		if err := e.d.RevokeDevice(ctx, "ann", id, false, true); err != nil {
			t.Fatal(err)
		}
		if err := drive.ExecSQL(ctx, e.d, `UPDATE drive_devices SET revoked_at=? WHERE id=?`, ago(29), id); err != nil {
			t.Fatal(err)
		}
		if err := e.d.WipeRevokedDevice(ctx, "ann", id); err != nil {
			t.Fatal(err)
		}
		after(e, 20)
		if err := e.d.WipeRevokedDevice(ctx, "ann", id); !errors.Is(err, drive.ErrDenied) {
			t.Fatalf("confirmed twice: %v", err)
		}
		after(e, 340)
		e.told("340 days later", laptop, true)
		after(e, 366)
		e.unknown("a year later", laptop)
	})
	for name, deleted := range map[string]bool{"disabled": false, "disabled, then deleted": true} {
		t.Run(name, func(t *testing.T) {
			e, ctx := endedAccount(t), context.Background()
			laptop := e.link("desktop")
			if err := drive.ExecSQL(ctx, e.d, `UPDATE drive_devices SET revoked_at=? WHERE hash=?`, ago(29), drive.TokenHash(laptop)); err != nil {
				t.Fatal(err)
			}
			e.directory(false)
			if deleted {
				if err := e.st.Users().DeleteDirectoryUser(ctx, "ann", 0, time.Time{}); err != nil {
					t.Fatal(err)
				}
			}
			after(e, 340)
			e.told("340 days later", laptop, true)
			after(e, 366)
			e.unknown("a year later", laptop)
		})
	}
}

// setWipePolicy sets the administrator's wipe policy.
func (e *ended) setWipePolicy(wipes, locked bool) {
	e.t.Helper()
	for k, v := range map[string]bool{drive.DeviceWipeDefaultSetting: wipes, drive.DeviceWipeLockedSetting: locked} {
		if err := e.st.Settings().SetSetting(context.Background(), k, map[bool]string{true: "true", false: "false"}[v]); err != nil {
			e.t.Fatal(err)
		}
	}
}

// What a disabling said about the devices was lifted when the account became active again. The next
// end of access follows the policy as it is then, and says again only what it wants to say.
func TestAnOldWipeFollowsTheNextEndOfAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remove := func(e *ended) {
		e.t.Helper()
		if err := e.st.Users().DeleteDirectoryUser(ctx, "ann", 0, time.Time{}); err != nil {
			e.t.Fatal(err)
		}
	}
	unlinked := func(e *ended, token string, days int) {
		e.t.Helper()
		if err := drive.ExecSQL(ctx, e.d, `UPDATE drive_devices SET revoked_at=? WHERE hash=?`, time.Now().AddDate(0, 0, -days).Unix(), drive.TokenHash(token)); err != nil {
			e.t.Fatal(err)
		}
	}
	t.Run("wipes forbidden since", func(t *testing.T) {
		e := endedAccount(t)
		laptop, before := e.link("desktop"), e.link("phone")
		e.directory(false)
		e.directory(true)
		unlinked(e, before, 40)
		e.setWipePolicy(false, true)
		e.directory(false)
		e.told("disabled", laptop, false)
		e.unknown("disabled, unlinked long before", before)
		remove(e)
		e.told("disabled, then deleted", laptop, false)
	})
	t.Run("wipes forbidden since, deleted", func(t *testing.T) {
		e := endedAccount(t)
		laptop := e.link("desktop")
		e.directory(false)
		e.directory(true)
		e.setWipePolicy(false, true)
		remove(e)
		e.told("deleted", laptop, false)
		if n, err := drive.QueryInt(ctx, e.d, `SELECT COUNT(*) FROM drive_ended_devices WHERE wipe=0`); err != nil || n != 1 {
			t.Fatalf("%d records without a wipe, %v", n, err)
		}
	})
	t.Run("wipes allowed", func(t *testing.T) {
		for _, locked := range []bool{false, true} {
			e := endedAccount(t)
			disabled, deleted := e.link("desktop"), e.link("desktop")
			e.directory(false)
			e.directory(true)
			e.setWipePolicy(locked, locked) // locked to wipe, or free with "keep files" preset
			unlinked(e, disabled, 40)
			unlinked(e, deleted, 40)
			e.directory(false)
			e.told("disabled, unlinked 40 days before", disabled, true)
			e.directory(true)
			remove(e)
			e.told("deleted, unlinked 40 days before", deleted, true)
		}
	})
	t.Run("forbidden while disabled", func(t *testing.T) {
		e := endedAccount(t)
		laptop := e.link("desktop")
		e.directory(false)
		e.setWipePolicy(false, true)
		e.directory(false)
		e.told("disabled before the lock, and told again", laptop, true)
		remove(e)
		e.told("then deleted", laptop, true)
	})
	t.Run("closed by a strike", func(t *testing.T) {
		e := endedAccount(t)
		laptop := e.link("desktop")
		e.directory(false)
		e.directory(true)
		for range 3 {
			if _, err := e.d.RecordStrike(ctx, "admin", "ann", "", "N1"); err != nil {
				t.Fatal(err)
			}
		}
		e.told("closed", laptop, false)
	})
	// The owner's own deletion clears their phones; computers keep their synced files.
	t.Run("deleted by its owner", func(t *testing.T) {
		o, _, _, _, _ := eraseFixture(t)
		st, err := store.Open(o.ctx, o.cfg, testdb.Key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		e := &ended{t: t, st: st, d: o.d}
		month := time.Now().AddDate(0, 0, -40).Unix()
		computer, phone := o.device(t, "a1", "computer", "linux", time.Now().AddDate(0, 0, -20).Unix(), 3), o.device(t, "a1", "phone", "ios", month, 3)
		still := o.device(t, "a2", "computer", "linux", month, 3)
		o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a2',status='inactive' WHERE id='a2'`)
		for _, sub := range []string{"sub-a1", "sub-a2"} {
			if err := st.Users().EraseDirectoryUser(o.ctx, sub, "org-a", 2); err != nil {
				t.Fatal(err)
			}
		}
		check := func(when string) {
			e.told(when+", a computer", computer, false)
			e.told(when+", a phone", phone, true)
			e.told(when+", a computer of a disabled account", still, true)
		}
		check("deleted")
		if _, err := o.d.EraseMembers(o.ctx); err != nil {
			t.Fatal(err)
		}
		check("erased")
	})
}
