package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A vault outlives its founder (F9). Its quota moves to a remaining member's My files when the
// founder's goes, and an erased member's recovery copy and uploads go with them. Their public
// keys stay while a vault's history names them (DropGoneKeys).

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

// rehomeVault charges vault id to the My files of its strongest remaining member who passes test
// (ensurePersonalIf), then the lowest user ID, never leaving. With nobody to charge it is ErrQuota.
func rehomeVault(ctx context.Context, tx *sql.Tx, org, id, leaving, test string) (string, error) {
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
		ws, err := ensurePersonalIf(ctx, tx, m.User, test)
		if errors.Is(err, ErrDenied) || errors.Is(err, ErrOrgNotActive) {
			continue // no such account in this org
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
// quota of the others charged to mine to a remaining member. A vault nobody can take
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
		last, err := lastMember(ctx, tx, org, id, user, members[i])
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
			continue
		case mine != "" && workspaces[i] == mine:
			if _, err := rehomeVault(ctx, tx, org, id, user, keepsFiles); err != nil && !errors.Is(err, ErrQuota) {
				return nil, err
			}
		}
		if slices.ContainsFunc(members[i], func(m vault.Member) bool { return m.User == user }) {
			if err := endVaultUploads(ctx, tx, org, id); err != nil { // a people folder: its key goes with them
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
	return b, noteGoneKeys(ctx, tx, org)
}

// gonePublicKeys is the prefix of the server_settings key that asks DropGoneKeys to look at an org.
const gonePublicKeys = "vault_keys_gone:"

// noteGoneKeys asks DropGoneKeys to look for public keys of accounts that are gone and that no vault of
// org names any more: one was dropped, or a restored one has its history back.
func noteGoneKeys(ctx context.Context, tx *sql.Tx, org string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`,
		gonePublicKeys+org, uuid.NewString(), time.Now().UTC())
	return err
}

// vaultsWait is true while a vault of org waits for its history after a restore. It may name anybody,
// so until then every key stays.
func vaultsWait(ctx context.Context, q queryer, org string) (wait bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vaults WHERE org_id=? AND restored<>0)`, org).Scan(&wait)
	return wait, err
}

// DropGoneKeys deletes the public keys (and their replacement chains, which cascade) of the accounts
// that are gone and that no record of a vault in their org names, in the orgs noteGoneKeys named.
// Every member checks a vault's whole history, so a key it names stays readable until the last such
// vault is dropped. An org whose vaults wait (vaultsWait) is looked at again by the next pass.
//
// The history is read once, before the transaction that deletes: only a vault that waits, or a member
// with an account, brings a new name into it.
func (s *Store) DropGoneKeys(ctx context.Context) error {
	if fenced, err := s.restoreFenced(ctx, s.db); err != nil || fenced {
		return err
	}
	keys, err := column(ctx, s.db, `SELECT key FROM server_settings WHERE key LIKE 'vault\_keys\_gone:%' ESCAPE '\' ORDER BY key`)
	if err != nil {
		return err
	}
	var errs []error
	for _, key := range keys {
		if err := s.dropGoneKeys(ctx, key, strings.TrimPrefix(key, gonePublicKeys)); err != nil {
			errs = append(errs, fmt.Errorf("org %s: %w", strings.TrimPrefix(key, gonePublicKeys), err))
		}
	}
	return errors.Join(errs...)
}

func (s *Store) dropGoneKeys(ctx context.Context, key, org string) error {
	var note string
	var gone []string
	wait := false
	err := s.readTransaction(ctx, func(tx *sql.Tx) (err error) {
		if err := tx.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key=?`, key).Scan(&note); err != nil {
			return err
		}
		if wait, err = vaultsWait(ctx, tx, org); err != nil || wait {
			return err
		}
		gone, err = column(ctx, tx, `SELECT k.user_id FROM drive_vault_user_keys k WHERE k.org_id=? AND NOT EXISTS(SELECT 1 FROM users u WHERE u.id=k.user_id)`, org)
		if err != nil || len(gone) == 0 {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT body FROM drive_vault_records WHERE org_id=?`, org)
		if err != nil {
			return err
		}
		defer rows.Close()
		for len(gone) > 0 && rows.Next() {
			var body []byte
			var r vault.Record
			if err := rows.Scan(&body); err != nil {
				return err
			}
			if err := json.Unmarshal(body, &r); err != nil {
				return err
			}
			gone = slices.DeleteFunc(gone, func(user string) bool { _, named := r.State.Member(user); return named })
		}
		return rows.Err()
	})
	if errors.Is(err, sql.ErrNoRows) || err == nil && wait {
		return nil
	}
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, user := range gone {
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_user_keys WHERE org_id=? AND user_id=?`, org, user); err != nil {
				return err
			}
		}
		// A later note asks for another look.
		_, err := tx.ExecContext(ctx, `DELETE FROM server_settings WHERE key=? AND value=?`, key, note)
		return err
	})
}

// dropUnnamedKey deletes the public key of user, whose account goes, unless a record of a vault in org
// names them. DropGoneKeys looks at what stays when a vault goes. An ID is letters, digits, "_" and "-"
// (vault.ValidUserID); LIKE takes "_" for any character.
func dropUnnamedKey(ctx context.Context, tx *sql.Tx, org, user string) error {
	if wait, err := vaultsWait(ctx, tx, org); err != nil || wait {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_user_keys AS k WHERE k.org_id=?1 AND k.user_id=?2
AND NOT EXISTS(SELECT 1 FROM drive_vault_records r WHERE r.org_id=?1 AND r.body LIKE '%"user":"'||replace(k.user_id,'_','\_')||'"%' ESCAPE '\')`, org, user)
	return err
}

// goneMembers are the members in record whose account was erased, also one whose data EraseMembers has
// yet to delete, and those who left a people folder. A disabled or paused one has an account.
func goneMembers(ctx context.Context, q RowsQueryer, record vault.Record) ([]string, error) {
	args := []any{record.Org}
	for _, m := range record.State.Members {
		args = append(args, m.User)
	}
	here, err := column(ctx, q, `SELECT u.id FROM users u WHERE u.org_id=? AND u.id IN (?`+strings.Repeat(",?", len(args)-2)+`) AND `+notErased("u"), args...)
	if err != nil {
		return nil, err
	}
	gone := []string{}
	left, err := leftFolder(ctx, q, record.Org, record.Vault)
	if err != nil {
		return nil, err
	}
	for _, m := range record.State.Members {
		if slices.Contains(left, m.User) || !slices.Contains(here, m.User) {
			gone = append(gone, m.User)
		}
	}
	return gone, nil
}

// notErased is true for the account of row $U unless its erasure was recorded.
func notErased(u string) string {
	return `NOT EXISTS(SELECT 1 FROM drive_erasures e WHERE e.subject=` + u + `.sso_subject AND e.org_id=` + u + `.org_id AND ` + u + `.sso_provider='kysignon')`
}

func hasAccount(ctx context.Context, tx *sql.Tx, org, user string) (here bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND org_id=?)`, user, org).Scan(&here)
	return here, err
}

// noKeyForTheGone refuses a record whose new vault key is wrapped for a member who is gone. Two records
// may do it. One takes one of them out: each takes out one member, and several can be gone at once. The
// other puts in the signer's own replacement key, as long as no manager can take anybody out: until
// then the vault takes no record at all, and after it only one that takes out somebody who is gone.
func noKeyForTheGone(ctx context.Context, tx *sql.Tx, before, record vault.Record) error {
	if record.State.Generation == before.State.Generation {
		return nil
	}
	gone, err := goneMembers(ctx, tx, before)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(gone, func(user string) bool { _, still := record.State.Member(user); return still }) {
		return nil
	}
	if record.Change == "remove" && slices.Contains(gone, record.Target) {
		return nil
	}
	if record.Change == "rekey" && record.Signer == record.Target {
		if manages, err := managed(ctx, tx, before, gone); err != nil || !manages {
			return err
		}
	}
	return vault.ErrConflict
}

// managed is true when a manager in record can sign for its vault: with an account that is not gone or
// barred, a manager's role in the bound workspace, and the key the record names.
func managed(ctx context.Context, tx *sql.Tx, record vault.Record, gone []string) (bool, error) {
	for _, m := range record.State.Members {
		if m.Role != vault.Manager || slices.Contains(gone, m.User) {
			continue
		}
		if org, err := vaultPrincipal(ctx, tx, m.User); errors.Is(err, vault.ErrDenied) || errors.Is(err, ErrOrgNotActive) || err == nil && org != record.Org {
			continue
		} else if err != nil {
			return false, err
		}
		if rank, err := vaultCeiling(ctx, tx, record.Org, record.Vault, m.User); err != nil {
			return false, err
		} else if rank < roleRank[vault.Manager] {
			continue
		}
		key, err := vaultUserKey(ctx, tx, record.Org, m.User)
		if err == nil && key.Fingerprint() == m.Fingerprint {
			return true, nil
		}
		if err != nil && !errors.Is(err, vault.ErrMissing) {
			return false, err
		}
	}
	return false, nil
}

// lastMember is true when user is in members of vault id and each of the others left it or has no
// account in org.
func lastMember(ctx context.Context, tx *sql.Tx, org, id, user string, members []vault.Member) (bool, error) {
	if !slices.ContainsFunc(members, func(m vault.Member) bool { return m.User == user }) {
		return false, nil
	}
	left, err := leftFolder(ctx, tx, org, id)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if m.User == user || slices.Contains(left, m.User) {
			continue
		}
		if here, err := hasAccount(ctx, tx, org, m.User); err != nil || here {
			return false, err
		}
	}
	return true, nil
}
