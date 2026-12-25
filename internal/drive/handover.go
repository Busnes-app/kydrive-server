package drive

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// handoverNames is how many of one day's folders are numbered.
const handoverNames = 20

// handoverFolder returns the folder at the root of workspace, an heir's My files, for what an erased
// member shared with them, and creates it for the first item: "Handover from a removed account <date>".
// Its ID comes from the org's key and the two, so the next transaction, or the next run after a crash,
// finds it, and nobody else can tell whose it is. If the heir has thrown it away, moved it or given
// anybody else a way into it meanwhile, there is another: the next item is for them alone. A share, link
// or peer row outlives its folder, so an ID that one of them names is not used again either. A taken name
// is numbered, and past handoverNames marked with the ID, so no erasure ever waits for a name. It never
// names the member: they were erased.
func (s *Store) handoverFolder(ctx context.Context, tx *sql.Tx, keys names, subject, workspace string) (string, error) {
	var id string
	for n := 0; ; n++ {
		mac, err := hex.DecodeString(keys.hmac(fmt.Sprintf("handover\x00%s\x00%s\x00%d", subject, workspace, n)))
		if err != nil {
			return "", err
		}
		id = uuid.NewHash(sha256.New(), uuid.Nil, mac, 4).String()
		var open, used, theirs bool // open: somebody else has a way into this ID
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_shares WHERE resource_id=?1)
OR EXISTS(SELECT 1 FROM drive_links WHERE resource_id=?1 AND revoked=0)
OR EXISTS(SELECT 1 FROM drive_peer_folders WHERE folder=?1),
EXISTS(SELECT 1 FROM drive_folders WHERE id=?1),
EXISTS(SELECT 1 FROM drive_folders WHERE id=?1 AND trashed=false AND workspace=?2 AND parent='')`, id, workspace).Scan(&open, &used, &theirs); err != nil {
			return "", err
		}
		if open {
			continue
		}
		if theirs {
			return id, nil
		}
		if !used {
			break
		}
	}
	base := "Handover from a removed account " + time.Now().UTC().Format(time.DateOnly)
	for n := 1; ; n++ {
		name := base
		switch {
		case n > handoverNames+2:
			return "", fmt.Errorf("%w: name exists", ErrConflict)
		case n > handoverNames+1:
			name = fmt.Sprintf("%s (%s)", base, id)
		case n > handoverNames:
			name = fmt.Sprintf("%s (%.8s)", base, id)
		case n > 1:
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		stored, mac, err := s.sealName(ctx, tx, "drive_folders", id, workspace, name)
		if err != nil {
			return "", err
		}
		err = s.attempt(ctx, tx, func() error {
			_, err := tx.ExecContext(ctx, `INSERT INTO drive_folders(id,workspace,parent,name,name_hmac) VALUES(?,?,?,?,?)`, id, workspace, "", stored, mac)
			return err
		})
		if !uniqueViolation(err) {
			return id, err
		}
	}
}

// freeName returns the stored name and name_hmac under which the item of kind goes on into a folder whose
// live items have the name_hmacs taken: items of one name may come from different folders, and the later
// ones are numbered, as an upload whose name is taken is. One in the trash takes no name.
func freeName(ctx context.Context, tx *sql.Tx, keys names, taken []string, kind, id string) (stored, mac string, err error) {
	table := "drive_" + kind + "s"
	var trashed bool
	if err := tx.QueryRowContext(ctx, `SELECT name,name_hmac,trashed FROM `+table+` WHERE id=?`, id).Scan(&stored, &mac, &trashed); err != nil {
		return "", "", err
	}
	used := make(map[string]bool, len(taken))
	for _, m := range taken {
		used[m] = true
	}
	if trashed || !used[mac] {
		return stored, mac, nil
	}
	name, err := keys.open(table, id, stored)
	if err != nil {
		return "", "", err
	}
	n := 2
	for used[keys.hmac(clashName(name, n))] {
		n++
	}
	return keys.seal(table, id, clashName(name, n))
}
