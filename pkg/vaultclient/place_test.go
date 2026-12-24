package vaultclient

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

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
	intent.Item = "not an ID"
	if _, err := v.ed.SettleIntent(moved, intent, "", &c); !errors.Is(err, ErrIntentDamaged) {
		t.Fatalf("a damaged intent: %v", err)
	}
}
