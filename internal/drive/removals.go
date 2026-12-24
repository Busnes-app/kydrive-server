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
// account's creation can come later: KyIdentity sends again what was not applied. ended is when
// KyIdentity signed it, in Unix seconds, so it compares with a sign-in's time from the same clock.
// until is in Unix milliseconds, removalKept after it was told.
const removalsSchema = `
CREATE TABLE drive_removals(subject TEXT PRIMARY KEY,revision BIGINT NOT NULL,ended BIGINT NOT NULL,until BIGINT NOT NULL);
CREATE INDEX drive_removals_until ON drive_removals(until);
`

// removalKept is far longer than KyIdentity goes on sending an event.
const removalKept = 90 * 24 * time.Hour

func removalKey(subject string) string {
	sum := sha256.Sum256([]byte(subject))
	return hex.EncodeToString(sum[:])
}

// KeepRemoval remembers that subject's access ended at revision, which KyIdentity signed at ended.
// Transactions are serializable, so one that creates the account at the same time (Removal) comes wholly
// before or after this. The same revision again moves nothing: it is signed anew each time, and the
// person may have access again since. kept is false if a higher revision is remembered already.
func (s *Store) KeepRemoval(ctx context.Context, tx *sql.Tx, subject string, revision int64, ended time.Time) (kept bool, err error) {
	if s == nil {
		return true, nil
	}
	now := s.nowTime()
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_removals(subject,revision,ended,until) VALUES(?,?,?,?) ON CONFLICT(subject) DO UPDATE SET revision=excluded.revision,ended=excluded.ended,until=excluded.until
WHERE drive_removals.revision<excluded.revision OR drive_removals.until<=?`,
		removalKey(subject), revision, ended.Unix(), now.Add(removalKept).UnixMilli(), now.UnixMilli()); err != nil {
		return false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT revision=? FROM drive_removals WHERE subject=?`, revision, removalKey(subject)).Scan(&kept)
	return kept, err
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

// Removal returns what KeepRemoval remembers of subject; revision 0 is nothing.
func (s *Store) Removal(ctx context.Context, tx *sql.Tx, subject string) (revision int64, ended time.Time, err error) {
	if s == nil {
		return 0, time.Time{}, nil
	}
	var at int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0),COALESCE(MAX(ended),0) FROM drive_removals WHERE subject=? AND until>?`,
		removalKey(subject), s.nowTime().UnixMilli()).Scan(&revision, &at)
	return revision, time.Unix(at, 0), err
}
