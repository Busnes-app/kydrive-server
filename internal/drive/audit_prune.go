package drive

import (
	"context"
	"database/sql"
	"strconv"
	"time"
)

// closeRequestKept is how long account.close_required stays when the other records go sooner.
const closeRequestKept = 365 * 24 * time.Hour

// PruneAudit deletes the audit records and events older than keep and returns how many. It keeps the
// events of the newest second, one of which the report of a restore shows (ReadRestoredReport), and
// account.close_required, which an operator has to act on (docs/PUBLIC-LINKS.md), for at least a year (365 days).
// Each batch is its own READ COMMITTED transaction: these rows never change, so nobody has to wait or
// try again for it.
//
// ponytail: neither table has an index on time, so a pass walks the primary key and reads every row
// once; add one if a long period makes the hourly pass slow.
func (s *Store) PruneAudit(ctx context.Context, now time.Time, keep time.Duration) (total int64, err error) {
	before := now.Add(-keep).UTC().Truncate(time.Second)
	closing := now.Add(-max(keep, closeRequestKept)).UTC().Truncate(time.Second)
	// Without a zone it sorts before every time in that second, with a fraction or without.
	const second = "2006-01-02T15:04:05"
	var newest string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(created),'') FROM drive_events`).Scan(&newest); err != nil {
		return 0, err
	}
	newest = newest[:min(len(newest), len(second))]
	for _, p := range []struct {
		table, old string
		cutoffs    []any
		after      any
	}{
		{"audit_records", `created_at<?`, []any{before}, int64(0)},
		{"drive_events", `created<CASE WHEN action='account.close_required' THEN ? ELSE ? END`, []any{min(closing.Format(second), newest), min(before.Format(second), newest)}, ""},
	} {
		for {
			var seen, n int64
			var last any
			err := s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
				n = 0
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),MAX(id) FROM (SELECT id FROM `+p.table+` WHERE id>? ORDER BY id LIMIT `+strconv.Itoa(leftBatch)+`) batch`, p.after).Scan(&seen, &last); err != nil || seen == 0 {
					return err
				}
				res, err := tx.ExecContext(ctx, `DELETE FROM `+p.table+` WHERE id>? AND id<=? AND `+p.old, append([]any{p.after, last}, p.cutoffs...)...)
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
			if seen < leftBatch {
				break
			}
			p.after = last
		}
	}
	return total, nil
}
