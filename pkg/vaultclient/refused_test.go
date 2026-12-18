package vaultclient

import (
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A write KyDrive refused is excluded once the confirmed feed lacks it and its place is taken:
// its tree position by another statement, its version number by another version. A write whose
// place is still free, one the feed holds, a restart, or any write on an unconfirmed tree is not.
func TestTreeExcludesRefusedWrites(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	folder, file := uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "Reports"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Parent: folder, Name: "q3.docx"})
	v.version(file, 1)

	// Refused: a rename signed on tree head 2, then another statement takes position 3.
	refused, err := v.mgr.SignTreeChange(v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Parent: folder, Name: "q3 final.docx"})
	if err != nil {
		t.Fatal(err)
	}
	// Refused before anything took its place: the same rename signed on the same head.
	free, err := v.mgr.SignTreeChange(v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Parent: folder, Name: "q3 draft.docx"})
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := v.mgr.SealRevision(RevisionInput{File: file, Number: 2, Body: []byte("refused")})
	if err != nil {
		t.Fatal(err)
	}
	refusedVersion := sealed.Manifest
	op := vault.FeedEntry{Op: &refused}
	version := vault.FeedEntry{Revision: &refusedVersion}

	v.tree.confirmed = true
	if v.tree.Excludes(op) || v.tree.Excludes(version) || v.tree.Excludes(vault.FeedEntry{Op: &free}) {
		t.Fatal("a write whose place is free was excluded")
	}

	taken := v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "Other"})
	v.version(file, 2)
	next, err := v.mgr.SealRevision(RevisionInput{File: file, Number: 3, Body: []byte("next")})
	if err != nil {
		t.Fatal(err)
	}

	v.tree.confirmed = false
	if v.tree.Excludes(op) || v.tree.Excludes(version) {
		t.Fatal("an unconfirmed tree excluded a write")
	}
	v.tree.confirmed = true
	if !v.tree.Excludes(op) {
		t.Error("a statement whose tree position another statement took was not excluded")
	}
	if !v.tree.Excludes(version) {
		t.Error("a version whose number another version took was not excluded")
	}
	if v.tree.Excludes(vault.FeedEntry{Op: &taken}) {
		t.Error("a statement the feed holds was excluded")
	}
	if v.tree.Excludes(vault.FeedEntry{Revision: &next.Manifest}) {
		t.Error("a version whose number is still free was excluded")
	}
	restart := vault.FeedEntry{Restart: &vault.FeedRestart{Epoch: 1}}
	if v.tree.Excludes(restart) {
		t.Error("a restart was excluded")
	}
}
