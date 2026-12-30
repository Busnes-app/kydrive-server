package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// VaultKey is the public part of a member's vault identity. Devices verify its fingerprint
// independently before granting access. Enrolment is immutable within an organisation; only
// a recovery-signed replacement (CommitVaultRecovery) changes it.
type VaultKey = vault.Key

func (s *Store) EnrollVaultKey(ctx context.Context, user string, key VaultKey) error {
	if _, err := hybridsig.ParsePublicKey(key.Signing); err != nil || !vault.ValidRecipient(key.Recipient) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		return enrollVaultKey(ctx, tx, org, user, key)
	})
}

// enrollVaultKey enrols a key its caller has checked. The same key again changes nothing.
func enrollVaultKey(ctx context.Context, tx *sql.Tx, org, user string, key VaultKey) error {
	data, err := json.Marshal(key)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES(?,?,?) ON CONFLICT DO NOTHING`, org, user, string(data))
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 1 {
		return event(WithOrg(ctx, org), tx, user, "vault.key_enrolled", user)
	}
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT body FROM drive_vault_user_keys WHERE org_id=? AND user_id=?`, org, user).Scan(&existing); err != nil {
		return err
	}
	if existing != string(data) {
		return ErrConflict
	}
	return nil
}

func (s *Store) VaultUserKey(ctx context.Context, user, target string) (VaultKey, error) {
	var key VaultKey
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		key = VaultKey{}
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		key, err = vaultUserKey(ctx, tx, org, target)
		return err
	})
	return key, err
}

// maxKeyPrints bounds VaultKeyPrints; an account has a new key only after it lost the one before.
const maxKeyPrints = 16

// VaultKeyPrints are the fingerprints of user's account key and of those it replaced, the newest first.
func (s *Store) VaultKeyPrints(ctx context.Context, user string) (prints []string, err error) {
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		key, err := vaultUserKey(ctx, tx, org, user)
		if err != nil {
			return err
		}
		now := key.Fingerprint()
		earlier, err := column(ctx, tx, `SELECT key_fingerprint FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND key_fingerprint<>? GROUP BY key_fingerprint ORDER BY MAX(sequence) DESC LIMIT ?`,
			org, user, now, maxKeyPrints-1)
		prints = append([]string{now}, earlier...)
		return err
	})
	return prints, err
}

// vaultPrincipal is vaultViewer for a write: an export-only caller (WithExport) is refused, whatever
// route it came by.
func vaultPrincipal(ctx context.Context, q queryer, user string) (string, error) {
	if Exporting(ctx) {
		return "", vault.ErrDenied
	}
	return vaultViewer(ctx, q, user)
}

// vaultViewer takes the org from the active account; URL and payload selectors never set it.
// The bar is read in the same statement: some callers run READ COMMITTED or on the pool, where
// a second statement could see a bar that ended and answer a refusal.
func vaultViewer(ctx context.Context, q queryer, user string) (string, error) {
	var org sql.NullString
	var bar Bar
	err := q.QueryRowContext(ctx, `SELECT (SELECT u.org_id FROM users u WHERE u.id=q.u AND `+memberSQL(ctx, "u.id")+`),`+userBar("q.u")+` FROM (SELECT CAST(? AS TEXT) AS u) q`, user).Scan(&org, &bar)
	switch {
	case err != nil:
		return "", err
	case org.Valid:
		return org.String, nil
	}
	return "", bar.Or(vault.ErrDenied)
}

func vaultUserKey(ctx context.Context, q queryer, org, user string) (VaultKey, error) {
	var data []byte
	var key VaultKey
	err := q.QueryRowContext(ctx, `SELECT body FROM drive_vault_user_keys WHERE org_id=? AND user_id=?`, org, user).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return key, vault.ErrMissing
	}
	if err != nil {
		return key, err
	}
	err = json.Unmarshal(data, &key)
	return key, err
}

type VaultHistory struct {
	Head     vault.Head     `json:"head"`
	Records  []vault.Record `json:"records"`
	Restored bool           `json:"restored,omitempty"` // no member changes before a replay (ReplayVault)
}

func vaultHead(ctx context.Context, q queryer, org, id string) (vault.Head, vault.Record, error) {
	var head vault.Head
	var record vault.Record
	var data []byte
	err := q.QueryRowContext(ctx, `SELECT v.log_id,v.sequence,v.hash,r.body FROM drive_vaults v
JOIN drive_vault_records r ON r.org_id=v.org_id AND r.vault_id=v.id AND r.sequence=v.sequence
WHERE v.org_id=? AND v.id=?`, org, id).Scan(&head.Log, &head.Sequence, &head.Hash, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return head, record, vault.ErrMissing
	}
	if err != nil {
		return head, record, err
	}
	err = json.Unmarshal(data, &record)
	return head, record, err
}

// CommitVaultRecord publishes the signed membership and all wraps with one commit. One
// append wins the compare-and-swap. Callers can retry the exact last record.
func (s *Store) CommitVaultRecord(ctx context.Context, user string, record vault.Record) (vault.Head, error) {
	return s.commitVaultRecord(ctx, user, record, nil)
}

// MakePeopleFolder makes a people folder from its first record and its name, or nothing at all.
// Sent again, it answers as the first time.
func (s *Store) MakePeopleFolder(ctx context.Context, user string, record vault.Record, name vault.FolderName) (vault.Head, error) {
	if !s.Multi() || record.Sequence != 1 {
		return vault.Head{}, vault.ErrDenied
	}
	return s.commitVaultRecord(ctx, user, record, &name)
}

// commitVaultRecord is CommitVaultRecord; with a name the record founds a people folder.
func (s *Store) commitVaultRecord(ctx context.Context, user string, record vault.Record, name *vault.FolderName) (vault.Head, error) {
	var head vault.Head
	data, err := json.Marshal(record)
	if err != nil {
		return head, err
	}
	link := record.Link()
	hash := link.Hash()
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		head = vault.Head{}
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		if record.Org != org || record.Signer != user {
			return vault.ErrDenied
		}
		current, old, err := vaultHead(ctx, tx, org, record.Vault)
		var before *vault.Record
		kind := vault.Workspace
		if name != nil {
			kind = vault.People
		}
		if err == nil {
			before = &old
			if kind, err = vaultKind(ctx, tx, org, record.Vault); err != nil {
				return err
			}
			if current.Sequence == link.Sequence && current.Hash == hash {
				head = current
				return nil
			}
			if _, ok := old.State.Member(user); !ok {
				return vault.ErrMissing
			}
			if _, err := peopleMember(ctx, tx, org, record.Vault, user); err != nil {
				return err
			}
			if err := vaultWritable(ctx, tx, org, record.Vault); err != nil {
				return err
			}
		} else if !errors.Is(err, vault.ErrMissing) || record.Sequence != 1 {
			return err
		}
		key, err := vaultUserKey(ctx, tx, org, user)
		if err != nil {
			return err
		}
		signer, err := hybridsig.ParsePublicKey(key.Signing)
		if err != nil {
			return err
		}
		if err = kind.Verify(before, record, signer); err != nil {
			return err
		}
		if kind == vault.People {
			if err := s.peopleRecord(record); err != nil {
				return err
			}
		}
		if before != nil {
			if err := boundMembership(ctx, tx, org, record); err != nil {
				return err
			}
			if err := noKeyForTheGone(ctx, tx, *before, record); err != nil {
				return err
			}
		}
		// The log must pin the signer's current key: a replaced key signs nothing, and a
		// replaced member signs only their own rekey until a manager re-adds them.
		pinned, found := record.State.Member(user)
		if !found && before != nil {
			pinned, found = before.State.Member(user)
		}
		if !found || pinned.Fingerprint != key.Fingerprint() {
			return vault.ErrConflict
		}
		if before == nil || record.Change == "add" || record.Change == "rekey" {
			target := record.Target
			if before == nil {
				target = user
			}
			if targetOrg, err := vaultPrincipal(ctx, tx, target); err != nil || targetOrg != org {
				if err != nil && !errors.Is(err, vault.ErrDenied) && !errors.Is(err, ErrOrgNotActive) {
					return err
				}
				return vault.ErrMissing
			}
			recipient, err := vaultUserKey(ctx, tx, org, target)
			if err != nil {
				return err
			}
			member, _ := record.State.Member(target)
			if member.Fingerprint != recipient.Fingerprint() {
				return vault.ErrConflict
			}
		}
		logID := current.Log
		var result sql.Result
		if before == nil {
			logID = hash
			// The founder's My files carries the vault's quota, but not a people folder's (vaultWorkspace).
			var ws sql.NullString
			if kind != vault.People {
				if ws.String, err = ensurePersonal(ctx, tx, user); err != nil {
					return err
				}
				ws.Valid = true
			}
			result, err = tx.ExecContext(ctx, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace,kind) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, org, record.Vault, logID, link.Sequence, hash, ws, kind)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE drive_vaults SET sequence=?,hash=? WHERE org_id=? AND id=? AND sequence=? AND hash=?`, link.Sequence, hash, org, record.Vault, current.Sequence, current.Hash)
		}
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return vault.ErrConflict
		}
		var newRecipient *string
		if before == nil || before.State.Generation != record.State.Generation {
			newRecipient = &record.State.Recipient
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_records(org_id,vault_id,sequence,body,new_recipient,kind) VALUES(?,?,?,?,?,?)`, org, record.Vault, link.Sequence, string(data), newRecipient, kind); err != nil {
			if uniqueViolation(err) {
				return vault.ErrConflict
			}
			return err
		}
		if err := s.chargeVault(ctx, tx, org, record.Vault, user, membershipKind(before, record), 1, int64(len(data))); err != nil {
			return err
		}
		head = vault.Head{Log: logID, Sequence: link.Sequence, Hash: hash}
		if name != nil {
			if err := nameFolder(ctx, tx, user, *name, head, record, signer); err != nil {
				return err
			}
		}
		if kind == vault.People {
			if err := followHead(ctx, tx, record, newRecipient != nil && before != nil); err != nil {
				return err
			}
		}
		return event(WithOrg(ctx, org), tx, user, "vault."+record.Change, record.Vault)
	})
	return head, err
}

func (s *Store) VaultRecords(ctx context.Context, user, id string, since int64) (VaultHistory, error) {
	var history VaultHistory
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		history = VaultHistory{Records: []vault.Record{}}
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		head, current, err := vaultHead(ctx, tx, org, id)
		if err != nil {
			return err
		}
		if _, ok := current.State.Member(user); !ok {
			return vault.ErrMissing
		}
		if _, err := peopleMember(ctx, tx, org, id, user); err != nil {
			return err
		}
		if _, err := vaultRestored(ctx, tx, org, id); errors.Is(err, vault.ErrRestored) {
			history.Restored = true
		} else if err != nil {
			return err
		}
		// The vault's own list can name someone who lost the workspace, until a manager's browser takes
		// them out, and a restored one someone removed since; a key made meanwhile is wrapped for them
		// too. So the records go only to those with access to the workspace now.
		err = s.vaultReadable(ctx, tx, org, id)
		// An export-only caller can repair nothing, so it hears at once that the vault is closed.
		if err == nil || !Exporting(ctx) && (errors.Is(err, vault.ErrRestored) || errors.Is(err, vault.ErrFeedRestored)) {
			_, _, err = vaultAccess(ctx, tx, user, id, roleRank[vault.Reader])
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT body FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence>? AND sequence<=? ORDER BY sequence LIMIT ?`, org, id, since, head.Sequence, vault.MaxReceipts)
		if err != nil {
			return err
		}
		defer rows.Close()
		history.Head = head
		size := 0
		for rows.Next() {
			var data []byte
			var record vault.Record
			if err := rows.Scan(&data); err != nil {
				return err
			}
			size += len(data)
			if size > 1<<20 && len(history.Records) > 0 {
				break
			}
			if err := json.Unmarshal(data, &record); err != nil {
				return err
			}
			history.Records = append(history.Records, record)
		}
		return rows.Err()
	})
	return history, err
}

// CheckVaultAccess checks live identity and membership under the checkpoint's
// exact head. A newer committed head immediately invalidates a cached checkpoint.
func (s *Store) CheckVaultAccess(ctx context.Context, user, id string, cp vault.Checkpoint, key *hybridsig.PublicKey, edit bool, clock func() time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		record, head, err := vaultDocumentScope(ctx, tx, user, id, edit)
		if err == nil {
			err = s.vaultReadable(ctx, tx, record.Org, id)
		}
		if err == nil && edit {
			err = vaultFeedOpen(ctx, tx, record.Org, id)
		}
		if err != nil {
			return err
		}
		if vault.VerifyCheckpoint(key, cp, head, clock()) != nil {
			return vault.ErrConflict
		}
		if Exporting(ctx) { // it writes nothing
			return nil
		}
		return noteWitnessRestore(ctx, tx, record.Org, id, cp)
	})
}
