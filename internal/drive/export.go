package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// orgExportSchema is drive schema 63: the revision of the entry in KyIdentity's list that lets the members
// of an org that is not active sign in to take their data out (suitedir.Org.Export), 0 for none; it counts
// only while the org is at that revision, so a server that doesn't know the column ends it with the next
// entry. And whether a device was linked
// from such a sign-in. The device keeps that itself: its session's row may go before it does.
// export_until is when that ends because the org is deleted (Unix seconds), 0 while unknown.
// The index lets an erasure read the shares of one workspace alone (heirShares).
const orgExportSchema = `ALTER TABLE drive_orgs ADD COLUMN export_allowed BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_orgs ADD COLUMN export_until BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN export_only BIGINT NOT NULL DEFAULT 0;
CREATE INDEX drive_shares_workspace ON drive_shares(workspace);`

// ErrExportOnly refuses a browser linked from an export-only sign-in on any route but the reads
// it may use (WithExportReads).
var ErrExportOnly = errors.New("drive: only the export of a person's data is available")

type exportReadsKey struct{}
type exportKey struct{}

// WithExportReads admits a browser linked from an export-only sign-in to DeviceAuth. Only a route
// that changes nothing passes it.
func WithExportReads(ctx context.Context) context.Context {
	return context.WithValue(ctx, exportReadsKey{}, true)
}

// WithExport makes the reads under ctx ask for exportPrincipal instead of activePrincipal: the
// caller is such a browser (DevicePrincipal.ExportOnly) or an export-only session. Only reads look
// at it (memberSQL); every write still asks for an active principal, which an export-only
// caller's org never gives.
func WithExport(ctx context.Context) context.Context {
	return context.WithValue(ctx, exportKey{}, true)
}

// Exporting reports whether ctx is an export-only caller's (WithExport).
func Exporting(ctx context.Context) bool { return ctx.Value(exportKey{}) != nil }

// memberSQL is the principal test of a read under ctx for user, a column reference.
func memberSQL(ctx context.Context, user string) string {
	if Exporting(ctx) {
		return exportPrincipal(user)
	}
	return activePrincipal(user)
}

// exportSessionSQL is true when session, a column reference to a session token hash, is an
// export-only one.
func exportSessionSQL(session string) string {
	return `EXISTS(SELECT 1 FROM sessions xs WHERE xs.token_hash=` + session + ` AND xs.export_only)`
}

// liveExportSQL is true when it also has no logout's fence. What a new device is asks exportSessionSQL: one
// that a logout is just ending must never pass for an ordinary sign-in.
func liveExportSQL(session string) string {
	return `EXISTS(SELECT 1 FROM sessions WHERE sessions.token_hash=` + session + ` AND sessions.export_only AND NOT ` + SessionFencedSQL + `)`
}

// ExportPrincipal is the sole exception to activePrincipal: an active member whose org is
// scheduled for deletion, or suspended while KyIdentity still allows the export, enabled for Drive
// and freshly mirrored. It grants no ordinary access.
func (s *Store) ExportPrincipal(ctx context.Context, user string) (bool, error) {
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT `+exportPrincipal("?"), user).Scan(&ok)
	return ok, err
}

// ExportUntil is when user's org is deleted, for the export page to show; zero while KyIdentity named
// no date.
func (s *Store) ExportUntil(ctx context.Context, user string) (time.Time, error) {
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT o.export_until FROM users u JOIN drive_orgs o ON o.id=u.org_id WHERE u.id=?`, user).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) || err == nil && at == 0 {
		return time.Time{}, nil
	}
	return time.Unix(at, 0).UTC(), err
}

// ExportPrincipalSQL is ExportPrincipal as a boolean SQL expression of the user ID expression
// user, for a caller that reads it together with other rows.
func ExportPrincipalSQL(user string) string { return exportPrincipal(user) }

func exportPrincipal(user string) string {
	return `(` + multiTenantSQL + ` AND EXISTS(SELECT 1 FROM users u JOIN drive_orgs o ON o.id=u.org_id WHERE u.id=` + user + ` AND u.status='active' AND ` + orgStanding("o", `(o.status='deletion_scheduled' OR o.status='suspended' AND o.export_allowed>0 AND o.export_allowed=o.revision)`) + `))`
}

// PersonalExport is a snapshot of the caller's own My files, including trash and every
// retained version. The manifest records hierarchy; ID/revision paths avoid name collisions.
// No workspace selector, staff override, share or link can expand this selection.
type PersonalExport struct {
	Folders  []Folder   `json:"folders"`
	Files    []File     `json:"files"`
	Versions []Version  `json:"versions"`
	Entries  []ZipEntry `json:"-"`
}

func (s *Store) PersonalExport(ctx context.Context, user string, maxBytes int64) (PersonalExport, error) {
	var out PersonalExport
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); service || narrowed(ctx) {
		return out, ErrDenied
	}
	if !s.Multi() {
		return out, ErrNotFound
	}
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		out = PersonalExport{Folders: []Folder{}, Files: []File{}, Versions: []Version{}}
		var ok bool
		var bar Bar
		if err := tx.QueryRowContext(ctx, `SELECT `+activePrincipal("?1")+` OR `+exportPrincipal("?1")+`,`+userBar("?1"), user).Scan(&ok, &bar); err != nil {
			return err
		}
		if !ok {
			return bar.Or(ErrDenied)
		}
		var ws string
		err := tx.QueryRowContext(ctx, `SELECT p.workspace FROM drive_personal_workspaces p JOIN drive_workspaces w ON w.id=p.workspace WHERE p.owner=? AND w.org_id=`+userOrg("?"), user, user).Scan(&ws)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // Do not create a workspace just to export an empty account.
		}
		if err != nil {
			return err
		}
		nk, err := s.namesOf(ctx, tx, workspaceOrg("?"), ws)
		if err != nil {
			return err
		}
		keys, err := s.keysOf(ctx, tx, workspaceOrg("?"), ws)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT d.id,d.parent,d.name,d.trashed FROM drive_folders d JOIN drive_workspaces w ON w.id=d.workspace WHERE w.id=? AND w.org_id=`+userOrg("?")+` ORDER BY d.id`, ws, user)
		if err != nil {
			return err
		}
		for rows.Next() {
			f := Folder{Workspace: ws}
			var stored string
			if err = rows.Scan(&f.ID, &f.Parent, &stored, &f.Trashed); err == nil {
				f.Name, err = nk.open("drive_folders", f.ID, stored)
			}
			if err != nil {
				rows.Close()
				return err
			}
			out.Folders = append(out.Folders, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, `SELECT f.id,f.parent,f.name,f.revision,f.trashed,v.revision,v.blob,v.digest,v.size,v.created,v.mtime,v.sealed FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace JOIN drive_versions v ON v.file_id=f.id WHERE w.id=? AND w.org_id=`+userOrg("?")+` ORDER BY f.id,v.revision`, ws, user)
		if err != nil {
			return err
		}
		defer rows.Close()
		var total int64
		for rows.Next() {
			f, v := File{Workspace: ws}, Version{}
			var stored string
			if err := rows.Scan(&f.ID, &f.Parent, &stored, &f.Revision, &f.Trashed, &v.Revision, &v.Blob, &v.Digest, &v.Size, &v.Created, &v.Mtime, &v.Sealed); err != nil {
				return err
			}
			if v.Size > maxBytes-total {
				return ErrTooLarge
			}
			total += v.Size
			if f.Name, err = nk.open("drive_files", f.ID, stored); err != nil {
				return err
			}
			if len(out.Files) == 0 || out.Files[len(out.Files)-1].ID != f.ID {
				out.Files = append(out.Files, f)
			}
			if v.Revision == f.Revision {
				current := &out.Files[len(out.Files)-1]
				current.Size, current.Digest, current.Modified, current.Mtime = v.Size, v.Digest, v.Created, v.Mtime
			}
			v.FileID = f.ID
			out.Versions = append(out.Versions, v)
			modified, _ := time.Parse(time.RFC3339Nano, v.Created)
			out.Entries = append(out.Entries, ZipEntry{Path: fmt.Sprintf("files/%s/%d/%s", f.ID, v.Revision, f.Name), Blob: v.Blob, Sealed: v.Sealed, Size: v.Size, Modified: modified, Keys: keys})
		}
		return rows.Err()
	})
	return out, err
}
