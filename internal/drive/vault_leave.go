package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// A vault outlives its founder (F9). Its quota moves to a remaining member's My files when the
// founder's goes, and an erased member's recovery copy and uploads go with them. Their public
// keys stay while a vault's history names them (dropUnnamedKeys).

var roleRank = map[string]int{vault.Manager: 3, vault.Editor: 2, vault.Reader: 1}

// vaultHeads reads every vault of org with the membership its head names.
func vaultHeads(ctx context.Context, tx *sql.Tx, org string) (ids, workspaces []string, members [][]vault.Member, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT v.id,COALESCE(v.workspace,''),r.body FROM drive_vaults v
JOIN drive_vault_records r ON r.org_id=v.org_id AND r.vault_id=v.id AND r.sequence=v.sequence WHERE v.org_id=? ORDER BY v.id`, org)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, ws string
		var body []byte
		var rec vault.Record
		if err := rows.Scan(&id, &ws, &body); err != nil {
			return nil, nil, nil, err
		}
		if err := json.Unmarshal(body, &rec); err != nil {
			return nil, nil, nil, err
		}
		ids, workspaces, members = append(ids, id), append(workspaces, ws), append(members, rec.State.Members)
	}
	return ids, workspaces, members, rows.Err()
}

// rehomeVault charges vault id to the My files of its strongest remaining active member, then
// the lowest user ID, never leaving. With nobody to charge it is ErrQuota.
func rehomeVault(ctx context.Context, tx *sql.Tx, org, id, leaving string) (string, error) {
	_, head, err := vaultHead(ctx, tx, org, id)
	if err != nil {
		return "", err
	}
	members := slices.Clone(head.State.Members)
	slices.SortStableFunc(members, func(a, b vault.Member) int { return roleRank[b.Role] - roleRank[a.Role] })
	for _, m := range members {
		if m.User == leaving {
			continue
		}
		ws, err := ensurePersonal(ctx, tx, m.User)
		if errors.Is(err, ErrDenied) {
			continue // no active account in this org
		}
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET workspace=? WHERE org_id=? AND id=?`, ws, org, id); err != nil {
			return "", err
		}
		return ws, nil
	}
	return "", ErrQuota
}

// leaveVaults runs in erase, before the member's My files goes: it purges the vaults where
// no other member still has an account (the signed head keeps naming erased members), returning their blobs and checkpoint objects, and moves the
// quota of the others charged to mine to a remaining member. A vault nobody active can take
// keeps its charge until one can (vaultWorkspace); hosted quota is the org pool anyway.
func leaveVaults(ctx context.Context, tx *sql.Tx, org, user, mine string) ([]string, error) {
	ids, workspaces, members, err := vaultHeads(ctx, tx, org)
	if err != nil {
		return nil, err
	}
	// A vault bound to my My files goes with it, as its plaintext files would.
	bound, err := column(ctx, tx, `SELECT vault_id FROM drive_workspace_vaults WHERE org_id=? AND workspace=?`, org, mine)
	if err != nil {
		return nil, err
	}
	var blobs []string
	for i, id := range ids {
		last, err := lastMember(ctx, tx, org, user, members[i])
		if err != nil {
			return nil, err
		}
		switch {
		case last || slices.Contains(bound, id):
			b, err := dropVault(ctx, tx, org, id)
			if err != nil {
				return nil, err
			}
			blobs = append(blobs, b...)
		case mine != "" && workspaces[i] == mine:
			if _, err := rehomeVault(ctx, tx, org, id, user); err != nil && !errors.Is(err, ErrQuota) {
				return nil, err
			}
		}
	}
	return blobs, nil
}

// dropVault deletes vault id with everything in it, retiring its rooms, and returns its blobs
// and checkpoint objects for removal after commit.
func dropVault(ctx context.Context, tx *sql.Tx, org, id string) ([]string, error) {
	b, err := column(ctx, tx, `SELECT blob FROM drive_vault_versions WHERE org_id=?1 AND vault_id=?2 UNION ALL
SELECT x.checkpoint_object FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id)
WHERE b.org_id=?1 AND b.vault_id=?2 AND x.checkpoint_digest IS NOT NULL`, org, id)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, retireRooms+` WHERE b.org_id=? AND b.vault_id=? ON CONFLICT DO NOTHING`, org, id); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM drive_vaults WHERE org_id=? AND id=?`, org, id); err != nil {
		return nil, err
	}
	return b, dropUnnamedKeys(ctx, tx, org)
}

// dropUnnamedKeys deletes the public keys (and their replacement chains, which cascade) of
// accounts that are gone and that no record of a vault in org names. Every member checks a
// vault's whole history, so a key it names stays readable until the last such vault is dropped.
func dropUnnamedKeys(ctx context.Context, tx *sql.Tx, org string) error {
	// An ID is letters, digits, "_" and "-" (vault.ValidUserID); LIKE takes "_" for any character.
	_, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_user_keys WHERE org_id=?1
AND NOT EXISTS(SELECT 1 FROM users u WHERE u.id=drive_vault_user_keys.user_id)
AND NOT EXISTS(SELECT 1 FROM drive_vault_records r WHERE r.org_id=?1
 AND r.body LIKE '%"user":"'||replace(drive_vault_user_keys.user_id,'_','\_')||'"%' ESCAPE '\')`, org)
	return err
}

// lastMember is true when user is in members and no other member has an account in org.
func lastMember(ctx context.Context, tx *sql.Tx, org, user string, members []vault.Member) (bool, error) {
	if !slices.ContainsFunc(members, func(m vault.Member) bool { return m.User == user }) {
		return false, nil
	}
	for _, m := range members {
		if m.User == user {
			continue
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id=? AND org_id=?`, m.User, org).Scan(&n); err != nil || n > 0 {
			return false, err
		}
	}
	return true, nil
}
