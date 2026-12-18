//go:build !js

package vaultclient

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// seenServer plays KyIdentity's seen-heads store (append only at the exact head) and forwards
// each append's receipt to a real seen-heads witness, as a device does.
type seenServer struct {
	t         *testing.T
	org, user string
	device    string
	keys      []MemberKey
	logs      map[int64][]SeenLink
	ids       map[int64]string
	last      int64
	// noContinuity is the chain flag forge writes, as a recovered chain carries it.
	noContinuity bool
	witnessKey   *hybridsig.PrivateKey
	publisher    *hybridsig.PrivateKey
	witness      *vault.Witness
	restoredWit  bool
}

func newSeenServer(t *testing.T, ids ...*Identity) *seenServer {
	t.Helper()
	s := &seenServer{t: t, org: uuid.NewString(), user: "usr_a", device: uuid.NewString(), logs: map[int64][]SeenLink{}, ids: map[int64]string{},
		witnessKey: must(hybridsig.Generate()), publisher: must(hybridsig.Generate())}
	for _, id := range ids {
		s.keys = append(s.keys, id.PublicKey())
	}
	s.newWitness(false)
	return s
}

func (s *seenServer) newWitness(restored bool) {
	s.t.Helper()
	init := vault.InitializeWitness
	if restored {
		init = vault.InitializeRestoredWitness
	}
	w := must(init(s.t.Context(), filepath.Join(s.t.TempDir(), "seen.db"), markerPath(s.t), s.witnessKey, s.publisher.Public()))
	s.t.Cleanup(func() { w.Close() })
	s.witness = w
}

// put appends writes in order, each only at its log's exact head (If-Match), and forwards.
func (s *seenServer) put(writes ...SeenWrite) {
	s.t.Helper()
	for _, w := range writes {
		links := s.logs[w.Log]
		if len(links) == 0 {
			s.ids[w.Log] = w.Link.Link.Previous
			if w.Link.Link.Sequence != 2 {
				s.t.Fatal("a log must start at sequence 2")
			}
		} else if prev := links[len(links)-1].Link; w.Link.Link.Previous != prev.Hash() || w.Link.Link.Sequence != prev.Sequence+1 {
			s.t.Fatalf("412: write %+v after %+v", w.Link.Link, prev)
		}
		s.logs[w.Log] = append(links, w.Link)
		s.last = max(s.last, w.Log)
		s.forward(w.Log)
	}
}

// anchor finds a log's anchor among the account's keys.
func (s *seenServer) anchor(index int64) vault.Link {
	for _, k := range s.keys {
		if a := SeenAnchor(s.org, s.user, k.Fingerprint(), index); a.Hash() == s.ids[index] {
			return a
		}
	}
	s.t.Fatal("no anchor")
	return vault.Link{}
}

func (s *seenServer) forward(index int64) {
	s.t.Helper()
	log := s.ids[index]
	var seen int64
	if cp, err := s.witness.Current(s.t.Context(), log); err == nil {
		seen = cp.Head.Sequence
	}
	all := append([]vault.Link{s.anchor(index)}, func() (out []vault.Link) {
		for _, l := range s.logs[index] {
			out = append(out, l.Link)
		}
		return
	}()...)
	var receipts []vault.Receipt
	for _, l := range all {
		if l.Sequence > seen {
			receipts = append(receipts, must(vault.SignReceipt(s.publisher, log, l)))
		}
	}
	for len(receipts) > 0 {
		n := min(len(receipts), vault.MaxReceipts)
		if _, err := s.witness.Advance(s.t.Context(), log, receipts[:n]); err != nil {
			s.t.Fatal(err)
		}
		receipts = receipts[n:]
	}
}

// serve is what GET returns from the pin (or the last log's start) to the head.
func (s *seenServer) serve(pin *SeenPin) []SeenLogLinks {
	from, after := s.last, int64(1)
	if pin != nil {
		from, after = pin.Log, pin.Head.Sequence-1
	}
	var out []SeenLogLinks
	for i := from; i <= s.last; i++ {
		var links []SeenLink
		for _, l := range s.logs[i] {
			if i != from || l.Link.Sequence > after {
				links = append(links, l)
			}
		}
		out = append(out, SeenLogLinks{Index: i, Links: links})
	}
	return out
}

func (s *seenServer) read(ids []*Identity, pin *SeenPin) (SeenRecord, error) {
	return s.readLogs(ids, pin, s.serve(pin))
}

func (s *seenServer) readLogs(ids []*Identity, pin *SeenPin, logs []SeenLogLinks) (SeenRecord, error) {
	s.t.Helper()
	cp, err := s.witness.Current(s.t.Context(), s.ids[logs[len(logs)-1].Index])
	if err != nil {
		s.t.Fatal(err)
	}
	return VerifySeen(SeenRead{Org: s.org, User: s.user, Identities: ids, Pin: pin, Logs: logs, Witness: s.witnessKey.Public(), Checkpoint: cp}, time.Now())
}

// head is the record head as the server holds it, verified by a device with ids.
func (s *seenServer) head(ids ...*Identity) SeenRecord {
	s.t.Helper()
	r, err := s.read(ids, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

// forge writes a raw entry after the head of log index, bypassing Append's floor check, as a
// buggy or hostile writer holding the account key could.
func (s *seenServer) forge(id *Identity, index int64, kind SeenKind, slots []SeenSlot, edit func(*SeenEntry)) SeenWrite {
	s.t.Helper()
	links := s.logs[index]
	e := SeenEntry{Org: s.org, User: s.user, Device: s.device, Kind: kind, NoContinuity: s.noContinuity, Log: index, Slots: sortSlots(slots)}
	if len(links) == 0 {
		e.Sequence, e.Previous = 2, SeenLog(s.org, s.user, id.PublicKey().Fingerprint(), index)
	} else {
		last := links[len(links)-1].Link
		e.Sequence, e.Previous = last.Sequence+1, last.Hash()
	}
	if edit != nil {
		edit(&e)
	}
	l, err := sealSeen(id, e)
	if err != nil {
		s.t.Fatal(err)
	}
	return SeenWrite{Log: index, Link: l}
}

// slot is a vault's floors with a membership head and a feed head in an epoch.
func slot(vaultID string, membership, feed, epoch int64, via string) SeenSlot {
	m := vault.Digest([]byte("membership " + vaultID))
	return SeenSlot{Vault: vaultID, Membership: vault.Head{Log: m, Sequence: membership, Hash: vault.Digest([]byte{byte(membership)})},
		Feed: vault.Head{Log: vault.FeedLog(m, epoch), Sequence: feed, Hash: vault.Digest([]byte{byte(feed), byte(epoch)})}, Epoch: epoch, Via: via}
}

func ids(i ...*Identity) []*Identity { return i }

// The record: an honest chain verifies from a pin and from the current log's start; a stale
// read is ahead of by the witness; a bad digest, signature, account, vault or position is
// refused, never ignored; entry sizes depend only on the bucket.
func TestSeenHeadsRecord(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	s := newSeenServer(t, id)
	a, b := uuid.NewString(), uuid.NewString()
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, false)))
	r := s.head(id)
	if r.Reduced(a) || !r.Reduced(b) || r.Log != 0 || r.Head.Sequence != 2 {
		t.Fatalf("record %+v", r)
	}
	pin := r.Pin()
	writes := must(r.Append(id, s.device, []SeenSlot{slot(a, 2, 3, 0, ""), slot(b, 1, 2, 0, "")}, nil, 0))
	if len(writes) != 1 || writes[0].Link.Link.Previous != r.Head.Hash {
		t.Fatalf("append %+v does not follow the head (If-Match)", writes)
	}
	s.put(writes...)
	stale := s.serve(nil)
	stale[0].Links = stale[0].Links[:1]
	if _, err := s.readLogs(ids(id), nil, stale); !errors.Is(err, ErrSeenBehind) {
		t.Fatalf("stale record: %v", err)
	}
	r2, err := s.read(ids(id), &pin)
	if err != nil {
		t.Fatalf("pinned read: %v", err)
	}
	if got, _ := r2.Slot(b); got != slot(b, 1, 2, 0, "") || r2.Reduced(b) {
		t.Fatalf("slot %+v", got)
	}
	// Older heads are refused by Append itself.
	if _, err := r2.Append(id, s.device, []SeenSlot{slot(a, 2, 2, 0, "")}, nil, 0); err == nil {
		t.Fatal("append dropped a floor")
	}
	// A fork against the local pin.
	fork := pin
	fork.Head.Hash = vault.Digest([]byte("fork"))
	if _, err := s.read(ids(id), &fork); err == nil {
		t.Fatal("forked pin accepted")
	}

	// Tampered served entries.
	other := must(GenerateIdentity())
	mixed := &Identity{member: id.member, signing: other.signing} // sealed to the account, signed by another key
	tamper := map[string]func() []SeenLogLinks{
		"digest": func() []SeenLogLinks {
			l := s.serve(nil)
			l[0].Links[1].Sealed = append([]byte{}, l[0].Links[1].Sealed...)
			l[0].Links[1].Sealed[len(l[0].Links[1].Sealed)-1] ^= 1
			return l
		},
		"signature": func() []SeenLogLinks { return s.withForged(id, mixed, nil) },
		"account": func() []SeenLogLinks {
			return s.withForged(id, id, func(e *SeenEntry) { e.User = "usr_b" })
		},
		"org": func() []SeenLogLinks {
			return s.withForged(id, id, func(e *SeenEntry) { e.Org = uuid.NewString() })
		},
		"replayed entry": func() []SeenLogLinks {
			// KyIdentity re-appends an older sealed entry as a new link (and could forward it).
			l := s.serve(nil)
			old := l[0].Links[0]
			last := l[0].Links[len(l[0].Links)-1].Link
			l[0].Links = append(l[0].Links, SeenLink{Link: vault.Link{Sequence: last.Sequence + 1, Previous: last.Hash(), Record: old.Link.Record}, Sealed: old.Sealed})
			return l
		},
	}
	for name, served := range tamper {
		if _, err := s.readLogs(ids(id), nil, served()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A slot naming no valid vault cannot be encoded, and raw bytes for one are refused.
	bad := r2.Entry
	bad.Slots = []SeenSlot{slot(a, 2, 3, 0, "")}
	bad.Slots[0].Vault = uuid.Nil.String()
	if _, err := bad.encode(); err == nil {
		t.Error("an invalid vault encoded")
	}
	good := r2.Entry
	encoded := must(good.encode())
	at := seenHeaderBytes
	copy(encoded[at:at+16], make([]byte, 16))
	if _, err := decodeSeen(encoded); err == nil {
		t.Error("an invalid vault decoded")
	}

	// Sizes depend on the bucket alone.
	size := func(n int) int {
		var slots []SeenSlot
		for range n {
			slots = append(slots, slot(uuid.NewString(), 1, 2, 0, ""))
		}
		return len(must(StartSeen(id, s.org, s.user, s.device, 0, slots, nil, 0, false)).Link.Sealed)
	}
	if size(1) != size(16) || size(16) >= size(17) || size(17) != size(64) {
		t.Errorf("sizes %d %d %d %d", size(1), size(16), size(17), size(64))
	}
	if _, err := StartSeen(id, s.org, s.user, s.device, 0, make([]SeenSlot, MaxSeenVaults+1), nil, 0, false); !errors.Is(err, ErrTooManyVaults) {
		t.Errorf("an entry above the vault limit: %v", err)
	}
}

// The vault cap (MaxSeenVaults, 256): a record at the cap takes its own vaults' heads, and an
// append that adds one more vault is ErrTooManyVaults, with the message the user sees.
func TestSeenVaultCap(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	s := newSeenServer(t, id)
	slots := make([]SeenSlot, MaxSeenVaults)
	for i := range slots {
		slots[i] = slot(uuid.NewString(), 1, 2, 0, "")
	}
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, slots, nil, 0, false)))
	moved := slices.Clone(s.head(id).Entry.Slots)
	moved[0].Feed.Sequence, moved[0].Feed.Hash = 3, vault.Digest([]byte("next"))
	if _, err := s.head(id).Append(id, s.device, moved, nil, 0); err != nil {
		t.Fatalf("a recorded vault at the cap: %v", err)
	}
	more := append(slices.Clone(moved), slot(uuid.NewString(), 1, 2, 0, ""))
	if _, err := s.head(id).Append(id, s.device, more, nil, 0); !errors.Is(err, ErrTooManyVaults) {
		t.Fatalf("a 257th vault: %v", err)
	}
	if got := ErrTooManyVaults.Error(); got != "This account has reached its limit of 256 encrypted workspaces" {
		t.Errorf("message %q", got)
	}
	if l := Limits(); l.MaxVaults != 256 || !slices.Equal(l.SlotBuckets, []int{16, 64, 256}) || !slices.Equal(l.EvidenceBuckets, []int{64, 256, 1024, 4096, 5632}) ||
		l.MaxEvidence != 5632 || l.MaxVaultEvidence != 4096 || l.MaxCancelled != 4096 {
		t.Errorf("limits %+v", l)
	}
}

// withForged serves the record with one more raw entry by signer, edited by edit.
func (s *seenServer) withForged(reader, signer *Identity, edit func(*SeenEntry)) []SeenLogLinks {
	s.t.Helper()
	head := s.head(reader)
	w := s.forge(signer, head.Log, SeenNormal, head.Entry.Slots, edit)
	l := s.serve(nil)
	l[len(l)-1].Links = append(l[len(l)-1].Links, w.Link)
	return l
}

// An intermediate entry that drops a floor, and a later one that restores it, are refused by
// pinned and fresh devices alike: every transition is checked.
func TestSeenHeadsIntermediateDrop(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	s := newSeenServer(t, id)
	a := uuid.NewString()
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, []SeenSlot{slot(a, 1, 5, 0, "")}, nil, 0, false)))
	pin := s.head(id).Pin()
	s.put(s.forge(id, 0, SeenNormal, []SeenSlot{slot(a, 1, 3, 0, "")}, nil)) // drops the feed floor
	s.put(s.forge(id, 0, SeenNormal, []SeenSlot{slot(a, 1, 6, 0, "")}, nil)) // and restores it
	if _, err := s.read(ids(id), &pin); err == nil {
		t.Fatal("pinned device accepted a dropped floor")
	}
	if _, err := s.read(ids(id), nil); err == nil {
		t.Fatal("fresh device accepted a dropped floor")
	}
}

// fillLog appends honest entries until log index holds n entries.
func (s *seenServer) fillLog(id *Identity, index int64, n int, slots []SeenSlot) {
	s.t.Helper()
	for int64(len(s.logs[index])) < int64(n) {
		s.put(s.forge(id, index, SeenNormal, slots, nil))
	}
}

// TestSeenHeadsDropAndRestoreBeforeRollover (§10): a signed entry lowers a floor and a later
// one, before and across a rollover, restores it. A device pinned before the drop is refused;
// a device served a gap is refused; the honest rollover is accepted, a forged one refused.
func TestSeenHeadsDropAndRestoreBeforeRollover(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	a := uuid.NewString()
	high, low := []SeenSlot{slot(a, 1, 5, 0, "")}, []SeenSlot{slot(a, 1, 3, 0, "")}

	// Honest: a full log rolls over through Append, and every device reads across it.
	s := newSeenServer(t, id)
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, high, nil, 0, false)))
	early := s.head(id).Pin()
	s.fillLog(id, 0, SeenLogEntries, high)
	r := s.head(id)
	writes := must(r.Append(id, s.device, high, nil, 0))
	if len(writes) != 2 || writes[0].Log != 0 || writes[1].Log != 1 {
		t.Fatalf("append at a full log: %+v", writes)
	}
	s.put(writes...)
	across, err := s.read(ids(id), &early)
	if err != nil || across.Log != 1 {
		t.Fatalf("pinned read across the rollover: %+v %v", across, err)
	}
	if _, err := s.read(ids(id), nil); err != nil {
		t.Fatalf("fresh read of the new log: %v", err)
	}
	// Gaps: a missing entry in the middle, the next log withheld, the pin's log compacted.
	gap := s.serve(&early)
	gap[0].Links = slices.Delete(slices.Clone(gap[0].Links), 100, 101)
	if _, err := s.readLogs(ids(id), &early, gap); err == nil {
		t.Error("a gap in the log accepted")
	}
	if _, err := s.readLogs(ids(id), &early, s.serve(&early)[:1]); err == nil {
		t.Error("a log ending in its rollover accepted as the head")
	}
	if _, err := s.readLogs(ids(id), &early, s.serve(&early)[1:]); err == nil {
		t.Error("a pin into a compacted log accepted")
	}

	// Forged rollovers: early, at a normal position, and one whose next log changes its slots.
	for name, build := range map[string]func(s *seenServer){
		"early rollover": func(s *seenServer) {
			s.put(s.forge(id, 0, SeenRollover, high, nil))
			s.put(s.forge(id, 1, SeenNormal, high, func(e *SeenEntry) { e.Cites = s.logs[0][len(s.logs[0])-1].Link.Hash() }))
		},
		"normal entry past the log": func(s *seenServer) {
			s.fillLog(id, 0, SeenLogEntries+1, high)
		},
		"next log changes slots": func(s *seenServer) {
			s.fillLog(id, 0, SeenLogEntries, high)
			s.put(s.forge(id, 0, SeenRollover, high, nil))
			s.put(s.forge(id, 1, SeenNormal, []SeenSlot{slot(a, 1, 6, 0, "")}, func(e *SeenEntry) { e.Cites = s.logs[0][len(s.logs[0])-1].Link.Hash() }))
		},
		"next log cites another link": func(s *seenServer) {
			s.fillLog(id, 0, SeenLogEntries, high)
			s.put(s.forge(id, 0, SeenRollover, high, nil))
			s.put(s.forge(id, 1, SeenNormal, high, func(e *SeenEntry) { e.Cites = vault.Digest([]byte("x")) }))
		},
	} {
		s := newSeenServer(t, id)
		s.put(must(StartSeen(id, s.org, s.user, s.device, 0, high, nil, 0, false)))
		pin := s.head(id).Pin()
		build(s)
		if _, err := s.read(ids(id), &pin); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// Drops: before the rollover, in the rollover itself, and across it in the next log.
	for name, build := range map[string]func(s *seenServer){
		"before the rollover": func(s *seenServer) {
			s.fillLog(id, 0, SeenLogEntries-2, high)
			s.put(s.forge(id, 0, SeenNormal, low, nil))
			s.put(s.forge(id, 0, SeenNormal, high, nil))
			s.put(s.forge(id, 0, SeenRollover, high, nil))
			s.put(s.forge(id, 1, SeenNormal, high, func(e *SeenEntry) { e.Cites = s.logs[0][len(s.logs[0])-1].Link.Hash() }))
		},
		"across the rollover": func(s *seenServer) {
			s.fillLog(id, 0, SeenLogEntries, high)
			s.put(s.forge(id, 0, SeenRollover, low, nil))
			s.put(s.forge(id, 1, SeenNormal, low, func(e *SeenEntry) { e.Cites = s.logs[0][len(s.logs[0])-1].Link.Hash() }))
			s.put(s.forge(id, 1, SeenNormal, high, nil))
		},
	} {
		s := newSeenServer(t, id)
		s.put(must(StartSeen(id, s.org, s.user, s.device, 0, high, nil, 0, false)))
		pin := s.head(id).Pin()
		build(s)
		if _, err := s.read(ids(id), &pin); err == nil {
			t.Errorf("%s: a device pinned before the drop accepted", name)
		}
	}
}

// A key rotation, then a rollover of the new key's log, verifies for a device holding both
// keys from a pin before the rotation, and for one holding only the new key from the current
// log's start. A successor and first entry that do not name each other's key are refused.
func TestSeenHeadsRotationAcrossRollover(t *testing.T) {
	t.Parallel()
	old, replacement := must(GenerateIdentity()), must(GenerateIdentity())
	a := uuid.NewString()
	slots := []SeenSlot{slot(a, 1, 2, 0, "")}
	s := newSeenServer(t, old, replacement)
	s.put(must(StartSeen(old, s.org, s.user, s.device, 0, slots, nil, 0, false)))
	pin := s.head(old).Pin()
	s.put(s.forge(old, 0, SeenNormal, slots, nil))
	s.put(must(s.head(old).Rotate(old, replacement, s.device))...)
	r, err := s.read(ids(old, replacement), &pin)
	if err != nil || r.Key.Fingerprint() != replacement.PublicKey().Fingerprint() {
		t.Fatalf("read across the rotation: %+v %v", r.Key, err)
	}
	if _, err := s.read(ids(old), &pin); err == nil {
		t.Fatal("a device with only the old key read the new key's log")
	}
	s.fillLog(replacement, 1, SeenLogEntries, slots)
	s.put(must(s.head(replacement).Append(replacement, s.device, slots, nil, 0))...)
	if r, err := s.read(ids(old, replacement), &pin); err != nil || r.Log != 2 {
		t.Fatalf("pinned read across rotation and rollover: %+v %v", r, err)
	}
	if _, err := s.read(ids(replacement), nil); err != nil {
		t.Fatalf("new-key device from the current log: %v", err)
	}
	logs := s.serve(&SeenPin{Log: 1, Head: vault.Head{Log: s.ids[1], Sequence: 2, Hash: s.logs[1][0].Link.Hash()}})
	if _, err := s.readLogs(ids(replacement), nil, logs); err != nil {
		t.Fatalf("new-key device from the new key's first log: %v", err)
	}

	// A successor naming a third key: the next log's first entry names the old key, but the
	// successor does not name the key that log is signed with.
	third := must(GenerateIdentity())
	s2 := newSeenServer(t, old, replacement, third)
	s2.put(must(StartSeen(old, s2.org, s2.user, s2.device, 0, slots, nil, 0, false)))
	pin2 := s2.head(old).Pin()
	oldKey, thirdKey := old.PublicKey(), third.PublicKey()
	succ := s2.forge(old, 0, SeenSuccessor, slots, func(e *SeenEntry) { e.Key = &thirdKey })
	s2.put(succ)
	s2.put(s2.forge(replacement, 1, SeenNormal, slots, func(e *SeenEntry) { e.Cites = succ.Link.Link.Hash(); e.Key = &oldKey }))
	if _, err := s2.read(ids(old, replacement), &pin2); err == nil {
		t.Fatal("a rotation whose entries do not name each other accepted")
	}
}

// Reduced assurance (§4.5): no slot, a log without continuity, or a seen-heads witness restored
// after the head's writer checked it; a pinned device re-anchors with the new stamp.
func TestSeenHeadsReducedAssurance(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	s := newSeenServer(t, id)
	a := uuid.NewString()
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, true)))
	r := s.head(id)
	if !r.Reduced(a) || !r.NoContinuity {
		t.Fatal("a log without continuity is not reduced")
	}
	s2 := newSeenServer(t, id)
	s2.put(must(StartSeen(id, s2.org, s2.user, s2.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, false)))
	pin := s2.head(id).Pin()
	if s2.head(id).Reduced(a) {
		t.Fatal("an anchored record is reduced")
	}
	// KyIdentity and the seen-heads witness are restored: the witness stamps restored_ms.
	s2.newWitness(true)
	s2.forward(0)
	restored := s2.head(id)
	if !restored.Reduced(a) || restored.WitnessRestoredMS == 0 {
		t.Fatal("a restored witness is not reduced assurance")
	}
	// A pinned device checks the chain against its pin and re-anchors.
	anchored, err := s2.read(ids(id), &pin)
	if err != nil {
		t.Fatal(err)
	}
	s2.put(must(anchored.Append(id, s2.device, anchored.Entry.Slots, nil, anchored.WitnessRestoredMS))...)
	if s2.head(id).Reduced(a) {
		t.Fatal("still reduced after a pinned device re-anchored")
	}
}

// The floor rule on its own, for each way a slot can move.
func TestCheckSeenFloors(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	via := vault.Digest([]byte("restart"))
	entry := func(restored int64, slots ...SeenSlot) SeenEntry {
		return SeenEntry{SeenRestoredMS: restored, Slots: sortSlots(slots)}
	}
	prev := entry(5, slot(a, 2, 4, 0, ""))
	for name, c := range map[string]struct {
		next SeenEntry
		ok   bool
	}{
		"same":                   {entry(5, slot(a, 2, 4, 0, "")), true},
		"later":                  {entry(6, slot(a, 3, 5, 0, ""), slot(b, 1, 2, 0, "")), true},
		"through a restart":      {entry(5, slot(a, 2, 2, 1, via)), true},
		"slot dropped":           {entry(5, slot(b, 1, 2, 0, "")), false},
		"membership lower":       {entry(5, slot(a, 1, 4, 0, "")), false},
		"feed lower":             {entry(5, slot(a, 2, 3, 0, "")), false},
		"same sequence, fork":    {entry(5, func() SeenSlot { s := slot(a, 2, 4, 0, ""); s.Feed.Hash = via; return s }()), false},
		"new epoch without via":  {entry(5, slot(a, 2, 2, 1, "")), false},
		"via changed in epoch":   {entry(5, slot(a, 2, 4, 0, via)), false},
		"witness stamp backward": {entry(4, slot(a, 2, 4, 0, "")), false},
	} {
		if err := CheckSeenFloors(prev, c.next); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	moved := entry(5, slot(a, 2, 2, 1, via))
	if CheckSeenFloors(moved, entry(5, slot(a, 2, 9, 0, ""))) == nil {
		t.Error("a floor moved back to an earlier epoch")
	}
	// A hold (§4.4 caps) never ends or moves: only the membership head may go on.
	hold := func(s SeenSlot) SeenSlot { s.Held = true; return s }
	held := entry(5, hold(slot(a, 2, 4, 0, "")))
	for name, c := range map[string]struct {
		next SeenEntry
		ok   bool
	}{
		"hold kept":                 {entry(5, hold(slot(a, 2, 4, 0, ""))), true},
		"hold set":                  {held, true},
		"membership on, hold kept":  {entry(5, hold(slot(a, 3, 4, 0, ""))), true},
		"hold dropped":              {entry(5, slot(a, 2, 4, 0, "")), false},
		"held feed moved on":        {entry(5, hold(slot(a, 2, 5, 0, ""))), false},
		"held feed through restart": {entry(5, hold(slot(a, 2, 2, 1, via))), false},
	} {
		from := held
		if name == "hold set" {
			from = prev
		}
		if err := CheckSeenFloors(from, c.next); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The hold is one byte of every slot: it round-trips, and any value but 0 or 1 is refused.
func TestSeenHoldEncoding(t *testing.T) {
	s := slot(uuid.NewString(), 1, 2, 0, "")
	s.Held = true
	e := SeenEntry{Org: uuid.NewString(), User: "usr_a", Device: uuid.NewString(), Sequence: 2, Previous: vault.Digest([]byte("log")), Slots: []SeenSlot{s}}
	encoded := must(e.encode())
	got, err := decodeSeen(encoded)
	if err != nil || !got.Slots[0].Held {
		t.Fatalf("decoded %+v: %v", got.Slots, err)
	}
	at := seenHeaderBytes + seenSlotBytes - 1 // the first slot's last byte
	if encoded[at] != 1 {
		t.Fatalf("the hold byte is %d", encoded[at])
	}
	encoded[at] = 2
	if _, err := decodeSeen(encoded); err == nil {
		t.Fatal("a hold byte of 2 decoded")
	}
	if len(encoded) != SeenEntrySize(16, 64)-hybridsig.SignatureBytes {
		t.Fatalf("an entry is %d bytes, want the bucket's %d", len(encoded), SeenEntrySize(16, 64)-hybridsig.SignatureBytes)
	}
}

// SeenAnchor is a wire contract for KyIdentity, the seen-heads witness and native clients; the
// value was computed independently in Python.
func TestSeenAnchorVector(t *testing.T) {
	got := SeenLog("8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", "usr_a", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", 3)
	if got != "bc0f097018ef4d249fb0d301d11889690c711dc2c4c9e15135aa7a7fa3aa09d6" {
		t.Fatalf("seen log = %s", got)
	}
}

// KyIdentity re-appends the head's own sealed entry at a new position and forwards its
// receipt, so the witness agrees and the floor rule holds: the entry's signed position refuses
// it.
func TestSeenHeadsReplayedEntry(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	s := newSeenServer(t, id)
	a := uuid.NewString()
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, false)))
	pin := s.head(id).Pin()
	s.put(must(s.head(id).Append(id, s.device, []SeenSlot{slot(a, 1, 3, 0, "")}, nil, 0))...)
	last := s.logs[0][len(s.logs[0])-1]
	s.put(SeenWrite{Log: 0, Link: SeenLink{Link: vault.Link{Sequence: last.Link.Sequence + 1, Previous: last.Link.Hash(), Record: last.Link.Record}, Sealed: last.Sealed}})
	if _, err := s.read(ids(id), &pin); err == nil {
		t.Fatal("a replayed entry at a new position accepted")
	}
}

// The seen-heads witness must name exactly the served head: a head KyIdentity holds but never
// forwarded, a checkpoint of another log, or one signed by another key is refused.
func TestSeenHeadsWitnessMismatch(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	s := newSeenServer(t, id)
	a := uuid.NewString()
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, false)))
	r := s.head(id)
	pin := r.Pin()
	unforwarded := must(r.Append(id, s.device, []SeenSlot{slot(a, 1, 3, 0, "")}, nil, 0))[0]
	logs := s.serve(&pin)
	logs[0].Links = append(logs[0].Links, unforwarded.Link)
	if _, err := s.readLogs(ids(id), &pin, logs); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("a head the witness never saw: %v", err)
	}
	read := func(cp vault.Checkpoint, witness *hybridsig.PublicKey) error {
		_, err := VerifySeen(SeenRead{Org: s.org, User: s.user, Identities: ids(id), Pin: &pin, Logs: s.serve(&pin), Witness: witness, Checkpoint: cp}, time.Now())
		return err
	}
	cp := must(s.witness.Current(t.Context(), s.ids[0]))
	if err := read(cp, s.witnessKey.Public()); err != nil {
		t.Fatal(err)
	}
	if err := read(cp, must(hybridsig.Generate()).Public()); err == nil {
		t.Fatal("a checkpoint from another witness key")
	}
	other := newSeenServer(t, id)
	other.witnessKey, other.publisher = s.witnessKey, s.publisher
	other.newWitness(false)
	other.org, other.user = s.org, "usr_b"
	other.put(must(StartSeen(id, other.org, other.user, other.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, false)))
	if err := read(must(other.witness.Current(t.Context(), other.ids[0])), s.witnessKey.Public()); err == nil {
		t.Fatal("a checkpoint of another account's log")
	}
}

// A signed entry whose slot count is past MaxSeenVaults (bucket 0) is refused, not a panic.
func TestSeenDecodeRefusesOversizedCount(t *testing.T) {
	e := SeenEntry{Org: uuid.NewString(), User: "usr_a", Device: uuid.NewString(), Sequence: 2, Previous: vault.Digest([]byte("log")),
		Slots: []SeenSlot{slot(uuid.NewString(), 1, 2, 0, "")}}
	encoded := must(e.encode())
	at := seenHeaderBytes - 4
	copy(encoded[at:], []byte{0, 0, 0x13, 0x88}) // bucket 0, count 5000
	if _, err := decodeSeen(encoded); err == nil {
		t.Fatal("an oversized count decoded")
	}
}

// A chain started without continuity (a recovery that lost the old key) keeps the flag across
// rollovers: a fresh device reading only the current log, after one rollover and after two, is
// in reduced assurance. An entry that drops the flag, in a log or at a rollover, is refused.
func TestSeenHeadsContinuityAcrossRollover(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	a := uuid.NewString()
	slots := []SeenSlot{slot(a, 1, 2, 0, "")}
	s := newSeenServer(t, id)
	s.noContinuity = true
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, slots, nil, 0, true)))
	pin := s.head(id).Pin()
	for log := int64(0); log < 2; log++ {
		s.fillLog(id, log, SeenLogEntries, slots)
		s.put(must(s.head(id).Append(id, s.device, slots, nil, 0))...)
		fresh := s.head(id)
		if fresh.Log != log+1 || !fresh.NoContinuity || !fresh.Reduced(a) {
			t.Fatalf("after rollover %d: log %d, no continuity %v, reduced %v", log+1, fresh.Log, fresh.NoContinuity, fresh.Reduced(a))
		}
	}
	if r, err := s.read(ids(id), &pin); err != nil || !r.Reduced(a) {
		t.Fatalf("pinned read across two rollovers: %v", err)
	}
	// Dropping the flag is refused: in a log, and on a log's first entry after a rollover.
	dropped := s.serve(&pin)
	last := len(dropped) - 1
	w := s.forge(id, s.last, SeenNormal, slots, func(e *SeenEntry) { e.NoContinuity = false })
	dropped[last].Links = append(dropped[last].Links, w.Link)
	if _, err := s.readLogs(ids(id), &pin, dropped); err == nil {
		t.Fatal("an entry that drops the chain flag accepted")
	}
	r := newSeenServer(t, id)
	r.noContinuity = true
	r.put(must(StartSeen(id, r.org, r.user, r.device, 0, slots, nil, 0, true)))
	rpin := r.head(id).Pin()
	r.fillLog(id, 0, SeenLogEntries, slots)
	r.put(r.forge(id, 0, SeenRollover, slots, nil))
	r.put(r.forge(id, 1, SeenNormal, slots, func(e *SeenEntry) {
		e.NoContinuity, e.Cites = false, r.logs[0][len(r.logs[0])-1].Link.Hash()
	}))
	if _, err := r.read(ids(id), &rpin); err == nil {
		t.Fatal("a rollover that drops the chain flag accepted")
	}
}

// Every sealed entry of a bucket has the same length: a normal entry, a rollover and a
// successor (sealed to two keys) alike, so KyIdentity cannot tell a rotation by its size.
func TestSeenSealedSizeIndependentOfKind(t *testing.T) {
	t.Parallel()
	old, replacement := must(GenerateIdentity()), must(GenerateIdentity())
	slots := []SeenSlot{slot(uuid.NewString(), 1, 2, 0, "")}
	s := newSeenServer(t, old, replacement)
	start := must(StartSeen(old, s.org, s.user, s.device, 0, slots, nil, 0, false))
	s.put(start)
	s.fillLog(old, 0, SeenLogEntries, slots)
	roll := must(s.head(old).Append(old, s.device, slots, nil, 0))
	s.put(roll...)
	rot := must(s.head(old).Rotate(old, replacement, s.device))
	want := len(start.Link.Sealed)
	for name, l := range map[string]SeenLink{"rollover": roll[0].Link, "next log": roll[1].Link, "successor": rot[0].Link, "rotated first": rot[1].Link,
		"normal": s.logs[0][5]} {
		if len(l.Sealed) != want {
			t.Errorf("%s: %d bytes, a normal entry %d", name, len(l.Sealed), want)
		}
	}
}

func (s *seenServer) readLaunch(ids []*Identity, pin *SeenPin, logs []SeenLogLinks) (SeenRecord, error) {
	return VerifySeen(SeenRead{Org: s.org, User: s.user, Identities: ids, Pin: pin, Logs: logs, Launch: true}, time.Now())
}

// Shared cancellation evidence (§4.2, §4.4): Append adds items to the head's, rollovers and
// rotations carry them, an entry that drops one is refused even when a later one restores it,
// and the caps refuse a cancellation past MaxSeenVaultEvidence items per vault or MaxSeenEvidence
// per account.
func TestSeenHeadsEvidence(t *testing.T) {
	t.Parallel()
	old, replacement := must(GenerateIdentity()), must(GenerateIdentity())
	a, b := uuid.NewString(), uuid.NewString()
	slots := []SeenSlot{slot(a, 1, 2, 0, "")}
	item := func(vaultID string, kind SeenEvidenceKind, label string) SeenEvidence {
		return SeenEvidence{Vault: vaultID, Kind: kind, Digest: vault.Digest([]byte(label))}
	}
	first := []SeenEvidence{item(a, EvidenceRecord, "r1"), item(a, EvidenceHead, "h1"), item(a, EvidenceHead, "h1")}
	s := newSeenServer(t, old, replacement)
	s.put(must(StartSeen(old, s.org, s.user, s.device, 0, slots, first, 0, false)))
	pin := s.head(old).Pin()
	if got := s.head(old).Evidence(a); len(got) != 2 || got[0].Kind != EvidenceHead || !s.head(old).HoldsEvidence(first) {
		t.Fatalf("evidence sorted and unique: %+v", got)
	}
	s.put(must(s.head(old).Append(old, s.device, slots, []SeenEvidence{item(b, EvidenceHead, "h2")}, 0))...)
	if got := s.head(old); len(got.Entry.Evidence) != 3 || len(got.Evidence(b)) != 1 || len(got.Evidence(uuid.NewString())) != 0 {
		t.Fatalf("appended evidence: %+v", got.Entry.Evidence)
	}
	// An entry that drops an item, then one that restores it: refused from a pin and fresh.
	kept := s.head(old).Entry.Evidence
	s.put(s.forge(old, 0, SeenNormal, slots, func(e *SeenEntry) { e.Evidence = kept[1:] }))
	s.put(s.forge(old, 0, SeenNormal, slots, func(e *SeenEntry) { e.Evidence = kept }))
	if _, err := s.read(ids(old), &pin); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("an intermediate entry dropped an evidence item: %v", err)
	}
	if _, err := s.readLaunch(ids(old), &pin, s.serve(&pin)); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("launch read: an intermediate entry dropped an evidence item: %v", err)
	}

	// Rollover and rotation carry the items; a next log's first entry without them is refused.
	r := newSeenServer(t, old, replacement)
	r.put(must(StartSeen(old, r.org, r.user, r.device, 0, slots, first, 0, false)))
	rpin := r.head(old).Pin()
	r.fillLog(old, 0, SeenLogEntries, slots) // forged without the items
	r2 := newSeenServer(t, old, replacement)
	r2.put(must(StartSeen(old, r2.org, r2.user, r2.device, 0, slots, first, 0, false)))
	r2pin := r2.head(old).Pin()
	items := r2.head(old).Entry.Evidence
	for int64(len(r2.logs[0])) < SeenLogEntries {
		r2.put(r2.forge(old, 0, SeenNormal, slots, func(e *SeenEntry) { e.Evidence = items }))
	}
	roll := must(r2.head(old).Append(old, r2.device, slots, nil, 0))
	r2.put(roll...)
	if got := r2.head(old); got.Log != 1 || !got.HoldsEvidence(first) {
		t.Fatalf("rollover dropped evidence: log %d", got.Log)
	}
	if _, err := r2.read(ids(old), &r2pin); err != nil {
		t.Fatalf("an honest rollover with evidence: %v", err)
	}
	r2.put(must(r2.head(old).Rotate(old, replacement, r2.device))...)
	if got := r2.head(replacement); got.Log != 2 || !got.HoldsEvidence(first) {
		t.Fatal("rotation dropped evidence")
	}
	if _, err := r2.read(ids(replacement, old), &r2pin); err != nil {
		t.Fatalf("a rotation with evidence: %v", err)
	}
	if _, err := r.read(ids(old), &rpin); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("entries without the first entry's evidence: %v", err)
	}

	// Caps: MaxSeenVaultEvidence items per vault, MaxSeenEvidence per account.
	many := func(vaultID string, n int) []SeenEvidence {
		out := make([]SeenEvidence, n)
		for i := range out {
			out[i] = item(vaultID, EvidenceRecord, vaultID+strconv.Itoa(i))
		}
		return out
	}
	c := newSeenServer(t, old)
	c.put(must(StartSeen(old, c.org, c.user, c.device, 0, slots, many(a, MaxSeenVaultEvidence), 0, false)))
	if _, err := c.head(old).Append(old, c.device, slots, many(a, MaxSeenVaultEvidence+1)[MaxSeenVaultEvidence:], 0); !errors.Is(err, ErrTooManyCancelled) || errors.Is(err, ErrAccountTooManyCancelled) {
		t.Fatalf("one item past the vault cap: %v", err)
	}
	// The account cap: one vault at its own cap and the rest in others, then one more anywhere.
	account := many(a, MaxSeenVaultEvidence)
	for left := MaxSeenEvidence - len(account); left > 0; left -= min(left, MaxSeenVaultEvidence) {
		account = append(account, many(uuid.NewString(), min(left, MaxSeenVaultEvidence))...)
	}
	if len(account) != MaxSeenEvidence {
		t.Fatalf("%d items", len(account))
	}
	if _, err := StartSeen(old, c.org, c.user, c.device, 0, slots, account, 0, false); err != nil {
		t.Fatalf("MaxSeenEvidence items: %v", err)
	}
	if _, err := StartSeen(old, c.org, c.user, c.device, 0, slots, append(account, item(b, EvidenceHead, "one more")), 0, false); !errors.Is(err, ErrAccountTooManyCancelled) || !errors.Is(err, ErrTooManyCancelled) {
		t.Fatalf("one item past the account cap: %v", err)
	}
	// An unsorted, duplicated or invalid item cannot be encoded.
	e := c.head(old).Entry
	for name, edit := range map[string]func([]SeenEvidence) []SeenEvidence{
		"unsorted":  func(v []SeenEvidence) []SeenEvidence { v[0], v[1] = v[1], v[0]; return v },
		"duplicate": func(v []SeenEvidence) []SeenEvidence { v[1] = v[0]; return v },
		"kind":      func(v []SeenEvidence) []SeenEvidence { v[0].Kind = 3; return v },
		"digest":    func(v []SeenEvidence) []SeenEvidence { v[0].Digest = "x"; return v },
	} {
		bad := e
		bad.Evidence = edit(slices.Clone(e.Evidence))
		if _, err := bad.encode(); err == nil {
			t.Errorf("%s evidence encoded", name)
		}
	}
}

// Version 1 entries (no evidence section) are refused: every entry has one encoding.
func TestSeenDecodeRefusesVersion1(t *testing.T) {
	e := SeenEntry{Org: uuid.NewString(), User: "usr_a", Device: uuid.NewString(), Sequence: 2, Previous: vault.Digest([]byte("log")),
		Slots: []SeenSlot{slot(uuid.NewString(), 1, 2, 0, "")}}
	encoded := must(e.encode())
	if _, err := decodeSeen(encoded); err != nil {
		t.Fatal(err)
	}
	// A version 2 entry cut short of its evidence section, version byte untouched: refused for
	// the missing section, not the version.
	short := slices.Clone(encoded[:len(encoded)-4-64*seenEvidenceBytes])
	if _, err := decodeSeen(short); err == nil {
		t.Fatal("an entry without the evidence section decoded")
	}
	encoded[4] = 1
	if _, err := decodeSeen(encoded); err == nil {
		t.Fatal("a version 1 entry decoded")
	}
}

// The launch read rule (§4.2): with no seen-heads witness, VerifySeen runs every check but the
// witness's, on a live read, and says the head was not witnessed. Launch mode is explicit: no
// witness without it, or a witness with it, is refused.
func TestVerifySeenLaunch(t *testing.T) {
	t.Parallel()
	id := must(GenerateIdentity())
	a := uuid.NewString()
	s := newSeenServer(t, id)
	s.put(must(StartSeen(id, s.org, s.user, s.device, 0, []SeenSlot{slot(a, 1, 2, 0, "")}, nil, 0, false)))
	pin := s.head(id).Pin()
	s.put(must(s.head(id).Append(id, s.device, []SeenSlot{slot(a, 1, 3, 0, "")}, nil, 0))...)
	rec, err := s.readLaunch(ids(id), &pin, s.serve(&pin))
	if err != nil || rec.Witnessed || rec.Head.Sequence != 3 || rec.WitnessRestoredMS != 0 {
		t.Fatalf("launch read: %+v %v", rec, err)
	}
	if w := s.head(id); !w.Witnessed {
		t.Fatal("a witnessed read is not marked witnessed")
	}
	cp := must(s.witness.Current(t.Context(), s.ids[0]))
	for name, in := range map[string]SeenRead{
		"no witness, not launch": {Org: s.org, User: s.user, Identities: ids(id), Logs: s.serve(nil)},
		"witness and launch":     {Org: s.org, User: s.user, Identities: ids(id), Logs: s.serve(nil), Witness: s.witnessKey.Public(), Checkpoint: cp, Launch: true},
		"witness key and launch": {Org: s.org, User: s.user, Identities: ids(id), Logs: s.serve(nil), Witness: s.witnessKey.Public(), Launch: true},
		"checkpoint and launch":  {Org: s.org, User: s.user, Identities: ids(id), Logs: s.serve(nil), Checkpoint: cp, Launch: true},
	} {
		if _, err := VerifySeen(in, time.Now()); !errors.Is(err, ErrSeenRefused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The pin is the only check on KyIdentity: an older head, a fork from the pin or a gap is
	// refused; a fresh device accepts what is served (the launch residual).
	newer := s.head(id).Pin()
	if _, err := s.readLaunch(ids(id), &newer, s.serve(&pin)); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("a head older than the pin: %v", err)
	}
	forked := newer
	forked.Head.Hash = vault.Digest([]byte("fork"))
	if _, err := s.readLaunch(ids(id), &forked, s.serve(&newer)); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("a fork from the pin: %v", err)
	}
	s.put(must(s.head(id).Append(id, s.device, []SeenSlot{slot(a, 1, 4, 0, "")}, nil, 0))...)
	gap := s.serve(&pin)
	gap[0].Links = append(gap[0].Links[:1:1], gap[0].Links[2])
	if _, err := s.readLaunch(ids(id), &pin, gap); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("a gap: %v", err)
	}
	older := s.serve(nil)
	older[0].Links = older[0].Links[:2]
	if r, err := s.readLaunch(ids(id), nil, older); err != nil || r.Head.Sequence != 3 {
		t.Fatalf("a fresh device reads what is served: %v", err)
	}
	// A forged entry is refused in launch mode too.
	if _, err := s.readLaunch(ids(id), nil, s.withForged(id, must(GenerateIdentity()), nil)); !errors.Is(err, ErrSeenRefused) {
		t.Fatalf("an entry signed by another key: %v", err)
	}
}

// Row 2b's size check (§4.2) at the owner's option C caps: the largest entry, at the largest vault
// and evidence buckets, fits KyIdentity's sealed-entry limit, and two full logs at that size, what
// one device pinned in the older log keeps retained, fit its per-account quota
// (docs/SEEN-HEADS.md in KyIdentity-server: 2 MiB per sealed entry as base64, 512 MiB retained
// per account, 1,024 entries per log). Each entry is counted as KyIdentity #473 counts it against
// the quota (§8.1): the sealed entry as base64 text plus the receipt signature, as base64, kept
// beside it. Today's stored_bytes counts the base64 sealed entry alone, so this is the larger
// figure.
func TestSeenSizesAgainstKyIdentityLimits(t *testing.T) {
	const entryLimit, accountQuota = 2 << 20, 512 << 20
	id := must(GenerateIdentity())
	slots := make([]SeenSlot, MaxSeenVaults)
	for i := range slots {
		slots[i] = slot(uuid.NewString(), 1, 2, 0, "")
	}
	// The account's items, at most MaxSeenVaultEvidence in any one vault.
	evidence := make([]SeenEvidence, MaxSeenEvidence)
	for i := range evidence {
		evidence[i] = SeenEvidence{Vault: slots[i/MaxSeenVaultEvidence].Vault, Kind: EvidenceRecord, Digest: vault.Digest([]byte(strconv.Itoa(i)))}
	}
	w := must(StartSeen(id, uuid.NewString(), "usr_a", uuid.NewString(), 0, slots, evidence, 0, false))
	sealed := len(w.Link.Sealed)
	base64 := (sealed + 2) / 3 * 4                    // the sealed entry as KyIdentity stores it
	receipt := (hybridsig.SignatureBytes + 2) / 3 * 4 // the receipt signature, as base64
	counted := base64 + receipt                       // what #473 counts against the quota
	plain := SeenEntrySize(MaxSeenVaults, MaxSeenEvidence)
	// A full log is 512 entries and its rollover, and the next log's first entry is written
	// with them. A device pinned in the older log keeps it retained while the next log fills,
	// so the worst case is two full logs.
	full := (SeenLogEntries + 2) * counted
	t.Logf("largest entry (%d slots, %d items): plaintext %d, sealed %d, base64 %d, receipt %d, counted %d (entry limit %d)",
		MaxSeenVaults, MaxSeenEvidence, plain, sealed, base64, receipt, counted, entryLimit)
	t.Logf("a full log and the next log's first entry: %d bytes counted; two full logs: %d, %.1f%% of the quota %d (fits %d entries)",
		full, 2*full, float64(2*full)*100/accountQuota, accountQuota, accountQuota/counted)
	if base64 > entryLimit {
		t.Errorf("the largest entry, %d bytes as base64, is over KyIdentity's %d", base64, entryLimit)
	}
	if 2*full > accountQuota {
		t.Errorf("two full logs at the largest buckets, %d bytes, are over KyIdentity's per-account quota %d", 2*full, accountQuota)
	}
	// The figures seen.go, docs/VAULT-INTEGRATION.md and the spec state: 338,423 sealed, 451,232
	// as base64, a 4,520-byte receipt, 455,752 counted, and 2 × 514 × 455,752 = 468,513,056.
	if sealed != 338423 || base64 != 451232 || receipt != 4520 || counted != 455752 || 2*full != 468513056 {
		t.Errorf("the size model changed: %d sealed, %d as base64, %d receipt, %d counted per entry, %d for two full logs; update seen.go, docs/VAULT-INTEGRATION.md and the spec",
			sealed, base64, receipt, counted, 2*full)
	}
	if small := len(must(StartSeen(id, uuid.NewString(), "usr_a", uuid.NewString(), 0, slots[:1], nil, 0, false)).Link.Sealed); small >= sealed {
		t.Errorf("the smallest bucket %d is not below the largest %d", small, sealed)
	}
}

// KyIdentity #473 K1: a chain starts in any log, above 0 only without continuity, and every
// write that starts a log carries its anchor, which KyIdentity stores as the log's sequence 1:
// the anchor's sealed bytes hash to its record, and its link hash is SeenLog, the log's ID.
func TestSeenStartsAnyLogWithItsAnchor(t *testing.T) {
	id, next := must(GenerateIdentity()), must(GenerateIdentity())
	org, user, device := uuid.NewString(), "usr_a", uuid.NewString()
	fp := id.PublicKey().Fingerprint()
	anchored := func(w SeenWrite, key string, index int64) {
		t.Helper()
		a := w.Anchor
		if a == nil || a.Link.Sequence != 1 || a.Link.Previous != "" || a.Link.Record != vault.Digest(a.Sealed) ||
			a.Link.Hash() != SeenLog(org, user, key, index) || w.Link.Link.Sequence != 2 || w.Link.Link.Previous != a.Link.Hash() || w.Log != index {
			t.Fatalf("log %d: the write does not start at its anchor: %+v", index, w)
		}
	}
	slots := []SeenSlot{slot(uuid.NewString(), 1, 2, 0, "")}
	if _, err := StartSeen(id, org, user, device, 3, slots, nil, 0, false); err == nil {
		t.Fatal("a log above 0 started with continuity")
	}
	w := must(StartSeen(id, org, user, device, 3, slots, nil, 0, true))
	anchored(w, fp, 3)
	rec := must(VerifySeen(SeenRead{Org: org, User: user, Identities: []*Identity{id}, Logs: []SeenLogLinks{{Index: 3, Links: []SeenLink{w.Link}}}, Launch: true}, time.Now()))
	if rec.Log != 3 || !rec.NoContinuity || !rec.Reduced(uuid.NewString()) {
		t.Fatalf("the new log's record: %+v", rec)
	}
	anchored(must(StartSeen(id, org, user, device, 0, slots, nil, 0, false)), fp, 0)
	// A rollover's and a rotation's next log start at their anchors too: here the head is the
	// log's last normal entry.
	rec.Head.Sequence = SeenLogEntries + 1
	writes := must(rec.Append(id, device, slots, nil, 0))
	if len(writes) != 2 || writes[0].Anchor != nil {
		t.Fatalf("rollover: %d writes", len(writes))
	}
	anchored(writes[1], fp, 4)
	rotated := must(rec.Rotate(id, next, device))
	if rotated[0].Anchor != nil {
		t.Fatal("a successor carries an anchor")
	}
	anchored(rotated[1], next.PublicKey().Fingerprint(), rec.Log+1)
}
