//go:build !js

package vaultclient

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// feedWitness is a real witness of a treeVault's feed logs, fed with the publisher's receipts
// for whatever feed a server serves.
type feedWitness struct {
	v         *treeVault
	key       *hybridsig.PrivateKey
	witness   *vault.Witness
	publisher *hybridsig.PrivateKey
}

func newFeedWitness(t *testing.T, v *treeVault) *feedWitness {
	t.Helper()
	f := &feedWitness{v: v, key: must(hybridsig.Generate()), publisher: must(hybridsig.Generate())}
	f.replace(t, false)
	return f
}

// replace starts a new, empty witness with the same keys: a lost witness rebuilt, restored
// stamps its checkpoints as a lossy restore does.
func (f *feedWitness) replace(t *testing.T, restored bool) {
	t.Helper()
	init := vault.InitializeWitness
	if restored {
		init = vault.InitializeRestoredWitness
	}
	w := must(init(t.Context(), filepath.Join(t.TempDir(), "witness.db"), markerPath(t), f.key, f.publisher.Public()))
	t.Cleanup(func() { w.Close() })
	f.witness = w
	for _, b := range []*Session{f.v.mgr, f.v.ed} {
		b.active.witness = f.key.Public()
	}
}

func (f *feedWitness) membership() string { return f.v.records[0].Link().Hash() }

// links are each epoch's links for entries, anchors first, as KyDrive stores them.
func (f *feedWitness) links(entries []vault.FeedEntry) map[int64][]vault.Link {
	m := f.membership()
	out := map[int64][]vault.Link{0: {vault.FeedAnchor(m, 0)}}
	head, epoch := vault.FeedGenesis(m, 0), int64(0)
	for _, e := range entries {
		link, next := vault.FeedLink(m, epoch, head, e)
		if next != epoch {
			epoch = next
			out[epoch] = []vault.Link{vault.FeedAnchor(m, epoch)}
		}
		head = vault.Head{Log: vault.FeedLog(m, epoch), Sequence: link.Sequence, Hash: link.Hash()}
		out[epoch] = append(out[epoch], link)
	}
	return out
}

// forward gives the witness the receipts past its head in every epoch, as a device does; a
// conflict (the witness holds a newer, different head) is left for CheckFeed to refuse.
func (f *feedWitness) forward(t *testing.T, entries []vault.FeedEntry, epochs []int64) {
	t.Helper()
	all := f.links(entries)
	for _, epoch := range epochs {
		// A skipped epoch has no entries: KyDrive signs only its anchor.
		links, ok := all[epoch]
		if !ok {
			links = []vault.Link{vault.FeedAnchor(f.membership(), epoch)}
		}
		log := vault.FeedLog(f.membership(), epoch)
		var seen int64
		if cp, err := f.witness.Current(t.Context(), log); err == nil {
			seen = cp.Head.Sequence
		}
		var receipts []vault.Receipt
		for _, l := range links {
			if l.Sequence > seen {
				receipts = append(receipts, must(vault.SignReceipt(f.publisher, log, l)))
			}
		}
		for len(receipts) > 0 {
			n := min(len(receipts), vault.MaxReceipts)
			if _, err := f.witness.Advance(t.Context(), log, receipts[:n]); errors.Is(err, vault.ErrConflict) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			receipts = receipts[n:]
		}
	}
}

// check asks the witness about every epoch of tree, as a device does after forwarding.
func (f *feedWitness) check(t *testing.T, b *Session, tree *Tree, pin *vault.Head) (vault.Head, error) {
	t.Helper()
	logs := must(b.FeedLogs(tree))
	in := FeedCheck{Pin: pin, FirstOpen: pin == nil}
	for _, log := range logs[:len(logs)-1] {
		cp, err := f.witness.Current(t.Context(), log)
		if err != nil {
			return vault.Head{}, err
		}
		in.Checkpoints = append(in.Checkpoints, cp)
	}
	_, err := f.witness.Current(t.Context(), logs[len(logs)-1])
	in.NextUnknown = errors.Is(err, vault.ErrMissing)
	return b.CheckFeed(tree, in)
}

// open reads entries on a new tree as b, forwards receipts and checks the feed. The Session's
// floor is cleared, so each open is the device's next session with only its stored pin.
func (f *feedWitness) open(t *testing.T, b *Session, entries []vault.FeedEntry, pin *vault.Head) (*Tree, vault.Head, error) {
	t.Helper()
	b.feedFloor = nil
	tree := NewTree(f.v.records[0].Vault).Storable()
	if err := b.VerifyFeed(tree, entries); err != nil {
		return tree, vault.Head{}, err
	}
	f.forward(t, entries, tree.Epochs()) // what the device lists (FeedLogs)
	head, err := f.check(t, b, tree, pin)
	return tree, head, err
}

// restartAt is a restart input with the device's pin as its only floor.
func restartAt(cp vault.Checkpoint, pin *vault.Head, firstUnknown int64) RestartInput {
	in := RestartInput{Checkpoint: cp, FirstUnknown: firstUnknown}
	if pin != nil {
		in.Floors = []vault.Head{*pin}
	}
	return in
}

// A served older tree (a dropped statement) and a served older file version (a dropped
// manifest) are refused by a device's pin, its Session's floor and, on a fresh device, by the
// witness. The honest feed opens.
func TestCheckFeedRefusesOlderTreeAndVersion(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	folder, file := uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "Reports"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Parent: folder, Name: "q3.docx"})
	v.version(file, 1)
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Name: "q3 final.docx"}) // the newest statement

	// refused checks a served feed that lacks only the newest entry against each guarantee: the
	// device's pin, the Session's floor without a pin, and the witness on a fresh device.
	refused := func(name string, full []vault.FeedEntry) vault.Head {
		t.Helper()
		tree, pin, err := f.open(t, v.ed, full, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !tree.Confirmed() || pin != must(v.ed.FeedHead(tree)) || pin.Log != vault.FeedLog(f.membership(), 0) || pin.Sequence != int64(len(full))+1 {
			t.Fatalf("%s: pin %+v, confirmed %v", name, pin, tree.Confirmed())
		}
		served := full[:len(full)-1]
		if _, err := v.verify(served); err != nil {
			t.Fatalf("%s: the served feed itself verifies: %v", name, err)
		}
		if tree, _, err := f.open(t, v.ed, served, &pin); !errors.Is(err, ErrFeedRolledBack) || tree.Confirmed() {
			t.Fatalf("%s: pinned device: %v", name, err)
		}
		if _, _, err := f.open(t, v.ed, full, &pin); err != nil { // the Session's floor is now the full head
			t.Fatalf("%s: pinned honest open: %v", name, err)
		}
		older := NewTree(v.records[0].Vault)
		if err := v.ed.VerifyFeed(older, served); err != nil {
			t.Fatal(err)
		}
		if _, err := f.check(t, v.ed, older, nil); !errors.Is(err, ErrFeedRolledBack) {
			t.Fatalf("%s: session floor: %v", name, err)
		}
		if _, _, err := f.open(t, v.mgr, served, nil); !errors.Is(err, ErrFeedBehind) {
			t.Fatalf("%s: fresh device: %v", name, err)
		}
		return pin
	}
	refused("older tree", v.entries)
	v.version(file, 2) // the newest entry is now a manifest only
	pin := refused("older version", v.entries)
	if tree, _ := v.verify(v.entries[:len(v.entries)-1]); func() int64 { it, _ := tree.Item(file); return it.Latest }() != 1 {
		t.Fatal("the older-version feed does not show version 1 as current")
	}
	// The honest feed opens for a fresh device too, and an entry read after it needs a check.
	tree, _, err := f.open(t, v.mgr, v.entries, nil)
	if err != nil {
		t.Fatalf("fresh honest open: %v", err)
	}
	v.tree = tree
	v.version(file, 3)
	if tree.Confirmed() {
		t.Fatal("a tree with an unchecked entry reads as confirmed")
	}
	// Forgetting the pin is not the same as a first open.
	if _, err := v.mgr.CheckFeed(tree, FeedCheck{}); err == nil {
		t.Fatal("no pin and no FirstOpen accepted")
	}
	// A fork at the pin's sequence is refused too.
	fork := pin
	fork.Hash = vault.Digest([]byte("other"))
	if _, _, err := f.open(t, v.ed, v.entries, &fork); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("forked pin: %v", err)
	}
}

// After KyDrive is restored from a backup the witness holds a head the restored feed lacks.
// Every device refuses until a manager signs a restart for exactly that loss; then pinned and
// fresh devices open the restored feed, also after the witness itself is rebuilt.
func TestCheckFeedRestartAfterRestore(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	v.version(file, 1)
	snapshot := len(v.entries) // the backup
	v.version(file, 2)
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "Later"})
	_, pin, err := f.open(t, v.ed, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}

	restored := v.entries[:snapshot]
	if _, _, err := f.open(t, v.ed, restored, &pin); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("restored feed before a restart: %v", err)
	}
	mgrTree, _, err := f.open(t, v.mgr, restored, nil)
	if !errors.Is(err, ErrFeedBehind) {
		t.Fatalf("manager before a restart: %v", err)
	}
	lost := must(f.witness.Current(t.Context(), pin.Log))
	if _, err := v.ed.SignFeedRestart(mgrTree, restartAt(lost, nil, 1)); err == nil {
		t.Fatal("an editor signed a restart")
	}
	restart := must(v.mgr.SignFeedRestart(mgrTree, restartAt(lost, nil, 1)))
	if restart.Lost != pin || restart.From != must(v.mgr.FeedHead(mgrTree)) {
		t.Fatalf("restart %+v", restart)
	}

	// Refused restarts: an editor's, and one whose From is not the head.
	edRestart := restart
	edRestart.Signer = v.ed.user
	edRestart = must(edRestart.Sign(v.ed.signing))
	stale := restart
	stale.From.Sequence--
	stale = must(stale.Sign(v.mgr.signing))
	sameEpoch := restart
	sameEpoch.Epoch = 0
	sameEpoch = must(sameEpoch.Sign(v.mgr.signing))
	nothingLost := restart
	nothingLost.Lost = restart.From
	nothingLost = must(nothingLost.Sign(v.mgr.signing))
	// At most 64 epochs ahead: the signer refuses 65, and a device refuses a restart that does.
	if _, err := v.mgr.SignFeedRestart(mgrTree, restartAt(lost, nil, 65)); err == nil {
		t.Fatal("signed a restart 65 epochs ahead")
	}
	if _, err := v.mgr.SignFeedRestart(mgrTree, restartAt(lost, nil, 64)); err != nil {
		t.Fatalf("a restart 64 epochs ahead: %v", err)
	}
	tooFar := restart
	tooFar.Epoch = 65
	tooFar = must(tooFar.Sign(v.mgr.signing))
	for name, bad := range map[string]vault.FeedRestart{"editor": edRestart, "stale from": stale, "same epoch": sameEpoch, "nothing lost": nothingLost, "too far": tooFar} {
		if _, err := v.verify(withEntry(restored, vault.FeedEntry{Restart: &bad})); err == nil {
			t.Fatalf("%s restart accepted", name)
		}
	}

	// A restart that acknowledges less than the witness saw leaves the witness's head
	// unaccounted for: even a fresh device refuses it. (A second witness with the same keys, so
	// this one keeps its logs.)
	other := &feedWitness{v: v, key: f.key, publisher: f.publisher}
	other.replace(t, false)
	other.forward(t, v.entries, []int64{0})
	short := restart
	short.Lost = vault.Head{Log: restart.Lost.Log, Sequence: restart.From.Sequence + 1, Hash: vault.Digest([]byte("short"))}
	short = must(short.Sign(v.mgr.signing))
	if _, _, err := other.open(t, v.mgr, withEntry(restored, vault.FeedEntry{Restart: &short}), nil); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("restart short of the witness's head: %v", err)
	}

	afterRestart := withEntry(restored, vault.FeedEntry{Restart: &restart})
	tree, head, err := f.open(t, v.ed, afterRestart, &pin)
	if err != nil {
		t.Fatalf("pinned device after the restart: %v", err)
	}
	if head.Log != vault.FeedLog(f.membership(), 1) || head.Sequence != 2 || must(f.witness.Current(t.Context(), head.Log)).Head != head {
		t.Fatalf("head %+v", head)
	}
	if it, _ := tree.Item(file); it.Latest != 1 {
		t.Fatalf("restored file at version %d", it.Latest)
	}
	if _, _, err := f.open(t, v.mgr, afterRestart, nil); err != nil {
		t.Fatalf("fresh device after the restart: %v", err)
	}
	// A pin the feed does not hold (past its head) is still refused.
	past := head
	past.Sequence++
	if _, _, err := f.open(t, v.ed, afterRestart, &past); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("pin past the head: %v", err)
	}
	// A feed served without its restart is refused, though its own epoch matches the witness.
	if _, _, err := f.open(t, v.mgr, restored, nil); err == nil {
		t.Fatal("feed without its restart accepted")
	}

	// The witness is rebuilt from nothing: every epoch is forwarded again from KyDrive's
	// receipts (epoch 0 only up to the restored head), and pinned devices still open.
	f.replace(t, false)
	if _, _, err := f.open(t, v.ed, afterRestart, &pin); err != nil {
		t.Fatalf("pinned device after a witness rebuild: %v", err)
	}
	// The feed goes on from the restart: the next version is the restored file's second.
	v.tree, v.entries = must2(f.open(t, v.mgr, afterRestart, nil)), afterRestart
	v.version(file, 2)
	if _, _, err := f.open(t, v.ed, v.entries, &head); err != nil {
		t.Fatalf("after a new version: %v", err)
	}
}

// When KyDrive and the witness are restored together, the witness can no longer name what was
// lost. A manager's restart may then cover the head the manager's own device saw, so devices
// pinned there reopen; without it they refuse, and a feed truncated before a restart the
// witness knows is refused even though its own epoch matches.
func TestCheckFeedCoordinatedRestore(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	snapshot := len(v.entries)
	v.version(file, 1)
	_, edPin, err := f.open(t, v.ed, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgrPin := edPin
	restored := v.entries[:snapshot]

	f.replace(t, true) // the witness lost everything, and says so (RestoredMS)
	if _, _, err := f.open(t, v.ed, restored, &edPin); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("pinned device on the restored feed: %v", err)
	}
	mgrTree, _, err := f.open(t, v.mgr, restored, nil) // a fresh device cannot tell
	if err != nil {
		t.Fatal(err)
	}
	cp := must(f.witness.Current(t.Context(), mgrPin.Log))
	if _, err := v.mgr.SignFeedRestart(mgrTree, restartAt(cp, nil, 1)); err == nil {
		t.Fatal("restart with nothing lost")
	}
	restart := must(v.mgr.SignFeedRestart(mgrTree, restartAt(cp, &mgrPin, 1)))
	if restart.Lost != mgrPin {
		t.Fatalf("restart lost %+v, want the manager's pin", restart.Lost)
	}
	afterRestart := withEntry(restored, vault.FeedEntry{Restart: &restart})
	if _, _, err := f.open(t, v.ed, afterRestart, &edPin); err != nil {
		t.Fatalf("pinned device after the restart: %v", err)
	}
	if _, _, err := f.open(t, v.mgr, restored, nil); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("feed truncated before a known restart: %v", err)
	}
}

func must2[A, B any](a A, _ B, err error) A {
	if err != nil {
		panic(err)
	}
	return a
}

// A second restore from a backup older than an earlier restart: the witness already holds the
// later epoch, so a manager's restart skips to the first epoch the witness does not know, and
// devices pinned in the skipped epoch reopen.
func TestCheckFeedSecondRestoreAcrossRestart(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "plan.txt"})
	backup := len(v.entries) // the older backup
	v.version(file, 1)
	firstBackup := len(v.entries)
	v.version(file, 2)
	if _, _, err := f.open(t, v.ed, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	// The first restore, to firstBackup, and its restart into epoch 1.
	mgrTree, _, err := f.open(t, v.mgr, v.entries[:firstBackup], nil)
	if !errors.Is(err, ErrFeedBehind) {
		t.Fatal(err)
	}
	first := must(v.mgr.SignFeedRestart(mgrTree, restartAt(must(f.witness.Current(t.Context(), vault.FeedLog(f.membership(), 0))), nil, 1)))
	epoch1 := withEntry(v.entries[:firstBackup], vault.FeedEntry{Restart: &first})
	tree1, edPin, err := f.open(t, v.ed, epoch1, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = tree1
	v.tree, v.entries = must2(f.open(t, v.mgr, epoch1, nil)), epoch1
	v.version(file, 2)
	_, edPin, err = f.open(t, v.ed, v.entries, &edPin)
	if err != nil {
		t.Fatal(err)
	}

	// The second restore goes back to the older backup, from before the first restart.
	second := v.entries[:backup]
	if _, _, err := f.open(t, v.ed, second, &edPin); err == nil {
		t.Fatal("pinned device opened the older backup")
	}
	mgrTree, _, err = f.open(t, v.mgr, second, nil)
	if err == nil {
		t.Fatal("fresh device opened a feed whose later epoch the witness knows")
	}
	cp := must(f.witness.Current(t.Context(), vault.FeedLog(f.membership(), 0)))
	// A restart into epoch 1, which the witness already holds, is refused by devices.
	clash := must(v.mgr.SignFeedRestart(mgrTree, restartAt(cp, nil, 1)))
	if _, _, err := f.open(t, v.ed, withEntry(second, vault.FeedEntry{Restart: &clash}), &edPin); err == nil {
		t.Fatal("restart into an epoch the witness already holds accepted")
	}
	restart := must(v.mgr.SignFeedRestart(mgrTree, restartAt(cp, nil, 2)))
	reopened := withEntry(second, vault.FeedEntry{Restart: &restart})
	if _, head, err := f.open(t, v.ed, reopened, &edPin); err != nil || head.Log != vault.FeedLog(f.membership(), 2) {
		t.Fatalf("pinned device after the second restart: %+v %v", head, err)
	}
	if _, _, err := f.open(t, v.mgr, reopened, nil); err != nil {
		t.Fatalf("fresh device after the second restart: %v", err)
	}
	// The witness is rebuilt and devices forward the reopened feed, the skipped epoch's anchor
	// included: a fresh device served the feed without the second restart is still refused.
	f.replace(t, false)
	if _, _, err := f.open(t, v.mgr, reopened, nil); err != nil {
		t.Fatalf("fresh device after a witness rebuild: %v", err)
	}
	if _, err := f.witness.Current(t.Context(), vault.FeedLog(f.membership(), 1)); err != nil {
		t.Fatalf("the skipped epoch was not witnessed: %v", err)
	}
	if _, _, err := f.open(t, v.mgr, second, nil); err == nil {
		t.Fatal("a rebuilt witness let a fresh device open the feed without its restart")
	}
}

// A held record slot (§4.4 caps) admits its feed head alone: a device with no floor of its own,
// and so neither the intent nor the evidence of the write that set the hold, opens the feed at
// the held head and refuses the same feed once anything follows it.
func TestCheckFeedStopsAtTheRecordsHold(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	folder := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "Reports"})
	_, held, err := f.open(t, v.mgr, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	slot := SeenSlot{Vault: v.records[0].Vault, Feed: held, Held: true}
	check := func(entries []vault.FeedEntry, record SeenSlot) (*Tree, error) {
		v.ed.feedFloor = nil
		tree := NewTree(v.records[0].Vault)
		if err := v.ed.VerifyFeed(tree, entries); err != nil {
			t.Fatal(err)
		}
		f.forward(t, entries, tree.Epochs())
		logs := must(v.ed.FeedLogs(tree))
		in := FeedCheck{Record: &record}
		for _, log := range logs[:len(logs)-1] {
			in.Checkpoints = append(in.Checkpoints, must(f.witness.Current(t.Context(), log)))
		}
		_, err := f.witness.Current(t.Context(), logs[len(logs)-1])
		in.NextUnknown = errors.Is(err, vault.ErrMissing)
		_, err = v.ed.CheckFeed(tree, in)
		return tree, err
	}
	if _, err := check(v.entries, slot); err != nil {
		t.Fatalf("the feed at the held head: %v", err)
	}
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: uuid.NewString(), Parent: folder, Name: "late.docx"})
	if tree, err := check(v.entries, slot); !errors.Is(err, ErrFeedPastHold) || tree.Confirmed() {
		t.Fatalf("a feed past the hold: %v", err)
	}
	slot.Held = false
	if _, err := check(v.entries, slot); err != nil {
		t.Fatalf("control, the same slot without the hold: %v", err)
	}
}

// A checkpoint of the right head counts only with the pinned witness's own signature over all of it
// and at a current age, for the members (RefreshCheckpoint) as for the feed (CheckFeed).
func TestCheckpointsNeedTheWitnessSignature(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "Reports"})
	key, stranger := must(hybridsig.Generate()), must(hybridsig.Generate())
	v.ed.active.witness = key.Public()
	members, _ := v.ed.Head()
	tree := must(v.verify(v.entries))
	feed := must(v.ed.FeedHead(tree))
	for name, tc := range map[string]struct {
		key    *hybridsig.PrivateKey
		age    time.Duration
		change func(*vault.Checkpoint)
		ok     bool
	}{
		"signed":                {key: key, ok: true},
		"altered signature":     {key: key, change: func(c *vault.Checkpoint) { c.Signature[len(c.Signature)/2] ^= 1 }},
		"no signature":          {key: key, change: func(c *vault.Checkpoint) { c.Signature = nil }},
		"another witness":       {key: stranger},
		"stamped after signing": {key: key, change: func(c *vault.Checkpoint) { c.RestoredMS = c.IssuedMS }},
		"made newer":            {key: key, age: vault.MaxCheckpointAge, change: func(c *vault.Checkpoint) { c.IssuedMS = time.Now().UnixMilli() }},
		"too old":               {key: key, age: vault.MaxCheckpointAge},
		"signed for another log": {key: key, change: func(c *vault.Checkpoint) {
			c.Signature = must(vault.SignCheckpoint(key, vault.FeedGenesis(members.Hash, 7), time.UnixMilli(c.IssuedMS), 0)).Signature
		}},
	} {
		sign := func(head vault.Head) vault.Checkpoint {
			c := must(vault.SignCheckpoint(tc.key, head, time.Now().Add(-tc.age), 0))
			if tc.change != nil {
				tc.change(&c)
			}
			return c
		}
		if err := v.ed.RefreshCheckpoint(sign(members)); (err == nil) != tc.ok {
			t.Errorf("%s: members: %v", name, err)
		}
		tree := must(v.verify(v.entries))
		if _, err := v.ed.CheckFeed(tree, FeedCheck{FirstOpen: true, Checkpoints: []vault.Checkpoint{sign(feed)}, NextUnknown: true}); (err == nil) != tc.ok || tree.Confirmed() != tc.ok {
			t.Errorf("%s: feed: %v, confirmed %v", name, err, tree.Confirmed())
		}
	}
}

// A refused write that named its place leaves nothing behind, however many there are, and is dead in
// a restored copy's next epoch too.
func TestSettlePlacedIntent(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	v.version(uuid.NewString(), 1)
	base := slices.Clone(v.entries)
	atBase, pin, err := f.open(t, v.ed, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	mine := vault.FeedEntry{Op: ptrTo(must(v.mgr.SignTreeChange(v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "mine"})))}
	head := must(v.ed.FeedHead(must(v.verify(withEntry(base, mine)))))
	intent := WriteIntent{ID: must(NewIntentID(time.Now())), Vault: v.records[0].Vault, Base: pin, Records: []string{mine.Record()}, Head: head, Item: mine.Op.File}
	if got, err := DecodeIntent(intent.Vault, intent.ID, intent.Encode()); err != nil || got.Item != intent.Item {
		t.Fatal(got, err)
	}
	c := Cancelled{Vault: intent.Vault}
	settle := func(tree *Tree, answer string, want IntentOutcome) {
		t.Helper()
		if out, err := v.ed.SettleIntent(tree, intent, answer, &c); err != nil || out != want || len(c.Writes) != 0 {
			t.Fatalf("answer %q: %v, %v, %d noted; want %v", answer, out, err, len(c.Writes), want)
		}
	}
	settle(atBase, "", IntentKeep)
	settle(atBase, CancelCommitted, IntentKeep)
	settle(atBase, CancelCancelled, IntentDead)
	settle(atBase, CancelExpired, IntentDead)
	saved, _, err := f.open(t, v.ed, withEntry(base, mine), &pin)
	if err != nil {
		t.Fatal(err)
	}
	settle(saved, CancelCancelled, IntentPublish)

	// Another write takes the place: dead without an answer.
	v = &treeVault{t: v.t, org: v.org, mgr: v.mgr, ed: v.ed, keys: v.keys, records: v.records, tree: v.tree, entries: v.entries}
	v.version(uuid.NewString(), 1)
	moved := must(v.verify(v.entries))
	moved.confirmed = true
	for range 5000 {
		settle(moved, "", IntentDead)
	}

	// So does a restart from a backup, in a restored copy where the base is the newest head again: its
	// own first link is another place.
	lost := must(f.witness.Current(t.Context(), pin.Log))
	restart := must(v.mgr.SignFeedRestart(atBase, restartAt(lost, nil, 1)))
	restarted := withEntry(base, vault.FeedEntry{Restart: &restart})
	again := must(v.verify(restarted))
	again.confirmed = true
	settle(again, "", IntentDead)
	if _, err := v.verify(withEntry(restarted, mine)); err == nil {
		t.Fatal("a change made before the restart verified after it")
	}
	intent.Item = "not an ID"
	if _, err := v.ed.SettleIntent(moved, intent, "", &c); !errors.Is(err, ErrIntentDamaged) {
		t.Fatalf("a damaged intent: %v", err)
	}
}
