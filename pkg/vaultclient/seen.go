package vaultclient

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"slices"
	"strconv"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// The cross-device seen-heads record (rollback protection spec §4). Each account keeps a hash
// chain of entries in KyIdentity, sealed to the account's own vault key and signed with its
// signing key, and a second witness checks the chain's head. An entry holds, per vault, the
// newest membership and feed heads a device of the account accepted, so another device of the
// account refuses an older feed even when KyDrive and the feed witness were rolled back
// together. KyIdentity sees fixed-size ciphertexts only.

const (
	seenDomain = "kydrive-seen-heads-v1"
	// SeenLogEntries is how many entries a log holds before its rollover entry.
	SeenLogEntries = 512
	// SeenPageEntries is how many entries KyIdentity serves per GET.
	SeenPageEntries = 64
	// MaxSeenVaults bounds an entry's slots; an account with more vaults is refused.
	MaxSeenVaults = 4096
)

// seenBuckets are the padded slot counts: an entry's size depends on its bucket alone.
var seenBuckets = []int{16, 64, 256, 1024, MaxSeenVaults}

// SeenKind is an entry's role in its log.
type SeenKind uint8

const (
	// SeenNormal records heads.
	SeenNormal SeenKind = iota
	// SeenRollover is the last entry of a full log: the next log's first entry repeats its slots.
	SeenRollover
	// SeenSuccessor is the last entry of a log under a rotated key. It names the new key, is
	// sealed to both keys, and the next log's first entry, under the new key, names the old one.
	SeenSuccessor
)

var (
	// ErrSeenRefused: the record could not be checked. The vault stays closed.
	ErrSeenRefused = errors.New("Can't check this workspace against your other devices")
	// ErrSeenBehind: the seen-heads witness names a later head of the log than KyIdentity
	// served. Read the record again (another device may have written) up to twice, then refuse.
	ErrSeenBehind = errors.New("Your other devices recorded a newer state of this workspace after it was read")
)

// SeenSlot is one vault's floors in an entry.
type SeenSlot struct {
	Vault      string     `json:"vault"`
	Membership vault.Head `json:"membership"`
	Feed       vault.Head `json:"feed"`
	Epoch      int64      `json:"epoch"`
	// Via is the link hash of the restart the feed floor last moved through, or "".
	Via string `json:"via,omitempty"`
}

// SeenEntry is one record entry. Log, Sequence and Previous are its own link's position, so a
// signed entry cannot be moved to another place in the chain.
type SeenEntry struct {
	Org, User, Device string
	Kind              SeenKind
	// NoContinuity marks a chain that continues no earlier record: a recovery that lost the old
	// key. The chain's first entry sets it and every later entry carries it unchanged, across
	// rollovers and rotations, so a device reading only the current log still sees it. Devices
	// with no local floor are then in reduced assurance (§4.5).
	NoContinuity bool
	Log          int64
	Sequence     int64
	Previous     string
	// SeenRestoredMS is the seen-heads witness's restored_ms its writer verified.
	SeenRestoredMS int64
	// Cites is the link hash of the previous log's last entry, on a log's first entry only.
	Cites string
	// Key names the new key on a successor entry, and the old key on the first entry after one.
	Key   *MemberKey
	Slots []SeenSlot
}

// Fixed-width layout, big-endian.
const (
	seenUserBytes      = 128
	seenRecipientBytes = 2048
	seenHeadBytes      = 32 + 8 + 32
	seenSlotBytes      = 16 + 2*seenHeadBytes + 8 + 32 // vault, membership head, feed head, epoch, via
	seenHeaderBytes    = 4 + 1 + 1 + 1 + 16 + 1 + seenUserBytes + 16 + 8 + 8 + 32 + 8 + 32 +
		hybridsig.PublicKeyBytes + 2 + seenRecipientBytes + 2 + 2
)

var seenMagic = []byte("KYSH")

func seenBucket(n int) int {
	for _, b := range seenBuckets {
		if n <= b {
			return b
		}
	}
	return 0
}

// SeenEntrySize is the plaintext size (encoding and signature) of an entry in a bucket.
func SeenEntrySize(bucket int) int {
	return seenHeaderBytes + bucket*seenSlotBytes + hybridsig.SignatureBytes
}

func digestBytes(s string, optional bool) ([]byte, bool) {
	if optional && s == "" {
		return make([]byte, 32), true
	}
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 || hex.EncodeToString(raw) != s {
		return nil, false
	}
	return raw, true
}

func idBytes(s string) ([]byte, bool) {
	if !vault.ID(s) {
		return nil, false
	}
	id := uuid.MustParse(s)
	return id[:], true
}

func putHead(w *bytes.Buffer, h vault.Head) bool {
	log, ok1 := digestBytes(h.Log, false)
	hash, ok2 := digestBytes(h.Hash, false)
	if !ok1 || !ok2 || h.Sequence < 1 {
		return false
	}
	w.Write(log)
	w.Write(binary.BigEndian.AppendUint64(nil, uint64(h.Sequence)))
	w.Write(hash)
	return true
}

func (s SeenSlot) valid() bool {
	_, via := digestBytes(s.Via, true)
	return vault.ID(s.Vault) && via && s.Epoch >= 0 && s.Epoch < vault.MaxFeedEpochs &&
		s.Membership.Sequence >= 1 && s.Feed.Sequence >= 1 && s.Feed.Log == vault.FeedLog(s.Membership.Log, s.Epoch)
}

var errSeenEncoding = errors.New("invalid seen-heads entry")

// encode is the entry's fixed-width encoding: what is signed.
func (e SeenEntry) encode() ([]byte, error) {
	bucket := seenBucket(len(e.Slots))
	org, okOrg := idBytes(e.Org)
	device, okDevice := idBytes(e.Device)
	previous, okPrevious := digestBytes(e.Previous, false)
	cites, okCites := digestBytes(e.Cites, true)
	if bucket == 0 || !okOrg || !okDevice || !okPrevious || !okCites || !vault.ValidUserID(e.User) ||
		e.Kind > SeenSuccessor || e.Log < 0 || e.Sequence < 2 || e.SeenRestoredMS < 0 ||
		!slices.IsSortedFunc(e.Slots, func(a, b SeenSlot) int { return compareStrings(a.Vault, b.Vault) }) {
		return nil, errSeenEncoding
	}
	w := bytes.NewBuffer(make([]byte, 0, seenHeaderBytes+bucket*seenSlotBytes))
	w.Write(seenMagic)
	w.WriteByte(1)
	w.WriteByte(byte(e.Kind))
	w.WriteByte(boolByte(e.NoContinuity))
	w.Write(org)
	w.WriteByte(byte(len(e.User)))
	w.Write(append([]byte(e.User), make([]byte, seenUserBytes-len(e.User))...))
	w.Write(device)
	w.Write(binary.BigEndian.AppendUint64(nil, uint64(e.Log)))
	w.Write(binary.BigEndian.AppendUint64(nil, uint64(e.Sequence)))
	w.Write(previous)
	w.Write(binary.BigEndian.AppendUint64(nil, uint64(e.SeenRestoredMS)))
	w.Write(cites)
	if e.Key == nil {
		w.Write(make([]byte, hybridsig.PublicKeyBytes+2+seenRecipientBytes))
	} else {
		if len(e.Key.Signing) != hybridsig.PublicKeyBytes || len(e.Key.Recipient) > seenRecipientBytes || !vault.ValidRecipient(e.Key.Recipient) {
			return nil, errSeenEncoding
		}
		if _, err := hybridsig.ParsePublicKey(e.Key.Signing); err != nil {
			return nil, errSeenEncoding
		}
		w.Write(e.Key.Signing)
		w.Write(binary.BigEndian.AppendUint16(nil, uint16(len(e.Key.Recipient))))
		w.Write(append([]byte(e.Key.Recipient), make([]byte, seenRecipientBytes-len(e.Key.Recipient))...))
	}
	w.Write(binary.BigEndian.AppendUint16(nil, uint16(bucket)))
	w.Write(binary.BigEndian.AppendUint16(nil, uint16(len(e.Slots))))
	for i, s := range e.Slots {
		id, _ := idBytes(s.Vault)
		via, _ := digestBytes(s.Via, true)
		if !s.valid() || i > 0 && e.Slots[i-1].Vault == s.Vault {
			return nil, errSeenEncoding
		}
		w.Write(id)
		if !putHead(w, s.Membership) || !putHead(w, s.Feed) {
			return nil, errSeenEncoding
		}
		w.Write(binary.BigEndian.AppendUint64(nil, uint64(s.Epoch)))
		w.Write(via)
	}
	w.Write(make([]byte, (bucket-len(e.Slots))*seenSlotBytes))
	return w.Bytes(), nil
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

// seenReader reads the fixed-width fields in order and remembers the first failure.
type seenReader struct {
	data []byte
	ok   bool
}

func (r *seenReader) take(n int) []byte {
	if !r.ok || n < 0 || len(r.data) < n {
		r.ok = false
		return make([]byte, max(n, 0))
	}
	out := r.data[:n]
	r.data = r.data[n:]
	return out
}

func (r *seenReader) u64() int64 {
	v := binary.BigEndian.Uint64(r.take(8))
	if v > 1<<62 {
		r.ok = false
	}
	return int64(v)
}

func (r *seenReader) u16() int { return int(binary.BigEndian.Uint16(r.take(2))) }

func (r *seenReader) digest(optional bool) string {
	raw := r.take(32)
	if optional && bytes.Equal(raw, make([]byte, 32)) {
		return ""
	}
	return hex.EncodeToString(raw)
}

func (r *seenReader) id() string {
	id, err := uuid.FromBytes(r.take(16))
	if err != nil {
		r.ok = false
	}
	return id.String()
}

func (r *seenReader) zeros(n int) {
	if !bytes.Equal(r.take(n), make([]byte, n)) {
		r.ok = false
	}
}

func (r *seenReader) head() vault.Head {
	return vault.Head{Log: r.digest(false), Sequence: r.u64(), Hash: r.digest(false)}
}

// decodeSeen parses an encoding. It re-encodes the result and requires the same bytes, so
// every entry has exactly one encoding.
func decodeSeen(data []byte) (SeenEntry, error) {
	r := &seenReader{data: data, ok: true}
	var e SeenEntry
	if !bytes.Equal(r.take(4), seenMagic) || r.take(1)[0] != 1 {
		return SeenEntry{}, errSeenEncoding
	}
	e.Kind = SeenKind(r.take(1)[0])
	e.NoContinuity = r.take(1)[0] == 1
	e.Org = r.id()
	n := int(r.take(1)[0])
	e.User = string(r.take(seenUserBytes)[:min(n, seenUserBytes)])
	e.Device = r.id()
	e.Log, e.Sequence = r.u64(), r.u64()
	e.Previous = r.digest(false)
	e.SeenRestoredMS = r.u64()
	e.Cites = r.digest(true)
	signing := r.take(hybridsig.PublicKeyBytes)
	rlen := r.u16()
	recipient := r.take(seenRecipientBytes)
	if !bytes.Equal(signing, make([]byte, hybridsig.PublicKeyBytes)) {
		e.Key = &MemberKey{Recipient: string(recipient[:min(rlen, seenRecipientBytes)]), Signing: bytes.Clone(signing)}
	}
	bucket, count := r.u16(), r.u16()
	if bucket == 0 || seenBucket(count) != bucket {
		return SeenEntry{}, errSeenEncoding
	}
	for range count {
		s := SeenSlot{Vault: r.id(), Membership: r.head(), Feed: r.head(), Epoch: r.u64(), Via: r.digest(true)}
		e.Slots = append(e.Slots, s)
	}
	r.zeros((bucket - count) * seenSlotBytes)
	if !r.ok || len(r.data) != 0 {
		return SeenEntry{}, errSeenEncoding
	}
	again, err := e.encode()
	if err != nil || !bytes.Equal(again, data) {
		return SeenEntry{}, errSeenEncoding
	}
	return e, nil
}

// SeenAnchor is link 1 of a record log: it names the org, the account, its signing key's
// fingerprint and the log's index.
func SeenAnchor(org, user, fingerprint string, index int64) vault.Link {
	return vault.Link{Sequence: 1, Record: vault.Digest([]byte(seenDomain + "\x00" + org + "\x00" + user + "\x00" + fingerprint + "\x00" + strconv.FormatInt(index, 10)))}
}

// SeenLog is a record log's ID, its anchor's hash.
func SeenLog(org, user, fingerprint string, index int64) string {
	return SeenAnchor(org, user, fingerprint, index).Hash()
}

// SeenLink is one served (link, sealed entry) pair.
type SeenLink struct {
	Link   vault.Link `json:"link"`
	Sealed []byte     `json:"sealed"`
}

// seenRecipients is how many age recipient stanzas every sealed entry carries.
const seenRecipients = 2

// sealSeen signs e with id and seals it to id and any extra recipients, padded to
// seenRecipients stanzas.
func sealSeen(id *Identity, e SeenEntry, extra ...MemberKey) (SeenLink, error) {
	encoded, err := e.encode()
	if err != nil {
		return SeenLink{}, err
	}
	sig, err := id.signing.Sign(seenDomain, encoded)
	if err != nil {
		return SeenLink{}, err
	}
	if len(extra) > seenRecipients-1 {
		return SeenLink{}, errSeenEncoding
	}
	recipients := []age.Recipient{id.member.Recipient()}
	for _, k := range extra {
		r, err := age.ParseHybridRecipient(k.Recipient)
		if err != nil {
			return SeenLink{}, errSeenEncoding
		}
		recipients = append(recipients, r)
	}
	// Every entry has seenRecipients stanzas, so a successor (sealed to the old and new keys)
	// is as long as any other entry of its bucket. The padding recipient is a fresh key whose
	// identity is discarded: it opens nothing.
	for len(recipients) < seenRecipients {
		pad, err := age.GenerateHybridIdentity()
		if err != nil {
			return SeenLink{}, err
		}
		recipients = append(recipients, pad.Recipient())
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, recipients...)
	if err != nil {
		return SeenLink{}, err
	}
	if _, err := w.Write(append(encoded, sig...)); err != nil {
		return SeenLink{}, err
	}
	if err := w.Close(); err != nil {
		return SeenLink{}, err
	}
	return SeenLink{Link: vault.Link{Sequence: e.Sequence, Previous: e.Previous, Record: vault.Digest(out.Bytes())}, Sealed: out.Bytes()}, nil
}

// openSeen checks a served pair's digest, decrypts it with any of ids and checks its signature
// with signer and its position against its link.
func openSeen(l SeenLink, ids []*Identity, signer *hybridsig.PublicKey) (SeenEntry, error) {
	if vault.Digest(l.Sealed) != l.Link.Record {
		return SeenEntry{}, ErrSeenRefused
	}
	identities := make([]age.Identity, 0, len(ids))
	for _, id := range ids {
		identities = append(identities, id.member)
	}
	var plain []byte
	r, err := age.Decrypt(bytes.NewReader(l.Sealed), identities...)
	if err == nil {
		limit := int64(SeenEntrySize(MaxSeenVaults))
		plain, err = io.ReadAll(io.LimitReader(r, limit+1))
		if int64(len(plain)) > limit {
			err = errSeenEncoding
		}
	}
	if err != nil || len(plain) < hybridsig.SignatureBytes {
		return SeenEntry{}, ErrSeenRefused
	}
	encoded, sig := plain[:len(plain)-hybridsig.SignatureBytes], plain[len(plain)-hybridsig.SignatureBytes:]
	if signer.Verify(seenDomain, encoded, sig) != nil {
		return SeenEntry{}, ErrSeenRefused
	}
	e, err := decodeSeen(encoded)
	if err != nil || e.Sequence != l.Link.Sequence || e.Previous != l.Link.Previous {
		return SeenEntry{}, ErrSeenRefused
	}
	return e, nil
}

// CheckSeenFloors is the floor rule between an entry and the one before it: every vault slot
// is kept, with the same heads or later ones; a feed floor whose log changed moved to a later
// epoch through a restart it names in Via; and the witness restore stamp never goes back.
func CheckSeenFloors(prev, next SeenEntry) error {
	if next.SeenRestoredMS < prev.SeenRestoredMS {
		return ErrSeenRefused
	}
	slots := make(map[string]SeenSlot, len(next.Slots))
	for _, s := range next.Slots {
		slots[s.Vault] = s
	}
	later := func(a, b vault.Head) bool {
		return a.Log == b.Log && (b.Sequence > a.Sequence || b.Sequence == a.Sequence && b.Hash == a.Hash)
	}
	for _, p := range prev.Slots {
		n, ok := slots[p.Vault]
		if !ok || !later(p.Membership, n.Membership) {
			return ErrSeenRefused
		}
		if n.Feed.Log == p.Feed.Log {
			if n.Epoch != p.Epoch || n.Via != p.Via || !later(p.Feed, n.Feed) {
				return ErrSeenRefused
			}
		} else if n.Epoch <= p.Epoch || n.Via == "" || n.Via == p.Via {
			return ErrSeenRefused
		}
	}
	return nil
}

// SeenLogLinks are one log's served entries in order, its GET pages joined.
type SeenLogLinks struct {
	Index int64      `json:"log"`
	Links []SeenLink `json:"links"`
}

// SeenPin is a device's record pin: the newest record head it verified, with its log's index.
type SeenPin struct {
	Log  int64      `json:"log"`
	Head vault.Head `json:"head"`
}

// SeenRead is what VerifySeen checks.
type SeenRead struct {
	Org, User string
	// Identities are this device's own unlocked account identities, the current one and any
	// earlier one it still holds. Keys are never taken from KyIdentity or KyDrive; an older
	// key is learned only from a rotation both keys signed.
	Identities []*Identity
	// Pin is the device's record pin, or nil. Logs then start at the pin's entry (GET with
	// after = pin sequence - 1); without one, at the start of the current log.
	Pin  *SeenPin
	Logs []SeenLogLinks
	// Witness is the seen-heads witness's key from the device's configuration, and Checkpoint
	// its fresh checkpoint of the head's log.
	Witness    *hybridsig.PublicKey
	Checkpoint vault.Checkpoint
}

// SeenRecord is a verified record head.
type SeenRecord struct {
	Org, User string
	Log       int64
	Head      vault.Head
	Entry     SeenEntry
	// Key is the account key the head's log is signed with.
	Key MemberKey
	// NoContinuity is the head entry's chain flag (SeenEntry.NoContinuity).
	NoContinuity      bool
	WitnessRestoredMS int64
}

// Pin is what the device stores after a verified read or its own append.
func (r SeenRecord) Pin() SeenPin {
	return SeenPin{Log: r.Log, Head: r.Head}
}

// Slot is the head entry's slot for a vault.
func (r SeenRecord) Slot(vaultID string) (SeenSlot, bool) {
	i, ok := slices.BinarySearchFunc(r.Entry.Slots, vaultID, func(s SeenSlot, v string) int { return compareStrings(s.Vault, v) })
	if !ok {
		return SeenSlot{}, false
	}
	return r.Entry.Slots[i], true
}

// Reduced reports reduced assurance (§4.5) for a device with no local floor for the vault: the
// record has no slot for it, the chain continues no earlier record, or the seen-heads witness was
// restored after the head entry's writer last checked it.
func (r SeenRecord) Reduced(vaultID string) bool {
	_, ok := r.Slot(vaultID)
	return !ok || r.NoContinuity || r.WitnessRestoredMS > r.Entry.SeenRestoredMS
}

type seenKey struct {
	key MemberKey
	pub *hybridsig.PublicKey
}

func newSeenKey(k MemberKey) (seenKey, bool) {
	pub, err := hybridsig.ParsePublicKey(k.Signing)
	return seenKey{k, pub}, err == nil && vault.ValidRecipient(k.Recipient)
}

// VerifySeen applies the read rule (§4.2): every entry from the pin (or the current log's
// start) to the head is checked for its digest, chain, signature, decryption, position and the
// floor rule against the one before it; logs follow each other only through a rollover or a
// successor whose next log cites it; and the seen-heads witness's fresh checkpoint names
// exactly the head. Anything missing, including a gap left by compaction, is refused.
func VerifySeen(in SeenRead, now time.Time) (SeenRecord, error) {
	if len(in.Logs) == 0 || len(in.Identities) == 0 || in.Witness == nil {
		return SeenRecord{}, ErrSeenRefused
	}
	for i, l := range in.Logs {
		if len(l.Links) == 0 || l.Index < 0 || i > 0 && l.Index != in.Logs[i-1].Index+1 {
			return SeenRecord{}, ErrSeenRefused
		}
	}
	if in.Pin != nil && (in.Pin.Log != in.Logs[0].Index || in.Logs[0].Links[0].Link.Sequence != in.Pin.Head.Sequence) {
		return SeenRecord{}, ErrSeenRefused
	}
	// Each log's ID: the pin's, or the one its first entry links to.
	ids := make([]string, len(in.Logs))
	for i, l := range in.Logs {
		switch {
		case i == 0 && in.Pin != nil:
			ids[i] = in.Pin.Head.Log
		case l.Links[0].Link.Sequence == 2:
			ids[i] = l.Links[0].Link.Previous
		default:
			return SeenRecord{}, ErrSeenRefused // a log read from its middle without a pin: a gap
		}
	}
	keys, err := seenKeys(in, ids)
	if err != nil {
		return SeenRecord{}, err
	}

	var prev *SeenEntry
	var prevLink vault.Link
	var head vault.Head
	for i, l := range in.Logs {
		for j, sl := range l.Links {
			want := int64(2)
			if j > 0 {
				want = l.Links[j-1].Link.Sequence + 1
			} else if i == 0 && in.Pin != nil {
				want = in.Pin.Head.Sequence
			}
			link := sl.Link
			switch {
			case link.Sequence != want:
				return SeenRecord{}, ErrSeenRefused
			case j > 0 && link.Previous != l.Links[j-1].Link.Hash():
				return SeenRecord{}, ErrSeenRefused
			case link.Sequence == 2 && link.Previous != ids[i]:
				return SeenRecord{}, ErrSeenRefused
			case i == 0 && j == 0 && in.Pin != nil && link.Hash() != in.Pin.Head.Hash:
				return SeenRecord{}, ErrSeenRefused
			}
			e, err := openSeen(sl, in.Identities, keys[i].pub)
			if err != nil || e.Org != in.Org || e.User != in.User || e.Log != l.Index {
				return SeenRecord{}, ErrSeenRefused
			}
			if j > 0 && prev.Kind != SeenNormal {
				return SeenRecord{}, ErrSeenRefused // nothing follows a rollover or successor in its log
			}
			if err := checkSeenPosition(e, prev, prevLink, keys, i); err != nil {
				return SeenRecord{}, err
			}
			if j == len(l.Links)-1 && i < len(in.Logs)-1 && e.Kind == SeenNormal {
				return SeenRecord{}, ErrSeenRefused // a log continued past a normal entry
			}
			prev, prevLink = &e, link
			head = vault.Head{Log: ids[i], Sequence: link.Sequence, Hash: link.Hash()}
		}
	}
	// A log that ends in a rollover or successor is not a head: its next log was withheld.
	if prev.Kind != SeenNormal {
		return SeenRecord{}, ErrSeenRefused
	}
	cp := in.Checkpoint
	if cp.Head.Log == head.Log && cp.Head.Sequence > head.Sequence && vault.VerifyCheckpoint(in.Witness, cp, cp.Head, now) == nil {
		return SeenRecord{}, ErrSeenBehind
	}
	if vault.VerifyCheckpoint(in.Witness, cp, head, now) != nil {
		return SeenRecord{}, ErrSeenRefused
	}
	last := len(in.Logs) - 1
	return SeenRecord{Org: in.Org, User: in.User, Log: in.Logs[last].Index, Head: head, Entry: *prev, Key: keys[last].key,
		NoContinuity: prev.NoContinuity, WitnessRestoredMS: cp.RestoredMS}, nil
}

// seenKeys finds each log's signing key, last log first: the last log's must be one of the
// device's identities; an earlier log's is the same key, or, across a rotation, the old key
// the later log's first entry names (checked against the successor in checkSeenPosition).
func seenKeys(in SeenRead, ids []string) ([]seenKey, error) {
	keys := make([]seenKey, len(in.Logs))
	match := func(k MemberKey, i int) bool {
		return SeenLog(in.Org, in.User, k.Fingerprint(), in.Logs[i].Index) == ids[i]
	}
	last := len(in.Logs) - 1
	for _, id := range in.Identities {
		if k := id.PublicKey(); match(k, last) {
			keys[last], _ = newSeenKey(k)
		}
	}
	if keys[last].pub == nil {
		return nil, ErrSeenRefused
	}
	for i := last; i > 0; i-- {
		first, err := openSeen(in.Logs[i].Links[0], in.Identities, keys[i].pub)
		if err != nil {
			return nil, ErrSeenRefused
		}
		k, ok := keys[i], true
		if first.Key != nil {
			k, ok = newSeenKey(*first.Key)
		}
		if !ok || !match(k.key, i-1) {
			return nil, ErrSeenRefused
		}
		keys[i-1] = k
	}
	return keys, nil
}

// checkSeenPosition applies the kind, citation, rotation and floor rules to e, the entry after
// prev (nil for the first entry read), in log i.
func checkSeenPosition(e SeenEntry, prev *SeenEntry, prevLink vault.Link, keys []seenKey, i int) error {
	n := e.Sequence - 1 // the entry's number in its log
	switch e.Kind {
	case SeenNormal:
		if n > SeenLogEntries {
			return ErrSeenRefused
		}
	case SeenRollover:
		if n != SeenLogEntries+1 || e.Key != nil {
			return ErrSeenRefused
		}
	case SeenSuccessor:
		if n < 2 || n > SeenLogEntries+1 || e.Key == nil || e.Key.Fingerprint() == keys[i].key.Fingerprint() {
			return ErrSeenRefused
		}
	default:
		return ErrSeenRefused
	}
	if prev != nil && e.NoContinuity != prev.NoContinuity {
		return ErrSeenRefused // the chain flag never changes
	}
	if n > 1 {
		if e.Cites != "" || e.Kind != SeenSuccessor && e.Key != nil {
			return ErrSeenRefused
		}
		if prev != nil {
			return CheckSeenFloors(*prev, e)
		}
		return nil
	}
	// A log's first entry.
	if e.Kind != SeenNormal {
		return ErrSeenRefused
	}
	if prev == nil {
		// The first entry read, from the current log's start: an earlier log, if any, was
		// not read, so its citation cannot be checked; its chain flag is read as signed.
		return nil
	}
	if e.Cites != prevLink.Hash() || !slices.Equal(e.Slots, prev.Slots) {
		return ErrSeenRefused
	}
	switch prev.Kind {
	case SeenRollover:
		if e.Key != nil || keys[i].key.Fingerprint() != keys[i-1].key.Fingerprint() {
			return ErrSeenRefused
		}
	case SeenSuccessor:
		// Each names the other's key.
		if e.Key == nil || e.Key.Fingerprint() != keys[i-1].key.Fingerprint() || prev.Key.Fingerprint() != keys[i].key.Fingerprint() {
			return ErrSeenRefused
		}
	default:
		return ErrSeenRefused
	}
	return CheckSeenFloors(*prev, e)
}

// SeenWrite is one entry to PUT, in order, each with If-Match on the link before it.
type SeenWrite struct {
	Log  int64    `json:"log"`
	Link SeenLink `json:"link"`
}

func sortSlots(slots []SeenSlot) []SeenSlot {
	out := slices.Clone(slots)
	slices.SortFunc(out, func(a, b SeenSlot) int { return compareStrings(a.Vault, b.Vault) })
	return out
}

// StartSeen is the first entry of a new log 0: the account's first record, or, with
// noContinuity, a recovery that lost the old key.
func StartSeen(id *Identity, org, user, device string, slots []SeenSlot, restoredMS int64, noContinuity bool) (SeenWrite, error) {
	log := SeenLog(org, user, id.PublicKey().Fingerprint(), 0)
	e := SeenEntry{Org: org, User: user, Device: device, Kind: SeenNormal, NoContinuity: noContinuity, Log: 0, Sequence: 2,
		Previous: log, SeenRestoredMS: restoredMS, Slots: sortSlots(slots)}
	l, err := sealSeen(id, e)
	return SeenWrite{Log: 0, Link: l}, err
}

// Append returns the entries that move the record head to slots, written by device after it
// verified restoredMS from the seen-heads witness: one entry, or a rollover and the next log's
// first entry when the log is full. Slots must pass the floor rule against the head.
func (r SeenRecord) Append(id *Identity, device string, slots []SeenSlot, restoredMS int64) ([]SeenWrite, error) {
	if id.PublicKey().Fingerprint() != r.Key.Fingerprint() {
		return nil, errors.New("Append with the key the record is signed with")
	}
	next := SeenEntry{Org: r.Org, User: r.User, Device: device, Kind: SeenNormal, NoContinuity: r.Entry.NoContinuity, Log: r.Log, Sequence: r.Head.Sequence + 1,
		Previous: r.Head.Hash, SeenRestoredMS: max(restoredMS, r.Entry.SeenRestoredMS), Slots: sortSlots(slots)}
	if CheckSeenFloors(r.Entry, next) != nil {
		return nil, errors.New("These heads are older than the record's")
	}
	if next.Sequence-1 <= SeenLogEntries {
		l, err := sealSeen(id, next)
		return []SeenWrite{{r.Log, l}}, err
	}
	next.Kind = SeenRollover
	rollover, err := sealSeen(id, next)
	if err != nil {
		return nil, err
	}
	first := SeenEntry{Org: r.Org, User: r.User, Device: device, Kind: SeenNormal, NoContinuity: next.NoContinuity, Log: r.Log + 1, Sequence: 2,
		Previous: SeenLog(r.Org, r.User, r.Key.Fingerprint(), r.Log+1), SeenRestoredMS: next.SeenRestoredMS,
		Cites: rollover.Link.Hash(), Slots: next.Slots}
	l, err := sealSeen(id, first)
	return []SeenWrite{{r.Log, rollover}, {r.Log + 1, l}}, err
}

// Rotate moves the record to a new account key: a successor entry signed with the old key,
// naming the new one and sealed to both, then the new key's first log entry naming the old key.
func (r SeenRecord) Rotate(old, replacement *Identity, device string) ([]SeenWrite, error) {
	oldKey, newKey := old.PublicKey(), replacement.PublicKey()
	if oldKey.Fingerprint() != r.Key.Fingerprint() || newKey.Fingerprint() == oldKey.Fingerprint() {
		return nil, errors.New("Rotate from the key the record is signed with")
	}
	successor := SeenEntry{Org: r.Org, User: r.User, Device: device, Kind: SeenSuccessor, NoContinuity: r.Entry.NoContinuity, Log: r.Log, Sequence: r.Head.Sequence + 1,
		Previous: r.Head.Hash, SeenRestoredMS: r.Entry.SeenRestoredMS, Key: &newKey, Slots: r.Entry.Slots}
	if successor.Sequence-1 > SeenLogEntries+1 {
		return nil, errors.New("Append to the record before rotating its key")
	}
	s, err := sealSeen(old, successor, newKey)
	if err != nil {
		return nil, err
	}
	first := SeenEntry{Org: r.Org, User: r.User, Device: device, Kind: SeenNormal, NoContinuity: r.Entry.NoContinuity, Log: r.Log + 1, Sequence: 2,
		Previous: SeenLog(r.Org, r.User, newKey.Fingerprint(), r.Log+1), SeenRestoredMS: r.Entry.SeenRestoredMS,
		Cites: s.Link.Hash(), Key: &oldKey, Slots: r.Entry.Slots}
	l, err := sealSeen(replacement, first)
	return []SeenWrite{{r.Log, s}, {r.Log + 1, l}}, err
}
