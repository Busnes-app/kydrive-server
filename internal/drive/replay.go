package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Schema 39 (vault spec, "After a capsule restore"): the restore reset marks every vault
// restored, with the reset's time in Unix milliseconds. A restored vault takes no write until
// a member replays the records it lost.
const vaultRestoredSchema = `ALTER TABLE drive_vaults ADD COLUMN restored BIGINT NOT NULL DEFAULT 0;`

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

// ReplayVault appends the records a member's device held past a restored vault's head and
// clears the restored mark. Every record must extend the log in order, signed by a member as
// the log stood before it under the key that state pins, and the witness must vouch for the
// head the replay ends at, in a checkpoint issued after the restore: a replay that drops or
// forks a later record is refused.
func (s *Store) ReplayVault(ctx context.Context, user, id string, in vault.Replay, witness *hybridsig.PublicKey, clock func() time.Time) (vault.Head, error) {
	var head vault.Head
	if len(in.Records) > vault.MaxReplay || len(in.Keys) > vault.MaxReplay {
		return head, vault.ErrInvalid
	}
	keys := make(map[string]*hybridsig.PublicKey, len(in.Keys))
	for _, k := range in.Keys {
		signer, err := hybridsig.ParsePublicKey(k.Signing)
		if err != nil {
			return head, vault.ErrInvalid
		}
		keys[k.Fingerprint()] = signer
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		head = vault.Head{}
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		current, last, err := vaultHead(ctx, tx, org, id)
		if err != nil {
			return err
		}
		// A member as the restored log stands, as on every other vault route; the replayed
		// state must keep them a member too.
		if _, ok := last.State.Member(user); !ok {
			return vault.ErrMissing
		}
		restored, err := vaultRestored(ctx, tx, org, id)
		if err != vault.ErrRestored {
			if err == nil {
				err = vault.ErrConflict // only a restored vault replays
			}
			return err
		}
		before := last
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
			before = record
		}
		if _, ok := before.State.Member(user); !ok {
			return vault.ErrMissing
		}
		head = vault.Head{Log: current.Log, Sequence: before.Sequence, Hash: before.Link().Hash()}
		// A checkpoint from before the restore cannot say which head is newest now.
		if in.Checkpoint.IssuedMS <= restored || vault.VerifyCheckpoint(witness, in.Checkpoint, head, clock()) != nil {
			return vault.ErrConflict
		}
		result, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET sequence=?,hash=?,restored=0 WHERE org_id=? AND id=? AND sequence=? AND hash=? AND restored<>0`, head.Sequence, head.Hash, org, id, current.Sequence, current.Hash)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err == nil {
				err = vault.ErrConflict
			}
			return err
		}
		prev := last
		for _, record := range in.Records {
			data, err := json.Marshal(record)
			if err != nil {
				return err
			}
			var recipient *string
			if prev.State.Generation != record.State.Generation {
				recipient = &record.State.Recipient
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_records(org_id,vault_id,sequence,body,new_recipient) VALUES(?,?,?,?,?)`, org, id, record.Sequence, string(data), recipient); err != nil {
				if uniqueViolation(err) {
					return vault.ErrConflict
				}
				return err
			}
			prev = record
		}
		return event(WithOrg(ctx, org), tx, user, "vault.replay", id)
	})
	return head, err
}
