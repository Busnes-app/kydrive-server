package drive

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/google/uuid"
)

// The org storage pool (multi-tenant only, tenancy design D7 "Quotas"; contract KyIdentity's
// POST /api/suite/storage). KyDrive reports each org's drive bytes and receives a ceiling it may
// fill until the next answer, or for grantOutage while none comes. Every grant figure lives on
// the org's drive_orgs row, so every replica checks the same one inside the write's own
// transaction.

// ErrPoolRefreshing reports that a write is waiting for KyIdentity's answer to a storage
// report, not that KyIdentity refused it or that a confirmed grant has run out of room.
var ErrPoolRefreshing = errors.New("storage grant refreshing")

// ErrPoolPending is ErrPoolRefreshing for an org without any grant yet, as in the seconds after it
// became known: its first report goes out with the next pass.
var ErrPoolPending = fmt.Errorf("%w: no grant yet", ErrPoolRefreshing)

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
// with quota exceeded. Never call inside a database transaction or while holding an org's turn.
func RetryPool(ctx context.Context, fn func() error) error { return retryPool(ctx, poolRetryCap, fn) }

func retryPool(ctx context.Context, limit time.Duration, fn func() error) error {
	deadline := time.Now().Add(limit)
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

// grantOutage is how long, in seconds, the last ceiling KyIdentity gave still counts past its
// expiry when no report has been answered since: OrgsMaxAge after the report it answered, so
// uploads outlast a KyIdentity outage as long as everything else does.
// A grant shorter than GrantTTL ends this much sooner: with KyIdentity's 900 s it is the full
// 24 hours, and with any shorter one at most 15 minutes less.
const grantOutage = int64(OrgsMaxAge/time.Second) - GrantTTL

// slackSeconds is clockSlack in seconds; grantAhead is the furthest a grant this code recorded
// can expire from now, with it. Further ahead, the database clock was set back.
const (
	slackSeconds = int64(clockSlack / time.Second)
	grantAhead   = GrantTTL + slackSeconds
)

// answerWait is how long, in seconds, growth waits for a report's answer at the report's own
// figure, so that the grant the answer replaces is not spent twice. It is the suite client's
// request timeout and ends within poolRetryCap. A report unanswered for longer is an outage:
// the last ceiling counts again. It counts from the freeze, not from each request: an outage
// sends the report again every 10 s, and waiting each time would stop uploads for all of it.
// So when a resent report is answered, writes made since the first 10 s may have used the old
// ceiling: a bounded overshoot of the shared pool, never of the last ceiling.
const answerWait = 10

// reportWant is the headroom asked for: 1 GiB, or twice the growth since the last report.
const reportWant = 1 << 30

// maxReportBytes bounds used_bytes and want_bytes (the contract's 2^53).
const maxReportBytes = 1 << 53

// orgBytes counts retained versions, vault data and history, space reserved for uploads and
// unreleased public links. Static and committed byte totals are maintained incrementally in
// drive_org_usage by triggers (schema 57); only in-flight time-bounded checkpoint reservations
// (checkpoint_digest IS NULL AND checkpoint_until>unixepoch()) are summed from the partial index.
// The idle reconciliation scan uses the same sum.
const orgBytes = `SELECT COALESCE((SELECT bytes FROM drive_org_usage WHERE org_id=?1),0)+(SELECT COALESCE(SUM(x.checkpoint_size),0) FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=?1 AND x.checkpoint_digest IS NULL AND x.checkpoint_until>unixepoch())`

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

// lockOrgQuota serializes quota admission and storage-report freezes for org on PostgreSQL
// via a transaction-scoped advisory lock. Different orgs run concurrently with zero cross-org
// contention, and READ COMMITTED callers see every previously committed write immediately
// after the lock returns.
func lockOrgQuota(ctx context.Context, q execQueryer, org string) error {
	_, err := q.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, org)
	return err
}

// lockWorkspaceQuota serializes single-tenant workspace quota admission on PostgreSQL via a
// transaction-scoped advisory lock.
func lockWorkspaceQuota(ctx context.Context, q execQueryer, workspace string) error {
	_, err := q.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota ws '||?,0))`, workspace)
	return err
}

// lockWorkspaceQuotaScope acquires the PostgreSQL quota advisory lock for workspace before a
// transaction deletes an upload reservation whose trigger touches drive_org_usage_buckets.
// An unknown workspace takes no lock so the caller's normal authorization error applies.
func lockWorkspaceQuotaScope(ctx context.Context, q execQueryer, workspace string) error {
	var multi bool
	var org string
	err := q.QueryRowContext(ctx, `SELECT `+multiTenantSQL+`,org_id FROM drive_workspaces WHERE id=?`, workspace).Scan(&multi, &org)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if multi {
		return lockOrgQuota(ctx, q, org)
	}
	return lockWorkspaceQuota(ctx, q, workspace)
}

// quotaFits returns ErrQuota unless workspace can take extra more bytes. Single-tenant: the
// workspace quota. Multi-tenant: the org pool, only when adds (a move or handover inside one
// org adds nothing to it) and extra > 0; the per-workspace quota is not enforced there.
//
// When commit is true on PostgreSQL and extra > 0, admission takes a transaction-scoped
// advisory lock for the quota scope before reading usage so READ COMMITTED writers see every
// previously committed write with zero overshoot. READ COMMITTED commits also perform an
// in-place HOT fence update on the scope row so any concurrent SERIALIZABLE writer that began
// earlier observes SQLSTATE 40001 on its FOR SHARE read and retries with a fresh snapshot.
func quotaFits(ctx context.Context, q execQueryer, workspace string, extra int64, adds, pg, readCommitted, commit bool) error {
	var multi bool
	var org string
	if err := q.QueryRowContext(ctx, `SELECT `+multiTenantSQL+`,org_id FROM drive_workspaces WHERE id=?`, workspace).Scan(&multi, &org); err != nil {
		return err
	}
	if !multi {
		lock := pg && commit && extra > 0
		if lock {
			if err := lockWorkspaceQuota(ctx, q, workspace); err != nil {
				return err
			}
		}
		forShare := ""
		if lock {
			forShare = " FOR SHARE"
		}
		var used, quota int64
		if err := q.QueryRowContext(ctx, `SELECT quota,COALESCE((`+usedBytes+`),0) FROM drive_workspaces WHERE id=?`+forShare, workspace, workspace).Scan(&quota, &used); err != nil {
			return err
		}
		if used > quota || extra > quota-used {
			return ErrQuota
		}
		if lock && readCommitted {
			if _, err := q.ExecContext(ctx, `UPDATE drive_workspaces SET quota=quota WHERE id=?`, workspace); err != nil {
				return err
			}
		}
		return nil
	}
	if !adds || extra <= 0 {
		return nil
	}
	return poolFits(ctx, q, org, extra, pg, readCommitted, commit)
}

type execQueryer interface {
	queryer
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// poolFits admits extra > 0 more bytes for org only within the last ceiling KyIdentity gave,
// for grantOutage past its expiry at most; database time decides. For answerWait after a report
// is frozen its snapshot is the limit. An answer replaces the ceiling at once, a lower one or
// none (unknown_org) included. ErrPoolRefreshing means KyIdentity has not answered, or not for
// too long, or only a report from before an outage that just ended, or with an expiry that only
// a clock set back explains; an answer that leaves no room is ErrQuota, and so is a stale org's
// expired grant, because KyIdentity did answer. In an outage a full ceiling is ErrQuota too,
// after a short ErrPoolRefreshing around each new report: until it is frozen and for answerWait.
//
// When commit is true on PostgreSQL, poolFits acquires the org's transaction-scoped quota
// advisory lock before reading drive_orgs (FOR SHARE) and orgBytes. In READ COMMITTED, the
// post-lock query sees every previously committed write for exact admission with zero
// cross-org contention. A write past half the grant marks report_due=1; other READ COMMITTED
// commits touch report_due in place (HOT update) so any concurrent SERIALIZABLE writer that
// started earlier aborts on FOR SHARE and retries with a fresh snapshot.
func poolFits(ctx context.Context, q execQueryer, org string, extra int64, pg, readCommitted, commit bool) error {
	if extra <= 0 {
		return nil
	}
	lock := pg && commit
	if lock {
		if err := lockOrgQuota(ctx, q, org); err != nil {
			return err
		}
	}
	var seeded, inflight, due, stale bool
	var ceiling sql.NullInt64
	var expires, reported, sent, now int64
	forShare := ""
	if lock {
		forShare = " FOR SHARE"
	}
	err := q.QueryRowContext(ctx, `SELECT seeded=1,grant_ceiling,grant_expires,report_inflight=1,report_used,report_sent,report_due=1,report_stale>0,unixepoch() FROM drive_orgs WHERE id=?`+forShare, org).Scan(&seeded, &ceiling, &expires, &inflight, &reported, &sent, &due, &stale, &now)
	if err != nil {
		return err
	}
	if seeded { // the staff org holds no customer content and has no pool
		return nil
	}
	if ceiling.Valid && expires == 0 { // answered unknown_org: refused, however long ago
		return ErrGrantMissing
	}
	if !ceiling.Valid && !inflight {
		if stale { // not reported until an operator acts
			return ErrGrantMissing
		}
		return ErrPoolPending // the next pass reports it
	}
	if expires > now+grantAhead { // the database clock was set back: no telling how old it is
		return ErrPoolRefreshing
	}
	if stale && expires <= now {
		return ErrGrantExpired
	}
	if !ceiling.Valid || expires+grantOutage <= now {
		return ErrPoolRefreshing
	}
	budget := ceiling.Int64
	waiting := inflight && now-sent < answerWait
	if waiting {
		budget = min(budget, reported)
	}
	var used int64
	if err := q.QueryRowContext(ctx, orgBytes, org).Scan(&used); err != nil {
		return err
	}
	if extra > budget-used {
		if waiting && extra <= ceiling.Int64-used {
			return ErrPoolRefreshing
		}
		// Past its expiry with a new report due or just sent, the ceiling answers a report from
		// before an outage and does not speak for what was stored since: wait for the next answer.
		// While the outage lasts that wait ends answerWait after the report is frozen.
		if expires <= now && (waiting || due && !inflight) {
			return ErrPoolRefreshing
		}
		return ErrGrantExhausted
	}
	if !commit {
		return nil
	}
	if grant := ceiling.Int64 - reported; !due && used+extra-reported >= (grant+1)/2 {
		_, err = q.ExecContext(ctx, `UPDATE drive_orgs SET report_due=1 WHERE id=? AND report_due=0`, org)
	} else if lock && readCommitted {
		_, err = q.ExecContext(ctx, `UPDATE drive_orgs SET report_due=report_due WHERE id=?`, org)
	}
	return err
}

// PoolReport is one frozen report. An unanswered one is sent again unchanged: same sequence,
// bytes and send time, so KyIdentity treats it as a replay.
type PoolReport struct {
	suitedir.StorageReport
	Sent int64
}

// orgUsageJoin is orgBytes for many orgs at once, as the columns u.bytes and v.bytes (NULL for
// none) of drive_orgs o: one grouped pass over the usage buckets and pending checkpoints
// instead of one lookup per org. in, when not empty, is a placeholder list the grouped reads
// are limited to; its arguments come twice, before the query's own.
func orgUsageJoin(in string) string {
	usage, checkpoints := "", ""
	if in != "" {
		usage, checkpoints = ` WHERE org_id IN (`+in+`)`, ` AND b.org_id IN (`+in+`)`
	}
	return ` LEFT JOIN (SELECT org_id,SUM(bytes) AS bytes FROM drive_org_usage_buckets` + usage + ` GROUP BY org_id) u ON u.org_id=o.id` +
		` LEFT JOIN (SELECT b.org_id,SUM(x.checkpoint_size) AS bytes FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE x.checkpoint_digest IS NULL AND x.checkpoint_until>unixepoch()` + checkpoints + ` GROUP BY b.org_id) v ON v.org_id=o.id`
}

// orgUsageJoined is orgBytes of o over orgUsageJoin.
const orgUsageJoined = `COALESCE(u.bytes,0)+COALESCE(v.bytes,0)`

// reportPage is the most reports one BeginReports call freezes (the contract's batch).
const reportPage = 500

// pageAttempts is the most pages one BeginReports call tries: enough for a whole batch when
// every page freezes, and a bound on the call when they time out.
const pageAttempts = reportPage / freezePage

// grantLasts reports that a grant with left seconds to its expiry needs no renewal yet. One
// that expires too far ahead (grantAhead) needs it: until then it admits nothing.
func grantLasts(left int64) bool { return left > GrantTTL/2 && left <= grantAhead }

// freezePage is the most orgs one freezeReports transaction locks: its quota locks are entries
// in PostgreSQL's shared lock table, and each org's writers wait while the page holds them.
const freezePage = 100

// pageWait is the deadline of one page's transaction: it takes no lock it would wait for, but
// a statement can still wait (a table lock, say) while it holds the page's quota locks, and
// it runs in milliseconds. busyWait is the deadline of one busy org's own freeze, and
// busyBudget of every such freeze in one BeginReports call together; past it a busy org is
// left for the next pass untried. Each is a context deadline, so it bounds the whole
// transaction, every lock wait in it included.
const (
	pageWait   = time.Second
	busyWait   = 2 * time.Second
	busyBudget = 5 * time.Second
)

// BusyOrgs are orgs whose report could not be frozen in time (busyWait, busyBudget). Nothing
// of theirs changed: each stays due or unanswered and is tried again on the next pass.
// BeginReports joins it into its error, apart from failed orgs.
type BusyOrgs []string

func (b BusyOrgs) Error() string {
	return "drive: orgs busy, reported on a later pass: " + strings.Join(b, ", ")
}

// errOrgBusy is a freeze that ran out of its time (its deadline, or SQLSTATE 55P03): nothing
// was taken.
var errOrgBusy = errors.New("drive: org busy")

// BeginReports freezes up to 500 reports (the contract's batch): every unanswered one, and,
// for orgs not fenced by a stale answer, each one due (report_due) or, when full, each whose
// drive bytes changed, that has no grant, or whose grant has less than half its life left (grantLasts).
// The candidates are read in one query, and each page of up to freezePage freezes in one
// transaction (freezeReports) that takes no lock it would wait for and ends within pageWait:
// an org a writer holds is left to freezeReport afterwards, in its own transaction that ends
// within busyWait, and all of those within busyBudget for the call. A page that fails whole,
// or runs out of time, is frozen an org at a time the same way, so one org that cannot be
// reported never starves the rest. A call tries at most pageAttempts (five) pages, so it ends
// within five pageWait plus busyBudget, and a cancelled ctx ends it as a cancellation, never as
// busy orgs. Reports come in org ID order after after. next is the last org the call tried
// (after itself when the candidates could not be read), or "" when it tried every candidate: a
// caller pages with it, and when a call stops at its page cap the caller's next pass begins
// after next, so the orgs past it get their turn. A busy org left behind is tried when a pass
// comes round to it again. Staff and deleted orgs are never reported. An org that fails is
// skipped and its error returned with the reports; busy orgs still waiting are returned as
// BusyOrgs in the error.
func (s *Store) BeginReports(ctx context.Context, full bool, after string) ([]PoolReport, string, error) {
	if !s.Multi() {
		return nil, "", ErrNotFound
	}
	const candidates = `SELECT o.id FROM drive_orgs o`
	const live = ` WHERE o.seeded=0 AND o.status<>'deleted' AND o.report_stale=0 AND o.id>? AND `
	const due = `o.report_inflight=1 OR o.report_due=1`
	query, args := candidates+live+`(`+due+`) ORDER BY o.id`, []any{after}
	if full {
		// Batch the idle reconciliation reads; only candidates need a transaction.
		query = candidates + orgUsageJoin("") + live + `(CASE WHEN ` + due + ` OR o.grant_ceiling IS NULL OR o.grant_expires-unixepoch()<=? OR o.grant_expires-unixepoch()>? THEN true ELSE ` + orgUsageJoined + `<>o.report_used END) ORDER BY o.id`
		args = append(args, GrantTTL/2, grantAhead)
	}
	orgs, err := column(ctx, s.db, query, args...)
	if err != nil && full && ctx.Err() == nil {
		// One unreadable sum must not keep the other orgs from renewing.
		orgs, err = column(ctx, s.db, candidates+live+`true ORDER BY o.id`, after)
	}
	if err != nil {
		return nil, after, err // nothing tried: page after the same org again
	}
	var out []PoolReport
	var errs []error
	var busy BusyOrgs
	var next string
	deadline := time.Now().Add(busyBudget)
	one := func(org string) {
		wait := min(busyWait, time.Until(deadline))
		if wait <= 0 {
			busy = append(busy, org) // the call's budget is spent: the next pass tries it
			return
		}
		r, ok, err := s.freezeReport(ctx, org, wait)
		switch {
		case ctx.Err() != nil:
			// Cancelled: reported once below, not as this org's failure or as busy.
		case errors.Is(err, errOrgBusy):
			busy = append(busy, org)
		case err != nil:
			errs = append(errs, fmt.Errorf("org %s: %w", org, err))
		case ok:
			out = append(out, r)
		}
	}
	for pages := 0; len(orgs) > 0 && len(out) < reportPage && pages < pageAttempts && ctx.Err() == nil; pages++ {
		page := orgs[:min(len(orgs), freezePage, reportPage-len(out))]
		orgs, next = orgs[len(page):], page[len(page)-1]
		pageCtx, cancel := context.WithTimeout(ctx, pageWait)
		reports, failed, held, err := s.freezeReports(pageCtx, page)
		cancel()
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			// One org that cannot be read, or a page out of time, must not starve the others:
			// freeze the page an org at a time; each org's error is returned beside every
			// report frozen. A page that committed as its deadline passed is safe to repeat:
			// its reports are unanswered, so freezeReport returns them unchanged.
			reports, failed, held = nil, nil, page
		}
		out = append(out, reports...)
		errs = append(errs, failed...)
		// Each in its own transaction, holding no other org's locks while it waits.
		for _, org := range held {
			if len(out) == reportPage || ctx.Err() != nil {
				break
			}
			one(org)
		}
	}
	if len(orgs) == 0 {
		next = "" // every candidate tried
	}
	slices.SortFunc(out, func(a, b PoolReport) int { return strings.Compare(a.OrgID, b.OrgID) })
	if len(busy) > 0 {
		errs = append(errs, busy)
	}
	if err := ctx.Err(); err != nil {
		errs = append(errs, err)
	}
	return out, next, errors.Join(errs...)
}

// freezeReports is freezeReport for a page of orgs in one transaction: an unanswered report
// is returned unchanged, and an org that needs one has a new report frozen. On PostgreSQL it
// runs READ COMMITTED and never waits: it tries each org's quota advisory lock, locks the
// drive_orgs rows of those it got FOR UPDATE SKIP LOCKED, and reads their bytes in a later
// statement, so each frozen org's in-flight quota writer has committed. An org whose lock or
// row another transaction holds is returned in held, untouched, for freezeReport. An org that
// cannot be reported is returned in failed; err fails the page whole.
func (s *Store) freezeReports(ctx context.Context, orgs []string) (out []PoolReport, failed []error, held []string, err error) {
	err = s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		out, failed, held = nil, nil, nil
		locked, forUpdate := orgs, ""
		if s.pg {
			// The deadline alone ends the wait client-side: pgx then cancels the statement and
			// closes the connection, which database/sql discards, and the server rolls back and
			// releases the page's locks. freezeTimeouts has the server stop by itself too.
			if err := s.freezeTimeouts(ctx, tx, pageWait); err != nil {
				return err
			}
			// The page's own IDs, materialized, so the lock is tried for them and nothing else.
			values := `(CAST(? AS TEXT))` + strings.Repeat(`,(CAST(? AS TEXT))`, len(orgs)-1)
			var err error
			if locked, err = column(ctx, tx, `WITH page(id) AS MATERIALIZED (VALUES `+values+`) SELECT id FROM page WHERE pg_try_advisory_xact_lock(hashtextextended('kydrive quota org '||id,0)) ORDER BY id`, anys(orgs)...); err != nil {
				return err
			}
			forUpdate = " FOR UPDATE SKIP LOCKED"
		}
		type state struct {
			r                            PoolReport
			live, inflight, due, nogrant bool
			left, now                    int64
		}
		var states []state
		seen := map[string]bool{}
		if len(locked) > 0 {
			in := `?` + strings.Repeat(`,?`, len(locked)-1)
			rows, err := tx.QueryContext(ctx, `SELECT id,seeded=0 AND status<>'deleted' AND report_stale=0,report_seq,report_used,report_want,report_sent,report_inflight=1,report_due=1,grant_ceiling IS NULL,grant_expires-unixepoch(),unixepoch() FROM drive_orgs WHERE id IN (`+in+`) ORDER BY id`+forUpdate, anys(locked)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var o state
				if err := rows.Scan(&o.r.OrgID, &o.live, &o.r.Seq, &o.r.UsedBytes, &o.r.WantBytes, &o.r.Sent, &o.inflight, &o.due, &o.nogrant, &o.left, &o.now); err != nil {
					rows.Close()
					return err
				}
				seen[o.r.OrgID] = true
				if o.live {
					states = append(states, o)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		// Rows are never deleted (a purged org keeps its tombstone), so an org not read was held.
		for _, org := range orgs {
			if !seen[org] {
				held = append(held, org)
			}
		}
		var frozen []string
		for _, o := range states {
			frozen = append(frozen, o.r.OrgID)
		}
		used := map[string]int64{}
		if len(frozen) > 0 {
			in := `?` + strings.Repeat(`,?`, len(frozen)-1)
			ids := anys(frozen)
			rows, err := tx.QueryContext(ctx, `SELECT o.id,`+orgUsageJoined+` FROM drive_orgs o`+orgUsageJoin(in)+` WHERE o.id IN (`+in+`)`, slices.Concat(ids, ids, ids)...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var org string
				var bytes int64
				if err := rows.Scan(&org, &bytes); err != nil {
					rows.Close()
					return err
				}
				used[org] = bytes
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		var values []string
		var args []any
		for _, o := range states {
			r := o.r
			if o.inflight {
				out = append(out, r)
				continue
			}
			u := used[r.OrgID]
			if !o.due && u == r.UsedBytes && !o.nogrant && grantLasts(o.left) {
				continue
			}
			if u > maxReportBytes || r.Seq == 1<<63-1 {
				failed = append(failed, fmt.Errorf("org %s: drive: org %s cannot be reported", r.OrgID, r.OrgID))
				continue
			}
			r.WantBytes = min(max(reportWant, 2*(u-r.UsedBytes)), maxReportBytes)
			r.UsedBytes, r.Sent = u, o.now
			r.Seq++
			values = append(values, `(CAST(? AS TEXT),CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT),CAST(? AS BIGINT))`)
			args = append(args, r.OrgID, r.Seq, r.UsedBytes, r.WantBytes, r.Sent)
			out = append(out, r)
		}
		if len(values) == 0 {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET report_seq=v.column2,report_used=v.column3,report_want=v.column4,report_sent=v.column5,report_inflight=1,report_due=0 FROM (VALUES `+strings.Join(values, ",")+`) AS v WHERE drive_orgs.id=v.column1`, args...)
		return err
	})
	return out, failed, held, err
}

// txGrace is how far past a freeze's own deadline the server ends its transaction by itself
// (transaction_timeout): long enough that the client's deadline, which the caller relies on,
// comes first.
const txGrace = 500 * time.Millisecond

// freezeTimeouts bounds a freeze transaction on the server too, as its first statement, for
// when the client's cancel never arrives (a lost cancel request, a pooler that drops it):
//   - lock_timeout ends any one lock wait at wait (0 would be no limit, so never under 1 ms);
//   - on PostgreSQL 17 and later (txTimeout), transaction_timeout ends the whole transaction
//     txGrace after wait: every statement, lock wait and deferred trigger, the work COMMIT does
//     included. The server then ends the session and rolls back, and every lock goes.
//
// Both are local to the transaction (set_config's is_local, as SET LOCAL), so they end with it
// and never reach another client through PgBouncer in transaction mode.
//
// What they do not cover: a commit whose record is written is not undone by any timeout or
// cancel, so a commit waiting for a synchronous replica stays committed on the primary (that
// is safe here: a frozen report is unanswered, and the next call returns it unchanged); time
// before the transaction (connecting, waiting for a pool connection) is the context's alone;
// and below PostgreSQL 17 a long statement or commit is bounded only by the deadline's cancel.
func (s *Store) freezeTimeouts(ctx context.Context, tx *sql.Tx, wait time.Duration) error {
	q, args := `SELECT set_config('lock_timeout',?,true)`, []any{strconv.FormatInt(max(wait.Milliseconds(), 1), 10)}
	if s.txTimeout {
		q, args = q+`,set_config('transaction_timeout',?,true)`, append(args, strconv.FormatInt((wait+txGrace).Milliseconds(), 10))
	}
	_, err := tx.ExecContext(ctx, q, args...)
	return err
}

func anys(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// freezeReport returns org's unanswered report, or freezes a new one when it needs one.
// On PostgreSQL it runs READ COMMITTED, acquiring the org's quota advisory lock before
// locking drive_orgs FOR UPDATE (matching poolFits's lock order) so it waits for any
// in-flight quota writer to commit before reading orgBytes. Its transaction ends within wait
// (a context deadline over every statement and lock wait; lock_timeout too, so the server
// stops waiting by itself), and it returns errOrgBusy, having changed nothing, when that runs
// out. A cancelled parent stays a cancellation.
func (s *Store) freezeReport(parent context.Context, org string, wait time.Duration) (r PoolReport, ok bool, err error) {
	ctx, cancel := context.WithTimeout(parent, wait)
	defer cancel()
	err = s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		r, ok = PoolReport{}, false
		var inflight, due, nogrant bool
		var left, now int64
		r.OrgID = org
		forUpdate := ""
		if s.pg {
			if err := s.freezeTimeouts(ctx, tx, wait); err != nil {
				return err
			}
			if err := lockOrgQuota(ctx, tx, org); err != nil {
				return err
			}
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
		if !due && used == r.UsedBytes && !nogrant && grantLasts(left) {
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
	if err != nil && parent.Err() == nil && (ctx.Err() != nil || strings.Contains(err.Error(), "(SQLSTATE 55P03)") || strings.Contains(err.Error(), "(SQLSTATE 25P04)")) {
		return PoolReport{}, false, errOrgBusy
	}
	return r, ok, err
}

// ErrStaleReport is a stale answer: KyIdentity holds a higher sequence (a restored database).
// The org keeps its grant until it expires (this is an answer, so no grantOutage) and is not
// reported again until an operator runs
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
				// An answer to a report older than its ttl (an outage just ended), or sent in what is
				// now the future (the clock was set back), is due again at once.
				_, err = tx.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=CASE WHEN report_used<=?1 AND ?1-report_used<=report_want THEN ?1 END,grant_expires=CASE WHEN report_used<=?1 AND ?1-report_used<=report_want THEN report_sent+?2 ELSE 0 END,report_inflight=0,report_due=CASE WHEN report_used<=?1 AND ?1-report_used<=report_want AND report_sent+?2>unixepoch() AND report_sent<=unixepoch()+?5 THEN report_due ELSE 1 END WHERE id=?3 AND seeded=0 AND report_inflight=1 AND report_seq=?4`, r.CeilingBytes, r.TTLSeconds, r.OrgID, r.Seq, slackSeconds)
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
				// Ceiling 0 without an expiry records the refusal: NULL is an org without an answer.
				_, err = tx.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=0,grant_expires=0,report_inflight=0 WHERE id=? AND seeded=0 AND report_inflight=1`, r.OrgID)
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

// AdvanceReportSeqs is AdvanceReportSeq for every org after a restore, without asking KyIdentity for
// its numbers: each moves to now in milliseconds, or stays if it is past that. Nobody reports from
// such a number but a server restored before, so it is past the one KyIdentity holds. Only while no
// other server runs: one that still counts from the old number would be refused.
func (s *Store) AdvanceReportSeqs(ctx context.Context) (orgs int64, err error) {
	if !s.Multi() {
		return 0, ErrNotFound
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		orgs = 0
		if orgs, err = advanceReportSeqs(ctx, tx, s.nowTime()); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,NULL)`, uuid.NewString(), "system:operator-cli", "platform.storage_seq_advanced", "all="+strconv.FormatInt(orgs, 10), now())
		return err
	})
	return orgs, err
}

func advanceReportSeqs(ctx context.Context, tx *sql.Tx, at time.Time) (int64, error) {
	past := at.UnixMilli()
	return rowsAffected(tx.ExecContext(ctx, `UPDATE drive_orgs SET report_seq=CASE WHEN report_seq>=? AND report_seq>=report_stale THEN report_seq WHEN report_stale>=? THEN report_stale ELSE ? END,
report_stale=0,report_inflight=0,grant_ceiling=NULL,grant_expires=0,report_due=1 WHERE seeded=0 AND status<>'deleted'`, past, past, past))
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
