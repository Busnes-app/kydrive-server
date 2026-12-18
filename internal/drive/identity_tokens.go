package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// LoginTokensReauth is the identity_tokens value of a sign-in whose KyIdentity refresh family
// ended (KyIdentity answered invalid_grant): it holds no token, and nothing refreshes it again.
// Only a new sign-in, with a new sessions row, gets tokens again.
const LoginTokensReauth = "reauth"

// ErrRefreshBusy is a sign-in's refresh lock still held by another request, on this or another
// replica, when the caller's wait ran out. The caller refreshes nothing.
var ErrRefreshBusy = errors.New("identity token refresh busy")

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

// RefreshLoginTokens runs refresh holding the sign-in's refresh lock, the only lock a token
// refresh may run under, so one refresh per sign-in runs at a time across every replica (KyIdentity
// rotates refresh tokens and revokes the family when a spent one comes back). refresh gets the
// sealed tokens read after the lock was taken, so a refresh another request finished is seen; a
// different non-empty return value is stored before the lock is released. A sign-in without a
// sessions row is ErrDenied.
//
// The lock waits at most wait, then gives ErrRefreshBusy without calling refresh. ctx bounds
// everything else, refresh's network call included, so the lock is never held past its deadline.
//
//   - PostgreSQL: a transaction-scoped advisory lock keyed by the session token hash, under
//     lock_timeout, in a READ COMMITTED transaction that rereads and writes the row. The lock is
//     not the row's, so the sign-in's other session updates do not wait for a refresh.
//   - SQLite: a process-wide lock keyed by the session token hash. A SQLite install is one
//     KyDrive process (replicas share PostgreSQL), and its one connection is never held across
//     refresh's network call.
func (s *Store) RefreshLoginTokens(ctx context.Context, session string, wait time.Duration, refresh func(ctx context.Context, sealed string) (string, error)) error {
	if s.pg {
		return s.refreshLoginTokensPG(ctx, session, wait, refresh)
	}
	unlock, err := sqliteRefreshLocks.lock(ctx, session, wait)
	if err != nil {
		return err
	}
	defer unlock()
	var sealed string
	if err := s.db.QueryRowContext(ctx, `SELECT identity_tokens FROM sessions WHERE token_hash=?`, session).Scan(&sealed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		return err
	}
	next, err := refresh(ctx, sealed)
	if err != nil || next == "" || next == sealed {
		return err
	}
	return s.SetLoginTokens(ctx, session, next)
}

func (s *Store) refreshLoginTokensPG(ctx context.Context, session string, wait time.Duration, refresh func(context.Context, string) (string, error)) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// SET takes no parameters; the value is an integer of milliseconds, at least 1 (0 is no limit).
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, max(wait.Milliseconds(), 1))); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kydrive identity refresh '||?,0))`, session); err != nil {
		if strings.Contains(err.Error(), "(SQLSTATE 55P03)") { // lock_not_available
			return ErrRefreshBusy
		}
		return err
	}
	var sealed string
	if err := tx.QueryRowContext(ctx, `SELECT identity_tokens FROM sessions WHERE token_hash=?`, session).Scan(&sealed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		return err
	}
	next, err := refresh(ctx, sealed)
	if err != nil {
		return err
	}
	if next != "" && next != sealed {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET identity_tokens=? WHERE token_hash=?`, next, session); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// sqliteRefreshLocks is SQLite's per-sign-in refresh lock (RefreshLoginTokens).
var sqliteRefreshLocks keyedLock

// keyedLock is a set of mutexes by key whose waits are bounded.
type keyedLock struct {
	mu   sync.Mutex
	held map[string]chan struct{} // closed when its holder unlocks
}

func (k *keyedLock) lock(ctx context.Context, key string, wait time.Duration) (func(), error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		k.mu.Lock()
		released, busy := k.held[key]
		if !busy {
			if k.held == nil {
				k.held = map[string]chan struct{}{}
			}
			mine := make(chan struct{})
			k.held[key] = mine
			k.mu.Unlock()
			return func() {
				k.mu.Lock()
				delete(k.held, key)
				k.mu.Unlock()
				close(mine)
			}, nil
		}
		k.mu.Unlock()
		select {
		case <-released:
		case <-timer.C:
			return nil, ErrRefreshBusy
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
