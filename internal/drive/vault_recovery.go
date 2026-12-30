package drive

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Schema 36: each account's recovery chain. Only the newest row keeps a copy, the account
// key's secrets encrypted to that row's recovery key; the server never holds either secret.
const vaultRecoverySchema = `
CREATE TABLE drive_vault_recovery (
 org_id TEXT NOT NULL, user_id TEXT NOT NULL, sequence BIGINT NOT NULL CHECK(sequence>0),
 body TEXT NOT NULL, recovery_copy TEXT, PRIMARY KEY(org_id,user_id,sequence),
 FOREIGN KEY(org_id,user_id) REFERENCES drive_vault_user_keys(org_id,user_id) ON DELETE CASCADE
);`

// Schema 40 (DB-M2): each row's account-key fingerprint, so a member reads from its pin's
// era, and the chain's bytes up to it, so the cap needs only the head row.
const vaultRecoveryErasSchema = `
ALTER TABLE drive_vault_recovery ADD COLUMN key_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_vault_recovery ADD COLUMN chain_bytes BIGINT NOT NULL DEFAULT 0;
CREATE INDEX drive_vault_recovery_keys ON drive_vault_recovery(org_id,user_id,key_fingerprint,sequence);`

// Schema 49: the recovery identity sealed under the keyring key (a keyring/1 envelope, opaque
// here), kept beside the copy on the newest row. Its integrity is its own AEAD, not the chain.
const vaultRecoveryEnvelopeSchema = `ALTER TABLE drive_vault_recovery ADD COLUMN keyring_envelope TEXT NOT NULL DEFAULT '';`

// MaxKeyringEnvelope bounds the envelope: the recovery identity's text plus 33 bytes of framing.
const MaxKeyringEnvelope = 4 << 10

// recoveryErasVersion is the schema version whose transaction fills those columns.
const recoveryErasVersion = 40

const (
	// MaxRecoveryChainBytes caps an account's stored chain: 4,105 rotations at the measured
	// 23,240 bytes each (DB-M2 in the vault design). A full chain refuses every commit.
	MaxRecoveryChainBytes = 91 << 20
	// RecoveryPage bounds one history read; the reply says when more follow.
	RecoveryPage = 256
)

// VaultRecovery is an account's newest recovery record and its opaque copy.
type VaultRecovery struct {
	Record vault.RecoveryRecord `json:"record"`
	Copy   []byte               `json:"copy"`
	// Envelope is the keyring/1 envelope of the recovery identity; empty for a self-hosted
	// account. It carries no signature: the browser opens it only under its own keyring key.
	Envelope []byte `json:"keyring_envelope,omitempty"`
}

// validKeyringEnvelope accepts none or a keyring/1 envelope: 0x01, key version, nonce, tag.
func validKeyringEnvelope(b []byte) bool {
	return len(b) == 0 || len(b) >= 33 && len(b) <= MaxKeyringEnvelope && b[0] == 1
}

// vaultRecoveryHead returns the newest record and the chain's bytes through it.
func vaultRecoveryHead(ctx context.Context, q queryer, org, user string) (*vault.RecoveryRecord, int64, error) {
	var body string
	var size int64
	err := q.QueryRowContext(ctx, `SELECT body,chain_bytes FROM drive_vault_recovery WHERE org_id=? AND user_id=? ORDER BY sequence DESC LIMIT 1`, org, user).Scan(&body, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var record vault.RecoveryRecord
	return &record, size, json.Unmarshal([]byte(body), &record)
}

// fillRecoveryEras is schema 40's transaction: it fills the new columns of existing rows.
func fillRecoveryEras(ctx context.Context, tx *sql.Tx) error {
	type row struct {
		org, user, fingerprint string
		sequence, size         int64
	}
	var fill []row
	rows, err := tx.QueryContext(ctx, `SELECT org_id,user_id,sequence,body FROM drive_vault_recovery ORDER BY org_id,user_id,sequence`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r row
		var body string
		var record vault.RecoveryRecord
		if err := rows.Scan(&r.org, &r.user, &r.sequence, &body); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal([]byte(body), &record); err != nil {
			rows.Close()
			return err
		}
		r.fingerprint, r.size = record.Key.Fingerprint(), int64(len(body))
		if n := len(fill); n > 0 && fill[n-1].org == r.org && fill[n-1].user == r.user {
			r.size += fill[n-1].size
		}
		fill = append(fill, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range fill {
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_recovery SET key_fingerprint=?,chain_bytes=? WHERE org_id=? AND user_id=? AND sequence=?`, r.fingerprint, r.size, r.org, r.user, r.sequence); err != nil {
			return err
		}
	}
	return nil
}

// CommitVaultRecovery registers, rotates or (signed by the enrolled recovery key) replaces
// the caller's account key. The first registration also enrols the key it names, unless an
// older client enrolled it before. A retry of the newest record succeeds unchanged.
func (s *Store) CommitVaultRecovery(ctx context.Context, user string, in VaultRecovery) error {
	if !vault.ValidRecoveryCopy(in.Copy, in.Record.Copy) || !validKeyringEnvelope(in.Envelope) {
		return vault.ErrInvalid
	}
	body, err := json.Marshal(in.Record)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		if in.Record.Org != org || in.Record.User != user {
			return vault.ErrDenied
		}
		current, err := vaultUserKey(ctx, tx, org, user)
		first := errors.Is(err, vault.ErrMissing) && in.Record.Change == "register"
		if err != nil && !first {
			return err
		}
		before, size, err := vaultRecoveryHead(ctx, tx, org, user)
		if err != nil {
			return err
		}
		if before != nil && before.Hash() == in.Record.Hash() {
			return nil
		}
		if size += int64(len(body)); size > MaxRecoveryChainBytes {
			return vault.ErrConflict
		}
		if err := vault.VerifyRecovery(before, in.Record); err != nil {
			return err
		}
		if first {
			if err := enrollVaultKey(ctx, tx, org, user, in.Record.Key); err != nil {
				return err
			}
			current = in.Record.Key
		}
		// The chain must start from, and a rotation keep, the enrolled key.
		from := in.Record.Key
		if in.Record.Change == "replace" {
			from = before.Key
		}
		if from.Fingerprint() != current.Fingerprint() {
			return vault.ErrConflict
		}
		if in.Record.Change == "replace" {
			old, _ := json.Marshal(current)
			next, _ := json.Marshal(in.Record.Key)
			result, err := tx.ExecContext(ctx, `UPDATE drive_vault_user_keys SET body=? WHERE org_id=? AND user_id=? AND body=?`, string(next), org, user, string(old))
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return errors.Join(vault.ErrConflict, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_recovery SET recovery_copy=NULL,keyring_envelope='' WHERE org_id=? AND user_id=?`, org, user); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,recovery_copy,key_fingerprint,chain_bytes,keyring_envelope) VALUES(?,?,?,?,?,?,?,?)`,
			org, user, in.Record.Sequence, string(body), base64.StdEncoding.EncodeToString(in.Copy), in.Record.Key.Fingerprint(), size, base64.StdEncoding.EncodeToString(in.Envelope)); err != nil {
			if uniqueViolation(err) {
				return vault.ErrConflict
			}
			return err
		}
		return event(WithOrg(ctx, org), tx, user, "vault.recovery_"+in.Record.Change, user)
	})
}

// ResealVaultRecovery replaces the keyring envelope on the caller's newest record, and nothing else:
// record, copy and account key stay. head is that record's hash, so an envelope made for an older
// recovery identity is a conflict. Only an account that has an envelope gets another.
func (s *Store) ResealVaultRecovery(ctx context.Context, user, head string, envelope []byte) error {
	if len(envelope) == 0 || !validKeyringEnvelope(envelope) {
		return vault.ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		org, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		newest, _, err := vaultRecoveryHead(ctx, tx, org, user)
		if err != nil {
			return err
		}
		if newest == nil {
			return vault.ErrMissing
		}
		if newest.Hash() != head {
			return vault.ErrConflict
		}
		result, err := tx.ExecContext(ctx, `UPDATE drive_vault_recovery SET keyring_envelope=? WHERE org_id=? AND user_id=? AND sequence=? AND recovery_copy IS NOT NULL AND keyring_envelope<>''`,
			base64.StdEncoding.EncodeToString(envelope), org, user, newest.Sequence)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.Join(vault.ErrConflict, err)
		}
		return event(WithOrg(ctx, org), tx, user, "vault.recovery_reseal", user)
	})
}

// VaultRecoveryCopy returns the caller's own newest record and copy, never another account's.
func (s *Store) VaultRecoveryCopy(ctx context.Context, user string) (VaultRecovery, error) {
	var out VaultRecovery
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = VaultRecovery{}
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		var body, sealed, envelope string
		err = tx.QueryRowContext(ctx, `SELECT body,recovery_copy,keyring_envelope FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND recovery_copy IS NOT NULL`, org, user).Scan(&body, &sealed, &envelope)
		if errors.Is(err, sql.ErrNoRows) {
			return vault.ErrMissing
		}
		if err != nil {
			return err
		}
		if out.Copy, err = base64.StdEncoding.DecodeString(sealed); err != nil {
			return err
		}
		if out.Envelope, err = base64.StdEncoding.DecodeString(envelope); err != nil || len(out.Envelope) == 0 {
			out.Envelope = nil
		}
		return json.Unmarshal([]byte(body), &out.Record)
	})
	return out, err
}

// VaultRecoveryHistory returns one page of an account's signed chain, without copies, to
// accounts in its org: a manager's client verifies a replacement key with it before a rekey
// record. The page starts after sequence after or, with key set, at the first record holding
// that account key (the era a member's pin is in). more reports a further page.
func (s *Store) VaultRecoveryHistory(ctx context.Context, user, target, key string, after int64) (records []vault.RecoveryRecord, more bool, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		records = nil
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		from := after
		if key != "" {
			var first sql.NullInt64
			if err := tx.QueryRowContext(ctx, `SELECT MIN(sequence) FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND key_fingerprint=?`, org, target, key).Scan(&first); err != nil {
				return err
			}
			if !first.Valid {
				return vault.ErrMissing
			}
			from = first.Int64 - 1
		}
		rows, err := tx.QueryContext(ctx, `SELECT body FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND sequence>? ORDER BY sequence LIMIT ?`, org, target, from, RecoveryPage+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var body string
			var record vault.RecoveryRecord
			if err := rows.Scan(&body); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(body), &record); err != nil {
				return err
			}
			records = append(records, record)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(records) == 0 {
			return vault.ErrMissing
		}
		return nil
	})
	if more = len(records) > RecoveryPage; more {
		records = records[:RecoveryPage]
	}
	return records, more, err
}
