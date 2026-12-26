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

// Schema 43 (vault spec, "After a capsule restore"): the restore reset marks every vault
// restored, with the reset's time in Unix milliseconds. A restored vault takes no write until
// a member replays the records it lost.
const vaultRestoredSchema = `ALTER TABLE drive_vaults ADD COLUMN restored BIGINT NOT NULL DEFAULT 0;`

// Schema 48 (vault witness rollback spec): the newest witness restore time (Checkpoint.RestoredMS)
// a checkpoint for this vault carried while the vault was not restored. A capsule restore keeps
// the capsule's value, so a witness restored since then shows as newer.
const vaultWitnessRestoredSchema = `ALTER TABLE drive_vaults ADD COLUMN witness_restored BIGINT NOT NULL DEFAULT 0;`

// vaultReplayedSchema is drive schema 60: 1 for a record that a restore lost and a device gave
// back. A manager's browser compares the members with the workspace's permissions, which are still
// those of the backup: it must not undo such a change by itself (VaultWorkspaceMembers). 2 is such a
// record past the head of a witness that lost heads too: that it was ever stored here is only the word
// of the manager who confirmed it.
const vaultReplayedSchema = `ALTER TABLE drive_vault_records ADD COLUMN replayed BIGINT NOT NULL DEFAULT 0;`

// vaultWritable refuses a write to a restored vault.
func vaultWritable(ctx context.Context, q queryer, org, id string) error {
	_, err := vaultRestored(ctx, q, org, id)
	return err
}

// vaultRestored is when the vault was restored, with ErrRestored, or 0.
func vaultRestored(ctx context.Context, q queryer, org, id string) (int64, error) {
	var restored int64
	if err := q.QueryRowContext(ctx, `SELECT restored FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&restored); err != nil {
		return 0, err
	}
	if restored != 0 {
		return restored, vault.ErrRestored
	}
	return 0, nil
}

// vaultReadable refuses the content of a restored vault on a multi-tenant server. Its list of
// members may be older than a removal, so nobody reads before a member's device has shown that
// nothing is lost, or given back what was: ReplayVault for the members, ConfirmVaultFeed or
// RestartVaultFeed for the files, or ConfirmVaultFeed by any member for reading only. What those devices need stays readable: records, feed, receipts
// and notices. A self-hosted vault stays readable: one without a manager would never open again,
// and its administrator checks accounts and members before the server goes back into use.
func (s *Store) vaultReadable(ctx context.Context, q queryer, org, id string) error {
	if !s.Multi() {
		return nil
	}
	var restored, feed, read int64
	if err := q.QueryRowContext(ctx, `SELECT restored,feed_restored,feed_read FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&restored, &feed, &read); err != nil {
		return err
	}
	if restored != 0 {
		return vault.ErrRestored
	}
	if feed != 0 && feed != read {
		return vault.ErrFeedRestored
	}
	return nil
}

// ReplayVault takes back the records a member's device held past a restored vault's head,
// in batches. Batches are staged past the head, where nothing reads them: the head, and so
// every member's access, stays the restored one until the staged log reaches the witness's
// head. Then one update installs it and clears the mark. A batch starts anywhere after the
// head, at most one past the staged tip, and replaces the staged records from there. Every
// record must extend the log in order, signed by a member as the log stood before it under
// the key that state pins. A rekey needs stored or supplied recovery authority. The caller
// must be a member in a batch state or the checkpoint's terminal record. A checkpoint issued
// after the restore bounds the batch: at the witness's sequence it must be the witness's head.
// A checkpoint from a witness restored since the vault's capsule state (Checkpoint.RestoredMS)
// bounds nothing: that witness may have lost newer heads too, so only a manager may stage
// records or confirm a head, and only a manager's ConfirmHead installs that exact head,
// discarding any staged records above it; the installed log must contain the witness's head.
func (s *Store) ReplayVault(ctx context.Context, user, id string, in vault.Replay, witness *hybridsig.PublicKey, clock func() time.Time) (vault.Head, bool, error) {
	var head vault.Head
	var still bool
	if len(in.Records) > vault.MaxReplay || len(in.Keys) > vault.MaxReplay || len(in.Recovery) > len(in.Records) {
		return head, false, vault.ErrInvalid
	}
	keys := make(map[string]*hybridsig.PublicKey, len(in.Keys))
	for _, k := range in.Keys {
		signer, err := hybridsig.ParsePublicKey(k.Signing)
		if err != nil {
			return head, false, vault.ErrInvalid
		}
		keys[k.Fingerprint()] = signer
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		head, still = vault.Head{}, false
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		current, _, err := vaultHead(ctx, tx, org, id)
		if err != nil {
			return err
		}
		if _, err := peopleMember(ctx, tx, org, id, user); err != nil {
			return err
		}
		kind, err := vaultKind(ctx, tx, org, id)
		if err != nil {
			return err
		}
		var restored, witnessRestored, tip int64
		if err := tx.QueryRowContext(ctx, `SELECT v.restored,v.witness_restored,(SELECT MAX(r.sequence) FROM drive_vault_records r WHERE r.org_id=v.org_id AND r.vault_id=v.id) FROM drive_vaults v WHERE v.org_id=? AND v.id=?`, org, id).Scan(&restored, &witnessRestored, &tip); err != nil {
			return err
		}
		from := tip + 1
		switch {
		case len(in.Records) > 0:
			from = in.Records[0].Sequence
		case in.ConfirmHead != nil:
			if in.ConfirmHead.Log != current.Log || in.ConfirmHead.Sequence < current.Sequence || in.ConfirmHead.Sequence > tip {
				return vault.ErrConflict
			}
			from = in.ConfirmHead.Sequence + 1
		}
		if from <= current.Sequence || from > tip+1 {
			return vault.ErrConflict // the restored records are never rewritten
		}
		before, err := vaultRecordAt(ctx, tx, org, id, from-1)
		if err != nil {
			return err
		}
		base := before
		_, member := before.State.Member(user)
		proofs := 0
		for _, record := range in.Records {
			if record.Org != org || record.Vault != id {
				return vault.ErrInvalid
			}
			// The signer's pin: their new key for a self-rekey, else the one before.
			pin, found := record.State.Member(record.Signer)
			if !found {
				pin, _ = before.State.Member(record.Signer)
			}
			signer := keys[pin.Fingerprint]
			if record.Change == "rekey" {
				// Only the target's own recovery chain moves their pin, as clients check.
				old, _ := before.State.Member(record.Target)
				next, _ := record.State.Member(record.Target)
				key, err := vaultRekeyed(ctx, tx, org, record.Target, old.Fingerprint, next.Fingerprint)
				if err != nil && err != vault.ErrConflict {
					return err
				}
				if proof, supplied := in.Recovery[record.Sequence]; supplied {
					proofs++
					key, err = verifyReplayRecovery(proof, org, record.Target, old.Fingerprint, next.Fingerprint)
				}
				if err != nil {
					return err
				}
				if record.Signer == record.Target {
					if signer, err = hybridsig.ParsePublicKey(key.Signing); err != nil {
						return err
					}
				}
			}
			if signer == nil {
				enrolled, err := vaultUserKey(ctx, tx, org, record.Signer)
				if err != nil && err != vault.ErrMissing {
					return err
				}
				if err != nil || enrolled.Fingerprint() != pin.Fingerprint {
					return vault.ErrInvalid
				}
				if signer, err = hybridsig.ParsePublicKey(enrolled.Signing); err != nil {
					return err
				}
			}
			if err := kind.Verify(&before, record, signer); err != nil {
				return err
			}
			if _, ok := record.State.Member(user); ok {
				member = true
			}
			before = record
		}
		if proofs != len(in.Recovery) {
			return vault.ErrInvalid
		}
		if !member && in.Membership == nil {
			return vault.ErrMissing
		}
		if restored == 0 {
			return vault.ErrConflict // only a restored vault replays
		}
		end := vault.Head{Log: current.Log, Sequence: before.Sequence, Hash: before.Link().Hash()}
		// A checkpoint from before the restore cannot say which head is newest now.
		cp := in.Checkpoint
		if cp.IssuedMS <= restored || vault.VerifyCheckpoint(witness, cp, cp.Head, clock()) != nil || cp.Head.Log != end.Log {
			return vault.ErrConflict
		}
		// The witness lost heads since the capsule (coordinated restore, T5 in the spec).
		lost := cp.RestoredMS > witnessRestored
		if !lost && (end.Sequence > cp.Head.Sequence || end.Sequence == cp.Head.Sequence && end != cp.Head) {
			return vault.ErrConflict
		}
		if in.ConfirmHead != nil && *in.ConfirmHead != end {
			return vault.ErrConflict
		}
		if terminal := in.Membership; terminal != nil {
			if terminal.Org != org || terminal.Vault != id || terminal.Sequence != cp.Head.Sequence ||
				terminal.Link().Hash() != cp.Head.Hash {
				return vault.ErrInvalid
			}
			_, currentMember := terminal.State.Member(user)
			if !currentMember {
				return vault.ErrMissing
			}
		}
		still = end != cp.Head
		if lost {
			still = in.ConfirmHead == nil
			if !still || len(in.Records) > 0 {
				state := before.State
				if still && end.Sequence <= cp.Head.Sequence && in.Membership != nil {
					state = in.Membership.State
				}
				if m, _ := state.Member(user); m.Role != vault.Manager {
					return vault.ErrDenied // only a manager stages or confirms after a lossy witness restore
				}
			}
			if !still {
				// The log installed must hold the witness's head, or the witness never names it.
				if end.Sequence < cp.Head.Sequence {
					return vault.ErrConflict
				}
				var at vault.Record
				if cp.Head.Sequence < from {
					if at, err = vaultRecordAt(ctx, tx, org, id, cp.Head.Sequence); err != nil {
						return err
					}
				} else {
					at = in.Records[cp.Head.Sequence-from]
				}
				if at.Link().Hash() != cp.Head.Hash {
					return vault.ErrConflict
				}
			}
		}
		if still && len(in.Records) == 0 {
			return vault.ErrConflict // nothing to stage, and not the witness's head
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence>=?`, org, id, from); err != nil {
			return err
		}
		prev := base
		for _, record := range in.Records {
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			var recipient *string
			if prev.State.Generation != record.State.Generation {
				recipient = &record.State.Recipient
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_records(org_id,vault_id,sequence,body,new_recipient,kind,replayed) VALUES(?,?,?,?,?,?,1)`, org, id, record.Sequence, string(data), recipient, kind); err != nil {
				if uniqueViolation(err) {
					return vault.ErrConflict
				}
				return err
			}
			prev = record
		}
		head = current
		if !still {
			result, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET sequence=?,hash=?,restored=0,witness_restored=? WHERE org_id=? AND id=? AND sequence=? AND hash=? AND restored=?`, end.Sequence, end.Hash, max(witnessRestored, cp.RestoredMS), org, id, current.Sequence, current.Hash, restored)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				if err == nil {
					err = vault.ErrConflict
				}
				return err
			}
			head = end
			if lost {
				if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_records SET replayed=2 WHERE org_id=? AND vault_id=? AND sequence>? AND replayed=1`, org, id, max(current.Sequence, cp.Head.Sequence)); err != nil {
					return err
				}
			}
			if kind == vault.People {
				if err := forgetRemoved(ctx, tx, org, id, current.Sequence); err != nil {
					return err
				}
				if err := followHead(ctx, tx, before, true); err != nil {
					return err
				}
			}
			if err := noteGoneKeys(ctx, tx, org); err != nil {
				return err
			}
		}
		return event(WithOrg(ctx, org), tx, user, "vault.replay", id)
	})
	return head, still, err
}

// noteWitnessRestore keeps the newest witness restore time a verified checkpoint for a vault
// that is not restored carried (schema 48).
func noteWitnessRestore(ctx context.Context, q queryer, org, id string, cp vault.Checkpoint) error {
	if cp.RestoredMS == 0 {
		return nil
	}
	var one int
	err := q.QueryRowContext(ctx, `UPDATE drive_vaults SET witness_restored=? WHERE org_id=? AND id=? AND restored=0 AND witness_restored<? RETURNING 1`,
		cp.RestoredMS, org, id, cp.RestoredMS).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// vaultRecordAt is the vault's record with that sequence.
func vaultRecordAt(ctx context.Context, q queryer, org, id string, sequence int64) (vault.Record, error) {
	var record vault.Record
	var data []byte
	err := q.QueryRowContext(ctx, `SELECT body FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence=?`, org, id, sequence).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return record, vault.ErrConflict
	}
	if err != nil {
		return record, err
	}
	err = json.Unmarshal(data, &record)
	return record, err
}

// vaultRekeyed is the key target's stored recovery chain replaced from with, the pin a rekey
// moves to. The server verified each link of the chain when it was committed.
func vaultRekeyed(ctx context.Context, q *sql.Tx, org, target, from, to string) (vault.Key, error) {
	rows, err := q.QueryContext(ctx, `SELECT body FROM drive_vault_recovery WHERE org_id=? AND user_id=? ORDER BY sequence`, org, target)
	if err != nil {
		return vault.Key{}, err
	}
	defer rows.Close()
	seen := false
	for rows.Next() {
		var body string
		var record vault.RecoveryRecord
		if err := rows.Scan(&body); err != nil {
			return vault.Key{}, err
		}
		if err := json.Unmarshal([]byte(body), &record); err != nil {
			return vault.Key{}, err
		}
		fp := record.Key.Fingerprint()
		seen = seen || fp == from
		if seen && fp == to && to != from {
			return record.Key, rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return vault.Key{}, err
	}
	return vault.Key{}, vault.ErrConflict
}

// verifyReplayRecovery checks a public proof from the preceding vault pin to the new one.
// It never changes the account recovery chain.
func verifyReplayRecovery(proof []vault.RecoveryRecord, org, target, from, to string) (vault.Key, error) {
	if len(proof) < 2 || from == to || proof[0].Key.Fingerprint() != from ||
		proof[len(proof)-1].Key.Fingerprint() != to {
		return vault.Key{}, vault.ErrConflict
	}
	for i, record := range proof {
		if record.Org != org || record.User != target {
			return vault.Key{}, vault.ErrConflict
		}
		var err error
		if i == 0 {
			err = vault.VerifyRecoveryStart(record)
		} else {
			err = vault.VerifyRecovery(&proof[i-1], record)
		}
		if err != nil {
			return vault.Key{}, vault.ErrConflict
		}
	}
	return proof[len(proof)-1].Key, nil
}
