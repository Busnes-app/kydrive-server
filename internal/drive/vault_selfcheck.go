package drive

import (
	"context"
	"database/sql"
	"errors"
	"expvar"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The divergence self-check (rollback protection spec §6.2) is advisory. KyDrive holds no member
// keys, so it checks only public data: for each vault, the feed witness's checkpoint of every
// feed epoch KyDrive holds against KyDrive's own head of that epoch, and whether the witness
// knows the epoch after KyDrive's current one. It cannot check signatures, entry content or
// anything only members decrypt, and cannot detect a malicious KyDrive, which can lie to itself;
// client refusal stays the control. Results leave only as unlabelled totals (the expvar gauges
// below and the job's log lines), never a vault, org, log or head.
//
// The witness is read before KyDrive's state is read again. KyDrive commits a link before any
// device forwards its receipt, so a witness head past KyDrive's is never a race; a vault whose
// epoch moved during its check is skipped until the next sweep.

var (
	selfCheckDivergent = expvar.NewInt("kydrive_vault_witness_divergent")
	selfCheckMarked    = expvar.NewInt("kydrive_vault_witness_restore_marked")
	selfCheckErrors    = expvar.NewInt("kydrive_vault_witness_check_errors")
	selfCheckCompleted = expvar.NewInt("kydrive_vault_witness_sweep_completed_timestamp")
	vaultFeedsFenced   = expvar.NewInt("kydrive_vault_feeds_fenced")
	vaultNoticesUnused = expvar.NewInt("kydrive_vault_notices_unused")
	vaultReportsStuck  = expvar.NewInt("kydrive_vault_restart_reports_stuck")
	vaultIntentsCancel = expvar.NewInt("kydrive_vault_intents_cancelled")
	vaultEpochsHigh    = expvar.NewInt("kydrive_vault_epochs_high")
)

const (
	// VaultEpochAlert is the epoch count in one vault that pages the operator (spec §5.3).
	VaultEpochAlert = 32
	// VaultFencedAlert is how long a restored vault's feed may stay fenced (no restart or
	// confirmation) before it is alert-worthy.
	VaultFencedAlert = 24 * time.Hour
	// VaultRestartReportAlert is how long a restart report may stay undelivered.
	VaultRestartReportAlert = 15 * time.Minute

	selfCheckPage        = 200
	selfCheckParallelism = 4
)

// WitnessFetch reads the feed witness's current checkpoint of a log: vault.ErrMissing for a log
// it does not know, any other error for a failed poll.
type WitnessFetch func(ctx context.Context, log string) (vault.Checkpoint, error)

// VaultSelfCheck is one sweep's totals. Nothing in it names a vault.
type VaultSelfCheck struct {
	Vaults        int64 // vaults checked against the witness
	Divergent     int64 // the witness disagrees with KyDrive's feed, or knows a later epoch
	RestoreMarked int64 // a checkpoint carries a restored_ms newer than the vault recorded
	CheckErrors   int64 // a poll failed, a checkpoint did not verify, or a read failed
	CompletedMS   int64 // when the sweep finished (Unix ms); 0 when it did not

	Fenced           int64 // feeds fenced after a restore reset, awaiting a restart or confirmation
	FencedStale      int64 // of those, fenced for over VaultFencedAlert
	NoticesUnused    int64 // loaded restore notices, unexpired, that no restart has used
	ReportsStuck     int64 // restart reports undelivered for over VaultRestartReportAlert
	IntentsCancelled int64 // cancelled write intents kept (the server has no pending state)
	EpochsHigh       int64 // vaults at VaultEpochAlert epochs or more
}

// CheckVaultFeeds runs one sweep and publishes its totals as the gauges above. With a nil fetch
// (no witness URL) it computes only the database totals. The witness gauges keep their previous
// values and the completion time stays unset when the sweep is cut short.
func (s *Store) CheckVaultFeeds(ctx context.Context, fetch WitnessFetch, witness *hybridsig.PublicKey) (VaultSelfCheck, error) {
	var out VaultSelfCheck
	if err := s.vaultSelfCheckTotals(ctx, &out); err != nil {
		return out, err
	}
	vaultFeedsFenced.Set(out.Fenced)
	vaultNoticesUnused.Set(out.NoticesUnused)
	vaultReportsStuck.Set(out.ReportsStuck)
	vaultIntentsCancel.Set(out.IntentsCancelled)
	vaultEpochsHigh.Set(out.EpochsHigh)
	if fetch == nil || witness == nil {
		return out, nil
	}
	var mu sync.Mutex
	var afterOrg, afterID string
	for {
		page, err := s.vaultPage(ctx, afterOrg, afterID)
		if err != nil {
			return out, err
		}
		sem := make(chan struct{}, selfCheckParallelism)
		var wg sync.WaitGroup
		for _, v := range page {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				r, err := s.checkVaultFeed(ctx, v[0], v[1], fetch, witness)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err != nil:
					out.CheckErrors++
					return
				case r.skipped:
					return
				}
				out.Vaults++
				if r.divergent {
					out.Divergent++
				}
				if r.marked {
					out.RestoreMarked++
				}
			})
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if len(page) < selfCheckPage {
			break
		}
		afterOrg, afterID = page[len(page)-1][0], page[len(page)-1][1]
	}
	out.CompletedMS = s.nowTime().UnixMilli()
	selfCheckDivergent.Set(out.Divergent)
	selfCheckMarked.Set(out.RestoreMarked)
	selfCheckErrors.Set(out.CheckErrors)
	selfCheckCompleted.Set(out.CompletedMS / 1000)
	return out, nil
}

func (s *Store) vaultSelfCheckTotals(ctx context.Context, out *VaultSelfCheck) error {
	now := s.nowTime()
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN feed_restored<? THEN 1 ELSE 0 END),0) FROM drive_vaults WHERE feed_restored<>0`,
		now.Add(-VaultFencedAlert).UnixMilli()).Scan(&out.Fenced, &out.FencedStale); err != nil {
		return err
	}
	for _, q := range []struct {
		dst   *int64
		query string
		args  []any
	}{
		{&out.NoticesUnused, `SELECT COUNT(*) FROM drive_vault_notices WHERE consumed=0 AND expires_ms>?`, []any{now.UnixMilli()}},
		{&out.ReportsStuck, `SELECT COUNT(*) FROM drive_vault_restart_reports WHERE delivered_ms=0 AND time_ms<?`, []any{now.Add(-VaultRestartReportAlert).UnixMilli()}},
		{&out.IntentsCancelled, `SELECT COUNT(*) FROM drive_vault_intents WHERE state=?`, []any{IntentCancelled}},
		{&out.EpochsHigh, `SELECT COUNT(*) FROM (SELECT org_id,vault_id FROM drive_vault_feed WHERE kind='restart' AND epoch>=? GROUP BY org_id,vault_id) high`, []any{VaultEpochAlert}},
	} {
		if err := s.db.QueryRowContext(ctx, q.query, q.args...).Scan(q.dst); err != nil {
			return err
		}
	}
	return nil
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

type feedVerdict struct{ divergent, marked, skipped bool }

// errCheckpoint is a checkpoint that did not verify under the witness key, or names another log.
var errCheckpoint = errors.New("witness checkpoint did not verify")

// checkVaultFeed compares one vault's feed with the witness (spec §6.2).
func (s *Store) checkVaultFeed(ctx context.Context, org, id string, fetch WitnessFetch, witness *hybridsig.PublicKey) (feedVerdict, error) {
	before, err := s.vaultFeedState(ctx, org, id)
	if err != nil {
		return feedVerdict{}, err
	}
	logs := []string{vault.FeedLog(before.membership, before.epoch), vault.FeedLog(before.membership, before.epoch+1)}
	for log := range before.restarts {
		logs = append(logs, log)
	}
	seen := map[string]*vault.Checkpoint{} // nil: the witness does not know the log
	for _, log := range logs {
		cp, err := fetch(ctx, log)
		if errors.Is(err, vault.ErrMissing) {
			seen[log] = nil
			continue
		}
		if err != nil {
			return feedVerdict{}, err
		}
		if cp.Head.Log != log || vault.VerifyCheckpoint(witness, cp, cp.Head, s.nowTime()) != nil {
			return feedVerdict{}, errCheckpoint
		}
		seen[log] = &cp
	}
	st, err := s.vaultFeedState(ctx, org, id)
	if err != nil {
		return feedVerdict{}, err
	}
	if st.epoch != before.epoch || len(st.restarts) != len(before.restarts) {
		return feedVerdict{skipped: true}, nil
	}
	var v feedVerdict
	for _, cp := range seen {
		if cp != nil && cp.RestoredMS > st.witnessRestored {
			v.marked = true
		}
	}
	// The witness knows the epoch after KyDrive's: KyDrive was restored to before a restart.
	if seen[vault.FeedLog(st.membership, st.epoch+1)] != nil {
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
