package drive

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// unplacedKept is how long an encrypted file that no folder names is kept.
const unplacedKept = 30 * 24 * time.Hour

// vaultUnplacedSchema is drive schema 64: the encrypted files whose first version is stored and
// that no member has placed in the tree yet. since restarts while their org is stopped or a
// restore is being checked. purged is when the file was cleaned up: its ID takes neither a place
// nor a version again. A file from before this schema has no row and is left alone.
const vaultUnplacedSchema = `
CREATE TABLE drive_vault_unplaced (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL, since BIGINT NOT NULL, purged BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,file_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_unplaced_since ON drive_vault_unplaced(since) WHERE purged=0;
`

// markUnplaced records that a file's first version is stored before its place.
func markUnplaced(ctx context.Context, tx *sql.Tx, org, id, file string, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_unplaced(org_id,vault_id,file_id,since) SELECT CAST(?1 AS TEXT),CAST(?2 AS TEXT),CAST(?3 AS TEXT),CAST(?4 AS BIGINT)
WHERE NOT EXISTS(SELECT 1 FROM drive_vault_file_states WHERE org_id=?1 AND vault_id=?2 AND file_id=?3) ON CONFLICT DO NOTHING`, org, id, file, now.Unix())
	return err
}

// cleanedUp reports whether PurgeUnplaced deleted the file.
func cleanedUp(ctx context.Context, q queryer, org, id, file string) (yes bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vault_unplaced WHERE org_id=? AND vault_id=? AND file_id=? AND purged<>0)`, org, id, file).Scan(&yes)
	return yes, err
}

// PurgeUnplaced deletes the encrypted files that no member placed within unplacedKept: an upload
// whose browser was closed between its last two steps. Nobody can see such a file, but it counts
// against the quota. It returns the blobs to remove.
func (s *Store) PurgeUnplaced(ctx context.Context, at time.Time) ([]OrgBlob, error) {
	// The days count only while a member could have placed the file.
	if _, err := s.db.ExecContext(ctx, `UPDATE drive_vault_unplaced SET since=?1 WHERE purged=0 AND since<?1
AND (NOT EXISTS(SELECT 1 FROM drive_orgs o WHERE o.id=drive_vault_unplaced.org_id AND `+orgServing("o")+`)
OR EXISTS(SELECT 1 FROM drive_vaults va LEFT JOIN drive_workspaces w ON w.id=va.workspace
 WHERE va.org_id=drive_vault_unplaced.org_id AND va.id=drive_vault_unplaced.vault_id AND (va.restored<>0 OR va.feed_restored<>0 OR COALESCE(w.deleted_at,'')<>''))
OR EXISTS(SELECT 1 FROM drive_people_folders f WHERE f.org_id=drive_vault_unplaced.org_id AND f.vault_id=drive_vault_unplaced.vault_id AND (f.deleted_at<>0 OR `+keyChangeDue("f")+`)))`, at.Unix()); err != nil {
		return nil, err
	}
	due := `FROM drive_vault_unplaced s WHERE s.purged=0 AND s.since<? AND ` + orgRetains("s") + `
AND NOT EXISTS(SELECT 1 FROM drive_vault_file_states f WHERE f.org_id=s.org_id AND f.vault_id=s.vault_id AND f.file_id=s.file_id)
AND NOT EXISTS(SELECT 1 FROM drive_vault_uploads u WHERE u.org_id=s.org_id AND u.vault_id=s.vault_id AND u.file_id=s.file_id)`
	before := at.Add(-unplacedKept).Unix()
	rows, err := s.db.QueryContext(ctx, `SELECT s.org_id,s.vault_id,s.file_id `+due+` ORDER BY s.since LIMIT 500`, before)
	if err != nil {
		return nil, err
	}
	var files []vault.Document
	for rows.Next() {
		var f vault.Document
		if err := rows.Scan(&f.Org, &f.Vault, &f.File); err != nil {
			rows.Close()
			return nil, err
		}
		files = append(files, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var blobs []OrgBlob
	for _, f := range files {
		var b []string
		err := s.transaction(ctx, func(tx *sql.Tx) error {
			b = nil
			// As every save and tree change does, so none of them runs beside this.
			if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET hash=hash WHERE org_id=? AND id=?`, f.Org, f.Vault); err != nil {
				return err
			}
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 `+due+` AND s.org_id=? AND s.vault_id=? AND s.file_id=?`, before, f.Org, f.Vault, f.File).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return nil // placed meanwhile
			}
			if err != nil {
				return err
			}
			if b, err = purgeVaultSubtree(ctx, tx, f.Org, f.Vault, f.File); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_unplaced SET purged=? WHERE org_id=? AND vault_id=? AND file_id=?`, at.Unix(), f.Org, f.Vault, f.File); err != nil {
				return err
			}
			return event(WithOrg(ctx, f.Org), tx, "system", "vault.unplaced_file_purged", f.File)
		})
		if err != nil {
			return blobs, err
		}
		blobs = append(blobs, inOrg(f.Org, b)...)
	}
	return blobs, nil
}
