package vaulttest

import (
	"encoding/base64"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Answers to a seen-heads PUT.
const (
	PutAccepted = "ok"
	// PutPreconditionFailed is 412: If-Match was not the log's head.
	PutPreconditionFailed = "precondition_failed"
	// PutNoAnswer: no response came; the entry may or may not have been appended.
	PutNoAnswer = ""
	// PutFull is 409 seen_heads_full: KyIdentity's retained bytes, and with a reserve claim its
	// tier too, are used up (its live-pin and device-row limits never refuse an append). Nothing
	// was appended; retrying will not help until space is freed.
	PutFull = "full"
	// PutRefused is 403 record_key_refused: the record key's signature did not verify, here
	// because it named another generation than KyIdentity serves. Nothing was appended.
	PutRefused = "refused"
)

// SeenHead is the account's newest entry as KyIdentity serves it.
type SeenHead struct {
	LogIndex int64  `json:"log_index"`
	Log      string `json:"log"`
	Sequence int64  `json:"sequence"`
	Hash     string `json:"hash"`
}

// SeenKey is KyIdentity's record_key: the pinned key's fingerprint ("" with none), the generation
// every signed write names, and whether the next append must start a new log (after a reset or
// a discard).
type SeenKey struct {
	Fingerprint    string `json:"fingerprint"`
	Generation     int64  `json:"generation"`
	NewLogRequired bool   `json:"new_log_required"`
}

// SeenAnswer is KyIdentity's answer to one read (Transport.SeenHeads).
type SeenAnswer struct {
	// Available is false when KyIdentity did not answer.
	Available bool                       `json:"available"`
	Logs      []vaultclient.SeenLogLinks `json:"logs"`
	// Gone: the log the read starts at, the pin's or the head's, answered 410 seen_heads_gap or
	// 404 log_not_found. KyIdentity's S1 body still carries Head and Key.
	Gone bool `json:"gone,omitempty"`
	// Head is the account's head (nil for an empty record) and Key its record key.
	Head *SeenHead `json:"head,omitempty"`
	Key  SeenKey   `json:"record_key"`
	// Reserve: every page read named both cancellation reserve tiers (KyIdentity's "reserve").
	Reserve bool `json:"reserve,omitempty"`
}

// Reserve tiers a seen-heads PUT may claim (KyIdentity's cancellation reserve, SeenQuota). A
// device claims one only after a 409 seen_heads_full to an append that records a cancellation,
// and the record key signs the claim with the append.
const (
	// ReserveNone is an ordinary append.
	ReserveNone = ""
	// ReserveEvidence is an append that adds cancellation evidence, every slot unchanged, or
	// holds the cancelling vault when the evidence passes a cap.
	ReserveEvidence = "evidence"
	// ReserveHold is an append that holds every vault of the account. A hold moves no head but
	// the cancelling vault's, to the head the device verified in the same open.
	ReserveHold = "hold"
)

// Transport is the client's request layer.
type Transport interface {
	// Membership is the vault's membership log and the witness's checkpoint of its head.
	Membership() ([]vault.Record, vault.Checkpoint, error)
	// Feed is the vault's feed.
	Feed() ([]vault.FeedEntry, error)
	// Checkpoint is the feed witness's checkpoint of a log; ok is false when it has none.
	Checkpoint(log string) (cp vault.Checkpoint, ok bool, err error)
	// Cancel asks KyDrive to cancel an intent; ok is false when no answer came.
	Cancel(intentID string) (answer string, ok bool, err error)
	// SeenHeads is KyIdentity's GET, all pages: from the pin's entry in the pin's log, or from
	// the start of the newest log (after its anchor, sequence 1), through the head. Every read
	// sends floor, the device's generation floor, as KyDrive-Seen-Generation-Floor (detection
	// only). An available answer with no logs and no head is an account without a record.
	// Reserve is whether the pages read name both cancellation reserve tiers (KyIdentity's
	// "reserve" field).
	SeenHeads(pin *vaultclient.SeenPin, floor int64) (SeenAnswer, error)
	// SeenCheckpoint is the seen-heads witness's fresh checkpoint of a log: known is false when
	// it has no such log, available false when it does not answer.
	SeenCheckpoint(log string) (cp vault.Checkpoint, known, available bool, err error)
	// PutSeen appends one entry with If-Match on the link before it (w.Link.Previous), its
	// anchor first when it starts a log, signed by the record key at generation, claiming
	// reserve (ReserveNone, ReserveEvidence or ReserveHold): PutAccepted, PutPreconditionFailed,
	// PutFull, PutRefused or PutNoAnswer. A KyIdentity without the reserve refuses a claim (400),
	// which is PutNoAnswer; a device never opens against one (ReserveMissing). KyIdentity
	// forwards the receipt.
	PutSeen(w vaultclient.SeenWrite, generation int64, reserve string) (answer string, err error)
	// Notice is the restore notice KyDrive serves, or nil.
	Notice() (*vault.RestoreNotice, error)
}

// FeedContinuer is a Transport that can also read the part of the feed after a position
// (Reference.Kept). lengths are the feed logs' lengths so far (Tree.Lengths), so it can tell
// which receipts a witness may lack. whole says it read the feed from its start instead, as it
// must after a restore.
type FeedContinuer interface {
	FeedAfter(after int64, lengths []int64) (entries []vault.FeedEntry, whole bool, err error)
}

// FeedParts is a Transport that gives a feed read from its start in parts, so the device verifies
// one while the next is on its way. Feed, or a FeedAfter that answers whole, gives the first part
// and MoreFeed each part after it; an empty one is the end.
type FeedParts interface {
	MoreFeed() ([]vault.FeedEntry, error)
}

// ServedTransport plays the servers of one step: KyDrive and the feed witness answer from the
// fixture; KyIdentity and the seen-heads witness start from it and take the device's appends.
type ServedTransport struct {
	Served Served
	// Cancels lists the intent IDs a device asked to cancel.
	Cancels []string
	// Appended counts the device's entries KyIdentity appended (anchors are not entries), and
	// Reserved the reserve tier each of them claimed, in order (ReserveNone for an ordinary append).
	Appended int
	Reserved []string
	// Floors are the generation floors the device's reads sent, in order.
	Floors []int64
	// WholeFeeds counts the device's reads of the whole feed, FeedsAfter those that continue one.
	WholeFeeds, FeedsAfter int

	logs       []vaultclient.SeenLogLinks
	compacted  []vaultclient.SeenPin
	newLog     bool
	ids        []string
	witness    map[string]vault.Head
	key        *hybridsig.PrivateKey
	put, extra int
}

// NewServedTransport starts the servers of one step.
func NewServedTransport(s Served) (*ServedTransport, error) {
	t := &ServedTransport{Served: s}
	if seen := s.Seen; seen != nil {
		if len(seen.Logs) != len(seen.LogIDs) {
			return nil, errors.New("vaulttest: every served log needs its ID")
		}
		for _, l := range seen.Logs {
			t.logs = append(t.logs, vaultclient.SeenLogLinks{Index: l.Index, Links: slices.Clone(l.Links)})
		}
		t.ids = slices.Clone(seen.LogIDs)
		t.compacted, t.newLog = slices.Clone(seen.Compacted), seen.NewLogRequired
		for i, c := range t.compacted {
			if i > 0 && c.Log != t.compacted[i-1].Log+1 || len(t.logs) > 0 && i == len(t.compacted)-1 && t.logs[0].Index <= c.Log {
				return nil, errors.New("vaulttest: compacted logs come in order, before the served ones")
			}
		}
		t.witness = map[string]vault.Head{}
		for _, h := range seen.Witness {
			t.witness[h.Log] = h
		}
		var err error
		if t.key, err = hybridsig.FromSeeds(seen.WitnessML, seen.WitnessEd); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// continueFrom starts KyIdentity and the witness where prev left them (SeenServed.FromPrevious).
func (s *ServedTransport) continueFrom(prev *ServedTransport) error {
	seen := s.Served.Seen
	if prev == nil || len(seen.Logs) != 0 || len(seen.LogIDs) != 0 || len(seen.Witness) != 0 {
		return errors.New("vaulttest: a record from the previous step needs one and serves no logs of its own")
	}
	for _, l := range prev.logs {
		s.logs = append(s.logs, vaultclient.SeenLogLinks{Index: l.Index, Links: slices.Clone(l.Links)})
	}
	s.ids = slices.Clone(prev.ids)
	s.compacted, s.newLog = slices.Clone(prev.compacted), prev.newLog
	maps.Copy(s.witness, prev.witness)
	return nil
}

func (s *ServedTransport) Membership() ([]vault.Record, vault.Checkpoint, error) {
	return s.Served.Membership, s.Served.MembershipCheckpoint, nil
}

func (s *ServedTransport) Feed() ([]vault.FeedEntry, error) {
	s.WholeFeeds++
	return s.Served.Feed, nil
}

// FeedAfter serves the entries after a position, as KyDrive does whether or not it still holds
// the ones before.
func (s *ServedTransport) FeedAfter(after int64, _ []int64) ([]vault.FeedEntry, bool, error) {
	s.FeedsAfter++
	i := slices.IndexFunc(s.Served.Feed, func(e vault.FeedEntry) bool { return e.Seq > after })
	if i < 0 {
		return nil, false, nil
	}
	return s.Served.Feed[i:], false, nil
}

func (s *ServedTransport) Checkpoint(log string) (vault.Checkpoint, bool, error) {
	cp, ok := s.Served.Checkpoints[log]
	return cp, ok, nil
}

func (s *ServedTransport) Cancel(id string) (string, bool, error) {
	s.Cancels = append(s.Cancels, id)
	answer, ok := s.Served.Cancel[id]
	return answer, ok, nil
}

func (s *ServedTransport) Notice() (*vault.RestoreNotice, error) { return s.Served.Notice, nil }

// head is the account's head: the newest served log's last entry (its anchor when it holds no
// entry yet), or the newest compacted log's.
func (s *ServedTransport) head() *SeenHead {
	if n := len(s.logs); n > 0 {
		if len(s.logs[n-1].Links) == 0 {
			return &SeenHead{LogIndex: s.logs[n-1].Index, Log: s.ids[n-1], Sequence: 1, Hash: s.ids[n-1]}
		}
		h := s.logs[n-1].Links[len(s.logs[n-1].Links)-1].Link
		return &SeenHead{LogIndex: s.logs[n-1].Index, Log: s.ids[n-1], Sequence: h.Sequence, Hash: h.Hash()}
	}
	if n := len(s.compacted); n > 0 {
		c := s.compacted[n-1]
		return &SeenHead{LogIndex: c.Log, Log: c.Head.Log, Sequence: c.Head.Sequence, Hash: c.Head.Hash}
	}
	return nil
}

func (s *ServedTransport) SeenHeads(pin *vaultclient.SeenPin, floor int64) (SeenAnswer, error) {
	if s.Served.Seen == nil {
		return SeenAnswer{}, nil
	}
	s.Floors = append(s.Floors, floor)
	out := SeenAnswer{Available: true, Head: s.head(), Reserve: !s.Served.Seen.NoReserve,
		Key: SeenKey{Fingerprint: s.Served.Seen.Fingerprint, Generation: s.Served.Seen.Generation, NewLogRequired: s.newLog}}
	if out.Head == nil {
		return out, nil
	}
	from, after := out.Head.LogIndex, int64(1)
	if pin != nil {
		from, after = pin.Log, pin.Head.Sequence-1
	}
	// S1: a compacted or missing log answers 410 or 404 with the head and the key, and no page,
	// so it names no reserve.
	if !slices.ContainsFunc(s.logs, func(l vaultclient.SeenLogLinks) bool { return l.Index == from }) {
		out.Gone, out.Reserve = true, false
		return out, nil
	}
	for _, l := range s.logs {
		if l.Index < from {
			continue
		}
		var links []vaultclient.SeenLink
		for _, link := range l.Links {
			if l.Index != from || link.Link.Sequence > after {
				links = append(links, link)
			}
		}
		out.Logs = append(out.Logs, vaultclient.SeenLogLinks{Index: l.Index, Links: links})
	}
	return out, nil
}

func (s *ServedTransport) SeenCheckpoint(log string) (vault.Checkpoint, bool, bool, error) {
	if s.Served.Seen == nil {
		return vault.Checkpoint{}, false, false, nil
	}
	h, ok := s.witness[log]
	if !ok {
		return vault.Checkpoint{}, false, true, nil
	}
	cp, err := vault.SignCheckpoint(s.key, h, time.Now(), s.Served.Seen.RestoredMS)
	return cp, true, true, err
}

// apply appends w at its log's exact head, or starts the next log after the head (log 0 on an
// empty record) with its anchor as sequence 1, as KyIdentity does, the entry chaining to the
// anchor's hash (the log ID); false is a 412. The witness takes the anchor. With anchorOnly the
// anchor alone is appended.
func (s *ServedTransport) apply(w vaultclient.SeenWrite, anchorOnly bool) bool {
	l := w.Link.Link
	n := len(s.logs)
	head := s.head()
	switch {
	case head == nil && w.Log == 0 || head != nil && w.Log == head.LogIndex+1:
		a := w.Anchor
		if l.Sequence != 2 || a == nil || a.Link.Sequence != 1 || a.Link.Previous != "" || a.Link.Record != vault.Digest(a.Sealed) || l.Previous != a.Link.Hash() {
			return false
		}
		s.logs = append(s.logs, vaultclient.SeenLogLinks{Index: w.Log})
		s.ids = append(s.ids, l.Previous)
		s.newLog = false
		if !s.Served.Seen.Stalled {
			s.witness[l.Previous] = vault.Head{Log: l.Previous, Sequence: 1, Hash: l.Previous}
		}
		if anchorOnly {
			return true
		}
	case n > 0 && w.Log == s.logs[n-1].Index && len(s.logs[n-1].Links) == 0:
		// The log holds its anchor alone: the first entry follows it.
		if l.Sequence != 2 || l.Previous != s.ids[n-1] {
			return false
		}
	case n > 0 && w.Log == s.logs[n-1].Index && !s.newLog:
		last := s.logs[n-1].Links[len(s.logs[n-1].Links)-1].Link
		if l.Previous != last.Hash() || l.Sequence != last.Sequence+1 {
			return false
		}
	default:
		return false
	}
	i := len(s.logs) - 1
	s.logs[i].Links = append(s.logs[i].Links, w.Link)
	if !s.Served.Seen.Stalled {
		id := s.ids[i]
		s.witness[id] = vault.Head{Log: id, Sequence: l.Sequence, Hash: l.Hash()}
	}
	return true
}

func (s *ServedTransport) PutSeen(w vaultclient.SeenWrite, generation int64, reserve string) (string, error) {
	seen := s.Served.Seen
	if seen == nil {
		return PutNoAnswer, nil
	}
	if generation != seen.Generation {
		return PutRefused, nil
	}
	switch reserve {
	case ReserveNone, ReserveEvidence, ReserveHold:
	default:
		return "", errors.New("vaulttest: unknown reserve tier " + reserve)
	}
	if reserve != ReserveNone && seen.NoReserve {
		return PutNoAnswer, nil // KyIdentity without the reserve: 400 invalid_request, nothing appended
	}
	outcome := PutOK
	if s.put < len(seen.Put) {
		outcome = seen.Put[s.put]
	}
	s.put++
	switch outcome {
	case PutDown:
		return PutNoAnswer, nil
	case PutQuotaFull:
		return PutFull, nil
	case PutConflict:
		if s.extra >= len(seen.Concurrent) || !s.apply(seen.Concurrent[s.extra], false) {
			return "", errors.New("vaulttest: the scenario's concurrent entry does not chain")
		}
		s.extra++
	}
	if s.overQuota(w, reserve) {
		return PutFull, nil
	}
	if !s.apply(w, outcome == PutAnchorOnly) {
		return PutPreconditionFailed, nil
	}
	if outcome == PutAnchorOnly && len(s.logs[len(s.logs)-1].Links) == 0 {
		return PutNoAnswer, nil
	}
	s.Appended++
	s.Reserved = append(s.Reserved, reserve)
	if outcome == PutLost {
		return PutNoAnswer, nil
	}
	return PutAccepted, nil
}

// stored is an entry as KyIdentity counts it: its sealed base64 text and its receipt's.
func stored(l vaultclient.SeenLink) int64 {
	return int64(base64.StdEncoding.EncodedLen(len(l.Sealed)) + base64.StdEncoding.EncodedLen(hybridsig.SignatureBytes))
}

// Retained is the bytes KyIdentity keeps for the account: the logs it serves and the earlier logs
// a live pin keeps (SeenQuota.Pinned).
func (s *ServedTransport) Retained() int64 {
	var n int64
	if q := s.Served.Seen.Quota; q != nil {
		n = q.Pinned
	}
	for _, l := range s.logs {
		for _, link := range l.Links {
			n += stored(link)
		}
	}
	return n
}

// overQuota reports whether appending w, claiming reserve, would take the retained bytes past
// the quota and the reserve the claim may use. The served logs are what compaction leaves (the
// device under test pins the newest), so an append releases nothing but what Pinned already
// excludes.
func (s *ServedTransport) overQuota(w vaultclient.SeenWrite, reserve string) bool {
	q := s.Served.Seen.Quota
	if q == nil {
		return false
	}
	limit := q.Bytes
	switch reserve {
	case ReserveEvidence:
		limit += q.Reserve
	case ReserveHold:
		limit += q.Reserve + q.HoldReserve
	}
	return s.Retained()+stored(w.Link) > limit
}

// Recorded is the feed head the record's head entry holds for the vault, or nil, read as
// KyIdentity holds it, with the account's keys.
func (s *ServedTransport) Recorded(cfg Config) (*vault.Head, error) {
	rec, err := s.HeadEntry(cfg)
	if rec == nil || err != nil {
		return nil, err
	}
	slot, ok := rec.Slot(cfg.Invite.Vault)
	if !ok {
		return nil, nil
	}
	return &slot.Feed, nil
}

// HeadEntry is KyIdentity's head entry, verified alone with the account's keys, or nil when
// there is none or the keys do not verify it.
func (s *ServedTransport) HeadEntry(cfg Config) (*vaultclient.SeenRecord, error) {
	if len(s.logs) == 0 {
		return nil, nil
	}
	id, err := cfg.Identity.Identity()
	if err != nil {
		return nil, err
	}
	last := s.logs[len(s.logs)-1]
	logID := s.ids[len(s.ids)-1]
	if len(last.Links) == 0 {
		return nil, nil // the anchor alone holds nothing
	}
	head := last.Links[len(last.Links)-1]
	headAt := vault.Head{Log: logID, Sequence: head.Link.Sequence, Hash: head.Link.Hash()}
	cp, err := vault.SignCheckpoint(s.key, headAt, time.Now(), 0)
	if err != nil {
		return nil, err
	}
	// Only the head entry: what it holds, whatever came before it.
	rec, err := vaultclient.VerifySeen(vaultclient.SeenRead{Org: cfg.Org, User: cfg.User, Identities: []*vaultclient.Identity{id},
		Pin: &vaultclient.SeenPin{Log: last.Index, Head: headAt}, Logs: []vaultclient.SeenLogLinks{{Index: last.Index, Links: []vaultclient.SeenLink{head}}},
		Witness: s.key.Public(), Checkpoint: cp}, time.Now())
	if err != nil {
		return nil, nil // a head the account's keys do not verify holds nothing for it
	}
	return &rec, nil
}
