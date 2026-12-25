package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Completion admission (Daybreak DB-H3). A completion re-reads and re-seals a whole file, so a
// cell runs at most Admission.Cell of them at once and an org at most Admission.Org, through
// leases in drive_completions that every replica shares. A waiter keeps its place in the queue
// across retries; a free slot goes to the waiting org holding the fewest leases, then the one
// with the fewest waiting, oldest waiter first, so one org's many completions cannot starve
// another's. A slot stays free until the chosen waiter's next poll (under a second). A lease ends with its
// completion, or at its deadline if the replica running it died.
const completionsSchema = `CREATE TABLE drive_completions(session TEXT PRIMARY KEY,cell TEXT NOT NULL,org TEXT NOT NULL,queued BIGINT NOT NULL,seen BIGINT NOT NULL,lease BIGINT NOT NULL DEFAULT 0);
CREATE INDEX drive_completions_cell ON drive_completions(cell,lease);`

// Admission bounds concurrent completions: leases per cell and per org, waiting requests per
// org, and how long one request waits before ErrBusy.
type Admission struct {
	Cell, Org, Queue int
	Wait             time.Duration
	// WaitFor, when non-nil, overrides the wait between admission polls.
	WaitFor func(ctx context.Context, remaining, poll time.Duration) error
}

// DefaultAdmission is what Open sets.
var DefaultAdmission = Admission{Cell: 64, Org: 4, Queue: 32, Wait: 20 * time.Second}

// SetAdmission replaces the store's limits; call it before serving.
func (s *Store) SetAdmission(a Admission) { s.admission = a }

// ErrBusy means no completion slot came free in time. The session is kept: retry it.
var ErrBusy = errors.New("drive: completions busy")

const (
	admitPoll = 500 * time.Millisecond
	// A waiter that stopped asking is passed over at once and loses its place after waiterTTL.
	waiterLive, waiterTTL = 3 * admitPoll, time.Minute
	// minCompletionRate is the throughput a completion must sustain to finish in its budget.
	minCompletionRate = 8 << 20
)

// completionBudget bounds a completion of size bytes in wall time.
var completionBudget = func(size int64) time.Duration {
	return 2*time.Minute + time.Duration(size/minCompletionRate)*time.Second
}

// domainRefusals lists every drive and vault refusal that handlers and callers map directly,
// so completion deadline mapping never replaces a real refusal with ErrBusy.
var domainRefusals = [...]error{
	ErrDenied,
	ErrNotFound,
	ErrPassword,
	ErrGone,
	ErrInvalid,
	ErrEncrypted,
	ErrConflict,
	ErrQuota,
	ErrBusy,
	ErrPoolRefreshing,
	ErrPeerOff,
	ErrPeerGone,
	vault.ErrDenied,
	vault.ErrInvalid,
	vault.ErrConflict,
	vault.ErrMissing,
	vault.ErrRestored,
	vault.ErrFeedRestored,
}

// HasDomainRefusal reports whether err carries a recognized drive or vault refusal.
func HasDomainRefusal(err error) bool {
	for _, target := range domainRefusals {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// admissionLookup bounds pre-admission reads to the admission wait budget.
func (s *Store) admissionLookup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.admission.Wait)
}

// admissionLookupErr reports ErrBusy only when a pre-admission lookup failed from a deadline
// or cancellation without a recognized domain refusal, so refusals racing Admission.Wait stay
// intact.
func admissionLookupErr(lookup context.Context, err error) error {
	if err == nil || HasDomainRefusal(err) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || (lookup != nil && lookup.Err() != nil && errors.Is(err, context.Canceled)) {
		return ErrBusy
	}
	return err
}

// admit waits for session's lease while ctx lasts, up to Wait; every attempt ends by then too.
// The first attempt ignores ctx's cancellation, so a free slot is taken even for a dropped
// connection; later ones heed it. The returned context, which runs the work, ignores it (a
// dropped connection must not waste a re-seal) but ends at the budget, after which the session
// is still there to retry. done ends the work and the lease, free the lease alone: for work whose heavy
// part is over.
func (s *Store) admit(ctx context.Context, org, session string, size int64) (work context.Context, done, free func(), err error) {
	waitCtx, ctx := ctx, context.WithoutCancel(ctx)
	budget, giveUp := completionBudget(size), time.Now().Add(s.admission.Wait)
	var lease int64
	for attempt := ctx; ; attempt = waitCtx {
		bounded, cancel := context.WithDeadline(attempt, giveUp)
		var err error
		lease, err = s.tryAdmit(bounded, org, session, budget)
		timedOut := errors.Is(bounded.Err(), context.DeadlineExceeded) && waitCtx.Err() == nil
		cancel()
		if err != nil && !HasDomainRefusal(err) && (timedOut || time.Now().After(giveUp)) {
			return nil, nil, nil, ErrBusy // the attempt outlasted the wait: the cell is busy
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if lease > 0 {
			break
		}
		remaining := time.Until(giveUp)
		if remaining <= 0 {
			return nil, nil, nil, ErrBusy
		}
		if err := s.waitAdmission(waitCtx, remaining, admitPoll/2+rand.N(admitPoll)); err != nil {
			return nil, nil, nil, err
		}
	}
	work, cancel := context.WithTimeout(ctx, budget)
	free = sync.OnceFunc(func() {
		cleanup, stop := completionCleanup(ctx)
		defer stop()
		_, _ = s.db.ExecContext(cleanup, `DELETE FROM drive_completions WHERE session=? AND lease=?`, session, lease)
	})
	return work, func() { cancel(); free() }, free, nil
}

func (s *Store) waitAdmission(ctx context.Context, remaining, poll time.Duration) error {
	if s.admission.WaitFor != nil {
		return s.admission.WaitFor(ctx, remaining, poll)
	}
	timer := time.NewTimer(min(remaining, poll))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		if remaining <= poll {
			return ErrBusy
		}
		return nil
	}
}

func completionCleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// tryAdmit queues session (or marks it still waiting) and grants it the lease if it is next.
func (s *Store) tryAdmit(ctx context.Context, org, session string, budget time.Duration) (expires int64, err error) {
	a := s.admission
	err = s.admissionTx(ctx, func(tx *sql.Tx) error {
		expires = 0
		var cell string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT home_region FROM drive_orgs WHERE id=?),'')`, org).Scan(&cell); err != nil {
			return err
		}
		if s.pg {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kydrive completions '||?,0))`, cell); err != nil {
				return err
			}
		}
		now := time.Now().UnixMilli()
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_completions WHERE cell=? AND ((lease>0 AND lease<=?) OR (lease=0 AND seen<=?))`, cell, now, now-waiterTTL.Milliseconds()); err != nil {
			return err
		}
		var lease int64
		switch err := tx.QueryRowContext(ctx, `SELECT lease FROM drive_completions WHERE session=?`, session).Scan(&lease); {
		case errors.Is(err, sql.ErrNoRows):
			var waiting int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_completions WHERE org=? AND lease=0`, org).Scan(&waiting); err != nil {
				return err
			}
			if waiting >= a.Queue {
				return ErrBusy
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_completions(session,cell,org,queued,seen) VALUES(?,?,?,?,?)`, session, cell, org, now, now); err != nil {
				return err
			}
		case err != nil:
			return err
		case lease > 0:
			return fmt.Errorf("%w: upload is completing", ErrConflict)
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE drive_completions SET seen=? WHERE session=?`, now, session); err != nil {
				return err
			}
		}
		// Next: nothing while the cell is full; else, of the orgs under their cap, the one
		// holding the fewest leases, then the one with the fewest waiting, its oldest live waiter.
		var next string
		err := tx.QueryRowContext(ctx, `SELECT w.session FROM drive_completions w
 WHERE w.cell=?1 AND w.lease=0 AND w.seen>?2
 AND (SELECT COUNT(*) FROM drive_completions c WHERE c.cell=?1 AND c.lease>0)<?3
 AND (SELECT COUNT(*) FROM drive_completions h WHERE h.org=w.org AND h.lease>0)<?4
 ORDER BY (SELECT COUNT(*) FROM drive_completions h WHERE h.org=w.org AND h.lease>0),
 (SELECT COUNT(*) FROM drive_completions q WHERE q.org=w.org AND q.lease=0),w.queued,w.session LIMIT 1`,
			cell, now-waiterLive.Milliseconds(), a.Cell, a.Org).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) || err == nil && next != session {
			return nil
		}
		if err != nil {
			return err
		}
		// The lease outlasts the budget a little, so only a dead replica's lapses.
		expires = now + (budget + time.Minute).Milliseconds()
		_, err = tx.ExecContext(ctx, `UPDATE drive_completions SET lease=? WHERE session=?`, expires, session)
		return err
	})
	return expires, err
}

// admissionTx runs f in a transaction. On PostgreSQL it is READ COMMITTED: the per-cell
// advisory lock serializes admissions, and each statement after it sees the last holder's
// commit, where a serializable snapshot taken before the lock would fail and retry.
func (s *Store) admissionTx(ctx context.Context, f func(*sql.Tx) error) error {
	if !s.pg {
		return s.transaction(ctx, f)
	}
	return qmark.Retry(ctx, func() error {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := f(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// ctxReader stops a long copy once ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
