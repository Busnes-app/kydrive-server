package drive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"time"
)

// removalsSchema is drive schema 61: the end of access that KyIdentity told for a person, by the
// hash of their subject, with its revision. Without an account nothing else remembers it, and the
// account's creation can come later: KyIdentity sends again what was not applied. until is in Unix
// milliseconds, removalKept after it was told; 0 for a row that only served as a lock.
const removalsSchema = `
CREATE TABLE drive_removals(subject TEXT PRIMARY KEY,revision BIGINT NOT NULL,until BIGINT NOT NULL);
CREATE INDEX drive_removals_until ON drive_removals(until);
`

// removalKept is far longer than KyIdentity goes on sending an event.
const removalKept = 90 * 24 * time.Hour

func removalKey(subject string) string {
	sum := sha256.Sum256([]byte(subject))
	return hex.EncodeToString(sum[:])
}

// LockSubject makes tx wait for, or fail with, any other that creates or ends the same person's
// account. It comes before tx looks for the account, or for its end.
func (s *Store) LockSubject(ctx context.Context, tx *sql.Tx, subject string) error {
	if s == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_removals(subject,revision,until) VALUES(?,0,0) ON CONFLICT(subject) DO UPDATE SET until=drive_removals.until`, removalKey(subject))
	return err
}

// KeepRemoval remembers that subject's access ended at revision. LockSubject comes first.
func (s *Store) KeepRemoval(ctx context.Context, tx *sql.Tx, subject string, revision int64) error {
	if s == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_removals SET revision=?,until=? WHERE subject=? AND (revision<=? OR until<=?)`,
		revision, s.nowTime().Add(removalKept).UnixMilli(), removalKey(subject), revision, s.nowTime().UnixMilli())
	return err
}

// ForgetRemoval drops what KeepRemoval stored, once tx has made subject's account: from now on its row
// has the order of updates. The row stays as the lock of this transaction, until PruneDevices.
func (s *Store) ForgetRemoval(ctx context.Context, tx *sql.Tx, subject string) error {
	if s == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_removals SET revision=0,until=0 WHERE subject=?`, removalKey(subject))
	return err
}

// Removed reports whether subject's access ended after what would create their account: an update
// at revision, or, with none (0), a sign-in at the time signedIn. LockSubject comes first.
func (s *Store) Removed(ctx context.Context, tx *sql.Tx, subject string, revision int64, signedIn time.Time) (removed bool, err error) {
	if s == nil {
		return false, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_removals WHERE subject=? AND until>? AND CASE WHEN CAST(? AS BIGINT)>0 THEN revision>=? ELSE until>=? END)`,
		removalKey(subject), s.nowTime().UnixMilli(), revision, revision, signedIn.Add(removalKept).UnixMilli()).Scan(&removed)
	return removed, err
}
