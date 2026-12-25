package vaulttest

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Result is what a device reports for one step. Refusals are Code; an error from a Device
// method is a failure of the device itself (its storage, say), never a refusal.
type Result struct {
	Code        string             `json:"code"`
	Shown       *vault.Head        `json:"shown,omitempty"`
	Reduced     bool               `json:"reduced,omitempty"`
	NotRecorded bool               `json:"not_recorded,omitempty"`
	Held        bool               `json:"held,omitempty"`
	Intents     map[string]string  `json:"intents,omitempty"`
	Late        string             `json:"late,omitempty"`
	LateIntent  string             `json:"late_intent,omitempty"` // which write it was
	Ack         string             `json:"ack,omitempty"`
	Restart     *vault.FeedRestart `json:"restart,omitempty"`
	IntentID    string             `json:"intent_id,omitempty"`
	// Session and Tree are what an open showed: the membership and the feed every floor
	// confirmed. A client lists and writes from exactly these.
	Session *vaultclient.Session `json:"-"`
	Tree    *vaultclient.Tree    `json:"-"`
}

// Device is the client under test. Each call is a new start of the app over the same storage.
type Device interface {
	// Seed replaces the vault's stored state with s, written through the client's real storage.
	Seed(s State) error
	// Snapshot reads the stored state back.
	Snapshot() (State, error)
	// Open opens the vault (ActionOpen). acknowledge is the user's choice to open a restored
	// copy if the device asks.
	Open(t Transport, acknowledge bool) (Result, error)
	// Restore signs a manager's restart for a restored copy (ActionRestore).
	Restore(t Transport) (Result, error)
	// NewIntentID makes an intent ID at now (ActionIntentID).
	NewIntentID(now time.Time) (string, error)
	// Recheck is the user's re-check after a refusal (ActionRecheck): it drops the record pin
	// only.
	Recheck() error
}

// Storage is a client's durable key-value store. Update applies its writes and deletions
// together or not at all: pins, the cancelled list and its count, acknowledgements and intent
// deletions that depend on them are one write.
type Storage interface {
	Get(key string) (value []byte, ok bool, err error)
	// Keys lists the stored keys with prefix.
	Keys(prefix string) ([]string, error)
	Update(set map[string][]byte, remove []string) error
}

// MemoryStorage is an in-memory Storage.
type MemoryStorage struct {
	mu     sync.Mutex
	values map[string][]byte
}

func NewMemoryStorage() *MemoryStorage { return &MemoryStorage{values: map[string][]byte{}} }

func (m *MemoryStorage) Get(key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.values[key]
	return slices.Clone(v), ok, nil
}

func (m *MemoryStorage) Keys(prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.values {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (m *MemoryStorage) Update(set map[string][]byte, remove []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range remove {
		delete(m.values, k)
	}
	for k, v := range set {
		m.values[k] = append([]byte{}, v...) // a zero-byte value stays present
	}
	return nil
}

// Reference is the pkg/vaultclient client over a Storage, with the browser's key names:
// kydrive-vault-head, -feed, -cancelled, -intent (spec §4.4) and -refused (State.Refused); the cancelled count, the
// record pin, the generation floor and acknowledgements under kydrive-vault-cancelled-recorded,
// kydrive-vault-seen, kydrive-vault-seen-generation and kydrive-vault-ack.
type Reference struct {
	cfg     Config
	storage Storage
	// Kept is the feed the last open verified, nil in a new Reference. A caller that holds it for
	// the next open of the same account, in memory or sealed (vaultclient.SealFeed), saves reading it again: over a
	// FeedContinuer that open reads only what came after it, and a refusal counts only from the whole
	// feed. It is nil after a refusal, so the next open reads the whole feed, except Behind (another
	// device just wrote): a caller asks again, and believes that only without Kept.
	// What a continued open shows is what this device verified. A server that changed an entry
	// before the last one kept is refused by the next open that reads the whole feed.
	Kept *vaultclient.Tree
	// Store: Kept can be sealed (vaultclient.Tree.Storable).
	Store     bool
	continued bool // the last open continued Kept
	// Witnessed is the newest checkpoint date the caller accepted since it started
	// (vaultclient.Session.Witnessed): an older one is refused as an old answer, not told as a
	// wrong clock. An open or restore raises it, from every witness, also when it is refused.
	Witnessed int64
	// Mutations for the suite's own sensitivity test: each drops one check.
	skipCancelled, skipRecord, skipPin, skipPublish, skipAck, skipCancelRecheck bool
	skipEvidence, skipEvidencePublish, openOnEqualPin, skipCapFallback          bool
	skipFullHold, skipHold, skipReserve, skipReserveHold, skipReserveGate       bool
	skipPendingHold                                                             bool
	// KyIdentity #473 §7.5 (K2 to K4).
	skipGenerationFloor, signWithFloor, skipFloorHeader, startOnAnyGap, startForAnyKey, recheckDropsFloors bool
	skipAnchorOnly, anchorAfterLiveLog, skipRestoreEvidence, startEvidenceOnce, floorAtEndOnly             bool
	skipAnchorReduced, anyAnchor, floorFromRecordOnly                                                      bool
}

// NewReference is the reference device for cfg over storage.
func NewReference(cfg Config, storage Storage) *Reference {
	return &Reference{cfg: cfg, storage: storage}
}

func (r *Reference) vault() string { return r.cfg.Invite.Vault }

// launch is the launch configuration: no seen-heads witness key, so the record is read live
// under §4.2's launch read rule.
func (r *Reference) launch() bool { return r.cfg.SeenWitnessKey == "" }

func (r *Reference) key(kind string) string {
	return "kydrive-vault-" + kind + ":" + r.cfg.User + ":" + r.vault()
}

func (r *Reference) seenKey() string { return "kydrive-vault-seen:" + r.cfg.User }

func (r *Reference) generationKey() string { return "kydrive-vault-seen-generation:" + r.cfg.User }

func (r *Reference) intentPrefix() string { return r.key("intent") + ":" }

func (r *Reference) ackPrefix() string { return r.key("ack") + ":" }

func (r *Reference) Seed(s State) error {
	var remove []string
	for _, prefix := range []string{r.intentPrefix(), r.ackPrefix()} {
		old, err := r.storage.Keys(prefix)
		if err != nil {
			return err
		}
		remove = append(remove, old...)
	}
	remove = append(remove, r.key("head"), r.key("feed"), r.key("refused"), r.key("cancelled"), r.key("cancelled-recorded"), r.seenKey(), r.generationKey())
	set := map[string][]byte{r.key("cancelled-recorded"): []byte(strconv.Itoa(s.CancelledRecorded))}
	put := func(k string, v any) {
		data, _ := json.Marshal(v)
		set[k] = data
	}
	if s.MembershipPin != nil {
		put(r.key("head"), s.MembershipPin)
	}
	if s.FeedPin != nil {
		put(r.key("feed"), s.FeedPin)
	}
	if s.SeenPin != nil {
		put(r.seenKey(), s.SeenPin)
	}
	if s.SeenGeneration != 0 {
		put(r.generationKey(), s.SeenGeneration)
	}
	if s.Cancelled != nil {
		set[r.key("cancelled")] = []byte(*s.Cancelled)
	}
	for id, text := range s.Intents {
		set[r.intentPrefix()+id] = []byte(text)
	}
	if len(s.Refused) > 0 {
		put(r.key("refused"), s.Refused)
	}
	for _, a := range s.Acks {
		set[r.ackPrefix()+a] = []byte("1")
	}
	return r.storage.Update(set, remove)
}

func getJSON[T any](s Storage, key string) (*T, error) {
	data, ok, err := s.Get(key)
	if err != nil || !ok {
		return nil, err
	}
	v := new(T)
	if err := json.Unmarshal(data, v); err != nil {
		return nil, errors.New("a stored pin is damaged")
	}
	return v, nil
}

func (r *Reference) Snapshot() (State, error) {
	var s State
	var err error
	if s.MembershipPin, err = getJSON[vault.Head](r.storage, r.key("head")); err != nil {
		return State{}, err
	}
	if s.FeedPin, err = getJSON[vault.Head](r.storage, r.key("feed")); err != nil {
		return State{}, err
	}
	if s.SeenPin, err = getJSON[vaultclient.SeenPin](r.storage, r.seenKey()); err != nil {
		return State{}, err
	}
	if g, err := getJSON[int64](r.storage, r.generationKey()); err != nil || g != nil && *g < 0 {
		return State{}, errors.Join(err, errors.New("the stored generation floor is damaged"))
	} else if g != nil {
		s.SeenGeneration = *g
	}
	if data, ok, err := r.storage.Get(r.key("cancelled")); err != nil {
		return State{}, err
	} else if ok {
		s.Cancelled = text(data)
	}
	if data, ok, err := r.storage.Get(r.key("cancelled-recorded")); err != nil {
		return State{}, err
	} else if ok {
		if s.CancelledRecorded, err = strconv.Atoi(string(data)); err != nil {
			return State{}, errors.New("the stored cancelled count is damaged")
		}
	}
	keys, err := r.storage.Keys(r.intentPrefix())
	if err != nil {
		return State{}, err
	}
	for _, k := range keys {
		data, _, err := r.storage.Get(k)
		if err != nil {
			return State{}, err
		}
		if s.Intents == nil {
			s.Intents = map[string]string{}
		}
		s.Intents[strings.TrimPrefix(k, r.intentPrefix())] = string(data)
	}
	if data, ok, err := r.storage.Get(r.key("refused")); err != nil {
		return State{}, err
	} else if ok && json.Unmarshal(data, &s.Refused) != nil {
		s.Refused = nil // they protect nothing, so a damaged list closes nothing
	}
	acks, err := r.storage.Keys(r.ackPrefix())
	if err != nil {
		return State{}, err
	}
	for _, k := range acks {
		s.Acks = append(s.Acks, strings.TrimPrefix(k, r.ackPrefix()))
	}
	return s, nil
}

var codes = []struct {
	err  error
	code string
}{
	{vaultclient.ErrFeedForked, Forked},
	{vaultclient.ErrFeedRolledBack, RolledBack},
	{vaultclient.ErrFeedBehind, Behind},
	{vaultclient.ErrFeedCancelledSaved, CancelledSaved},
	{vaultclient.ErrFeedPastHold, PastHold},
	{vaultclient.ErrCancelledDamaged, CancelledDamaged},
	{vaultclient.ErrAccountTooManyCancelled, AccountTooManyCancelled},
	{vaultclient.ErrTooManyCancelled, TooManyCancelled},
	{vaultclient.ErrTooManyVaults, TooManyVaults},
	{vaultclient.ErrIntentDamaged, IntentDamaged},
	{vaultclient.ErrSeenRefused, SeenRefused},
	{vaultclient.ErrSeenBehind, SeenBehind},
	{vaultclient.ErrClock, Clock},
	{errRecordFull, RecordFull},
	{errReserveMissing, ReserveMissing},
	{errUnrecorded, Unrecorded},
	{vaultclient.ErrRestoreNotCovered, RestoreNotCovered},
	{vaultclient.ErrRestoreNotice, RestoreNotice},
	{vaultclient.ErrRestoreEpochCap, RestoreEpochCap},
}

// errUnrecorded: §4.4's "Can't record this workspace for your other devices right now".
var errUnrecorded = errors.New("Can't record this workspace for your other devices right now. Try again shortly.")

// errReserveMissing: KyIdentity's reads name no cancellation reserve (ReserveMissing). Such a
// KyIdentity would refuse the claim that records a cancellation in a full record, so the
// cancellation would stay on the cancelling device alone and another device could accept the
// cancelled write once space is freed. No vault opens; it is a configuration the administrator
// fixes, not a state a device works around.
var errReserveMissing = errors.New("Encrypted workspaces can't open on this server: its sign-on server is too old to record cancelled changes in a full device record. Tell your administrator to update it.")

// errRecordFull: KyIdentity answered 409 seen_heads_full. It is an errUnrecorded: nothing new is
// recorded, the intents stay and writes are held. Retrying does not help until space is freed:
// another device moves its pin forward, a device is unlinked (90 days idle at the latest), or the
// quota is raised.
var errRecordFull error = recordFull{}

type recordFull struct{}

func (recordFull) Error() string {
	return "This account's device record is full, so changes can't be recorded for your other devices."
}

func (recordFull) Is(target error) bool { return target == errUnrecorded }

// Code is the outcome code of a vaultclient error.
func Code(err error) string {
	if err == nil {
		return OK
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return Refused
}

func refused(err error) (Result, error) { return Result{Code: Code(err)}, nil }

// opened is the verified state an open or restore works from.
type opened struct {
	state     State
	identity  *vaultclient.Identity
	session   *vaultclient.Session
	tree      *vaultclient.Tree
	record    *vaultclient.SeenRecord // nil: no record yet, or none available
	available bool                    // KyIdentity (and the seen-heads witness, if any) answered
	// generation is the record-key generation the latest read served: this open signs with it.
	generation int64
	// floorAtOpen is G as stored when the open began (state.SeenGeneration rises as reads verify).
	floorAtOpen int64
	// start is set when KyIdentity reset or discarded the record: the log this device starts,
	// without continuity, to publish (KyIdentity #473 §7.5 step 6).
	start *int64
	// anchorOnly: no record, and the witness holds exactly this account key's log 0 anchor (a
	// start that stopped there). The open is then in reduced assurance (§4.5) whatever floors it
	// has.
	anchorOnly bool
	// feedRefused: the feed holds a cancelled write, so publish records evidence or a hold
	// for it without checking it again.
	feedRefused bool
	cancelled   vaultclient.Cancelled
	intents     []vaultclient.WriteIntent
	// acknowledge says whether the user chose to open past a covering restart (§5.2); acks are
	// the ones this open accepted, saved with its pins.
	acknowledge func(hash string) bool
	acks        []string
}

func (o *opened) slot(vaultID string) *vaultclient.SeenSlot {
	if o.record == nil {
		return nil
	}
	if s, ok := o.record.Slot(vaultID); ok {
		return &s
	}
	return nil
}

// open checks the stored state, reads the seen-heads record and the membership history, and
// verifies the feed. A refusal is the second result.
func (r *Reference) open(t Transport) (*opened, error, error) {
	st, err := r.Snapshot()
	if err != nil {
		return nil, nil, err
	}
	o := &opened{state: st, floorAtOpen: st.SeenGeneration}
	defer r.keepDates(o)
	var data []byte
	if st.Cancelled != nil {
		data = []byte(*st.Cancelled)
	}
	if o.cancelled, err = vaultclient.DecodeCancelled(r.vault(), data, st.CancelledRecorded); err != nil {
		return nil, err, nil
	}
	ids := make([]string, 0, len(st.Intents))
	for id := range st.Intents {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		in, err := vaultclient.DecodeIntent(r.vault(), id, []byte(st.Intents[id]))
		if err != nil {
			return nil, err, nil
		}
		o.intents = append(o.intents, in)
	}
	if o.identity, err = r.cfg.Identity.Identity(); err != nil {
		return nil, nil, err
	}
	if err = r.readInto(o, t, st.SeenPin); err != nil {
		if Code(err) == Refused {
			return nil, nil, err
		}
		return nil, err, nil
	}
	if o.session, err = vaultclient.NewSession(r.cfg.User, r.cfg.Org, o.identity); err != nil {
		return nil, nil, err
	}
	o.session.RaiseWitnessed(r.Witnessed)
	records, cp, err := t.Membership()
	if err != nil {
		return nil, nil, err
	}
	in := vaultclient.HistoryInput{Kind: r.cfg.Kind, Invite: r.cfg.Invite, Records: records, Keys: r.cfg.Keys, Recovery: r.cfg.Recovery, Checkpoint: cp,
		WitnessKey: r.cfg.WitnessKey, Pin: st.MembershipPin, FirstOpen: st.MembershipPin == nil}
	if slot := o.slot(r.vault()); slot != nil {
		in.Pins = []vault.Head{slot.Membership}
	}
	if _, err := o.session.OpenHistory(in); err != nil {
		return nil, err, nil
	}
	tree, refusal, err := r.readFeed(o.session, t)
	if refusal != nil || err != nil {
		return nil, refusal, err
	}
	o.tree = tree
	return o, nil, nil
}

// readFeed verifies the feed: after Kept when that is possible, else, and once when the answer
// does not continue Kept, from the first entry.
func (r *Reference) readFeed(s *vaultclient.Session, t Transport) (tree *vaultclient.Tree, refusal, err error) {
	var entries []vault.FeedEntry
	whole := false
	if c, ok := t.(FeedContinuer); ok && s.Continues(r.Kept) {
		if entries, whole, err = c.FeedAfter(r.Kept.Resume(), r.Kept.Lengths()); err != nil {
			return nil, nil, err
		}
		// A whole answer is only the first part: that it also continues Kept says nothing of the rest.
		if !whole && s.ContinueFeed(r.Kept, entries) == nil {
			r.continued = true
			return r.Kept, nil, nil
		}
	}
	r.Kept = nil
	if !whole {
		if entries, err = t.Feed(); err != nil {
			return nil, nil, err
		}
	}
	if tree = vaultclient.NewTree(r.vault()); r.Store {
		tree.Storable()
	}
	parts, more := t.(FeedParts)
	for {
		// A part that fails takes the ones before it along: nothing of this tree is kept or shown.
		if err := s.VerifyFeed(tree, entries); err != nil {
			return nil, err, nil
		}
		if !more || len(entries) == 0 {
			break
		}
		if entries, err = parts.MoreFeed(); err != nil {
			return nil, nil, err
		}
	}
	r.Kept = tree
	return tree, nil, nil
}

// seenRead is one verified read of the record.
type seenRead struct {
	record    *vaultclient.SeenRecord
	available bool
	// generation is the served record-key generation; start is set when the record was reset or
	// discarded and this device starts that log (KyIdentity #473 §7.5 step 6).
	generation int64
	start      *int64
	// anchorOnly: no record, and the witness holds exactly this key's log 0 anchor.
	anchorOnly bool
}

// readInto reads the record from pin into o.
func (r *Reference) readInto(o *opened, t Transport, pin *vaultclient.SeenPin) error {
	read, err := r.readRecord(t, pin, o.state.SeenGeneration)
	o.record, o.available, o.generation, o.start, o.anchorOnly = read.record, read.available, read.generation, read.start, read.anchorOnly
	if err == nil {
		err = r.raiseFloor(o, read)
	}
	return err
}

// raiseFloor stores G = max(G, g) as soon as a read verifies (KyIdentity #473 §7.5 step 4),
// before any feed is checked: an open refused later still keeps the floor, so a read at an
// older generation afterwards is refused. A read that starts a log (a reset or discard gap this
// device may start, or a start cut short after its anchor) verified too, so it raises the floor
// before the start is sent: a start that gets no answer still keeps it.
func (r *Reference) raiseFloor(o *opened, read seenRead) error {
	verified := read.record != nil || read.start != nil && !r.floorFromRecordOnly
	if !verified || read.generation <= o.state.SeenGeneration || r.floorAtEndOnly {
		return nil
	}
	data, _ := json.Marshal(read.generation)
	if err := r.storage.Update(map[string][]byte{r.generationKey(): data}, nil); err != nil {
		return err
	}
	o.state.SeenGeneration = read.generation
	return nil
}

// anchorWitness checks the seen-heads witness for a log this device starts with no record: it may
// hold nothing for that log, or exactly its anchor (a start whose first entry did not follow,
// which this start completes). Anything else it holds there, past the anchor or another key's or
// log's anchor, is refused. known reports that it holds the anchor.
func (r *Reference) anchorWitness(t Transport, witness *hybridsig.PublicKey, log string) (known, available bool, err error) {
	cp, known, available, err := t.SeenCheckpoint(log)
	if err != nil || !available {
		return false, false, err
	}
	anchor := vault.Head{Log: log, Sequence: 1, Hash: log}
	if known && !r.anyAnchor {
		if err := r.seenDate(vault.VerifyCheckpoint(witness, cp, anchor, time.Now()), cp); err != nil {
			return false, true, err
		}
	}
	return known, true, nil
}

// keepDates raises Witnessed to what o's session accepted.
func (r *Reference) keepDates(o *opened) {
	if o.session != nil {
		r.Witnessed = max(r.Witnessed, o.session.Witnessed())
	}
}

// seenDate is VerifyCheckpoint's or VerifySeen's err about cp, from the seen-heads witness: nil
// raises Witnessed, ErrClock stays only if the clock can be the reason, else it is the refusal.
func (r *Reference) seenDate(err error, cp vault.Checkpoint) error {
	if err == nil {
		r.Witnessed = max(r.Witnessed, cp.IssuedMS)
		return nil
	}
	if errors.Is(err, vaultclient.ErrClock) && !vaultclient.OldAnswer(cp, r.Witnessed) {
		return vaultclient.ErrClock
	}
	return vaultclient.ErrSeenRefused
}

// readRecord reads and verifies the seen-heads record (§4.2) from the record pin, live from
// KyIdentity on every call, under KyIdentity #473 §7.5: a served generation below the device's
// floor is refused; a pinned device refuses a 410 or 404; a device with no pin starts the next
// log only when the 410 or 404 names a new log required under a key it holds. With a seen-heads
// witness it reads again twice while the witness is ahead; in the launch configuration the record
// pin is the only check on KyIdentity. available is false when KyIdentity or the witness does not
// answer; a nil record that is available is an account with no record yet.
func (r *Reference) readRecord(t Transport, pin *vaultclient.SeenPin, floor int64) (seenRead, error) {
	id, err := r.cfg.Identity.Identity()
	if err != nil {
		return seenRead{}, err
	}
	var witness *hybridsig.PublicKey
	if !r.launch() {
		if witness, err = vault.ParsePublicKey(r.cfg.SeenWitnessKey); err != nil {
			return seenRead{}, err
		}
	}
	fp := id.PublicKey().Fingerprint()
	if r.skipRecord {
		return seenRead{available: true}, nil
	}
	sent := floor
	if r.skipFloorHeader {
		sent = 0
	}
	for attempt := 0; ; attempt++ {
		ans, err := t.SeenHeads(pin, sent)
		if err != nil || !ans.Available {
			return seenRead{}, err
		}
		out := seenRead{available: true, generation: ans.Key.Generation}
		// Step 2: no honest restore, rotation or reset lowers the generation. A jump only sets
		// the generation this open signs with.
		if ans.Key.Generation < floor && !r.skipGenerationFloor {
			return out, vaultclient.ErrSeenRefused
		}
		if ans.Gone || len(ans.Logs) == 0 && ans.Head != nil {
			// Step 3: a gap. Only a device with no pin, served a new log required under a key it
			// holds, starts the next log; anything else is refused.
			fresh := ans.Key.NewLogRequired && (ans.Key.Fingerprint == fp || r.startForAnyKey)
			if ans.Head != nil && ans.Gone && (pin == nil && fresh || r.startOnAnyGap) {
				out.start = ptr(ans.Head.LogIndex + 1)
				return out, nil
			}
			return out, vaultclient.ErrSeenRefused
		}
		// A start cut short after its anchor: the head log holds the anchor of this device's key
		// alone, and a device with no pin writes that log's first entry. Above log 0 only when the
		// log before it is gone (compacted by a reset or discard): a live one is a rollover or
		// rotation cut short after its anchor, and a start without continuity there would drop
		// the record's other slots and evidence, so that is refused.
		if h := ans.Head; pin == nil && !r.skipAnchorOnly && h != nil && h.Sequence == 1 && h.Log == vaultclient.SeenLog(r.cfg.Org, r.cfg.User, fp, h.LogIndex) &&
			!slices.ContainsFunc(ans.Logs, func(l vaultclient.SeenLogLinks) bool { return len(l.Links) > 0 }) {
			if h.LogIndex > 0 && !r.anchorAfterLiveLog {
				before, err := t.SeenHeads(&vaultclient.SeenPin{Log: h.LogIndex - 1, Head: vault.Head{Sequence: 1}}, sent)
				if err != nil || !before.Available {
					return seenRead{}, err
				}
				if !before.Gone {
					return out, vaultclient.ErrSeenRefused
				}
			}
			// The witness may hold nothing for that log or exactly its anchor. At log 0 a record
			// that never got past its anchor is no record yet, so the open is reduced (§4.5).
			if !r.launch() {
				known, available, err := r.anchorWitness(t, witness, h.Log)
				if err != nil || !available {
					return seenRead{}, err
				}
				out.anchorOnly = known && h.LogIndex == 0
			}
			out.start = ptr(h.LogIndex)
			return out, nil
		}
		if len(ans.Logs) == 0 && pin != nil {
			return out, vaultclient.ErrSeenRefused // the record this device read is gone
		}
		if !ans.Reserve && !r.skipReserveGate {
			return out, errReserveMissing
		}
		if len(ans.Logs) == 0 {
			if r.launch() {
				return out, nil
			}
			// No record: the witness must not know the account's first log either, except at
			// exactly this key's log 0 anchor (a start whose first entry did not follow, which the
			// next start completes).
			known, available, err := r.anchorWitness(t, witness, vaultclient.SeenLog(r.cfg.Org, r.cfg.User, fp, 0))
			if err != nil || !available {
				return out, err
			}
			out.anchorOnly = known
			return out, nil
		}
		logs := ans.Logs
		read := vaultclient.SeenRead{Org: r.cfg.Org, User: r.cfg.User, Identities: []*vaultclient.Identity{id}, Pin: pin, Logs: logs}
		if r.launch() {
			read.Launch = true
			rec, err := vaultclient.VerifySeen(read, time.Now())
			if err != nil {
				return out, err
			}
			out.record = &rec
			return out, nil
		}
		last := logs[len(logs)-1]
		logID := vaultclient.SeenLog(r.cfg.Org, r.cfg.User, fp, last.Index)
		if pin != nil && pin.Log == last.Index {
			logID = pin.Head.Log
		}
		cp, known, available, err := t.SeenCheckpoint(logID)
		if err != nil || !available {
			return seenRead{}, err
		}
		if !known {
			return out, vaultclient.ErrSeenRefused
		}
		read.Witness, read.Checkpoint = witness, cp
		rec, err := vaultclient.VerifySeen(read, time.Now())
		if errors.Is(err, vaultclient.ErrSeenBehind) && attempt < 2 {
			continue
		}
		if err == nil || errors.Is(err, vaultclient.ErrClock) {
			err = r.seenDate(err, cp)
		}
		if err != nil {
			return out, err
		}
		out.record = &rec
		return out, nil
	}
}

// checkFeed runs CheckFeed with every floor and the witness's checkpoints of every epoch.
func (r *Reference) checkFeed(o *opened, t Transport) (vault.Head, error, error) {
	logs, err := o.session.FeedLogs(o.tree)
	if err != nil {
		return vault.Head{}, err, nil
	}
	in := vaultclient.FeedCheck{Pin: o.state.FeedPin, FirstOpen: o.state.FeedPin == nil, Record: o.slot(r.vault())}
	if r.skipPin {
		in.Pin, in.FirstOpen = nil, true
	}
	if !r.skipCancelled {
		in.Cancelled = &o.cancelled
	}
	if o.record != nil && !r.skipEvidence {
		in.Evidence = o.record.Evidence(r.vault())
	}
	for _, log := range logs[:len(logs)-1] {
		cp, ok, err := t.Checkpoint(log)
		if err != nil {
			return vault.Head{}, nil, err
		}
		if !ok {
			return vault.Head{}, errors.New("The witness has no checkpoint of an epoch the feed holds"), nil
		}
		in.Checkpoints = append(in.Checkpoints, cp)
	}
	_, known, err := t.Checkpoint(logs[len(logs)-1])
	if err != nil {
		return vault.Head{}, nil, err
	}
	in.NextUnknown = !known
	head, err := o.session.CheckFeed(o.tree, in)
	return head, err, nil
}

// restartLink is the link hash of a restart in the feed: link 2 of its epoch's log.
func restartLink(membership string, r vault.FeedRestart) string {
	return vault.Link{Sequence: 2, Previous: vault.FeedLog(membership, r.Epoch), Record: vault.FeedEntry{Restart: &r}.Record()}.Hash()
}

// RestartByLink is the restart of tree whose link hash is hash (Result.Ack), for the
// acknowledgement a device shows.
func RestartByLink(s *vaultclient.Session, tree *vaultclient.Tree, hash string) (vault.FeedRestart, bool) {
	membership, ok := s.Head()
	if !ok {
		return vault.FeedRestart{}, false
	}
	for _, r := range tree.Restarts() {
		if restartLink(membership.Log, r) == hash {
			return r, true
		}
	}
	return vault.FeedRestart{}, false
}

// coveringRestart is the restart of the verified feed that covers floor f without the feed
// holding it: f is in From's epoch past From, or in an epoch the restart skipped.
func coveringRestart(o *opened, f vault.Head) (string, bool) {
	membership, _ := o.session.Head()
	epoch := func(log string) int64 {
		for e := int64(0); e <= o.tree.Epoch(); e++ {
			if vault.FeedLog(membership.Log, e) == log {
				return e
			}
		}
		return -1
	}
	fe := epoch(f.Log)
	for _, r := range o.tree.Restarts() {
		from := epoch(r.From.Log)
		if fe == from && f.Sequence > r.From.Sequence || fe > from && fe < r.Epoch {
			return restartLink(membership.Log, r), true
		}
	}
	return "", false
}

func (r *Reference) Open(t Transport, acknowledge bool) (Result, error) {
	return r.openWith(t, func(string) bool { return acknowledge })
}

// OpenAcknowledging opens like Open, acknowledging only the covering restarts whose hashes the
// user was shown and accepted (Result.Ack of earlier opens); any other still asks (§5.2).
func (r *Reference) OpenAcknowledging(t Transport, acks []string) (Result, error) {
	return r.openWith(t, func(hash string) bool { return slices.Contains(acks, hash) })
}

func (r *Reference) openWith(t Transport, acknowledge func(hash string) bool) (Result, error) {
	r.continued = false // also when a refusal comes before the feed is read
	res, err := r.openOnce(t, acknowledge)
	if err != nil || res.Shown != nil || res.Code == Behind {
		return res, err
	}
	// What this answer says of a feed it continued may not be what the whole feed says: after a
	// restore the last entry kept can stand at its place again, past a restart the kept feed lacks.
	// Unrecorded says nothing of the feed.
	again := r.continued && res.Code != Unrecorded
	if r.Kept = nil; again {
		return r.openWith(t, acknowledge) // reads the whole feed, so not again
	}
	return res, err
}

func (r *Reference) openOnce(t Transport, acknowledge func(hash string) bool) (Result, error) {
	o, refusal, err := r.open(t)
	if err != nil {
		return Result{}, err
	}
	if refusal != nil {
		return refused(refusal)
	}
	defer r.keepDates(o)
	// §4.4 step 0: without a fresh read of the record the vault stays closed, even at a head
	// this device recorded and showed before.
	if !o.available && !r.openOnEqualPin {
		return Result{Code: Unrecorded}, nil
	}
	head, refusal, err := r.checkFeed(o, t)
	if err != nil {
		return Result{}, err
	}
	if refusal != nil {
		// A feed holding a write this device cancelled may be the first sign the write was
		// saved; evidence an earlier open could not publish goes to the record now.
		if errors.Is(refusal, vaultclient.ErrFeedCancelledSaved) && !r.cfg.ReadOnly {
			if err := r.publishPending(t, o); err != nil {
				return Result{}, err
			}
		}
		return refused(refusal)
	}
	membership, _ := o.session.Head()
	o.acknowledge = acknowledge
	if hash, ok := r.unacknowledged(o); ok {
		return Result{Code: AckRequired, Ack: hash, Session: o.session, Tree: o.tree}, nil
	}
	reduced := o.anchorOnly && !r.skipAnchorReduced || o.state.FeedPin == nil && (o.record == nil || o.record.Reduced(r.vault()))
	if r.cfg.ReadOnly {
		return r.showUnrecorded(o, head, reduced)
	}

	// Reconcile every stored intent (§4.4).
	res := Result{Code: OK, Intents: map[string]string{}, Reduced: reduced}
	var publish, cancelled []vaultclient.WriteIntent
	aside, late := r.aside(o, head)
	if len(late) > 0 { // one is told at a time
		res.Late, res.LateIntent = late[0].Item, late[0].ID
	}
	var evidence []vaultclient.SeenEvidence
	for _, intent := range o.intents {
		outcome, err := o.session.SettleIntent(o.tree, intent, "", &o.cancelled)
		if err == nil && outcome == vaultclient.IntentKeep {
			answer, ok, terr := t.Cancel(intent.ID)
			if terr != nil {
				return Result{}, terr
			}
			if ok {
				outcome, err = o.session.SettleIntent(o.tree, intent, answer, &o.cancelled)
			}
		}
		if errors.Is(err, vaultclient.ErrFeedCancelledSaved) && r.skipCancelRecheck {
			err = nil
		}
		if err != nil {
			res.Code = Code(err)
		}
		switch outcome {
		case vaultclient.IntentPublish:
			publish = append(publish, intent)
			res.Intents[intent.ID] = IntentKeep // until the record holds it
		case vaultclient.IntentDead:
			// Nothing to record: no feed can hold it any more. Only while the head is still its base
			// does that rest on the server's word, so it is kept aside to say so if it comes.
			if intent.Base == head {
				aside = append(aside, intent)
			}
			// One that came stays until this run ends: another may have to say so (openOnce's last write).
			set, remove := r.asideWrite(aside, late...)
			if err := r.storage.Update(set, append(remove, r.intentPrefix()+intent.ID)); err != nil {
				return Result{}, err
			}
			res.Intents[intent.ID] = IntentDead
		case vaultclient.IntentCancelled:
			// The list and its count are stored first. The intent goes only once the record
			// holds its evidence too, so the evidence always exists somewhere other devices see.
			set := map[string][]byte{r.key("cancelled"): o.cancelled.Encode(),
				r.key("cancelled-recorded"): []byte(strconv.Itoa(o.cancelled.Recorded()))}
			var remove []string
			if r.skipEvidencePublish {
				remove = []string{r.intentPrefix() + intent.ID}
			}
			if err := r.storage.Update(set, remove); err != nil {
				return Result{}, err
			}
			if r.skipEvidencePublish {
				res.Intents[intent.ID] = IntentCancelled
				continue
			}
			cancelled = append(cancelled, intent)
			evidence = append(evidence, vaultclient.CancelledEvidence(r.vault(), vaultclient.CancelledWrite{Head: intent.Head, Records: intent.Records})...)
			res.Intents[intent.ID] = IntentKeep // until the record holds its evidence
		default:
			res.Intents[intent.ID] = IntentKeep
		}
	}
	// A record that continues no earlier one (after a reset or discard, KyIdentity #473 §7.5)
	// holds only what devices put back: this device's completed cancellations for this vault go
	// back in as it opens it, with anything else it publishes, before anything is shown.
	if o.record != nil && o.record.NoContinuity && !r.skipRestoreEvidence {
		for _, c := range o.cancelled.Writes {
			for _, e := range vaultclient.CancelledEvidence(r.vault(), c) {
				if !o.record.HoldsEvidence([]vaultclient.SeenEvidence{e}) && !slices.Contains(evidence, e) {
					evidence = append(evidence, e)
				}
			}
		}
	}
	// A cancellation recorded just now may name entries this very feed holds (SettleIntent
	// reports it as ErrFeedCancelledSaved); nothing from it is shown or published. Check the feed
	// against the updated list once more as well.
	if res.Code == CancelledSaved {
		if err := r.publishPending(t, o); err != nil {
			return Result{}, err
		}
		return Result{Code: CancelledSaved}, nil
	}
	if !r.skipCancelRecheck && !r.skipCancelled {
		if _, refusal, err := r.checkFeed(o, t); err != nil {
			return Result{}, err
		} else if refusal != nil {
			return refused(refusal)
		}
	}
	remaining := func() bool {
		for _, v := range res.Intents {
			if v == IntentKeep {
				return true
			}
		}
		return false
	}

	// Publish before display (§4.4).
	slot := vaultclient.SeenSlot{Vault: r.vault(), Membership: membership, Feed: head, Epoch: o.tree.Epoch()}
	if rs := o.tree.Restarts(); o.tree.Epoch() > 0 && len(rs) > 0 {
		slot.Via = restartLink(membership.Log, rs[len(rs)-1])
	}
	// A hold the record carries is kept (CheckFeed admitted only its head); a write this device's
	// full list could not take is held here too, so the other devices stop where this one does.
	if s := o.slot(r.vault()); s != nil && s.Held || slices.Contains([]string{TooManyCancelled, AccountTooManyCancelled}, res.Code) && !r.skipHold {
		slot.Held = true
	}
	rec, err := r.publish(t, o, &slot, evidence, ReserveNone)
	var capped error
	if errors.Is(err, vaultclient.ErrTooManyCancelled) && (rec == nil || !slot.Held) && !r.skipCapFallback {
		// The record cannot take the evidence (§4.4 caps): it records the head with the vault's
		// hold instead, which every device then honours, and the cancelled intents stay. Never
		// the head alone: another device, with neither the intent nor the evidence, would
		// accept the cancelled write if it landed later.
		capped, evidence = err, nil
		slot.Held = !r.skipHold
		if rec, err = r.publish(t, o, &slot, nil, ReserveNone); err == nil {
			err = capped
		}
	}
	// A full record (409 seen_heads_full) must still learn of a cancellation before this device
	// treats it as held: once space is freed, another device would otherwise accept the
	// cancelled write if it reached the feed first. KyIdentity's reserve takes the evidence, or
	// a hold (reserve).
	if errors.Is(err, errRecordFull) && (len(evidence) > 0 || slot.Held) && r.reserve(t, o, &slot, evidence) {
		if s := o.slot(r.vault()); s != nil && s.Held {
			if s.Feed != head {
				return Result{Code: PastHold}, nil // the hold the record now carries is at another head
			}
			slot, evidence = *s, nil
		}
		if rec, err = r.publish(t, o, &slot, evidence, ReserveNone); err == nil && capped != nil {
			err = capped
		}
	}
	var ack errAckRequired
	if errors.As(err, &ack) {
		return Result{Code: AckRequired, Ack: string(ack), Session: o.session, Tree: o.tree}, nil
	}
	switch {
	case errors.Is(err, vaultclient.ErrTooManyCancelled) && rec != nil:
		res.Code = Code(err) // the head is recorded; the intent stays and writes are held
	case err != nil && !errors.Is(err, errUnrecorded):
		return refused(err) // ErrTooManyVaults among them: a vault past the cap never opens
	}
	// A full record (409 seen_heads_full) is held, not broken: what the record already holds is
	// shown read-only, every intent stays, and nothing else is shown.
	if errors.Is(err, errRecordFull) && !r.skipFullHold {
		res.Code = RecordFull
	}
	if rec == nil && !r.skipPublish {
		switch {
		case r.openOnEqualPin && o.state.FeedPin != nil && *o.state.FeedPin == head:
			// The mutation: the head this device recorded and showed before.
		case slices.ContainsFunc(publish, func(in vaultclient.WriteIntent) bool { return in.Head == head }):
			res.NotRecorded = true // its own write: shown with the marker, never pinned
		case errors.Is(err, errRecordFull):
			return Result{Code: RecordFull}, nil
		default:
			return Result{Code: Unrecorded}, nil
		}
		res.Shown, res.Held, res.Session, res.Tree = &head, remaining() || slot.Held, o.session, o.tree
		return res, nil
	}
	set, remove := r.asideWrite(aside, late[min(1, len(late)):]...)
	put := func(k string, v any) {
		data, _ := json.Marshal(v)
		set[k] = data
	}
	put(r.key("head"), membership)
	put(r.key("feed"), head)
	if rec != nil {
		put(r.seenKey(), rec.Pin())
		put(r.generationKey(), max(o.state.SeenGeneration, o.generation))
	}
	for _, a := range o.acks {
		set[r.ackPrefix()+a] = []byte("1")
	}
	for _, in := range publish {
		remove = append(remove, r.intentPrefix()+in.ID)
		res.Intents[in.ID] = IntentPublished
	}
	// The record holds the head; cancelled intents go only once it holds their evidence too.
	if rec != nil && len(evidence) > 0 && rec.HoldsEvidence(evidence) {
		for _, in := range cancelled {
			remove = append(remove, r.intentPrefix()+in.ID)
			res.Intents[in.ID] = IntentCancelled
		}
	}
	if err := r.storage.Update(set, remove); err != nil {
		return Result{}, err
	}
	if slot.Held && res.Code == OK {
		res.Code = VaultHeld // held by another device's cap: read-only here as well
	}
	res.Shown, res.Held, res.Session, res.Tree = &head, remaining() || res.Code == RecordFull || slot.Held, o.session, o.tree
	return res, nil
}

// maxAside bounds the writes kept aside at one head: they only give the user a sentence.
const maxAside = 16

// aside is what stays of the writes kept aside (State.Refused) now that the feed is at head: those made
// for it. late are those the feed holds after all.
func (r *Reference) aside(o *opened, head vault.Head) (stay, late []vaultclient.WriteIntent) {
	for _, text := range o.state.Refused {
		var in vaultclient.WriteIntent
		if json.Unmarshal([]byte(text), &in) != nil {
			continue
		}
		if in.Base == head {
			stay = append(stay, in)
		} else if o.tree.Holds(in.Head) {
			late = append(late, in)
		}
	}
	return stay, late
}

// asideWrite keeps aside, and late too. Past maxAside the oldest write of the item with the most goes, so
// that one item tried again and again never costs the word about another's.
func (r *Reference) asideWrite(aside []vaultclient.WriteIntent, late ...vaultclient.WriteIntent) (set map[string][]byte, remove []string) {
	kept := slices.Clone(aside)
	for len(kept)+len(late) > maxAside {
		of := map[string]int{}
		for _, in := range kept {
			of[in.Item]++
		}
		drop := 0
		for i, in := range kept {
			if of[in.Item] > of[kept[drop].Item] {
				drop = i
			}
		}
		kept = slices.Delete(kept, drop, drop+1)
	}
	if kept = append(kept, late...); len(kept) == 0 {
		return map[string][]byte{}, []string{r.key("refused")}
	}
	texts := make([]string, len(kept))
	for i, in := range kept {
		texts[i] = string(in.Encode())
	}
	data, _ := json.Marshal(texts)
	return map[string][]byte{r.key("refused"): data}, nil
}

// showUnrecorded is a read-only device's open (Config.ReadOnly) of the head every floor, the record
// and the cancelled list accepted. It can neither record the head for the account's other devices
// nor settle a stored write, so it pins nothing, leaves the intents, and holds writes; only the
// restarts its user accepted are kept. A later open checks against the same floors as this one.
func (r *Reference) showUnrecorded(o *opened, head vault.Head, reduced bool) (Result, error) {
	res := Result{Code: OK, Shown: &head, Held: true, Reduced: reduced, Session: o.session, Tree: o.tree}
	slot := o.slot(r.vault())
	res.NotRecorded = slot == nil || slot.Feed != head
	if slot != nil && slot.Held {
		res.Code = VaultHeld
	}
	if len(o.acks) == 0 {
		return res, nil
	}
	set := map[string][]byte{}
	for _, a := range o.acks {
		set[r.ackPrefix()+a] = []byte("1")
	}
	return res, r.storage.Update(set, nil)
}

// unacknowledged is a restart covering a floor of this device, its feed pin or the record's
// slot, that its user has not chosen to open (§5.2); those the user chose join o.acks.
func (r *Reference) unacknowledged(o *opened) (string, bool) {
	floors := []vault.Head{}
	if o.state.FeedPin != nil {
		floors = append(floors, *o.state.FeedPin)
	}
	if s := o.slot(r.vault()); s != nil {
		floors = append(floors, s.Feed)
	}
	for _, f := range floors {
		if o.tree.Holds(f) || r.skipAck {
			continue
		}
		hash, ok := coveringRestart(o, f)
		if !ok || slices.Contains(o.state.Acks, hash) || slices.Contains(o.acks, hash) {
			continue
		}
		if o.acknowledge == nil || !o.acknowledge(hash) {
			return hash, true
		}
		o.acks = append(o.acks, hash)
	}
	return "", false
}

// errAckRequired is a restart a re-read record's floor needs acknowledged before anything is shown.
type errAckRequired string

func (e errAckRequired) Error() string { return "the restored copy must be accepted first" }

// publishPending puts the evidence of every stored intent already on the cancelled list into the
// record, every slot unchanged, so the account's other devices refuse a feed holding it too; each
// intent goes once its evidence counts. Past a cap it holds the vault at the heads the record
// holds instead, and a full record takes either from the reserve, as at cancel time. The vault
// stays closed either way.
func (r *Reference) publishPending(t Transport, o *opened) error {
	if r.skipEvidencePublish {
		return nil
	}
	var remove []string
	var evidence []vaultclient.SeenEvidence
	for _, in := range o.intents {
		w := vaultclient.CancelledWrite{Head: in.Head, Records: in.Records}
		if slices.ContainsFunc(o.cancelled.Writes, func(c vaultclient.CancelledWrite) bool { return c.Head == w.Head && slices.Equal(c.Records, w.Records) }) {
			remove = append(remove, r.intentPrefix()+in.ID)
			evidence = append(evidence, vaultclient.CancelledEvidence(r.vault(), w)...)
		}
	}
	if len(evidence) == 0 {
		return nil
	}
	o.feedRefused = true
	_, err := r.publish(t, o, nil, evidence, ReserveNone)
	// Past a cap the record cannot take the evidence: it holds the vault at the heads it records
	// instead, exactly as at cancel time, and a full record takes either from the reserve. Never
	// neither: another device, with neither the intent nor the evidence, would accept the
	// cancelled write this feed holds.
	var hold *vaultclient.SeenSlot
	if s := o.slot(r.vault()); s != nil && errors.Is(err, vaultclient.ErrTooManyCancelled) && !r.skipPendingHold {
		h := *s
		h.Held = true
		hold = &h
		_, err = r.publish(t, o, hold, nil, ReserveNone)
	}
	if errors.Is(err, errRecordFull) {
		if hold != nil {
			r.reserve(t, o, hold, nil)
		} else {
			r.reserve(t, o, nil, evidence)
		}
	}
	if o.record == nil || !o.record.HoldsEvidence(evidence) {
		return nil // not yet, or the record holds the vault instead: the intents stay
	}
	return r.storage.Update(nil, remove)
}

// reserve records a cancellation KyIdentity refused for space (409 seen_heads_full): its
// evidence, or for a held slot (a cap, or this device's full list) the vault's hold. Until the
// record has one or the other, a device that never saw the cancellation accepts the cancelled
// write once space is freed, so the device spends KyIdentity's cancellation reserve on it:
//
//  1. ReserveEvidence: the evidence alone, every slot unchanged; or for a held slot, the vault's
//     hold.
//  2. If that does not fit either, ReserveHold: one entry holding every vault of the account.
//     After it no cancellation needs space (each hold refuses every cancelled write of its
//     vault), so KyIdentity's hold tier, kept for this one entry, always takes it.
//
// A hold puts the cancelling vault's slot at slot, the head this open verified against every
// floor, the record and the cancelled list, as an ordinary publish would; every other head is
// unchanged. With no slot (a refused feed) the vault is held at the heads the record holds.
//
// It reports whether the record now refuses the cancelled write on every device: it holds the
// evidence, or holds the vault. Otherwise (a KyIdentity without the reserve refuses the claim,
// an outage) nothing is recorded and the caller stays held (RecordFull): the intent and the list
// stay, and the next open tries again.
func (r *Reference) reserve(t Transport, o *opened, slot *vaultclient.SeenSlot, evidence []vaultclient.SeenEvidence) bool {
	covered := func() bool {
		if s := o.slot(r.vault()); s != nil && s.Held {
			return true
		}
		return len(evidence) > 0 && o.record != nil && o.record.HoldsEvidence(evidence)
	}
	if r.skipReserve || covered() {
		return covered()
	}
	var hold *vaultclient.SeenSlot
	if slot != nil {
		h := *slot
		h.Held = true
		hold = &h
	}
	var err error
	if slot != nil && slot.Held {
		_, err = r.publish(t, o, hold, nil, ReserveEvidence)
	} else {
		_, err = r.publish(t, o, nil, evidence, ReserveEvidence)
	}
	if covered() {
		return true
	}
	if !errors.Is(err, errRecordFull) && !errors.Is(err, vaultclient.ErrTooManyCancelled) || r.skipReserveHold {
		return false
	}
	r.publish(t, o, hold, nil, ReserveHold)
	return covered()
}

// everyVaultHeld reports whether every slot of rec's head entry is held.
func everyVaultHeld(rec *vaultclient.SeenRecord) bool {
	return rec != nil && !slices.ContainsFunc(rec.Entry.Slots, func(s vaultclient.SeenSlot) bool { return !s.Held })
}

// recordHolds reports whether rec's head entry holds slot's heads for its vault (any record
// when slot is nil).
func recordHolds(rec *vaultclient.SeenRecord, slot *vaultclient.SeenSlot) bool {
	if rec == nil || slot == nil {
		return rec != nil
	}
	s, ok := rec.Slot(slot.Vault)
	return ok && s.Feed == slot.Feed && s.Membership == slot.Membership && s.Held == slot.Held
}

// publish makes the record hold slot and evidence: it appends an entry unless the verified
// record already holds both (re-anchoring after a seen-heads witness restore if this device has
// a record pin), re-reads after every PUT (live, from the record pin), and after a 412 checks the
// feed against the new record and tries again, three times at most. It returns the record that
// holds both; or, with errUnrecorded, the newest verified record if it holds slot, else nil. A
// nil slot publishes evidence alone, every slot unchanged. reserve is the KyIdentity reserve tier
// the appends claim; with ReserveHold every slot is held as well (reserve).
func (r *Reference) publish(t Transport, o *opened, slot *vaultclient.SeenSlot, evidence []vaultclient.SeenEvidence, reserve string) (*vaultclient.SeenRecord, error) {
	rec := o.record
	if r.skipPublish {
		return rec, nil
	}
	if !o.available {
		return nil, errUnrecorded
	}
	holdAll := reserve == ReserveHold
	holding := func(rec *vaultclient.SeenRecord) *vaultclient.SeenRecord {
		if recordHolds(rec, slot) {
			return rec
		}
		return nil
	}
	done := func(rec *vaultclient.SeenRecord) bool {
		return recordHolds(rec, slot) && rec.HoldsEvidence(evidence) && (!holdAll || everyVaultHeld(rec))
	}
	reanchor := rec != nil && o.state.SeenPin != nil && rec.WitnessRestoredMS > rec.Entry.SeenRestoredMS
	if done(rec) && !reanchor {
		return rec, nil
	}
	for conflicts := 0; ; {
		var writes []vaultclient.SeenWrite
		var slots []vaultclient.SeenSlot
		if rec != nil {
			slots = slices.Clone(rec.Entry.Slots)
		}
		if slot != nil {
			slots = append(slices.DeleteFunc(slots, func(s vaultclient.SeenSlot) bool { return s.Vault == slot.Vault }), *slot)
		}
		if holdAll {
			for i := range slots {
				slots[i].Held = true
			}
		}
		if rec == nil {
			index, noContinuity, items := int64(0), false, evidence
			if o.start != nil && *o.start > 0 {
				// Step 6 (K1): the next log, without continuity, holding this device's own floors
				// and cancelled list.
				index, noContinuity = *o.start, true
				items = slices.Clone(evidence)
				for _, c := range o.cancelled.Writes {
					for _, e := range vaultclient.CancelledEvidence(r.vault(), c) {
						if !slices.Contains(items, e) {
							items = append(items, e)
						}
					}
				}
				// Another device may start the log first (412): the retry on its log, and done,
				// need the same evidence, or this device's cancellations stay out of it.
				if !r.startEvidenceOnce {
					evidence = items
				}
			}
			w, err := vaultclient.StartSeen(o.identity, r.cfg.Org, r.cfg.User, r.cfg.Device, index, slots, items, 0, noContinuity)
			if err != nil {
				return nil, err
			}
			writes = []vaultclient.SeenWrite{w}
		} else {
			var err error
			if writes, err = rec.Append(o.identity, r.cfg.Device, slots, evidence, rec.WitnessRestoredMS); err != nil {
				return holding(rec), err // ErrTooManyCancelled: the record cannot take the evidence
			}
		}
		answer := PutAccepted
		generation := o.generation
		if r.signWithFloor {
			generation = o.floorAtOpen
		}
		for _, w := range writes {
			var err error
			if answer, err = t.PutSeen(w, generation, reserve); err != nil {
				return nil, err
			}
			if answer != PutAccepted {
				break
			}
		}
		var pin *vaultclient.SeenPin
		if rec != nil {
			p := rec.Pin()
			pin = &p
		}
		read, err := r.readRecord(t, pin, o.state.SeenGeneration)
		if err != nil || !read.available || read.start != nil && rec != nil {
			return holding(rec), errUnrecorded // a stalled witness, a withheld entry or an outage
		}
		// §4.3 again against the record just read: another device's entry may hold newer heads or
		// evidence against this feed. Evidence alone is published for a feed already refused.
		next := read.record
		o.record, o.generation, o.start = next, read.generation, read.start
		if err := r.raiseFloor(o, read); err != nil {
			return nil, err
		}
		if slot != nil && !o.feedRefused {
			if _, refusal, err := r.checkFeed(o, t); err != nil || refusal != nil {
				return nil, errors.Join(refusal, err)
			}
			if hash, ok := r.unacknowledged(o); ok {
				return nil, errAckRequired(hash)
			}
		}
		if done(next) {
			return next, nil
		}
		if answer == PutFull {
			return holding(next), errRecordFull // checked against the record just read
		}
		if answer != PutPreconditionFailed {
			return holding(next), errUnrecorded
		}
		if conflicts++; conflicts == 3 {
			return holding(next), errUnrecorded
		}
		rec = next
	}
}

func (r *Reference) Restore(t Transport) (Result, error) {
	if r.cfg.ReadOnly {
		return Result{}, errors.New("This sign-in can only read")
	}
	o, refusal, err := r.open(t)
	if err != nil {
		return Result{}, err
	}
	if refusal != nil {
		return refused(refusal)
	}
	defer r.keepDates(o)
	if !o.available {
		return Result{Code: Unrecorded}, nil
	}
	head, err := o.session.FeedHead(o.tree)
	if err != nil {
		return refused(err)
	}
	cp, ok, err := t.Checkpoint(head.Log)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return Result{Code: Refused}, nil
	}
	// The first epoch past the current one that the witness does not know.
	first := o.tree.Epoch() + 1
	for ; first <= vault.MaxFeedEpochs; first++ {
		log, err := o.session.FeedLog(first)
		if err != nil {
			return refused(err)
		}
		if _, known, err := t.Checkpoint(log); err != nil {
			return Result{}, err
		} else if !known {
			break
		}
	}
	in := vaultclient.RestartInput{Checkpoint: cp, FirstUnknown: first}
	if o.state.FeedPin != nil && !r.skipPin {
		in.Floors = append(in.Floors, *o.state.FeedPin)
	}
	if slot := o.slot(r.vault()); slot != nil {
		in.Floors = append(in.Floors, slot.Feed)
	}
	if in.Notice, err = t.Notice(); err != nil {
		return Result{}, err
	}
	if in.Trust, err = r.cfg.Trust(); err != nil {
		return Result{}, err
	}
	restart, err := o.session.SignFeedRestart(o.tree, in)
	if err != nil {
		return refused(err)
	}
	return Result{Code: OK, Restart: &restart}, nil
}

func (r *Reference) NewIntentID(now time.Time) (string, error) { return vaultclient.NewIntentID(now) }

// Recheck drops the record pin only (KyIdentity #473 §7.5, K4): the vault floors, cancelled lists
// and the generation floor stay, so the next open reads the record from the current log's start
// and still refuses anything older than this device's own floors.
func (r *Reference) Recheck() error {
	remove := []string{r.seenKey()}
	if r.recheckDropsFloors {
		remove = append(remove, r.generationKey(), r.key("feed"), r.key("head"))
	}
	return r.storage.Update(nil, remove)
}

// Usage is what the account's record holds against its caps.
type Usage struct {
	Code string `json:"code"`
	// Vaults and Evidence are the record head's slot and evidence counts (0 with no record yet).
	Vaults   int                    `json:"vaults"`
	Evidence int                    `json:"evidence"`
	Limits   vaultclient.SeenLimits `json:"limits"`
}

// Usage reads the account's record live from the record pin (§4.2), as an open does, and counts
// what its head holds. A client checks it before it creates a vault: with MaxSeenVaults vaults
// recorded it refuses (TooManyVaults), since the new vault could never open. A record that is
// unavailable or does not verify is Unrecorded or its refusal, and nothing is created. Usage
// stores nothing; the open that follows is still the check (two clients creating at once both
// pass here, and the open of the 257th is refused).
func (r *Reference) Usage(t Transport) (Usage, error) {
	u := Usage{Code: OK, Limits: vaultclient.Limits()}
	pin, err := getJSON[vaultclient.SeenPin](r.storage, r.seenKey())
	if err != nil {
		return Usage{}, err
	}
	g, err := getJSON[int64](r.storage, r.generationKey())
	if err != nil {
		return Usage{}, err
	}
	var floor int64
	if g != nil {
		floor = *g
	}
	read, err := r.readRecord(t, pin, floor)
	rec, available := read.record, read.available
	switch {
	case err != nil && Code(err) == Refused:
		return Usage{}, err
	case err != nil:
		u.Code = Code(err)
		return u, nil
	case !available:
		u.Code = Unrecorded
		return u, nil
	}
	if rec == nil {
		return u, nil
	}
	u.Vaults, u.Evidence = len(rec.Entry.Slots), len(rec.Entry.Evidence)
	if _, recorded := rec.Slot(r.vault()); u.Vaults >= vaultclient.MaxSeenVaults && !recorded {
		u.Code = TooManyVaults
	}
	return u, nil
}
