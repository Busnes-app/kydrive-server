package drive

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// RowsQueryer is a database, a connection or a transaction.
type RowsQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func column(ctx context.Context, q RowsQueryer, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// subtree returns root and every descendant folder matching cond, a constant SQL condition
// over alias d. UNION stops on a cycle left by older data.
func subtree(ctx context.Context, tx *sql.Tx, root, cond string, args ...any) ([]string, error) {
	return column(ctx, tx, `WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT d.id FROM drive_folders d JOIN tree t ON d.parent=t.id WHERE `+cond+`) SELECT id FROM tree`, append([]any{root}, args...)...)
}

// SetFolderTrash trashes a folder and everything live beneath it as one batch, or restores
// exactly that batch. Items trashed earlier stay in the trash. A folder whose parent is
// still trashed comes back at the workspace root.
func (s *Store) SetFolderTrash(ctx context.Context, user, id string, trash bool) error {
	return s.setFolderTrash(ctx, user, id, trash, nil)
}

// SetFolderTrashSince is SetFolderTrash on the condition that nothing in the folder's live
// subtree changed after head, the workspace change-log position the caller last saw (a desktop
// client's cursor). A change row after head naming the folder or a live folder or file beneath
// it, or a head below the pruned floor, is ErrConflict and changes nothing.
func (s *Store) SetFolderTrashSince(ctx context.Context, user, id string, trash bool, head int64) error {
	if head < 0 {
		return ErrInvalid
	}
	return s.setFolderTrash(ctx, user, id, trash, &head)
}

func (s *Store) setFolderTrash(ctx context.Context, user, id string, trash bool, head *int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var workspace, parent, batch string
		var trashed bool
		if err := tx.QueryRowContext(ctx, `SELECT workspace,parent,trash_batch,trashed FROM drive_folders WHERE id=?`, id).Scan(&workspace, &parent, &batch, &trashed); err != nil {
			if err == sql.ErrNoRows {
				return ErrDenied
			}
			return err
		}
		// Authorized through the parent: a share on the folder itself does not let its holder
		// trash or restore the owner's folder.
		if err := authorizeItem(ctx, tx, user, workspace, parent, "", 2); err != nil {
			return err
		}
		if trashed == trash {
			return ErrConflict
		}
		if head != nil {
			var changed bool
			if err := tx.QueryRowContext(ctx, `WITH RECURSIVE tree(id) AS (SELECT ? UNION SELECT d.id FROM drive_folders d JOIN tree t ON d.parent=t.id WHERE d.trashed=false)
SELECT ? < (SELECT COALESCE(MAX(seq),0) FROM drive_change_floor WHERE workspace=?) OR EXISTS(SELECT 1 FROM drive_changes c WHERE c.workspace=? AND c.seq>? AND (c.item IN (SELECT id FROM tree) OR c.item IN (SELECT f.id FROM drive_files f JOIN tree t ON f.parent=t.id WHERE f.trashed=false)))`,
				id, *head, workspace, workspace, *head).Scan(&changed); err != nil {
				return err
			}
			if changed {
				return fmt.Errorf("%w: folder changed since head", ErrConflict)
			}
		}
		if err := change(ctx, tx, workspace, "folder", id); err != nil {
			return err
		}
		if trash {
			tree, err := subtree(ctx, tx, id, `d.trashed=false`)
			if err != nil {
				return err
			}
			batch, stamp := uuid.NewString(), now()
			for _, folder := range tree {
				if _, err = tx.ExecContext(ctx, `UPDATE drive_folders SET trashed=true,trashed_at=?,trash_batch=? WHERE id=?`, stamp, batch, folder); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `UPDATE drive_files SET trashed=true,trashed_at=?,trash_batch=? WHERE parent=? AND trashed=false`, stamp, batch, folder); err != nil {
					return err
				}
			}
			return event(ctx, tx, user, "folder.trashed", id)
		}
		tree, err := subtree(ctx, tx, id, `d.trash_batch=?`, batch)
		if err != nil {
			return err
		}
		if parent != "" {
			var live int
			if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND trashed=false`, parent).Scan(&live); err != nil {
				return err
			}
			if live == 0 {
				// It comes back at the workspace root, so it needs editor rights there.
				if err = authorizeItem(ctx, tx, user, workspace, "", "", 2); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `UPDATE drive_folders SET parent='' WHERE id=?`, id); err != nil {
					return err
				}
			}
		}
		for _, folder := range tree {
			if _, err = tx.ExecContext(ctx, `UPDATE drive_files SET trashed=false,trashed_at='',trash_batch='' WHERE parent=? AND trash_batch=?`, folder, batch); err != nil {
				return restoreErr(err)
			}
			if _, err = tx.ExecContext(ctx, `UPDATE drive_folders SET trashed=false,trashed_at='',trash_batch='' WHERE id=?`, folder); err != nil {
				return restoreErr(err)
			}
		}
		return event(ctx, tx, user, "folder.restored", id)
	})
}

func restoreErr(err error) error {
	if uniqueViolation(err) {
		return fmt.Errorf("%w: name exists", ErrConflict)
	}
	return err
}
