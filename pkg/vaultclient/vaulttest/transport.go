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
)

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
	// the start of the newest log, through the head. available is false when KyIdentity does
	// not answer; an answer with no logs is an account without a record. reserve is whether the
	// pages read name both cancellation reserve tiers (KyIdentity's "reserve" field).
	SeenHeads(pin *vaultclient.SeenPin) (logs []vaultclient.SeenLogLinks, available, reserve bool, err error)
	// SeenCheckpoint is the seen-heads witness's fresh checkpoint of a log: known is false when
	// it has no such log, available false when it does not answer.
	SeenCheckpoint(log string) (cp vault.Checkpoint, known, available bool, err error)
	// PutSeen appends one entry with If-Match on the link before it (w.Link.Previous), claiming
	// reserve (ReserveNone, ReserveEvidence or ReserveHold): PutAccepted, PutPreconditionFailed,
	// PutFull or PutNoAnswer. A KyIdentity without the reserve refuses a claim (400), which is
	// PutNoAnswer; a device never opens against one (ReserveMissing). KyIdentity forwards the
	// receipt.
	PutSeen(w vaultclient.SeenWrite, reserve string) (answer string, err error)
	// Notice is the restore notice KyDrive serves, or nil.
	Notice() (*vault.RestoreNotice, error)
}

// ServedTransport plays the servers of one step: KyDrive and the feed witness answer from the
// fixture; KyIdentity and the seen-heads witness start from it and take the device's appends.
type ServedTransport struct {
	Served Served
	// Cancels lists the intent IDs a device asked to cancel.
	Cancels []string
	// Appended counts the device's entries KyIdentity appended, and Reserved the reserve tier
	// each of them claimed, in order (ReserveNone for an ordinary append).
	Appended int
	Reserved []string

	logs       []vaultclient.SeenLogLinks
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
	maps.Copy(s.witness, prev.witness)
	return nil
}

func (s *ServedTransport) Membership() ([]vault.Record, vault.Checkpoint, error) {
	return s.Served.Membership, s.Served.MembershipCheckpoint, nil
}

func (s *ServedTransport) Feed() ([]vault.FeedEntry, error) { return s.Served.Feed, nil }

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

func (s *ServedTransport) SeenHeads(pin *vaultclient.SeenPin) ([]vaultclient.SeenLogLinks, bool, bool, error) {
	if s.Served.Seen == nil {
		return nil, false, false, nil
	}
	reserve := !s.Served.Seen.NoReserve
	if len(s.logs) == 0 {
		return nil, true, reserve, nil
	}
	from, after := s.logs[len(s.logs)-1].Index, int64(1)
	if pin != nil {
		from, after = pin.Log, pin.Head.Sequence-1
	}
	var out []vaultclient.SeenLogLinks
	for _, l := range s.logs {
		if l.Index < from || len(l.Links) == 0 { // a log holding its anchor alone has no entries
			continue
		}
		var links []vaultclient.SeenLink
		for _, link := range l.Links {
			if l.Index != from || link.Link.Sequence > after {
				links = append(links, link)
			}
		}
		out = append(out, vaultclient.SeenLogLinks{Index: l.Index, Links: links})
	}
	return out, true, reserve, nil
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

// apply appends w at its log's exact head, or starts the next log; false is a 412. KyIdentity
// starts a log only at sequence 1, so a log's first entry needs its anchor, whose hash (the log ID)
// the entry chains to. With anchorOnly the anchor alone is appended.
func (s *ServedTransport) apply(w vaultclient.SeenWrite, anchorOnly bool) bool {
	l := w.Link.Link
	n := len(s.logs)
	switch {
	case (n == 0 && w.Log == 0 || n > 0 && w.Log == s.logs[n-1].Index+1) && l.Sequence == 2:
		if a := w.Anchor; a == nil || a.Link.Sequence != 1 || a.Link.Previous != "" || a.Link.Record != vault.Digest(a.Sealed) || a.Link.Hash() != l.Previous {
			return false
		}
		s.logs = append(s.logs, vaultclient.SeenLogLinks{Index: w.Log})
		s.ids = append(s.ids, l.Previous)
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
	case n > 0 && w.Log == s.logs[n-1].Index:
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

func (s *ServedTransport) PutSeen(w vaultclient.SeenWrite, reserve string) (string, error) {
	seen := s.Served.Seen
	if seen == nil {
		return PutNoAnswer, nil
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
