package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Vault trash, restore and purge follow the ordinary rules (root AGENTS.md): a trashed item
// still counts against quota and can be restored, purge needs it trashed first, an older
// version can be purged on its own, and the trash age purges trashed items. A folder's trash
// covers its subtree. Each action is a member-signed tree statement (vault_tree.go), kept with
// the state it produced (design spec, "Deletion statements" and "Encrypted tree (S2)").

const (
	vaultLive    = "live"
	vaultTrashed = "trashed"
	vaultPurged  = "purged"
)

// retireRooms records the rooms of the bindings a WHERE on b selects in drive_vault_retired_rooms.
const retireRooms = `INSERT INTO drive_vault_retired_rooms(room) SELECT r.room FROM drive_vault_rooms r JOIN drive_vault_bindings b USING(binding_id)`

// purgeVaultFile deletes every version, editor binding and open upload of a file and returns
// the blobs and checkpoint objects only those rows named.
func purgeVaultFile(ctx context.Context, tx *sql.Tx, org, id, file string) ([]string, error) {
	blobs, err := column(ctx, tx, `SELECT blob FROM drive_vault_versions WHERE org_id=?1 AND vault_id=?2 AND file_id=?3 UNION ALL
SELECT x.checkpoint_object FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id)
WHERE b.org_id=?1 AND b.vault_id=?2 AND b.file_id=?3 AND x.checkpoint_object IS NOT NULL`, org, id, file)
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		// CryptPad keeps a purged room's history, so its ID may never be reserved again.
		retireRooms + ` WHERE b.org_id=?1 AND b.vault_id=?2 AND b.file_id=?3 ON CONFLICT DO NOTHING`,
		`DELETE FROM drive_vault_versions WHERE org_id=?1 AND vault_id=?2 AND file_id=?3`,
		`DELETE FROM drive_vault_bindings WHERE org_id=?1 AND vault_id=?2 AND file_id=?3`,
		`DELETE FROM drive_vault_upload_segments WHERE session IN (SELECT id FROM drive_vault_uploads WHERE org_id=?1 AND vault_id=?2 AND file_id=?3)`,
		`DELETE FROM drive_vault_uploads WHERE org_id=?1 AND vault_id=?2 AND file_id=?3`,
	} {
		if _, err := tx.ExecContext(ctx, q, org, id, file); err != nil {
			return nil, err
		}
	}
	return blobs, nil
}

// VaultDeletions lists the vault's trashed and purged files and purged versions with the
// statements behind them, for any member to verify.
type VaultDeletions struct {
	Files    []VaultFileDeletion    `json:"files"`
	Versions []VaultVersionDeletion `json:"versions"`
}

type VaultFileDeletion struct {
	File      string          `json:"file"`
	State     string          `json:"state"`
	Statement json.RawMessage `json:"statement"`
}

type VaultVersionDeletion struct {
	File      string          `json:"file"`
	Revision  int64           `json:"revision"`
	Statement json.RawMessage `json:"statement"`
}

func (s *Store) VaultDeletions(ctx context.Context, user, id string) (VaultDeletions, error) {
	out := VaultDeletions{Files: []VaultFileDeletion{}, Versions: []VaultVersionDeletion{}}
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		out.Files, out.Versions = out.Files[:0], out.Versions[:0]
		record, _, err := s.vaultContentScope(ctx, tx, user, id)
		if err != nil {
			return err
		}
		// A restored file is live again; its restore statement stays for replay checks only.
		rows, err := tx.QueryContext(ctx, `SELECT file_id,state,statement FROM drive_vault_file_states WHERE org_id=? AND vault_id=? AND state!='live' ORDER BY file_id`, record.Org, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var f VaultFileDeletion
			var st string
			if err := rows.Scan(&f.File, &f.State, &st); err != nil {
				rows.Close()
				return err
			}
			f.Statement = json.RawMessage(st)
			out.Files = append(out.Files, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT file_id,revision,statement FROM drive_vault_version_purges WHERE org_id=? AND vault_id=? ORDER BY file_id,revision`, record.Org, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v VaultVersionDeletion
			var st string
			if err := rows.Scan(&v.File, &v.Revision, &st); err != nil {
				return err
			}
			v.Statement = json.RawMessage(st)
			out.Versions = append(out.Versions, v)
		}
		return rows.Err()
	})
	return out, err
}

// VaultPurged names the vault's purged items. The feed has no entry for one that the trash age
// purged, so a client that reads only the feed still finds it in the trash.
func (s *Store) VaultPurged(ctx context.Context, user, id string) (items []string, err error) {
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		record, _, err := s.vaultContentScope(ctx, tx, user, id)
		if err != nil {
			return err
		}
		items, err = column(ctx, tx, `SELECT file_id FROM drive_vault_file_states WHERE org_id=? AND vault_id=? AND state='purged' AND kind IS NOT NULL ORDER BY file_id`, record.Org, id)
		return err
	})
	return append([]string{}, items...), err
}

// ApplyVaultRetention purges vault items trashed longer than their workspace's trash age (its
// own trash_days, else trashDays; 0 is off). The trash statement covers the purge. A vault
// whose workspace is gone (its founder erased, nobody active to take it) takes trashDays.
func (s *Store) ApplyVaultRetention(ctx context.Context, at time.Time, trashDays int) ([]OrgBlob, error) {
	expired := `FROM drive_vault_file_states s JOIN drive_vaults va ON va.org_id=s.org_id AND va.id=s.vault_id
LEFT JOIN drive_workspaces w ON w.id=va.workspace
WHERE s.state='trashed' AND va.restored=0 AND va.feed_restored=0 AND COALESCE(w.deleted_at,'')='' AND ` + orgRetains("s") + ` AND ?-s.at>86400*COALESCE(NULLIF(w.trash_days,0),NULLIF(?,0))`
	now := at.Unix()
	rows, err := s.db.QueryContext(ctx, `SELECT s.org_id,s.vault_id,s.file_id `+expired+` ORDER BY s.at LIMIT 500`, now, trashDays)
	if err != nil {
		return nil, err
	}
	type key struct{ org, vault, file string }
	var due []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.org, &k.vault, &k.file); err != nil {
			rows.Close()
			return nil, err
		}
		due = append(due, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var blobs []OrgBlob
	for _, k := range due {
		var b []string
		err := s.transaction(ctx, func(tx *sql.Tx) error {
			b = nil
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 `+expired+` AND s.org_id=? AND s.vault_id=? AND s.file_id=?`, now, trashDays, k.org, k.vault, k.file).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return nil // restored meanwhile
			}
			if err != nil {
				return err
			}
			// The trash statement covers the purge of the item and everything under it.
			if b, err = purgeVaultSubtree(ctx, tx, k.org, k.vault, k.file); err != nil {
				return err
			}
			return event(WithOrg(ctx, k.org), tx, "system", "vault.file_retention_purged", k.file)
		})
		if err != nil {
			return blobs, err
		}
		blobs = append(blobs, inOrg(k.org, b)...)
	}
	return blobs, nil
}
