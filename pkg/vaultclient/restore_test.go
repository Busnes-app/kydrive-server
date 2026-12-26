//go:build !js

package vaultclient

import (
	"errors"
	"slices"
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
		return HistoryInput{Kind: vault.Workspace, Invite: Invitation{Vault: v.records[0].Vault, Owner: owner}, Records: v.records, Keys: v.keys, Pins: pins}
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
	n := vault.RestoreNotice{RestoreID: strings.Repeat("2b", 16), Deployment: "krotri-staging", Org: s.v.org, Vault: s.v.records[0].Vault,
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
		"another org":          func(n *vault.RestoreNotice) { n.Org = uuid.NewString() },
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
	// Epoch 256 is the next epoch and acknowledges a loss (Lost past From), so the lifetime cap
	// is the only reason to refuse it.
	doc := must(v.mgr.currentDocument(v.records[0].Vault, true))
	lost := vault.Head{Log: head.Log, Sequence: head.Sequence + 1, Hash: vault.Digest([]byte("lost"))}
	past := must(vault.FeedRestart{Document: doc, From: head, Lost: lost, Epoch: 256, Notice: vault.NoNotice}.Sign(v.mgr.signing))
	if !past.Restarts(255) || !past.Valid() {
		t.Fatal("fixture: the epoch-256 restart must be valid apart from the cap")
	}
	if _, err := v.verify(withEntry(entries, vault.FeedEntry{Restart: &past})); err == nil {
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

// TestCancelledRecordsOutlivePrune (§4.4 cancelled list): a write KyDrive cancelled is recorded
// with its head and every entry record, and every later check refuses a feed that saved it
// anyway, at its original position and replayed after other entries, also after a reload. The
// list never prunes: the cancellation past MaxCancelled is not recorded and keeps the vault held, and a
// damaged list closes the vault. An expired answer is settled from the verified feed.
func TestCancelledRecordsOutlivePrune(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	v.old = true
	f := newFeedWitness(t, v)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	v.version(file, 1)
	honest := slices.Clone(v.entries)
	tree, pin, err := f.open(t, v.ed, honest, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The cancelled write: version 2, signed and never committed.
	sealed := must(v.mgr.SealRevision(RevisionInput{File: file, Number: 2, Body: []byte("cancelled")}))
	signed := oldForm(v.mgr, sealed.Manifest)
	write := vault.FeedEntry{Revision: &signed}
	late := withEntry(honest, write)
	lateTree, err := v.verify(late)
	if err != nil {
		t.Fatal(err)
	}
	id := must(NewIntentID(time.Now()))
	if !ValidIntentID(id) || len(id) != 32 {
		t.Fatalf("intent ID %q", id)
	}
	intent := WriteIntent{ID: id, Vault: v.records[0].Vault, Base: pin, Records: []string{write.Record()}, Head: must(v.ed.FeedHead(lateTree))}

	c := must(DecodeCancelled(intent.Vault, nil, 0))
	if out, err := v.ed.SettleIntent(tree, intent, CancelCommitted, &c); err != nil || out != IntentKeep {
		t.Fatalf("committed but not in the feed: %v %v", out, err)
	}
	if out, err := v.ed.SettleIntent(tree, intent, CancelCancelled, &c); err != nil || out != IntentCancelled || len(c.Writes) != 1 {
		t.Fatalf("cancelled: %v %v", out, err)
	}
	stored := c.Encode()

	checkIn := func(name string, entries []vault.FeedEntry, in FeedCheck, want error) {
		t.Helper()
		v.ed.feedFloor = nil
		tr := NewTree(v.records[0].Vault)
		if err := v.ed.VerifyFeed(tr, entries); err != nil {
			t.Fatalf("%s: the served feed itself verifies: %v", name, err)
		}
		f.forward(t, entries, tr.Epochs())
		logs := must(v.ed.FeedLogs(tr))
		for _, log := range logs[:len(logs)-1] {
			in.Checkpoints = append(in.Checkpoints, must(f.witness.Current(t.Context(), log)))
		}
		_, err := f.witness.Current(t.Context(), logs[len(logs)-1])
		in.NextUnknown = errors.Is(err, vault.ErrMissing)
		if _, err := v.ed.CheckFeed(tr, in); !errors.Is(err, want) || tr.Confirmed() {
			t.Fatalf("%s: %v", name, err)
		}
	}
	check := func(name string, entries []vault.FeedEntry, list *Cancelled) {
		t.Helper()
		checkIn(name, entries, FeedCheck{Pin: &pin, Cancelled: list}, ErrFeedCancelledSaved)
	}
	// Saved anyway at its original position.
	check("original position", late, &c)
	// Replayed after other entries: another link, the same entry record.
	other := v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "Later"})
	replayed := withEntry(withEntry(honest, vault.FeedEntry{Op: &other}), write)
	check("after other entries", replayed, &c)
	// By the head alone: a listed head the served feed holds is refused even when no listed
	// record matches.
	byHead := Cancelled{Vault: intent.Vault, Writes: []CancelledWrite{{Head: intent.Head, Records: []string{vault.Digest([]byte("unrelated"))}}}}
	check("by head alone", late, &byHead)
	// After a reload of the stored list.
	reloaded, err := DecodeCancelled(intent.Vault, stored, c.Recorded())
	if err != nil {
		t.Fatal(err)
	}
	check("after a reload", late, &reloaded)
	// Another device of the account, with no list of its own, refuses from the record's shared
	// evidence (§4.4): by the head alone, by the record alone, at any position.
	evidence := CancelledEvidence(intent.Vault, c.Writes[0])
	for name, items := range map[string][]SeenEvidence{"evidence": evidence, "evidence head": evidence[:1], "evidence record": evidence[1:]} {
		checkIn(name, late, FeedCheck{Pin: &pin, Evidence: items}, ErrFeedCancelledElsewhere)
	}
	checkIn("evidence after other entries", replayed, FeedCheck{Pin: &pin, Evidence: evidence[1:]}, ErrFeedCancelledSaved)
	foreign := slices.Clone(evidence)
	foreign[0].Vault = uuid.NewString()
	checkIn("evidence for another vault", late, FeedCheck{Pin: &pin, Evidence: foreign}, ErrSeenRefused)
	// A list already holding the write settles it as cancelled again without a second entry,
	// whatever the answer: its evidence may still be waiting to count in the record.
	again := c
	again.Writes = slices.Clone(c.Writes)
	if out, err := v.ed.SettleIntent(tree, intent, "", &again); err != nil || out != IntentCancelled || len(again.Writes) != 1 {
		t.Fatalf("a listed write settled again: %v %v, %d listed", out, err, len(again.Writes))
	}

	// The cancel answer arrives while the served feed already holds the write after other
	// entries, so its head is not H: the write is recorded, and the tree is not shown.
	// A new witness: the one above already holds the late commit at that position.
	sameTree, _, err := newFeedWitness(t, v).open(t, v.ed, replayed, &pin)
	if err != nil || !sameTree.Confirmed() {
		t.Fatalf("the replayed feed before the cancel answer: %v", err)
	}
	same := must(DecodeCancelled(intent.Vault, nil, 0))
	if out, err := v.ed.SettleIntent(sameTree, intent, CancelCancelled, &same); !errors.Is(err, ErrFeedCancelledSaved) || out != IntentCancelled ||
		len(same.Writes) != 1 || sameTree.Confirmed() {
		t.Fatalf("a cancelled write in the same feed: %v %v, %d listed, confirmed %v", out, err, len(same.Writes), sameTree.Confirmed())
	}
	// A stored intent is bounded before it is parsed.
	if _, err := DecodeIntent(intent.Vault, intent.ID, append(intent.Encode(), make([]byte, MaxIntentBytes)...)); !errors.Is(err, ErrIntentDamaged) {
		t.Fatalf("an oversized intent: %v", err)
	}
	if got, err := DecodeIntent(intent.Vault, intent.ID, intent.Encode()); err != nil || got.ID != intent.ID {
		t.Fatalf("a stored intent: %v", err)
	}

	// The list never prunes and is capped: the cancellation past MaxCancelled keeps the intent.
	full := reloaded
	for i := len(full.Writes); i < MaxCancelled; i++ {
		h := vault.Head{Log: pin.Log, Sequence: int64(1000 + i), Hash: vault.Digest([]byte{byte(i), byte(i >> 8)})}
		full.Writes = append(full.Writes, CancelledWrite{Head: h, Records: []string{vault.Digest([]byte{byte(i), byte(i >> 8), 1})}})
	}
	next := intent
	next.ID, next.Records = must(NewIntentID(time.Now())), []string{vault.Digest([]byte("another write"))}
	next.Head.Hash = vault.Digest([]byte("another head"))
	if out, err := v.ed.SettleIntent(tree, next, CancelCancelled, &full); !errors.Is(err, ErrTooManyCancelled) || out != IntentKeep || len(full.Writes) != MaxCancelled {
		t.Fatalf("the cancellation past the cap: %v %v, %d listed", out, err, len(full.Writes))
	}
	if _, err := DecodeCancelled(intent.Vault, full.Encode(), full.Recorded()); err != nil {
		t.Fatalf("a full list: %v", err)
	}

	// A damaged list closes the vault: it does not parse, names another vault, or is too long.
	tooLong := full
	tooLong.Writes = append(slices.Clone(full.Writes), full.Writes[0])
	for name, data := range map[string][]byte{
		"truncated":     stored[:len(stored)/2],
		"another vault": Cancelled{Vault: uuid.NewString(), Writes: c.Writes}.Encode(),
		"too long":      tooLong.Encode(),
		"bad digest":    []byte(strings.Replace(string(stored), c.Writes[0].Records[0], "x", 1)),
	} {
		if _, err := DecodeCancelled(intent.Vault, data, 1); !errors.Is(err, ErrCancelledDamaged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Erased or cut short after a cancellation: a zero-byte value, an absent list, or one with
	// fewer writes than were recorded. An absent list is empty only while nothing was recorded.
	for name, in := range map[string]struct {
		data     []byte
		recorded int
	}{
		"zero bytes":          {[]byte{}, 1},
		"zero bytes, never":   {[]byte{}, 0},
		"absent":              {nil, 1},
		"fewer than recorded": {Cancelled{Vault: intent.Vault}.Encode(), 1},
		"more than recorded":  {stored, 0},
		"negative count":      {nil, -1},
	} {
		if _, err := DecodeCancelled(intent.Vault, in.data, in.recorded); !errors.Is(err, ErrCancelledDamaged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if empty, err := DecodeCancelled(intent.Vault, nil, 0); err != nil || empty.Recorded() != 0 {
		t.Fatalf("no list on a device that never cancelled: %v", err)
	}
	damaged := Cancelled{Vault: uuid.NewString()}
	tr := NewTree(v.records[0].Vault)
	if err := v.ed.VerifyFeed(tr, honest); err != nil {
		t.Fatal(err)
	}
	if _, err := v.ed.CheckFeed(tr, FeedCheck{Pin: &pin, Cancelled: &damaged}); !errors.Is(err, ErrCancelledDamaged) {
		t.Fatalf("a damaged list in CheckFeed: %v", err)
	}
}

// An expired cancel answer is settled from the verified feed: published when the feed holds H,
// recorded as cancelled when it does not.
func TestSettleIntentExpired(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	v.old = true
	f := newFeedWitness(t, v)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	base := slices.Clone(v.entries)
	_, pin, err := f.open(t, v.ed, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := v.version(file, 1)
	write := vault.FeedEntry{Revision: &manifest}
	committed, head, err := f.open(t, v.ed, v.entries, &pin)
	if err != nil {
		t.Fatal(err)
	}
	intent := WriteIntent{ID: must(NewIntentID(time.Now())), Vault: v.records[0].Vault, Base: pin, Records: []string{write.Record()}, Head: head}
	c := Cancelled{Vault: intent.Vault}
	if out, err := v.ed.SettleIntent(committed, intent, CancelExpired, &c); err != nil || out != IntentPublish || len(c.Writes) != 0 {
		t.Fatalf("expired, feed holds H: %v %v", out, err)
	}
	other := newTreeVault(t)
	g := newFeedWitness(t, other)
	other.change(other.mgr, other.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	tree, otherPin, err := g.open(t, other.ed, other.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	missing := WriteIntent{ID: must(NewIntentID(time.Now())), Vault: other.records[0].Vault, Base: otherPin, Records: []string{write.Record()},
		Head: vault.Head{Log: otherPin.Log, Sequence: otherPin.Sequence + 1, Hash: vault.Digest([]byte("never written"))}}
	oc := Cancelled{Vault: missing.Vault}
	if out, err := other.ed.SettleIntent(tree, missing, CancelExpired, &oc); err != nil || out != IntentCancelled || len(oc.Writes) != 1 {
		t.Fatalf("expired, feed lacks H: %v %v", out, err)
	}
	if out, err := other.ed.SettleIntent(NewTree(other.records[0].Vault), missing, CancelExpired, &oc); err == nil || out != IntentKeep {
		t.Fatal("settled against an unchecked feed")
	}
}
