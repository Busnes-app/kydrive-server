package drive

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Workspace vaults (spec 2026-12-04-workspace-vaults.md): a workspace with no files may be
// bound to one fresh vault, for as long as the vault exists. Its members' workspace roles then
// cap their vault roles, and it takes no plaintext.

// workspaceVaultsSchema is drive schema 46. A workspace row cannot go while bound
// (removeWorkspace deletes the binding first); the binding goes with its vault.
func workspaceVaultsSchema(d dialect) string {
	return `CREATE TABLE drive_workspace_vaults(
 workspace TEXT PRIMARY KEY REFERENCES drive_workspaces(id), org_id TEXT NOT NULL REFERENCES drive_orgs(id), vault_id TEXT NOT NULL,
 UNIQUE(org_id,vault_id), FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
` + d.trigger("drive_workspace_vaults_org_fixed", "UPDATE", "drive_workspace_vaults", "NEW.org_id"+d.isNot()+"OLD.org_id OR NEW.workspace"+d.isNot()+"OLD.workspace OR NEW.vault_id"+d.isNot()+"OLD.vault_id", errOrg+" a workspace vault binding is immutable")
}

// ErrEncrypted refuses plaintext into a workspace bound to a vault.
var ErrEncrypted = fmt.Errorf("%w: this workspace is end-to-end encrypted", ErrConflict)

// personalVault reports whether vault id in org is bound to user's own personal workspace (My files).
func personalVault(ctx context.Context, q queryer, org, user, id string) (bool, error) {
	if !vault.ID(id) {
		return false, nil
	}
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM drive_workspace_vaults wv
 JOIN drive_personal_workspaces pw ON pw.workspace=wv.workspace
 JOIN drive_workspaces w ON w.id=wv.workspace AND w.org_id=wv.org_id
 WHERE wv.org_id=? AND wv.vault_id=? AND pw.owner=? AND w.deleted_at=''
)`, org, id, user).Scan(&ok)
	return ok, err
}

// requirePersonalVault refuses a read-only phone link unless vault id is bound to user's own
// personal workspace (My files). Non-phone callers pass through unchanged.
func requirePersonalVault(ctx context.Context, q queryer, org, user, id string) error {
	if !isReadOnlyLink(ctx) {
		return nil
	}
	ok, err := personalVault(ctx, q, org, user, id)
	if err != nil {
		return err
	}
	if !ok {
		return vault.ErrDenied
	}
	return nil
}

// IsPersonalVault reports whether vault id in org is bound to user's own live personal workspace.
func (s *Store) IsPersonalVault(ctx context.Context, org, user, id string) (bool, error) {
	return personalVault(ctx, s.db, org, user, id)
}

// PersonalVaultUploadAllowed reports whether upload session sid is a live session opened by this
// user and device in their own personal encrypted workspace (My files).
func (s *Store) PersonalVaultUploadAllowed(ctx context.Context, org, user, device, sid string) (bool, error) {
	if device == "" || sid == "" {
		return false, nil
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM drive_vault_uploads u
 JOIN drive_workspace_vaults wv ON wv.org_id=u.org_id AND wv.vault_id=u.vault_id
 JOIN drive_personal_workspaces pw ON pw.workspace=wv.workspace
 JOIN drive_workspaces w ON w.id=wv.workspace AND w.org_id=wv.org_id
 WHERE u.id=? AND u.org_id=? AND u.owner=? AND u.device=? AND u.expires>? AND pw.owner=? AND w.deleted_at=''
)`, sid, org, user, device, time.Now().Unix(), user).Scan(&ok)
	return ok, err
}

// plaintextOK refuses plaintext into a bound workspace. fits and moveFits call it, so every
// plaintext write, upload session, copy and move into a workspace meets it; addFolder and
// MoveFolder call it for folder names.
func plaintextOK(ctx context.Context, q queryer, workspace string) error {
	var bound bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_workspace_vaults wv JOIN drive_workspaces w ON w.id=wv.workspace AND w.org_id=wv.org_id WHERE wv.workspace=?)`, workspace).Scan(&bound); err != nil {
		return err
	}
	if bound {
		return ErrEncrypted
	}
	return nil
}

// vaultCeiling is the highest vault role rank user may use in vault id: their rank in the
// workspace the vault is bound to (0 without access), or manager for an unbound vault.
func vaultCeiling(ctx context.Context, q queryer, org, id, user string) (int, error) {
	var rank int
	err := q.QueryRowContext(ctx, `SELECT `+rankAs(memberSQL(ctx, "q.u"), "q.u", "wv.workspace")+` FROM drive_workspace_vaults wv,(SELECT CAST(? AS TEXT) AS u) q WHERE wv.org_id=? AND wv.vault_id=?`, user, org, id).Scan(&rank)
	if errors.Is(err, sql.ErrNoRows) {
		return roleRank[vault.Manager], nil
	}
	return rank, err
}

// boundMembership refuses, in a bound vault, a record not signed by a workspace manager, or
// one that adds, re-roles or re-keys a member to a vault role above their workspace role.
func boundMembership(ctx context.Context, q queryer, org string, record vault.Record) error {
	signer, err := vaultCeiling(ctx, q, org, record.Vault, record.Signer)
	if err != nil {
		return err
	}
	if signer < roleRank[vault.Manager] {
		return vault.ErrDenied
	}
	switch record.Change {
	case "add", "role", "rekey":
		member, _ := record.State.Member(record.Target)
		rank, err := vaultCeiling(ctx, q, org, record.Vault, record.Target)
		if err != nil {
			return err
		}
		if rank == 0 || roleRank[member.Role] > rank {
			return vault.ErrDenied
		}
	}
	return nil
}

// ownVault refuses to bind vault id to somebody's My files unless they made it: they signed its first record,
// with their key of now or an earlier one of their recovery records. The signatures were checked when both were
// stored. A shared workspace takes the vault of any of its managers.
func ownVault(ctx context.Context, tx *sql.Tx, org, id, workspace string) error {
	var owner string
	err := tx.QueryRowContext(ctx, `SELECT owner FROM drive_personal_workspaces WHERE workspace=?`, workspace).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var data []byte
	if err := tx.QueryRowContext(ctx, `SELECT body FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence=1`, org, id).Scan(&data); err != nil {
		return err
	}
	var first vault.Record
	if err := json.Unmarshal(data, &first); err != nil {
		return err
	}
	founder, found := first.State.Member(owner)
	if first.Signer != owner || !found {
		return vault.ErrDenied
	}
	key, err := vaultUserKey(ctx, tx, org, owner)
	if errors.Is(err, vault.ErrMissing) {
		return vault.ErrDenied
	}
	if err != nil {
		return err
	}
	if key.Fingerprint() == founder.Fingerprint {
		return nil
	}
	var earlier bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND key_fingerprint=?)`, org, owner, founder.Fingerprint).Scan(&earlier); err != nil {
		return err
	}
	if !earlier {
		return vault.ErrDenied
	}
	return nil
}

// BindVaultWorkspace binds vault id to workspace for good. The caller manages both, both are
// in the caller's org, the workspace has no vault and no file or folder in any state, and the vault has
// no version, upload or editor binding. My files takes only a vault its owner made (ownVault). The vault's
// quota moves to the workspace. Its open upload sessions end with it and lose what staging holds of them, which
// the server could read.
func (s *Store) BindVaultWorkspace(ctx context.Context, staging objects.Tree, user, id, workspace string) error {
	var org string
	var ended []string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		org, ended = "", nil
		record, _, err := vaultAccess(ctx, tx, user, id, roleRank[vault.Manager])
		if err != nil {
			return err
		}
		org = record.Org
		if kind, err := vaultKind(ctx, tx, org, id); err != nil || kind != vault.Workspace {
			return cmp.Or(err, vault.ErrConflict)
		}
		var live bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_workspaces WHERE id=? AND org_id=? AND deleted_at='')`, workspace, org).Scan(&live); err != nil {
			return err
		}
		if !live {
			return vault.ErrMissing
		}
		if err := authorize(ctx, tx, user, workspace, roleRank[vault.Manager]); err != nil {
			return err
		}
		if err := ownVault(ctx, tx, org, id, workspace); err != nil {
			return err
		}
		var used bool
		// One vault per workspace and one workspace per vault: the table's keys refuse a second.
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_files WHERE workspace=?2)
 OR EXISTS(SELECT 1 FROM drive_folders WHERE workspace=?2)
 OR EXISTS(SELECT 1 FROM drive_vault_versions WHERE org_id=?1 AND vault_id=?3)
 OR EXISTS(SELECT 1 FROM drive_vault_uploads WHERE org_id=?1 AND vault_id=?3)
 OR EXISTS(SELECT 1 FROM drive_vault_bindings WHERE org_id=?1 AND vault_id=?3)`, org, workspace, id).Scan(&used); err != nil {
			return err
		}
		if used {
			return vault.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,?,?)`, workspace, org, id); err != nil {
			if uniqueViolation(err) {
				return vault.ErrConflict
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET workspace=? WHERE org_id=? AND id=?`, workspace, org, id); err != nil {
			return err
		}
		if ended, err = column(ctx, tx, `SELECT id FROM drive_upload_sessions WHERE workspace=?`, workspace); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_upload_segments WHERE session IN (SELECT id FROM drive_upload_sessions WHERE workspace=?)`, workspace); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_upload_sessions WHERE workspace=?`, workspace); err != nil {
			return err
		}
		for _, session := range ended {
			if err := event(WithOrg(ctx, org), tx, user, "upload.cancelled", session); err != nil {
				return err
			}
		}
		return event(WithOrg(ctx, org), tx, user, "vault.bind_workspace", id+" workspace="+workspace)
	})
	if err != nil {
		return err
	}
	// The workspace is encrypted: a failed removal is ExpireUploads' to repeat, an hour later.
	cleanup, cancel := completionCleanup(ctx)
	defer cancel()
	for _, session := range ended {
		if err := objects.ScopeTree(staging, org).RemoveAll(cleanup, session); err != nil {
			log.Printf("upload %s: ended by encryption, cleanup failed: %s", session, qmark.LogText(err))
		}
	}
	return nil
}

// encryptedNow is err, or ErrEncrypted if the workspace became encrypted meanwhile, which took the
// upload that err stopped.
func (s *Store) encryptedNow(ctx context.Context, workspace string, err error) error {
	if errors.Is(plaintextOK(ctx, s.db, workspace), ErrEncrypted) {
		return ErrEncrypted
	}
	return err
}

// WorkspaceMember is an account entitled to a workspace, with its workspace role.
type WorkspaceMember struct {
	User string `json:"user_id"`
	Name string `json:"name"`
	Role string `json:"role"`
}

// VaultWorkspaceMembers lists, for a member of a bound vault, the active accounts entitled to
// its workspace, groups expanded, with their workspace roles (rankSQL). An entitled account the
// app is turned off for (UserPaused) is listed while it is in the vault, with its role there: a
// manager's browser removes whoever this leaves out and rotates the key, and a pause must not.
// gone are the vault's members whose account was erased: they come out first (noKeyForTheGone).
// replayed are the sequences of the vault's records that a restore lost and a device gave back:
// whom those took out, the browser adds again only when the manager says so.
func (s *Store) VaultWorkspaceMembers(ctx context.Context, user, id string) (workspace string, members []WorkspaceMember, gone []string, replayed []int64, err error) {
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		workspace, members, gone, replayed = "", []WorkspaceMember{}, nil, []int64{}
		record, _, err := vaultAccess(ctx, tx, user, id, roleRank[vault.Reader])
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `SELECT workspace FROM drive_workspace_vaults WHERE org_id=? AND vault_id=?`, record.Org, id).Scan(&workspace)
		if errors.Is(err, sql.ErrNoRows) {
			return vault.ErrMissing
		}
		if err != nil {
			return err
		}
		if gone, err = goneMembers(ctx, tx, record); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,name,r,status FROM (SELECT u.id AS id,COALESCE(NULLIF(u.display_name,''),u.username) AS name,`+rankSQL("u.id", "q.w")+` AS r,u.status AS status
 FROM users u,(SELECT CAST(? AS TEXT) AS w) q WHERE u.org_id=? AND u.id IN (
  SELECT gm.user_id FROM drive_grants g JOIN `+groupMembers+` gm ON gm.group_id=g.group_id WHERE g.workspace=q.w
  UNION SELECT p.owner FROM drive_personal_workspaces p WHERE p.workspace=q.w)) m WHERE r>0 OR status='`+UserPaused+`' ORDER BY id`, workspace, record.Org)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m WorkspaceMember
			var rank int
			var status string
			if err := rows.Scan(&m.User, &m.Name, &rank, &status); err != nil {
				return err
			}
			m.Role = []string{"", vault.Reader, vault.Editor, vault.Manager}[rank]
			if status == UserPaused {
				member, ok := record.State.Member(m.User)
				if !ok {
					continue
				}
				m.Role = member.Role
			}
			members = append(members, m)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		given, err := tx.QueryContext(ctx, `SELECT sequence FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence<=? AND replayed>0 ORDER BY sequence`, record.Org, id, record.Sequence)
		if err != nil {
			return err
		}
		defer given.Close()
		for given.Next() {
			var sequence int64
			if err := given.Scan(&sequence); err != nil {
				return err
			}
			replayed = append(replayed, sequence)
		}
		return given.Err()
	})
	return workspace, members, gone, replayed, err
}

// WorkspaceVault is the vault bound to workspace, or "".
func (s *Store) WorkspaceVault(ctx context.Context, workspace string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT wv.vault_id FROM drive_workspace_vaults wv JOIN drive_workspaces w ON w.id=wv.workspace AND w.org_id=wv.org_id WHERE wv.workspace=?`, workspace).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
