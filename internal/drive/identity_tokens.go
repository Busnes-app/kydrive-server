package drive

import (
	"context"
	"database/sql"
	"errors"
)

// BrowserLoginTokens returns the sign-in a vault browser device was linked from, by session
// token hash, and that sign-in's sealed KyIdentity tokens ("" when it kept none). It refuses
// (ErrDenied) a device of another user, one bound to no sign-in (only a vault browser is), or one
// whose sign-in has expired: the seen-heads relay acts only for a live browser sign-in. A sign-in
// that ended or was fenced already refuses its vault browsers (vaultBrowserFencedSQL).
func (s *Store) BrowserLoginTokens(ctx context.Context, user, device string) (session, sealed string, err error) {
	now := s.nowTime().UTC()
	err = s.db.QueryRowContext(ctx, `SELECT sessions.token_hash, sessions.identity_tokens FROM drive_devices d
JOIN sessions ON sessions.token_hash=d.session_hash AND sessions.user_id=d.user_id
WHERE d.id=? AND d.user_id=? AND d.revoked_at=0
AND sessions.expires_at>? AND (sessions.hard_expires_at IS NULL OR sessions.hard_expires_at>?)`, device, user, now, now).Scan(&session, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrDenied
	}
	return session, sealed, err
}

// SetLoginTokens keeps sealed as the KyIdentity tokens of the sign-in whose session token hash
// is session.
func (s *Store) SetLoginTokens(ctx context.Context, session, sealed string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET identity_tokens=? WHERE token_hash=?`, sealed, session)
	return err
}
