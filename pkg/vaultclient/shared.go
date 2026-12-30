package vaultclient

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The wire representation is the same as drive.VaultKey, which is server-only.
func (k MemberKey) Fingerprint() string {
	body, _ := json.Marshal(k)
	return vault.Digest(body)
}

type MemberPin struct {
	User        string `json:"user"`
	Fingerprint string `json:"fingerprint"`
}

type Invitation struct {
	Vault string    `json:"vault"`
	Owner MemberPin `json:"owner"`
}

type HistoryInput struct {
	// Kind is what the caller opens the vault as: vault.Workspace for a workspace's, vault.People for
	// a folder that people share. It is never the server's word, and a history of another kind is
	// refused before anything of it is used. There is no default.
	Kind       vault.Kind
	Invite     Invitation
	Records    []vault.Record
	Keys       map[string]MemberKey
	Checkpoint vault.Checkpoint
	WitnessKey string
	// Recovery holds members' recovery chains (GET /api/vault-recovery/{user}/records, all
	// pages), each from registration or from the era of the first key the log pins for them.
	// Older records may pin a chain's earlier keys, and a rekey verifies only when its target's
	// chain replaces the pinned key with the new one.
	Recovery map[string][]RecoveryRecord
	// Pin is the newest head this device verified for the vault before (Session.Head), kept
	// on the device. A history that does not contain it is a rollback or a fork, whatever
	// fresh checkpoint a witness signs for it, so it is refused. A nil Pin needs FirstOpen:
	// a device that has never opened the vault cannot tell an old head from the newest.
	Pin       *vault.Head
	FirstOpen bool
	// Pins are further floors for the membership log, such as the vault's slot in the verified
	// seen-heads record (SeenSlot.Membership). Each must, on its own, be held by the history;
	// a pin at a held sequence with another hash is a fork.
	Pins []vault.Head
}

// key returns the user's key, current or from their recovery chain, with this fingerprint.
func (in HistoryInput) key(user, fingerprint string) (MemberKey, bool) {
	keys := []MemberKey{in.Keys[user]}
	for _, r := range in.Recovery[user] {
		keys = append(keys, MemberKey(r.Key))
	}
	for _, k := range keys {
		if k.Fingerprint() == fingerprint {
			return k, true
		}
	}
	return MemberKey{}, false
}

// replacement returns the shortest verified chain segment from the old pin to the new one.
// The last record signed by the old key can anchor the proof, without earlier rotations.
func (in HistoryInput) replacement(user, from, to string) []RecoveryRecord {
	chain := in.Recovery[user]
	start := -1
	for i, r := range chain {
		fp := r.Key.Fingerprint()
		if fp == from {
			start = i
		}
		if start >= 0 && fp == to && to != from {
			return chain[start : i+1]
		}
	}
	return nil
}

type verifiedHistory struct {
	kind     vault.Kind // as asked for and signed
	head     vault.Head
	records  []vault.Record
	keys     map[string]MemberKey       // by fingerprint, each pinned by a verified record
	recovery map[int64][]RecoveryRecord // by rekey sequence
}

// holds reports whether h is one of the history's heads: same log, and the record at its
// sequence hashes to it.
func (v verifiedHistory) holds(h vault.Head) bool {
	return h.Log == v.head.Log && h.Sequence >= 1 && h.Sequence <= v.head.Sequence &&
		v.records[h.Sequence-1].Link().Hash() == h.Hash
}

type openVault struct {
	verifiedHistory
	identity   *age.HybridIdentity
	index      []byte
	checkpoint vault.Checkpoint
	witness    *hybridsig.PublicKey
}

// verifyHistory is verifyRecords, and refuses a history without every head this device has seen.
func (b *Session) verifyHistory(in HistoryInput) (verifiedHistory, error) {
	verified, err := b.verifyRecords(in)
	if err != nil {
		return verifiedHistory{}, err
	}
	if in.Pin == nil && len(in.Pins) == 0 && !in.FirstOpen {
		return verifiedHistory{}, errFirstOpen
	}
	for _, p := range b.historyFloors(in) {
		if !verified.holds(p) {
			return verifiedHistory{}, errors.New("The vault log is older than one this device has seen: it was rolled back or forked")
		}
	}
	return verified, nil
}

var errFirstOpen = errors.New("Pass the vault head this device saw last, or FirstOpen if it never opened the vault")

// historyFloors are the membership heads this device has seen: the caller's and the Session's own.
func (b *Session) historyFloors(in HistoryInput) []vault.Head {
	floors := slices.Clone(in.Pins)
	if in.Pin != nil {
		floors = append(floors, *in.Pin)
	}
	if floor, seen := b.floor[in.Invite.Vault]; seen {
		floors = append(floors, floor)
	}
	return floors
}

// Check the genesis against a Fingerprint the Session already trusts. All later key pins
// come from the signed manager transitions and are compared to the directory before use.
// Whether the history is the newest one is the caller's to check.
func (b *Session) verifyRecords(in HistoryInput) (verifiedHistory, error) {
	refusal := errors.New("The vault membership records did not verify")
	if !in.Kind.Valid() {
		return verifiedHistory{}, errors.New("Pass the kind of vault this is")
	}
	if b.member == nil || len(in.Records) == 0 || !vault.ID(in.Invite.Vault) {
		return verifiedHistory{}, refusal
	}
	genesis := in.Records[0]
	if genesis.Signer != in.Invite.Owner.User || len(genesis.State.Members) == 0 || genesis.State.Members[0].Fingerprint != in.Invite.Owner.Fingerprint {
		return verifiedHistory{}, errors.New("The vault owner fingerprint does not match the invitation")
	}
	for user, chain := range in.Recovery {
		if verifyChain(chain, b.org, user) != nil {
			return verifiedHistory{}, refusal
		}
	}
	proofs := make(map[int64][]RecoveryRecord)
	var before *vault.Record
	recipients := make(map[string]bool)
	known := make(map[string]bool)
	pinned := make(map[string]MemberKey) // only keys matching a signed fingerprint, by fingerprint
	for i := range in.Records {
		record := &in.Records[i]
		// The signer's key is the one the record pins for them (their new key for a self-rekey).
		pin, found := record.State.Member(record.Signer)
		if !found && before != nil {
			pin, _ = before.State.Member(record.Signer)
		}
		signing, _ := in.key(record.Signer, pin.Fingerprint)
		signer, err := hybridsig.ParsePublicKey(signing.Signing)
		if err != nil || record.Org != b.org || record.Vault != in.Invite.Vault {
			return verifiedHistory{}, refusal
		}
		if in.Kind.Verify(before, *record, signer) != nil {
			return verifiedHistory{}, refusal
		}
		if record.Change == "rekey" {
			// Only the target's recovery key can have moved their pin, whoever signed.
			old, _ := before.State.Member(record.Target)
			next, _ := record.State.Member(record.Target)
			proof := in.replacement(record.Target, old.Fingerprint, next.Fingerprint)
			if proof == nil {
				return verifiedHistory{}, refusal
			}
			proofs[record.Sequence] = slices.Clone(proof)
		}
		if before == nil || before.State.Generation != record.State.Generation {
			if recipients[record.State.Recipient] {
				return verifiedHistory{}, refusal
			}
			recipients[record.State.Recipient] = true
		}
		for _, m := range record.State.Members {
			// Each record names every member again, so a person and their key are looked up once.
			if known[m.User+" "+m.Fingerprint] {
				continue
			}
			key, found := in.key(m.User, m.Fingerprint)
			if !found || !vault.ValidRecipient(key.Recipient) {
				return verifiedHistory{}, errors.New("A vault member fingerprint does not match the signed record")
			}
			pinned[m.Fingerprint] = key
			known[m.User+" "+m.Fingerprint] = true
		}
		before = record
	}
	current := in.Records[len(in.Records)-1]
	head := vault.Head{Log: genesis.Link().Hash(), Sequence: current.Sequence, Hash: current.Link().Hash()}
	return verifiedHistory{in.Kind, head, in.Records, pinned, proofs}, nil
}

func (b *Session) OpenHistory(in HistoryInput) (vault.State, error) {
	b.active = nil
	verified, err := b.verifyHistory(in)
	if err != nil {
		return vault.State{}, err
	}
	witness, err := vault.ParsePublicKey(in.WitnessKey)
	if err != nil {
		return vault.State{}, errCheckpoint
	}
	dated := b.verifyCheckpoint(witness, in.Checkpoint, verified.head)
	if dated != nil && !errors.Is(dated, ErrClock) {
		return vault.State{}, dated
	}
	open, err := b.unwrap(verified)
	if err != nil {
		return vault.State{}, err
	}
	if dated != nil {
		return vault.State{}, dated
	}
	open.checkpoint, open.witness = in.Checkpoint, witness
	b.active = open
	if b.floor == nil {
		b.floor = map[string]vault.Head{}
	}
	b.floor[in.Invite.Vault] = verified.head
	return verified.records[len(verified.records)-1].State, nil
}

// unwrap opens a verified history's newest key for this account, without a checkpoint.
func (b *Session) unwrap(verified verifiedHistory) (*openVault, error) {
	state := verified.records[len(verified.records)-1].State
	member, ok := state.Member(b.user)
	if !ok {
		return nil, errors.New("This account is no longer a vault member")
	}
	if member.Fingerprint != b.publicKey().Fingerprint() {
		return nil, errors.New("The vault key fingerprint changed")
	}
	key, err := unwrapIdentity(member.Wrap, b.member, state.Recipient)
	if err != nil {
		return nil, err
	}
	index, err := decrypt(state.NameIndex, key, 32)
	if err != nil || len(index) != 32 {
		return nil, errors.New("The vault name-index key did not verify")
	}
	return &openVault{verifiedHistory: verified, identity: key, index: index}, nil
}

func unwrapIdentity(wrap []byte, recipient *age.HybridIdentity, expected string) (*age.HybridIdentity, error) {
	secret, err := decrypt(wrap, recipient, 4096)
	if err != nil {
		return nil, err
	}
	key, err := age.ParseHybridIdentity(string(secret))
	if err != nil || key.Recipient().String() != expected {
		return nil, errors.New("The vault key did not verify")
	}
	return key, nil
}

// MembershipChange is add (Key, Role: default editor), remove, or role (Role). Remove and
// role rotate the vault key.
type MembershipChange struct {
	Action string
	Target MemberPin
	Key    MemberKey
	Role   string
	// Clicked is the fingerprint of the key shown beside the person the manager clicked on. In a
	// people folder nobody gets in or a higher role without it.
	Clicked string
}

var roleRank = map[string]int{vault.Reader: 1, vault.Editor: 2, vault.Manager: 3}

func (b *Session) ChangeMembership(in MembershipChange) (vault.Record, error) {
	if b.active == nil || !vault.ValidUserID(in.Target.User) || in.Target.User == b.user {
		return vault.Record{}, errors.New("Open a vault and choose another member")
	}
	before := b.active.records[len(b.active.records)-1]
	actor, found := before.State.Member(b.user)
	if !found || actor.Role != vault.Manager {
		return vault.Record{}, errors.New("A vault manager must change membership")
	}
	record := before
	record.Sequence, record.Previous, record.Signer, record.Change, record.Target = before.Sequence+1, b.active.head.Hash, b.user, in.Action, in.Target.User
	record.State.Members = slices.Clone(before.State.Members)
	current, present := before.State.Member(in.Target.User)
	role := in.Role
	if in.Action == "add" && role == "" {
		role = vault.Editor
	}
	if (in.Action == "add" || in.Action == "role") && role != vault.Reader && role != vault.Editor && role != vault.Manager {
		return vault.Record{}, errors.New("Choose reader, editor or manager")
	}
	if b.active.kind != vault.Workspace {
		// A role is raised for the key the member has in the folder; add checks the key itself.
		key := in.Target.Fingerprint
		if in.Action == "role" {
			key = current.Fingerprint
		}
		if (in.Action == "add" || in.Action == "role" && roleRank[role] > roleRank[current.Role]) && (in.Clicked == "" || in.Clicked != key) {
			return vault.Record{}, errors.New("A manager must choose this person first")
		}
	}
	switch in.Action {
	case "add":
		if present || in.Target.Fingerprint != in.Key.Fingerprint() {
			return vault.Record{}, errors.New("The recipient fingerprint does not match the independently verified key")
		}
		if _, err := hybridsig.ParsePublicKey(in.Key.Signing); err != nil {
			return vault.Record{}, errors.New("Invalid member signing key")
		}
		recipient, err := age.ParseHybridRecipient(in.Key.Recipient)
		if err != nil {
			return vault.Record{}, errors.New("Invalid member recipient key")
		}
		wrap, err := encrypt([]byte(b.active.identity.String()), recipient)
		if err != nil {
			return vault.Record{}, err
		}
		record.State.Members = append(record.State.Members, vault.Member{User: in.Target.User, Fingerprint: in.Target.Fingerprint, Role: role, Wrap: wrap})
		slices.SortFunc(record.State.Members, func(a, b vault.Member) int { return strings.Compare(a.User, b.User) })
	case "remove":
		if !present {
			return vault.Record{}, errors.New("Choose a current vault member")
		}
		record.State.Members = slices.DeleteFunc(record.State.Members, func(m vault.Member) bool { return m.User == in.Target.User })
		if err := b.rotate(&record.State); err != nil {
			return vault.Record{}, err
		}
	case "role":
		if !present || current.Role == role {
			return vault.Record{}, errors.New("Choose a current vault member and a new role")
		}
		for i := range record.State.Members {
			if record.State.Members[i].User == in.Target.User {
				record.State.Members[i].Role = role
			}
		}
		if err := b.rotate(&record.State); err != nil {
			return vault.Record{}, err
		}
	default:
		return vault.Record{}, errors.New("Invalid vault membership operation")
	}
	signed, err := b.active.kind.Sign(record, b.signing)
	if err != nil {
		return vault.Record{}, err
	}
	if err := b.active.kind.Verify(&before, signed, b.signing.Public()); err != nil {
		return vault.Record{}, errors.New("The proposed membership change did not verify")
	}
	return signed, nil
}

func (b *Session) rotate(state *vault.State) error {
	next, err := age.GenerateHybridIdentity()
	if err != nil {
		return err
	}
	previous, err := encrypt([]byte(b.active.identity.String()), next.Recipient())
	if err != nil {
		return err
	}
	index, err := encrypt(b.active.index, next.Recipient())
	if err != nil {
		return err
	}
	for i, m := range state.Members {
		recipient, err := age.ParseHybridRecipient(b.active.keys[m.Fingerprint].Recipient)
		if err != nil {
			return err
		}
		state.Members[i].Wrap, err = encrypt([]byte(next.String()), recipient)
		if err != nil {
			return err
		}
	}
	state.Generation++
	state.Recipient, state.Previous, state.NameIndex = next.Recipient().String(), previous, index
	return nil
}
