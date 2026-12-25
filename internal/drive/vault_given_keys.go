package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// GivenKey is the public key of somebody who is gone, as a member's device holds it, and the public
// records that lead to it from a key the vault's history names. A restore can lose both, and their
// owner can't enroll them again.
type GivenKey struct {
	User  string                 `json:"user"`
	Key   vault.Key              `json:"key"`
	Chain []vault.RecoveryRecord `json:"chain,omitempty"`
}

// MaxGivenKeys bounds the keys of one call.
const MaxGivenKeys = 64

// verify is true when the chain is whole and signed, for user in org, and ends at the key.
func (g GivenKey) verify(org string) bool {
	if _, err := hybridsig.ParsePublicKey(g.Key.Signing); err != nil || !vault.ValidRecipient(g.Key.Recipient) {
		return false
	}
	for i, r := range g.Chain {
		if r.Org != org || r.User != g.User {
			return false
		}
		err := vault.VerifyRecoveryStart(r)
		if i > 0 {
			err = vault.VerifyRecovery(&g.Chain[i-1], r)
		}
		if err != nil {
			return false
		}
	}
	return len(g.Chain) == 0 || g.Chain[len(g.Chain)-1].Key.Fingerprint() == g.Key.Fingerprint()
}

// from is the key the history of the vault has to name.
func (g GivenKey) from() string {
	if len(g.Chain) > 0 {
		return g.Chain[0].Key.Fingerprint()
	}
	return g.Key.Fingerprint()
}

// GiveVaultKeys stores the public keys that this server lost of accounts that are gone, without a
// recovery copy: whoever opens vault id for the first time checks its whole history with them. The
// signed history of the vault says which key is whose, so any member may give them. A key of somebody
// who has an account is left alone, as their own device enrolls it again, and so is one that doesn't fit
// what is here.
func (s *Store) GiveVaultKeys(ctx context.Context, user, id string, given []GivenKey) error {
	if len(given) == 0 || len(given) > MaxGivenKeys {
		return vault.ErrInvalid
	}
	var org string
	var lost []GivenKey
	err := s.readTransaction(ctx, func(tx *sql.Tx) (err error) {
		if org, err = vaultPrincipal(ctx, tx, user); err != nil {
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
		if err := vaultWritable(ctx, tx, org, id); err != nil { // its history isn't back yet
			return err
		}
		if lost, err = lostKeys(ctx, tx, org, given); err != nil || len(lost) == 0 {
			return err
		}
		named, err := namedKeys(ctx, tx, org, id, head.Sequence)
		if err != nil {
			return err
		}
		lost = slices.DeleteFunc(lost, func(g GivenKey) bool { return !named[[2]string{g.User, g.from()}] })
		return nil
	})
	if err != nil {
		return err
	}
	if lost = slices.DeleteFunc(lost, func(g GivenKey) bool { return !g.verify(org) }); len(lost) == 0 {
		return nil
	}
	// An erased account never comes back and a signed history only grows, so both still hold here.
	return s.transaction(ctx, func(tx *sql.Tx) error {
		stored := false
		for _, g := range lost {
			added, err := storeGivenKey(ctx, tx, org, g)
			if err != nil {
				return err
			}
			stored = stored || added
		}
		if !stored {
			return nil
		}
		return event(WithOrg(ctx, org), tx, user, "vault.keys_given", id)
	})
}

// lostKeys are those of given whose owner is gone and which can't be read here.
func lostKeys(ctx context.Context, q *sql.Tx, org string, given []GivenKey) ([]GivenKey, error) {
	var members vault.Record
	members.Org = org
	for _, g := range given {
		members.State.Members = append(members.State.Members, vault.Member{User: g.User})
	}
	gone, err := goneMembers(ctx, q, members)
	if err != nil {
		return nil, err
	}
	var lost []GivenKey
	for _, g := range given {
		if !slices.Contains(gone, g.User) {
			continue
		}
		key, err := vaultUserKey(ctx, q, org, g.User)
		if err != nil && !errors.Is(err, vault.ErrMissing) {
			return nil, err
		}
		here := err == nil && key.Fingerprint() == g.from()
		if last := g.Key.Fingerprint(); err == nil && last != g.from() {
			if err := q.QueryRowContext(ctx, `SELECT COUNT(DISTINCT key_fingerprint)=2 FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND key_fingerprint IN (?,?)`,
				org, g.User, g.from(), last).Scan(&here); err != nil {
				return nil, err
			}
		}
		if !here {
			lost = append(lost, g)
		}
	}
	return lost, nil
}

// namedKeys are the pairs of a member and a key's fingerprint in vault id's records up to sequence.
func namedKeys(ctx context.Context, q *sql.Tx, org, id string, sequence int64) (map[[2]string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT body FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence<=?`, org, id, sequence)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	named := map[[2]string]bool{}
	for rows.Next() {
		var body []byte
		var r vault.Record
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		for _, m := range r.State.Members {
			named[[2]string{m.User, m.Fingerprint}] = true
		}
	}
	return named, rows.Err()
}

// storeGivenKey joins g to what is stored of its owner: the records before it, after it, or both. It
// changes nothing when they don't form one chain.
func storeGivenKey(ctx context.Context, tx *sql.Tx, org string, g GivenKey) (bool, error) {
	key, err := vaultUserKey(ctx, tx, org, g.User)
	missing := errors.Is(err, vault.ErrMissing)
	if err != nil && !missing {
		return false, err
	}
	if len(g.Chain) == 0 && !missing {
		return false, nil
	}
	stored, err := column(ctx, tx, `SELECT body FROM drive_vault_recovery WHERE org_id=? AND user_id=? ORDER BY sequence`, org, g.User)
	if err != nil {
		return false, err
	}
	chain := map[int64]vault.RecoveryRecord{}
	for _, body := range stored {
		var r vault.RecoveryRecord
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			return false, err
		}
		chain[r.Sequence] = r
	}
	// Without records of its own, the key here must be one that the given records replaced.
	joins := len(chain) == 0 && (missing || slices.ContainsFunc(g.Chain, func(r vault.RecoveryRecord) bool { return r.Key.Fingerprint() == key.Fingerprint() }))
	var added []vault.RecoveryRecord
	for _, r := range g.Chain {
		if here, ok := chain[r.Sequence]; !ok {
			added = append(added, r)
		} else if here.Hash() != r.Hash() {
			return false, nil
		} else {
			joins = true
		}
	}
	if len(added) == 0 && !missing {
		return false, nil
	}
	if len(chain) > 0 && len(g.Chain) > 0 {
		first, last := g.Chain[0], g.Chain[len(g.Chain)-1]
		if before, ok := chain[first.Sequence-1]; ok {
			joins = vault.VerifyRecovery(&before, first) == nil
		}
		if after, ok := chain[last.Sequence+1]; ok {
			joins = vault.VerifyRecovery(&last, after) == nil
		}
	}
	if !joins {
		return false, nil
	}
	newest := g.Key
	for _, r := range added {
		chain[r.Sequence] = r
	}
	var end int64
	for sequence, r := range chain {
		if sequence > end {
			end, newest = sequence, r.Key
		}
	}
	body, err := json.Marshal(newest)
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES(?,?,?) ON CONFLICT(org_id,user_id) DO UPDATE SET body=excluded.body`, org, g.User, string(body)); err != nil {
		return false, err
	}
	for _, r := range added {
		body, err := json.Marshal(r)
		if err != nil {
			return false, err
		}
		// chain_bytes only counts what an account may still add, and this one adds nothing.
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,key_fingerprint) VALUES(?,?,?,?,?)`, org, g.User, r.Sequence, string(body), r.Key.Fingerprint()); err != nil {
			return false, err
		}
	}
	return true, nil
}
