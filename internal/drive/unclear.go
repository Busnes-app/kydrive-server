package drive

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// ErrUnclear is a commit whose answer was lost, as when the connection ends: the database may
// have kept the transaction or not. Never undo anything outside the database for it.
var ErrUnclear = errors.New("drive: the outcome of a commit is not known")

var errStandby = errors.New("drive: the database is a standby")

type unclear struct{ error }

func (unclear) Is(target error) bool { return target == ErrUnclear }
func (u unclear) Unwrap() error      { return u.error }

// commitErr marks err, of a COMMIT, as ErrUnclear unless it says the transaction was rolled back:
// PostgreSQL refused it for a constraint or a conflict, or on SQLite ctx ended first. Any other
// code can come from a server that is going down or a pooler that lost it.
func (s *Store) commitErr(err error) error { return CommitOutcome(s.pg, err) }

// CommitOutcome is commitErr for a transaction outside this package; pg says it was PostgreSQL's.
func CommitOutcome(pg bool, err error) error {
	if err == nil {
		return nil
	}
	if pg {
		if code := qmark.SQLState(err); strings.HasPrefix(code, "23") || strings.HasPrefix(code, "40") && code != "40003" {
			return err
		}
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return unclear{err}
}

// DiscardUnsaved removes name from st after err ended the transaction that would have named it.
// It leaves it alone if that transaction may have been kept (ErrUnclear): the sweeps ask the
// database later. Nothing else may remove stored bytes because of an error
// (TestRemovalsOfStoredBytes).
func DiscardUnsaved(ctx context.Context, st objects.Store, name string, err error) {
	if err == nil || errors.Is(err, ErrUnclear) {
		return
	}
	cleanup, cancel := completionCleanup(ctx)
	defer cancel()
	if rerr := st.Remove(cleanup, name); rerr != nil {
		log.Printf("discard %s: left to the orphan sweep: %s", name, qmark.LogText(rerr))
	}
}

// settleFor is how long settle asks: a failover to a standby takes some seconds.
const settleFor = 30 * time.Second

// settle finds out what became of a transaction that ended with err: nil if it was kept, err's
// cause if it was not. saved answers in a transaction of its own, after waiting for the lost one
// to end; known is false if it cannot. Only a primary is asked: a standby may lag. err stays
// ErrUnclear if that cannot be told in time, and always on SQLite, where only a failing disk
// ends a commit that way.
func (s *Store) settle(ctx context.Context, err error, saved func(ctx context.Context, tx *sql.Tx) (saved, known bool, err error)) error {
	var lost unclear
	if !errors.As(err, &lost) || !s.pg {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	for end := time.Now().Add(cmp.Or(s.settleFor, settleFor)); ; time.Sleep(200 * time.Millisecond) {
		try, cancel := context.WithDeadline(ctx, end)
		var ok, known bool
		terr := s.readCommittedTransaction(try, func(tx *sql.Tx) (err error) {
			ok, known = false, false
			var standby bool
			if err := tx.QueryRowContext(try, `SELECT pg_is_in_recovery()`).Scan(&standby); err != nil || standby {
				return cmp.Or(err, errStandby)
			}
			ok, known, err = saved(try, tx)
			return err
		})
		cancel()
		switch {
		case terr == nil && ok:
			return nil
		case terr == nil && known:
			return fmt.Errorf("drive: not saved: %w", lost.error)
		case terr == nil || time.Now().After(end):
			return err
		}
	}
}

// versionSaved is settle's question about a publish of v into workspace, by an upload session or
// "": whether a version names its blob.
func (s *Store) versionSaved(workspace string, v Version, session string) func(context.Context, *sql.Tx) (bool, bool, error) {
	return func(ctx context.Context, tx *sql.Tx) (saved, known bool, err error) {
		// The publish holds these until it ends, so what is read after them is final.
		if v.Size > 0 {
			if err := lockWorkspaceQuotaScope(ctx, tx, workspace); err != nil {
				return false, false, err
			}
			known = true
		}
		if session != "" {
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM drive_upload_sessions WHERE id=? FOR UPDATE`, session).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, false, err
			}
			known = true
		}
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_versions WHERE blob=?)`, v.Blob).Scan(&saved)
		return saved, known, err
	}
}
