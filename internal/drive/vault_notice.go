package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Restore notices (rollback protection spec §5.1). The operator signs a batch of notices on an
// offline signer (`kydrive-server vault restore-notices`) and loads it here. KyDrive serves a
// vault's notices to its members and requires the one a noticed restart names, which it checks
// exactly as devices do (vault.VerifyRestoreNotice). KyDrive can withhold a notice, leaving no
// routine acceptance, but cannot forge, widen or replay one. Each restart in the feed is reported
// to the fleet monitor's event log, which sits outside KyDrive's restore set; the report is an
// operator trail, never an authority. Delivery is at least once: every pass first reconciles the
// reports against the restarts the feed holds, so a restart whose report row a restore lost is
// reported again.

// vaultNoticeSchema is the drive schema version after the feed log (vault_feed.go).
const vaultNoticeSchema = `
CREATE TABLE drive_vault_notices (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, restore_id TEXT NOT NULL, digest TEXT NOT NULL,
 epoch BIGINT NOT NULL, body TEXT NOT NULL, loaded_ms BIGINT NOT NULL, expires_ms BIGINT NOT NULL,
 consumed BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,restore_id), UNIQUE(org_id,vault_id,digest),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_feed_restarts ON drive_vault_feed(org_id,vault_id,epoch) WHERE kind='restart';
CREATE TABLE drive_vault_restart_reports (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, epoch BIGINT NOT NULL, link TEXT NOT NULL, notice TEXT NOT NULL,
 time_ms BIGINT NOT NULL, delivered_ms BIGINT NOT NULL DEFAULT 0, attempts BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,epoch),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
`

// MaxPendingVaultNotices bounds a vault's unused, unexpired notices. Loading a batch first drops
// the vault's expired notices that no restart used; notices a restart cites stay (at most one
// per epoch, so fewer than vault.MaxFeedEpochs) so devices can check them later.
const MaxPendingVaultNotices = 32

// ErrReportUnavailable: the fleet monitor's event log did not take a restart's report, so the
// restart was not accepted. The manager tries again.
var ErrReportUnavailable = errors.New("the fleet event log did not take the restart report")

// ErrNoticeTrust: no operator restore key is configured, so no notice is accepted.
var ErrNoticeTrust = errors.New("no operator restore key is configured")

// LoadVaultNotices stores an operator batch. Each notice must verify as issued for this
// deployment (vault.RestoreNotice.VerifyIssued) and name an existing vault of its org; the batch is stored
// in one transaction, and a notice already stored with the same bytes is left as it is.
func (s *Store) LoadVaultNotices(ctx context.Context, notices []vault.RestoreNotice, trust vault.NoticeTrust, witness *hybridsig.PublicKey) (int, error) {
	if len(trust.Keys) == 0 {
		return 0, ErrNoticeTrust
	}
	for _, n := range notices {
		if n.VerifyIssued(trust, witness) != nil {
			return 0, vault.ErrInvalid
		}
	}
	loaded := 0
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		loaded = 0
		for _, n := range notices {
			// The notice names its org: vault IDs are unique only within one.
			org := n.Org
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM drive_vaults WHERE org_id=? AND id=?`, org, n.Vault).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				return vault.ErrMissing
			}
			if err != nil {
				return err
			}
			body, _ := json.Marshal(n)
			var stored string
			err = tx.QueryRowContext(ctx, `SELECT body FROM drive_vault_notices WHERE org_id=? AND vault_id=? AND restore_id=?`, org, n.Vault, n.RestoreID).Scan(&stored)
			if err == nil {
				if stored != string(body) {
					return vault.ErrConflict
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			now := time.Now().UnixMilli()
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_notices WHERE org_id=? AND vault_id=? AND consumed=0 AND expires_ms<=?`, org, n.Vault, now); err != nil {
				return err
			}
			var pending int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_notices WHERE org_id=? AND vault_id=? AND consumed=0`, org, n.Vault).Scan(&pending); err != nil {
				return err
			}
			if pending >= MaxPendingVaultNotices {
				return vault.ErrConflict
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_notices(org_id,vault_id,restore_id,digest,epoch,body,loaded_ms,expires_ms) VALUES(?,?,?,?,?,?,?,?)`,
				org, n.Vault, n.RestoreID, n.Digest(), n.Epoch, string(body), now, n.ExpiresMS); err != nil {
				return err
			}
			if err := event(WithOrg(ctx, org), tx, "operator", "vault.notice_loaded", n.Vault+" "+n.RestoreID); err != nil {
				return err
			}
			loaded++
		}
		return nil
	})
	return loaded, err
}

// VaultNotices returns, for a member, the vault's stored notices, newest epoch first.
func (s *Store) VaultNotices(ctx context.Context, user, id string) ([]vault.RestoreNotice, error) {
	var out []vault.RestoreNotice
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = []vault.RestoreNotice{}
		record, _, err := vaultDocumentScope(ctx, tx, user, id, false)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT body FROM drive_vault_notices WHERE org_id=? AND vault_id=? ORDER BY epoch DESC,loaded_ms DESC LIMIT ?`,
			record.Org, id, vault.MaxFeedEpochs+MaxPendingVaultNotices)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			var n vault.RestoreNotice
			if err := rows.Scan(&body); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(body), &n); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}

// checkRestartNotice is RestartVaultFeed's notice check: a restart without a notice
// (vault.NoNotice) is the discard path; a noticed one needs its stored notice to pass the same
// acceptance check devices run, against the restart's fresh feed checkpoint. The notice is then
// marked used, so it is kept for devices that check the restart later.
func checkRestartNotice(ctx context.Context, tx *sql.Tx, r vault.FeedRestart, trust vault.NoticeTrust, witness *hybridsig.PublicKey, feed vault.Checkpoint, now time.Time) error {
	if r.Notice == "" {
		return vault.ErrInvalid // a v1 restart: devices sign v2 now
	}
	if !r.Noticed() {
		return nil
	}
	var body string
	err := tx.QueryRowContext(ctx, `SELECT body FROM drive_vault_notices WHERE org_id=? AND vault_id=? AND digest=?`, r.Org, r.Vault, r.Notice).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return vault.ErrConflict
	}
	if err != nil {
		return err
	}
	var n vault.RestoreNotice
	if json.Unmarshal([]byte(body), &n) != nil || vault.VerifyRestoreNotice(n, r, trust, witness, feed, now) != nil {
		return vault.ErrConflict
	}
	_, err = tx.ExecContext(ctx, `UPDATE drive_vault_notices SET consumed=1 WHERE org_id=? AND vault_id=? AND digest=?`, r.Org, r.Vault, r.Notice)
	return err
}

// VaultRestartReport is one restart for the fleet monitor's event log. Org and Epoch are the
// outbox key only; the outbound report is Vault, Link, Notice and TimeMS.
type VaultRestartReport struct {
	Org    string
	Vault  string
	Epoch  int64
	Link   string
	Notice string
	TimeMS int64
}

// reconcileVaultRestartReports adds a report for every restart the feed holds that has none,
// such as one whose report row a restore lost. Its time is when it was found.
func reconcileVaultRestartReports(ctx context.Context, tx *sql.Tx, now int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT f.org_id,f.vault_id,f.epoch,f.link_sequence,f.link_previous,f.body FROM drive_vault_feed f
WHERE f.kind='restart' AND NOT EXISTS(SELECT 1 FROM drive_vault_restart_reports r WHERE r.org_id=f.org_id AND r.vault_id=f.vault_id AND r.epoch=f.epoch)`)
	if err != nil {
		return err
	}
	var missing []VaultRestartReport
	for rows.Next() {
		var r VaultRestartReport
		var l vault.Link
		var body string
		if err := rows.Scan(&r.Org, &r.Vault, &r.Epoch, &l.Sequence, &l.Previous, &body); err != nil {
			rows.Close()
			return err
		}
		e, err := decodeFeedEntry("restart", body)
		if err != nil {
			rows.Close()
			return err
		}
		l.Record = e.Record()
		r.Link, r.Notice, r.TimeMS = l.Hash(), e.Restart.Notice, now
		if r.Notice == "" {
			r.Notice = vault.NoNotice
		}
		missing = append(missing, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range missing {
		if err := insertRestartReport(ctx, tx, r); err != nil {
			return err
		}
	}
	return nil
}

func insertRestartReport(ctx context.Context, tx *sql.Tx, r VaultRestartReport) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_restart_reports(org_id,vault_id,epoch,link,notice,time_ms) VALUES(?,?,?,?,?,?)
ON CONFLICT(org_id,vault_id,epoch) DO NOTHING`, r.Org, r.Vault, r.Epoch, r.Link, r.Notice, r.TimeMS)
	return err
}

// PendingVaultRestartReports reconciles the reports with the feed's restarts and returns up to
// limit undelivered ones, oldest first.
func (s *Store) PendingVaultRestartReports(ctx context.Context, limit int) ([]VaultRestartReport, error) {
	var out []VaultRestartReport
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = nil
		if err := reconcileVaultRestartReports(ctx, tx, time.Now().UnixMilli()); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT org_id,vault_id,epoch,link,notice,time_ms FROM drive_vault_restart_reports WHERE delivered_ms=0 ORDER BY time_ms,org_id,vault_id,epoch LIMIT ?`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r VaultRestartReport
			if err := rows.Scan(&r.Org, &r.Vault, &r.Epoch, &r.Link, &r.Notice, &r.TimeMS); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// VaultRestartReportBacklog is how many reports are undelivered and the oldest one's time.
func (s *Store) VaultRestartReportBacklog(ctx context.Context) (count int, oldestMS int64, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(MIN(time_ms),0) FROM drive_vault_restart_reports WHERE delivered_ms=0`).Scan(&count, &oldestMS)
	return count, oldestMS, err
}

// SettleVaultRestartReport marks a report delivered, or counts a failed attempt.
func (s *Store) SettleVaultRestartReport(ctx context.Context, r VaultRestartReport, delivered bool) error {
	q, args := `UPDATE drive_vault_restart_reports SET attempts=attempts+1 WHERE org_id=? AND vault_id=? AND epoch=?`, []any{r.Org, r.Vault, r.Epoch}
	if delivered {
		q, args = `UPDATE drive_vault_restart_reports SET delivered_ms=? WHERE org_id=? AND vault_id=? AND epoch=?`, []any{time.Now().UnixMilli(), r.Org, r.Vault, r.Epoch}
	}
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// FencedVaultFeed is a vault whose feed the restore reset fenced: what the operator's notice
// tool reads before it asks the feed witness about each.
type FencedVaultFeed struct {
	Org, Vault string
	Membership string // the membership log
	Head       vault.Head
	Epoch      int64
}

// FencedVaultFeeds lists every vault whose feed is fenced after a restore.
func (s *Store) FencedVaultFeeds(ctx context.Context) ([]FencedVaultFeed, error) {
	var out []FencedVaultFeed
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = nil
		rows, err := tx.QueryContext(ctx, `SELECT org_id,id FROM drive_vaults WHERE feed_restored<>0 ORDER BY org_id,id`)
		if err != nil {
			return err
		}
		var ids [][2]string
		for rows.Next() {
			var org, id string
			if err := rows.Scan(&org, &id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, [2]string{org, id})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, v := range ids {
			head, epoch, membership, err := vaultFeedHead(ctx, tx, v[0], v[1])
			if err != nil {
				return err
			}
			out = append(out, FencedVaultFeed{Org: v[0], Vault: v[1], Membership: membership, Head: head, Epoch: epoch})
		}
		return nil
	})
	return out, err
}
