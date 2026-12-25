package drive_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// answers are what a device can hear, by the word the tables below use. "wait!" is "wait" while the
// wipe can still be confirmed. That needs a signed-in user, so with an ended account it says only that
// the request is not lost.
const (
	works    = "works"   // it is linked
	paused   = "paused"  // it is linked, and its organization is stopped or the app is off
	keep     = "keep"    // it is unlinked; its files stay
	wipe     = "wipe"    // it is unlinked and erases its files
	wait     = "wait"    // it is unlinked, and a wipe waits for its user
	confirm  = "wait!"   // and the user can confirm it
	later    = "later"   // the server can't tell now
	laterYet = "later!"  // and a wipe can be confirmed meanwhile
	unlogged = "refused" // after another word: its wipe is listed, but a deleted organization logs nothing any more
	unknown  = "unknown" // nothing is known of it any more: like "keep", without the reason
)

// hears is one device's answer. A wipe that can be confirmed is confirmed, and must then be told.
func (e *ended) hears(token, id string) string {
	e.t.Helper()
	ask := func() string {
		var r drive.ErrDeviceRevoked
		_, err := e.d.DeviceUser(context.Background(), token, anyKey)
		switch {
		case err == nil:
			return works
		case errors.As(err, &r) && r.Wipe && r.WipePending:
			return "wipe and wait"
		case errors.As(err, &r) && r.Wipe:
			return wipe
		case errors.As(err, &r) && r.WipePending:
			return wait
		case errors.As(err, &r):
			return keep
		case errors.Is(err, drive.ErrHeld):
			return later
		case errors.Is(err, drive.ErrOrgNotActive):
			return paused
		case errors.Is(err, drive.ErrDenied):
			return unknown
		}
		return err.Error()
	}
	got := ask()
	listed := false
	pending, err := e.d.PendingWipes(context.Background(), e.user)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, d := range pending {
		listed = listed || d.ID == id
	}
	err = e.d.WipeRevokedDevice(context.Background(), e.user, id)
	if listed && err != nil && strings.Contains(err.Error(), "no such org") {
		return got + " " + unlogged
	}
	if (err == nil) != listed {
		return fmt.Sprintf("%s, listed %v but confirmed with %v", got, listed, err)
	}
	if err == nil {
		if after := ask(); after != wipe {
			return got + ", confirmed, then " + after
		}
		if got == wait {
			return confirm
		}
		if got == later {
			return laterYet
		}
	}
	return got
}

// starts are the states a device is in before anything happens to its account.
var starts = []string{"linked", "unlinked", "unlinked with a wipe", "wipe asked for", "expired"}

func (e *ended) start(what, id string) {
	e.t.Helper()
	switch what {
	case "linked":
		return
	case "expired":
		if err := drive.ExpireLink(context.Background(), e.d, id); err != nil {
			e.t.Fatal(err)
		}
		return
	}
	if err := e.d.RevokeDevice(context.Background(), e.user, id, what == "unlinked with a wipe", what == "wipe asked for"); err != nil {
		e.t.Fatal(err)
	}
}

// TestWhatARevokedDeviceIsTold is the table of drive_devices.wipe (devices.go): every state against
// everything that can happen to the account, the policy, the row and the database. A new state is a
// new row, a new way out a new column, and none may lose a wipe or invent one.
func TestWhatARevokedDeviceIsTold(t *testing.T) {
	t.Parallel()
	start := time.Now()
	type step func(*ended)
	noCleanUp := func(days int) step {
		return func(e *ended) { e.d.SetClock(func() time.Time { return start.AddDate(0, 0, days) }) }
	}
	after := func(days int) step { // and the hourly clean-up has run
		return func(e *ended) {
			noCleanUp(days)(e)
			e.prune(start.AddDate(0, 0, days))
		}
	}
	directory := func(d store.DirectoryUser) step {
		return func(e *ended) {
			e.t.Helper()
			e.rev++
			d.ID, d.Provider, d.Subject, d.Username, d.Email, d.Revision = e.user, "kysignon", "sub-ann", "ann", "ann@local.test", e.rev
			if _, err := e.st.Users().ApplyDirectoryUser(context.Background(), &d); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	disable, enable := directory(store.DirectoryUser{}), directory(store.DirectoryUser{Active: true})
	keepFiles, pause := directory(store.DirectoryUser{KeepFiles: true}), directory(store.DirectoryUser{Paused: true})
	noWipes, wipes := func(e *ended) { e.setWipePolicy(false, true) }, func(e *ended) { e.setWipePolicy(true, false) }
	remove := func(e *ended) {
		if err := e.st.Users().DeleteDirectoryUser(context.Background(), e.user, 0, time.Time{}); err != nil {
			e.t.Fatal(err)
		}
	}
	reset := func(e *ended) {
		if err := e.st.Users().RevokeDirectoryCredentials(context.Background(), e.user); err != nil {
			e.t.Fatal(err)
		}
	}
	strikes := func(e *ended) {
		for range 3 {
			if _, err := e.d.RecordStrike(context.Background(), "admin", e.user, "", "N1"); err != nil {
				e.t.Fatal(err)
			}
		}
	}
	restore := func(e *ended) {
		if err := e.st.ResetAfterRestore(context.Background()); err != nil {
			e.t.Fatal(err)
		}
	}
	for _, c := range []struct {
		when  string
		steps []step
		want  [5]string // as starts
	}{
		{"nothing", nil, [5]string{works, keep, wipe, confirm, unknown}},
		{"29 days", []step{after(29)}, [5]string{works, keep, wipe, confirm, unknown}},
		{"40 days", []step{after(40)}, [5]string{works, unknown, wipe, unknown, unknown}},
		{"40 days, not cleaned up", []step{noCleanUp(40)}, [5]string{works, unknown, wipe, unknown, unknown}},
		{"366 days", []step{after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}},

		{"paused", []step{pause}, [5]string{paused, keep, wipe, confirm, unknown}},
		{"disabled", []step{disable}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled for 40 days", []step{disable, after(40)}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled for 366 days", []step{disable, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled after 40 days", []step{after(40), disable}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"disabled, back", []step{disable, enable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"disabled, back after 40 days", []step{disable, after(40), enable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"disabled, back for 40 days", []step{disable, enable, after(40)}, [5]string{keep, keep, wipe, confirm, keep}},
		{"disabled, back, 366 days", []step{disable, enable, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled twice", []step{disable, enable, disable}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled twice at once, back", []step{disable, disable, enable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"disabled, back, disabled, back", []step{disable, enable, disable, enable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"disabled, said again after 20 days, 364 days", []step{disable, after(20), disable, after(364)}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled, said again after 20 days, 366 days", []step{disable, after(20), disable, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled, back, disabled after 20 days, 370 days", []step{disable, enable, after(20), disable, after(370)}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled twice, 40 days between", []step{disable, enable, after(40), disable}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled twice, 300 days between, 400 days", []step{disable, enable, after(300), disable, after(400)}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled, back, deleted after 300 days, 400 days", []step{disable, enable, after(300), remove, after(400)}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled, said again after 300 days, 400 days", []step{disable, after(300), disable, after(400)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled twice, 370 days between", []step{disable, enable, after(370), disable}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled, back, no wipes, disabled after 300 days, 400 days", []step{disable, enable, after(300), noWipes, disable, after(400)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled twice, back", []step{disable, enable, after(40), disable, after(80), enable}, [5]string{keep, keep, wipe, confirm, keep}},

		// A wipe confirmed long before starts its year anew with the end of access, once.
		{"disabled after 300 days, 100 days", []step{after(300), disable, after(400)}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"the same, disabled again meanwhile", []step{after(300), disable, after(340), disable, after(680)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled after 300 days, back, disabled after 340", []step{after(300), disable, enable, after(340), disable, after(680)}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"disabled after 300 days with no wipes, 100 days", []step{after(300), noWipes, disable, after(400)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"KyIdentity was restored after 300 days, 100 days", []step{after(300), keepFiles, after(400)}, [5]string{unknown, unknown, unknown, unknown, unknown}},

		{"policy locked to no wipe", []step{noWipes}, [5]string{works, keep, wipe, confirm, unknown}},
		{"no wipes, disabled", []step{noWipes, disable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"no wipes, disabled, back after 40 days", []step{noWipes, disable, after(40), enable}, [5]string{unknown, unknown, wipe, confirm, unknown}},
		{"disabled, then no wipes", []step{disable, noWipes}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled, then no wipes, disabled again", []step{disable, noWipes, disable}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled, back, no wipes, disabled", []step{disable, enable, noWipes, disable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"the same, back after 40 days", []step{disable, enable, noWipes, disable, after(40), enable}, [5]string{unknown, unknown, wipe, confirm, unknown}},
		{"no wipes, disabled, back, wipes, disabled", []step{noWipes, disable, enable, wipes, disable}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"the same, back", []step{noWipes, disable, enable, wipes, disable, enable}, [5]string{keep, keep, wipe, confirm, keep}},
		{"the same, 40 days between", []step{noWipes, disable, enable, after(40), wipes, disable}, [5]string{unknown, unknown, wipe, wipe, unknown}},

		{"KyIdentity was restored", []step{keepFiles}, [5]string{unknown, keep, wipe, confirm, unknown}},
		{"KyIdentity was restored, disabled after 20 days, 370 days", []step{keepFiles, after(20), disable, after(370)}, [5]string{wipe, wipe, unknown, wipe, wipe}},
		{"KyIdentity was restored, back after 40 days", []step{keepFiles, after(40), enable}, [5]string{unknown, unknown, wipe, confirm, unknown}},
		{"disabled, back, KyIdentity was restored", []step{disable, enable, keepFiles}, [5]string{keep, keep, wipe, confirm, keep}},
		{"two-step reset", []step{reset}, [5]string{unknown, keep, wipe, confirm, unknown}},
		{"two-step reset, disabled after 300 days, 400 days", []step{reset, after(300), disable, after(400)}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"two-step reset, deleted after 300 days", []step{reset, after(300), remove}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"disabled, back, two-step reset", []step{disable, enable, reset}, [5]string{keep, keep, wipe, confirm, keep}},
		{"closed by strikes", []step{strikes}, [5]string{keep, keep, wipe, confirm, unknown}},
		{"disabled, back, closed by strikes", []step{disable, enable, strikes}, [5]string{keep, keep, wipe, confirm, keep}},

		{"deleted", []step{remove}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"deleted 40 days ago", []step{remove, after(40)}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"deleted 366 days ago", []step{remove, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"disabled, deleted", []step{disable, after(40), remove}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"disabled, back, deleted", []step{disable, enable, after(40), remove}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"no wipes, deleted", []step{noWipes, remove}, [5]string{keep, keep, wipe, keep, keep}},
		{"disabled, back, no wipes, deleted", []step{disable, enable, noWipes, remove}, [5]string{keep, keep, wipe, keep, keep}},

		{"restored from a capsule", []step{restore}, [5]string{unknown, unknown, wipe, unknown, unknown}},
		{"disabled, restored from a capsule", []step{disable, restore}, [5]string{unknown, unknown, wipe, unknown, unknown}},
		{"disabled, back, restored from a capsule", []step{disable, enable, restore}, [5]string{unknown, unknown, wipe, unknown, unknown}},
		{"deleted, restored from a capsule", []step{remove, restore}, [5]string{wipe, wipe, wipe, wipe, wipe}},
	} {
		t.Run(c.when, func(t *testing.T) {
			e := endedAccount(t)
			token, id := [5]string{}, [5]string{}
			seen := map[string]bool{}
			for i, what := range starts {
				token[i] = e.link("desktop")
				for _, d := range mustDevices(t, e.d, "ann") {
					if !seen[d.ID] {
						seen[d.ID], id[i] = true, d.ID
					}
				}
				e.start(what, id[i])
			}
			for _, s := range c.steps {
				s(e)
			}
			for i, what := range starts {
				if got := e.hears(token[i], id[i]); got != c.want[i] {
					t.Errorf("%s: %s, want %s", what, got, c.want[i])
				}
			}
		})
	}
}

// The policy is read as devicePolicy (internal/api) reads it, whatever way it is spelled.
func TestWipePolicySpellings(t *testing.T) {
	t.Parallel()
	for no, yes := range map[string]string{"0": "1", "f": "t", "F": "T", "false": "true", "FALSE": "TRUE", "False": "True"} {
		for _, c := range []struct{ wipes, locked, want string }{{no, yes, keep}, {yes, yes, wipe}, {no, no, wipe}} {
			e := endedAccount(t)
			token := e.link("desktop")
			for k, v := range map[string]string{drive.DeviceWipeDefaultSetting: c.wipes, drive.DeviceWipeLockedSetting: c.locked} {
				if err := e.st.Settings().SetSetting(context.Background(), k, v); err != nil {
					t.Fatal(err)
				}
			}
			id := mustDevices(t, e.d, "ann")[0].ID
			e.directory(false)
			if got := e.hears(token, id); got != c.want {
				t.Errorf("default %q, locked %q: %s, want %s", c.wipes, c.locked, got, c.want)
			}
		}
	}
}

// TestWhatARevokedDeviceIsToldByOrg goes on for a multi-tenant server: the organization is stopped or
// deleted, a member deletes their account, or the cell holds everyone. Phones and computers differ.
func TestWhatARevokedDeviceIsToldByOrg(t *testing.T) {
	t.Parallel()
	start := time.Now()
	type step func(*orgs, *ended)
	exec := func(q string) step { return func(o *orgs, _ *ended) { o.exec(o.t, q) } }
	do := func(f func(*orgs) error) step {
		return func(o *orgs, _ *ended) {
			if err := f(o); err != nil {
				o.t.Fatal(err)
			}
		}
	}
	noCleanUp := func(days int) step {
		return func(o *orgs, _ *ended) { o.d.SetClock(func() time.Time { return start.AddDate(0, 0, days) }) }
	}
	after := func(days int) step {
		return func(o *orgs, e *ended) {
			noCleanUp(days)(o, e)
			e.prune(start.AddDate(0, 0, days))
		}
	}
	inactive := exec(`UPDATE users SET status='inactive' WHERE id='a1'`)
	disable := func(o *orgs, e *ended) {
		do(func(o *orgs) error { return drive.EndAccess(o.ctx, o.d, "a1") })(o, e)
		inactive(o, e)
	}
	enable := exec(`UPDATE users SET status='active' WHERE id='a1'`)
	erasure := func(first bool) step { // KyIdentity's notice that the member deleted their account
		return func(o *orgs, e *ended) {
			exec(`INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a1','org-a',1) ON CONFLICT DO NOTHING`)(o, e)
			do(func(o *orgs) error { return drive.EraseAccess(o.ctx, o.d, "a1", first) })(o, e)
			inactive(o, e)
		}
	}
	erase, eraseAgain := erasure(true), erasure(false)
	purgeMember := do(func(o *orgs) error { _, err := o.d.EraseMembers(o.ctx); return err })
	endedOnly := func(o *orgs, e *ended) { // an end of access that erases nothing, such as the policy's
		do(func(o *orgs) error {
			tx, err := o.db.BeginTx(o.ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := o.d.DropOldWipes(o.ctx, tx, "a1", drive.AllWipes); err != nil {
				return err
			}
			if err := o.d.RevokeUserCredentials(o.ctx, tx, "a1"); err != nil {
				return err
			}
			return tx.Commit()
		})(o, e)
		inactive(o, e)
	}
	noWipes := exec(`INSERT INTO server_settings(key,value,updated_at) VALUES('` + drive.DeviceWipeDefaultSetting + `','false',CURRENT_TIMESTAMP),('` + drive.DeviceWipeLockedSetting + `','true',CURRENT_TIMESTAMP)`)
	stopped := exec(`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`)
	gone := func(o *orgs, _ *ended) { o.deleted(o.t, "org-a") }
	goneAgain := func(o *orgs, _ *ended) { o.says(o.t, "org-a", suitedir.OrgDeleted, 1<<41) }
	soon := func(o *orgs, _ *ended) { o.says(o.t, "org-a", suitedir.OrgDeletionScheduled, 1<<39) }
	purgeOrg := do(func(o *orgs) error { _, err := o.d.PurgeOrgs(o.ctx); return err })
	held := exec(`UPDATE server_settings SET value='0' WHERE key='` + drive.OrgsFreshUntil + `'`)
	inTx := func(f func(*orgs, *sql.Tx) error) step {
		return do(func(o *orgs) error {
			tx, err := o.db.BeginTx(o.ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if err := f(o, tx); err != nil {
				return err
			}
			return tx.Commit()
		})
	}
	restore := func(o *orgs, e *ended) {
		// eraseFixture lists the erasure, which the erasure step does here.
		exec(`DELETE FROM drive_erasures`)(o, e)
		inTx(func(o *orgs, tx *sql.Tx) error {
			_, err := drive.FenceAccounts(o.ctx, tx, drive.Now(o.d))
			return errors.Join(drive.FenceDevices(o.ctx, tx, drive.Now(o.d)), err)
		})(o, e)
	}
	signOut := func(end drive.LinksEnd) step { // everywhere, in KyIdentity
		return inTx(func(o *orgs, tx *sql.Tx) error {
			_, err := o.d.RevokeLinkedDevices(o.ctx, tx, "kysignon", "sub-a1", "org-a", drive.Now(o.d).Add(time.Second), end)
			return err
		})
	}
	newPassword, unexplained, revoke := signOut(drive.LinksExpired), signOut(drive.LinksRevoked), signOut(drive.LinksWiped)
	sent := inTx(func(o *orgs, tx *sql.Tx) error { return o.d.AccessRead(o.ctx, tx, "a1") }) // KyIdentity sent the account
	all := [5]string{wipe, wipe, wipe, wipe, wipe}
	dropOld := inTx(func(o *orgs, tx *sql.Tx) error { return o.d.DropOldWipes(o.ctx, tx, "a1", drive.ForbiddenWipes) })
	waits, back := [5]string{later, later, wipe, laterYet, later}, [5]string{keep, keep, wipe, confirm, keep}
	asked, lapsed := [5]string{later, later, wipe, confirm, later}, [5]string{unknown, unknown, wipe, confirm, unknown}
	none := [5]string{unknown, unknown, unknown, unknown, unknown}
	signIn, unlinked := [5]string{unknown, keep, wipe, confirm, unknown}, [5]string{keep, keep, wipe, confirm, keep}
	gonePart := [5]string{unknown, unknown, wipe, unknown, unknown}
	for _, c := range []struct {
		when             string
		steps            []step
		phone, computers [5]string // as starts
	}{
		{"nothing", nil, [5]string{works, keep, wipe, confirm, unknown}, [5]string{works, keep, wipe, confirm, unknown}},
		{"organization stopped", []step{stopped}, [5]string{paused, keep, wipe, confirm, unknown}, [5]string{paused, keep, wipe, confirm, unknown}},
		{"disabled, organization stopped", []step{disable, stopped}, all, all},
		{"disabled after 300 days, disabled again after 340, 60 days", []step{after(300), disable, after(340), disable, after(400)}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},

		{"password changed", []step{newPassword}, signIn, signIn},
		{"password changed, 40 days", []step{newPassword, after(40)}, gonePart, gonePart},
		{"password changed, back in 40 days, disabled", []step{newPassword, after(40), disable}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"password changed twice, 364 days between, disabled", []step{newPassword, after(364), newPassword, after(366), disable}, none, none},
		{"password changed, access revoked", []step{newPassword, revoke}, all, all},
		{"access revoked", []step{revoke}, all, all},
		{"access revoked, password changed", []step{revoke, newPassword}, all, all},
		{"access revoked twice, 364 days between", []step{revoke, after(364), revoke, after(366)}, none, none},
		{"access revoked, disabled, back", []step{revoke, disable, enable}, all, all},
		{"disabled, back, access revoked", []step{disable, enable, revoke}, all, all},
		{"password changed, signed out without a reason", []step{newPassword, unexplained}, unlinked, unlinked},
		{"the same, password changed again", []step{newPassword, unexplained, newPassword}, unlinked, unlinked},
		{"signed out without a reason, access revoked", []step{unexplained, revoke}, all, all},
		{"password changed, access revoked after 300 days, 364 days", []step{newPassword, after(300), revoke, after(664)}, [5]string{wipe, unknown, unknown, unknown, wipe}, [5]string{wipe, unknown, unknown, unknown, wipe}},
		{"password changed, access revoked after 366 days", []step{newPassword, after(366), revoke}, none, none},
		{"the same, not cleaned up", []step{newPassword, noCleanUp(366), revoke}, none, none},
		{"password changed, disabled after 366 days, not cleaned up", []step{newPassword, noCleanUp(366), disable}, none, none},
		{"password changed, deleted by its owner", []step{newPassword, erase, purgeMember}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"password changed, organization deleted", []step{newPassword, gone, purgeOrg}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"not in use for 15 days", []step{after(15)}, signIn, signIn},
		{"not in use for 15 days, access revoked", []step{after(15), revoke}, all, all},
		{"the same, not cleaned up", []step{noCleanUp(15), revoke}, all, all},
		{"not in use for 15 days, password changed, not cleaned up", []step{noCleanUp(15), newPassword}, signIn, signIn},
		{"not in use for 15 days, disabled", []step{after(15), disable}, all, all},
		// A policy locked to no wipe binds both alike.
		{"no wipes, access revoked", []step{noWipes, revoke}, unlinked, unlinked},
		{"no wipes, disabled", []step{noWipes, disable}, unlinked, unlinked},
		{"no wipes, password changed, disabled", []step{noWipes, newPassword, disable}, unlinked, unlinked},
		{"access revoked, database restored", []step{revoke, restore}, all, all},
		{"password changed, database restored", []step{newPassword, restore}, asked, asked},
		{"the same, account sent", []step{newPassword, restore, sent}, signIn, signIn},
		{"the same, organization stopped", []step{newPassword, restore, sent, stopped}, signIn, signIn},
		{"password changed, database restored, disabled since", []step{newPassword, restore, disable}, all, all},
		{"database restored, access revoked", []step{restore, revoke}, all, all},
		{"the same, account sent", []step{restore, revoke, sent}, all, all},

		{"held", []step{held}, [5]string{later, keep, wipe, confirm, unknown}, [5]string{later, keep, wipe, confirm, unknown}},
		{"disabled, held", []step{disable, held}, waits, waits},
		{"disabled, back, held", []step{disable, enable, held}, waits, waits},

		{"account deleted by its owner", []step{erase}, all, [5]string{keep, keep, wipe, confirm, keep}},
		{"the same, purged", []step{erase, purgeMember}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"the same, 40 days later", []step{erase, purgeMember, after(40)}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"no wipes, deleted by its owner", []step{noWipes, erase, purgeMember}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"disabled, then deleted", []step{disable, erase, purgeMember}, all, all},
		{"ended without wipes, back after 40 days, deleted by its owner", []step{endedOnly, after(40), enable, erase}, [5]string{unknown, unknown, wipe, wipe, wipe}, [5]string{unknown, unknown, wipe, confirm, keep}},
		{"the same, purged", []step{endedOnly, after(40), enable, erase, purgeMember}, [5]string{unknown, unknown, wipe, wipe, wipe}, [5]string{unknown, unknown, wipe, keep, keep}},
		{"disabled, back after 40 days, deleted by its owner", []step{disable, after(40), enable, erase, purgeMember}, all, [5]string{keep, keep, wipe, keep, keep}},

		{"deleted by its owner after 300 days, purged 100 days later", []step{after(300), erase, after(400), purgeMember, after(664)}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"the same, a year after the deletion", []step{after(300), erase, after(400), purgeMember, after(666)}, [5]string{unknown, unknown, unknown, unknown, unknown}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"deleted by its owner after 300 days, organization stopped, 100 days", []step{after(300), erase, stopped, after(400)}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"the same, read again, 364 days", []step{after(300), erase, stopped, after(400), eraseAgain, after(664)}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"the same, read again, 366 days", []step{after(300), erase, stopped, after(400), eraseAgain, after(666)}, [5]string{unknown, unknown, unknown, unknown, unknown}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"40 days, not cleaned up, deleted by its owner", []step{noCleanUp(40), erase}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{keep, unknown, wipe, unknown, keep}},
		{"disabled, back, deleted by its owner after 300 days, 100 days", []step{disable, enable, after(300), erase, after(400)}, all, [5]string{unknown, unknown, unknown, unknown, unknown}},

		{"organization to be deleted", []step{soon}, [5]string{paused, keep, wipe, confirm, unknown}, [5]string{paused, keep, wipe, confirm, unknown}},
		{"organization deleted", []step{gone}, all, [5]string{unknown, keep, wipe, wait + " " + unlogged, keep}},
		{"the same, 40 days later, not purged", []step{gone, after(40)}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"the same, purged", []step{gone, purgeOrg}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"the same, purged after 300 days, 364 days", []step{gone, after(300), purgeOrg, after(364)}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"the same, 366 days", []step{gone, after(300), purgeOrg, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}, [5]string{keep, unknown, unknown, unknown, unknown}},
		{"the same, said again after 20 days, 366 days", []step{gone, after(20), goneAgain, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}, [5]string{keep, unknown, unknown, unknown, unknown}},
		{"disabled, organization deleted, purged after 300 days, 364 days", []step{disable, gone, after(300), purgeOrg, after(364)}, all, all},
		{"the same, 366 days", []step{disable, gone, after(300), purgeOrg, after(366)}, [5]string{unknown, unknown, unknown, unknown, unknown}, [5]string{unknown, unknown, unknown, unknown, unknown}},
		{"40 days, not cleaned up, organization deleted", []step{noCleanUp(40), gone}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{unknown, unknown, wipe, unknown, keep}},
		{"the same, purged", []step{noCleanUp(40), gone, purgeOrg}, [5]string{wipe, keep, wipe, keep, wipe}, [5]string{keep, keep, wipe, keep, keep}},
		{"the same, not in use for 15 days", []step{noCleanUp(15), gone}, all, [5]string{unknown, keep, wipe, wait + " " + unlogged, keep}},
		{"no wipes, organization deleted", []step{noWipes, gone, purgeOrg}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"ended without wipes, back after 40 days, organization deleted", []step{endedOnly, after(40), enable, gone, purgeOrg}, [5]string{unknown, unknown, wipe, wipe, wipe}, [5]string{unknown, unknown, wipe, keep, keep}},
		{"disabled, organization deleted", []step{disable, gone, purgeOrg}, all, all},
		{"disabled, back, organization deleted", []step{disable, enable, gone, purgeOrg}, all, [5]string{keep, keep, wipe, keep, keep}},

		{"database restored", []step{restore}, asked, asked},
		{"the same, account sent", []step{restore, sent}, [5]string{unknown, keep, wipe, confirm, unknown}, [5]string{unknown, keep, wipe, confirm, unknown}},
		{"the same, organization stopped", []step{restore, sent, stopped}, [5]string{later, keep, wipe, confirm, unknown}, [5]string{later, keep, wipe, confirm, unknown}},
		{"database restored, account never sent", []step{restore, after(31)}, [5]string{unknown, unknown, wipe, unknown, unknown}, [5]string{unknown, unknown, wipe, unknown, unknown}},
		{"the same, disabled then", []step{restore, after(31), disable}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"the same, not cleaned up before", []step{restore, noCleanUp(31), disable}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"the same, revoked then", []step{restore, after(31), revoke}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"the same, revoked, not cleaned up before", []step{restore, noCleanUp(31), revoke}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"the same, deleted by its owner then", []step{restore, after(31), erase}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{keep, unknown, wipe, unknown, keep}},
		{"database restored, disabled after 366 days", []step{restore, after(366), disable}, none, none},
		{"database restored, organization stopped", []step{restore, stopped}, asked, asked},
		{"database restored, organization deleted", []step{restore, gone}, all, [5]string{keep, keep, wipe, wait + " " + unlogged, keep}},
		{"database restored, disabled since", []step{restore, disable}, all, all},
		{"database restored, deleted since", []step{restore, erase, purgeMember}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"disabled, database restored", []step{disable, restore}, waits, waits},
		{"the same, still disabled", []step{disable, restore, sent}, all, all},
		// Only the backup says that it is disabled, and a wipe can't be undone.
		{"the same, never sent", []step{disable, restore, after(31)}, lapsed, lapsed},
		{"the same, not cleaned up", []step{disable, restore, noCleanUp(31)}, waits, waits},
		{"the same, disabled after 29 days, 2 days", []step{disable, restore, after(29), disable, sent, after(31)}, all, all},
		{"the same, sent after 29 days, 2 days", []step{disable, restore, after(29), sent, after(31)}, all, all},
		{"the same, active after 29 days, 2 days", []step{disable, restore, after(29), enable, sent, after(31)}, back, back},
		{"the same, never sent, disabled after 31 days", []step{disable, restore, after(31), disable}, all, all},
		{"the same, never sent, disabled when a year is over", []step{disable, restore, after(366), disable}, none, none},
		{"the same, never sent, revoked after 31 days", []step{disable, restore, after(31), revoke}, [5]string{wipe, wipe, wipe, wipe, wipe}, [5]string{wipe, wipe, wipe, wipe, wipe}},
		{"the same, sent after 20 days", []step{disable, restore, after(20), sent}, all, all},
		{"the same, restored twice", []step{disable, restore, restore, sent}, all, all},
		// A second restore finds the links the first one ended, and doesn't start their year anew.
		{"restored again after 200 days", []step{restore, sent, after(200), restore}, [5]string{later, unknown, wipe, unknown, later}, [5]string{later, unknown, wipe, unknown, later}},
		{"the same, account sent", []step{restore, sent, after(200), restore, sent}, gonePart, gonePart},
		{"the same, revoked after 364 days", []step{restore, sent, after(200), restore, sent, after(364), revoke}, [5]string{wipe, unknown, wipe, unknown, wipe}, [5]string{wipe, unknown, wipe, unknown, wipe}},
		{"the same, revoked after 366 days", []step{restore, sent, after(200), restore, sent, after(366), revoke}, none, none},
		{"the same, not cleaned up", []step{restore, sent, after(200), restore, sent, noCleanUp(366), revoke}, none, none},
		{"the same, active again", []step{disable, restore, enable, sent}, back, back},
		{"the same, still disabled, then active", []step{disable, restore, disable, enable}, back, back},
		{"the same, deleted since", []step{disable, restore, erase, purgeMember}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"the same, organization deleted, not purged", []step{disable, restore, gone}, all, [5]string{keep, keep, wipe, wait + " " + unlogged, keep}},
		{"the same, organization deleted", []step{disable, restore, gone, purgeOrg}, all, [5]string{keep, keep, wipe, keep, keep}},
		{"disabled, back, database restored", []step{disable, enable, restore}, waits, waits},
		{"the same, still active", []step{disable, enable, restore, sent}, back, back},
		{"the same, never sent", []step{disable, enable, restore, after(31)}, lapsed, lapsed},
		{"the same, disabled since", []step{disable, enable, restore, disable}, all, all},
		{"the same, disabled since, no wipes", []step{disable, enable, noWipes, restore, dropOld, disable}, back, back},
		{"the same, organization deleted", []step{disable, enable, restore, gone, purgeOrg}, all, [5]string{keep, keep, wipe, keep, keep}},
	} {
		t.Run(c.when, func(t *testing.T) {
			t.Parallel()
			o, _, _, _, _ := eraseFixture(t)
			e := &ended{t: t, d: o.d, user: "a1"}
			names := map[string][5]string{"android": c.phone, "windows": c.computers}
			for platform := range names {
				for _, what := range starts {
					name := platform + strings.ReplaceAll(what, " ", "-")
					o.device(t, "a1", name, platform, 0, 0)
					e.start(what, "dev-a1"+name)
				}
			}
			for _, s := range c.steps {
				s(o, e)
			}
			for platform, want := range names {
				for i, what := range starts {
					name := platform + strings.ReplaceAll(what, " ", "-")
					if got := e.hears("kyd_a1"+name, "dev-a1"+name); got != want[i] {
						t.Errorf("%s, %s: %s, want %s", platform, what, got, want[i])
					}
				}
			}
		})
	}
}
