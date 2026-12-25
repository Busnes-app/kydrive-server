package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// After a restore, the files saved since the backup are in storage and no row names them any more:
// for SweepOrphans they look like leftovers. So the fence holds the clean-up, in its own transaction,
// until an operator has looked (missing-files) and releases it (release-file-clean-up).

// filesHeldSetting is the server_settings key of that hold: the label of the restore. Any value holds.
const filesHeldSetting = "file_clean_up_held"

// ErrFilesHeld: the clean-up of files that no row names is held since a restore.
var ErrFilesHeld = errors.New("held since a restore")

// FilesHeld is the restore that holds the clean-up, and whether one does.
func FilesHeld(ctx context.Context, q queryer) (restore string, held bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key=?`, filesHeldSetting).Scan(&restore)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return restore, err == nil, err
}

// ReleaseFiles ends the hold of the restore named, and says so in the platform log.
func (s *Store) ReleaseFiles(ctx context.Context, restore, reason string) error {
	entry, err := json.Marshal(map[string]string{"restore": restore, "reason": reason})
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `DELETE FROM server_settings WHERE key=? AND value=?`, filesHeldSetting, restore)
		if err != nil {
			return err
		}
		if n, err := r.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			held, any, err := FilesHeld(ctx, tx)
			switch {
			case err != nil:
				return err
			case any:
				return fmt.Errorf("the clean-up is held for the restore %q, not for %q", held, restore)
			}
			return errors.New("the clean-up is not held")
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,NULL)`,
			uuid.NewString(), "system:operator-cli", "platform.files_released", string(entry), now())
		return err
	})
}
