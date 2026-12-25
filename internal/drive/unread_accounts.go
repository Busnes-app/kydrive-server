package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// unreadAccountsSchema is drive schema 62: the accounts of a restored multi-tenant database that
// KyIdentity has not sent since, so nobody knows whether they are still what the backup says. since is
// the restore, in Unix seconds. It is empty on every database that was never restored.
//
// drive_orgs.resync_since is since when KyIdentity can send an org's people: the restore, and again each
// time that begins anew, when the replay ends, its list is readable again or the org comes back
// (applyOrgs). It is 0 without a restore, and again unreadKept after one (restored_at, PruneDevices), so
// that nothing that counts from it can wait longer, however often it starts again.
//
// What depends on such an account waits, never for ever: a device that would wipe only if the access
// has ended is told to try again (DeviceAuth) until PruneDevices drops the row after unreadKept, and
// then keeps its files (forgetUnread); an erasure waits for a possible successor (waitsForHeir) and for the
// members of a closed encrypted folder (waitsForFolder) for heirWait from resync_since (resyncing). Then it passes
// the first over (handOn), and the folder goes if the account was its last.
//
// A sign-in doesn't drop the row: the token carries no revision to compare with the account's, and
// KyIdentity's resync sends everybody who can sign in.
const unreadAccountsSchema = `
CREATE TABLE drive_unread_accounts(user_id TEXT PRIMARY KEY NOT NULL REFERENCES users(id) ON DELETE CASCADE,since BIGINT NOT NULL);
ALTER TABLE drive_orgs ADD COLUMN restored_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_orgs ADD COLUMN resync_since BIGINT NOT NULL DEFAULT 0;
`

const (
	unreadKept = deviceRevokedKeep
	heirWait   = 24 * time.Hour
	// UnreadAlertAfter is when accounts still unread mean that the resync was forgotten.
	UnreadAlertAfter = 6 * time.Hour
)

func unread(user string) string {
	return `EXISTS(SELECT 1 FROM drive_unread_accounts un WHERE un.user_id=` + user + `)`
}

// resyncing is true while KyIdentity may still send the people of org row $O after a restore: for heirWait
// from resync_since, and for as long as the org is stopped, when it sends nobody. Its argument is
// heirsUnreadSince.
func resyncing(o string) string {
	return `(` + o + `.resync_since>? OR ` + o + `.resync_since>0 AND NOT(` + o + `.status='active' AND ` + o + `.enabled=1))`
}

// waitsForHeir is true while somebody whom user row $U shares something of their My files with is
// unread; its argument is heirsUnreadSince. Whether they can keep it is not known yet.
func waitsForHeir(u string) string {
	return `EXISTS(SELECT 1 FROM drive_personal_workspaces hw JOIN drive_shares hs ON hs.workspace=hw.workspace AND hs.principal_kind='user'
JOIN drive_unread_accounts hu ON hu.user_id=hs.principal_id JOIN drive_orgs ho ON ho.id=` + u + `.org_id
WHERE hw.owner=` + u + `.id AND hs.principal_id<>` + u + `.id AND ` + resyncing("ho") + `)`
}

// waitsForFolder is true, for as long, while an encrypted folder that the restore closed names user among
// its members and is not in their own My files (mine): somebody added since the backup may still give
// its records back, and leaveVaults would find nobody left.
func (s *Store) waitsForFolder(ctx context.Context, tx *sql.Tx, org, user, mine string) (bool, error) {
	heads, err := column(ctx, tx, `SELECT r.body FROM drive_vaults v JOIN drive_orgs o ON o.id=v.org_id
JOIN drive_vault_records r ON r.org_id=v.org_id AND r.vault_id=v.id AND r.sequence=v.sequence
WHERE v.org_id=? AND v.restored<>0 AND `+resyncing("o")+` AND NOT EXISTS(SELECT 1 FROM drive_workspace_vaults b WHERE b.org_id=v.org_id AND b.vault_id=v.id AND b.workspace=?)`,
		org, s.heirsUnreadSince(), mine)
	if err != nil {
		return false, err
	}
	for _, body := range heads {
		var rec vault.Record
		if err := json.Unmarshal([]byte(body), &rec); err != nil {
			return false, err
		}
		if slices.ContainsFunc(rec.State.Members, func(m vault.Member) bool { return m.User == user }) {
			return true, nil
		}
	}
	return false, nil
}

// startResync starts resync_since anew for the restored orgs when the last poll before this one is too
// old for an erasure: KyIdentity could not be heard, or no server ran. A replay begins without any.
func (s *Store) startResync(ctx context.Context, tx *sql.Tx) error {
	var heard bool
	if err := tx.QueryRowContext(ctx, `SELECT `+orgsRead(OrgsPurgeAge)).Scan(&heard); err != nil || heard {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET resync_since=? WHERE resync_since>0`, s.nowTime().Unix())
	return err
}

// FenceAccounts marks every account of a restored database that KyIdentity decides as unread. An
// erased account and those of a deleted org are what they are for good.
func FenceAccounts(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
	if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET restored_at=?1,resync_since=?1`, now.Unix()); err != nil {
		return 0, err
	}
	return rowsAffected(tx.ExecContext(ctx, `INSERT INTO drive_unread_accounts(user_id,since) SELECT u.id,CAST(? AS BIGINT) FROM users u JOIN drive_orgs o ON o.id=u.org_id
WHERE u.sso_provider='kysignon' AND o.status<>'deleted' AND NOT EXISTS(SELECT 1 FROM drive_erasures e WHERE e.subject=u.sso_subject) ON CONFLICT(user_id) DO UPDATE SET since=excluded.since`, now.Unix()))
}

// AccessRead records, in the transaction that applies it, that KyIdentity has sent user.
func (s *Store) AccessRead(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM drive_unread_accounts WHERE user_id=?`, user)
	return err
}

// AccessConfirmed is AccessRead for an event with the revision that the account has already:
// nothing about it changed since the backup, so what the backup says holds again.
func (s *Store) AccessConfirmed(ctx context.Context, user string, revision int64) error {
	if s == nil || !s.Multi() {
		return nil
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM drive_unread_accounts WHERE user_id=? AND EXISTS(SELECT 1 FROM users u WHERE u.id=drive_unread_accounts.user_id AND u.directory_rev=?)`, user, revision)
		return err
	})
}

// Unread reports whether user still waits for KyIdentity's word.
func (s *Store) Unread(ctx context.Context, tx *sql.Tx, user string) (is bool, err error) {
	if s == nil {
		return false, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT `+unread("?"), user).Scan(&is)
	return is, err
}

// UnreadAccounts counts the accounts KyIdentity should have sent since the restore, and says since when
// the first waits. Those it has turned the app off for are not among them, as it sends them when the app is on
// again, but one is whom the backup has as disabled: the pause says nothing about that.
func (s *Store) UnreadAccounts(ctx context.Context) (n int, since time.Time, err error) {
	var unix int64
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(a.since),0) FROM drive_unread_accounts a JOIN users u ON u.id=a.user_id JOIN drive_orgs o ON o.id=u.org_id
WHERE u.status<>'`+UserPaused+`' AND o.status='active' AND o.enabled=1`).Scan(&n, &unix)
	return n, time.Unix(unix, 0), err
}

// keepEndedFiles gives a device that would wipe only if its person's access has ended the state of its
// argument instead; a wipe they had asked for can still be confirmed.
const keepEndedFiles = `UPDATE drive_devices SET wipe=CASE WHEN wipe=3 THEN CAST(? AS BIGINT) ELSE 5 END WHERE wipe IN (3,4)`

// forgetUnread ends the wait for the accounts unread since before then. That the backup has one as disabled
// is nobody's word that it is now, and a wipe can't be undone, so its devices keep their files unless that
// word still comes while their rows are kept (linkExpired).
func forgetUnread(ctx context.Context, tx *sql.Tx, then time.Time) error {
	_, err := tx.ExecContext(ctx, keepEndedFiles+` AND user_id IN (SELECT user_id FROM drive_unread_accounts WHERE since<?)`, linkExpired, then.Unix())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM drive_unread_accounts WHERE since<?`, then.Unix())
	return err
}

// settleGoneOrgs is for the unread accounts of the orgs matching where (over drive_orgs), which are
// gone for good: nobody will be told what became of them. A computer that would wipe if its person's
// access had ended keeps its files; phones wipe anyway (endGoneOrg).
func settleGoneOrgs(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	_, err := tx.ExecContext(ctx, keepEndedFiles+` AND NOT `+phoneOf("drive_devices")+` AND `+unread("drive_devices.user_id")+`
AND org_id IN (SELECT id FROM drive_orgs WHERE `+where+`)`, append([]any{wipeNone}, args...)...)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM drive_unread_accounts WHERE user_id IN (SELECT id FROM users WHERE org_id IN (SELECT id FROM drive_orgs WHERE `+where+`))`, args...)
	return err
}

// heirsUnreadSince is the start of heirWait: an org whose resync_since is before it is waited for no more.
func (s *Store) heirsUnreadSince() int64 { return s.nowTime().Add(-heirWait).Unix() }
