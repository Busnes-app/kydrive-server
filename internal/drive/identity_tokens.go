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

// ErrRefreshNotStored is a refresh whose new tokens the store could not keep. KyIdentity had
// already rotated the refresh token, so the pair still in the row is spent: RefreshLoginTokens
// marked the sign-in LoginTokensReauth instead, unless ErrRefreshUnmarked is joined to it.
var ErrRefreshNotStored = errors.New("refreshed identity tokens not stored")

// ErrRefreshUnmarked comes with ErrRefreshNotStored when the LoginTokensReauth mark could not be
// written either: the database is refusing writes to the row. The caller refuses the sign-in on
// its own replica too.
var ErrRefreshUnmarked = errors.New("sign-in not marked for re-authentication")

// Storing a refresh's result: refreshStoreBackoff is the pause before each attempt (its length
// is the number of attempts), and refreshMarkTimeout bounds the mark written after the refresh's
// transaction is gone. Variables for tests.
var (
	refreshStoreBackoff = []time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond}
	refreshMarkTimeout  = 5 * time.Second
)

// RefreshLoginTokens runs refresh holding the sign-in's refresh lock, the only lock a token
// refresh may run under, so one refresh per sign-in runs at a time across every replica (KyIdentity
// rotates refresh tokens and revokes the family when a spent one comes back). refresh gets the
// sealed tokens read after the lock was taken, so a refresh another request finished is seen; a
// different non-empty return value is stored before the lock is released. A sign-in without a
// sessions row is ErrDenied.
//
// The lock waits at most wait, then gives ErrRefreshBusy without calling refresh. ctx bounds
// everything else, refresh's network call included, so the lock is never held past its deadline;
// it must leave time for the store after refresh returns.
//
// A returned value that cannot be stored fails closed. The store is tried again with backoff
// (refreshStoreBackoff), still under the lock. If it still fails, the row is marked
// LoginTokensReauth under the lock, the same way, so no replica reads the spent pair again; the
// error is ErrRefreshNotStored, and the caller must not use what refresh returned. On PostgreSQL,
// if neither commits (the transaction ended, for instance because the connection dropped), the
// mark is tried once more after the transaction, so without the lock, and only over the pair
// read under it; another replica's refresh in that gap presents a spent token and ends the family,
// which leads to the same new sign-in. If no mark could be
// written, ErrRefreshUnmarked is joined: the database refuses the row's writes, so its reads, and
// any other replica's refresh, are failing as well; a replica that reads the spent pair once it
// recovers presents it, KyIdentity revokes the family, and that sign-in is marked for
// re-authentication all the same. Neither path ever refreshes from a pair that was not stored.
//
//   - PostgreSQL: a transaction-scoped advisory lock keyed by the session token hash, under
//     lock_timeout, in a READ COMMITTED transaction that rereads and writes the row (each write
//     attempt under a savepoint). The lock is not the row's, so the sign-in's other session
//     updates do not wait for a refresh.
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
	// Still under the lock: the store, then the mark, on a context that outlives ctx.
	store, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshMarkTimeout)
	defer cancel()
	stored := retryRefreshStore(store, func() error { return s.SetLoginTokens(store, session, next) })
	if stored == nil {
		return nil
	}
	return s.markRefreshLost(store, session, sealed, next, stored)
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
	if next == "" || next == sealed {
		return tx.Commit()
	}
	// Each attempt under a savepoint, so a refused UPDATE leaves the transaction, and the lock,
	// usable for the next one.
	write := func(value string) error {
		return retryRefreshStore(ctx, func() error {
			if _, err := tx.ExecContext(ctx, `SAVEPOINT refresh_store`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET identity_tokens=? WHERE token_hash=?`, value, session); err != nil {
				if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT refresh_store`); rerr != nil {
					return errors.Join(err, rerr)
				}
				return err
			}
			_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT refresh_store`)
			return err
		})
	}
	stored := write(next)
	if stored == nil {
		if stored = tx.Commit(); stored == nil {
			return nil
		}
	} else if mark := write(LoginTokensReauth); mark == nil {
		if mark = tx.Commit(); mark == nil {
			return errors.Join(ErrRefreshNotStored, stored)
		}
	}
	// Neither write committed under the lock: the transaction ended (and the lock with it), or the
	// row refused both. End it, so the mark does not wait on a second pool connection while this
	// one is held, and mark the row without the lock. refresh's pair may be committed after all.
	_ = tx.Rollback()
	store, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshMarkTimeout)
	defer cancel()
	return s.markRefreshLost(store, session, sealed, next, stored)
}

// markRefreshLost marks a sign-in whose refreshed pair (next) was not stored, over the spent pair
// read under the lock (spent) only. A row holding next after all (a commit whose answer was lost)
// is left as it is; a row holding anything else was changed by another refresh, which can only
// have found the family revoked. Either way the caller gets an error and uses nothing.
func (s *Store) markRefreshLost(ctx context.Context, session, spent, next string, cause error) error {
	var changed int64
	mark := retryRefreshStore(ctx, func() error {
		res, err := s.db.ExecContext(ctx, `UPDATE sessions SET identity_tokens=? WHERE token_hash=? AND identity_tokens=?`, LoginTokensReauth, session, spent)
		if err == nil {
			changed, err = res.RowsAffected()
		}
		return err
	})
	if mark != nil {
		return errors.Join(ErrRefreshNotStored, ErrRefreshUnmarked, cause, mark)
	}
	if changed == 0 {
		var now string
		if err := s.db.QueryRowContext(ctx, `SELECT identity_tokens FROM sessions WHERE token_hash=?`, session).Scan(&now); err == nil && now == next {
			return nil // committed after all
		}
	}
	return errors.Join(ErrRefreshNotStored, cause)
}

// retryRefreshStore runs write once per refreshStoreBackoff entry, after its pause, until it
// succeeds or ctx ends, and returns the last error.
func retryRefreshStore(ctx context.Context, write func() error) error {
	var err error
	for _, pause := range refreshStoreBackoff {
		if pause > 0 {
			t := time.NewTimer(pause)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return errors.Join(err, ctx.Err())
			}
		}
		if err = write(); err == nil {
			return nil
		}
	}
	return err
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
