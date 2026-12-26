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
		var err error
		if i == 0 {
			err = vault.VerifyRecoveryStart(r)
		} else {
			err = vault.VerifyRecovery(&g.Chain[i-1], r)
		}
		if err != nil {
			return false
		}
	}
	return len(g.Chain) == 0 || g.Chain[len(g.Chain)-1].Key.Fingerprint() == g.Key.Fingerprint()
}

// GiveVaultKeys stores the public keys that this server lost of accounts that are gone, without a
// recovery copy: whoever opens vault id for the first time checks its whole history with them. The
// signed history of the vault says which key is whose, so any member may give them: it names one of the
// keys in the chain, and that key's owner signed all the chain says, before it and after. Without a chain
// it has to be the newest key the vault names for them. A key of somebody who has an account is left
// alone, as their own device enrolls it again, and so is one that doesn't fit what is here.
func (s *Store) GiveVaultKeys(ctx context.Context, user, id string, given []GivenKey) error {
	if len(given) == 0 || len(given) > MaxGivenKeys {
		return vault.ErrInvalid
	}
	seen := map[string]bool{}
	for _, g := range given {
		if seen[g.User] {
			return vault.ErrInvalid
		}
		seen[g.User] = true
	}
	var org string
	var lost []GivenKey
	err := s.readTransaction(ctx, func(tx *sql.Tx) (err error) {
		var head vault.Head
		if org, head, err = keysGiver(ctx, tx, user, id); err != nil {
			return err
		}
		if lost, err = lostKeys(ctx, tx, org, given); err != nil || len(lost) == 0 {
			return err
		}
		named, err := namedKeys(ctx, tx, org, id, head.Sequence)
		if err != nil {
			return err
		}
		lost = slices.DeleteFunc(lost, func(g GivenKey) bool { return !named[g.User].leadsTo(g) })
		return nil
	})
	if err != nil {
		return err
	}
	// Hundreds of signatures, so not in a transaction.
	if lost = slices.DeleteFunc(lost, func(g GivenKey) bool { return !g.verify(org) }); len(lost) == 0 {
		return nil
	}
	return s.storeGivenKeys(ctx, user, org, id, lost)
}

// storeGivenKeys stores those of keys that vault id's history vouches for. Who user is and whose keys are
// lost is asked again, as much can happen meanwhile; a signed history only grows.
func (s *Store) storeGivenKeys(ctx context.Context, user, org, id string, keys []GivenKey) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		now, _, err := keysGiver(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if now != org {
			return vault.ErrMissing
		}
		still, err := lostKeys(ctx, tx, org, keys)
		if err != nil {
			return err
		}
		stored := false
		for _, g := range still {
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

// keysGiver is the org and head of vault id when user may give it keys: a member of a vault that is open.
func keysGiver(ctx context.Context, tx *sql.Tx, user, id string) (string, vault.Head, error) {
	org, err := vaultPrincipal(ctx, tx, user)
	if err != nil {
		return "", vault.Head{}, err
	}
	head, current, err := vaultHead(ctx, tx, org, id)
	if err != nil {
		return "", head, err
	}
	if _, ok := current.State.Member(user); !ok {
		return "", head, vault.ErrMissing
	}
	if _, err := peopleMember(ctx, tx, org, id, user); err != nil {
		return "", head, err
	}
	return org, head, vaultWritable(ctx, tx, org, id) // else its history isn't back yet
}

// lostKeys are those of given whose owner is gone and which bring something that isn't here. Only their
// form is looked at.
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
		_, err := vaultUserKey(ctx, q, org, g.User)
		if err != nil && !errors.Is(err, vault.ErrMissing) {
			return nil, err
		}
		missing := err != nil
		if n := len(g.Chain); !missing && n > 0 {
			var here int
			if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND sequence>=? AND sequence<=?`,
				org, g.User, g.Chain[0].Sequence, g.Chain[n-1].Sequence).Scan(&here); err != nil {
				return nil, err
			}
			missing = here < n
		}
		if missing {
			lost = append(lost, g)
		}
	}
	return lost, nil
}

// memberKeys are the fingerprints of one member's keys in a vault's records, and the newest of them.
type memberKeys struct {
	any, ignored map[string]bool
	newest       string
}

func (n memberKeys) leadsTo(g GivenKey) bool {
	if len(g.Chain) == 0 {
		return n.newest != "" && n.newest == g.Key.Fingerprint()
	}
	return slices.ContainsFunc(g.Chain, func(r vault.RecoveryRecord) bool { return n.any[r.Key.Fingerprint()] })
}

// namedKeys are the keys that vault id's records up to sequence name, by member. A record that only a
// manager's word brought back (vaultReplayedSchema) names none: it could make any key somebody's. Every
// record repeats all members, so a key counts only from the record that brings it, and one that such a
// record brought first never does.
func namedKeys(ctx context.Context, q *sql.Tx, org, id string, sequence int64) (map[string]memberKeys, error) {
	rows, err := q.QueryContext(ctx, `SELECT body,replayed FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence<=? ORDER BY sequence`, org, id, sequence)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, before := map[string]memberKeys{}, map[string]string{}
	for rows.Next() {
		var body []byte
		var replayed int
		var r vault.Record
		if err := rows.Scan(&body, &replayed); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, err
		}
		now := make(map[string]string, len(r.State.Members))
		for _, m := range r.State.Members {
			now[m.User] = m.Fingerprint
			if before[m.User] == m.Fingerprint {
				continue
			}
			n, ok := out[m.User]
			if !ok {
				n.any, n.ignored = map[string]bool{}, map[string]bool{}
			}
			switch {
			case replayed < 2 && !n.ignored[m.Fingerprint]:
				n.any[m.Fingerprint], n.newest = true, m.Fingerprint
			case !n.any[m.Fingerprint]:
				n.ignored[m.Fingerprint] = true
			}
			out[m.User] = n
		}
		before = now
	}
	return out, rows.Err()
}

// storedRecovery is a stored recovery record with its row's size columns.
type storedRecovery struct {
	vault.RecoveryRecord
	length int64 // of its body
	total  int64 // chain_bytes
}

// storeGivenKey joins g to what is stored of its owner: the records before it, after it, or both. It
// changes nothing when they don't form one chain.
func storeGivenKey(ctx context.Context, tx *sql.Tx, org string, g GivenKey) (bool, error) {
	key, err := vaultUserKey(ctx, tx, org, g.User)
	missing := errors.Is(err, vault.ErrMissing)
	if err != nil && !missing {
		return false, err
	}
	newest, size, err := vaultRecoveryHead(ctx, tx, org, g.User)
	if err != nil {
		return false, err
	}
	if len(g.Chain) == 0 {
		if !missing || newest != nil && newest.Key.Fingerprint() != g.Key.Fingerprint() {
			return false, nil
		}
		return true, setVaultKey(ctx, tx, org, g.User, g.Key)
	}
	first, last := g.Chain[0], g.Chain[len(g.Chain)-1]
	// The records that g has too, and its neighbours on both sides.
	near, err := recoveryBetween(ctx, tx, org, g.User, first.Sequence-1, last.Sequence+1)
	if err != nil {
		return false, err
	}
	joins := false
	if before, ok := near[first.Sequence-1]; ok {
		if vault.VerifyRecovery(&before.RecoveryRecord, first) != nil {
			return false, nil
		}
		joins = true
	}
	if after, ok := near[last.Sequence+1]; ok {
		if vault.VerifyRecovery(&last, after.RecoveryRecord) != nil {
			return false, nil
		}
		joins = true
	}
	for _, r := range g.Chain {
		if here, ok := near[r.Sequence]; ok {
			if here.Hash() != r.Hash() {
				return false, nil
			}
			joins = true
		}
	}
	if !joins {
		if newest != nil { // a gap
			return false, nil
		}
		// Without records of its own, the key here must be one of the chain's.
		if !missing && !slices.ContainsFunc(g.Chain, func(r vault.RecoveryRecord) bool { return r.Key.Fingerprint() == key.Fingerprint() }) {
			return false, nil
		}
		// Nothing vouches for the bytes of a later record's authority when it comes alone. Stored, an
		// altered one would keep the real chain out for good.
		if first.Sequence > 1 && len(g.Chain) == 1 {
			return false, nil
		}
	}
	bodies, total := make([]string, len(g.Chain)), near[first.Sequence-1].total
	for i, r := range g.Chain {
		body, err := json.Marshal(r)
		if err != nil {
			return false, err
		}
		bodies[i] = string(body)
		total += int64(len(body))
	}
	// Records after these counted from where the chain here began.
	after, more := near[last.Sequence+1]
	shift, end := total+after.length-after.total, last.Key
	if more {
		end = newest.Key
		size += shift
	} else {
		size = total
	}
	if size > MaxRecoveryChainBytes {
		return false, nil
	}
	if err := setVaultKey(ctx, tx, org, g.User, end); err != nil { // its records refer to it
		return false, err
	}
	total = near[first.Sequence-1].total
	for i, r := range g.Chain {
		total += int64(len(bodies[i]))
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,key_fingerprint,chain_bytes) VALUES(?,?,?,?,?,?) ON CONFLICT(org_id,user_id,sequence) DO UPDATE SET chain_bytes=excluded.chain_bytes`,
			org, g.User, r.Sequence, bodies[i], r.Key.Fingerprint(), total); err != nil {
			return false, err
		}
	}
	if more {
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_recovery SET chain_bytes=chain_bytes+? WHERE org_id=? AND user_id=? AND sequence>?`, shift, org, g.User, last.Sequence); err != nil {
			return false, err
		}
	}
	return true, nil
}

func setVaultKey(ctx context.Context, tx *sql.Tx, org, user string, key vault.Key) error {
	body, err := json.Marshal(key)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES(?,?,?) ON CONFLICT(org_id,user_id) DO UPDATE SET body=excluded.body`, org, user, string(body))
	return err
}

// recoveryBetween are user's stored recovery records from one sequence to another, both included.
func recoveryBetween(ctx context.Context, tx *sql.Tx, org, user string, from, to int64) (map[int64]storedRecovery, error) {
	rows, err := tx.QueryContext(ctx, `SELECT body,chain_bytes FROM drive_vault_recovery WHERE org_id=? AND user_id=? AND sequence>=? AND sequence<=?`, org, user, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]storedRecovery{}
	for rows.Next() {
		var body []byte
		var r storedRecovery
		if err := rows.Scan(&body, &r.total); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &r.RecoveryRecord); err != nil {
			return nil, err
		}
		r.length = int64(len(body))
		out[r.Sequence] = r
	}
	return out, rows.Err()
}
