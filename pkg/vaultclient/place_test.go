package vaultclient

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A change is valid directly after the feed head it was signed for and nowhere else, whatever came
// before; once one named its place, each must.
func TestChangesHoldAtOnePlace(t *testing.T) {
	t.Parallel()
	for _, old := range []bool{false, true} {
		t.Run(fmt.Sprint("old changes before ", old), func(t *testing.T) {
			t.Parallel()
			v := newTreeVault(t)
			v.old = old
			file := uuid.NewString()
			v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "a"})
			v.version(file, 1)
			v.old = false
			refused := []vault.FeedEntry{}
			for _, e := range []vault.FeedEntry{{Op: ptrTo(must(v.mgr.SignTreeChange(v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "never"})))},
				{Revision: ptrTo(must(v.mgr.SignRevision(v.tree, must(v.mgr.SealRevision(RevisionInput{File: uuid.NewString(), Number: 1, Body: []byte("never")})).Manifest)))}} {
				if _, err := v.verify(withEntry(v.entries, e)); err != nil {
					t.Fatal("at its own place", err)
				}
				refused = append(refused, e)
			}
			for range 3 { // changes that don't touch what the refused ones change
				v.version(uuid.NewString(), 1)
			}
			if _, err := v.verify(v.entries); err != nil {
				t.Fatal(err)
			}
			for i, e := range refused {
				for at := range len(v.entries) + 1 {
					if _, err := v.verify(renumber(slices.Insert(slices.Clone(v.entries), at, e))); err == nil {
						t.Errorf("refused change %d verified at position %d", i, at)
					}
				}
			}
			// Nor can a server write another place into one: it is signed.
			head := must(v.verify(v.entries)).feed.Hash
			moved := []vault.FeedEntry{{Op: ptrTo(*refused[0].Op)}, {Revision: ptrTo(*refused[1].Revision)}}
			moved[0].Op.After, moved[1].Revision.After = head, head
			for i, e := range moved {
				if _, err := v.verify(withEntry(v.entries, e)); err == nil {
					t.Errorf("refused change %d verified at a place it was not signed for", i)
				}
			}
			late := vault.FeedEntry{Revision: ptrTo(oldForm(v.mgr, must(v.mgr.SealRevision(RevisionInput{File: uuid.NewString(), Number: 1, Body: []byte("x")})).Manifest))}
			if _, err := v.verify(withEntry(v.entries, late)); err == nil {
				t.Error("a change without a place verified after one with it")
			}
			// A feed opened from this device's storage keeps the rule.
			tree := must(v.verify(v.entries))
			if err := v.ed.VerifyFeed(tree, []vault.FeedEntry{{Seq: 99, Revision: late.Revision}}); err == nil {
				t.Error("a change without a place continued the feed")
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

// A file trashed on another device while its next version was on the way takes none.
func TestSignRevisionForATrashedFile(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "a"})
	v.version(file, 1)
	next := must(v.mgr.SealRevision(RevisionInput{File: file, Number: 2, Body: []byte("x")})).Manifest
	if _, err := v.mgr.SignRevision(v.tree, next); err != nil {
		t.Fatal(err)
	}
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FileItem, Item: file})
	if _, err := v.mgr.SignRevision(v.tree, next); !errors.Is(err, ErrRevisionTaken) {
		t.Fatalf("signed for a trashed file: %v", err)
	}
}
