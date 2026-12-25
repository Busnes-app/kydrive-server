package vaulttest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// exported generates fresh fixtures and reads them back from JSON, so every run checks that an
// export is self-contained. Each test generates its own: checkpoints expire after five minutes.
func exported(t *testing.T) []Scenario {
	t.Helper()
	f, err := Generate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(f); err != nil {
		t.Fatal(err)
	}
	var out Fixtures
	dec := json.NewDecoder(&buf)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Scenarios
}

func reference(t *testing.T, cfg Config) Device { return NewReference(cfg, NewMemoryStorage()) }

// The reference client passes every scenario through the in-memory adapter.
func TestReferenceConformance(t *testing.T) {
	Run(t, exported(t), reference)
}

// keeper is a client that keeps each open's verified feed for the next one (Reference.Kept), as
// the web app does while its page is open.
type keeper struct {
	*Reference
	continued *int
	// read is how much of the next feed it has read before, of n entries, when it kept none.
	read func(n int) int
	// stored: every open is a new start of the app, which has only the sealed feed it stored.
	stored *[]byte
}

// start opens the stored feed, as the web app does after a reload, once the vault is open.
func (k keeper) start(st Served) *vaultclient.Tree {
	id, err := k.cfg.Identity.Identity()
	if err != nil || *k.stored == nil {
		return nil
	}
	s, err := vaultclient.NewSession(k.cfg.User, k.cfg.Org, id)
	if err != nil {
		return nil
	}
	if _, err := s.OpenHistory(vaultclient.HistoryInput{Kind: k.cfg.Kind, Invite: k.cfg.Invite, Records: st.Membership, Keys: k.cfg.Keys, Recovery: k.cfg.Recovery, Checkpoint: st.MembershipCheckpoint,
		WitnessKey: k.cfg.WitnessKey, FirstOpen: true}); err != nil {
		return nil
	}
	tree, err := s.OpenFeed(k.cfg.Invite.Vault, k.cfg.Device, *k.stored)
	if err != nil {
		return nil
	}
	return tree
}

func (k keeper) Open(t Transport, ack bool) (Result, error) {
	st := t.(*ServedTransport)
	if feed := st.Served.Feed; k.Kept == nil && k.read != nil && len(feed) > 0 {
		before := st.Served
		before.Feed = feed[:k.read(len(feed))]
		tr, err := NewServedTransport(before)
		if err != nil {
			return Result{}, err
		}
		if before.Seen == nil || !before.Seen.FromPrevious {
			r := NewReference(k.cfg, NewMemoryStorage())
			_, _, _ = r.open(tr) // what it refuses leaves nothing kept
			k.Kept = r.Kept
		}
	}
	if k.stored != nil {
		k.Kept = k.start(st.Served)
	}
	r, err := k.Reference.Open(t, ack)
	if k.stored != nil && r.Shown != nil {
		if *k.stored, err = r.Session.SealFeed(k.cfg.Invite.Vault, k.cfg.Device, k.Kept); err != nil {
			return r, err
		}
	}
	if st.FeedsAfter > 0 {
		*k.continued++
	}
	return r, err
}

// Keeping the feed changes no outcome: the same answers, records and stored state, whether the
// device kept it from the step before or had read any part of the feed that is served now.
func TestKeptFeedConformance(t *testing.T) {
	if runtime.GOOS == "js" {
		t.Skip("the WebAssembly device keeps its feed in cmd/vault-browser's TestWebConformance")
	}
	for _, c := range []struct {
		name string
		read func(n int) int
		want int
	}{{"the step before", nil, 30}, {"stored", nil, 30}, {"all of it", func(n int) int { return n }, 200}, {"all but the last", func(n int) int { return n - 1 }, 100}, {"the first entry", func(int) int { return 1 }, 100}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			continued := 0
			for _, name := range freshFailures(t, func(cfg Config) Device {
				k := keeper{Reference: NewReference(cfg, NewMemoryStorage()), continued: &continued, read: c.read}
				if c.name == "stored" {
					k.stored, k.Store = new([]byte), true
				}
				return k
			}) {
				t.Error(name)
			}
			if continued < c.want {
				t.Errorf("only %d opens continued a kept feed", continued)
			}
		})
	}
}

// inParts gives a whole feed an entry at a time, and fails at part fail (from 1) when it is set.
type inParts struct {
	*ServedTransport
	rest       []vault.FeedEntry
	part, fail int
}

var errPart = errors.New("lost")

func (p *inParts) Feed() ([]vault.FeedEntry, error) {
	p.rest, _ = p.ServedTransport.Feed()
	p.part = 0
	return p.MoreFeed()
}

func (p *inParts) MoreFeed() ([]vault.FeedEntry, error) {
	if p.part++; p.part == p.fail {
		return nil, errPart
	}
	n := min(1, len(p.rest))
	out := p.rest[:n]
	p.rest = p.rest[n:]
	return out, nil
}

type partsDevice struct{ *Reference }

func (d partsDevice) Open(t Transport, ack bool) (Result, error) {
	return d.Reference.Open(&inParts{ServedTransport: t.(*ServedTransport)}, ack)
}

// Reading the feed in parts changes no outcome.
func TestFeedInPartsConformance(t *testing.T) {
	if runtime.GOOS == "js" {
		t.Skip("the WebAssembly device reads its feed in parts in cmd/vault-browser's TestWebConformance")
	}
	for _, name := range freshFailures(t, func(cfg Config) Device { return partsDevice{NewReference(cfg, NewMemoryStorage())} }) {
		t.Error(name)
	}
}

// A part that is lost or does not verify takes the parts before it along: nothing is shown and
// nothing kept, so the next open reads everything again.
func TestFeedPartFailureKeepsNothing(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c", "d"} {
		e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.push(e); err != nil {
			t.Fatal(err)
		}
	}
	served := func() *ServedTransport {
		s := w.honest(w.entries)
		s.Seen = w.noRecord()
		tr, err := NewServedTransport(s)
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	r := NewReference(w.config(editorUser), NewMemoryStorage())
	if _, err := r.Open(&inParts{ServedTransport: served(), fail: 3}, false); !errors.Is(err, errPart) || r.Kept != nil {
		t.Fatalf("a lost third part: %v, kept %v", err, r.Kept != nil)
	}
	changed := served()
	changed.Served.Feed = slices.Clone(changed.Served.Feed)
	op := *changed.Served.Feed[2].Op
	op.Signature = slices.Clone(op.Signature)
	op.Signature[40] ^= 1
	changed.Served.Feed[2].Op = &op
	if res, err := r.Open(&inParts{ServedTransport: changed}, false); err != nil || res.Shown != nil || r.Kept != nil {
		t.Fatalf("a changed third part: %+v, %v, kept %v", res, err, r.Kept != nil)
	}
	if res, err := r.Open(&inParts{ServedTransport: served()}, false); err != nil || res.Code != OK || r.Kept == nil || r.Kept.Cursor() != int64(len(w.entries)) {
		t.Fatalf("all parts: %+v, %v", res, err)
	}
}

// restarted answers a continuation with the first part of the whole feed, as the page does when the
// server reports a restore.
type restarted struct {
	*ServedTransport
	rest       []vault.FeedEntry
	part, fail int
}

const partSize = 4

func (p *restarted) FeedAfter(int64, []int64) ([]vault.FeedEntry, bool, error) {
	p.rest, p.part = p.Served.Feed, 0
	entries, err := p.MoreFeed()
	return entries, true, err
}

func (p *restarted) MoreFeed() ([]vault.FeedEntry, error) {
	if p.part++; p.part == p.fail {
		return nil, errPart
	}
	n := min(partSize, len(p.rest))
	out := p.rest[:n]
	p.rest = p.rest[n:]
	return out, nil
}

// A whole feed that comes in answer to a continuation counts only once every part of it was read,
// also when its first part continues what was kept.
func TestWholeAnswerIsReadToItsEnd(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(w.entries); i < 2*partSize+2; i++ {
		e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: fmt.Sprint("f", i)})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.push(e); err != nil {
			t.Fatal(err)
		}
	}
	all := w.entries
	changed := slices.Clone(all)
	op := *changed[partSize+2].Op
	op.Signature = slices.Clone(op.Signature)
	op.Signature[40] ^= 1
	changed[partSize+2].Op = &op
	for _, kept := range []int{1, partSize, 2 * partSize, len(all)} {
		for name, c := range map[string]struct {
			feed []vault.FeedEntry
			fail int
			code string
			err  error
		}{
			"all of it":      {all, 0, OK, nil},
			"a changed part": {changed, 0, Refused, nil},
			"a lost part":    {all, 2, "", errPart},
			"no last answer": {all, 4, "", errPart},
			"a part less":    {all[:partSize], 0, RolledBack, nil},
			"cut in a part":  {all[:partSize+2], 0, RolledBack, nil},
		} {
			served := w.honest(all)
			served.Seen = w.noRecord()
			tr, err := NewServedTransport(served)
			if err != nil {
				t.Fatal(err)
			}
			r := NewReference(w.config(editorUser), NewMemoryStorage())
			if res, err := r.Open(tr, false); err != nil || res.Code != OK {
				t.Fatalf("first open: %+v %v", res, err)
			}
			tr.Served.Feed = all[:kept]
			r.Kept = nil
			_, _, _ = r.open(tr)
			if r.Kept == nil || r.Kept.Cursor() != int64(kept) {
				t.Fatalf("%d entries are not kept", kept)
			}
			tr.Served.Feed = c.feed
			res, err := r.Open(&restarted{ServedTransport: tr, fail: c.fail}, false)
			if res.Code != c.code || !errors.Is(err, c.err) || (res.Shown != nil) != (c.code == OK) {
				t.Errorf("%d kept, %s: %+v, %v", kept, name, res, err)
			}
			if c.code == OK && r.Kept.Cursor() != int64(len(all)) || c.code != OK && r.Kept != nil && c.fail == 0 {
				t.Errorf("%d kept, %s: something is kept", kept, name)
			}
		}
	}
}

// swapped is KyDrive with the witness of its step, answering a continuation with after's return.
type swapped struct {
	*ServedTransport
	after func() ([]vault.FeedEntry, bool, error)
	asked int
}

func (s *swapped) FeedAfter(int64, []int64) ([]vault.FeedEntry, bool, error) {
	s.asked++
	return s.after()
}

// An answer that does not continue the kept feed is worth one read of the whole feed, whose
// outcome counts. What is kept after an open is what the next one may continue.
func TestKeptFeedIsReadWholeOnce(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c"} {
		e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.push(e); err != nil {
			t.Fatal(err)
		}
	}
	all := w.entries
	lost := errors.New("lost")
	for name, c := range map[string]struct {
		served []vault.FeedEntry
		after  func() ([]vault.FeedEntry, bool, error)
		code   string
		err    error
		whole  int
		kept   bool
	}{
		"nothing new":                      {all, func() ([]vault.FeedEntry, bool, error) { return all[len(all)-1:], false, nil }, OK, nil, 0, true},
		"no answer, the feed is there":     {all, func() ([]vault.FeedEntry, bool, error) { return nil, false, nil }, OK, nil, 1, true},
		"no answer, the feed is older":     {all[:len(all)-1], func() ([]vault.FeedEntry, bool, error) { return nil, false, nil }, RolledBack, nil, 1, false},
		"the page read it whole":           {all, func() ([]vault.FeedEntry, bool, error) { return all, true, nil }, OK, nil, 0, true},
		"the page read an older one whole": {all, func() ([]vault.FeedEntry, bool, error) { return all[:len(all)-1], true, nil }, RolledBack, nil, 0, false},
		"the request failed":               {all, func() ([]vault.FeedEntry, bool, error) { return nil, false, lost }, "", lost, 0, true},
	} {
		served := w.honest(all)
		served.Seen = w.noRecord()
		tr, err := NewServedTransport(served)
		if err != nil {
			t.Fatal(err)
		}
		r := NewReference(w.config(editorUser), NewMemoryStorage())
		if res, err := r.Open(tr, false); err != nil || res.Code != OK || r.Kept == nil {
			t.Fatalf("%s: first open %+v %v", name, res, err)
		}
		tr.Served.Feed, tr.WholeFeeds = c.served, 0
		s := &swapped{ServedTransport: tr, after: c.after}
		res, err := r.Open(s, false)
		if res.Code != c.code || !errors.Is(err, c.err) || tr.WholeFeeds != c.whole || s.asked != 1 || (r.Kept != nil) != c.kept {
			t.Errorf("%s: %s %v, %d whole reads, %d continued, kept %v", name, res.Code, err, tr.WholeFeeds, s.asked, r.Kept != nil)
		}
	}
	// Another device's write the witness has first: the feed is read again, from where it was.
	served := w.honest(all)
	served.Seen = w.noRecord()
	tr, err := NewServedTransport(served)
	if err != nil {
		t.Fatal(err)
	}
	tr.Served.Feed = renumber(all[:len(all)-1])
	r := NewReference(w.config(editorUser), NewMemoryStorage())
	if res, err := r.Open(tr, false); err != nil || res.Code != Behind || r.Kept == nil {
		t.Fatalf("behind: %+v %v", res, err)
	}
	tr.Served.Feed = all
	if res, err := r.Open(tr, false); err != nil || res.Code != OK || tr.WholeFeeds != 1 {
		t.Fatalf("after behind: %+v %v, %d whole reads", res, err, tr.WholeFeeds)
	}
}

// The suite covers the threat-model cases rows 6 and 7 of the build plan name.
func TestScenarioCoverage(t *testing.T) {
	names := map[string]bool{}
	for _, sc := range exported(t) {
		if names[sc.Name] {
			t.Errorf("duplicate scenario %s", sc.Name)
		}
		names[sc.Name] = true
		if sc.Spec == "" || len(sc.Steps) == 0 {
			t.Errorf("%s: no spec reference or steps", sc.Name)
		}
	}
	for _, want := range []string{
		"feed/tree-rollback", "feed/file-rollback", "feed/fork-at-pin", "feed/witness-ahead", "feed/missing-restart",
		"feed/first-open-record-unavailable", "feed/restart-covers-pin",
		"record/slot-past-the-feed", "record/replayed-older-entry", "record/forked-slot", "record/forked-record-pin",
		"record/gap-in-compacted-log", "record/intermediate-entry-drops-a-floor", "record/floor-drop-after-the-pin",
		"record/rollover-from-a-pin", "record/forged-rollover", "record/older-slot-is-published", "record/re-anchor-after-witness-restore",
		"publish/lost-put-response", "publish/three-412s", "publish/witness-stalled", "publish/412-another-device-saw-newer",
		"publish/unrecorded-head-never-pinned",
		"ack/another-device-still-asks", "ack/new-profile-asks-again",
		"restore/valid-notice", "restore/notice-reused-after-its-restart", "restore/notice-with-another-lost", "restore/notice-expired",
		"caps/64-epochs-ahead", "caps/65-epochs-ahead", "caps/lifetime-epoch-255", "caps/lifetime-epoch-256",
		"intent/delayed-commit", "intent/committed-before-cancel", "intent/expired-not-held", "intent/crash-before-save",
		"intent/crash-after-commit", "intent/crash-after-publish", "intent/cancelled-write-in-the-same-feed", "intent/own-write-not-yet-recorded", "intent/id-format",
		"cancelled/kept-for-the-vault-lifetime", "cancelled/record-at-another-position", "cancelled/past-the-cap-keeps-the-vault-held",
		"cancelled/damaged-zero-bytes",
		"publish/outage-with-the-recorded-head", "publish/joint-rollback-during-record-outage",
		"evidence/two-devices-refuse-a-cancelled-write", "evidence/two-devices-refuse-it-at-another-position",
		"evidence/cleared-profile-refuses", "evidence/kept-until-the-record-holds-it", "evidence/published-when-the-feed-is-refused", "evidence/past-the-cap-records-the-head-alone", "evidence/past-the-cap-keeps-the-vault-held", "evidence/412-another-device-cancelled-it", "ack/412-reveals-a-covered-floor",
		"evidence/refused-write-replayed-after-a-rewind", "evidence/control-rewound-replay-without-evidence",
		"record/intermediate-entry-drops-evidence", "intent/record-unavailable-waits",
		"vaults/a-257th-vault-never-opens", "vaults/the-256th-vault-opens", "vaults/a-recorded-vault-at-the-cap-keeps-working",
		"evidence/account-cap-survives-a-reseed", "full/without-the-reserve-no-device-opens", "full/reserve-spent-the-cancelling-device-stays-held",
		"evidence/pending-past-the-cap-holds-the-vault",
		"full/reserve-records-the-evidence-two-devices", "full/past-the-evidence-reserve-every-vault-is-held",
		"full/control-released-pin-records-the-evidence", "full/reads-check-a-fresh-record",
		"cancelled/held-vault-reads-check-the-feed-and-record",
		"evidence/held-at-the-cap-two-devices", "evidence/held-at-the-cap-cleared-profile",
		// KyIdentity #473 §7.6 (K7) and the record reset.
		"restore/pinned-past-T", "restore/pinned-before-T", "restore/unpinned-floor", "restore/unpinned-no-floor",
		"discard/pinned", "discard/unpinned-floor", "discard/unpinned-no-floor", "discard/another-key", "discard/gap-without-a-new-log",
		"generation/lower", "generation/jump-relaxes-nothing", "generation/jump-signs-with-the-served-generation",
		"generation/restore-older-after-newer", "reset/account-cap-recovers", "discard/start-cut-short-after-the-anchor", "record/rollover-cut-short-after-the-anchor", "reset/devices-put-their-cancellations-back", "reset/a-raced-start-keeps-the-cancellations", "generation/kept-after-a-refused-feed",
	} {
		if !names[want] {
			t.Errorf("missing scenario %s", want)
		}
	}
	// Every scenario that opens or restores also runs in the launch configuration (§4.2).
	for _, sc := range exported(t) {
		if !strings.HasPrefix(sc.Name, "launch/") && slices.ContainsFunc(sc.Steps, func(s Step) bool { return s.Action != ActionIntentID }) &&
			!names["launch/"+sc.Name] {
			t.Errorf("%s has no launch copy", sc.Name)
		}
		if strings.HasPrefix(sc.Name, "launch/") && (sc.Config.SeenWitnessKey != "" || sc.Second != nil && sc.Second.Config.SeenWitnessKey != "") {
			t.Errorf("%s is configured with a seen-heads witness", sc.Name)
		}
	}
}

// mutant wraps the reference device with one change a faulty client could make.
type mutant struct {
	*Reference
	open    func(Result) Result
	restore func(Result) Result
	refusal bool // poison storage after a refusal
}

func (m mutant) Open(t Transport, ack bool) (Result, error) {
	r, err := m.Reference.Open(t, ack)
	if m.open != nil {
		r = m.open(r)
	}
	if m.refusal && r.Code != OK {
		bad := vault.Head{Log: vault.Digest([]byte("poison")), Sequence: 99, Hash: vault.Digest([]byte("poison"))}
		data, _ := json.Marshal(bad)
		m.storage.Update(map[string][]byte{m.key("feed"): data}, nil)
	}
	return r, err
}

func (m mutant) Restore(t Transport) (Result, error) {
	r, err := m.Reference.Restore(t)
	if m.restore != nil {
		r = m.restore(r)
	}
	return r, err
}

func failures(scenarios []Scenario, device func(Config) Device) []string {
	var failed []string
	for _, sc := range scenarios {
		devices := []Device{device(sc.Config)}
		if sc.Second != nil {
			devices = append(devices, device(sc.Second.Config))
		}
		if Play(sc, devices...) != nil {
			failed = append(failed, sc.Name)
		}
	}
	return failed
}

// freshFailures is failures over every scenario, on fixtures at most a minute old when a scenario
// starts: under -race on a slow runner the whole suite can outlast a checkpoint's five minutes.
func freshFailures(t *testing.T, device func(Config) Device) (failed []string) {
	t.Helper()
	scenarios := exported(t)
	made := time.Now()
	for i := range scenarios {
		if time.Since(made) > time.Minute {
			scenarios = exported(t)
			made = time.Now()
		}
		failed = append(failed, failures(scenarios[i:i+1], device)...)
	}
	return failed
}

// Each check the suite exists for fails a scenario when a client drops it.
func TestSuiteCatchesMissingChecks(t *testing.T) {
	ref := func(f func(*Reference)) func(Config) Device {
		return func(cfg Config) Device {
			r := NewReference(cfg, NewMemoryStorage())
			f(r)
			return r
		}
	}
	wrap := func(m mutant) func(Config) Device {
		return func(cfg Config) Device {
			m.Reference = NewReference(cfg, NewMemoryStorage())
			return m
		}
	}
	// fresh reuses one export for up to a minute: generating every fixture per mutation is most
	// of this test's time under -race, and a checkpoint lives 5 minutes, so one under a minute
	// old cannot expire while a mutant runs.
	var cached []Scenario
	var made time.Time
	fresh := func() []Scenario {
		if cached == nil || time.Since(made) > time.Minute {
			made, cached = time.Now(), exported(t)
		}
		return cached
	}
	for name, c := range map[string]struct {
		device  func(Config) Device
		mustHit string
	}{
		"cancelled list":                   {ref(func(r *Reference) { r.skipCancelled = true }), "cancelled/kept-for-the-vault-lifetime"},
		"seen record":                      {ref(func(r *Reference) { r.skipRecord = true }), "record/slot-past-the-feed"},
		"seen record at launch":            {ref(func(r *Reference) { r.skipRecord = true }), "launch/record/slot-past-the-feed"},
		"record evidence":                  {ref(func(r *Reference) { r.skipEvidence = true }), "evidence/two-devices-refuse-a-cancelled-write"},
		"record evidence at launch":        {ref(func(r *Reference) { r.skipEvidence = true }), "launch/evidence/cleared-profile-refuses"},
		"evidence after a rewind":          {ref(func(r *Reference) { r.skipEvidence = true }), "evidence/refused-write-replayed-after-a-rewind"},
		"evidence after a rewind, launch":  {ref(func(r *Reference) { r.skipEvidence = true }), "launch/evidence/refused-write-replayed-after-a-rewind"},
		"evidence before the intent":       {ref(func(r *Reference) { r.skipEvidencePublish = true }), "evidence/two-devices-refuse-it-at-another-position"},
		"evidence on a refused feed":       {ref(func(r *Reference) { r.skipEvidencePublish = true }), "evidence/published-when-the-feed-is-refused"},
		"head alone past the cap":          {ref(func(r *Reference) { r.skipCapFallback = true }), "evidence/past-the-cap-records-the-head-alone"},
		"hold at the evidence cap":         {ref(func(r *Reference) { r.skipHold = true }), "evidence/held-at-the-cap-two-devices"},
		"hold at the cap, cleared, launch": {ref(func(r *Reference) { r.skipHold = true }), "launch/evidence/held-at-the-cap-cleared-profile"},
		"hold at the list cap":             {ref(func(r *Reference) { r.skipHold = true }), "cancelled/held-vault-reads-check-the-feed-and-record"},
		"record read at an equal pin":      {ref(func(r *Reference) { r.openOnEqualPin = true }), "launch/publish/outage-with-the-recorded-head"},
		"record read in a joint rollback":  {ref(func(r *Reference) { r.openOnEqualPin = true }), "publish/joint-rollback-during-record-outage"},
		"stop without the record":          {ref(func(r *Reference) { r.openOnEqualPin = true }), "intent/record-unavailable-waits"},
		"local pin":                        {ref(func(r *Reference) { r.skipPin = true }), "feed/floor-in-unreached-epoch"},
		"publish":                          {ref(func(r *Reference) { r.skipPublish = true }), "record/older-slot-is-published"},
		"cancellation in the same open":    {ref(func(r *Reference) { r.skipCancelRecheck = true }), "intent/cancelled-write-in-the-same-feed"},
		"acknowledgement":                  {ref(func(r *Reference) { r.skipAck = true }), "ack/another-device-still-asks"},
		"hold on a full record":            {ref(func(r *Reference) { r.skipFullHold = true }), "full/reserve-spent-the-cancelling-device-stays-held"},
		"reserve gate":                     {ref(func(r *Reference) { r.skipReserveGate = true }), "full/without-the-reserve-no-device-opens"},
		"reserve gate, launch":             {ref(func(r *Reference) { r.skipReserveGate = true }), "launch/full/without-the-reserve-no-device-opens"},
		"reduced after an anchor alone":    {ref(func(r *Reference) { r.skipAnchorReduced = true }), "feed/floor-after-anchor-only-is-reduced"},
		"exact first anchor, another key":  {ref(func(r *Reference) { r.anyAnchor = true }), "feed/first-open-witness-holds-another-keys-anchor"},
		"exact first anchor, another log":  {ref(func(r *Reference) { r.anyAnchor = true }), "feed/first-open-witness-holds-another-logs-anchor"},
		"exact first anchor, past it":      {ref(func(r *Reference) { r.anyAnchor = true }), "feed/first-open-witness-holds-past-the-anchor"},
		"exact new log anchor, past it":    {ref(func(r *Reference) { r.anyAnchor = true }), "discard/start-cut-short-witness-past-the-anchor"},
		"hold for pending evidence":        {ref(func(r *Reference) { r.skipPendingHold = true }), "evidence/pending-past-the-cap-holds-the-vault"},
		"reserve on a full record":         {ref(func(r *Reference) { r.skipReserve = true }), "full/reserve-records-the-evidence-two-devices"},
		"reserve on a full record, launch": {ref(func(r *Reference) { r.skipReserve = true }), "launch/full/reserve-records-the-evidence-two-devices"},
		"hold past the evidence reserve":   {ref(func(r *Reference) { r.skipReserveHold = true }), "full/past-the-evidence-reserve-every-vault-is-held"},
		"hold on a full record, launch":    {ref(func(r *Reference) { r.skipFullHold = true }), "launch/full/reads-check-a-fresh-record"},
		// KyIdentity #473 §7.5 (K1 to K4).
		"generation floor":                             {ref(func(r *Reference) { r.skipGenerationFloor = true }), "generation/lower"},
		"generation floor, launch":                     {ref(func(r *Reference) { r.skipGenerationFloor = true }), "launch/generation/lower"},
		"generation floor sent":                        {ref(func(r *Reference) { r.skipFloorHeader = true }), "launch/generation/lower"},
		"signs with the served generation":             {ref(func(r *Reference) { r.signWithFloor = true }), "generation/jump-signs-with-the-served-generation"},
		"pinned device never starts a log":             {ref(func(r *Reference) { r.startOnAnyGap = true }), "discard/pinned"},
		"pinned device, launch":                        {ref(func(r *Reference) { r.startOnAnyGap = true }), "launch/discard/pinned"},
		"a new log needs new_log_required":             {ref(func(r *Reference) { r.startOnAnyGap = true }), "launch/discard/gap-without-a-new-log"},
		"a new log only under a held key":              {ref(func(r *Reference) { r.startForAnyKey = true }), "discard/another-key"},
		"a start cut short after its anchor":           {ref(func(r *Reference) { r.skipAnchorOnly = true }), "launch/discard/start-cut-short-after-the-anchor"},
		"an anchor after a live log is no reset":       {ref(func(r *Reference) { r.anchorAfterLiveLog = true }), "launch/record/rollover-cut-short-after-the-anchor"},
		"cancellations put back after a reset":         {ref(func(r *Reference) { r.skipRestoreEvidence = true }), "reset/devices-put-their-cancellations-back"},
		"cancellations put back, launch":               {ref(func(r *Reference) { r.skipRestoreEvidence = true }), "launch/reset/devices-put-their-cancellations-back"},
		"a raced start keeps its evidence":             {ref(func(r *Reference) { r.startEvidenceOnce = true }), "reset/a-raced-start-keeps-the-cancellations"},
		"a raced start keeps its evidence, launch":     {ref(func(r *Reference) { r.startEvidenceOnce = true }), "launch/reset/a-raced-start-keeps-the-cancellations"},
		"the floor rises when a read verifies":         {ref(func(r *Reference) { r.floorAtEndOnly = true }), "generation/kept-after-a-refused-feed"},
		"the floor rises when a read verifies, launch": {ref(func(r *Reference) { r.floorAtEndOnly = true }), "launch/generation/kept-after-a-refused-feed"},
		"a started gap raises the floor":               {ref(func(r *Reference) { r.floorFromRecordOnly = true }), "discard/unanswered-start-keeps-the-generation"},
		"a started gap raises the floor, launch":       {ref(func(r *Reference) { r.floorFromRecordOnly = true }), "launch/discard/unanswered-start-keeps-the-generation"},
		"re-check keeps the floors":                    {ref(func(r *Reference) { r.recheckDropsFloors = true }), "restore/pinned-past-T"},
		"re-check keeps the floors, launch":            {ref(func(r *Reference) { r.recheckDropsFloors = true }), "launch/restore/pinned-past-T"},
		"shows what a full record lacks": {wrap(mutant{open: func(r Result) Result {
			if r.Code == RecordFull && r.Shown == nil {
				r.Code, r.Shown = OK, &vault.Head{}
			}
			return r
		}}), "full/reserve-spent-the-cancelling-device-stays-held"},
		"opens a vault past the cap": {wrap(mutant{open: func(r Result) Result {
			if r.Code == TooManyVaults {
				r.Code, r.Shown = OK, &vault.Head{}
			}
			return r
		}}), "launch/vaults/a-257th-vault-never-opens"},
		"restart signature": {wrap(mutant{restore: func(r Result) Result {
			if r.Restart != nil {
				r.Restart.Signature = slices.Clone(r.Restart.Signature)
				r.Restart.Signature[0] ^= 1
			}
			return r
		}}), "restore/valid-notice"},
		"no restart signature": {wrap(mutant{restore: func(r Result) Result {
			if r.Restart != nil {
				r.Restart.Signature = nil
			}
			return r
		}}), "caps/64-epochs-ahead"},
		"shows an unrecorded head": {wrap(mutant{open: func(r Result) Result {
			if r.Code == Unrecorded {
				r.Code, r.Shown = OK, &vault.Head{}
			}
			return r
		}}), "publish/kyidentity-down"},
		"poisons storage on a refusal": {wrap(mutant{refusal: true}), "feed/fork-at-pin"},
	} {
		// The named scenario from fresh fixtures: the reference passes it, the mutant fails it,
		// so an expired checkpoint can never make a mutant look caught.
		scenarios := fresh()
		i := slices.IndexFunc(scenarios, func(sc Scenario) bool { return sc.Name == c.mustHit })
		if i < 0 {
			t.Fatalf("no scenario %s", c.mustHit)
		}
		one := scenarios[i : i+1]
		if failed := failures(one, func(cfg Config) Device { return NewReference(cfg, NewMemoryStorage()) }); len(failed) != 0 {
			t.Fatalf("%s: the reference fails %s", name, c.mustHit)
		}
		if failed := failures(one, c.device); len(failed) == 0 {
			t.Errorf("a client without the %s check passes %s", name, c.mustHit)
		}
	}
}

// A device that stores nothing between starts fails: the suite reads state back through the
// adapter's storage.
func TestSuiteCatchesLostStorage(t *testing.T) {
	scenarios := exported(t)
	if failed := failures(scenarios, func(cfg Config) Device { return NewReference(cfg, NewMemoryStorage()) }); len(failed) != 0 {
		t.Fatalf("the reference fails %v", failed)
	}
	if len(failures(scenarios, func(cfg Config) Device { return forgetful{NewReference(cfg, NewMemoryStorage())} })) == 0 {
		t.Error("a device that forgets its storage passes the suite")
	}
}

type forgetful struct{ *Reference }

func (f forgetful) Seed(State) error { return nil }

// A device holding a record pin, or none, opens nothing while the record is unavailable, not
// even the head it recorded before (§4.4: no equal-pin exception).
func TestPinnedSeenRecordUnavailable(t *testing.T) {
	var picked []Scenario
	for _, sc := range exported(t) {
		switch sc.Name {
		case "feed/first-open-record-unavailable", "publish/unrecorded-head-never-pinned", "publish/outage-with-the-recorded-head",
			"publish/outage-without-a-floor", "restore/record-unavailable":
			picked = append(picked, sc)
		}
	}
	if len(picked) != 5 {
		t.Fatalf("%d unavailable-record scenarios", len(picked))
	}
	for _, sc := range picked {
		for _, step := range sc.Steps {
			if step.Served.Seen == nil && (step.Want.Code != Unrecorded || step.Want.Shown != nil) {
				t.Errorf("%s: a step without the record wants %+v", sc.Name, step.Want)
			}
		}
	}
	if len(picked) != 5 {
		t.Fatalf("%d unavailable-record scenarios", len(picked))
	}
	Run(t, picked, reference)
}

// The test-only signer encodes exactly as the writer does: an entry it forges with the
// writer's rules verifies, so its refused entries are refused for the rule they break.
func TestForgeMatchesWriter(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	slot := w.slot(vault.Head{Log: vault.FeedLog(w.mlog(), 0), Sequence: 2, Hash: vault.Digest([]byte("h"))}, 0, "")
	items := []vaultclient.SeenEvidence{{Vault: slot.Vault, Kind: vaultclient.EvidenceHead, Digest: digest("h")},
		{Vault: slot.Vault, Kind: vaultclient.EvidenceRecord, Digest: digest("r")}}
	c, err := w.newRecordWith([]vaultclient.SeenSlot{slot}, items, false)
	if err != nil {
		t.Fatal(err)
	}
	e := c.entryAfter([]vaultclient.SeenSlot{slot})
	e.Evidence = c.rec.Entry.Evidence
	if err := c.forge(e, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.add(); err != nil {
		t.Fatalf("a forged entry that keeps the rules does not verify: %v", err)
	}
	e = c.entryAfter(nil)
	e.Device = uuid.NewString()
	if err := c.forge(e, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.add(); err == nil {
		t.Fatal("a forged entry that drops a floor verifies")
	}
}

// Intent IDs older than the time format, or without one, are refused by the format check.
func TestIntentIDFormat(t *testing.T) {
	now := time.UnixMilli(0x0123456789ab)
	id, err := NewReference(Config{}, NewMemoryStorage()).NewIntentID(now)
	if err != nil || checkIntentID(id, now.UnixMilli()) != nil || !strings.HasPrefix(id, "0123456789ab") {
		t.Fatalf("id %q: %v", id, err)
	}
	for _, bad := range []string{strings.Repeat("0", 32), "0123456789AB" + id[12:], id[:31], "0123456789ab00000000000000000000"} {
		if checkIntentID(bad, now.UnixMilli()) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// The web client's read-only message after a vault's cap (TOO_MANY, RESEED_ONCE) says how many
// refused writes the account has left after one reseed: the items left past one full vault, two
// per refused write. A second vault can never reach its own cap, so the reseed works once.
func TestWebClientReseedCaveatMatchesTheCaps(t *testing.T) {
	source, err := os.ReadFile("../../../web/src/vault/client.ts")
	if err != nil {
		t.Fatal(err)
	}
	left := (vaultclient.MaxSeenEvidence - vaultclient.MaxSeenVaultEvidence) / 2
	if 2*vaultclient.MaxSeenVaultEvidence <= vaultclient.MaxSeenEvidence || !strings.Contains(string(source), "works only once per account: afterwards all its workspaces share about "+strconv.Itoa(left)+" more cancelled changes") {
		t.Errorf("client.ts's reseed caveat does not match the caps (%d left after one full vault)", left)
	}
}

// The web client (web/src/vault/client.ts settle) shows each outcome of an open by its code:
// every code an open can give is named there, except Refused, its default message.
func TestWebClientHandlesEveryOpenCode(t *testing.T) {
	source, err := os.ReadFile("../../../web/src/vault/client.ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{OK, RolledBack, Forked, Behind, CancelledSaved, CancelledDamaged, TooManyCancelled,
		AccountTooManyCancelled, TooManyVaults, RecordFull, IntentDamaged, SeenRefused, SeenBehind, Clock, Unrecorded, AckRequired, VaultHeld, PastHold} {
		if !strings.Contains(string(source), "'"+code+"'") && !strings.Contains(string(source), "  "+code+": ") {
			t.Errorf("client.ts does not handle the %q outcome", code)
		}
	}
}

// An acknowledgement opens only the restart the user was shown (§5.2): the hash of another,
// such as one a server swapped in after the prompt, still asks and stores nothing.
func TestAcknowledgementIsForTheRestartShown(t *testing.T) {
	checked := 0
	for _, sc := range exported(t) {
		// The first acknowledged open, after opens that only asked (and stored nothing).
		i := slices.IndexFunc(sc.Steps, func(s Step) bool { return s.Action != ActionOpen || s.Want.Code != AckRequired })
		if i < 0 {
			continue
		}
		step := sc.Steps[i]
		if step.Action != ActionOpen || !step.Acknowledge || step.Want.Code != OK {
			continue
		}
		d := NewReference(sc.Config, NewMemoryStorage())
		if err := d.Seed(sc.Stored); err != nil {
			t.Fatal(err)
		}
		open := func(acks []string) Result {
			tr, err := NewServedTransport(step.Served)
			if err != nil {
				t.Fatal(err)
			}
			got, err := d.OpenAcknowledging(tr, acks)
			if err != nil {
				t.Fatalf("%s: %v", sc.Name, err)
			}
			return got
		}
		other := strings.Repeat("0", 64)
		asked := open([]string{other})
		if asked.Code != AckRequired {
			continue // nothing for this device to acknowledge here
		}
		checked++
		after, err := d.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if asked.Ack == other || asked.Shown != nil || sameState(sc.Stored, after) != nil {
			t.Errorf("%s: another restart's acknowledgement changed something: %+v", sc.Name, asked)
		}
		if got := open([]string{asked.Ack}); got.Code != OK || !sameHead(got.Shown, step.Want.Shown) {
			t.Errorf("%s: the restart shown, acknowledged, gave %+v", sc.Name, got)
		}
	}
	if checked == 0 {
		t.Fatal("no scenario asks for an acknowledgement")
	}
}

// A read-only device refuses whatever an ordinary one refuses for what the servers serve, shows
// the same head otherwise, and sends and pins nothing. It plays every open of every scenario
// beside the ordinary device, from the state that device had.
func TestReadOnlyDevice(t *testing.T) {
	// What an ordinary open answers only because it cannot write its record or settle a write.
	writing := []string{Unrecorded, RecordFull, TooManyVaults, TooManyCancelled, AccountTooManyCancelled}
	shown, refusals, unrecorded := 0, map[string]bool{}, 0
	for _, sc := range exported(t) {
		configs, stored := []Config{sc.Config}, []State{sc.Stored}
		if sc.Second != nil {
			configs, stored = append(configs, sc.Second.Config), append(stored, sc.Second.Stored)
		}
		var ordinary []*Reference
		for i, cfg := range configs {
			d := NewReference(cfg, NewMemoryStorage())
			if err := d.Seed(stored[i]); err != nil {
				t.Fatal(err)
			}
			ordinary = append(ordinary, d)
		}
		var last *ServedTransport // the last step that served a record
		for i, step := range sc.Steps {
			serve := func() *ServedTransport {
				tr, err := NewServedTransport(step.Served)
				if err == nil && step.Served.Seen != nil && step.Served.Seen.FromPrevious {
					err = tr.continueFrom(last)
				}
				if err != nil {
					t.Fatal(err)
				}
				return tr
			}
			before, err := ordinary[step.Device].Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			tr, rt := serve(), serve()
			want, err := Do(ordinary[step.Device], step, tr)
			if err != nil {
				t.Fatalf("%s step %d: %v", sc.Name, i+1, err)
			}
			if step.Served.Seen != nil {
				last = tr
			}
			// An entry another device adds during the open is seen only by a device that writes.
			if step.Action != ActionOpen || step.Served.Seen != nil && len(step.Served.Seen.Concurrent) > 0 {
				continue
			}
			cfg := configs[step.Device]
			cfg.ReadOnly = true
			reader := NewReference(cfg, NewMemoryStorage())
			if err := reader.Seed(before); err != nil {
				t.Fatal(err)
			}
			got, err := reader.Open(rt, step.Acknowledge)
			if err != nil {
				t.Fatalf("%s step %d: %v", sc.Name, i+1, err)
			}
			after, err := reader.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if rt.Appended != 0 || len(rt.Reserved) != 0 || len(rt.Cancels) != 0 {
				t.Errorf("%s step %d: a read-only device sent %d appends, claims %v and cancels %v", sc.Name, i+1, rt.Appended, rt.Reserved, rt.Cancels)
			}
			before.SeenGeneration, before.Acks = after.SeenGeneration, after.Acks
			if err := sameState(before, after); err != nil {
				t.Errorf("%s step %d: a read-only device stored something: %v", sc.Name, i+1, err)
			}
			switch {
			case want.Shown != nil:
				shown++
				if !sameHead(got.Shown, want.Shown) || got.Reduced != want.Reduced || !got.Held {
					t.Errorf("%s step %d: shows %+v (%s), an ordinary device %+v (%s)", sc.Name, i+1, got.Shown, got.Code, want.Shown, want.Code)
				}
				if got.NotRecorded {
					unrecorded++
				}
			case want.Code == CancelledSaved && got.Shown != nil && len(before.Intents) > 0:
				// Learned only by asking the server to cancel, which a read-only device does not.
			case slices.Contains(writing, want.Code):
			default:
				refusals[want.Code] = true
				if got.Code != want.Code || got.Shown != nil || got.Ack != want.Ack {
					t.Errorf("%s step %d: %q showing %+v, an ordinary device answers %q", sc.Name, i+1, got.Code, got.Shown, want.Code)
				}
			}
			if _, err := reader.Restore(rt); err == nil {
				t.Fatal("a read-only device signed a restart")
			}
		}
	}
	for _, code := range []string{Forked, RolledBack, Behind, CancelledSaved, PastHold, SeenRefused, SeenBehind, ReserveMissing, AckRequired, CancelledDamaged} {
		if !refusals[code] {
			t.Errorf("no scenario checked a read-only device's %q", code)
		}
	}
	if shown == 0 || unrecorded == 0 {
		t.Errorf("%d opens shown, %d of them not recorded", shown, unrecorded)
	}
}

// Usage is the check a client makes before it creates a vault: a record holding MaxSeenVaults
// other vaults refuses (the new vault could never open), one under it or holding the vault does
// not, and a record that cannot be read refuses as an open would. It stores nothing.
func TestUsageBeforeCreatingAVault(t *testing.T) {
	g, err := newGenerator(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	record := func(slots []vaultclient.SeenSlot) *SeenServed {
		c, err := g.newRecord(slots, false)
		if err != nil {
			t.Fatal(err)
		}
		return c.served()
	}
	const otherKey = "the account's record under another key"
	for _, c := range []struct {
		name   string
		seen   *SeenServed
		code   string
		vaults int
	}{
		{"full", record(g.otherSlots(vaultclient.MaxSeenVaults)), TooManyVaults, vaultclient.MaxSeenVaults},
		{"one under", record(g.otherSlots(vaultclient.MaxSeenVaults - 1)), OK, vaultclient.MaxSeenVaults - 1},
		{"full with this vault", record(append(g.otherSlots(vaultclient.MaxSeenVaults-1), g.slot(g.b, 0, ""))), OK, vaultclient.MaxSeenVaults},
		{"no record", g.noRecord(), OK, 0},
		{"unavailable", nil, Unrecorded, 0},
		// KyDrive was restored to before the account had a key, so a fresh browser made another one.
		{otherKey, record(g.otherSlots(1)), SeenRefused, 0},
	} {
		for _, launch := range []bool{false, true} {
			cfg := g.config(editorUser)
			if launch {
				cfg.SeenWitnessKey = ""
			}
			tr, err := NewServedTransport(withSeen(g.honest(nil), c.seen))
			if err != nil {
				t.Fatal(err)
			}
			storage := NewMemoryStorage()
			if c.name == otherKey {
				cfg.Identity = g.secrets(managerUser)
			}
			u, err := NewReference(cfg, storage).Usage(tr)
			if err != nil || u.Code != c.code || u.Vaults != c.vaults || u.Limits.MaxVaults != vaultclient.MaxSeenVaults {
				t.Errorf("%s (launch %v): %+v, %v", c.name, launch, u, err)
			}
			if keys, _ := storage.Keys(""); len(keys) != 0 || tr.Appended != 0 {
				t.Errorf("%s: usage stored %v or appended %d", c.name, keys, tr.Appended)
			}
		}
	}
}

// The cap scenarios' records reach the true maxima: evidence items are sorted and compacted when
// an entry is written, so items that collapsed would leave the caps and the largest buckets
// untested.
func TestCapRecordsReachTheirMaxima(t *testing.T) {
	g, err := newGenerator(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	vaultID, other := g.vaultID(), uuid.NewString()
	items := append(evidenceFor(vaultID, vaultclient.MaxSeenVaultEvidence), evidenceFor(other, vaultclient.MaxSeenEvidence-vaultclient.MaxSeenVaultEvidence)...)
	slots := append(g.otherSlots(vaultclient.MaxSeenVaults-1), g.slot(g.b, 0, ""))
	rec, err := g.newRecordWith(slots, items, false)
	if err != nil {
		t.Fatal(err)
	}
	if n, v := len(rec.rec.Entry.Evidence), len(rec.rec.Evidence(vaultID)); n != vaultclient.MaxSeenEvidence || v != vaultclient.MaxSeenVaultEvidence {
		t.Fatalf("the record holds %d items, %d for the vault; want %d and %d", n, v, vaultclient.MaxSeenEvidence, vaultclient.MaxSeenVaultEvidence)
	}
	sc, err := g.largestRecord()
	if err != nil {
		t.Fatal(err)
	}
	logs := sc.Steps[0].Served.Seen.Logs
	id, err := sc.Config.Identity.Identity()
	if err != nil {
		t.Fatal(err)
	}
	largest, err := vaultclient.VerifySeen(vaultclient.SeenRead{Org: sc.Config.Org, User: sc.Config.User, Identities: []*vaultclient.Identity{id},
		Pin: sc.Stored.SeenPin, Logs: logs, Launch: true}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if s, n, v := len(largest.Entry.Slots), len(largest.Entry.Evidence), len(largest.Evidence(vaultID)); s != vaultclient.MaxSeenVaults ||
		n != vaultclient.MaxSeenEvidence || v != vaultclient.MaxSeenVaultEvidence {
		t.Fatalf("%s holds %d slots and %d items, %d for the vault", LargestRecordScenario, s, n, v)
	}
	cancelled, err := vaultclient.DecodeCancelled(vaultID, []byte(*sc.Stored.Cancelled), sc.Stored.CancelledRecorded)
	if err != nil {
		t.Fatal(err)
	}
	distinct := map[vault.Head]bool{}
	for _, w := range cancelled.Writes {
		distinct[w.Head] = true
	}
	if len(distinct) != vaultclient.MaxCancelled {
		t.Fatalf("the full list holds %d distinct writes, want %d", len(distinct), vaultclient.MaxCancelled)
	}
}

// The evidence tier adds the evidence alone, every slot unchanged. The hold tier is claimed only
// after the evidence tier was refused, and its entry holds every vault of the account, moving no
// head but the cancelling vault's, to the head the device verified. Both tiers fit KyIdentity's
// reserve with room to spare at the largest buckets.
func TestReserveTiers(t *testing.T) {
	scenarios := exported(t)
	first := func(name string) (Scenario, *ServedTransport, Result) {
		t.Helper()
		i := slices.IndexFunc(scenarios, func(sc Scenario) bool { return sc.Name == name })
		if i < 0 {
			t.Fatalf("no scenario %s", name)
		}
		sc := scenarios[i]
		moved := *sc.Steps[0].Want.Shown // the head the device verifies
		d := NewReference(sc.Config, NewMemoryStorage())
		if err := d.Seed(sc.Stored); err != nil {
			t.Fatal(err)
		}
		before, err := NewServedTransport(sc.Steps[0].Served)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := NewServedTransport(sc.Steps[0].Served)
		if err != nil {
			t.Fatal(err)
		}
		got, err := d.Open(tr, false)
		if err != nil {
			t.Fatal(err)
		}
		was, err := before.HeadEntry(sc.Config)
		if err != nil || was == nil {
			t.Fatalf("%s: the served record does not verify: %v", name, err)
		}
		now, err := tr.HeadEntry(sc.Config)
		if err != nil || now == nil {
			t.Fatalf("%s: the record after the step does not verify: %v", name, err)
		}
		// No reserve append moves a head but the cancelling vault's, to moved.
		for _, s := range was.Entry.Slots {
			n, ok := now.Slot(s.Vault)
			if s.Vault == sc.Config.Invite.Vault {
				s.Feed = moved
			}
			if !ok || n.Feed != s.Feed || n.Membership != s.Membership || n.Epoch != s.Epoch || n.Via != s.Via {
				t.Errorf("%s: vault %s moved from %+v to %+v", name, s.Vault, s, n)
			}
		}
		if len(now.Entry.Slots) != len(was.Entry.Slots) {
			t.Errorf("%s: %d slots, want %d", name, len(now.Entry.Slots), len(was.Entry.Slots))
		}
		return sc, tr, got
	}

	sc, tr, _ := first("full/reserve-records-the-evidence-two-devices")
	rec, _ := tr.HeadEntry(sc.Config)
	if !slices.Equal(tr.Reserved, []string{ReserveEvidence}) || slices.ContainsFunc(rec.Entry.Slots, func(s vaultclient.SeenSlot) bool { return s.Held }) ||
		len(rec.Evidence(sc.Config.Invite.Vault)) == 0 {
		t.Errorf("the evidence tier: claims %v, record %+v", tr.Reserved, rec.Entry)
	}

	sc, tr, got := first("full/past-the-evidence-reserve-every-vault-is-held")
	rec, _ = tr.HeadEntry(sc.Config)
	if !slices.Equal(tr.Reserved, []string{ReserveHold}) || len(rec.Entry.Slots) < 2 || !everyVaultHeld(rec) || len(rec.Entry.Evidence) != 0 {
		t.Errorf("the hold tier: claims %v, record %+v", tr.Reserved, rec.Entry)
	}
	if was, _ := (func() (*vaultclient.SeenRecord, error) {
		b, err := NewServedTransport(sc.Steps[0].Served)
		if err != nil {
			return nil, err
		}
		return b.HeadEntry(sc.Config)
	})(); was == nil || slices.ContainsFunc(was.Entry.Slots, func(s vaultclient.SeenSlot) bool { return s.Feed == *got.Shown }) {
		t.Error("the hold scenario's record already holds the head the device verified, so the hold moves nothing")
	}
	if got.Code != VaultHeld || tr.Retained() <= tr.Served.Seen.Quota.Bytes+tr.Served.Seen.Quota.Reserve {
		t.Errorf("the hold entry did not need the hold tier: %s, %d retained", got.Code, tr.Retained())
	}

	// The tiers' sizes against the largest entry, counted as KyIdentity counts it.
	largest := int64(455_752)
	if SeenReserveBytes/largest < 9 || SeenHoldReserveBytes < 2*largest || SeenHoldReserveBytes < 2*(2<<20+5000) {
		t.Errorf("reserve %d and hold reserve %d do not fit the entries they are for", SeenReserveBytes, SeenHoldReserveBytes)
	}
}

// With no record, the witness's checkpoint of the first log must be that log's: another log's
// anchor served in its place is refused, and nothing is appended.
func TestFirstOpenRefusesAnotherLogsCheckpoint(t *testing.T) {
	g, err := newGenerator(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	log1 := vaultclient.SeenLog(g.org, editorUser, g.edID.PublicKey().Fingerprint(), 1)
	seen := g.noRecord()
	seen.Witness = []vault.Head{{Log: log1, Sequence: 1, Hash: log1}}
	tr, err := NewServedTransport(withSeen(g.honest(g.full), seen))
	if err != nil {
		t.Fatal(err)
	}
	got, err := NewReference(g.config(editorUser), NewMemoryStorage()).Open(otherLog{tr, log1}, false)
	if err != nil || got.Code != SeenRefused || tr.Appended != 0 {
		t.Errorf("another log's checkpoint: %+v, %v, %d appended", got, err, tr.Appended)
	}
}

// otherLog answers every seen-heads checkpoint with log's.
type otherLog struct {
	*ServedTransport
	log string
}

func (o otherLog) SeenCheckpoint(string) (vault.Checkpoint, bool, bool, error) {
	return o.ServedTransport.SeenCheckpoint(o.log)
}

// datedSeen dates the seen-heads witness's checkpoints ahead of this device's clock.
type datedSeen struct {
	*ServedTransport
	key   *hybridsig.PrivateKey
	ahead time.Duration
}

func (d datedSeen) SeenCheckpoint(log string) (vault.Checkpoint, bool, bool, error) {
	cp, known, available, err := d.ServedTransport.SeenCheckpoint(log)
	if err == nil && known {
		cp, err = vault.SignCheckpoint(d.key, cp.Head, time.Now().Add(d.ahead), cp.RestoredMS)
	}
	return cp, known, available, err
}

// The record's witness is dated by the same rule as the vault's (spec 2026-12-11 §4.3), with a
// record and with its anchor alone: a little off opens, further off is the clock, and an answer
// older than one the caller already accepted is refused. Nothing is shown or written then.
func TestSeenWitnessDates(t *testing.T) {
	t.Parallel()
	g, err := newGenerator(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	log0 := vaultclient.SeenLog(g.org, editorUser, g.edID.PublicKey().Fingerprint(), 0)
	anchor := g.noRecord()
	anchor.Witness = []vault.Head{{Log: log0, Sequence: 1, Hash: log0}}
	now := time.Now().UnixMilli()
	for name, tc := range map[string]struct {
		ahead     time.Duration
		witnessed int64
		want      string
	}{
		"2 s slow":                {ahead: 2 * time.Second, want: OK},
		"90 s slow":               {ahead: 90 * time.Second, want: OK},
		"3 minutes slow":          {ahead: 3 * time.Minute, want: Clock},
		"3 minutes slow, later":   {ahead: 3 * time.Minute, witnessed: now, want: Clock},
		"4 minutes fast":          {ahead: -4 * time.Minute, want: OK},
		"6 minutes fast":          {ahead: -6 * time.Minute, want: Clock},
		"an answer 6 minutes old": {ahead: -6 * time.Minute, witnessed: now, want: SeenRefused},
	} {
		tr, err := NewServedTransport(withSeen(g.honest(g.full), anchor))
		if err != nil {
			t.Fatal(err)
		}
		dev, served := NewReference(g.config(editorUser), NewMemoryStorage()), datedSeen{tr, g.seen, 0}
		// With the anchor alone, then with the record that the first open wrote.
		for _, step := range []string{"anchor", "record"} {
			served.ahead, dev.Witnessed = tc.ahead, tc.witnessed
			appended := tr.Appended
			got, err := dev.Open(served, false)
			if err != nil || got.Code != tc.want || tc.want != OK && (got.Shown != nil || tr.Appended != appended) {
				t.Errorf("%s, %s: %+v, %v, %d appended", name, step, got, err, tr.Appended-appended)
			}
			if tc.want == OK {
				continue
			}
			served.ahead, dev.Witnessed = 0, 0
			if got, err := dev.Open(served, false); err != nil || got.Code != OK {
				t.Errorf("%s, %s, once the clock is right: %+v, %v", name, step, got, err)
			}
		}
		if tr.Appended == 0 {
			t.Errorf("%s: no record was written", name)
		}
	}
}

// The newest date a device accepted counts from every witness, never goes down, is known to the
// session of the next open, and is kept when the open is refused.
func TestWitnessedAcrossOpens(t *testing.T) {
	t.Parallel()
	g, err := newGenerator(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	log0 := vaultclient.SeenLog(g.org, editorUser, g.edID.PublicKey().Fingerprint(), 0)
	anchor := g.noRecord()
	anchor.Witness = []vault.Head{{Log: log0, Sequence: 1, Hash: log0}}
	tr, err := NewServedTransport(withSeen(g.honest(g.full), anchor))
	if err != nil {
		t.Fatal(err)
	}
	dev := NewReference(g.config(editorUser), NewMemoryStorage())
	// The seen-heads witness is a minute and a half ahead of the vault's, first with the anchor
	// alone, then with the record.
	for _, step := range []string{"anchor", "record"} {
		dev.Witnessed = 0
		start := time.Now()
		res, err := dev.Open(datedSeen{tr, g.seen, 90 * time.Second}, false)
		if err != nil || res.Code != OK {
			t.Fatalf("%s: %+v %v", step, res, err)
		}
		if dev.Witnessed < start.Add(90*time.Second).UnixMilli() {
			t.Errorf("%s: the seen-heads witness's date is not counted: %d", step, dev.Witnessed)
		}
	}
	newest := dev.Witnessed
	res, err := dev.Open(tr, false)
	if err != nil || res.Code != OK || dev.Witnessed < newest || res.Session.Witnessed() < newest {
		t.Errorf("a later open: %+v, %v, %d, want at least %d", res, err, dev.Witnessed, newest)
	}
	// A refused open: the membership checkpoint was accepted, the feed is another device's future.
	older, err := NewServedTransport(withSeen(g.served(g.short, g.witnessed(g.full, nil)), g.noRecord()))
	if err != nil {
		t.Fatal(err)
	}
	fresh := NewReference(g.config(editorUser), NewMemoryStorage())
	if res, err := fresh.Open(older, false); err != nil || res.Shown != nil || fresh.Witnessed == 0 {
		t.Errorf("refused open: %+v, %v, %d", res, err, fresh.Witnessed)
	}
}

// datedFeed dates the vault witness's checkpoint of one log ahead of this device's clock.
type datedFeed struct {
	*ServedTransport
	key   *hybridsig.PrivateKey
	log   string
	ahead time.Duration
	asked *int
}

func (d datedFeed) Checkpoint(log string) (vault.Checkpoint, bool, error) {
	cp, ok, err := d.ServedTransport.Checkpoint(log)
	if err == nil && ok && log == d.log {
		*d.asked++
		cp, err = vault.SignCheckpoint(d.key, cp.Head, time.Now().Add(d.ahead), cp.RestoredMS)
	}
	return cp, ok, err
}

// The feed's checkpoints are asked for after the records were read: their dates count as well, for
// an open and for a restore.
func TestWitnessedOfTheFeedCounts(t *testing.T) {
	t.Parallel()
	g, err := newGenerator(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		served Served
		user   string
		log    string
		do     func(*Reference, Transport) (Result, error)
	}{
		"open": {withSeen(g.honest(g.covered), g.noRecord()), editorUser, g.p.Log,
			func(r *Reference, t Transport) (Result, error) { return r.Open(t, false) }},
		"restore": {withSeen(g.served(g.restored, g.witnessed(g.full, nil)), g.noRecord()), managerUser, g.p.Log,
			func(r *Reference, t Transport) (Result, error) { return r.Restore(t) }},
	} {
		tr, err := NewServedTransport(tc.served)
		if err != nil {
			t.Fatal(err)
		}
		asked, start := 0, time.Now()
		dev := NewReference(g.config(tc.user), NewMemoryStorage())
		res, err := tc.do(dev, datedFeed{tr, g.witness, tc.log, 90 * time.Second, &asked})
		if err != nil || res.Code != OK || asked == 0 {
			t.Fatalf("%s: %+v, %v, asked %d times", name, res, err, asked)
		}
		if dev.Witnessed < start.Add(90*time.Second).UnixMilli() {
			t.Errorf("%s: the feed's date is not counted: %d", name, dev.Witnessed)
		}
	}
}

// keptAt is a device that read entries whole and keeps them, and the transport it read them from.
func keptAt(t *testing.T, w *world, entries []vault.FeedEntry) (*Reference, *ServedTransport) {
	t.Helper()
	served := w.honest(entries)
	served.Seen = w.noRecord()
	tr, err := NewServedTransport(served)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReference(w.config(editorUser), NewMemoryStorage())
	if res, err := r.Open(tr, false); err != nil || res.Code != OK || r.Kept == nil {
		t.Fatalf("first open %+v %v", res, err)
	}
	return r, tr
}

// A server that changes an entry before the last one a device kept, and nothing else: the device
// goes on showing, and signs over, exactly what it verified, and the next read of the whole feed
// refuses the change, on this device or another.
func TestKeptFeedShowsOnlyWhatItVerified(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	folder := uuid.NewString()
	for _, id := range []string{folder, uuid.NewString()} {
		e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: id, Name: id})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.push(e); err != nil {
			t.Fatal(err)
		}
	}
	r, tr := keptAt(t, w, w.entries)
	op := *w.entries[0].Op
	op.File = uuid.NewString()
	changed := slices.Clone(w.entries)
	changed[0].Op = &op
	tr.Served.Feed, tr.WholeFeeds = changed, 0
	res, err := r.Open(tr, false)
	if err != nil || res.Code != OK || tr.WholeFeeds != 0 {
		t.Fatalf("%+v %v, %d whole reads", res, err, tr.WholeFeeds)
	}
	if _, ok := res.Tree.Item(folder); !ok {
		t.Error("the folder it verified is gone")
	}
	if _, ok := res.Tree.Item(op.File); ok {
		t.Error("it shows the changed entry")
	}
	if head, err := res.Session.FeedHead(res.Tree); err != nil || head != w.headOf(w.entries) {
		t.Errorf("it would sign over %+v, %v", head, err)
	}
	r.Kept = nil // this device after a reload
	for name, r := range map[string]*Reference{"after a reload": r, "another device": NewReference(w.config(editorUser), NewMemoryStorage())} {
		if res, err := r.Open(tr, false); err != nil || res.Shown != nil {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
}

// After a restore the last entry a device kept can stand at its place again, in the next epoch:
// the answer continues what it kept, and only the whole feed shows the restart it has to ask about.
func TestKeptFeedAsksAfterARestoreThatEndsAlike(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	var all []vault.FeedEntry
	for range 3 { // first versions of three files: none depends on another
		e, err := w.version(uuid.NewString(), 1)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, e)
	}
	all = renumber(all)
	r, tr := keptAt(t, w, all)
	lost := w.headOf(all)
	restart, err := w.restart(all[:1], lost, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	restored := renumber([]vault.FeedEntry{all[0], restart, all[2]})
	served := w.served(restored, map[int64]vault.Head{0: lost, 1: w.heads(restored)[1]})
	tr.Served.Feed, tr.Served.Checkpoints, tr.WholeFeeds = served.Feed, served.Checkpoints, 0
	res, err := r.Open(tr, false)
	if err != nil || res.Code != AckRequired || res.Ack != restartLink(w.mlog(), *restart.Restart) || tr.WholeFeeds != 1 || r.Kept != nil {
		t.Fatalf("%+v %v, %d whole reads, kept %v", res, err, tr.WholeFeeds, r.Kept != nil)
	}
	if res, err := r.Open(tr, true); err != nil || res.Code != OK || *res.Shown != w.heads(restored)[1] {
		t.Fatalf("accepted: %+v %v", res, err)
	}
}

type noPut struct{ *ServedTransport }

func (noPut) PutSeen(vaultclient.SeenWrite, int64, string) (string, error) { return "", errPart }

// A write refused and saved all the same is named by the open that ends, not lost to one that stores
// the next refusal and stops.
func TestLateWriteOutlivesAnOpenThatStops(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	w.placed = true
	refused := func(name string) (vault.FeedEntry, vaultclient.WriteIntent) {
		e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: name})
		if err != nil {
			t.Fatal(err)
		}
		id, err := vaultclient.NewIntentID(w.now)
		if err != nil {
			t.Fatal(err)
		}
		return e, vaultclient.WriteIntent{ID: id, Vault: w.vaultID(), Base: w.headOf(w.entries), Records: []string{e.Record()}, Head: w.headOf(join(w.entries, []vault.FeedEntry{e})), Item: e.Op.File}
	}
	before := w.headOf(w.entries)
	first, one := refused("one")
	if err := w.push(first); err != nil {
		t.Fatal(err)
	}
	_, two := refused("two")
	record, err := w.recordAt(before, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	served := withSeen(w.honest(w.entries), record.served())
	served.Cancel = map[string]string{two.ID: vaultclient.CancelCancelled}
	tr, err := NewServedTransport(served)
	if err != nil {
		t.Fatal(err)
	}
	r := NewReference(w.config(editorUser), NewMemoryStorage())
	if err := r.Seed(State{MembershipPin: &w.membership, FeedPin: &before, Refused: []string{string(one.Encode())}, Intents: map[string]string{two.ID: string(two.Encode())}}); err != nil {
		t.Fatal(err)
	}
	if res, err := r.Open(noPut{tr}, false); err != nil || res.Shown != nil {
		t.Fatalf("an open without its record: %+v %v", res, err)
	}
	if s, err := r.Snapshot(); err != nil || len(s.Refused) != 2 || len(s.Intents) != 0 {
		t.Fatalf("kept %+v %v", s, err)
	}
	if res, err := r.Open(tr, false); err != nil || res.Code != OK || res.Late != one.Item || res.LateIntent != one.ID {
		t.Fatalf("the next open: %+v %v", res, err)
	}
	if s, err := r.Snapshot(); err != nil || len(s.Refused) != 1 {
		t.Fatalf("kept after it %+v %v", s, err)
	}
	if res, err := r.Open(tr, false); err != nil || res.Late != "" {
		t.Fatalf("said again: %+v %v", res, err)
	}
}

// One item tried again and again takes no place from another's refused change.
func TestAsideKeepsEveryItem(t *testing.T) {
	r := NewReference(Config{}, NewMemoryStorage())
	aside, late := []vaultclient.WriteIntent{{ID: "deletion", Item: "a"}}, vaultclient.WriteIntent{ID: "late", Item: "c"}
	for i := range maxAside + 5 {
		aside = append(aside, vaultclient.WriteIntent{ID: strconv.Itoa(i), Item: "b"})
	}
	set, remove := r.asideWrite(aside, late)
	var kept []string
	if err := json.Unmarshal(set[r.key("refused")], &kept); err != nil || len(kept) != maxAside || len(remove) != 0 {
		t.Fatalf("%d kept, %v removed, %v", len(kept), remove, err)
	}
	for i, id := range map[int]string{0: "deletion", 1: "7", maxAside - 1: "late"} {
		var in vaultclient.WriteIntent
		if err := json.Unmarshal([]byte(kept[i]), &in); err != nil || in.ID != id {
			t.Errorf("place %d holds %q, want %q (%v)", i, in.ID, id, err)
		}
	}
}
