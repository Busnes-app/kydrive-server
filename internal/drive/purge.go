package drive

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
)

// unreferenced returns the candidates no version row still names. Called inside the purging
// transaction, so a copy or restore committed after it sees the blob gone and fails.
func unreferenced(ctx context.Context, tx *sql.Tx, blobs []string) ([]string, error) {
	out := []string{}
	for _, b := range blobs {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, b).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			out = append(out, b)
		}
	}
	return out, nil
}

// purgeFile deletes a trashed file and its history.
func purgeFile(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	var trashed bool
	if err := tx.QueryRowContext(ctx, `SELECT trashed FROM drive_files WHERE id=?`, id).Scan(&trashed); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrDenied
		}
		return nil, err
	}
	if !trashed {
		return nil, fmt.Errorf("%w: move to trash first", ErrConflict)
	}
	blobs, err := column(ctx, tx, `SELECT DISTINCT blob FROM drive_versions WHERE file_id=?`, id)
	if err != nil {
		return nil, err
	}
	// Euro-Office is removed (D10); its rows go with the file until a schema version drops them.
	for _, q := range []string{
		`DELETE FROM drive_editor_saves WHERE key IN (SELECT key FROM drive_editor_documents WHERE file_id=?)`,
		`DELETE FROM drive_editor_documents WHERE file_id=?`,
		`DELETE FROM drive_editor_sessions WHERE file_id=?`,
		`DELETE FROM drive_versions WHERE file_id=?`,
	} {
		if _, err = tx.ExecContext(ctx, q, id); err != nil {
			return nil, err
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM drive_files WHERE id=? AND trashed=true`, id)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, fmt.Errorf("%w: file changed during purge", ErrConflict)
	}
	return unreferenced(ctx, tx, blobs)
}

func purgeVersion(ctx context.Context, tx *sql.Tx, id string, revision, current int64) ([]string, error) {
	if revision >= current {
		return nil, ErrInvalid
	}
	var blob string
	if err := tx.QueryRowContext(ctx, `SELECT blob FROM drive_versions WHERE file_id=? AND revision=?`, id, revision).Scan(&blob); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrInvalid
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_versions WHERE file_id=? AND revision=?`, id, revision); err != nil {
		return nil, err
	}
	return unreferenced(ctx, tx, []string{blob})
}

// purgeSet deletes the files that files selects (a constant query for their IDs; args are its
// numbered parameters) with their history, in a fixed number of statements however many files
// they are, and returns the blobs nothing names afterwards. As in unreferenced, a copy or restore
// committed after it sees the blob gone and fails. The caller has checked that they may go.
func purgeSet(ctx context.Context, tx *sql.Tx, files string, args ...any) (blobs []string, counts string, n int64, err error) {
	blobs, err = column(ctx, tx, `SELECT m.blob FROM (SELECT blob,COUNT(*) AS n FROM drive_versions WHERE file_id IN (`+files+`) GROUP BY blob) m
WHERE m.n=(SELECT COUNT(*) FROM drive_versions o WHERE o.blob=m.blob)`, args...)
	if err != nil {
		return nil, "", 0, err
	}
	counts, err = runArgs(ctx, tx, []step{
		// Rows left by the removed Euro-Office (D10), until a schema version drops the tables.
		{"", `DELETE FROM drive_editor_saves WHERE key IN (SELECT key FROM drive_editor_documents WHERE file_id IN (` + files + `))`},
		{"", `DELETE FROM drive_editor_documents WHERE file_id IN (` + files + `)`},
		{"", `DELETE FROM drive_editor_sessions WHERE file_id IN (` + files + `)`},
		{"versions", `DELETE FROM drive_versions WHERE file_id IN (` + files + `)`},
	}, args...)
	if err != nil {
		return nil, "", 0, err
	}
	n, err = rowsAffected(tx.ExecContext(ctx, `DELETE FROM drive_files WHERE id IN (`+files+`)`, args...))
	return blobs, fmt.Sprintf("%s files=%d", counts, n), n, err
}

// purgeBatch deletes the next eraseBatch files of a workspace that nobody can reach any more, and
// returns how many they were.
func purgeBatch(ctx context.Context, tx *sql.Tx, workspace string) (blobs []string, n int64, err error) {
	blobs, _, n, err = purgeSet(ctx, tx, `SELECT f.id FROM drive_files f WHERE f.workspace=?1 ORDER BY f.id LIMIT `+strconv.Itoa(eraseBatch), workspace)
	return blobs, n, err
}

func (s *Store) PurgeFile(ctx context.Context, user, id string) ([]string, error) {
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		blobs = nil
		var workspace, parent string
		var trashed bool
		if err := tx.QueryRowContext(ctx, `SELECT workspace,parent,trashed FROM drive_files WHERE id=?`, id).Scan(&workspace, &parent, &trashed); err != nil {
			if err == sql.ErrNoRows {
				return ErrDenied
			}
			return err
		}
		// Authorized through the parent, without the file's own share, as trash is: a share on
		// the file never lets its holder destroy the owner's file.
		if err := authorizeItem(ctx, tx, user, workspace, parent, "", 3); err != nil {
			return err
		}
		if !trashed {
			return fmt.Errorf("%w: move to trash first", ErrConflict)
		}
		var err error
		if blobs, err = purgeFile(ctx, tx, id); err != nil {
			return err
		}
		return event(ctx, tx, user, "file.purged", id)
	})
	if err != nil {
		return nil, err
	}
	return blobs, nil
}

func (s *Store) PurgeFolder(ctx context.Context, user, id string) ([]string, error) {
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		blobs = nil
		var workspace, parent string
		var trashed bool
		if err := tx.QueryRowContext(ctx, `SELECT workspace,parent,trashed FROM drive_folders WHERE id=?`, id).Scan(&workspace, &parent, &trashed); err != nil {
			if err == sql.ErrNoRows {
				return ErrDenied
			}
			return err
		}
		// Authorized through the parent, as trash is: a share on the folder never lets its
		// holder destroy the owner's folder.
		if err := authorizeItem(ctx, tx, user, workspace, parent, "", 3); err != nil {
			return err
		}
		if !trashed {
			return fmt.Errorf("%w: move to trash first", ErrConflict)
		}
		tree := treeFolders(`d.trashed=true`)
		var live int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_files WHERE workspace=?2 AND trashed=false AND parent IN (`+tree+`))+(SELECT COUNT(*) FROM drive_folders WHERE workspace=?2 AND trashed=false AND parent IN (`+tree+`))`, id, workspace).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return fmt.Errorf("%w: folder has live items", ErrConflict)
		}
		var err error
		if blobs, _, _, err = purgeSet(ctx, tx, `SELECT f.id FROM drive_files f WHERE f.workspace=?2 AND f.parent IN (`+tree+`)`, id, workspace); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM drive_folders WHERE workspace=?2 AND id IN (`+tree+`)`, id, workspace); err != nil {
			return err
		}
		return event(ctx, tx, user, "folder.purged", id)
	})
	if err != nil {
		return nil, err
	}
	return blobs, nil
}

func (s *Store) PurgeVersion(ctx context.Context, user, id string, revision int64) ([]string, error) {
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		blobs = nil
		var workspace, parent string
		var current int64
		if err := tx.QueryRowContext(ctx, `SELECT workspace,parent,revision FROM drive_files WHERE id=?`, id).Scan(&workspace, &parent, &current); err != nil {
			if err == sql.ErrNoRows {
				return ErrDenied
			}
			return err
		}
		// Through the parent, without the file's own share, like PurgeFile.
		if err := authorizeItem(ctx, tx, user, workspace, parent, "", 3); err != nil {
			return err
		}
		var err error
		if blobs, err = purgeVersion(ctx, tx, id, revision, current); err != nil {
			return err
		}
		return event(ctx, tx, user, "version.purged", fmt.Sprintf("%s:%d", id, revision))
	})
	if err != nil {
		return nil, err
	}
	return blobs, nil
}
