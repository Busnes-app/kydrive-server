//go:build !js

package vaultclient

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// Floors are checked one by one (§4.3): the same position with another hash is a fork and
// neither floor wins; a floor in an epoch the served restart chain does not reach is a
// rollback; a record slot's Via must be the served restart that starts its epoch.
func TestCheckFeedFloorsAndForks(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	snapshot := len(v.entries)
	v.version(file, 1)
	v.version(file, 2)
	_, pin, err := f.open(t, v.ed, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(entries []vault.FeedEntry, in FeedCheck) error {
		t.Helper()
		v.ed.feedFloor = nil
		tree := NewTree(v.records[0].Vault)
		if err := v.ed.VerifyFeed(tree, entries); err != nil {
			return err
		}
		f.forward(t, entries, tree.Epochs())
		logs := must(v.ed.FeedLogs(tree))
		for _, log := range logs[:len(logs)-1] {
			in.Checkpoints = append(in.Checkpoints, must(f.witness.Current(t.Context(), log)))
		}
		_, err := f.witness.Current(t.Context(), logs[len(logs)-1])
		in.NextUnknown = errors.Is(err, vault.ErrMissing)
		_, err = v.ed.CheckFeed(tree, in)
		return err
	}
	tree, _ := v.verify(v.entries[:1])
	older := must(v.ed.FeedHead(tree))
	// Each floor is independent: an older one is simply older.
	if err := check(v.entries, FeedCheck{Pin: &pin, Pins: []vault.Head{older}}); err != nil {
		t.Fatalf("an older floor: %v", err)
	}
	if err := check(v.entries, FeedCheck{Record: &SeenSlot{Feed: older}}); err != nil {
		t.Fatalf("an older record slot with no pin: %v", err)
	}
	// The same log and sequence with another hash.
	fork := pin
	fork.Hash = vault.Digest([]byte("fork"))
	if err := check(v.entries, FeedCheck{Pin: &pin, Pins: []vault.Head{fork}}); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("a forked floor: %v", err)
	}
	if err := check(v.entries, FeedCheck{Pin: &pin, Record: &SeenSlot{Feed: fork}}); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("a forked record slot: %v", err)
	}
	// A fork outranks a rollback: neither floor is chosen.
	if err := check(v.entries[:snapshot], FeedCheck{Pin: &pin, Pins: []vault.Head{{Log: older.Log, Sequence: older.Sequence, Hash: fork.Hash}}}); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("a fork and a rollback: %v", err)
	}
	// A record slot later than the served feed is a rollback.
	if err := check(v.entries[:snapshot], FeedCheck{Record: &SeenSlot{Feed: pin}}); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("a later record slot: %v", err)
	}
	// An epoch the served restart chain does not reach.
	later := vault.Head{Log: vault.FeedLog(f.membership(), 3), Sequence: 2, Hash: pin.Hash}
	if err := check(v.entries, FeedCheck{Pin: &pin, Pins: []vault.Head{later}}); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("a floor in an unreached epoch: %v", err)
	}

	// After a restart, a slot's Via must name the served restart that starts its epoch.
	restored := v.entries[:snapshot]
	mgrTree, _, _ := f.open(t, v.mgr, restored, nil)
	restart := must(v.mgr.SignFeedRestart(mgrTree, restartAt(must(f.witness.Current(t.Context(), pin.Log)), nil, 1)))
	after := withEntry(restored, vault.FeedEntry{Restart: &restart})
	tree, _ = v.verify(after)
	head := must(v.ed.FeedHead(tree))
	via := vault.Link{Sequence: 2, Previous: vault.FeedLog(f.membership(), 1), Record: vault.FeedEntry{Restart: &restart}.Record()}.Hash()
	slot := SeenSlot{Feed: head, Epoch: 1, Via: via}
	if err := check(after, FeedCheck{Pin: &pin, Record: &slot}); err != nil {
		t.Fatalf("a slot through the served restart: %v", err)
	}
	for name, bad := range map[string]SeenSlot{
		"another restart": {Feed: head, Epoch: 1, Via: vault.Digest([]byte("other restart"))},
		"another epoch":   {Feed: head, Epoch: 2, Via: via},
	} {
		if err := check(after, FeedCheck{Pin: &pin, Record: &bad}); !errors.Is(err, ErrFeedForked) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Two floors that disagree inside the restart's lost range fork, though the restart covers
	// that position for each on its own.
	inside := vault.Head{Log: pin.Log, Sequence: restart.From.Sequence + 1, Hash: vault.Digest([]byte("local"))}
	other := inside
	other.Hash = vault.Digest([]byte("cross-device"))
	if err := check(after, FeedCheck{Pin: &inside, Record: &SeenSlot{Feed: other}}); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("disagreeing floors inside the lost range: %v", err)
	}
	if tree.Confirmed() {
		t.Fatal("a tree with disagreeing floors reads as confirmed")
	}
	if tree.Restarts()[0].Lost != restart.Lost || len(tree.Restarts()) != 1 {
		t.Fatal("the tree does not list its restart")
	}
}

// The membership log takes further floors too, each checked on its own.
func TestHistoryPinsForks(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	in := func(pins ...vault.Head) HistoryInput {
		owner := MemberPin{User: v.records[0].Signer, Fingerprint: v.records[0].State.Members[0].Fingerprint}
		return HistoryInput{Invite: Invitation{Vault: v.records[0].Vault, Owner: owner}, Records: v.records, Keys: v.keys, Pins: pins}
	}
	first := vault.Head{Log: v.records[0].Link().Hash(), Sequence: 1, Hash: v.records[0].Link().Hash()}
	head := vault.Head{Log: first.Log, Sequence: 2, Hash: v.records[1].Link().Hash()}
	if _, err := v.ed.verifyHistory(in(first, head)); err != nil {
		t.Fatalf("held pins: %v", err)
	}
	fork := head
	fork.Hash = vault.Digest([]byte("fork"))
	past := head
	past.Sequence = 3
	for name, p := range map[string]vault.Head{"fork": fork, "past the head": past} {
		if _, err := v.ed.verifyHistory(in(first, p)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

type restoreScene struct {
	v        *treeVault
	f        *feedWitness
	pin      vault.Head // the editor's pin before the restore
	restored []vault.FeedEntry
	mgrTree  *Tree
	operator *hybridsig.PrivateKey
	trust    vault.NoticeTrust
}

// newRestoreScene restores KyDrive to a backup the witness is ahead of.
func newRestoreScene(t *testing.T) *restoreScene {
	t.Helper()
	v := newTreeVault(t)
	s := &restoreScene{v: v, f: newFeedWitness(t, v), operator: must(hybridsig.Generate())}
	s.trust = vault.NoticeTrust{Deployment: "krotri-staging", Keys: []*hybridsig.PublicKey{s.operator.Public()}}
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	backup := len(v.entries)
	v.version(file, 1)
	v.version(file, 2)
	var err error
	if _, s.pin, err = s.f.open(t, v.ed, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	s.restored = v.entries[:backup]
	if s.mgrTree, _, err = s.f.open(t, v.mgr, s.restored, nil); !errors.Is(err, ErrFeedBehind) {
		t.Fatal(err)
	}
	return s
}

func (s *restoreScene) current(t *testing.T) vault.Checkpoint {
	return must(s.f.witness.Current(t.Context(), s.pin.Log))
}

// notice is the operator's notice for the restore as the witness holds it now, edited by change.
func (s *restoreScene) notice(t *testing.T, change func(*vault.RestoreNotice)) vault.RestoreNotice {
	t.Helper()
	cp := s.current(t)
	n := vault.RestoreNotice{RestoreID: strings.Repeat("2b", 16), Deployment: "krotri-staging", Vault: s.v.records[0].Vault,
		From: must(s.v.mgr.FeedHead(s.mgrTree)), Lost: cp.Head, Epoch: 1, Checkpoint: cp, ExpiresMS: cp.IssuedMS + vault.MaxNoticeLifetime.Milliseconds()}
	if change != nil {
		change(&n)
	}
	return must(n.Sign(s.operator))
}

func (s *restoreScene) sign(t *testing.T, n *vault.RestoreNotice, firstUnknown int64) (vault.FeedRestart, error) {
	t.Helper()
	return s.v.mgr.SignFeedRestart(s.mgrTree, RestartInput{Checkpoint: s.current(t), FirstUnknown: firstUnknown, Notice: n, Trust: s.trust})
}

// A manager's device signs a restart with a notice only when the notice is exactly this
// restore's (§5.1). Without one it signs the discard restart (NoNotice), which every member's
// device reads as a restart no restore was announced for.
func TestSignFeedRestartWithNotice(t *testing.T) {
	t.Parallel()
	s := newRestoreScene(t)
	n := s.notice(t, nil)
	restart, err := s.sign(t, &n, 1)
	if err != nil {
		t.Fatalf("restart with a valid notice: %v", err)
	}
	if !restart.Noticed() || !n.Binds(restart) {
		t.Fatalf("restart %+v does not carry the notice", restart)
	}
	after := withEntry(s.restored, vault.FeedEntry{Restart: &restart})
	tree, _, err := s.f.open(t, s.v.ed, after, &s.pin)
	if err != nil {
		t.Fatalf("pinned device after the noticed restart: %v", err)
	}
	if err := s.v.ed.CheckRestartNotice(tree.Restarts()[0], n, s.trust); err != nil {
		t.Fatalf("reader's notice check: %v", err)
	}
	if err := s.v.ed.CheckRestartNotice(tree.Restarts()[0], s.notice(t, func(n *vault.RestoreNotice) { n.RestoreID = strings.Repeat("3c", 16) }), s.trust); err == nil {
		t.Fatal("reader accepted another notice")
	}

	// The discard path, on another restore of the same kind.
	d := newRestoreScene(t)
	discard, err := d.sign(t, nil, 1)
	if err != nil || discard.Notice != vault.NoNotice || discard.Noticed() {
		t.Fatalf("discard restart %+v: %v", discard, err)
	}
	if d.v.ed.CheckRestartNotice(discard, d.notice(t, nil), d.trust) == nil {
		t.Fatal("a discard restart matched a notice")
	}
	if _, _, err := d.f.open(t, d.v.ed, withEntry(d.restored, vault.FeedEntry{Restart: &discard}), &d.pin); err != nil {
		t.Fatalf("the discard restart is visible to every member: %v", err)
	}

	otherVault := uuid.NewString()
	for name, change := range map[string]func(*vault.RestoreNotice){
		"another vault":        func(n *vault.RestoreNotice) { n.Vault = otherVault },
		"another restored":     func(n *vault.RestoreNotice) { n.From.Sequence--; n.From.Hash = vault.Digest([]byte("x")) },
		"another loss":         func(n *vault.RestoreNotice) { n.Lost.Sequence--; n.Checkpoint.Head = n.Lost },
		"another epoch":        func(n *vault.RestoreNotice) { n.Epoch = 2 },
		"another deployment":   func(n *vault.RestoreNotice) { n.Deployment = "krotri-production" },
		"expired":              func(n *vault.RestoreNotice) { n.ExpiresMS = n.Checkpoint.IssuedMS + 1 },
		"embedded restored_ms": func(n *vault.RestoreNotice) { n.Checkpoint.RestoredMS = 1 },
	} {
		bad := s.notice(t, change)
		if name == "expired" {
			time.Sleep(5 * time.Millisecond) // the fresh checkpoint is issued after expiry
		}
		if _, err := s.sign(t, &bad, 1); err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	// The epoch rule must produce the notice's epoch.
	if _, err := s.sign(t, &n, 2); err == nil {
		t.Error("a restart into another epoch than the notice's")
	}
	// A key that is not configured.
	wrong := s.trust
	wrong.Keys = []*hybridsig.PublicKey{must(hybridsig.Generate()).Public()}
	if _, err := s.v.mgr.SignFeedRestart(s.mgrTree, RestartInput{Checkpoint: s.current(t), FirstUnknown: 1, Notice: &n, Trust: wrong}); err == nil {
		t.Error("a notice from an unconfigured key")
	}
	// Floors that disagree at one position are a fork, not something to restart past.
	a := s.pin
	a.Sequence--
	b := a
	b.Hash = vault.Digest([]byte("cross-device"))
	if _, err := s.v.mgr.SignFeedRestart(s.mgrTree, RestartInput{Checkpoint: s.current(t), Floors: []vault.Head{a, b}, FirstUnknown: 1}); !errors.Is(err, ErrFeedForked) {
		t.Errorf("a restart over disagreeing floors: %v", err)
	}
	// Lost must cover the manager's own floors in that log.
	beyond := s.pin
	beyond.Sequence++
	if _, err := s.v.mgr.SignFeedRestart(s.mgrTree, RestartInput{Checkpoint: s.current(t), Floors: []vault.Head{beyond}, FirstUnknown: 1, Notice: &n, Trust: s.trust}); err == nil {
		t.Error("a notice that does not cover the manager's floor")
	}

	// Reuse after a later restore: the feed moved on in epoch 1 and was restored again.
	s.v.tree, s.v.entries = must2(s.f.open(t, s.v.mgr, after, nil)), after
	s.v.version(uuid.NewString(), 1)
	_, pin2, err := s.f.open(t, s.v.ed, s.v.entries, &s.pin)
	if err != nil {
		t.Fatal(err)
	}
	mgrTree, _, err := s.f.open(t, s.v.mgr, after, nil)
	if !errors.Is(err, ErrFeedBehind) {
		t.Fatal(err)
	}
	if _, err := s.v.mgr.SignFeedRestart(mgrTree, RestartInput{Checkpoint: must(s.f.witness.Current(t.Context(), pin2.Log)), FirstUnknown: 2, Notice: &n, Trust: s.trust}); err == nil {
		t.Error("a notice reused for a later restore")
	}
}

// When the witness was itself restored, a fresh checkpoint with another restored_ms than the
// notice's embedded one is refused: the notice was issued against another witness state.
func TestSignFeedRestartNoticeRestoredMismatch(t *testing.T) {
	t.Parallel()
	s := newRestoreScene(t)
	n := s.notice(t, nil)
	s.f.replace(t, true) // the witness lost its state and stamps restored_ms
	s.f.forward(t, s.v.entries, []int64{0})
	cp := s.current(t)
	if cp.Head != n.Lost || cp.RestoredMS == 0 {
		t.Fatalf("witness %+v", cp)
	}
	if _, err := s.sign(t, &n, 1); err == nil {
		t.Fatal("a notice whose fresh checkpoint differs only in restored_ms")
	}
}

// A manager's floor in a later epoch than the served feed's (a backup from before an earlier
// restart) moves the restart's epoch past it, whatever the caller says the witness knows.
func TestSignFeedRestartLaterEpochFloor(t *testing.T) {
	t.Parallel()
	s := newRestoreScene(t)
	later := vault.Head{Log: vault.FeedLog(s.f.membership(), 3), Sequence: 4, Hash: vault.Digest([]byte("later"))}
	r := must(s.v.mgr.SignFeedRestart(s.mgrTree, RestartInput{Checkpoint: s.current(t), Floors: []vault.Head{later}, FirstUnknown: 1}))
	if r.Epoch != 4 {
		t.Fatalf("restart epoch %d, want 4", r.Epoch)
	}
	if _, err := s.v.mgr.SignFeedRestart(s.mgrTree, RestartInput{Checkpoint: s.current(t), Floors: []vault.Head{{Log: vault.Digest([]byte("x")), Sequence: 2, Hash: later.Hash}}, FirstUnknown: 1}); err == nil {
		t.Fatal("a floor of no epoch of this vault")
	}
}

// Epochs are capped at vault.MaxFeedEpochs over a vault's life: a chain of restarts reaches
// epoch 255, and one more is refused, though it is within 64 of the current epoch.
func TestFeedEpochLifetimeCap(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	m := v.records[0].Link().Hash()
	restart := func(head vault.Head, epoch int64) vault.FeedEntry {
		doc := must(v.mgr.currentDocument(v.records[0].Vault, true))
		r := must(vault.FeedRestart{Document: doc, From: head, Lost: head, Epoch: epoch, Notice: vault.NoNotice}.Sign(v.mgr.signing))
		return vault.FeedEntry{Restart: &r}
	}
	entries := []vault.FeedEntry{}
	head := vault.FeedGenesis(m, 0)
	for _, e := range []int64{64, 128, 192, 255} {
		entries = withEntry(entries, restart(head, e))
		tree, err := v.verify(entries)
		if err != nil {
			t.Fatalf("restart to epoch %d: %v", e, err)
		}
		head = must(v.ed.FeedHead(tree))
	}
	if _, err := v.verify(withEntry(entries, restart(head, 256))); err == nil {
		t.Fatal("restart to epoch 256 accepted")
	}
}

// A skipped epoch's genesis is fixed by its anchor: a single floor there with another hash is a
// fork; the real genesis and later positions are covered (lost whole).
func TestCheckFeedSkippedEpochGenesis(t *testing.T) {
	t.Parallel()
	s := newRestoreScene(t)
	r, err := s.sign(t, nil, 3) // skips epochs 1 and 2
	if err != nil {
		t.Fatal(err)
	}
	entries := withEntry(s.restored, vault.FeedEntry{Restart: &r})
	check := func(floor vault.Head) error {
		t.Helper()
		s.v.ed.feedFloor = nil
		tree := NewTree(s.v.records[0].Vault)
		if err := s.v.ed.VerifyFeed(tree, entries); err != nil {
			return err
		}
		s.f.forward(t, entries, tree.Epochs())
		in := FeedCheck{Pin: &s.pin, Pins: []vault.Head{floor}}
		logs := must(s.v.ed.FeedLogs(tree))
		for _, log := range logs[:len(logs)-1] {
			in.Checkpoints = append(in.Checkpoints, must(s.f.witness.Current(t.Context(), log)))
		}
		_, err := s.f.witness.Current(t.Context(), logs[len(logs)-1])
		in.NextUnknown = errors.Is(err, vault.ErrMissing)
		_, err = s.v.ed.CheckFeed(tree, in)
		return err
	}
	genesis := vault.FeedGenesis(s.f.membership(), 1)
	if err := check(genesis); err != nil {
		t.Fatalf("the skipped epoch's genesis: %v", err)
	}
	later := vault.Head{Log: genesis.Log, Sequence: 7, Hash: vault.Digest([]byte("lost"))}
	if err := check(later); err != nil {
		t.Fatalf("a later position of a skipped epoch: %v", err)
	}
	forged := genesis
	forged.Hash = vault.Digest([]byte("forged genesis"))
	if err := check(forged); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("a forged skipped-epoch genesis: %v", err)
	}
}
