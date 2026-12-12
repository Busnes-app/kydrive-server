package drive

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"
)

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

type loginKey struct{}

// Login is the browser sign-in a request acts through: its session token hash, the identity
// provider's sid ("" for a local sign-in), when its credentials were verified, and its absolute
// ceiling (zero in single mode).
type Login struct {
	TokenHash, SSOSID string
	At                time.Time
	HardExpiresAt     time.Time
}

// WithLogin binds the credentials minted through ctx to l: liveLogin refuses them once that
// sign-in has ended.
func WithLogin(ctx context.Context, l Login) context.Context {
	return context.WithValue(ctx, loginKey{}, l)
}

// SessionFencedSQL matches a sessions row until the fence and its remaining
// sessions are pruned together. A blank org covers single-mode and legacy SIDs.
const SessionFencedSQL = `(
	(sessions.sso_sid<>'' AND EXISTS (
		SELECT 1 FROM sso_logouts f JOIN users u ON u.id=sessions.user_id
		WHERE f.sid=sessions.sso_sid AND (f.org_id='' OR f.org_id=u.org_id)))
	OR EXISTS (
		SELECT 1 FROM sso_subject_logouts f JOIN users u ON ` + ssoSubjectUserMatch + `
		WHERE u.id=sessions.user_id AND sessions.created_at<f.cutoff)
)`

// liveLogin refuses, inside tx, a request whose browser sign-in has ended or expired since it
// was authenticated: a logout or password reset that finds no grant to revoke must not be
// followed by one. Requests without a browser sign-in (service, device) pass.
func (s *Store) liveLogin(ctx context.Context, tx *sql.Tx) error {
	login, _ := ctx.Value(loginKey{}).(Login)
	if login.TokenHash == "" {
		return nil
	}
	now := s.nowTime().UTC()
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE token_hash=? AND expires_at>? AND (hard_expires_at IS NULL OR hard_expires_at>?) AND NOT `+SessionFencedSQL, login.TokenHash, now, now).Scan(&live); err != nil || live == 0 {
		return cmp.Or(err, ErrDenied)
	}
	return nil
}

// RevokeSessionVaultBrowsers revokes vault-browser devices and pending codes minted under a
// browser session, inside the caller's sign-out transaction. Nil store or empty hash is a no-op.
func (s *Store) RevokeSessionVaultBrowsers(ctx context.Context, tx *sql.Tx, sessionHash string) error {
	if s == nil || sessionHash == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE platform=? AND session_hash=?`, VaultBrowserPlatform, sessionHash); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE platform=? AND session_hash=? AND revoked_at=0`, s.nowTime().Unix(), VaultBrowserPlatform, sessionHash)
	return err
}

// RevokeSSOSIDVaultBrowsers revokes vault-browser devices and pending codes bound to an SSO sid
// (scoped to org when non-empty), inside the caller's back-channel logout transaction.
func (s *Store) RevokeSSOSIDVaultBrowsers(ctx context.Context, tx *sql.Tx, sid, org string) error {
	if s == nil || sid == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE platform=? AND sso_sid=? AND (?='' OR org_id=?)`, VaultBrowserPlatform, sid, org, org); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE platform=? AND sso_sid=? AND (?='' OR org_id=?) AND revoked_at=0`, s.nowTime().Unix(), VaultBrowserPlatform, sid, org, org)
	return err
}

// RevokeSSOSubjectVaultBrowsers revokes vault-browser devices and pending codes of provider's
// subject whose SSO login predates cutoff, inside the caller's back-channel logout transaction.
func (s *Store) RevokeSSOSubjectVaultBrowsers(ctx context.Context, tx *sql.Tx, provider, subject string, cutoff time.Time) error {
	if s == nil || subject == "" {
		return nil
	}
	cutoffUnix := cutoff.UTC().Unix()
	cutoffRFC := cutoff.UTC().Format(time.RFC3339Nano)
	const usersMatch = `SELECT u.id FROM users u WHERE u.sso_subject=? AND (u.sso_provider=? OR (?='kysignon' AND u.sso_provider='scim'))`
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE platform=? AND user_id IN (`+usersMatch+`) AND (login_at=0 OR login_at<?)`, VaultBrowserPlatform, subject, provider, provider, cutoffUnix); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE platform=? AND revoked_at=0 AND user_id IN (`+usersMatch+`) AND ((login_at>0 AND login_at<?) OR (login_at=0 AND julianday(created)<julianday(?)))`, s.nowTime().Unix(), VaultBrowserPlatform, subject, provider, provider, cutoffUnix, cutoffRFC)
	return err
}

// ReconcileLogoutFences removes sessions covered by expiring fences and ends
// fenced browser devices and pending codes in the transaction that prunes fences.
func (s *Store) ReconcileLogoutFences(ctx context.Context, tx *sql.Tx, at time.Time) error {
	if s == nil {
		return nil
	}
	// Start from expired fences so unrelated logouts need no full session scan.
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash IN (
		SELECT s.token_hash FROM sso_logouts f JOIN sessions s ON s.sso_sid=f.sid
		JOIN users u ON u.id=s.user_id
		WHERE f.expires_at<=? AND s.sso_sid<>'' AND (f.org_id='' OR f.org_id=u.org_id)
		UNION ALL
		SELECT s.token_hash FROM sso_subject_logouts f JOIN users u ON `+ssoSubjectUserMatch+`
		JOIN sessions s ON s.user_id=u.id
		WHERE f.expires_at<=? AND s.created_at<f.cutoff
	)`, at.UTC(), at.UTC()); err != nil {
		return err
	}
	revokedAt := at.UTC().Unix()
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE platform=? AND (
		session_hash='' OR
		EXISTS(SELECT 1 FROM session_logouts f WHERE f.token_hash=drive_device_codes.session_hash) OR
		(sso_sid<>'' AND EXISTS(SELECT 1 FROM sso_logouts f WHERE f.sid=drive_device_codes.sso_sid AND (f.org_id='' OR f.org_id=drive_device_codes.org_id))) OR
		EXISTS(SELECT 1 FROM sso_subject_logouts f JOIN users u ON `+ssoSubjectUserMatch+` WHERE u.id=drive_device_codes.user_id AND u.org_id=drive_device_codes.org_id AND `+s.codeBeforeSubjectCutoff("drive_device_codes", "f")+`)
	)`, VaultBrowserPlatform); err != nil {
		return err
	}
	fencedSQL, fencedArgs := s.vaultBrowserFencedSQL("drive_devices")
	args := append([]any{revokedAt}, fencedArgs...)
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE revoked_at=0 AND `+fencedSQL, args...)
	return err
}

// RevokeUserCredentials ends, in the caller's transaction, the credentials user issued that
// outlive a password: pending computer links are deleted,
// linked computers revoked (no wipe), and service tokens, guest links and public links revoked. Nil (no
// drive store) is a no-op.
func (s *Store) RevokeUserCredentials(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	for _, q := range []string{
		`DELETE FROM drive_device_codes WHERE user_id=?`,
		`UPDATE drive_service_tokens SET revoked=true WHERE user_id=? AND revoked=false`,
		`UPDATE drive_links SET revoked=1 WHERE created_by=? AND scope='guest' AND revoked=0`,
	} {
		if _, err := tx.ExecContext(ctx, q, user); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason='credentials' WHERE owner=? AND revoked_at=0 AND released=0`, s.nowTime().Unix(), user, user); err != nil {
		return err
	}
	// A link a strike revoked is now revoked for good too: a later counter-notice must not
	// revive it (RestoreStrike matches strike), and the sweep may release its blob.
	if _, err := tx.ExecContext(ctx, `UPDATE drive_public_links SET revoke_reason='credentials',strike='' WHERE owner=? AND revoked_at>0 AND strike<>'' AND released=0`, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE user_id=? AND revoked_at=0`, s.nowTime().Unix(), user)
	return err
}
