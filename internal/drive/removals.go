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
// milliseconds, removalKept after it was told.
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

// KeepRemoval remembers that subject's access ended at revision. Transactions are serializable, so one
// that creates the account at the same time (Removed) comes wholly before or after this. kept is false
// if a higher revision is remembered already.
func (s *Store) KeepRemoval(ctx context.Context, tx *sql.Tx, subject string, revision int64) (kept bool, err error) {
	if s == nil {
		return true, nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO drive_removals(subject,revision,until) VALUES(?,?,?) ON CONFLICT(subject) DO UPDATE SET revision=excluded.revision,until=excluded.until
WHERE drive_removals.revision<=excluded.revision OR drive_removals.until<=?`,
		removalKey(subject), revision, s.nowTime().Add(removalKept).UnixMilli(), s.nowTime().UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ForgetRemoval drops what KeepRemoval stored, once tx has made subject's account: from now on its row
// has the order of updates.
func (s *Store) ForgetRemoval(ctx context.Context, tx *sql.Tx, subject string) error {
	if s == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM drive_removals WHERE subject=?`, removalKey(subject))
	return err
}

// Removed returns the revision at which subject's access ended, if that was after what would create
// their account: an update at revision, or, with none (0), a sign-in at the time signedIn. Else 0.
func (s *Store) Removed(ctx context.Context, tx *sql.Tx, subject string, revision int64, signedIn time.Time) (at int64, err error) {
	if s == nil {
		return 0, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM drive_removals WHERE subject=? AND until>? AND CASE WHEN CAST(? AS BIGINT)>0 THEN revision>=? ELSE until>=? END`,
		removalKey(subject), s.nowTime().UnixMilli(), revision, revision, signedIn.Add(removalKept).UnixMilli()).Scan(&at)
	return at, err
}
