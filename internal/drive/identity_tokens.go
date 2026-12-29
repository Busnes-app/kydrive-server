package drive

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// LoginTokensReauth is the identity_tokens value of a sign-in whose KyIdentity refresh family
// ended (KyIdentity answered invalid_grant), or whose refresh may have spent the refresh token
// without its result being known: it holds no token, and nothing refreshes it again. Only a new
// sign-in, with a new sessions row or a new token of its phone link, gets tokens again.
const LoginTokensReauth = "reauth"

// sessions.identity_refresh_state: a sign-in's write-ahead refresh claim (RefreshLoginTokens).
const (
	refreshIdle     = "idle"
	refreshInFlight = "in_flight"
)

// ErrRefreshBusy is a sign-in's refresh lock still held by another request, on this or another
// replica, when the caller's wait ran out. The caller refreshes nothing.
var ErrRefreshBusy = errors.New("identity token refresh busy")

// ErrRefreshUnclaimed is a refresh whose claim the store refused to write. The refresh was not
// called, so the refresh token was not presented and the sign-in is unharmed: try again later.
var ErrRefreshUnclaimed = errors.New("identity token refresh not claimed")

// ErrRefreshUnspent, returned (wrapped) by a refresh, says its refresh token is provably unspent:
// the token request was never sent, or KyIdentity refused KyDrive's own client or its rate of
// requests, which it does before looking at the token. RefreshLoginTokens releases the claim and
// keeps the pair.
var ErrRefreshUnspent = errors.New("refresh token not spent")

// ErrRefreshRetry, returned (wrapped) by a refresh, says KyIdentity answered that it could not
// complete the refresh for now and that the same token is to be presented again. The token may be
// spent all the same: the next refresh then gets invalid_grant, which ends this sign-in and no
// other. RefreshLoginTokens releases the claim and keeps the pair, as for ErrRefreshUnspent. Any
// other error leaves KyIdentity's side unknown.
var ErrRefreshRetry = errors.New("refresh to be tried again")

// ErrSignInEnded is a sign-in that must sign in again: its refresh token is, or may be, spent.
// The errors below wrap it.
var ErrSignInEnded = errors.New("sign-in must sign in again")

var (
	// ErrRefreshClaimed: the row carries a claim no refresh completed (a refresh crashed, lost its
	// connection, or could not store its result). Its refresh token may be spent, so it is never
	// presented again.
	ErrRefreshClaimed = fmt.Errorf("%w: an earlier refresh never completed", ErrSignInEnded)
	// ErrRefreshNotStored: a refresh's result could not be stored, so the row keeps its claim.
	ErrRefreshNotStored = fmt.Errorf("%w: refreshed identity tokens not stored", ErrSignInEnded)
	// ErrRefreshUnknown: the refresh failed in a way that leaves KyIdentity's side unknown (a
	// timeout, a server error, an unreadable answer). The row was marked LoginTokensReauth.
	ErrRefreshUnknown = fmt.Errorf("%w: refresh outcome unknown", ErrSignInEnded)
)

// phoneSignInTokensSchema is drive schema 68: a phone's sign-in (native_sign_in.go) keeps its KyIdentity
// tokens in the row of its link, in columns that mean what those of sessions do.
//
// The trigger drops them when the link is revoked, or its sign-in ends or is replaced, whatever
// statement or release does it. It raises the attempt, so that a refresh under way then stores nothing.
func phoneSignInTokensSchema(d dialect) string {
	return phoneSignInTokensColumns +
		d.afterTrigger("drive_phone_tokens_ended", "UPDATE OF hash,revoked_at,sign_in_until", "drive_devices",
			"NEW.identity_tokens<>'' AND (NEW.revoked_at<>0 OR NEW.sign_in_until=0 OR NEW.hash<>OLD.hash)",
			`UPDATE drive_devices SET `+dropPhoneTokens+` WHERE id=NEW.id;`)
}

const phoneSignInTokensColumns = `
ALTER TABLE drive_devices ADD COLUMN identity_tokens TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_devices ADD COLUMN identity_refresh_state TEXT NOT NULL DEFAULT 'idle';
ALTER TABLE drive_devices ADD COLUMN identity_refresh_attempt BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN identity_refresh_at BIGINT NOT NULL DEFAULT 0;
`

const dropPhoneTokens = `identity_tokens='',identity_refresh_state='idle',identity_refresh_attempt=identity_refresh_attempt+1`

// PhoneSignInKey names the sign-in behind a read-only link's token, as a session token hash names a
// browser's: LoginTokens returns it, and SetLoginTokens and RefreshLoginTokens take it.
func PhoneSignInKey(token string) string { return deviceHash(token) }

// loginRow is the table that holds the sign-in, and its key column. Only the hash of a read-only link
// has the mark (deviceHash); a session token hash is bare hex.
func loginRow(login string) (table, key string) {
	if strings.HasPrefix(login, readOnlyMark) {
		return "drive_devices", "hash"
	}
	return "sessions", "token_hash"
}

// LoginTokens returns the sign-in behind a device: for a vault browser the one it was linked from,
// by session token hash, for a phone its own, by PhoneSignInKey. With it come that sign-in's sealed
// KyIdentity tokens ("" when it kept none), and whether the row carries a refresh claim (a refresh in
// flight, or one that never completed). It refuses (ErrDenied) a device of another user, one bound
// to no sign-in, or one whose sign-in has expired: the seen-heads relay acts only for a live
// sign-in. A sign-in that ended or was fenced already refuses its vault browsers
// (vaultBrowserFencedSQL).
func (s *Store) LoginTokens(ctx context.Context, user, device string) (session, sealed string, claimed bool, err error) {
	now := s.nowTime().UTC()
	var state string
	err = s.db.QueryRowContext(ctx, `SELECT sessions.token_hash, sessions.identity_tokens, sessions.identity_refresh_state FROM drive_devices d
JOIN sessions ON sessions.token_hash=d.session_hash AND sessions.user_id=d.user_id
WHERE d.id=? AND d.user_id=? AND d.revoked_at=0
AND sessions.expires_at>? AND (sessions.hard_expires_at IS NULL OR sessions.hard_expires_at>?)
UNION ALL SELECT p.hash, p.identity_tokens, p.identity_refresh_state FROM drive_devices p
WHERE p.id=? AND p.user_id=? AND p.read_only=1 AND p.revoked_at=0 AND p.sign_in_until>? AND NOT `+s.ssoFencedSQL("p"),
		device, user, now, now, device, user, now.Unix()).Scan(&session, &sealed, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, ErrDenied
	}
	return session, sealed, state != refreshIdle, err
}

// SetLoginTokens keeps sealed as the KyIdentity tokens of a new sign-in, whose session token hash
// or PhoneSignInKey is login. A phone's that ended meanwhile keeps none. A refresh stores its result
// through RefreshLoginTokens only.
func (s *Store) SetLoginTokens(ctx context.Context, login, sealed string) error {
	table, key := loginRow(login)
	live, args := ``, []any{sealed, login}
	if table == "drive_devices" {
		live, args = ` AND revoked_at=0 AND sign_in_until>?`, append(args, s.nowTime().Unix())
	}
	_, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET identity_tokens=? WHERE `+key+`=?`+live, args...)
	return err
}

// Storing a refresh's result: refreshStoreBackoff is the pause before each attempt (its length
// is the number of attempts), and refreshStoreTimeout bounds those attempts and the release of
// the lock. Variables for tests.
var (
	refreshStoreBackoff = []time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond}
	refreshStoreTimeout = 5 * time.Second
)

// RefreshLoginTokens is the only path a token refresh may take. KyIdentity rotates refresh
// tokens and revokes the family when a spent one comes back, so a refresh token is presented at
// most once, from one replica, and only from a row whose last refresh is known to have completed.
//
// Under the sign-in's refresh lock it reads the row. A row that carries a refresh claim is
// ErrRefreshClaimed: the refresh that wrote it is gone (its holder would still hold the lock) and
// never completed, so the refresh token in the row may be spent, and it is never presented again,
// however old the claim. Otherwise check gets the sealed tokens; false (or an error) ends here
// with nothing written, as when another request or replica already refreshed. If check says to
// refresh:
//
//  1. Claim: one committed write marks the row in flight (identity_refresh_state, a new
//     identity_refresh_attempt, identity_refresh_at), compare-and-set over what was read. If it
//     fails, refresh is never called and the error is ErrRefreshUnclaimed: a database that
//     refuses writes never leads to a refresh.
//  2. refresh is called with the sealed tokens read under the lock.
//  3. Complete: one write stores refresh's result (a sealed pair, or LoginTokensReauth) and clears
//     the claim, compare-and-set on the attempt, retried with backoff (refreshStoreBackoff) still
//     under the lock. A refresh error wrapping ErrRefreshUnspent or ErrRefreshRetry clears the
//     claim and keeps the pair. Any other refresh error leaves KyIdentity's side unknown: the row
//     is marked LoginTokensReauth and the error wraps ErrRefreshUnknown.
//
// A completion that cannot be written is ErrRefreshNotStored, and the caller uses nothing refresh
// returned; a crash between the claim and the completion writes nothing. Either way the claim
// stays, and every replica refuses that sign-in from then on (ErrRefreshClaimed). Errors that wrap
// ErrSignInEnded mean the sign-in must sign in again. A new sign-in has a new row, unclaimed.
//
// The lock waits at most wait, then gives ErrRefreshBusy without calling check. ctx bounds the
// rest up to the completion, refresh's network call included, which runs on its own
// refreshStoreTimeout, so the lock is held at most wait plus ctx's remainder plus that. session is a
// session token hash, or a phone's PhoneSignInKey, whose row is its link's.
//
//   - PostgreSQL: a session-level advisory lock keyed by the session token hash, on one pool
//     connection held for the refresh, taken under SET LOCAL lock_timeout. The claim and the
//     completion each commit on that connection, outside any transaction. The lock is not the
//     row's, so the sign-in's other session updates do not wait for a refresh; if the connection
//     drops, the lock goes with it and the claim stays.
//   - SQLite: a process-wide lock keyed by the session token hash. A SQLite install is one
//     KyDrive process (replicas share PostgreSQL), and its one connection is never held across
//     refresh's network call.
func (s *Store) RefreshLoginTokens(ctx context.Context, session string, wait time.Duration, check func(sealed string) (bool, error), refresh func(ctx context.Context, sealed string) (string, error)) error {
	var db refreshDB = s.db
	var unlock func()
	var err error
	if s.pg {
		var conn *sql.Conn
		conn, unlock, err = s.lockRefreshPG(ctx, session, wait)
		db = conn
	} else {
		unlock, err = sqliteRefreshLocks.lock(ctx, session, wait)
	}
	if err != nil {
		return err
	}
	defer unlock()

	table, key := loginRow(session)
	var sealed, state string
	var attempt int64
	err = db.QueryRowContext(ctx, `SELECT identity_tokens, identity_refresh_state, identity_refresh_attempt FROM `+table+` WHERE `+key+`=?`, session).Scan(&sealed, &state, &attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDenied
	}
	if err != nil {
		return err
	}
	if state != refreshIdle {
		return ErrRefreshClaimed
	}
	if need, err := check(sealed); err != nil || !need {
		return err
	}

	// 1. The claim, committed before refresh can present the token.
	claim := attempt + 1
	res, err := db.ExecContext(ctx, `UPDATE `+table+` SET identity_refresh_state=?, identity_refresh_attempt=?, identity_refresh_at=?
WHERE `+key+`=? AND identity_refresh_state=? AND identity_refresh_attempt=? AND identity_tokens=?`,
		refreshInFlight, claim, s.nowTime().UnixMilli(), session, refreshIdle, attempt, sealed)
	var claimed int64
	if err == nil {
		claimed, err = res.RowsAffected()
	}
	if err != nil || claimed != 1 {
		return errors.Join(ErrRefreshUnclaimed, err)
	}

	// 2. The refresh.
	next, err := refresh(ctx, sealed)

	// 3. The completion, on its own budget: ctx may have run out at KyIdentity.
	done, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshStoreTimeout)
	defer cancel()
	var cause error
	switch {
	case errors.Is(err, ErrRefreshUnspent), errors.Is(err, ErrRefreshRetry):
		next = sealed // to be presented again: release the claim, keep the pair
		cause = err
	case err != nil || next == "":
		next = LoginTokensReauth // the token may be spent
		cause = errors.Join(ErrRefreshUnknown, err)
	}
	if err := completeRefresh(done, db, session, claim, next); err != nil {
		return errors.Join(ErrRefreshNotStored, cause, err)
	}
	return cause
}

// refreshDB is what a refresh runs its statements on: PostgreSQL's locked connection, or the
// SQLite pool.
type refreshDB interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// errRefreshRowChanged: the completion found the row neither claimed by this attempt nor already
// completed by it (the sign-in ended, for instance). Trying again cannot help.
var errRefreshRowChanged = errors.New("sign-in row changed during its refresh")

// completeRefresh stores value as the sign-in's tokens and clears claim, in one write, retried
// with backoff. A write that changes nothing is checked: a row already holding value with the
// claim cleared is an earlier attempt's commit whose answer was lost.
func completeRefresh(ctx context.Context, db refreshDB, session string, claim int64, value string) error {
	table, key := loginRow(session)
	return retryRefreshStore(ctx, func() error {
		res, err := db.ExecContext(ctx, `UPDATE `+table+` SET identity_tokens=?, identity_refresh_state=?
WHERE `+key+`=? AND identity_refresh_state=? AND identity_refresh_attempt=?`, value, refreshIdle, session, refreshInFlight, claim)
		var n int64
		if err == nil {
			n, err = res.RowsAffected()
		}
		if err != nil || n == 1 {
			return err
		}
		var now, state string
		var attempt int64
		err = db.QueryRowContext(ctx, `SELECT identity_tokens, identity_refresh_state, identity_refresh_attempt FROM `+table+` WHERE `+key+`=?`, session).Scan(&now, &state, &attempt)
		switch {
		case err == nil && now == value && state == refreshIdle && attempt == claim:
			return nil
		case err == nil || errors.Is(err, sql.ErrNoRows):
			return errRefreshRowChanged
		}
		return err
	})
}

// retryRefreshStore runs write once per refreshStoreBackoff entry, after its pause, until it
// succeeds, gives errRefreshRowChanged, or ctx ends, and returns the last error.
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
		if err = write(); err == nil || errors.Is(err, errRefreshRowChanged) {
			return err
		}
	}
	return err
}

// lockRefreshPG takes the sign-in's session-level advisory lock on a connection of its own,
// waiting at most wait. unlock releases it and returns the connection to the pool, or closes the
// connection, and the lock with it, when the release cannot be confirmed.
func (s *Store) lockRefreshPG(ctx context.Context, session string, wait time.Duration) (*sql.Conn, func(), error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	// The wait is bounded by SET LOCAL, so it ends with this transaction; a session-level lock
	// taken in it outlives the commit.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err == nil {
		// SET takes no parameters; the value is an integer of milliseconds, at least 1 (0 is no limit).
		if _, err = tx.ExecContext(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, max(wait.Milliseconds(), 1))); err == nil {
			if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended('kydrive identity refresh '||?,0))`, session); err == nil {
				err = tx.Commit()
			}
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		if strings.Contains(err.Error(), "(SQLSTATE 55P03)") { // lock_not_available: nothing taken
			_ = conn.Close()
			return nil, nil, ErrRefreshBusy
		}
		discardConn(conn) // the lock may have been taken before the failure
		return nil, nil, err
	}
	unlock := func() {
		ctx, cancel := context.WithTimeout(context.Background(), refreshStoreTimeout)
		defer cancel()
		var released bool
		if err := conn.QueryRowContext(ctx, `SELECT pg_advisory_unlock(hashtextextended('kydrive identity refresh '||?,0))`, session).Scan(&released); err != nil || !released {
			discardConn(conn)
			return
		}
		_ = conn.Close()
	}
	return conn, unlock, nil
}

// discardConn closes conn's database connection instead of returning it to the pool, ending the
// session and every lock it holds.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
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
