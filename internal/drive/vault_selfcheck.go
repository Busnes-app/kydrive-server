package drive

import (
	"context"
	"database/sql"
	"errors"
	"sync"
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
// a vault's epochs, so the check probes the whole window E+1..E+64. E+1 is probed for every vault
// on every sweep. The rest of the window is granted per sweep to at most WindowsPerSweep vaults,
// oldest probe first (drive_vault_window_probes), fenced vaults before the others: a restore reset
// fences every vault, and that is where a rollback is likeliest. An unfenced vault is due again a
// day after its last window probe. Every fenced vault therefore gets its whole window within
// ceil(fenced/WindowsPerSweep) sweeps. A sweep that did not probe every fenced vault's window, or
// had any check error, records SelfCheckIncomplete, never a completion.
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

	// VaultWindowsPerSweep is how many vaults' whole future window (up to 63 probes each beyond
	// E+1) one sweep may probe: at most about 32,000 requests, well inside the sweep deadline.
	VaultWindowsPerSweep = 512
	// vaultWindowEvery is how long an unfenced vault waits between window probes.
	vaultWindowEvery = 24 * time.Hour

	selfCheckPage        = 200
	selfCheckParallelism = 8
)

// Self-check sweep states, as drive_vault_selfcheck.status records them.
const (
	SelfCheckOK         = "ok"          // every vault checked without error, every fenced vault's window included
	SelfCheckIncomplete = "incomplete"  // every vault was visited, but a check failed or a fenced window was missed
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
	// WindowsPerSweep caps the vaults whose whole window this sweep probes
	// (VaultWindowsPerSweep when 0).
	WindowsPerSweep int
}

// VaultSelfCheck is one sweep's result. Nothing in it names a vault.
type VaultSelfCheck struct {
	Status        string
	Divergent     int64 // the witness disagrees with KyDrive's feed, or knows a later epoch
	RestoreMarked int64 // a checkpoint carries a restored_ms newer than the vault recorded
	CheckErrors   int64 // a poll failed, a checkpoint did not verify, or a read failed
	CompletedMS   int64 // when the sweep completed (Unix ms); 0 unless Status is ok
	Probes        int64 // witness requests the sweep sent
	Duration      time.Duration

	// Boolean operator signals, logged as count-free ALERT lines and never stored or exported.
	FencedStale     bool // a restored feed has stayed fenced for over VaultFencedAlert
	EpochsHigh      bool // a vault has reached VaultEpochAlert epochs
	WindowsDeferred bool // an unfenced vault's due window waits for a later sweep
}

// vaultSelfCheckSchema is drive schema 56: the last sweep, one row the job alone writes (the
// elected worker), read by the fleet monitor's scrape role. The three counts are the last sweep's
// that checked every vault (complete or incomplete), completed_ms the last complete one's; status,
// checked_ms and duration_ms the last attempt's. drive_vault_window_probes keeps when each vault's
// whole window was last probed, for the oldest-first grant; it goes with its vault. The partial
// index serves the fenced-feed alert and the grant.
const vaultSelfCheckSchema = `
CREATE TABLE drive_vault_selfcheck (
 id BIGINT PRIMARY KEY CHECK(id=1),
 status TEXT NOT NULL, checked_ms BIGINT NOT NULL, duration_ms BIGINT NOT NULL,
 completed_ms BIGINT NOT NULL DEFAULT 0, divergent BIGINT NOT NULL DEFAULT 0,
 restore_marked BIGINT NOT NULL DEFAULT 0, check_errors BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE drive_vault_window_probes (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, probed_ms BIGINT NOT NULL,
 PRIMARY KEY(org_id,vault_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_window_probes_time ON drive_vault_window_probes(probed_ms);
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
	plan, err := s.planWindows(ctx, in.WindowsPerSweep)
	if err != nil {
		return s.cutShort(ctx, out, err)
	}
	out.WindowsDeferred = plan.deferred
	var mu sync.Mutex
	coveredFenced := 0
	var afterOrg, afterID string
	for {
		page, err := s.vaultPage(ctx, afterOrg, afterID)
		if err != nil {
			return s.cutShort(ctx, out, err)
		}
		sem := make(chan struct{}, selfCheckParallelism)
		var wg sync.WaitGroup
		for _, v := range page {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				fenced, granted := plan.grants[v]
				r, err := s.checkVaultFeed(ctx, v[0], v[1], in, granted)
				if err == nil && granted && r.covered {
					err = s.recordWindowProbe(ctx, v[0], v[1])
				}
				mu.Lock()
				defer mu.Unlock()
				out.Probes += r.probes
				switch {
				case err != nil:
					out.CheckErrors++
					return
				case r.skipped:
					return
				}
				if fenced && r.covered {
					coveredFenced++
				}
				out.Divergent += b2i(r.divergent)
				out.RestoreMarked += b2i(r.marked)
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
	if coveredFenced < plan.fenced || out.CheckErrors > 0 {
		out.Status = SelfCheckIncomplete
		return out, nil
	}
	out.Status, out.CompletedMS = SelfCheckOK, s.nowTime().UnixMilli()
	return out, nil
}

// windowPlan is one sweep's window grants: each granted vault, with whether it is fenced; how
// many vaults are fenced; and whether a due unfenced vault was left for a later sweep.
type windowPlan struct {
	grants   map[[2]string]bool
	fenced   int
	deferred bool
}

// planWindows grants up to n whole windows, fenced vaults first, then unfenced vaults due (a
// day since their last window probe), each oldest probe first.
func (s *Store) planWindows(ctx context.Context, n int) (windowPlan, error) {
	if n <= 0 {
		n = VaultWindowsPerSweep
	}
	plan := windowPlan{grants: map[[2]string]bool{}}
	due := s.nowTime().Add(-vaultWindowEvery).UnixMilli()
	var candidates int
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN v.feed_restored<>0 THEN 1 ELSE 0 END),0),COUNT(*)
FROM drive_vaults v LEFT JOIN drive_vault_window_probes p ON p.org_id=v.org_id AND p.vault_id=v.id
WHERE v.feed_restored<>0 OR COALESCE(p.probed_ms,0)<?`, due).Scan(&plan.fenced, &candidates); err != nil {
		return plan, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT v.org_id,v.id,CASE WHEN v.feed_restored<>0 THEN 1 ELSE 0 END
FROM drive_vaults v LEFT JOIN drive_vault_window_probes p ON p.org_id=v.org_id AND p.vault_id=v.id
WHERE v.feed_restored<>0 OR COALESCE(p.probed_ms,0)<?
ORDER BY CASE WHEN v.feed_restored<>0 THEN 0 ELSE 1 END,COALESCE(p.probed_ms,0),v.org_id,v.id LIMIT ?`, due, n)
	if err != nil {
		return plan, err
	}
	defer rows.Close()
	for rows.Next() {
		var v [2]string
		var fenced int
		if err := rows.Scan(&v[0], &v[1], &fenced); err != nil {
			return plan, err
		}
		plan.grants[v] = fenced == 1
	}
	plan.deferred = candidates > len(plan.grants) && plan.fenced < candidates
	return plan, rows.Err()
}

// recordWindowProbe notes that a vault's whole window was probed now.
func (s *Store) recordWindowProbe(ctx context.Context, org, id string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO drive_vault_window_probes(org_id,vault_id,probed_ms) VALUES(?,?,?)
ON CONFLICT(org_id,vault_id) DO UPDATE SET probed_ms=excluded.probed_ms`, org, id, s.nowTime().UnixMilli())
	return err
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

// RecordVaultSelfCheck stores a sweep's outcome for the fleet monitor. A sweep that checked every
// vault (ok or incomplete) moves the counts, so divergence it found pages; only a complete one
// moves completed_ms, so the monitor's stale-sweep alert fires while sweeps are incomplete, fail,
// time out or cannot poll the witness.
func (s *Store) RecordVaultSelfCheck(ctx context.Context, c VaultSelfCheck) error {
	now := s.nowTime().UnixMilli()
	if c.Status == SelfCheckOK || c.Status == SelfCheckIncomplete {
		if c.Status == SelfCheckIncomplete {
			c.CompletedMS = 0
		}
		_, err := s.db.ExecContext(ctx, `INSERT INTO drive_vault_selfcheck(id,status,checked_ms,duration_ms,completed_ms,divergent,restore_marked,check_errors)
VALUES(1,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET status=excluded.status,checked_ms=excluded.checked_ms,duration_ms=excluded.duration_ms,
completed_ms=CASE WHEN excluded.completed_ms>0 THEN excluded.completed_ms ELSE drive_vault_selfcheck.completed_ms END,divergent=excluded.divergent,restore_marked=excluded.restore_marked,check_errors=excluded.check_errors`,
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
		if err := tx.QueryRowContext(ctx, `SELECT witness_restored FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&st.witnessRestored); err != nil {
			return err
		}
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

type feedVerdict struct {
	divergent, marked, skipped bool
	later                      bool  // the witness signed a head after KyDrive's: this database lacks something
	covered                    bool  // the whole future window was probed (or E+1 found a later epoch)
	probes                     int64 // witness requests sent
}

// errCheckpoint is a checkpoint that did not verify under the witness key, or names another log.
var errCheckpoint = errors.New("witness checkpoint did not verify")

// checkVaultFeed compares one vault's feed with the witness (spec §6.2).
// With window, it probes the epochs after KyDrive's through the restart cap, not only E+1.
func (s *Store) checkVaultFeed(ctx context.Context, org, id string, in VaultSelfCheckInput, window bool) (v feedVerdict, err error) {
	before, err := s.vaultFeedState(ctx, org, id)
	if err != nil {
		return feedVerdict{}, err
	}
	seen := map[string]*vault.Checkpoint{} // nil: the witness does not know the log
	ask := func(log string) (*vault.Checkpoint, error) {
		v.probes++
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
	fail := func(err error) (feedVerdict, error) { return feedVerdict{probes: v.probes}, err }
	for _, log := range logs {
		if _, err := ask(log); err != nil {
			return fail(err)
		}
	}
	// The epochs after KyDrive's: E+1 always, through the restart cap when the window is granted.
	last := min(before.epoch+1, vault.MaxFeedEpochs-1)
	if window {
		last = min(before.epoch+vault.MaxFeedEpochSkip, vault.MaxFeedEpochs-1)
	}
	later := false
	for e := before.epoch + 1; e <= last && !later; e++ {
		cp, err := ask(vault.FeedLog(before.membership, e))
		if err != nil {
			return fail(err)
		}
		later = cp != nil
	}
	v.covered = window || later
	st, err := s.vaultFeedState(ctx, org, id)
	if err != nil {
		return fail(err)
	}
	if st.epoch != before.epoch || len(st.restarts) != len(before.restarts) {
		return feedVerdict{skipped: true, probes: v.probes}, nil
	}
	for _, cp := range seen {
		if cp != nil && cp.RestoredMS > st.witnessRestored {
			v.marked = true
		}
	}
	// The witness knows a later epoch: KyDrive was restored to before a restart.
	if later {
		v.divergent, v.later = true, true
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
			v.later = v.later || e == st.epoch && cp.Head.Sequence > st.head.Sequence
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
