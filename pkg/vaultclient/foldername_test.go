package vaultclient

import (
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// A folder's name reads for its members, also after a key change, and only as a manager signed it.
func TestPeopleFolderName(t *testing.T) {
	t.Parallel()
	v := newKindVault(t, vault.People)
	first := must(v.mgr.RenamePeopleFolder("Trip"))
	if got, err := v.ed.OpenFolderName(first); got != "Trip" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := v.ed.RenamePeopleFolder("Mine"); err == nil {
		t.Error("an editor named the folder")
	}
	forged, err := v.ed.nameFolder(v.records[1], v.ed.active.head, v.ed.active.identity, "Mine")
	if err != nil {
		t.Fatal(err)
	}
	other := first
	other.Name = append([]byte{}, first.Name...)
	other.Name[0] ^= 1
	elsewhere := newKindVault(t, vault.People)
	for what, n := range map[string]vault.FolderName{"an editor's name": forged, "a changed name": other,
		"another folder's name": must(elsewhere.mgr.RenamePeopleFolder("Trip")), "no name": {}} {
		if got, err := v.mgr.OpenFolderName(n); err == nil {
			t.Errorf("took %s: %q", what, got)
		}
	}
	id, _ := GenerateIdentity()
	who := MemberPin{User: "usr_new", Fingerprint: id.PublicKey().Fingerprint()}
	v.keys["usr_new"] = id.PublicKey()
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "add", Target: who, Key: id.PublicKey(), Clicked: who.Fingerprint})))
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "remove", Target: who})))
	if got, err := v.ed.OpenFolderName(first); got != "Trip" {
		t.Errorf("after a key change: %q %v", got, err)
	}
	if _, err := newTreeVault(t).mgr.RenamePeopleFolder("Trip"); err == nil {
		t.Error("named a workspace's vault")
	}
	record, name, err := v.mgr.CreatePeopleFolder("New")
	if err != nil {
		t.Fatal(err)
	}
	openTest(t, v.mgr, []vault.Record{record}, v.keys)
	if got, err := v.mgr.OpenFolderName(name); got != "New" || v.mgr.Kind() != vault.People {
		t.Errorf("a new folder is %q (%s): %v", got, v.mgr.Kind(), err)
	}
	// Beside an open folder the name of another one reads, and only from its own verified history.
	in := HistoryInput{Kind: vault.People, Invite: Invitation{Vault: v.records[0].Vault, Owner: MemberPin{User: v.records[0].Signer, Fingerprint: v.records[0].State.Members[0].Fingerprint}}, Records: v.records, Keys: v.keys, FirstOpen: true}
	if got, err := v.mgr.FolderName(in, first); got != "Trip" {
		t.Errorf("a folder that is not open: %q %v", got, err)
	}
	if got, err := v.mgr.OpenFolderName(name); got != "New" {
		t.Errorf("the open folder after that: %q %v", got, err)
	}
	if _, err := v.mgr.FolderName(in, name); err == nil {
		t.Error("read a name under another folder's history")
	}
	short := in
	short.Records, short.FirstOpen, short.Pin = v.records[:1], false, &v.ed.active.head
	if _, err := v.mgr.FolderName(short, first); err == nil {
		t.Error("read a name from a history older than this device has seen")
	}
	if _, _, err := v.mgr.CreatePeopleFolder("a/b"); err == nil {
		t.Error("took an invalid name")
	}
}
