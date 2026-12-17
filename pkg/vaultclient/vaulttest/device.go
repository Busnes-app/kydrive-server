package vaulttest

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Refused is any other refusal: a membership history, feed or checkpoint that does not verify.
const Refused = "refused"

// Result is what a device reports for one step. Refusals are Code; an error from a Device
// method is a failure of the device itself (its storage, say), never a refusal.
type Result struct {
	Code     string             `json:"code"`
	Head     *vault.Head        `json:"head,omitempty"`
	Reduced  bool               `json:"reduced,omitempty"`
	Intents  map[string]string  `json:"intents,omitempty"`
	Restart  *vault.FeedRestart `json:"restart,omitempty"`
	IntentID string             `json:"intent_id,omitempty"`
}

// Device is the client under test. Each call is a new start of the app over the same storage.
type Device interface {
	// Seed replaces the vault's stored state with s, written through the client's real storage.
	Seed(s State) error
	// Snapshot reads the stored state back.
	Snapshot() (State, error)
	// Open opens the vault and reconciles its stored intents (ActionOpen).
	Open(t Transport) (Result, error)
	// Restore signs a manager's restart for a restored copy (ActionRestore).
	Restore(t Transport) (Result, error)
	// NewIntentID makes an intent ID at now (ActionIntentID).
	NewIntentID(now time.Time) (string, error)
}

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
	// SeenHeads is KyIdentity's GET from the pin (or the current log's start) to the head, and
	// the seen-heads witness's checkpoint; ok is false when the step does not use the record.
	SeenHeads(pin *vaultclient.SeenPin) (logs []vaultclient.SeenLogLinks, cp vault.Checkpoint, ok bool, err error)
	// Notice is the restore notice KyDrive serves, or nil.
	Notice() (*vault.RestoreNotice, error)
}

// ServedTransport answers from a step's fixture in memory.
type ServedTransport struct {
	Served Served
	// Cancels lists the intent IDs a device asked to cancel.
	Cancels []string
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

// SeenHeads serves as KyIdentity's GET does: from the pin's entry (after = pin sequence - 1)
// in the pin's log, or from the start of the newest log, through the head.
func (s *ServedTransport) SeenHeads(pin *vaultclient.SeenPin) ([]vaultclient.SeenLogLinks, vault.Checkpoint, bool, error) {
	seen := s.Served.Seen
	if seen == nil || len(seen.Logs) == 0 {
		return nil, vault.Checkpoint{}, false, nil
	}
	from, after := seen.Logs[len(seen.Logs)-1].Index, int64(1)
	if pin != nil {
		from, after = pin.Log, pin.Head.Sequence-1
	}
	var out []vaultclient.SeenLogLinks
	for _, l := range seen.Logs {
		if l.Index < from {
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
	return out, seen.Checkpoint, true, nil
}

func (s *ServedTransport) Notice() (*vault.RestoreNotice, error) { return s.Served.Notice, nil }

// Storage is a client's durable key-value store. Update applies its writes and deletions
// together or not at all: pins, the cancelled list and its count, and intent deletions that
// depend on them are one write.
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
// kydrive-vault-head, -feed, -cancelled and -intent (spec §4.4); the cancelled count and the
// seen-heads pin under kydrive-vault-cancelled-recorded and kydrive-vault-seen.
type Reference struct {
	cfg     Config
	storage Storage
	// Mutations for the suite's own sensitivity test: each drops one check.
	skipCancelled, skipRecord, skipPin bool
}

// NewReference is the reference device for cfg over storage.
func NewReference(cfg Config, storage Storage) *Reference {
	return &Reference{cfg: cfg, storage: storage}
}

func (r *Reference) vault() string { return r.cfg.Invite.Vault }

func (r *Reference) key(kind string) string {
	return "kydrive-vault-" + kind + ":" + r.cfg.User + ":" + r.vault()
}

func (r *Reference) seenKey() string { return "kydrive-vault-seen:" + r.cfg.User }

func (r *Reference) intentPrefix() string { return r.key("intent") + ":" }

func (r *Reference) Seed(s State) error {
	old, err := r.storage.Keys(r.intentPrefix())
	if err != nil {
		return err
	}
	remove := append(old, r.key("head"), r.key("feed"), r.key("cancelled"), r.key("cancelled-recorded"), r.seenKey())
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
	if s.Cancelled != nil {
		set[r.key("cancelled")] = []byte(*s.Cancelled)
	}
	for id, text := range s.Intents {
		set[r.intentPrefix()+id] = []byte(text)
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
	{vaultclient.ErrCancelledDamaged, CancelledDamaged},
	{vaultclient.ErrTooManyCancelled, TooManyCancelled},
	{vaultclient.ErrIntentDamaged, IntentDamaged},
	{vaultclient.ErrSeenRefused, SeenRefused},
	{vaultclient.ErrSeenBehind, SeenBehind},
	{vaultclient.ErrRestoreNotCovered, RestoreNotCovered},
	{vaultclient.ErrRestoreNotice, RestoreNotice},
	{vaultclient.ErrRestoreEpochCap, RestoreEpochCap},
}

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
	state   State
	session *vaultclient.Session
	tree    *vaultclient.Tree
	record  *vaultclient.SeenRecord
	// unrecorded: the device holds a record pin but the record could not be read. It may open
	// only at its own recorded head (§4.4).
	unrecorded bool
	cancelled  vaultclient.Cancelled
	intents    []vaultclient.WriteIntent
}

// open checks the stored state, the seen-heads record and the membership history, and verifies
// the feed. A refusal is a non-nil error.
func (r *Reference) open(t Transport) (*opened, error, error) {
	st, err := r.Snapshot()
	if err != nil {
		return nil, nil, err
	}
	o := &opened{state: st}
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
	identity, err := r.cfg.Identity.Identity()
	if err != nil {
		return nil, nil, err
	}
	if !r.skipRecord {
		if o.record, err = r.readSeen(t, st.SeenPin, identity); err != nil {
			return nil, err, nil
		}
		o.unrecorded = o.record == nil && st.SeenPin != nil
	}
	if o.session, err = vaultclient.NewSession(r.cfg.User, r.cfg.Org, identity); err != nil {
		return nil, nil, err
	}
	records, cp, err := t.Membership()
	if err != nil {
		return nil, nil, err
	}
	in := vaultclient.HistoryInput{Invite: r.cfg.Invite, Records: records, Keys: r.cfg.Keys, Checkpoint: cp,
		WitnessKey: r.cfg.WitnessKey, Pin: st.MembershipPin, FirstOpen: st.MembershipPin == nil}
	if slot := o.slot(r.vault()); slot != nil {
		in.Pins = []vault.Head{slot.Membership}
	}
	if _, err := o.session.OpenHistory(in); err != nil {
		return nil, err, nil
	}
	entries, err := t.Feed()
	if err != nil {
		return nil, nil, err
	}
	o.tree = vaultclient.NewTree(r.vault())
	if err := o.session.VerifyFeed(o.tree, entries); err != nil {
		return nil, err, nil
	}
	return o, nil, nil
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

// readSeen verifies the record, reading again twice while the witness is ahead (§4.2).
func (r *Reference) readSeen(t Transport, pin *vaultclient.SeenPin, id *vaultclient.Identity) (*vaultclient.SeenRecord, error) {
	witness, err := vault.ParsePublicKey(r.cfg.SeenWitnessKey)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		logs, cp, ok, err := t.SeenHeads(pin)
		if err != nil || !ok {
			return nil, err
		}
		rec, err := vaultclient.VerifySeen(vaultclient.SeenRead{Org: r.cfg.Org, User: r.cfg.User, Identities: []*vaultclient.Identity{id},
			Pin: pin, Logs: logs, Witness: witness, Checkpoint: cp}, time.Now())
		if errors.Is(err, vaultclient.ErrSeenBehind) && attempt < 2 {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &rec, nil
	}
}

func (r *Reference) Open(t Transport) (Result, error) {
	o, refusal, err := r.open(t)
	if err != nil || refusal != nil {
		if err != nil {
			return Result{}, err
		}
		return refused(refusal)
	}
	logs, err := o.session.FeedLogs(o.tree)
	if err != nil {
		return refused(err)
	}
	in := vaultclient.FeedCheck{Pin: o.state.FeedPin, FirstOpen: o.state.FeedPin == nil, Record: o.slot(r.vault())}
	if r.skipPin {
		in.Pin, in.FirstOpen = nil, true
	}
	if !r.skipCancelled {
		in.Cancelled = &o.cancelled
	}
	for _, log := range logs[:len(logs)-1] {
		cp, ok, err := t.Checkpoint(log)
		if err != nil {
			return Result{}, err
		}
		if !ok {
			return Result{Code: Refused}, nil
		}
		in.Checkpoints = append(in.Checkpoints, cp)
	}
	_, known, err := t.Checkpoint(logs[len(logs)-1])
	if err != nil {
		return Result{}, err
	}
	in.NextUnknown = !known
	head, err := o.session.CheckFeed(o.tree, in)
	if err != nil {
		return refused(err)
	}
	// Without the record, show nothing newer than the head this device last recorded.
	if o.unrecorded && (o.state.FeedPin == nil || head != *o.state.FeedPin) {
		return Result{Code: SeenRefused}, nil
	}
	membership, _ := o.session.Head()
	pins := map[string][]byte{}
	put := func(k string, v any) {
		data, _ := json.Marshal(v)
		pins[k] = data
	}
	put(r.key("head"), membership)
	put(r.key("feed"), head)
	if o.record != nil {
		put(r.seenKey(), o.record.Pin())
	}
	if err := r.storage.Update(pins, nil); err != nil {
		return Result{}, err
	}
	res := Result{Code: OK, Head: &head, Intents: map[string]string{},
		Reduced: o.state.FeedPin == nil && (o.record == nil || o.record.Reduced(r.vault()))}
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
		if err != nil {
			res.Code = Code(err)
		}
		switch outcome {
		case vaultclient.IntentPublish:
			// Deleted only once a seen-heads checkpoint names an entry holding H (§4.4), which
			// the web client's publish step does.
			res.Intents[intent.ID] = IntentPublish
		case vaultclient.IntentCancelled:
			// The list and its count are stored before, and with, the intent's deletion.
			set := map[string][]byte{r.key("cancelled"): o.cancelled.Encode(),
				r.key("cancelled-recorded"): []byte(strconv.Itoa(o.cancelled.Recorded()))}
			if err := r.storage.Update(set, []string{r.intentPrefix() + intent.ID}); err != nil {
				return Result{}, err
			}
			res.Intents[intent.ID] = IntentCancelled
		default:
			res.Intents[intent.ID] = IntentKeep
		}
	}
	return res, nil
}

func (r *Reference) Restore(t Transport) (Result, error) {
	o, refusal, err := r.open(t)
	if err != nil || refusal != nil {
		if err != nil {
			return Result{}, err
		}
		return refused(refusal)
	}
	if o.unrecorded {
		return Result{Code: SeenRefused}, nil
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
