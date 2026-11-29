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

// Schema 39 (vault spec, "After a capsule restore"): the restore reset marks every vault
// restored, with the reset's time in Unix milliseconds and the snapshot's head sequence. A
// restored vault takes no write until a member replays the records it lost.
const vaultRestoredSchema = `ALTER TABLE drive_vaults ADD COLUMN restored BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vaults ADD COLUMN restored_seq BIGINT NOT NULL DEFAULT 0;`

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

// ReplayVault takes back the records a member's device held past a restored vault's head,
// in batches. Each batch starts after the snapshot's records, at or below the head, and
// replaces any staged record from there: staged records were never writable state. Every
// record must extend the log in order, signed by a member as the log stood before it under
// the key that state pins. The caller must be a member somewhere in the batch's states. A
// witness checkpoint issued after the restore bounds the batch: it may end below the witness's
// head, and the vault stays restored; ending at its sequence it must be its head, which clears
// the mark. So a replay that drops or forks a later record never makes the vault writable.
func (s *Store) ReplayVault(ctx context.Context, user, id string, in vault.Replay, witness *hybridsig.PublicKey, clock func() time.Time) (vault.Head, bool, error) {
	var head vault.Head
	var still bool
	if len(in.Records) > vault.MaxReplay || len(in.Keys) > vault.MaxReplay {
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
		current, last, err := vaultHead(ctx, tx, org, id)
		if err != nil {
			return err
		}
		var restored, snapshot int64
		if err := tx.QueryRowContext(ctx, `SELECT restored,restored_seq FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&restored, &snapshot); err != nil {
			return err
		}
		before := last
		if len(in.Records) > 0 && in.Records[0].Sequence != current.Sequence+1 {
			from := in.Records[0].Sequence
			if from <= snapshot || from > current.Sequence {
				return vault.ErrConflict // the snapshot's own records are never rewritten
			}
			if before, err = vaultRecordAt(ctx, tx, org, id, from-1); err != nil {
				return err
			}
		}
		base := before
		_, member := before.State.Member(user)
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
				if err != nil || enrolled.Fingerprint() != pin.Fingerprint {
					return vault.ErrInvalid
				}
				if signer, err = hybridsig.ParsePublicKey(enrolled.Signing); err != nil {
					return err
				}
			}
			if err := vault.VerifyRecord(&before, record, signer); err != nil {
				return err
			}
			if _, ok := record.State.Member(user); ok {
				member = true
			}
			before = record
		}
		if !member {
			return vault.ErrMissing
		}
		if restored == 0 {
			return vault.ErrConflict // only a restored vault replays
		}
		head = vault.Head{Log: current.Log, Sequence: before.Sequence, Hash: before.Link().Hash()}
		// A checkpoint from before the restore cannot say which head is newest now.
		cp := in.Checkpoint
		if cp.IssuedMS <= restored || vault.VerifyCheckpoint(witness, cp, cp.Head, clock()) != nil || cp.Head.Log != head.Log ||
			head.Sequence > cp.Head.Sequence || head.Sequence == cp.Head.Sequence && head != cp.Head {
			return vault.ErrConflict
		}
		still = head != cp.Head
		// A staged batch only lengthens the log, so a removal it holds is never cut off again.
		if still && head.Sequence <= current.Sequence {
			return vault.ErrConflict
		}
		if len(in.Records) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence>=?`, org, id, in.Records[0].Sequence); err != nil {
				return err
			}
		}
		left := restored
		if !still {
			left = 0
		}
		result, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET sequence=?,hash=?,restored=? WHERE org_id=? AND id=? AND sequence=? AND hash=? AND restored=?`, head.Sequence, head.Hash, left, org, id, current.Sequence, current.Hash, restored)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err == nil {
				err = vault.ErrConflict
			}
			return err
		}
		prevState := base
		for _, record := range in.Records {
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			var recipient *string
			if prevState.State.Generation != record.State.Generation {
				recipient = &record.State.Recipient
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_records(org_id,vault_id,sequence,body,new_recipient) VALUES(?,?,?,?,?)`, org, id, record.Sequence, string(data), recipient); err != nil {
				if uniqueViolation(err) {
					return vault.ErrConflict
				}
				return err
			}
			prevState = record
		}
		return event(WithOrg(ctx, org), tx, user, "vault.replay", id)
	})
	return head, still, err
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
