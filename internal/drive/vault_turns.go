package drive

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// A turn puts the savers of one vault in a line, so that each checks and saves on a head nobody
// moves meanwhile. It gives no right and is asked by no write: without one, or past its end, a save
// goes through the same checks and may meet another's (vault.ErrConflict).
const (
	turnAsked = 3 * time.Second  // a waiting page that has not asked for this long loses its place
	turnKept  = 15 * time.Second // and one whose turn it is, its turn
	turnMax   = 2 * time.Minute  // a turn ends after this, renewed or not
	turnsEach = 8                // turns one device can have in a vault's line
)

// vaultTurnsSchema is drive schema 65: the lines. asked orders a line, seen is the last request, since
// when the turn began, 0 while it waits. All in Unix ms by the database's clock.
const vaultTurnsSchema = `
CREATE TABLE IF NOT EXISTS drive_vault_turns (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, turn_id TEXT NOT NULL, device TEXT NOT NULL,
 asked BIGINT NOT NULL, seen BIGINT NOT NULL, since BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,turn_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS drive_vault_turns_seen ON drive_vault_turns(seen);
`

// turnsLeft is after how long the daily work removes what nobody gave back, also in vaults nobody saves in.
const turnsLeft = 15 * time.Minute

// VaultTurn is one page's place in a vault's line: Yours, or Ahead others, at least one, come first.
type VaultTurn struct {
	Yours bool `json:"yours"`
	Ahead int  `json:"ahead"`
}

// TakeVaultTurn puts turn, an ID the device made up, in the line of a vault the user may write to,
// or renews it, and answers whose turn it is. First come, first served; one that ended starts again
// at the back.
func (s *Store) TakeVaultTurn(ctx context.Context, user, device, id, turn string) (VaultTurn, error) {
	if device == "" {
		return VaultTurn{}, vault.ErrDenied
	}
	if !vault.ID(id) || !vault.ID(turn) {
		return VaultTurn{}, vault.ErrInvalid
	}
	var out VaultTurn
	err := s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		out = VaultTurn{}
		record, _, err := vaultDocumentScope(ctx, tx, user, id, true)
		if err == nil {
			err = requirePersonalVault(ctx, tx, record.Org, user, id)
		}
		if err == nil {
			err = vaultFeedOpen(ctx, tx, record.Org, id)
		}
		if err != nil {
			return err
		}
		if err := s.lockVaultTurns(ctx, tx, record.Org, id); err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		if s.pg {
			if err := tx.QueryRowContext(ctx, `SELECT CAST(EXTRACT(EPOCH FROM clock_timestamp())*1000 AS BIGINT)`).Scan(&now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_turns WHERE org_id=? AND vault_id=? AND (since=0 AND seen<? OR since>0 AND (seen<? OR since<?))`,
			record.Org, id, now-turnAsked.Milliseconds(), now-turnKept.Milliseconds(), now-turnMax.Milliseconds()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_turns(org_id,vault_id,turn_id,device,asked,seen)
SELECT CAST(?1 AS TEXT),CAST(?2 AS TEXT),CAST(?3 AS TEXT),CAST(?4 AS TEXT),CAST(?5 AS BIGINT),CAST(?5 AS BIGINT)
WHERE (SELECT COUNT(*) FROM drive_vault_turns WHERE org_id=?1 AND vault_id=?2 AND device=?4 AND turn_id<>?3)<CAST(?6 AS BIGINT)
ON CONFLICT(org_id,vault_id,turn_id) DO UPDATE SET seen=excluded.seen WHERE drive_vault_turns.device=excluded.device`,
			record.Org, id, turn, device, now, turnsEach); err != nil {
			return err
		}
		// Whose turn it is comes first in the line.
		var first, owner string
		var since int64
		if err := tx.QueryRowContext(ctx, `SELECT turn_id,device,since FROM drive_vault_turns WHERE org_id=? AND vault_id=? ORDER BY CASE WHEN since>0 THEN 0 ELSE 1 END,asked,turn_id LIMIT 1`, record.Org, id).
			Scan(&first, &owner, &since); errors.Is(err, sql.ErrNoRows) {
			out.Ahead = 1 // everybody's place is gone, this one's too: it asks again
			return nil
		} else if err != nil {
			return err
		}
		if first == turn && owner == device {
			out.Yours = true
			if since == 0 {
				_, err = tx.ExecContext(ctx, `UPDATE drive_vault_turns SET since=? WHERE org_id=? AND vault_id=? AND turn_id=?`, now, record.Org, id, turn)
			}
			return err
		}
		// Another device's turn of the same number counts as any other.
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_turns o WHERE o.org_id=?1 AND o.vault_id=?2 AND (o.turn_id<>?3 OR o.device<>?4) AND (o.since>0
OR NOT EXISTS(SELECT 1 FROM drive_vault_turns m WHERE m.org_id=?1 AND m.vault_id=?2 AND m.turn_id=?3 AND m.device=?4 AND (m.asked<o.asked OR m.asked=o.asked AND m.turn_id<o.turn_id)))`, record.Org, id, turn, device).Scan(&out.Ahead)
		out.Ahead = max(out.Ahead, 1)
		return err
	})
	return out, err
}

// lockVaultTurns has the changes of one vault's line wait for each other. The vault's row stays free
// for the saves.
func (s *Store) lockVaultTurns(ctx context.Context, tx *sql.Tx, org, id string) error {
	if !s.pg {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kydrive vault turns '||?||' '||?,0))`, org, id)
	return err
}

// EndVaultTurn gives a turn, or its place in the line, back.
func (s *Store) EndVaultTurn(ctx context.Context, user, device, id, turn string) error {
	if !vault.ID(id) || !vault.ID(turn) {
		return vault.ErrInvalid
	}
	return s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		record, _, err := vaultDocumentScope(ctx, tx, user, id, false)
		if err != nil {
			return err
		}
		if err := requirePersonalVault(ctx, tx, record.Org, user, id); err != nil {
			return err
		}
		if err := s.lockVaultTurns(ctx, tx, record.Org, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM drive_vault_turns WHERE org_id=? AND vault_id=? AND turn_id=? AND device=?`, record.Org, id, turn, device)
		return err
	})
}
