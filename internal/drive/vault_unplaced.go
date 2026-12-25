package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// unplacedKept is how long an encrypted file that no folder names is kept.
const unplacedKept = 30 * 24 * time.Hour

// vaultUnplacedSchema is drive schema 64: the encrypted files whose first version is stored and
// that no member has placed in the tree yet. since restarts while nobody can place them (unplacedHeld),
// and at a restore. purged is when the file was cleaned up: its ID takes neither a place
// nor a version again. A file from before this schema has no row and is left alone.
const vaultUnplacedSchema = `
CREATE TABLE drive_vault_unplaced (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL, since BIGINT NOT NULL, purged BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,file_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_unplaced_since ON drive_vault_unplaced(since) WHERE purged=0;
CREATE INDEX drive_vault_items_purged ON drive_vault_file_states(org_id,vault_id,file_id) WHERE state='purged' AND kind IS NOT NULL;
`

// unplacedPage is how many files one statement of PurgeUnplaced takes.
var unplacedPage = 500

// unplacedHeld is true while no member can place the file of row s: its org is stopped, its folder is
// closed after a restore, its workspace or people folder is in the trash, or a people folder waits for a
// new key.
var unplacedHeld = `(NOT EXISTS(SELECT 1 FROM drive_orgs o WHERE o.id=s.org_id AND ` + orgServing("o") + `)
OR EXISTS(SELECT 1 FROM drive_vaults va LEFT JOIN drive_workspaces w ON w.id=va.workspace
 WHERE va.org_id=s.org_id AND va.id=s.vault_id AND (va.restored<>0 OR va.feed_restored<>0 OR COALESCE(w.deleted_at,'')<>''))
OR EXISTS(SELECT 1 FROM drive_people_folders f WHERE f.org_id=s.org_id AND f.vault_id=s.vault_id AND (f.deleted_at<>0 OR ` + keyChangeDue("f") + `)))`

// unplacedDue selects the files to delete: not placed since the moment given, by whoever could.
var unplacedDue = `FROM drive_vault_unplaced s WHERE s.purged=0 AND s.since<? AND ` + orgRetains("s") + ` AND NOT ` + unplacedHeld + `
AND NOT EXISTS(SELECT 1 FROM drive_vault_file_states f WHERE f.org_id=s.org_id AND f.vault_id=s.vault_id AND f.file_id=s.file_id)
AND NOT EXISTS(SELECT 1 FROM drive_vault_uploads u WHERE u.org_id=s.org_id AND u.vault_id=s.vault_id AND u.file_id=s.file_id)`

// KeepUnplaced gives every such file its days anew: after a restore it can have been placed since the
// backup, which only a check of the folder shows.
func KeepUnplaced(ctx context.Context, tx *sql.Tx, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE drive_vault_unplaced SET since=? WHERE purged=0`, now.Unix())
	return err
}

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
// against the quota. It returns the blobs to remove. A file that fails is left for the next run, and
// its error returned once the others are done.
func (s *Store) PurgeUnplaced(ctx context.Context, at time.Time) (blobs []OrgBlob, err error) {
	// The days count only while a member could have placed the file.
	for {
		n, err := rowsAffected(s.db.ExecContext(ctx, `UPDATE drive_vault_unplaced SET since=?1 WHERE purged=0 AND since<?1 AND (org_id,vault_id,file_id) IN
(SELECT s.org_id,s.vault_id,s.file_id FROM drive_vault_unplaced s WHERE s.purged=0 AND s.since<?1 AND `+unplacedHeld+` ORDER BY s.since LIMIT ?2)`, at.Unix(), unplacedPage))
		if err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
	}
	before := at.Add(-unplacedKept).Unix()
	var errs []error
	var last vault.Document
	for {
		files, err := s.unplacedAfter(ctx, before, last)
		if err != nil {
			return blobs, errors.Join(append(errs, err)...)
		}
		for _, f := range files {
			b, err := s.purgeUnplaced(ctx, at, f)
			if err != nil {
				errs = append(errs, fmt.Errorf("file %s: %w", f.File, err))
				if ctx.Err() != nil {
					return blobs, errors.Join(errs...)
				}
				continue
			}
			blobs = append(blobs, inOrg(f.Org, b)...)
		}
		if len(files) < unplacedPage {
			return blobs, errors.Join(errs...)
		}
		last = files[len(files)-1]
	}
}

// unplacedAfter is the next page of the files to delete, after last.
func (s *Store) unplacedAfter(ctx context.Context, before int64, last vault.Document) ([]vault.Document, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.org_id,s.vault_id,s.file_id `+unplacedDue+` AND (s.org_id,s.vault_id,s.file_id)>(?,?,?) ORDER BY s.org_id,s.vault_id,s.file_id LIMIT ?`,
		before, last.Org, last.Vault, last.File, unplacedPage)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []vault.Document
	for rows.Next() {
		var f vault.Document
		if err := rows.Scan(&f.Org, &f.Vault, &f.File); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, rows.Err()
}

func (s *Store) purgeUnplaced(ctx context.Context, at time.Time, f vault.Document) (blobs []string, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		blobs = nil
		// In a save's order: the quota lock, then the vault's row, so none of them runs beside this. A
		// vault that nobody can be charged for has no quota to lock.
		if err := s.lockVaultQuota(ctx, tx, f.Org, f.Vault); err != nil && !errors.Is(err, ErrQuota) {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET hash=hash WHERE org_id=? AND id=?`, f.Org, f.Vault); err != nil {
			return err
		}
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 `+unplacedDue+` AND s.org_id=? AND s.vault_id=? AND s.file_id=?`, at.Add(-unplacedKept).Unix(), f.Org, f.Vault, f.File).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // placed meanwhile, or held
		}
		if err != nil {
			return err
		}
		if blobs, err = purgeVaultSubtree(ctx, tx, f.Org, f.Vault, f.File); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_unplaced SET purged=? WHERE org_id=? AND vault_id=? AND file_id=?`, at.Unix(), f.Org, f.Vault, f.File); err != nil {
			return err
		}
		// KyIdentity hears of the space.
		if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET report_due=1 WHERE id=?`, f.Org); err != nil {
			return err
		}
		return event(WithOrg(ctx, f.Org), tx, "system", "vault.unplaced_file_purged", f.File)
	})
	return blobs, err
}
