package drive

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// handoverFolder creates "Handover from a removed account <date>" at the target root, numbering it when
// taken. It never names the member: they were erased.
func (s *Store) handoverFolder(ctx context.Context, tx *sql.Tx, id, workspace string) error {
	base := "Handover from a removed account " + time.Now().UTC().Format(time.DateOnly)
	for n := 1; n <= 100; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		stored, mac, err := s.sealName(ctx, tx, "drive_folders", id, workspace, name)
		if err != nil {
			return err
		}
		err = s.attempt(ctx, tx, func() error {
			_, err := tx.ExecContext(ctx, `INSERT INTO drive_folders(id,workspace,parent,name,name_hmac) VALUES(?,?,?,?,?)`, id, workspace, "", stored, mac)
			return err
		})
		if !uniqueViolation(err) {
			return err
		}
	}
	return fmt.Errorf("%w: name exists", ErrConflict)
}
