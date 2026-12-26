package drive

import (
	"context"
	"database/sql"
	"strconv"
	"time"
)

// PruneAudit deletes the audit records and events from before before and returns how many. It keeps the
// newest event, which the report of a restore shows (ReadRestoredReport), and account.close_required,
// which an operator has to act on (docs/PUBLIC-LINKS.md). Each batch is its own READ COMMITTED
// transaction: these rows never change, so nobody has to wait or try again for it.
//
// ponytail: neither table has an index on time, so a batch reads past the rows that stay; add one if a
// long period makes the hourly pass slow.
func (s *Store) PruneAudit(ctx context.Context, before time.Time) (total int64, err error) {
	before = before.UTC().Truncate(time.Second)
	for _, p := range []struct {
		table, old string
		cutoff     any
	}{
		{"audit_records", `created_at<?`, before},
		// Without a zone it sorts before every time in that second, with a fraction or without.
		{"drive_events", `created<? AND action<>'account.close_required' AND created<(SELECT MAX(created) FROM drive_events)`, before.Format("2006-01-02T15:04:05")},
	} {
		for {
			var n int64
			err := s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
				n = 0
				res, err := tx.ExecContext(ctx, `DELETE FROM `+p.table+` WHERE id IN (SELECT id FROM `+p.table+` WHERE `+p.old+` LIMIT `+strconv.Itoa(leftBatch)+`)`, p.cutoff)
				if err != nil {
					return err
				}
				n, err = res.RowsAffected()
				return err
			})
			if err != nil {
				return total, err
			}
			total += n
			if n < leftBatch {
				break
			}
		}
	}
	return total, nil
}
