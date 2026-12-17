package drive

import (
	"context"
	"database/sql"
	"errors"
	"hash/fnv"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The divergence self-check (rollback protection spec §6.2) is advisory. KyDrive holds no member
// keys, so it checks only public data: for each vault, the feed witness's checkpoint of every
// feed epoch KyDrive holds against KyDrive's own head of that epoch, and whether the witness
// knows an epoch after KyDrive's current one. It cannot check signatures, entry content or
// anything only members decrypt, and cannot detect a malicious KyDrive (which can lie to itself)
// or a malicious witness: the witness API signs heads, not absence, so a witness that answers
// "unknown log" is believed. Client refusal stays the control.
//
// A restart may skip up to vault.MaxFeedEpochSkip epochs, so a KyDrive restored to epoch E after
// the witness moved to E+k (k ≤ 64) shows a matching E and a missing E+1. The witness cannot list
// a vault's epochs, so the check probes the whole window E+1..E+64: every sweep for a fenced vault
// (a restore reset fences them all, and they are where a rollback is likeliest), and for every
// other vault once per vaultWindowRotation sweeps (a day at the job's 10-minute tick), within a
// probe budget per sweep. E+1 is probed every sweep for every vault.
//
// The witness is read before KyDrive's state is read again. KyDrive commits a link before any
// device forwards its receipt, so a witness head past KyDrive's is never a race; a vault whose
// epoch moved during its check is skipped until the next sweep.
//
// Results leave only as the four series the spec approves (divergent, restore marked, check
// errors, completion time), kept in drive_vault_selfcheck for the fleet monitor's scrape role
// (docs/fleet-monitor/kydrive-vault-selfcheck.sql), never a vault, org, log or head.

const (
	// VaultEpochAlert is the epoch count in one vault that pages the operator (spec §5.3).
	VaultEpochAlert = 32
	// VaultFencedAlert is how long a restored vault's feed may stay fenced (no restart or
	// confirmation) before it is alert-worthy.
	VaultFencedAlert = 24 * time.Hour

	// VaultWindowBudget is how many future-epoch probes (beyond E+1) one sweep may make.
	VaultWindowBudget = 16384
	// vaultWindowRotation is how many sweeps an unfenced vault waits between window probes.
	vaultWindowRotation = 144

	selfCheckPage        = 200
	selfCheckParallelism = 8
)

// Self-check sweep states, as drive_vault_selfcheck.status records them.
const (
	SelfCheckOK         = "ok"          // the sweep completed
	SelfCheckNotChecked = "not_checked" // no witness URL: the witness was not polled
	SelfCheckTimeout    = "timeout"     // the sweep passed its deadline
	SelfCheckFailed     = "failed"      // a database read failed
)

// WitnessFetch reads the feed witness's current checkpoint of a log: vault.ErrMissing for a log
// it does not know, any other error for a failed poll.
type WitnessFetch func(ctx context.Context, log string) (vault.Checkpoint, error)

// VaultSelfCheckInput is one sweep's configuration.
type VaultSelfCheckInput struct {
	Fetch   WitnessFetch
	Witness *hybridsig.PublicKey
	// Sweep numbers the sweep, which picks the unfenced vaults whose window it probes.
	Sweep uint64
	// WindowBudget caps future-epoch probes (VaultWindowBudget when 0).
	WindowBudget int64
}

// VaultSelfCheck is one sweep's result. Nothing in it names a vault.
type VaultSelfCheck struct {
	Status        string
	Divergent     int64 // the witness disagrees with KyDrive's feed, or knows a later epoch
	RestoreMarked int64 // a checkpoint carries a restored_ms newer than the vault recorded
	CheckErrors   int64 // a poll failed, a checkpoint did not verify, or a read failed
	CompletedMS   int64 // when the sweep completed (Unix ms); 0 unless Status is ok
	Duration      time.Duration

	// Boolean operator signals, logged as count-free ALERT lines and never stored or exported.
	FencedStale     bool // a restored feed has stayed fenced for over VaultFencedAlert
	EpochsHigh      bool // a vault has reached VaultEpochAlert epochs
	WindowsDeferred bool // the probe budget ran out before every due window was probed
}

// vaultSelfCheckSchema is drive schema 56: the last sweep, one row the job alone writes (the
// elected worker), read by the fleet monitor's scrape role. completed_ms and the three counts are
// the last completed sweep's; status, checked_ms and duration_ms the last attempt's. The partial
// index serves the fenced-feed alert.
const vaultSelfCheckSchema = `
CREATE TABLE drive_vault_selfcheck (
 id BIGINT PRIMARY KEY CHECK(id=1),
 status TEXT NOT NULL, checked_ms BIGINT NOT NULL, duration_ms BIGINT NOT NULL,
 completed_ms BIGINT NOT NULL DEFAULT 0, divergent BIGINT NOT NULL DEFAULT 0,
 restore_marked BIGINT NOT NULL DEFAULT 0, check_errors BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX drive_vaults_feed_fenced ON drive_vaults(feed_restored) WHERE feed_restored<>0;
`

// CheckVaultFeeds runs one sweep against the witness until ctx ends. A sweep cut short by ctx
// reports SelfCheckTimeout with the error; a failed database read, SelfCheckFailed.
func (s *Store) CheckVaultFeeds(ctx context.Context, in VaultSelfCheckInput) (out VaultSelfCheck, err error) {
	start := time.Now()
	out.Status = SelfCheckFailed
	defer func() { out.Duration = time.Since(start) }()
	if err := s.vaultSelfCheckSignals(ctx, &out); err != nil {
		return s.cutShort(ctx, out, err)
	}
	budget := in.WindowBudget
	if budget <= 0 {
		budget = VaultWindowBudget
	}
	var left atomic.Int64
	left.Store(budget)
	var mu sync.Mutex
	var afterOrg, afterID string
	for {
		page, err := s.vaultPage(ctx, afterOrg, afterID)
		if err != nil {
			return s.cutShort(ctx, out, err)
		}
		// A random order each sweep, so a budget that runs out defers different vaults each time.
		order := rand.Perm(len(page))
		sem := make(chan struct{}, selfCheckParallelism)
		var wg sync.WaitGroup
		for _, i := range order {
			v := page[i]
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				r, err := s.checkVaultFeed(ctx, v[0], v[1], in, &left)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err != nil:
					out.CheckErrors++
					return
				case r.skipped:
					return
				}
				out.Divergent += b2i(r.divergent)
				out.RestoreMarked += b2i(r.marked)
				out.WindowsDeferred = out.WindowsDeferred || r.deferred
			})
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return s.cutShort(ctx, out, err)
		}
		if len(page) < selfCheckPage {
			break
		}
		afterOrg, afterID = page[len(page)-1][0], page[len(page)-1][1]
	}
	out.Status, out.CompletedMS = SelfCheckOK, s.nowTime().UnixMilli()
	return out, nil
}

func (s *Store) cutShort(ctx context.Context, out VaultSelfCheck, err error) (VaultSelfCheck, error) {
	if ctx.Err() != nil {
		out.Status = SelfCheckTimeout
	}
	return out, err
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// vaultSelfCheckSignals reads the two boolean operator signals, each one indexed probe.
func (s *Store) vaultSelfCheckSignals(ctx context.Context, out *VaultSelfCheck) error {
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vaults WHERE feed_restored<>0 AND feed_restored<?)`,
		s.nowTime().Add(-VaultFencedAlert).UnixMilli()).Scan(&out.FencedStale); err != nil {
		return err
	}
	return s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vault_feed WHERE kind='restart' AND epoch>=?)`,
		VaultEpochAlert).Scan(&out.EpochsHigh)
}

// RecordVaultSelfCheck stores a sweep's outcome for the fleet monitor. Only a completed sweep
// moves completed_ms and the counts; any other keeps the last completed one's, so the monitor's
// stale-sweep alert fires while sweeps fail, time out or cannot poll the witness.
func (s *Store) RecordVaultSelfCheck(ctx context.Context, c VaultSelfCheck) error {
	now := s.nowTime().UnixMilli()
	if c.Status == SelfCheckOK {
		_, err := s.db.ExecContext(ctx, `INSERT INTO drive_vault_selfcheck(id,status,checked_ms,duration_ms,completed_ms,divergent,restore_marked,check_errors)
VALUES(1,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET status=excluded.status,checked_ms=excluded.checked_ms,duration_ms=excluded.duration_ms,
completed_ms=excluded.completed_ms,divergent=excluded.divergent,restore_marked=excluded.restore_marked,check_errors=excluded.check_errors`,
			c.Status, now, c.Duration.Milliseconds(), c.CompletedMS, c.Divergent, c.RestoreMarked, c.CheckErrors)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO drive_vault_selfcheck(id,status,checked_ms,duration_ms) VALUES(1,?,?,?)
ON CONFLICT(id) DO UPDATE SET status=excluded.status,checked_ms=excluded.checked_ms,duration_ms=excluded.duration_ms`,
		c.Status, now, c.Duration.Milliseconds())
	return err
}

// vaultPage is the next page of vaults after (org, id), as (org, id) pairs.
func (s *Store) vaultPage(ctx context.Context, org, id string) ([][2]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT org_id,id FROM drive_vaults WHERE org_id>? OR (org_id=? AND id>?) ORDER BY org_id,id LIMIT ?`,
		org, org, id, selfCheckPage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var v [2]string
		if err := rows.Scan(&v[0], &v[1]); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// feedState is what the self-check reads of one vault's feed.
type feedState struct {
	membership      string
	epoch           int64
	head            vault.Head
	witnessRestored int64
	fenced          bool
	restarts        map[string]vault.FeedRestart // by From's log: the epoch each restart left
}

func (s *Store) vaultFeedState(ctx context.Context, org, id string) (feedState, error) {
	var st feedState
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		st = feedState{restarts: map[string]vault.FeedRestart{}}
		var err error
		if st.head, st.epoch, st.membership, err = vaultFeedHead(ctx, tx, org, id); err != nil {
			return err
		}
		var fenced int64
		if err := tx.QueryRowContext(ctx, `SELECT witness_restored,feed_restored FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&st.witnessRestored, &fenced); err != nil {
			return err
		}
		st.fenced = fenced != 0
		rows, err := tx.QueryContext(ctx, `SELECT body FROM drive_vault_feed WHERE org_id=? AND vault_id=? AND kind='restart'`, org, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				return err
			}
			e, err := decodeFeedEntry("restart", body)
			if err != nil {
				return err
			}
			st.restarts[e.Restart.From.Log] = *e.Restart
		}
		return rows.Err()
	})
	return st, err
}

type feedVerdict struct{ divergent, marked, skipped, deferred bool }

// errCheckpoint is a checkpoint that did not verify under the witness key, or names another log.
var errCheckpoint = errors.New("witness checkpoint did not verify")

// windowDue reports whether this sweep probes the vault's whole future window.
func windowDue(org, id string, fenced bool, sweep uint64) bool {
	if fenced {
		return true
	}
	h := fnv.New64a()
	h.Write([]byte(org + "\x00" + id))
	return h.Sum64()%vaultWindowRotation == sweep%vaultWindowRotation
}

// checkVaultFeed compares one vault's feed with the witness (spec §6.2).
func (s *Store) checkVaultFeed(ctx context.Context, org, id string, in VaultSelfCheckInput, budget *atomic.Int64) (feedVerdict, error) {
	before, err := s.vaultFeedState(ctx, org, id)
	if err != nil {
		return feedVerdict{}, err
	}
	var v feedVerdict
	seen := map[string]*vault.Checkpoint{} // nil: the witness does not know the log
	ask := func(log string) (*vault.Checkpoint, error) {
		cp, err := in.Fetch(ctx, log)
		if errors.Is(err, vault.ErrMissing) {
			seen[log] = nil
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if cp.Head.Log != log || vault.VerifyCheckpoint(in.Witness, cp, cp.Head, s.nowTime()) != nil {
			return nil, errCheckpoint
		}
		seen[log] = &cp
		return &cp, nil
	}
	logs := []string{vault.FeedLog(before.membership, before.epoch)}
	for log := range before.restarts {
		logs = append(logs, log)
	}
	for _, log := range logs {
		if _, err := ask(log); err != nil {
			return feedVerdict{}, err
		}
	}
	// The epochs after KyDrive's: E+1 always, the rest of the restart cap's window when due.
	last := min(before.epoch+1, vault.MaxFeedEpochs-1)
	if windowDue(org, id, before.fenced, in.Sweep) {
		want := min(before.epoch+vault.MaxFeedEpochSkip, vault.MaxFeedEpochs-1) - last
		if want > 0 && budget.Add(-want) >= 0 {
			last += want
		} else if want > 0 {
			v.deferred = true
		}
	}
	later := false
	for e := before.epoch + 1; e <= last && !later; e++ {
		cp, err := ask(vault.FeedLog(before.membership, e))
		if err != nil {
			return feedVerdict{}, err
		}
		later = cp != nil
	}
	st, err := s.vaultFeedState(ctx, org, id)
	if err != nil {
		return feedVerdict{}, err
	}
	if st.epoch != before.epoch || len(st.restarts) != len(before.restarts) {
		return feedVerdict{skipped: true}, nil
	}
	for _, cp := range seen {
		if cp != nil && cp.RestoredMS > st.witnessRestored {
			v.marked = true
		}
	}
	// The witness knows a later epoch: KyDrive was restored to before a restart.
	if later {
		v.divergent = true
		return v, nil
	}
	for e := int64(0); e <= st.epoch; e++ {
		log := vault.FeedLog(st.membership, e)
		cp, asked := seen[log]
		if !asked {
			continue // an epoch KyDrive never held: a restart skipped it as lost whole
		}
		top, upper := st.head, st.head
		if e < st.epoch {
			r, ok := st.restarts[log]
			if !ok {
				return feedVerdict{skipped: true}, nil
			}
			top, upper = r.From, r.Lost
		}
		if cp == nil {
			// The current epoch may not be forwarded yet. A past one was: its restart needed a
			// fresh checkpoint of it, so a witness that forgot it disagrees.
			if e < st.epoch {
				v.divergent = true
			}
			continue
		}
		agrees, err := s.feedAgrees(ctx, org, id, st.membership, e, cp.Head, top, upper)
		if err != nil {
			return feedVerdict{}, err
		}
		if !agrees {
			v.divergent = true
		}
	}
	return v, nil
}

// feedAgrees reports whether the witness's head of epoch e is consistent with KyDrive: not past
// upper (KyDrive's head, or a restart's acknowledged Lost), and, at or before top (KyDrive's
// own head of the epoch), the very link KyDrive holds at that sequence. Between top and upper
// lies the acknowledged loss, which KyDrive no longer holds.
func (s *Store) feedAgrees(ctx context.Context, org, id, membership string, e int64, w, top, upper vault.Head) (bool, error) {
	switch {
	case w.Sequence > upper.Sequence:
		return false, nil
	case w.Sequence == upper.Sequence:
		return w.Hash == upper.Hash, nil
	case w.Sequence > top.Sequence:
		return true, nil
	case w.Sequence == top.Sequence:
		return w.Hash == top.Hash, nil
	case w.Sequence == 1:
		return w.Hash == vault.FeedLog(membership, e), nil
	}
	var previous, kind, body string
	err := s.db.QueryRowContext(ctx, `SELECT link_previous,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? AND epoch=? AND link_sequence=?`,
		org, id, e, w.Sequence).Scan(&previous, &kind, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	entry, err := decodeFeedEntry(kind, body)
	if err != nil {
		return false, err
	}
	return vault.Link{Sequence: w.Sequence, Previous: previous, Record: entry.Record()}.Hash() == w.Hash, nil
}
