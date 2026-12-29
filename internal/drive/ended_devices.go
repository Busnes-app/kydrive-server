package drive

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// endedDevicesSchema is drive schema 59: what a device of a deleted account or organization is
// told when it asks. Its own row names a person and goes with them; this one holds the hash of
// its token, whether it wipes, and the date (Unix seconds) of what it is told: that of its row, from
// which it is told for deviceEndedKeep.
const endedDevicesSchema = `
CREATE TABLE drive_ended_devices(hash TEXT PRIMARY KEY,ended BIGINT NOT NULL,wipe BIGINT NOT NULL);
CREATE INDEX drive_ended_devices_ended ON drive_ended_devices(ended);
`

// phoneOf is true for device row $D of a phone.
func phoneOf(d string) string { return d + `.platform IN ('android','ios')` }

// endGoneOrg tells the phones of an org to wipe, in the transaction that reads that it is deleted for
// good (applyOrgs), which happens once: an org that is only missing, stopped or scheduled for deletion
// is not gone. The owner decided that every app then clears its phones, so the administrator's wipe
// policy has no say, nor anything said about a link before; computers keep their synced files. A link
// that has only run out counts too, as when a member deletes their account. One that was unlinked and
// is past revokedKeep says nothing any more.
func (s *Store) endGoneOrg(ctx context.Context, tx *sql.Tx, org string) error {
	now := s.nowTime()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=?,revoked_at=? WHERE org_id=? AND `+phoneOf("drive_devices")+` AND NOT `+revokedOut,
		wipeNow, now.Unix(), org, now.Add(-deviceRevokedKeep).Unix(), now.Add(-deviceEndedKeep).Unix())
	if err != nil {
		return err
	}
	if err := s.revokeExpired(ctx, tx, `org_id=?`, org); err != nil {
		return err
	}
	return settleGoneOrgs(ctx, tx, `id=?`, org)
}

// endOlderGoneOrgs is endGoneOrg for orgs that a release before schema 59 read as deleted, before the
// update or beside this release during it, before their devices are recorded or cleaned up. A phone that is told to
// wipe already keeps its date, so a purge that has to be repeated starts no new year.
func (s *Store) endOlderGoneOrgs(ctx context.Context, tx *sql.Tx) error {
	now := s.nowTime()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=?,revoked_at=? WHERE wipe<>? AND org_id IN (SELECT id FROM drive_orgs WHERE status='deleted' AND seeded=0) AND `+phoneOf("drive_devices")+` AND NOT `+revokedOut,
		wipeNow, now.Unix(), wipeNow, now.Add(-deviceRevokedKeep).Unix(), now.Add(-deviceEndedKeep).Unix())
	if err != nil {
		return err
	}
	if err := s.revokeExpired(ctx, tx, `org_id IN (SELECT id FROM drive_orgs WHERE status='deleted' AND seeded=0)`); err != nil {
		return err
	}
	return settleGoneOrgs(ctx, tx, `status='deleted' AND seeded=0`)
}

// DeviceWipeDefaultSetting and DeviceWipeLockedSetting are the administrator's wipe policy
// (unset: true, false). Locked to no wipe, nobody's end of access wipes either.
const (
	DeviceWipeDefaultSetting = "drive_device_wipe_default"
	DeviceWipeLockedSetting  = "drive_device_wipe_locked"
)

const wipeForbidden = `EXISTS(SELECT 1 FROM server_settings WHERE key='` + DeviceWipeLockedSetting + `' AND value IN ('1','t','T','true','TRUE','True')) AND EXISTS(SELECT 1 FROM server_settings WHERE key='` + DeviceWipeDefaultSetting + `' AND value IN ('0','f','F','false','FALSE','False'))`

// accessEnded is true when the person user names has no access of their own any more: disabled,
// or their account is gone. A pause is not that.
func accessEnded(user string) string {
	return `NOT EXISTS(SELECT 1 FROM users eu WHERE eu.id=` + user + ` AND eu.status<>'inactive')`
}

// EndUserAccess is RevokeUserCredentials for a person whose own access ended. Their computers and
// phones wipe when they next ask, unless the access is back by then. Links that ended in the last
// 30 days count too: a disabled account's logout can arrive before the news that it is disabled.
// So do those that an earlier end of access told to wipe, or that somebody confirmed, for as long as
// they are told. All are dated anew, so that they are told to wipe for all of deviceEndedKeep, but not
// if this end of access told them so already (first is false): KyIdentity repeats itself. A wipe the
// person had asked for stays asked for, should the access come back.
func (s *Store) EndUserAccess(ctx context.Context, tx *sql.Tx, user string, first bool) error {
	if s == nil {
		return nil
	}
	if err := s.RevokeUserCredentials(ctx, tx, user); err != nil {
		return err
	}
	if err := s.revokeExpired(ctx, tx, `user_id=?`, user); err != nil {
		return err
	}
	said := ``
	if !first {
		said = ` AND wipe NOT IN (1,3,4)`
	}
	month, year := s.nowTime().Add(-deviceRevokedKeep).Unix(), s.nowTime().Add(-deviceEndedKeep).Unix()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=CASE WHEN wipe=1 THEN 1 WHEN wipe IN (2,4,5) THEN 4 ELSE 3 END,revoked_at=?
WHERE user_id=? AND platform<>? AND (revoked_at>? OR wipe IN (1,3,4,5) AND revoked_at>?) AND NOT (`+wipeForbidden+`)`+said,
		s.nowTime().Unix(), user, VaultBrowserPlatform, month, year)
	return err
}

// revokeExpired makes the links matching where that expired or that a restore ended, as long as they are
// kept, revoked ones from now on.
func (s *Store) revokeExpired(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	now := s.nowTime()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE wipe IN (?,?) AND revoked_at>? AND (`+where+`)`,
		append([]any{now.Unix(), wipeNone, linkRestored, linkExpired, now.Add(-deviceEndedKeep).Unix()}, args...)...)
	return err
}

// FenceDevices ends the links of a restored multi-tenant database and keeps what was said about ended
// ones. What depends on the account waits until KyIdentity has sent it (FenceAccounts): guessing it erases
// files wrongly or loses the wipe. One that somebody confirmed holds whatever the account is now, as that
// link never comes back. A link that an earlier restore ended becomes linkExpired and keeps its date, so
// that no row outlives its year however often the database is restored; until its account is read it still
// answers "try again".
func FenceDevices(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_devices WHERE platform=?`, VaultBrowserPlatform); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=CASE WHEN revoked_at=0 THEN CAST(? AS BIGINT) ELSE revoked_at END,
wipe=CASE WHEN revoked_at=0 THEN 6 ELSE 7 END WHERE revoked_at=0 OR wipe=6`, now.Unix())
	return err
}

// The old wipes of user's devices that an end of access must not bring back: all if it wipes
// nothing itself, the forbidden ones if the policy decides, those of computers if only phones wipe.
var (
	AllWipes       = `1=1`
	ForbiddenWipes = wipeForbidden
	ComputerWipes  = `NOT ` + phoneOf("drive_devices")
)

// DropOldWipes, in the transaction that ends user's access and before it changes the account, takes
// back which of what an earlier disabling said about their devices. That was lifted when the account
// became active again. A wipe the person had asked for is kept, as they can confirm it once their
// access is back (wipeQueuedKept). What an account that is still disabled was told stays, but not after a
// restore, when only the backup says that it was disabled all along (AccessConfirmed says so). A mark that
// stays is needed: it is all that tells a device whose link ended more than deviceRevokedKeep ago.
// The row lock keeps another replica from changing the account meanwhile.
func (s *Store) DropOldWipes(ctx context.Context, tx *sql.Tx, user, which string) error {
	if s == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET status=status WHERE id=?`, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=CASE WHEN wipe=3 THEN 0 ELSE 5 END
WHERE user_id=? AND (wipe IN (3,4) OR wipe=2 AND revoked_at>?) AND `+which+` AND NOT (`+accessEnded("drive_devices.user_id")+` AND NOT `+unread("drive_devices.user_id")+`)`, user, s.nowTime().Add(-deviceRevokedKeep).Unix())
	return err
}

// EraseUserAccess is RevokeUserCredentials for an account its owner deleted, or whose organization
// was (multi-tenant only): KyIdentity's notice does not say which, and it is final. The owner
// decided that every app then clears their phones, so the server's wipe policy has no say, nor
// anything said about a link that ended in the last 30 days, or a wipe that is still asked for;
// computers keep their synced files. The year they are told so starts with the first erasure, for a
// wipe confirmed long before too; KyIdentity can repeat it until the purge, which starts it anew.
func (s *Store) EraseUserAccess(ctx context.Context, tx *sql.Tx, user string, first bool) error {
	if s == nil {
		return nil
	}
	if err := s.RevokeUserCredentials(ctx, tx, user); err != nil {
		return err
	}
	if err := s.revokeExpired(ctx, tx, `user_id=?`, user); err != nil {
		return err
	}
	repeated := -1 // no wipe state
	if !first {
		repeated = wipeNow
	}
	month, year := s.nowTime().Add(-deviceRevokedKeep).Unix(), s.nowTime().Add(-deviceEndedKeep).Unix()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=?,revoked_at=? WHERE user_id=? AND `+phoneOf("drive_devices")+` AND wipe<>? AND `+stillTold,
		wipeNow, s.nowTime().Unix(), user, repeated, month, year)
	return err
}

// EndDeletedUser ends the access of a user whose account an administrator deleted, after its row
// is gone, and replaces their devices by what those are told.
func (s *Store) EndDeletedUser(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	if err := s.EndUserAccess(ctx, tx, user, true); err != nil {
		return err
	}
	if err := s.recordEndedDevices(ctx, tx, `d.user_id=?`, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM drive_devices WHERE user_id=?`, user)
	return err
}

// recordEndedDevices records, before their rows are deleted, what the devices d matching where are
// told from now on. Whatever ended the link or the access has dated it, and that date stays: a purge
// can come months later. A browser follows its own sign-in and is told nothing. A device that a purge
// recorded when it began is recorded anew: what holds when its row goes counts.
func (s *Store) recordEndedDevices(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	// A phone may still hold only the token its last renewal replaced (SignInPhone).
	for _, hash := range []string{`d.hash`, `d.old_hash`} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_ended_devices(hash,ended,wipe)
SELECT `+hash+`,CASE WHEN d.revoked_at>0 THEN d.revoked_at ELSE CAST(? AS BIGINT) END,CASE WHEN d.wipe=1 OR (d.wipe IN (3,4) AND `+accessEnded("d.user_id")+`) THEN 1 ELSE 0 END
FROM drive_devices d WHERE `+hash+`<>'' AND d.platform<>? AND (`+where+`) ON CONFLICT(hash) DO UPDATE SET ended=excluded.ended,wipe=excluded.wipe`,
			append([]any{s.nowTime().Unix(), VaultBrowserPlatform}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// recordGoneDevices is recordEndedDevices for those of the devices matching where whose org is deleted
// for good, wherever their rows go before the purge. That can wait for days (orgsRead).
func (s *Store) recordGoneDevices(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	return s.recordEndedDevices(ctx, tx, `EXISTS(SELECT 1 FROM drive_orgs go WHERE go.id=d.org_id AND go.status='deleted' AND go.seeded=0) AND (`+where+`)`, args...)
}

// KeepFinalWipes records, before a restore ends every link, the wipes that nothing since the backup
// can have lifted: a confirmed one, that of an account deleted for good, and that of a deleted
// org's phones. A disabled account's is not among them, as it may be active again.
func (s *Store) KeepFinalWipes(ctx context.Context, tx *sql.Tx) error {
	if err := s.endOlderGoneOrgs(ctx, tx); err != nil {
		return err
	}
	return s.recordEndedDevices(ctx, tx, `d.wipe=?`, wipeNow)
}

// endedDevice answers a token that has no device row: ErrDeviceRevoked for one of a deleted
// account or organization, else ErrDenied. Its key is gone, so its signature is not checked;
// whoever holds the token learns only that the link ended.
func (s *Store) endedDevice(ctx context.Context, hash string, now time.Time) error {
	var wipe bool
	err := s.db.QueryRowContext(ctx, `SELECT wipe=1 FROM drive_ended_devices WHERE hash=? AND ended>?`, hash, now.Add(-deviceEndedKeep).Unix()).Scan(&wipe)
	if errors.Is(err, sql.ErrNoRows) || err == nil && vaultBrowserDevice(ctx) {
		return ErrDenied
	}
	if err != nil {
		return err
	}
	return ErrDeviceRevoked{Wipe: wipe}
}
