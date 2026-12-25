//go:build !js

package vaultclient

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// clockScene is a device that opens and saves with checkpoints dated off its clock.
type clockScene struct {
	*treeVault
	t        *testing.T
	key      *hybridsig.PrivateKey
	in       HistoryInput
	members  vault.Head
	feed     vault.Head
	seen     *seenServer
	seenID   *Identity
	restored int64
}

func newClockScene(t *testing.T) *clockScene {
	t.Helper()
	v := newTreeVault(t)
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "Reports"})
	s := &clockScene{treeVault: v, t: t, key: must(hybridsig.Generate()), seenID: mustIdentity(t)}
	for _, b := range []*Session{v.mgr, v.ed} {
		b.active.witness = s.key.Public()
	}
	s.members, _ = v.mgr.Head()
	s.feed = must(v.mgr.FeedHead(v.tree))
	first := v.records[0]
	s.in = HistoryInput{Kind: vault.Workspace, FirstOpen: true, Invite: Invitation{Vault: first.Vault, Owner: MemberPin{User: first.Signer, Fingerprint: first.State.Members[0].Fingerprint}},
		Records: v.records, Keys: v.keys, WitnessKey: base64.StdEncoding.EncodeToString(s.key.Public().Bytes())}
	s.seen = newSeenServer(t, s.seenID)
	s.seen.put(must(StartSeen(s.seenID, s.seen.org, s.seen.user, s.seen.device, 0, []SeenSlot{{Vault: first.Vault, Membership: s.members, Feed: s.feed}}, nil, 0, false)))
	return s
}

// dated is a genuine checkpoint of head, dated ahead of this clock by ahead.
func (s *clockScene) dated(head vault.Head, ahead time.Duration) vault.Checkpoint {
	return must(vault.SignCheckpoint(s.key, head, time.Now().Add(ahead), s.restored))
}

// steps are what a device does with a checkpoint whose head is wrong or right.
func (s *clockScene) steps(ahead time.Duration, head func(vault.Head) vault.Head) map[string]func() error {
	return map[string]func() error{
		"open": func() error {
			b := *s.mgr // a fresh start of the device
			b.active, b.floor, b.feedFloor, b.witnessed = nil, nil, nil, 0
			in := s.in
			in.Checkpoint = s.dated(head(s.members), ahead)
			_, err := b.OpenHistory(in)
			return err
		},
		"refresh": func() error { return s.mgr.RefreshCheckpoint(s.dated(head(s.members), ahead)) },
		"feed": func() error {
			tree := NewTree(s.records[0].Vault)
			if err := s.mgr.VerifyFeed(tree, s.entries); err != nil {
				s.t.Fatal(err)
			}
			_, err := s.mgr.CheckFeed(tree, FeedCheck{FirstOpen: true, Checkpoints: []vault.Checkpoint{s.dated(head(s.feed), ahead)}, NextUnknown: true})
			if tree.Confirmed() != (err == nil) {
				s.t.Errorf("confirmed %v with %v", tree.Confirmed(), err)
			}
			return err
		},
		"record": func() error {
			at := s.seen.head(s.seenID).Head
			_, err := VerifySeen(SeenRead{Org: s.seen.org, User: s.seen.user, Identities: []*Identity{s.seenID}, Logs: s.seen.serve(nil), Witness: s.key.Public(), Checkpoint: s.dated(head(at), ahead)}, time.Now())
			return err
		},
	}
}

func same(h vault.Head) vault.Head { return h }

// A clock up to 2 minutes slow or just under 5 fast opens and saves. Further off, every step says
// that it is the clock, and nothing is accepted or signed.
func TestAClockThatIsOff(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ahead time.Duration
		ok    bool
	}{
		"right": {0, true}, "2 s slow": {2 * time.Second, true}, "90 s slow": {90 * time.Second, true}, "3 minutes slow": {3 * time.Minute, false},
		"4 minutes fast": {-4 * time.Minute, true}, "6 minutes fast": {-6 * time.Minute, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newClockScene(t)
			want := func(step string, err error) {
				t.Helper()
				if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrClock) {
					t.Errorf("%s: %v", step, err)
				}
			}
			for step, do := range s.steps(tc.ahead, same) {
				want(step, do())
			}
			lost := vault.Head{Log: s.feed.Log, Sequence: s.feed.Sequence + 1, Hash: vault.Digest([]byte("lost"))}
			_, err := s.mgr.SignFeedRestart(s.tree, RestartInput{Checkpoint: s.dated(lost, tc.ahead), FirstUnknown: 1})
			want("restart", err)
			s.restored = time.Now().UnixMilli()
			replay := s.in
			replay.Checkpoint = s.dated(s.members, tc.ahead)
			genesis := s.records[0].Link()
			_, err = s.mgr.ConfirmReplay(replay, vault.Head{Log: genesis.Hash(), Sequence: 1, Hash: genesis.Hash()})
			want("replay", err)

			// Saving signs on the checkpoint that was accepted.
			save := func() map[string]error {
				_, sealed := s.mgr.SealRevision(RevisionInput{File: uuid.NewString(), Number: 1, Body: []byte("contents")})
				_, change := s.mgr.SignTreeChange(s.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "Next"})
				return map[string]error{"file": sealed, "folder": change}
			}
			s.mgr.active.checkpoint = s.dated(s.members, tc.ahead)
			for step, err := range save() {
				// One that got old while the workspace was open says to refresh it, as before.
				if tc.ahead < 0 && !tc.ok {
					if err == nil || errors.Is(err, ErrClock) {
						t.Errorf("save a %s on an old checkpoint: %v", step, err)
					}
					continue
				}
				want("save a "+step, err)
			}
		})
	}
}

// The clock is named only when it is all that is wrong: another head with a date that does not fit
// stays the refusal it is.
func TestTheClockHidesNoRefusal(t *testing.T) {
	t.Parallel()
	s := newClockScene(t)
	other := func(sequence int64) func(vault.Head) vault.Head {
		return func(h vault.Head) vault.Head {
			return vault.Head{Log: h.Log, Sequence: h.Sequence + sequence, Hash: vault.Digest([]byte("other"))}
		}
	}
	for what, head := range map[string]func(vault.Head) vault.Head{"a later head": other(1), "another head": other(0), "another log": func(h vault.Head) vault.Head {
		h.Log = vault.Digest([]byte("log"))
		return h
	}} {
		for _, ahead := range []time.Duration{3 * time.Minute, -6 * time.Minute} {
			for step, do := range s.steps(ahead, head) {
				if err := do(); err == nil || errors.Is(err, ErrClock) {
					t.Errorf("%s of %s, dated %s: %v", step, what, ahead, err)
				}
			}
		}
	}
}

// Once a device accepted a checkpoint, one that is over a minute older and too old is an old answer
// given again, which no clock explains. One dated ahead can still only be the clock.
func TestAnOldAnswerIsNotTheClock(t *testing.T) {
	t.Parallel()
	s := newClockScene(t)
	if err := s.mgr.RefreshCheckpoint(s.dated(s.members, 0)); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"refresh", "feed"} {
		if err := s.steps(-6*time.Minute, same)[step](); err == nil || errors.Is(err, ErrClock) {
			t.Errorf("%s with an old answer: %v", step, err)
		}
		if err := s.steps(3*time.Minute, same)[step](); !errors.Is(err, ErrClock) {
			t.Errorf("%s with a clock set back: %v", step, err)
		}
	}
	// Within that minute it may still be the clock.
	s.mgr.witnessed = 0
	if err := s.mgr.RefreshCheckpoint(s.dated(s.members, -4*time.Minute-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.steps(-5*time.Minute, same)["refresh"](); !errors.Is(err, ErrClock) {
		t.Errorf("a clock a little further off: %v", err)
	}
}

// clocks are dates that this clock cannot take, one on each side.
var clocks = []time.Duration{3 * time.Minute, -6 * time.Minute}

// A restart that would be refused with a right clock is refused the same way with a wrong one, and
// says that it is the clock only when nothing else is wrong. Nothing is signed either way.
func TestARestartNamesTheClockLast(t *testing.T) {
	t.Parallel()
	s := newRestoreScene(t)
	key := must(hybridsig.Generate())
	for _, b := range []*Session{s.v.mgr, s.v.ed} {
		b.active.witness = key.Public()
	}
	lost, now := s.current(t).Head, time.Now()
	notice := func(ahead time.Duration, change func(*vault.RestoreNotice)) *vault.RestoreNotice {
		n := s.notice(t, func(n *vault.RestoreNotice) {
			n.Checkpoint = must(vault.SignCheckpoint(key, lost, now.Add(ahead-time.Minute), 0))
			n.ExpiresMS = n.Checkpoint.IssuedMS + time.Hour.Milliseconds()
			if change != nil {
				change(n)
			}
		})
		return &n
	}
	before, forked, beyond := s.pin, s.pin, s.pin
	before.Sequence--
	forked.Sequence--
	forked.Hash = vault.Digest([]byte("cross-device"))
	beyond.Sequence++
	for _, ahead := range append([]time.Duration{0}, clocks...) {
		for name, c := range map[string]struct {
			in     RestartInput
			member bool
			want   error // nil: some refusal that is not the clock
		}{
			"nothing else":        {in: RestartInput{FirstUnknown: 1}, want: ErrClock},
			"a good notice":       {in: RestartInput{FirstUnknown: 1, Notice: notice(ahead, nil)}, want: ErrClock},
			"a fork":              {in: RestartInput{FirstUnknown: 1, Floors: []vault.Head{before, forked}}, want: ErrFeedForked},
			"an uncovered floor":  {in: RestartInput{FirstUnknown: 1, Floors: []vault.Head{beyond}}, want: ErrRestoreNotCovered},
			"a floor of no epoch": {in: RestartInput{FirstUnknown: 1, Floors: []vault.Head{{Log: vault.Digest([]byte("x")), Sequence: 2, Hash: before.Hash}}}, want: ErrRestoreNotCovered},
			"too many epochs":     {in: RestartInput{FirstUnknown: 65}, want: ErrRestoreEpochCap},
			"another epoch":       {in: RestartInput{FirstUnknown: 2, Notice: notice(ahead, nil)}, want: ErrRestoreNotice},
			"an ended notice": {in: RestartInput{FirstUnknown: 1, Notice: notice(ahead, func(n *vault.RestoreNotice) {
				n.ExpiresMS = n.Checkpoint.IssuedMS + 1
			})}, want: ErrRestoreNotice},
			"not a manager": {in: RestartInput{FirstUnknown: 1}, member: true},
		} {
			by := s.v.mgr
			if c.member {
				by = s.v.ed
			}
			c.in.Checkpoint, c.in.Trust = must(vault.SignCheckpoint(key, lost, now.Add(ahead), 0)), s.trust
			for _, setBack := range []bool{false, true} {
				// setBack: the membership checkpoint is from before the clock was set back.
				right := by.active.checkpoint
				if setBack {
					by.active.checkpoint.IssuedMS = time.Now().Add(3 * time.Minute).UnixMilli()
				}
				by.witnessed = 0
				r, err := by.SignFeedRestart(s.mgrTree, c.in)
				by.active.checkpoint = right
				want := c.want
				if want == ErrClock && ahead == 0 && !setBack {
					if err != nil {
						t.Errorf("control, %s: %v", name, err)
					}
					continue
				}
				if err == nil || len(r.Signature) != 0 || want != nil && !errors.Is(err, want) || want == nil && errors.Is(err, ErrClock) {
					t.Errorf("%s, dated %s, set back %v: %v, want %v", name, ahead, setBack, err, want)
				}
			}
		}
	}
}

// The same for opening a workspace and for confirming one after a restore of the witness.
func TestOpenAndReplayNameTheClockLast(t *testing.T) {
	t.Parallel()
	s := newClockScene(t)
	s.restored = time.Now().UnixMilli()
	genesis := s.records[0].Link().Hash()
	server := vault.Head{Log: genesis, Sequence: 1, Hash: genesis}
	other := server
	other.Hash = vault.Digest([]byte("other"))
	stranger := must(NewSession("usr_mgr", s.org, mustIdentity(t)))
	outsider := must(NewSession("usr_other", s.org, mustIdentity(t)))
	for _, ahead := range append([]time.Duration{0}, clocks...) {
		in := s.in
		in.Checkpoint = s.dated(s.members, ahead)
		for name, c := range map[string]struct {
			by     *Session
			server vault.Head
			ok     bool
		}{"nothing else": {s.mgr, server, true}, "not a prefix": {s.mgr, other, false}, "not a manager": {s.ed, server, false}} {
			c.by.witnessed = 0
			out, err := c.by.ConfirmReplay(in, c.server)
			switch {
			case c.ok && ahead == 0:
				if err != nil || len(out) == 0 {
					t.Errorf("control: %v", err)
				}
			case err == nil || out != nil || errors.Is(err, ErrClock) != c.ok:
				t.Errorf("replay, %s, dated %s: %v", name, ahead, err)
			}
		}
		for name, b := range map[string]*Session{"another key": stranger, "no member": outsider} {
			if _, err := b.OpenHistory(in); err == nil || errors.Is(err, ErrClock) || b.active != nil {
				t.Errorf("open, %s, dated %s: %v", name, ahead, err)
			}
		}
	}
}

// Reading a file and opening the editor: with a wrong clock everything else that is wrong is told
// first, and nothing is opened.
func TestReadAndEditorNameTheClockLast(t *testing.T) {
	t.Parallel()
	s := newClockScene(t)
	file := uuid.NewString()
	sealed := must(s.mgr.SealRevision(RevisionInput{File: file, Number: 1, Body: []byte("contents")}))
	sealed.Manifest = must(sealed.Manifest.Sign(s.mgr.signing))
	binding := must(s.mgr.BindEditor(EditorInput{File: file, Source: 1, Rooms: []string{strings.Repeat("ab", 16)}, EditCapability: "edit", ViewCapability: "view"}))
	read := RevisionRead{File: file, Number: 1, Manifest: sealed.Manifest, Body: sealed.Body}
	number, signer, signature := read, read, read
	number.Number = 2
	signer.Manifest.Signer = "usr_other"
	signature.Manifest.Binding = "changed"
	head, unsigned := binding, binding
	head.Head.Sequence++
	unsigned.Source++
	right := s.mgr.active.checkpoint
	opens := func(in RevisionRead) func() (bool, error) {
		return func() (bool, error) { v, err := s.mgr.ReadRevision(in); return len(v) != 0, err }
	}
	edits := func(in vault.Binding) func() (bool, error) {
		return func() (bool, error) {
			v, err := s.mgr.OpenEditor(EditorOpen{file, in})
			return v.Capability != "", err
		}
	}
	for name, c := range map[string]struct {
		do func() (bool, error)
		ok bool
	}{
		"read": {opens(read), true},
		"stream": {func() (bool, error) {
			v, err := s.mgr.BeginOpen(RevisionRead{File: file, Number: 1, Manifest: sealed.Manifest})
			return v != nil, err
		}, true},
		"another number":     {opens(number), false},
		"another signer":     {opens(signer), false},
		"another signature":  {opens(signature), false},
		"editor":             {edits(binding), true},
		"editor, other head": {edits(head), false},
		"editor, not signed": {edits(unsigned), false},
	} {
		if opened, err := c.do(); opened != c.ok || (err == nil) != c.ok {
			t.Errorf("control, %s: %v", name, err)
		}
		s.mgr.active.checkpoint.IssuedMS = time.Now().Add(3 * time.Minute).UnixMilli() // the clock was set back
		if opened, err := c.do(); opened || err == nil || errors.Is(err, ErrClock) != c.ok {
			t.Errorf("%s: opened %v, %v", name, opened, err)
		}
		s.mgr.active.checkpoint = right
	}
}

// A feed with a restart has a checkpoint for each epoch. A date that does not fit on either is the
// clock only when both heads are right.
func TestTheClockOverTwoEpochs(t *testing.T) {
	t.Parallel()
	s := newRestoreScene(t)
	restart := must(s.sign(t, nil, 1))
	entries := withEntry(s.restored, vault.FeedEntry{Restart: &restart})
	key := must(hybridsig.Generate())
	s.v.mgr.active.witness = key.Public()
	tree := NewTree(s.v.records[0].Vault)
	if err := s.v.mgr.VerifyFeed(tree, entries); err != nil {
		t.Fatal(err)
	}
	last := must(s.v.mgr.FeedHead(tree))
	wrong := func(h vault.Head) vault.Head { h.Hash = vault.Digest([]byte("other")); return h }
	check := func(first, second vault.Head, a, b time.Duration) error {
		s.v.mgr.witnessed, tree.confirmed = 0, false
		_, err := s.v.mgr.CheckFeed(tree, FeedCheck{FirstOpen: true, NextUnknown: true, Checkpoints: []vault.Checkpoint{
			must(vault.SignCheckpoint(key, first, time.Now().Add(a), 0)), must(vault.SignCheckpoint(key, second, time.Now().Add(b), 0))}})
		if tree.Confirmed() != (err == nil) {
			t.Errorf("confirmed %v with %v", tree.Confirmed(), err)
		}
		return err
	}
	if err := check(restart.Lost, last, 0, 0); err != nil {
		t.Fatalf("control: %v", err)
	}
	for _, off := range clocks {
		for _, d := range [][2]time.Duration{{off, 0}, {0, off}, {off, off}} {
			// Too old next to one that was accepted, before or after it, is an old answer, not the clock.
			old := min(d[0], d[1]) < 0 && max(d[0], d[1]) == 0
			if err := check(restart.Lost, last, d[0], d[1]); err == nil || errors.Is(err, ErrClock) == old {
				t.Errorf("%v: %v", d, err)
			}
			if err := check(restart.Lost, wrong(last), d[0], d[1]); err == nil || errors.Is(err, ErrClock) {
				t.Errorf("another last head, %v: %v", d, err)
			}
		}
	}
}

// Witnessed keeps the newest date, whoever tells it.
func TestWitnessedNeverGoesDown(t *testing.T) {
	t.Parallel()
	s := newClockScene(t)
	later := time.Now().Add(time.Minute).UnixMilli()
	for _, ms := range []int64{later, later - 1, 0} {
		s.mgr.RaiseWitnessed(ms)
	}
	if err := s.mgr.RefreshCheckpoint(s.dated(s.members, 0)); err != nil || s.mgr.Witnessed() != later {
		t.Errorf("%v, %d, want %d", err, s.mgr.Witnessed(), later)
	}
}
