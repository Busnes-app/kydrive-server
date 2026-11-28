package drive

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// ownerLabel prefers the live account name, then the name kept for a deleted account.
const ownerLabel = `COALESCE(NULLIF(u.display_name,''),NULLIF(u.username,''),NULLIF(p.owner_name,''),'a removed account')`

// handoverFolder creates "Handover from <owner> <date>" at the target root, numbering it when taken.
func (s *Store) handoverFolder(ctx context.Context, tx *sql.Tx, id, workspace, owner string) error {
	date := time.Now().UTC().Format(time.DateOnly)
	base := "Handover from " + owner + " " + date
	if !ValidName(base + " (100)") {
		base = "Handover from a removed account " + date
	}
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
