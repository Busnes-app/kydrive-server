//go:build !js

package vaultclient

import (
	"errors"
	"path/filepath"
	"testing"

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
func (f *feedWitness) links(entries []vault.FeedEntry) [][]vault.Link {
	m := f.membership()
	out := [][]vault.Link{{vault.FeedAnchor(m, 0)}}
	head, epoch := vault.FeedGenesis(m, 0), int64(0)
	for _, e := range entries {
		link, next := vault.FeedLink(m, epoch, head, e)
		if next != epoch {
			epoch = next
			out = append(out, []vault.Link{vault.FeedAnchor(m, epoch)})
		}
		head = vault.Head{Log: vault.FeedLog(m, epoch), Sequence: link.Sequence, Hash: link.Hash()}
		out[epoch] = append(out[epoch], link)
	}
	return out
}

// forward gives the witness the receipts past its head in every epoch, as a device does; a
// conflict (the witness holds a newer, different head) is left for CheckFeed to refuse.
func (f *feedWitness) forward(t *testing.T, entries []vault.FeedEntry) {
	t.Helper()
	for epoch, links := range f.links(entries) {
		log := vault.FeedLog(f.membership(), int64(epoch))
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
	tree := NewTree(f.v.records[0].Vault)
	if err := b.VerifyFeed(tree, entries); err != nil {
		return tree, vault.Head{}, err
	}
	f.forward(t, entries)
	head, err := f.check(t, b, tree, pin)
	return tree, head, err
}

func withEntry(entries []vault.FeedEntry, e vault.FeedEntry) []vault.FeedEntry {
	return renumber(append(append([]vault.FeedEntry{}, entries...), e))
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
	v.version(file, 2) // the newest version
	withVersion := len(v.entries)
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Name: "q3 final.docx"}) // the newest statement

	tree, pin, err := f.open(t, v.ed, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !tree.Confirmed() || pin != must(v.ed.FeedHead(tree)) || pin.Log != vault.FeedLog(f.membership(), 0) || pin.Sequence != int64(len(v.entries))+1 {
		t.Fatalf("pin %+v, confirmed %v", pin, tree.Confirmed())
	}
	for name, served := range map[string][]vault.FeedEntry{"older tree": v.entries[:withVersion], "older version": v.entries[:withVersion-1]} {
		if tree, err := v.verify(served); err != nil {
			t.Fatalf("%s: the served feed itself verifies: %v", name, err)
		} else if it, _ := tree.Item(file); name == "older version" && it.Latest != 1 {
			t.Fatalf("%s: latest %d", name, it.Latest)
		}
		if tree, _, err := f.open(t, v.ed, served, &pin); !errors.Is(err, ErrFeedRolledBack) || tree.Confirmed() {
			t.Fatalf("%s: pinned device: %v", name, err)
		}
		if _, _, err := f.open(t, v.mgr, served, nil); !errors.Is(err, ErrFeedBehind) {
			t.Fatalf("%s: fresh device: %v", name, err)
		}
	}
	// The Session's own floor refuses an older feed even when the caller passes no pin.
	if _, _, err := f.open(t, v.ed, v.entries, &pin); err != nil {
		t.Fatalf("pinned honest open: %v", err)
	}
	older := NewTree(v.records[0].Vault)
	if err := v.ed.VerifyFeed(older, v.entries[:withVersion]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.check(t, v.ed, older, nil); !errors.Is(err, ErrFeedRolledBack) {
		t.Fatalf("session floor: %v", err)
	}
	// The honest feed opens for a fresh device too, and an entry read after it needs a check.
	tree, _, err = f.open(t, v.mgr, v.entries, nil)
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
	if _, _, err := f.open(t, v.ed, v.entries, &fork); !errors.Is(err, ErrFeedRolledBack) {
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
	if _, err := v.ed.SignFeedRestart(mgrTree, lost, nil); err == nil {
		t.Fatal("an editor signed a restart")
	}
	restart := must(v.mgr.SignFeedRestart(mgrTree, lost, nil))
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
	for name, bad := range map[string]vault.FeedRestart{"editor": edRestart, "stale from": stale} {
		if _, err := v.verify(withEntry(restored, vault.FeedEntry{Restart: &bad})); err == nil {
			t.Fatalf("%s restart accepted", name)
		}
	}

	// A restart that acknowledges less than the witness saw leaves the witness's head
	// unaccounted for: even a fresh device refuses it. (A second witness with the same keys, so
	// this one keeps its logs.)
	other := &feedWitness{v: v, key: f.key, publisher: f.publisher}
	other.replace(t, false)
	other.forward(t, v.entries)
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
	if _, err := v.mgr.SignFeedRestart(mgrTree, cp, nil); err == nil {
		t.Fatal("restart with nothing lost")
	}
	restart := must(v.mgr.SignFeedRestart(mgrTree, cp, &mgrPin))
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
