package drive

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// Stored is one row that names stored bytes: a file version, a vault version, an editor
// checkpoint or a public link.
type Stored struct {
	Kind     string // file, vault, checkpoint or link
	Org      string
	Home     string // the org's home cell; "" on a single-tenant install
	ID       string // of the file or link
	Revision int64  // 0 without one
	Current  bool   // not an older version
	Blob     string
	Saved    string // when: RFC 3339 for a file, Unix seconds for a link, "" if not recorded
}

// Each query pages by (?1,?2), the last row's key, 200 rows at a time; still asks whether the
// blob ?1 is still named.
var storedKinds = []struct{ kind, query, still string }{
	{"file", `SELECT v.file_id,v.revision,w.org_id,COALESCE(o.home_region,''),v.file_id,v.revision,v.revision=f.revision,v.blob,v.created
FROM drive_versions v JOIN drive_files f ON f.id=v.file_id JOIN drive_workspaces w ON w.id=f.workspace LEFT JOIN drive_orgs o ON o.id=w.org_id
WHERE (v.file_id,v.revision)>(?1,?2) ORDER BY v.file_id,v.revision LIMIT 200`,
		`SELECT EXISTS(SELECT 1 FROM drive_versions WHERE blob=?1)`},
	{"vault", `SELECT v.blob,1,v.org_id,COALESCE(o.home_region,''),v.file_id,v.revision,
NOT EXISTS(SELECT 1 FROM drive_vault_versions n WHERE n.org_id=v.org_id AND n.vault_id=v.vault_id AND n.file_id=v.file_id AND n.revision>v.revision),v.blob,''
FROM drive_vault_versions v LEFT JOIN drive_orgs o ON o.id=v.org_id WHERE (v.blob,1)>(?1,?2) ORDER BY v.blob LIMIT 200`,
		`SELECT EXISTS(SELECT 1 FROM drive_vault_versions WHERE blob=?1)`},
	{"checkpoint", `SELECT x.blob,1,b.org_id,COALESCE(o.home_region,''),b.file_id,0,true,x.checkpoint_object,''
FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b ON b.binding_id=x.binding_id LEFT JOIN drive_orgs o ON o.id=b.org_id
WHERE x.checkpoint_digest IS NOT NULL AND (x.blob,1)>(?1,?2) ORDER BY x.blob LIMIT 200`,
		`SELECT EXISTS(SELECT 1 FROM drive_vault_editor_blobs WHERE checkpoint_object=?1 AND checkpoint_digest IS NOT NULL)`},
	{"link", `SELECT l.id,1,l.org_id,COALESCE(o.home_region,''),l.id,0,true,l.blob,l.created
FROM drive_public_links l LEFT JOIN drive_orgs o ON o.id=l.org_id
WHERE l.blob<>'' AND l.released=0 AND (l.id,1)>(?1,?2) ORDER BY l.id LIMIT 200`,
		`SELECT EXISTS(SELECT 1 FROM drive_public_links WHERE blob=?1 AND released=0)`},
}

// maxUnchecked stops FindMissing: with this many failed questions the store itself is the problem.
const maxUnchecked = 20

// FindMissing calls missing for each row of db that names bytes has does not find, and returns
// how many rows it checked. It asks has at most once per pace, reads the database in short
// read-only transactions, and changes nothing. has failing is told to failed and skipped.
func FindMissing(ctx context.Context, db *sql.DB, pg bool, pace time.Duration, has func(context.Context, Stored) (bool, error), missing func(Stored), failed func(Stored, error)) (checked int, err error) {
	read := func(f func(*sql.Tx) error) error {
		opts := &sql.TxOptions{ReadOnly: true}
		if pg {
			opts.Isolation = sql.LevelReadCommitted
		}
		return qmark.Retry(ctx, func() error {
			tx, err := db.BeginTx(ctx, opts)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			return f(tx)
		})
	}
	if pg {
		var standby bool
		if err := read(func(tx *sql.Tx) error { return tx.QueryRowContext(ctx, `SELECT pg_is_in_recovery()`).Scan(&standby) }); err != nil || standby {
			return 0, errors.Join(err, errStandby)
		}
	}
	tick := time.NewTicker(max(pace, 1))
	defer tick.Stop()
	unchecked := 0
	for _, k := range storedKinds {
		key, revision := "", int64(0)
		for {
			var page []Stored
			var lastKey string // the page's; key and revision stay until read has it
			var last int64
			err := read(func(tx *sql.Tx) error {
				page, lastKey, last = nil, "", 0
				rows, err := tx.QueryContext(ctx, k.query, key, revision)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					s := Stored{Kind: k.kind}
					if err := rows.Scan(&lastKey, &last, &s.Org, &s.Home, &s.ID, &s.Revision, &s.Current, &s.Blob, &s.Saved); err != nil {
						return err
					}
					page = append(page, s)
				}
				return rows.Err()
			})
			if err != nil {
				return checked, err
			}
			if len(page) == 0 {
				break
			}
			key, revision = lastKey, last
			for _, s := range page {
				select {
				case <-ctx.Done():
					return checked, ctx.Err()
				case <-tick.C:
				}
				ok, err := has(ctx, s)
				if err != nil {
					failed(s, err)
					if unchecked++; unchecked == maxUnchecked {
						return checked, errors.New("too many could not be checked")
					}
					continue
				}
				checked++
				if ok {
					continue
				}
				// Gone from both means it was removed on purpose since the page was read.
				var still bool
				if err := read(func(tx *sql.Tx) error { return tx.QueryRowContext(ctx, k.still, s.Blob).Scan(&still) }); err != nil {
					return checked, err
				}
				if still {
					missing(s)
				}
			}
		}
	}
	return checked, nil
}
