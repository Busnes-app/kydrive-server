package drive

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/google/uuid"
)

// The org storage pool (multi-tenant only, tenancy design D7 "Quotas"; contract KyIdentity's
// POST /api/suite/storage). KyDrive reports each org's drive bytes and receives a ceiling it may
// fill until the grant expires. Every grant figure lives on the org's drive_orgs row, so every
// replica checks the same one inside the write's own transaction.

// ErrPoolRefreshing reports that a write is waiting for an unanswered storage report,
// not that a confirmed grant has run out of room.
var ErrPoolRefreshing = errors.New("storage grant refreshing")

var (
	ErrGrantMissing   = fmt.Errorf("%w: no storage grant", ErrQuota)
	ErrGrantExpired   = fmt.Errorf("%w: storage grant expired", ErrQuota)
	ErrGrantExhausted = fmt.Errorf("%w: storage grant exhausted", ErrQuota)
)

var poolRetryDelays = []time.Duration{
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	400 * time.Millisecond,
	800 * time.Millisecond,
}

// Allow the suite client's 10 s request timeout plus time to apply the answer.
const poolRetryCap = 11 * time.Second

// RetryPool retries fn while it returns ErrPoolRefreshing, using short bounded backoff up to
// poolRetryCap so concurrent writes wait out an in-flight storage-pool report instead of failing
// with quota exceeded. Never call inside a database transaction; store methods themselves return
// ErrPoolRefreshing immediately without sleeping.
func RetryPool(ctx context.Context, fn func() error) error {
	deadline := time.Now().Add(poolRetryCap)
	for attempt := 0; ; attempt++ {
		err := fn()
		if !errors.Is(err, ErrPoolRefreshing) {
			return err
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		wait := min(poolRetryDelays[min(attempt, len(poolRetryDelays)-1)], rem)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// publishTurns orders publications per org within this process. Under SERIALIZABLE, two
// publications in one org always conflict: each reads the org's stored bytes (poolFits) and
// adds to them. Taking turns before the transaction begins replaces abort-and-retry with a
// queue; every check still runs in the transaction. Other replicas still conflict and retry.
// ponytail: 64 stripes, so two orgs can share one; per-org entries if that ever shows up.
var publishTurns, publishSeed = func() (t [64]chan struct{}) {
	for i := range t {
		t[i] = make(chan struct{}, 1)
	}
	return t
}(), maphash.MakeSeed()

// orgTurn waits for org's turn to publish, or for ctx; call release when the transaction ends.
func orgTurn(ctx context.Context, org string) (release func(), err error) {
	turn := publishTurns[maphash.String(publishSeed, org)%uint64(len(publishTurns))]
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// GrantTTL is the longest a grant lives, in seconds (KyIdentity answers ttl_seconds 900). It
// counts from when the report was frozen, by database time, so a slow answer only shortens it.
const GrantTTL = 900

// reportWant is the headroom asked for: 1 GiB, or twice the growth since the last report.
const reportWant = 1 << 30

// maxReportBytes bounds used_bytes and want_bytes (the contract's 2^53).
const maxReportBytes = 1 << 53

// orgBytes counts retained versions, vault data and history, space reserved for uploads and
// unreleased public links. Static and committed byte totals are maintained incrementally in
// drive_org_usage by triggers (schema 56); only in-flight time-bounded checkpoint reservations
// (checkpoint_digest IS NULL AND checkpoint_until>unixepoch()) are summed from the partial index.
// The idle reconciliation scan uses the same sum.
const orgBytes = `SELECT COALESCE((SELECT bytes FROM drive_org_usage WHERE org_id=?1),0)+(SELECT COALESCE(SUM(x.checkpoint_size),0) FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=?1 AND x.checkpoint_digest IS NULL AND x.checkpoint_until>unixepoch())`

var orgUsageForReport = strings.ReplaceAll(orgBytes, "?1", "o.id")

// poolSchema is drive schema 30: the grant and the report state per org, and the indexes the
// org sum reads. report_due is set by a write that used half its grant and by every org poll
// change; a new row starts due, so a new org gets its first grant at the next fast pass.
func poolSchema(d dialect) string {
	integer := "INTEGER"
	if d.pg {
		integer = "BIGINT"
	}
	s := ""
	for _, c := range []string{"grant_ceiling " + integer, "grant_expires " + integer + " NOT NULL DEFAULT 0", "report_seq " + integer + " NOT NULL DEFAULT 0",
		"report_used " + integer + " NOT NULL DEFAULT 0", "report_want " + integer + " NOT NULL DEFAULT 0", "report_sent " + integer + " NOT NULL DEFAULT 0",
		"report_inflight " + integer + " NOT NULL DEFAULT 0", "report_stale " + integer + " NOT NULL DEFAULT 0", "report_due " + integer + " NOT NULL DEFAULT 1"} {
		s += "ALTER TABLE drive_orgs ADD COLUMN " + c + ";\n"
	}
	return s + `CREATE INDEX drive_workspaces_org ON drive_workspaces(org_id);
CREATE INDEX drive_view_copies_org ON drive_view_copies(org_id);`
}

// quotaSafetyMargin is the minimum remaining quota or storage-pool headroom required for
// READ COMMITTED write fast paths on PostgreSQL. Below this margin (or while a storage-pool
// report is in flight), writers escalate to SERIALIZABLE via errNeedSerializable so exact
// ceilings stay strictly race-free against all concurrent writers.
const quotaSafetyMargin = 16 << 20 // 16 MiB

var errNeedSerializable = errors.New("drive: escalate to serializable transaction")

// quotaFits returns ErrQuota unless workspace can take extra more bytes. Single-tenant: the
// workspace quota. Multi-tenant: the org pool, only when adds (a move or handover inside one
// org adds nothing to it) and extra > 0; the per-workspace quota is not enforced there.
func quotaFits(ctx context.Context, q execQueryer, workspace string, extra int64, adds, pg, readCommitted bool) error {
	var multi bool
	var org string
	if err := q.QueryRowContext(ctx, `SELECT `+multiTenantSQL+`,org_id FROM drive_workspaces WHERE id=?`, workspace).Scan(&multi, &org); err != nil {
		return err
	}
	if !multi {
		var used, quota int64
		if err := q.QueryRowContext(ctx, `SELECT quota,COALESCE((`+usedBytes+`),0) FROM drive_workspaces WHERE id=?`, workspace, workspace).Scan(&quota, &used); err != nil {
			return err
		}
		if used > quota || extra > quota-used {
			return ErrQuota
		}
		if readCommitted && quota-used-extra < quotaSafetyMargin {
			return errNeedSerializable
		}
		return nil
	}
	if !adds || extra <= 0 {
		return nil
	}
	return poolFits(ctx, q, org, extra, pg, readCommitted)
}

type execQueryer interface {
	queryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// poolFits admits extra > 0 more bytes for org only within an unexpired grant. While a report
// is unanswered its frozen snapshot is the limit, so the grant that answer replaces is never
// spent twice. A missing or expired grant can be retried while its report is unanswered.
// On PostgreSQL, FOR SHARE on drive_orgs allows unlimited concurrent same-org writers while
// strictly fencing against freezeReport (FOR UPDATE). Under readCommitted, writes within
// quotaSafetyMargin of the budget or during an in-flight report return errNeedSerializable so
// the caller retries in SERIALIZABLE for exact ceiling enforcement.
// A write past half the grant marks the org due, committing with the write.
func poolFits(ctx context.Context, q execQueryer, org string, extra int64, pg, readCommitted bool) error {
	var seeded, inflight, due bool
	var ceiling sql.NullInt64
	var expires, reported, now int64
	forShare := ""
	if pg {
		forShare = " FOR SHARE"
	}
	err := q.QueryRowContext(ctx, `SELECT seeded=1,grant_ceiling,grant_expires,report_inflight=1,report_used,report_due=1,unixepoch() FROM drive_orgs WHERE id=?`+forShare, org).Scan(&seeded, &ceiling, &expires, &inflight, &reported, &due, &now)
	if err != nil {
		return err
	}
	if seeded { // the staff org holds no customer content and has no pool
		return nil
	}
	if !ceiling.Valid || expires <= now {
		if inflight {
			return ErrPoolRefreshing
		}
		if !ceiling.Valid {
			return ErrGrantMissing
		}
		return ErrGrantExpired
	}
	budget := ceiling.Int64
	if inflight {
		budget = min(budget, reported)
	}
	var used int64
	if err := q.QueryRowContext(ctx, orgBytes, org).Scan(&used); err != nil {
		return err
	}
	if extra > budget-used {
		if inflight && extra <= ceiling.Int64-used {
			return ErrPoolRefreshing
		}
		return ErrGrantExhausted
	}
	if readCommitted && (inflight || budget-used-extra < quotaSafetyMargin) {
		return errNeedSerializable
	}
	if grant := ceiling.Int64 - reported; !due && used+extra-reported >= (grant+1)/2 {
		_, err = q.ExecContext(ctx, `UPDATE drive_orgs SET report_due=1 WHERE id=? AND report_due=0`, org)
	}
	return err
}

// PoolReport is one frozen report. An unanswered one is sent again unchanged: same sequence,
// bytes and send time, so KyIdentity treats it as a replay.
type PoolReport struct {
	suitedir.StorageReport
	Sent int64
}

// BeginReports freezes up to 500 reports (the contract's batch): every unanswered one, and,
// for orgs not fenced by a stale answer, each one due (report_due) or, when full, each whose
// drive bytes changed, that has no grant, or whose grant has less than half its life left.
// Each org freezes in its own transaction, so a pass never holds many orgs' sums at once.
// Orgs come in ID order after after, so a caller pages with the last report's org. Staff and
// deleted orgs are never reported. An org that fails is skipped and its error returned with
// the reports.
func (s *Store) BeginReports(ctx context.Context, full bool, after string) ([]PoolReport, error) {
	if !s.Multi() {
		return nil, ErrNotFound
	}
	const candidates = `SELECT id FROM drive_orgs o WHERE seeded=0 AND status<>'deleted' AND report_stale=0 AND id>? AND `
	const due = `report_inflight=1 OR report_due=1`
	where := due
	if full {
		// Batch the idle reconciliation reads; only candidates need an individual transaction.
		where = `CASE WHEN ` + due + ` OR grant_ceiling IS NULL OR grant_expires-unixepoch()<=? THEN true ELSE (` + orgUsageForReport + `)<>report_used END`
	}
	args := []any{after}
	if full {
		args = append(args, GrantTTL/2)
	}
	orgs, err := column(ctx, s.db, candidates+`(`+where+`) ORDER BY id`, args...)
	if err != nil && full && ctx.Err() == nil {
		// One unreadable sum must not keep the other orgs from renewing.
		orgs, err = column(ctx, s.db, candidates+`true ORDER BY id`, after)
	}
	if err != nil {
		return nil, err
	}
	var out []PoolReport
	var errs []error
	for _, org := range orgs {
		if len(out) == 500 || ctx.Err() != nil {
			break
		}
		// One org that cannot be reported must not starve the others: its error is
		// returned beside every report frozen, and the caller sends those.
		r, ok, err := s.freezeReport(ctx, org)
		if err != nil {
			errs = append(errs, fmt.Errorf("org %s: %w", org, err))
			continue
		}
		if ok {
			out = append(out, r)
		}
	}
	return out, errors.Join(errs...)
}

// freezeReport returns org's unanswered report, or freezes a new one when it needs one.
// On PostgreSQL it runs READ COMMITTED with FOR UPDATE on drive_orgs, which waits for any
// in-flight poolFits (FOR SHARE) writers to commit before reading orgBytes, guaranteeing an
// exact snapshot without SERIALIZABLE 40001 aborts.
func (s *Store) freezeReport(ctx context.Context, org string) (r PoolReport, ok bool, err error) {
	err = s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		r, ok = PoolReport{}, false
		var inflight, due, nogrant bool
		var left, now int64
		r.OrgID = org
		forUpdate := ""
		if s.pg {
			forUpdate = " FOR UPDATE"
		}
		err := tx.QueryRowContext(ctx, `SELECT report_seq,report_used,report_want,report_sent,report_inflight=1,report_due=1,grant_ceiling IS NULL,grant_expires-unixepoch(),unixepoch() FROM drive_orgs WHERE id=? AND seeded=0 AND status<>'deleted' AND report_stale=0`+forUpdate, org).
			Scan(&r.Seq, &r.UsedBytes, &r.WantBytes, &r.Sent, &inflight, &due, &nogrant, &left, &now)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || inflight {
			ok = err == nil
			return err
		}
		var used int64
		if err := tx.QueryRowContext(ctx, orgBytes, org).Scan(&used); err != nil {
			return err
		}
		if !due && used == r.UsedBytes && !nogrant && left > GrantTTL/2 {
			return nil
		}
		if used > maxReportBytes || r.Seq == 1<<63-1 {
			return fmt.Errorf("drive: org %s cannot be reported", org)
		}
		r.WantBytes = min(max(reportWant, 2*(used-r.UsedBytes)), maxReportBytes)
		r.UsedBytes, r.Sent = used, now
		r.Seq++
		_, err = tx.ExecContext(ctx, `UPDATE drive_orgs SET report_seq=?,report_used=?,report_want=?,report_sent=?,report_inflight=1,report_due=0 WHERE id=?`, r.Seq, r.UsedBytes, r.WantBytes, r.Sent, org)
		ok = err == nil
		return err
	})
	return r, ok, err
}

// ErrStaleReport is a stale answer: KyIdentity holds a higher sequence (a restored database).
// The org keeps its grant until it expires and is not reported again until an operator runs
// AdvanceReportSeq past the sequence KyIdentity holds; KyDrive never jumps to it on its own.
var ErrStaleReport = errors.New("drive: storage report is stale")

// ApplyReports records KyIdentity's answers, each only for the unanswered report it answers
// (same sequence), so a late or repeated answer changes nothing. It returns the orgs answered
// stale.
func (s *Store) ApplyReports(ctx context.Context, results []suitedir.StorageResult) (stale []string, err error) {
	if !s.Multi() {
		return nil, ErrNotFound
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		stale = nil
		for _, r := range results {
			var err error
			switch r.Result {
			case "ok":
				if r.TTLSeconds <= 0 || r.TTLSeconds > GrantTTL {
					return fmt.Errorf("drive: storage grant for %s: ttl %d", r.OrgID, r.TTLSeconds)
				}
				// A ceiling outside [used, used+want] breaks the contract: no grant, fail closed,
				// and the next pass reports again. Over the pool the grant is 0: ceiling=used.
				_, err = tx.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=CASE WHEN report_used<=?1 AND ?1-report_used<=report_want THEN ?1 END,grant_expires=CASE WHEN report_used<=?1 AND ?1-report_used<=report_want THEN report_sent+?2 ELSE 0 END,report_inflight=0,report_due=CASE WHEN report_used<=?1 AND ?1-report_used<=report_want THEN report_due ELSE 1 END WHERE id=?3 AND seeded=0 AND report_inflight=1 AND report_seq=?4`, r.CeilingBytes, r.TTLSeconds, r.OrgID, r.Seq)
			case "stale":
				var res sql.Result
				// The answer carries KyIdentity's sequence, at least the one sent.
				res, err = tx.ExecContext(ctx, `UPDATE drive_orgs SET report_stale=?,report_inflight=0 WHERE id=? AND seeded=0 AND report_inflight=1 AND report_seq<=?`, r.Seq, r.OrgID, r.Seq)
				if err == nil {
					if n, _ := res.RowsAffected(); n == 1 {
						stale = append(stale, r.OrgID)
					}
				}
			case "unknown_org":
				// The answer carries no sequence; only one report per org is ever unanswered.
				_, err = tx.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=NULL,grant_expires=0,report_inflight=0 WHERE id=? AND seeded=0 AND report_inflight=1`, r.OrgID)
			default:
				err = fmt.Errorf("drive: storage answer %q", r.Result)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	return stale, err
}

// StaleReport is an org whose reports wait for AdvanceReportSeq.
type StaleReport struct {
	Org        string
	Seq, Stale int64 // KyDrive's last sequence and the one KyIdentity holds
}

// StaleReports lists the fenced orgs.
func (s *Store) StaleReports(ctx context.Context) ([]StaleReport, error) {
	if !s.Multi() {
		return nil, ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,report_seq,report_stale FROM drive_orgs WHERE report_stale>0 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StaleReport
	for rows.Next() {
		var r StaleReport
		if err := rows.Scan(&r.Org, &r.Seq, &r.Stale); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// AdvanceReportSeq is the operator's recovery from a stale answer (after a restore): the
// org's sequence moves to past, at least the one KyIdentity holds, its grant is dropped and
// it is due at once. Audited in the platform log, as system:operator-cli.
func (s *Store) AdvanceReportSeq(ctx context.Context, org string, past int64) error {
	if !s.Multi() {
		return ErrNotFound
	}
	if past <= 0 || past == 1<<63-1 {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET report_seq=?,report_stale=0,report_inflight=0,grant_ceiling=NULL,grant_expires=0,report_due=1
WHERE id=? AND seeded=0 AND status<>'deleted' AND report_seq<=? AND report_stale<=?`, past, org, past, past)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return cmp.Or(err, ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,NULL)`, uuid.NewString(), "system:operator-cli", "platform.storage_seq_advanced", "org:"+org+" past="+strconv.FormatInt(past, 10), now())
		return err
	})
}
