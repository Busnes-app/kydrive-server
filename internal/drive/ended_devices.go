package drive

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// endedDevicesSchema is drive schema 59: what a device of a deleted account or organization is
// told when it asks. Its own row names a person and goes with them; this one holds the hash of
// its token, when its link ended (Unix seconds; for a phone of a deleted organization, when its
// purge began) and whether it wipes, and leaves after deviceEndedKeep.
const endedDevicesSchema = `
CREATE TABLE drive_ended_devices(hash TEXT PRIMARY KEY,ended BIGINT NOT NULL,wipe BIGINT NOT NULL);
CREATE INDEX drive_ended_devices_ended ON drive_ended_devices(ended);
`

// erasureWipes decides whether a member who deletes their own account takes the synced copies off
// their computers and phones, and an organization that is deleted off its computers. While false
// they are only unlinked and keep their files. The phones of a deleted organization always wipe
// (orgGone). KyIdentity sends user.erased for a member of either.
const erasureWipes = false

// phoneOf is true for device row $D of a phone.
func phoneOf(d string) string { return d + `.platform IN ('android','ios')` }

// orgGone is true once the org of row $R is deleted for good. That is final (applyOrgs), so it
// holds whatever the age of the mirror; an org that is only missing, stopped or scheduled for
// deletion is not gone. The owner decided that every app then clears its phones, so the
// administrator's wipe policy has no say; computers keep their synced files.
func orgGone(r string) string {
	return `EXISTS(SELECT 1 FROM drive_orgs go WHERE go.id=` + r + `.org_id AND go.status='deleted' AND go.seeded=0)`
}

// erasedUnread is the prefix of the server_settings key set while an org has a member erased since
// KyIdentity's org list was last read: the org may be gone with them. Its value names the erasure,
// as orgUnread's names a hold, and ReleaseOrgs ends it.
const erasedUnread = "erased_unread:"

// orgErasedUnread is true while the org named by $ID may be gone, unread (erasedUnread).
func orgErasedUnread(id string) string {
	return `EXISTS(SELECT 1 FROM server_settings WHERE key='` + erasedUnread + `'||` + id + `)`
}

// ErasureHolds names the erasures whose org's fate is unread. A poll reads them once it has
// applied the erasures, and before it asks for the orgs.
func (s *Store) ErasureHolds(ctx context.Context) ([]string, error) {
	return column(ctx, s.db, `SELECT value FROM server_settings WHERE key LIKE '`+erasedUnread+`%'`)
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
func (s *Store) EndUserAccess(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	if err := s.RevokeUserCredentials(ctx, tx, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=? WHERE user_id=? AND platform<>? AND revoked_at>? AND wipe<>? AND NOT (`+wipeForbidden+`)`,
		wipeEnded, user, VaultBrowserPlatform, s.nowTime().Add(-deviceRevokedKeep).Unix(), wipeNow)
	return err
}

// EraseUserAccess is EndUserAccess for an account its owner deleted, or whose organization was.
// KyIdentity's notice does not say which, and a phone told to keep its files never asks again: so
// the phones are told nothing until the org list has been read (wipeErased).
func (s *Store) EraseUserAccess(ctx context.Context, tx *sql.Tx, user string) error {
	if erasureWipes {
		return s.EndUserAccess(ctx, tx, user)
	}
	if err := s.RevokeUserCredentials(ctx, tx, user); err != nil || !s.Multi() {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=? WHERE user_id=? AND `+phoneOf("drive_devices")+` AND revoked_at>? AND wipe=?`,
		wipeErased, user, s.nowTime().Add(-deviceRevokedKeep).Unix(), wipeNone); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) SELECT '`+erasedUnread+`'||org_id,?,? FROM users WHERE id=? ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`,
		uuid.NewString(), time.Now().UTC(), user)
	return err
}

// EndDeletedUser ends the access of a user whose account an administrator deleted, after its row
// is gone, and replaces their devices by what those are told.
func (s *Store) EndDeletedUser(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	if err := s.EndUserAccess(ctx, tx, user); err != nil {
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
	live := 0
	if erasureWipes {
		live = 1
	}
	now := s.nowTime().Unix()
	gone := `(` + phoneOf("d") + ` AND ` + orgGone("d") + `)`
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_ended_devices(hash,ended,wipe)
SELECT d.hash,CASE WHEN d.revoked_at>0 AND NOT `+gone+` THEN d.revoked_at ELSE CAST(? AS BIGINT) END,
CASE WHEN `+gone+` OR d.wipe=? OR (d.wipe=? AND `+accessEnded("d.user_id")+`) THEN 1 WHEN d.revoked_at=0 THEN CAST(? AS BIGINT) ELSE 0 END
FROM drive_devices d WHERE d.platform<>? AND `+where+` ON CONFLICT(hash) DO NOTHING`,
		append([]any{now, wipeNow, wipeEnded, live, VaultBrowserPlatform}, args...)...)
	return err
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
