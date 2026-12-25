//go:build !js

package vaultclient

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// Continuing from any point of a feed gives the tree a read of the whole feed gives, across a
// restart that skipped epochs too.
func TestContinueFeedGivesTheWholeFeedsTree(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f := newFeedWitness(t, v)
	folder, file := uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "Reports"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Parent: folder, Name: "q3.docx"})
	v.version(file, 1)
	kept := slices.Clone(v.entries)
	v.version(file, 2)
	if _, _, err := f.open(t, v.ed, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	mgrTree, _, _ := f.open(t, v.mgr, kept, nil)
	restart := must(v.mgr.SignFeedRestart(mgrTree, restartAt(must(f.witness.Current(t.Context(), must(v.mgr.FeedHead(mgrTree)).Log)), nil, 4)))
	v.entries, v.tree = withEntry(kept, vault.FeedEntry{Restart: &restart}), mgrTree
	if err := v.mgr.VerifyFeed(v.tree, v.entries[len(kept):]); err != nil {
		t.Fatal(err)
	}
	v.version(file, 2)
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Name: "q3 final.docx"})

	for k := range len(v.entries) + 1 {
		tree, err := v.verify(v.entries[:k])
		if err != nil {
			t.Fatal(err)
		}
		if k == 0 {
			if v.ed.Continues(tree) {
				t.Fatal("an empty tree has nothing to continue")
			}
			continue
		}
		lengths := make([]int64, tree.Epoch()+1)
		for e := range lengths {
			lengths[e] = int64(max(1, len(f.links(v.entries[:k])[int64(e)])))
		}
		if !slices.Equal(tree.Lengths(), lengths) {
			t.Fatalf("after %d entries: lengths %v, want %v", k, tree.Lengths(), lengths)
		}
		tree.confirmed = true
		if !v.ed.Continues(tree) || tree.Resume() != int64(k-1) {
			t.Fatalf("after %d entries: continues %v from %d", k, v.ed.Continues(tree), tree.Resume())
		}
		if err := v.ed.ContinueFeed(tree, v.entries[tree.Resume():]); err != nil {
			t.Fatalf("after %d entries: %v", k, err)
		}
		if tree.Confirmed() {
			t.Fatal("a continued tree is confirmed before CheckFeed accepted it")
		}
		if whole, _ := v.verify(v.entries); !reflect.DeepEqual(tree, whole) {
			t.Fatalf("after %d entries the tree differs from the whole feed's", k)
		}
		f.forward(t, v.entries, tree.Epochs())
		if _, err := f.check(t, v.ed, tree, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// A server gains nothing by answering a continuation with something else than the feed: what does
// not start with the last verified entry is not continued, a bad entry after it does not verify,
// and one left out that nothing refers to is missing from the head the witness signed.
func TestContinueFeedRefusesTampering(t *testing.T) {
	t.Parallel()
	for _, old := range []bool{true, false} {
		t.Run(fmt.Sprint("changes that name no place ", old), func(t *testing.T) { t.Parallel(); continueTampering(t, old) })
	}
}

func continueTampering(t *testing.T, old bool) {
	v := newTreeVault(t)
	v.old = old
	f := newFeedWitness(t, v)
	files := []string{uuid.NewString(), uuid.NewString()}
	for i, id := range files {
		v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: id, Name: []string{"a", "b"}[i]})
		v.version(id, 1)
	}
	const held = 3
	v.version(files[0], 2)
	v.version(files[1], 2)
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FileItem, Item: files[0]})
	if _, _, err := f.open(t, v.ed, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	e, other := v.entries, newTreeVault(t)
	other.change(other.mgr, other.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "x"})
	at := func(e vault.FeedEntry, seq int64) vault.FeedEntry { e.Seq = seq; return e }
	changed := *e[3].Revision
	changed.Size++

	for name, c := range map[string]struct {
		answer    []vault.FeedEntry
		continued bool // starts with the last verified entry, so it is not simply asked for again
		verifies  bool // only the witness shows what is wrong; a change that names its place shows it itself
	}{
		"no answer":                          {nil, false, false},
		"the last verified entry left out":   {e[3:], false, false},
		"another entry in its place":         {[]vault.FeedEntry{at(e[0], held), e[3]}, false, false},
		"it at another position":             {[]vault.FeedEntry{at(e[2], held+1), at(e[3], held+2)}, false, false},
		"another workspace's entry":          {[]vault.FeedEntry{at(other.entries[0], held)}, false, false},
		"an entry before it":                 {e[1:], false, false},
		"it repeated":                        {[]vault.FeedEntry{e[2], at(e[2], 4), at(e[3], 5)}, true, false},
		"it repeated at its position":        {[]vault.FeedEntry{e[2], e[2], e[3]}, true, false},
		"two entries swapped":                {[]vault.FeedEntry{e[2], at(e[4], 4), at(e[3], 5), e[5], e[6]}, true, old},
		"a changed entry":                    {[]vault.FeedEntry{e[2], {Seq: 4, Revision: &changed}}, true, false},
		"another workspace's entry after it": {[]vault.FeedEntry{e[2], at(other.entries[0], 4)}, true, false},
		"a version left out":                 {[]vault.FeedEntry{e[2], e[3], at(e[5], 5), at(e[6], 6)}, true, old},
		"the end left out":                   {e[2:5], true, true},
		"everything new left out":            {e[2:3], true, true},
	} {
		tree, err := v.verify(e[:held])
		if err != nil {
			t.Fatal(err)
		}
		tree.confirmed = true
		err = v.ed.ContinueFeed(tree, c.answer)
		if errors.Is(err, ErrFeedNotContinued) == c.continued || (err == nil) != c.verifies {
			t.Errorf("%s: %v", name, err)
		}
		if tree.Confirmed() {
			t.Errorf("%s: the tree is still confirmed", name)
		}
		if _, err := f.check(t, v.ed, tree, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// Members that changed since: the tree is not continued, by the new members or for another vault.
	tree, _ := v.verify(e[:held])
	if other.ed.Continues(tree) || !errors.Is(other.ed.ContinueFeed(tree, e[held-1:]), ErrFeedNotContinued) {
		t.Error("another vault's session continues the tree")
	}
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "remove", Target: MemberPin{User: "usr_ed", Fingerprint: v.keys["usr_ed"].Fingerprint()}})))
	mgrTree := NewTree(v.records[0].Vault)
	if v.mgr.Continues(tree) || !errors.Is(v.mgr.ContinueFeed(tree, e[held-1:]), ErrFeedNotContinued) {
		t.Error("a tree verified with the members before is continued")
	}
	if err := v.mgr.VerifyFeed(mgrTree, e); err != nil || !v.mgr.Continues(mgrTree) {
		t.Errorf("the whole feed with the new members: %v", err)
	}
	if err := v.mgr.VerifyFeed(tree, e[held:]); err != nil || v.mgr.Continues(tree) {
		t.Errorf("a tree verified in part with the members before is continued: %v", err)
	}
}
