package drive

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// handoverNames is how many of one day's folders are numbered.
const handoverNames = 20

// handoverFolder creates "Handover from a removed account <date>" at the target root. When that is taken
// it is numbered, and past handoverNames marked with its own random ID, so no erasure ever waits for a
// name. It never names the member: they were erased.
func (s *Store) handoverFolder(ctx context.Context, tx *sql.Tx, id, workspace string) error {
	base := "Handover from a removed account " + time.Now().UTC().Format(time.DateOnly)
	for n := 1; ; n++ {
		name := base
		switch {
		case n > handoverNames+2:
			return fmt.Errorf("%w: name exists", ErrConflict)
		case n > handoverNames+1:
			name = fmt.Sprintf("%s (%s)", base, id)
		case n > handoverNames:
			name = fmt.Sprintf("%s (%.8s)", base, id)
		case n > 1:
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
}

// handedOn gives the items one successor gets names that are free among them, as items of one name may
// come from different folders: the later ones are numbered, as an upload whose name is taken is.
type handedOn struct {
	names names
	taken map[string]bool // name_hmac of the live items so far, files and folders alike
	last  map[string]int  // name to the last number given
}

// place returns the stored name and name_hmac under which the item of kind goes on.
func (h *handedOn) place(ctx context.Context, tx *sql.Tx, kind, id string) (stored, mac string, err error) {
	table := "drive_" + kind + "s"
	var trashed bool
	if err := tx.QueryRowContext(ctx, `SELECT name,name_hmac,trashed FROM `+table+` WHERE id=?`, id).Scan(&stored, &mac, &trashed); err != nil {
		return "", "", err
	}
	if trashed {
		return stored, mac, nil // it takes no name
	}
	if h.taken[mac] {
		name, err := h.names.open(table, id, stored)
		if err != nil {
			return "", "", err
		}
		n := max(h.last[name], 1)
		for h.taken[mac] {
			n++
			mac = h.names.hmac(clashName(name, n))
		}
		h.last[name] = n
		if stored, mac, err = h.names.seal(table, id, clashName(name, n)); err != nil {
			return "", "", err
		}
	}
	h.taken[mac] = true
	return stored, mac, nil
}
