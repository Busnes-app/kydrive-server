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
		if errors.Is(err, ErrDenied) || errors.Is(err, ErrOrgNotActive) {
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
	named, err := column(ctx, tx, goneKeys+` AND EXISTS(SELECT 1 FROM drive_vault_records r WHERE r.org_id=k.org_id AND r.vault_id=? AND `+namesKey+`)`, org, id)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM drive_vaults WHERE org_id=? AND id=?`, org, id); err != nil {
		return nil, err
	}
	return b, dropUnnamedKeys(ctx, tx, org, named)
}

// goneKeys selects the accounts of an org that are gone and whose public vault key is still here;
// namesKey is true for a record r that names the account of k. An ID is letters, digits, "_" and
// "-" (vault.ValidUserID); LIKE takes "_" for any character.
const (
	goneKeys = `SELECT k.user_id FROM drive_vault_user_keys k WHERE k.org_id=? AND NOT EXISTS(SELECT 1 FROM users u WHERE u.id=k.user_id)`
	namesKey = `r.body LIKE '%"user":"'||replace(k.user_id,'_','\_')||'"%' ESCAPE '\'`
)

// dropUnnamedKeys deletes the public keys (and their replacement chains, which cascade) of those
// of users, all gone, that no record of a vault in org names. Every member checks a vault's whole
// history, so a key it names stays readable until the last such vault is dropped. A vault still
// waiting for its history after a restore may name anybody: until none does, every key stays, and
// ReplayVault calls this again.
func dropUnnamedKeys(ctx context.Context, tx *sql.Tx, org string, users []string) error {
	if len(users) == 0 {
		return nil
	}
	var waiting bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vaults WHERE org_id=? AND restored<>0)`, org).Scan(&waiting); err != nil || waiting {
		return err
	}
	for _, user := range users {
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_user_keys AS k WHERE k.org_id=?1 AND k.user_id=?2
AND NOT EXISTS(SELECT 1 FROM drive_vault_records r WHERE r.org_id=?1 AND `+namesKey+`)`, org, user); err != nil {
			return err
		}
	}
	return nil
}

// goneMembers are the members in record whose account was erased. A disabled or paused one has an
// account.
func goneMembers(ctx context.Context, tx *sql.Tx, record vault.Record) ([]string, error) {
	gone := []string{}
	for _, m := range record.State.Members {
		if here, err := hasAccount(ctx, tx, record.Org, m.User); err != nil {
			return nil, err
		} else if !here {
			gone = append(gone, m.User)
		}
	}
	return gone, nil
}

func hasAccount(ctx context.Context, tx *sql.Tx, org, user string) (here bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND org_id=?)`, user, org).Scan(&here)
	return here, err
}

// noKeyForTheGone refuses a record whose new vault key is wrapped for a member who is gone. Only a
// record that takes one of them out may do it, since each takes out one member and several can be
// gone at once.
func noKeyForTheGone(ctx context.Context, tx *sql.Tx, before, record vault.Record) error {
	if record.State.Generation == before.State.Generation {
		return nil
	}
	gone, err := goneMembers(ctx, tx, record)
	if err != nil || len(gone) == 0 {
		return err
	}
	if record.Change == "remove" {
		if here, err := hasAccount(ctx, tx, record.Org, record.Target); err != nil || !here {
			return err
		}
	}
	return vault.ErrConflict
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
		if here, err := hasAccount(ctx, tx, org, m.User); err != nil || here {
			return false, err
		}
	}
	return true, nil
}
