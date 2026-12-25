package drive

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// People folders: a folder that people of one org share, multi-tenant only. It is a vault of the
// kind People and nothing else. It has no workspace and no grants, so every route for plaintext
// and for workspaces, also one in an older release, finds nothing. Who is in it and with which role
// is what its signed head says; drive_people_members follows the head in the same transaction and
// adds only what the head cannot say: who has left.
//
// A member who left, or whose account was erased, still holds the key. From that moment nobody
// writes (ErrKeyChange) until a manager's device has signed them out, which makes a new key. That
// is worked out from the rows each time (keyChangeDue), so no path can forget to say it.

// peopleFoldersSchema is drive schema 66. A vault's kind is fixed. Every record carries the kind
// it was checked as, and the database refuses one of another kind: a replica of an older release
// knows no kinds, so what it would add to a people folder is refused too.
// feed_read is the feed_restored a member confirmed for reading only (ConfirmVaultFeed).
func peopleFoldersSchema(d dialect) string {
	const kinds = `TEXT NOT NULL DEFAULT 'workspace' CHECK(kind IN ('workspace','people'))`
	return `ALTER TABLE drive_vaults ADD COLUMN kind ` + kinds + `;
ALTER TABLE drive_vault_records ADD COLUMN kind ` + kinds + `;
ALTER TABLE drive_vaults ADD COLUMN feed_read BIGINT NOT NULL DEFAULT 0;
CREATE TABLE drive_people_folders(
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, name TEXT NOT NULL, created BIGINT NOT NULL, deleted_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id), FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE TABLE drive_people_members(
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, user_id TEXT NOT NULL, role TEXT NOT NULL, left_at BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,vault_id,user_id), FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_people_members_user ON drive_people_members(org_id,user_id);
` + d.trigger("drive_vaults_kind_fixed", "UPDATE OF kind", "drive_vaults", "NEW.kind<>OLD.kind", errOrg+" the kind of a vault is immutable") +
		d.trigger("drive_vault_records_kind", "INSERT", "drive_vault_records", "NEW.kind<>(SELECT kind FROM drive_vaults WHERE org_id=NEW.org_id AND id=NEW.vault_id)", errOrg+" a record of another kind of vault") +
		d.trigger("drive_workspace_vaults_kind", "INSERT", "drive_workspace_vaults", "(SELECT kind FROM drive_vaults WHERE org_id=NEW.org_id AND id=NEW.vault_id)<>'workspace'", errOrg+" a people folder is no workspace")
}

// ErrLastManager refuses the only active manager's leaving a folder that others still use.
var ErrLastManager = fmt.Errorf("%w: choose another manager first", ErrConflict)

// keyChangeDue is true for the folder of row $F (org_id, vault_id) while a member in its head has
// left or has no account any more, as goneMembers says. A paused or disabled member has one.
func keyChangeDue(f string) string {
	return `EXISTS(SELECT 1 FROM drive_people_members km WHERE km.org_id=` + f + `.org_id AND km.vault_id=` + f + `.vault_id
 AND (km.left_at<>0 OR NOT EXISTS(SELECT 1 FROM users ku WHERE ku.id=km.user_id AND ku.org_id=km.org_id AND ` + notErased("ku") + `)))`
}

// peopleMember reads what the head cannot say about user in vault id. In a people folder it is
// ErrMissing for somebody who left it, and for everybody while it is deleted; due is keyChangeDue.
// A vault of another kind has no such row.
func peopleMember(ctx context.Context, q queryer, org, id, user string) (due bool, err error) {
	var deleted, left bool
	err = q.QueryRowContext(ctx, `SELECT f.deleted_at<>0,EXISTS(SELECT 1 FROM drive_people_members m WHERE m.org_id=f.org_id AND m.vault_id=f.vault_id AND m.user_id=? AND m.left_at<>0),`+keyChangeDue("f")+`
 FROM drive_people_folders f WHERE f.org_id=? AND f.vault_id=?`, user, org, id).Scan(&deleted, &left, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err == nil && (deleted || left) {
		err = vault.ErrMissing
	}
	return due, err
}

// vaultKind is the kind of vault id.
func vaultKind(ctx context.Context, q queryer, org, id string) (kind vault.Kind, err error) {
	err = q.QueryRowContext(ctx, `SELECT kind FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&kind)
	return kind, err
}

// followHead makes a people folder's rows say what its new head says. One that left and is no
// longer in the head is forgotten. With a new key, uploads sealed for the old one end.
func followHead(ctx context.Context, tx *sql.Tx, record vault.Record, newKey bool) error {
	had, err := column(ctx, tx, `SELECT user_id FROM drive_people_members WHERE org_id=? AND vault_id=?`, record.Org, record.Vault)
	if err != nil {
		return err
	}
	for _, user := range had {
		if _, ok := record.State.Member(user); !ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_people_members WHERE org_id=? AND vault_id=? AND user_id=?`, record.Org, record.Vault, user); err != nil {
				return err
			}
		}
	}
	for _, m := range record.State.Members {
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_people_members(org_id,vault_id,user_id,role) VALUES(?,?,?,?) ON CONFLICT(org_id,vault_id,user_id) DO UPDATE SET role=excluded.role`,
			record.Org, record.Vault, m.User, m.Role); err != nil {
			return err
		}
	}
	if !newKey {
		return nil
	}
	return endVaultUploads(ctx, tx, record.Org, record.Vault)
}

// leftFolder are the people who left people folder id and are in its head until a manager signs them out.
func leftFolder(ctx context.Context, q RowsQueryer, org, id string) ([]string, error) {
	return column(ctx, q, `SELECT user_id FROM drive_people_members WHERE org_id=? AND vault_id=? AND left_at<>0`, org, id)
}

// forgetRemoved drops the rows of those who had left and whom a replayed record after sequence took
// out: if the new head names them, they were added again.
func forgetRemoved(ctx context.Context, tx *sql.Tx, org, id string, sequence int64) error {
	left, err := leftFolder(ctx, tx, org, id)
	if err != nil || len(left) == 0 {
		return err
	}
	records, err := column(ctx, tx, `SELECT body FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence>?`, org, id, sequence)
	if err != nil {
		return err
	}
	for _, body := range records {
		var record vault.Record
		if err := json.Unmarshal([]byte(body), &record); err != nil {
			return err
		}
		if record.Change != "remove" || !slices.Contains(left, record.Target) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_people_members WHERE org_id=? AND vault_id=? AND user_id=?`, org, id, record.Target); err != nil {
			return err
		}
	}
	return nil
}

// endVaultUploads ends every upload into people folder id: it was sealed for a key that is going.
// The hourly job takes the pieces.
func endVaultUploads(ctx context.Context, tx *sql.Tx, org, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE drive_vault_uploads SET expires=0 WHERE org_id=?1 AND vault_id=?2 AND EXISTS(SELECT 1 FROM drive_people_folders WHERE org_id=?1 AND vault_id=?2)`, org, id)
	return err
}

// PeopleFolder is a people folder as one of its members sees it. Name is the signed, sealed name.
type PeopleFolder struct {
	ID       string `json:"id"`
	Name     string `json:"-"`
	Role     string `json:"role"`
	Members  int    `json:"members"`              // with a place in it and an account that was not erased
	Managers int    `json:"managers"`             // of those, with an active account: one is worth a warning, none a sentence
	Due      bool   `json:"key_change,omitempty"` // keyChangeDue: nobody writes
	Created  int64  `json:"created"`
	Deleted  int64  `json:"deleted,omitempty"` // seen by managers only, who can take it back
}

// PeopleFolders lists the people folders user is in, by ID. A deleted one is listed for its managers.
func (s *Store) PeopleFolders(ctx context.Context, user string) ([]PeopleFolder, error) {
	out := []PeopleFolder{}
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		out = out[:0]
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		staying := `FROM drive_people_members c JOIN users u ON u.id=c.user_id AND u.org_id=c.org_id WHERE c.org_id=f.org_id AND c.vault_id=f.vault_id AND c.left_at=0 AND ` + notErased("u")
		rows, err := tx.QueryContext(ctx, `SELECT f.vault_id,f.name,m.role,f.created,f.deleted_at,`+keyChangeDue("f")+`,
 (SELECT COUNT(*) `+staying+`),(SELECT COUNT(*) `+staying+` AND c.role='manager' AND u.status='active')
 FROM drive_people_members m JOIN drive_people_folders f ON f.org_id=m.org_id AND f.vault_id=m.vault_id
 WHERE m.org_id=? AND m.user_id=? AND m.left_at=0 AND (f.deleted_at=0 OR m.role='manager') ORDER BY f.vault_id`, org, user)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var f PeopleFolder
			if err := rows.Scan(&f.ID, &f.Name, &f.Role, &f.Created, &f.Deleted, &f.Due, &f.Members, &f.Managers); err != nil {
				return err
			}
			out = append(out, f)
		}
		return rows.Err()
	})
	return out, err
}

// PeopleMember is a member of a people folder. State says whether they can open it now: "active",
// "paused", "off" (the account is disabled), "left", or "gone" (it was erased, so there is no name).
type PeopleMember struct {
	User    string `json:"user_id"`
	Name    string `json:"name"`
	Address string `json:"address"` // the mail address, else the username
	Role    string `json:"role"`
	State   string `json:"state"`
}

// PeopleFolderMembers lists the members in the folder's head, for any member.
func (s *Store) PeopleFolderMembers(ctx context.Context, user, id string) ([]PeopleMember, error) {
	out := []PeopleMember{}
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		out = out[:0]
		record, _, err := vaultAccess(ctx, tx, user, id, roleRank[vault.Reader])
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT m.user_id,COALESCE(NULLIF(u.display_name,''),u.username,''),COALESCE(NULLIF(u.email,''),u.username,''),m.role,
 CASE WHEN u.id IS NULL THEN 'gone' WHEN m.left_at<>0 THEN 'left' WHEN u.status IN ('active','`+UserPaused+`') THEN u.status ELSE 'off' END
 FROM drive_people_members m LEFT JOIN users u ON u.id=m.user_id AND u.org_id=m.org_id AND `+notErased("u")+` WHERE m.org_id=? AND m.vault_id=? ORDER BY m.user_id`, record.Org, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m PeopleMember
			if err := rows.Scan(&m.User, &m.Name, &m.Address, &m.Role, &m.State); err != nil {
				return err
			}
			out = append(out, m)
		}
		if err := rows.Err(); err != nil || len(out) > 0 {
			return err
		}
		return vault.ErrMissing // a vault of another kind
	})
	return out, err
}

// nameFolder stores name, signed by user with key against the folder's current head.
func nameFolder(ctx context.Context, tx *sql.Tx, user string, name vault.FolderName, head vault.Head, record vault.Record, signer *hybridsig.PublicKey) error {
	if name.Org != record.Org || name.Vault != record.Vault || name.Signer != user {
		return vault.ErrInvalid
	}
	if name.Head != head || name.Generation != record.State.Generation {
		return vault.ErrConflict
	}
	if err := name.Verify(signer); err != nil {
		return err
	}
	body, err := json.Marshal(name)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO drive_people_folders(org_id,vault_id,name,created) VALUES(?,?,?,?) ON CONFLICT(org_id,vault_id) DO UPDATE SET name=excluded.name`,
		record.Org, record.Vault, string(body), time.Now().Unix())
	return err
}

// RenamePeopleFolder replaces the folder's name. A manager only, and like every write not while a
// key change is due or, after a restore, before a manager has confirmed the list of people.
func (s *Store) RenamePeopleFolder(ctx context.Context, user string, name vault.FolderName) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		record, head, err := vaultAccess(ctx, tx, user, name.Vault, roleRank[vault.Manager])
		if err != nil {
			return err
		}
		if kind, err := vaultKind(ctx, tx, record.Org, name.Vault); err != nil || kind != vault.People {
			return cmp.Or(err, vault.ErrMissing)
		}
		if err := vaultFeedOpen(ctx, tx, record.Org, name.Vault); err != nil {
			return err
		}
		key, err := vaultUserKey(ctx, tx, record.Org, user)
		if err != nil {
			return err
		}
		if m, _ := record.State.Member(user); m.Fingerprint != key.Fingerprint() {
			return vault.ErrConflict
		}
		signer, err := hybridsig.ParsePublicKey(key.Signing)
		if err != nil {
			return err
		}
		if err := nameFolder(ctx, tx, user, name, head, record, signer); err != nil {
			return err
		}
		return event(WithOrg(ctx, record.Org), tx, user, "folder.renamed", name.Vault)
	})
}

// LeavePeopleFolder ends the caller's access at once; the key they still hold makes a key change
// due (keyChangeDue). The only active manager must name another first. The last person with a
// place in the folder deletes it by leaving; deleted says so.
// Leaving again changes nothing. A restored vault must first have its list of members back: whoever is
// the last in the restored one may not be.
func (s *Store) LeavePeopleFolder(ctx context.Context, user, id string) (deleted bool, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		deleted = false
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		if err := s.lockVault(ctx, tx, org, id); err != nil {
			return err
		}
		var role string
		var left, gone int64
		err = tx.QueryRowContext(ctx, `SELECT m.role,m.left_at,f.deleted_at FROM drive_people_members m JOIN drive_people_folders f ON f.org_id=m.org_id AND f.vault_id=m.vault_id WHERE m.org_id=? AND m.vault_id=? AND m.user_id=?`, org, id, user).Scan(&role, &left, &gone)
		if errors.Is(err, sql.ErrNoRows) || err == nil && gone != 0 {
			return vault.ErrMissing
		}
		if err != nil || left != 0 {
			return err
		}
		if err := vaultWritable(ctx, tx, org, id); err != nil {
			return err
		}
		// Of the others: who still has a place, and which of them can manage the folder today.
		var stay, managers int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN m.role='manager' AND u.status='active' THEN 1 ELSE 0 END),0) FROM drive_people_members m JOIN users u ON u.id=m.user_id AND u.org_id=m.org_id
 WHERE m.org_id=? AND m.vault_id=? AND m.user_id<>? AND m.left_at=0 AND `+notErased("u"), org, id, user).Scan(&stay, &managers); err != nil {
			return err
		}
		ctx := WithOrg(ctx, org)
		switch {
		case stay == 0:
			deleted = true
			return deletePeopleFolder(ctx, tx, user, org, id)
		case role == vault.Manager && managers == 0:
			return ErrLastManager
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_people_members SET left_at=? WHERE org_id=? AND vault_id=? AND user_id=?`, time.Now().Unix(), org, id, user); err != nil {
			return err
		}
		if err := endVaultUploads(ctx, tx, org, id); err != nil {
			return err
		}
		return event(ctx, tx, user, "folder.left", id)
	})
	return deleted, err
}

func deletePeopleFolder(ctx context.Context, tx *sql.Tx, user, org, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE drive_people_folders SET deleted_at=? WHERE org_id=? AND vault_id=?`, time.Now().Unix(), org, id); err != nil {
		return err
	}
	if err := endVaultUploads(ctx, tx, org, id); err != nil {
		return err
	}
	return event(ctx, tx, user, "folder.deleted", id)
}

// SetPeopleFolderDeleted deletes a people folder, or takes that back. A manager only, also while a
// key change is due. A deleted folder opens for nobody and is purged after the trash age
// (PurgePeopleFolders). A restored vault is not deleted before it has its list of members back. It can
// be taken back before: nobody gives the list back to a deleted folder.
func (s *Store) SetPeopleFolderDeleted(ctx context.Context, user, id string, deleted bool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		if err := s.lockVault(ctx, tx, org, id); err != nil {
			return err
		}
		var role string
		var at int64
		err = tx.QueryRowContext(ctx, `SELECT m.role,f.deleted_at FROM drive_people_members m JOIN drive_people_folders f ON f.org_id=m.org_id AND f.vault_id=m.vault_id WHERE m.org_id=? AND m.vault_id=? AND m.user_id=? AND m.left_at=0`, org, id, user).Scan(&role, &at)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return vault.ErrMissing
		case err != nil:
			return err
		case role != vault.Manager && at != 0:
			return vault.ErrMissing // it is not in their list either
		case role != vault.Manager:
			return vault.ErrDenied
		case (at != 0) == deleted:
			return nil
		}
		ctx := WithOrg(ctx, org)
		if deleted {
			if err := vaultWritable(ctx, tx, org, id); err != nil {
				return err
			}
			return deletePeopleFolder(ctx, tx, user, org, id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_people_folders SET deleted_at=0 WHERE org_id=? AND vault_id=?`, org, id); err != nil {
			return err
		}
		return event(ctx, tx, user, "folder.restored", id)
	})
}

// PurgePeopleFolders removes people folders deleted more than days ago (0 = never), and returns the
// blobs to remove after commit. Those of a suspended org wait (orgRetains), and after a restore each
// has all its time again, as a workspace has (PurgeDeletedWorkspaces). A folder that fails is left for
// the next run, and its error returned once the others are done.
func (s *Store) PurgePeopleFolders(ctx context.Context, at time.Time, days int) ([]OrgBlob, error) {
	if days <= 0 {
		return nil, nil
	}
	expired := `FROM drive_people_folders f JOIN drive_vaults v ON v.org_id=f.org_id AND v.id=f.vault_id
WHERE f.deleted_at<>0 AND f.deleted_at<? AND v.restored<=? AND v.feed_restored<=? AND ` + orgRetains("f")
	before := at.Add(-time.Duration(days) * 24 * time.Hour)
	args := []any{before.Unix(), before.UnixMilli(), before.UnixMilli()}
	rows, err := s.db.QueryContext(ctx, `SELECT f.org_id,f.vault_id `+expired+` ORDER BY f.deleted_at`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var due [][2]string
	for rows.Next() {
		var f [2]string
		if err := rows.Scan(&f[0], &f[1]); err != nil {
			return nil, err
		}
		due = append(due, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	var blobs []OrgBlob
	var errs []error
	for _, f := range due {
		org, id := f[0], f[1]
		var b []string
		err := s.transaction(ctx, func(tx *sql.Tx) error {
			b = nil
			if err := s.lockVault(ctx, tx, org, id); err != nil {
				return err
			}
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 `+expired+` AND f.org_id=? AND f.vault_id=?`, append(args, org, id)...).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return nil // taken back meanwhile
			}
			if err != nil {
				return err
			}
			if b, err = dropVault(ctx, tx, org, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET report_due=1 WHERE id=?`, org); err != nil {
				return err
			}
			return event(WithOrg(ctx, org), tx, "system", "folder.purged", id)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("folder %s: %w", id, err))
			if ctx.Err() != nil {
				break
			}
			continue // a rolled-back purge still references b
		}
		blobs = append(blobs, inOrg(org, b)...)
	}
	return blobs, errors.Join(errs...)
}

// peopleRecord applies what only a people folder asks of a record. Nobody takes themself out or
// lowers their own role: leaving does that, and it knows whether another manager is there. While the
// folders are off, nobody gets in.
func (s *Store) peopleRecord(record vault.Record) error {
	if record.Target == record.Signer && slices.Contains([]string{"remove", "role"}, record.Change) {
		return vault.ErrDenied
	}
	if !s.tenancy.PeopleFolders && slices.Contains([]string{"create", "add"}, record.Change) {
		return vault.ErrDenied
	}
	return nil
}
