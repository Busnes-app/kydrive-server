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
// routine acceptance, but cannot forge, widen or replay one. Each accepted restart also waits in
// an outbox for the fleet monitor's event log, which sits outside KyDrive's restore set; the
// report is an operator trail, never an authority.

// vaultNoticeSchema is drive schema 53.
const vaultNoticeSchema = `
CREATE TABLE drive_vault_notices (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, restore_id TEXT NOT NULL, digest TEXT NOT NULL,
 epoch BIGINT NOT NULL, body TEXT NOT NULL, loaded_ms BIGINT NOT NULL,
 PRIMARY KEY(org_id,vault_id,restore_id), UNIQUE(org_id,vault_id,digest),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE TABLE drive_vault_restart_reports (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, link TEXT NOT NULL, notice TEXT NOT NULL,
 time_ms BIGINT NOT NULL, attempts BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,link),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
`

// MaxVaultNotices bounds the notices a vault keeps and serves: re-issues after expiry, one per
// restore. Loading one more is refused.
const MaxVaultNotices = 32

// ErrNoticeTrust: no operator restore key is configured, so no notice is accepted.
var ErrNoticeTrust = errors.New("no operator restore key is configured")

// LoadVaultNotices stores an operator batch. Each notice must verify as issued for this
// deployment (vault.RestoreNotice.VerifyIssued) and name an existing vault; the batch is stored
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
			var org string
			err := tx.QueryRowContext(ctx, `SELECT org_id FROM drive_vaults WHERE id=?`, n.Vault).Scan(&org)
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
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_notices WHERE org_id=? AND vault_id=?`, org, n.Vault).Scan(&count); err != nil {
				return err
			}
			if count >= MaxVaultNotices {
				return vault.ErrConflict
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_notices(org_id,vault_id,restore_id,digest,epoch,body,loaded_ms) VALUES(?,?,?,?,?,?,?)`,
				org, n.Vault, n.RestoreID, n.Digest(), n.Epoch, string(body), time.Now().UnixMilli()); err != nil {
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
			record.Org, id, MaxVaultNotices)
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
// acceptance check devices run, against the restart's fresh feed checkpoint.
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
	return nil
}

// VaultRestartReport is one accepted restart for the fleet monitor's event log.
type VaultRestartReport struct {
	Org    string `json:"org"`
	Vault  string `json:"vault"`
	Link   string `json:"restart_link"`
	Notice string `json:"notice"`
	TimeMS int64  `json:"time_ms"`
}

// PendingVaultRestartReports returns up to limit reports not yet delivered, oldest first.
func (s *Store) PendingVaultRestartReports(ctx context.Context, limit int) ([]VaultRestartReport, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT org_id,vault_id,link,notice,time_ms FROM drive_vault_restart_reports ORDER BY time_ms,link LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VaultRestartReport
	for rows.Next() {
		var r VaultRestartReport
		if err := rows.Scan(&r.Org, &r.Vault, &r.Link, &r.Notice, &r.TimeMS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SettleVaultRestartReport removes a delivered report, or counts a failed attempt.
func (s *Store) SettleVaultRestartReport(ctx context.Context, r VaultRestartReport, delivered bool) error {
	q := `UPDATE drive_vault_restart_reports SET attempts=attempts+1 WHERE org_id=? AND vault_id=? AND link=?`
	if delivered {
		q = `DELETE FROM drive_vault_restart_reports WHERE org_id=? AND vault_id=? AND link=?`
	}
	_, err := s.db.ExecContext(ctx, q, r.Org, r.Vault, r.Link)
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
