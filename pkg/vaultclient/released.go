package vaultclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// A released workspace (rollback spec §5.4): one that stays closed after a restore, because the
// witness knows later member changes that nobody can give back, opened once more for one manager
// to take its files out. Every signature, hash and place is checked as in an ordinary open. The one
// thing let through is that the served state is older than what the device or the witness knows.
// Anything that contradicts what they know is refused.
//
// Released stands apart from the Session it came from: nothing of it is a floor, or the open vault,
// of an ordinary open, and it has no signing key.

// ErrReleasedForked: the served records don't lead to a membership head this device, its record or
// the witness knows.
var ErrReleasedForked = errors.New("This workspace's list of members is not an earlier one of the list this device or the witness has seen. The server may have been changed. Tell your administrator.")

// ErrReleasedUnwitnessed: the served state goes past what the witness knows.
var ErrReleasedUnwitnessed = errors.New("The witness does not know this state of the workspace, so it can't be opened here. Tell your administrator.")

// ReleasedInput is what OpenReleased opens from. Checkpoint is the witness's newest one of the
// membership log, whichever head it names.
type ReleasedInput struct {
	HistoryInput
	// Held are the membership records this device kept, if any. When they go further than the
	// served ones, they show whether those lead to the later heads.
	Held []vault.Record
}

// Released is a released workspace's verified, older state. Nothing is shown before CheckFeed.
type Released struct {
	s     *Session
	t     *Tree
	kept  verifiedHistory // the served records and those held after them, for Known only
	known *Tree
}

// OpenReleased verifies the served records and opens the newest key in them for this account.
func (b *Session) OpenReleased(in ReleasedInput) (*Released, error) {
	verified, err := b.verifyRecords(in.HistoryInput)
	if err != nil {
		return nil, err
	}
	floors := b.historyFloors(in.HistoryInput)
	if len(floors) == 0 && !in.FirstOpen {
		return nil, errFirstOpen
	}
	witness, err := vault.ParsePublicKey(in.WitnessKey)
	if err != nil {
		return nil, errCheckpoint
	}
	s := &Session{user: b.user, org: b.org, member: b.member, signing: b.signing, witnessed: b.witnessed}
	head := in.Checkpoint.Head
	dated := s.verifyCheckpoint(witness, in.Checkpoint, head)
	if dated != nil && !errors.Is(dated, ErrClock) {
		return nil, dated
	}
	if err := verified.leadsTo(append(floors, head), in.Held); err != nil {
		return nil, err
	}
	if head.Sequence < verified.head.Sequence {
		return nil, ErrReleasedUnwitnessed
	}
	if s.active, err = s.unwrap(verified); err != nil {
		return nil, err
	}
	if dated != nil {
		return nil, dated
	}
	s.active.checkpoint, s.active.witness = in.Checkpoint, witness
	s.signing = nil // it only reads
	if floor, ok := b.feedFloor[in.Invite.Vault]; ok {
		s.feedFloor = map[string]vault.Head{in.Invite.Vault: floor}
	}
	b.RaiseWitnessed(s.witnessed)
	return &Released{s: s, t: NewTree(in.Invite.Vault), kept: verified.withHeld(in)}, nil
}

// withHeld is the history with the records the device kept after its end. leadsTo found them chained to
// it by hash, but nothing checked their signatures here: they prove something only of a head the device
// itself vouches for (Known). Of their members' keys, those the caller has are in it.
func (v verifiedHistory) withHeld(in ReleasedInput) verifiedHistory {
	if len(in.Held) <= len(v.records) {
		return v
	}
	v.records, v.keys = in.Held, maps.Clone(v.keys)
	last := v.records[len(v.records)-1]
	v.head.Sequence, v.head.Hash = last.Sequence, last.Link().Hash()
	for _, r := range v.records {
		for _, m := range r.State.Members {
			if key, ok := in.key(m.User, m.Fingerprint); ok {
				v.keys[m.Fingerprint] = key
			}
		}
	}
	return v
}

// leadsTo refuses a history that contradicts one of heads: each must be in it or come after it. held
// are later records the device kept: with them "after" is proved, without them only a head at a
// sequence the history has can be compared.
func (v verifiedHistory) leadsTo(heads []vault.Head, held []vault.Record) error {
	links := make([]string, len(held))
	for i, r := range held {
		links[i] = r.Link().Hash()
		if r.Sequence != int64(i)+1 || i > 0 && r.Previous != links[i-1] || i < len(v.records) && links[i] != v.records[i].Link().Hash() {
			return ErrReleasedForked
		}
	}
	if floorsDisagree(heads) {
		return ErrReleasedForked
	}
	for _, h := range heads {
		later := h.Log == v.head.Log && h.Sequence > v.head.Sequence && (h.Sequence > int64(len(links)) || links[h.Sequence-1] == h.Hash)
		if !later && !v.holds(h) {
			return ErrReleasedForked
		}
	}
	return nil
}

// Known takes a feed this device sealed (SealFeed) in an ordinary open: with it CheckFeed also sees
// whether the served feed is a part of the one the device had. It was verified with the members of that
// day, often later ones than the served records name. So it opens with those records, which the device
// kept too: the seal vouches for their head, and the head for each of them. One it can't open, or
// whose records are gone, tells nothing.
func (r *Released) Known(device string, sealed []byte) {
	if r.s.active == nil {
		return
	}
	aead, err := r.s.localCipher()
	if err != nil {
		return
	}
	data, err := aead.Open(nil, nil, sealed, r.s.storedAuth(r.t.vault, device))
	var in struct {
		Members vault.Head `json:"members"`
	}
	if err != nil || json.Unmarshal(data, &in) != nil || !r.kept.holds(in.Members) {
		return
	}
	then := r.kept
	then.head, then.records = in.Members, then.records[:in.Members.Sequence]
	s := &Session{user: r.s.user, org: r.s.org, member: r.s.member, active: &openVault{verifiedHistory: then}}
	if known, err := s.OpenFeed(r.t.vault, device, sealed); err == nil {
		r.known = known
	}
}

// VerifyFeed applies the next part of the served feed, from its first entry on.
func (r *Released) VerifyFeed(entries []vault.FeedEntry) error { return r.s.VerifyFeed(r.t, entries) }

// FeedLogs are the logs of every epoch of the served feed, for CheckFeed's Checkpoints. Unlike an
// ordinary open it does not ask about the next one: the witness may know later epochs.
func (r *Released) FeedLogs() ([]string, error) {
	logs, err := r.s.FeedLogs(r.t)
	if err != nil {
		return nil, err
	}
	return logs[:len(logs)-1], nil
}

// CheckFeed is Session.CheckFeed for a released workspace: a floor or a witness's head may also be
// later than the served feed, but never another one at a place the feed has. NextUnknown is not used.
func (r *Released) CheckFeed(in FeedCheck) error {
	s, t := r.s, r.t
	t.confirmed = false
	logs, err := r.FeedLogs()
	if err != nil {
		return err
	}
	floors := in.floors()
	if floor, ok := s.feedFloor[t.vault]; ok {
		floors = append(floors, floor)
	}
	if len(floors) == 0 && !in.FirstOpen {
		return errors.New("Pass the feed head this device saw last, or FirstOpen")
	}
	if in.Cancelled == nil {
		return errors.New("Pass this device's list of cancelled changes")
	}
	if err := t.checkCancelled(in.Cancelled, in.Evidence); err != nil {
		return err
	}
	if len(in.Checkpoints) != len(logs) {
		return errors.New("Ask the witness about every epoch of the feed")
	}
	var dated error
	heads := slices.Clone(floors)
	for i, cp := range in.Checkpoints {
		if cp.Head.Log != logs[i] {
			return errCheckpoint
		}
		if err := s.verifyCheckpoint(s.active.witness, cp, cp.Head); errors.Is(err, ErrClock) {
			dated = err
		} else if err != nil {
			return err
		}
		heads = append(heads, cp.Head)
	}
	if floorsDisagree(heads) || r.known != nil && !t.holdsFeed(r.known.feed) && !r.known.holdsFeed(t.feed) {
		return ErrFeedForked
	}
	for _, h := range heads {
		if t.checkFloor(h) != nil && !r.later(h) {
			return ErrFeedForked
		}
	}
	if slot := in.Record; slot != nil {
		if epoch, ok := t.restarts[slot.Via]; slot.Via != "" && slot.Epoch <= t.epoch && (!ok || epoch != slot.Epoch) {
			return ErrFeedForked
		}
		if slot.Held && t.feed != slot.Feed && !r.later(slot.Feed) {
			return ErrFeedPastHold
		}
	}
	// A closed epoch counts too: a witness that lost its end was set back, whatever it says of the last.
	for i, n := range t.Lengths() {
		if in.Checkpoints[i].Head.Sequence < n {
			return ErrReleasedUnwitnessed
		}
	}
	if dated != nil {
		return dated
	}
	t.confirmed = true
	return nil
}

// later reports a head past the served feed's: of its current epoch, or of a later one.
func (r *Released) later(h vault.Head) bool {
	epoch := r.s.feedEpoch(h.Log)
	return epoch == r.t.epoch && h.Sequence > r.t.feed.Sequence ||
		epoch > r.t.epoch && (h.Sequence > 1 || h.Sequence == 1 && h.Hash == h.Log)
}

// Witnessed is Session.Witnessed: the newest checkpoint date accepted.
func (r *Released) Witnessed() int64 { return r.s.witnessed }

// Children, OpenName and Version read the checked tree; before CheckFeed they give nothing.
func (r *Released) Children(parent string) []vault.TreeItem {
	if !r.t.confirmed {
		return nil
	}
	return r.t.Children(parent)
}

func (r *Released) OpenName(it vault.TreeItem) (string, error) { return r.s.OpenName(it) }

func (r *Released) Version(file string, number int64) (vault.Revision, bool) {
	if !r.t.confirmed {
		return vault.Revision{}, false
	}
	return r.t.Version(file, number)
}

// BeginOpen opens the revision the checked tree names, and no other. It asks for no fresh
// checkpoint: none could say more than that the state is old. The server ends the release.
func (r *Released) BeginOpen(in RevisionRead) (*RevisionOpener, error) {
	v, ok := r.Version(in.File, in.Number)
	if !ok || !bytes.Equal(v.Unsigned(), in.Manifest.Unsigned()) {
		return nil, errors.New("The file revision does not match the verified tree")
	}
	if len(in.Body) != 0 {
		return nil, errors.New("Invalid file revision")
	}
	key, err := r.s.undatedRevisionKey(in, false)
	if err != nil {
		return nil, err
	}
	return &RevisionOpener{manifest: in.Manifest, hash: sha256.New(), dec: startDecrypt(key)}, nil
}

// Close forgets the workspace's keys and tree.
func (r *Released) Close() {
	r.s.Close()
	r.s.member, r.t, r.known, r.kept = nil, NewTree(r.t.vault), nil, verifiedHistory{}
}
