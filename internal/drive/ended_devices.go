package drive

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// endedDevicesSchema is drive schema 59: what a device of a deleted account or organization is
// told when it asks. Its own row names a person and goes with them; this one holds the hash of
// its token, whether it wipes, and a date (Unix seconds): when this was recorded if it wipes, so
// that it is told for all of deviceEndedKeep from then, else when its link ended.
const endedDevicesSchema = `
CREATE TABLE drive_ended_devices(hash TEXT PRIMARY KEY,ended BIGINT NOT NULL,wipe BIGINT NOT NULL);
CREATE INDEX drive_ended_devices_ended ON drive_ended_devices(ended);
`

// phoneOf is true for device row $D of a phone.
func phoneOf(d string) string { return d + `.platform IN ('android','ios')` }

// orgGone is true once the org of row $R is deleted for good. That is final (applyOrgs), so it
// holds whatever the age of the mirror; an org that is only missing, stopped or scheduled for
// deletion is not gone. The owner decided that every app then clears its phones, so the
// administrator's wipe policy has no say; computers keep their synced files.
func orgGone(r string) string {
	return `EXISTS(SELECT 1 FROM drive_orgs go WHERE go.id=` + r + `.org_id AND go.status='deleted' AND go.seeded=0)`
}

// DeviceWipeDefaultSetting and DeviceWipeLockedSetting are the administrator's wipe policy
// (unset: true, false). Locked to no wipe, nobody's end of access wipes either.
const (
	DeviceWipeDefaultSetting = "drive_device_wipe_default"
	DeviceWipeLockedSetting  = "drive_device_wipe_locked"
)

const wipeForbidden = `EXISTS(SELECT 1 FROM server_settings WHERE key='` + DeviceWipeLockedSetting + `' AND value='true') AND EXISTS(SELECT 1 FROM server_settings WHERE key='` + DeviceWipeDefaultSetting + `' AND value='false')`

// accessEnded is true when the person user names has no access of their own any more: disabled,
// or their account is gone. A pause is not that.
func accessEnded(user string) string {
	return `NOT EXISTS(SELECT 1 FROM users eu WHERE eu.id=` + user + ` AND eu.status<>'inactive')`
}

// EndUserAccess is RevokeUserCredentials for a person whose own access ended. Their computers and
// phones wipe when they next ask, unless the access is back by then. Links that ended in the last
// 30 days count too: a disabled account's logout can arrive before the news that it is disabled.
// They are dated anew, so that they are told to wipe for all of deviceEndedKeep. So is a wipe somebody
// confirmed long before, unless the access had ended already (first is false): KyIdentity repeats
// itself. A wipe the person had asked for stays asked for, should the access come back.
func (s *Store) EndUserAccess(ctx context.Context, tx *sql.Tx, user string, first bool) error {
	if s == nil {
		return nil
	}
	if err := s.RevokeUserCredentials(ctx, tx, user); err != nil {
		return err
	}
	if err := s.AccessRead(ctx, tx, user); err != nil {
		return err
	}
	month, year := s.nowTime().Add(-deviceRevokedKeep).Unix(), s.nowTime().Add(-deviceEndedKeep).Unix()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=CASE WHEN wipe=1 THEN 1 WHEN wipe IN (2,4,5) THEN 4 ELSE 3 END,revoked_at=?
WHERE user_id=? AND platform<>? AND wipe<>? AND (revoked_at>? OR wipe IN (1,5) AND revoked_at>?) AND NOT (`+wipeForbidden+`)`,
		s.nowTime().Unix(), user, VaultBrowserPlatform, saidBefore(first), month, year)
	return err
}

// saidBefore is the wipe state an end of access leaves as it is: a confirmed one if it is not the
// first, so that its year does not start anew.
func saidBefore(first bool) int {
	if first {
		return -1 // no wipe state
	}
	return wipeNow
}

// FenceDevices ends the links of a restored multi-tenant database and keeps what was said about ended
// ones. What depends on the account waits (wipeUnread): guessing it erases files wrongly or loses the
// wipe. One that somebody confirmed holds whatever the account is now, as that link never comes back.
func FenceDevices(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_devices WHERE platform=?`, VaultBrowserPlatform); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=CASE WHEN revoked_at=0 THEN CAST(? AS BIGINT) ELSE revoked_at END,
wipe=CASE WHEN revoked_at=0 THEN 6 WHEN wipe IN (3,4) THEN wipe+10 ELSE wipe END`, now.Unix())
	return err
}

// AccessRead ends the wait after a restore for user's devices: KyIdentity has sent the account.
func (s *Store) AccessRead(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=wipe-10 WHERE user_id=? AND wipe>=10`, user)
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
// access is back (wipeQueuedKept). What an account that is still disabled was told stays. A mark that
// stays is needed: it is all that tells a device whose link ended more than deviceRevokedKeep ago.
// The row lock keeps another replica from changing the account meanwhile.
func (s *Store) DropOldWipes(ctx context.Context, tx *sql.Tx, user, which string) error {
	if s == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET status=status WHERE id=?`, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=CASE WHEN wipe IN (3,13) THEN 0 ELSE 5 END
WHERE user_id=? AND (wipe IN (3,4,13,14) OR wipe=2 AND revoked_at>?) AND `+which+` AND NOT (`+accessEnded("drive_devices.user_id")+`)`, user, s.nowTime().Add(-deviceRevokedKeep).Unix())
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
	month, year := s.nowTime().Add(-deviceRevokedKeep).Unix(), s.nowTime().Add(-deviceEndedKeep).Unix()
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=?,revoked_at=? WHERE user_id=? AND `+phoneOf("drive_devices")+` AND wipe<>? AND `+stillTold,
		wipeNow, s.nowTime().Unix(), user, saidBefore(first), month, year)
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
// told from now on. A browser follows its own sign-in and is told nothing. A device already
// recorded keeps its record.
func (s *Store) recordEndedDevices(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	wipes := `((` + phoneOf("d") + ` AND ` + orgGone("d") + `) OR d.wipe=1 OR (d.wipe IN (3,4,13,14) AND ` + accessEnded("d.user_id") + `))`
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_ended_devices(hash,ended,wipe)
SELECT d.hash,CASE WHEN d.revoked_at>0 AND NOT `+wipes+` THEN d.revoked_at ELSE CAST(? AS BIGINT) END,CASE WHEN `+wipes+` THEN 1 ELSE 0 END
FROM drive_devices d WHERE d.platform<>? AND (`+where+`) ON CONFLICT(hash) DO NOTHING`,
		append([]any{s.nowTime().Unix(), VaultBrowserPlatform}, args...)...)
	return err
}

// recordGoneDevices is recordEndedDevices for those of the devices matching where whose org is deleted
// for good, wherever their rows go before the purge. That can wait for days (orgsRead).
func (s *Store) recordGoneDevices(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	return s.recordEndedDevices(ctx, tx, orgGone("d")+` AND (`+where+`)`, args...)
}

// KeepFinalWipes records, before a restore ends every link, the wipes that nothing since the backup
// can have lifted: a confirmed one, that of an account deleted for good, and those of a deleted
// org's phones. A disabled account's is not among them, as it may be active again.
func (s *Store) KeepFinalWipes(ctx context.Context, tx *sql.Tx) error {
	return s.recordEndedDevices(ctx, tx, `d.wipe=? OR (`+phoneOf("d")+` AND `+orgGone("d")+`)`, wipeNow)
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
