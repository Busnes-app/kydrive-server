package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/google/uuid"
)

// After a restore, the files saved since the backup are in storage and no row names them any more:
// for SweepOrphans they look like leftovers. So the fence holds the clean-up, in its own transaction,
// until an operator has looked (missing-files) and releases it (release-file-clean-up). It holds
// ReconcileWrites too: a file that was being written at the backup is recorded there as unclear.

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

// HeldFiles is what release-file-clean-up reports before it releases anything.
type HeldFiles struct {
	Cells     []string // the cells this database served
	Restore   string   // the restore that holds the clean-up; Held says whether one does
	Held      bool
	Fence     *RestoredFence // the last restore fenced here, usually that one
	Replaying bool           // KyIdentity's lists are still read again from the start
}

// ReadHeldFiles reads it. q may be read-only, and of another release's schema.
func ReadHeldFiles(ctx context.Context, q interface {
	queryer
	RowsQueryer
}) (h HeldFiles, err error) {
	if h.Cells, err = column(ctx, q, `SELECT cell FROM drive_cells ORDER BY cell`); err != nil {
		return h, err
	}
	if h.Restore, h.Held, err = FilesHeld(ctx, q); err != nil {
		return h, err
	}
	if h.Fence, err = ReadRestoredFence(ctx, q); err != nil {
		return h, err
	}
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_settings WHERE key=?)`, RestoreReplaySetting).Scan(&h.Replaying)
	return h, err
}

// Refusal is why the hold of the restore named can't be released now, or nil. During the replay the
// database still lacks what KyIdentity deleted and erased since the backup.
func (h HeldFiles) Refusal(restore string) error {
	switch {
	case !h.Held:
		return errors.New("the clean-up is not held")
	case h.Restore != restore:
		return fmt.Errorf("the clean-up is held for the restore %q, not for %q", h.Restore, restore)
	case h.Replaying:
		return errors.New("the servers still read KyIdentity's lists from the start, or none runs yet; try again when customers are served")
	}
	return nil
}

// ReleaseFiles ends the hold of the restore named, and says so in the platform log. It works on the
// database as it is, without opening a store: that would change the schema, and take the fence's mark
// (ForgetFenceMark) also when this is refused.
func ReleaseFiles(ctx context.Context, db *sql.DB, restore, reason string) error {
	entry, err := json.Marshal(map[string]string{"restore": restore, "reason": reason})
	if err != nil {
		return err
	}
	return (&Store{db: db, pg: qmark.Is(db)}).transaction(ctx, func(tx *sql.Tx) error {
		h, err := ReadHeldFiles(ctx, tx)
		if err != nil {
			return err
		}
		if err := h.Refusal(restore); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM server_settings WHERE key IN (?,?)`, filesHeldSetting, restoredFenceMark); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,NULL)`,
			uuid.NewString(), "system:operator-cli", "platform.files_released", string(entry), now())
		return err
	})
}
