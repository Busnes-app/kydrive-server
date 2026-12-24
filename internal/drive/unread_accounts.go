package drive

import (
	"context"
	"database/sql"
	"time"
)

// unreadAccountsSchema is drive schema 62: the accounts of a restored multi-tenant database that
// KyIdentity has not sent since, so nobody knows whether they are still what the backup says. since is
// the restore, in Unix seconds. It is empty on every database that was never restored.
//
// What depends on such an account waits, never for ever: a device that would wipe only if the access
// has ended is told to try again (DeviceAuth) until PruneDevices drops the row after unreadKept, when
// what the backup says counts; an erasure waits for a possible successor (waitsForHeir) for heirWait
// and then passes them over (handOn). A sign-in doesn't drop the row: the token carries no revision
// to compare with the account's, and KyIdentity's resync sends everybody who can sign in.
const unreadAccountsSchema = `
CREATE TABLE drive_unread_accounts(user_id TEXT PRIMARY KEY NOT NULL REFERENCES users(id) ON DELETE CASCADE,since BIGINT NOT NULL);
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

// waitsForHeir is true while somebody whom user row $U shares something of their My files with is
// unread; its argument is the start of heirWait. Whether they can keep it is not known yet.
func waitsForHeir(u string) string {
	return `EXISTS(SELECT 1 FROM drive_personal_workspaces hw JOIN drive_shares hs ON hs.workspace=hw.workspace AND hs.principal_kind='user'
JOIN drive_unread_accounts hu ON hu.user_id=hs.principal_id WHERE hw.owner=` + u + `.id AND hs.principal_id<>` + u + `.id AND hu.since>?)`
}

// FenceAccounts marks every account of a restored database that KyIdentity decides as unread. An
// erased account and those of a deleted org are what they are for good.
func FenceAccounts(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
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
// the first waits. Those it has turned the app off for are not among them: it sends them when the app is on again.
func (s *Store) UnreadAccounts(ctx context.Context) (n int, since time.Time, err error) {
	var unix int64
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(a.since),0) FROM drive_unread_accounts a JOIN users u ON u.id=a.user_id JOIN drive_orgs o ON o.id=u.org_id
WHERE u.status<>'`+UserPaused+`' AND o.status='active' AND o.enabled=1`).Scan(&n, &unix)
	return n, time.Unix(unix, 0), err
}

// settleGoneOrgs is for the unread accounts of the orgs matching where (over drive_orgs), which are
// gone for good: nobody will be told what became of them. A computer that would wipe if its person's
// access had ended keeps its files; phones wipe anyway (endGoneOrg).
func settleGoneOrgs(ctx context.Context, tx *sql.Tx, where string, args ...any) error {
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=CASE WHEN wipe=3 THEN 0 ELSE 5 END WHERE wipe IN (3,4) AND NOT `+phoneOf("drive_devices")+` AND `+unread("drive_devices.user_id")+`
AND org_id IN (SELECT id FROM drive_orgs WHERE `+where+`)`, args...)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM drive_unread_accounts WHERE user_id IN (SELECT id FROM users WHERE org_id IN (SELECT id FROM drive_orgs WHERE `+where+`))`, args...)
	return err
}

// heirsUnreadSince is the start of heirWait: who is unread since before it is passed over.
func (s *Store) heirsUnreadSince() int64 { return s.nowTime().Add(-heirWait).Unix() }
