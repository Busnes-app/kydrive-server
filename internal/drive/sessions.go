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
// provider's sid ("" for a local sign-in) and when its credentials were verified.
type Login struct {
	TokenHash, SSOSID string
	At                time.Time
}

// WithLogin binds the credentials minted through ctx to l: liveLogin refuses them once that
// sign-in has ended.
func WithLogin(ctx context.Context, l Login) context.Context {
	return context.WithValue(ctx, loginKey{}, l)
}

// liveLogin refuses, inside tx, a request whose browser sign-in has ended since it was
// authenticated: a logout or password reset that finds no grant to revoke must not be followed
// by one. Requests without a browser sign-in (service, device) pass.
func liveLogin(ctx context.Context, tx *sql.Tx) error {
	login, _ := ctx.Value(loginKey{}).(Login)
	if login.TokenHash == "" {
		return nil
	}
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE token_hash=?`, login.TokenHash).Scan(&live); err != nil || live == 0 {
		return cmp.Or(err, ErrDenied)
	}
	return nil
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
	if _, err := tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason='credentials' WHERE owner=? AND revoked_at=0 AND released=0`, time.Now().Unix(), user, user); err != nil {
		return err
	}
	// A link a strike revoked is now revoked for good too: a later counter-notice must not
	// revive it (RestoreStrike matches strike), and the sweep may release its blob.
	if _, err := tx.ExecContext(ctx, `UPDATE drive_public_links SET revoke_reason='credentials',strike='' WHERE owner=? AND revoked_at>0 AND strike<>'' AND released=0`, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE user_id=? AND revoked_at=0`, time.Now().Unix(), user)
	return err
}
