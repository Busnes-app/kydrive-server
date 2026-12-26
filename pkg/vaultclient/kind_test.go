package vaultclient

import (
	"errors"
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Nobody gets into a people folder, or a higher role in it, without the key of the person a manager
// clicked on. Less access needs no click, and a workspace's vault goes on without any.
func TestPeopleFolderNeedsTheClick(t *testing.T) {
	t.Parallel()
	for _, kind := range []vault.Kind{vault.Workspace, vault.People} {
		v := newKindVault(t, kind)
		if v.mgr.Kind() != kind || v.ed.Kind() != kind {
			t.Fatalf("a %s vault is %q and %q", kind, v.mgr.Kind(), v.ed.Kind())
		}
		id, _ := GenerateIdentity()
		v.keys["usr_new"] = id.PublicKey()
		who, ed := MemberPin{User: "usr_new", Fingerprint: id.PublicKey().Fingerprint()}, MemberPin{User: "usr_ed", Fingerprint: v.keys["usr_ed"].Fingerprint()}
		for _, c := range []struct {
			what   string
			in     MembershipChange
			people bool // whether a people folder takes it
			keep   bool // commit it
		}{
			{"added without a click", MembershipChange{Action: "add", Target: who, Key: id.PublicKey()}, false, false},
			{"added after a click on another key", MembershipChange{Action: "add", Target: who, Key: id.PublicKey(), Clicked: ed.Fingerprint}, false, false},
			{"added after the click", MembershipChange{Action: "add", Target: who, Key: id.PublicKey(), Role: vault.Reader, Clicked: who.Fingerprint}, true, true},
			{"raised without a click", MembershipChange{Action: "role", Target: who, Role: vault.Editor}, false, false},
			{"raised after a click on another key", MembershipChange{Action: "role", Target: who, Role: vault.Manager, Clicked: ed.Fingerprint}, false, false},
			// What the caller names as the member's key says nothing: the folder's own record counts.
			{"raised for another key", MembershipChange{Action: "role", Target: MemberPin{User: "usr_new", Fingerprint: ed.Fingerprint}, Role: vault.Editor, Clicked: ed.Fingerprint}, false, false},
			{"raised after the click", MembershipChange{Action: "role", Target: who, Role: vault.Manager, Clicked: who.Fingerprint}, true, true},
			{"lowered", MembershipChange{Action: "role", Target: who, Role: vault.Reader}, true, true},
			{"removed", MembershipChange{Action: "remove", Target: who}, true, true},
		} {
			r, err := v.mgr.ChangeMembership(c.in)
			if want := kind == vault.Workspace || c.people; (err == nil) != want {
				t.Errorf("%s, %s: %v", kind, c.what, err)
			} else if err == nil && c.keep {
				v.commit(r)
			}
		}
	}
}

// A history is of one kind from its first record to its last.
func TestHistoryIsOfOneKind(t *testing.T) {
	t.Parallel()
	for kind, other := range map[vault.Kind]vault.Kind{vault.Workspace: vault.People, vault.People: vault.Workspace} {
		v := newKindVault(t, kind)
		id, _ := GenerateIdentity()
		v.keys["usr_new"] = id.PublicKey()
		add := must(v.mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{User: "usr_new", Fingerprint: id.PublicKey().Fingerprint()}, Key: id.PublicKey(), Clicked: id.PublicKey().Fingerprint()}))
		history := func(as vault.Kind, records ...vault.Record) HistoryInput {
			return HistoryInput{Kind: as, Invite: Invitation{Vault: v.records[0].Vault, Owner: MemberPin{User: "usr_mgr", Fingerprint: v.keys["usr_mgr"].Fingerprint()}},
				Records: append(slices.Clone(v.records), records...), Keys: v.keys, FirstOpen: true}
		}
		open := func(records ...vault.Record) error {
			_, err := v.ed.VerifyHistory(history(kind, records...))
			return err
		}
		// Opened as anything but what it is, by a member or a manager, the vault leaves no trace: no
		// open vault and no floor. Each says which kind it means; there is no default.
		for _, as := range []vault.Kind{other, "", "group"} {
			for _, b := range []*Session{v.ed, v.mgr} {
				fresh := &Session{user: b.user, org: b.org, member: b.member, signing: b.signing}
				in := history(as)
				_, verify := fresh.VerifyHistory(in)
				_, opened := fresh.OpenHistory(in)
				_, replay := fresh.ConfirmReplay(in, vault.Head{})
				for what, err := range map[string]error{"verified": verify, "opened": opened, "replayed": replay} {
					if err == nil || errors.Is(err, errCheckpoint) {
						t.Errorf("a %s vault was %s as %q: %v", kind, what, as, err)
					}
				}
				if fresh.active != nil || len(fresh.floor) != 0 || fresh.witnessed != 0 {
					t.Errorf("a %s vault opened as %q left a trace", kind, as)
				}
			}
		}
		if err := open(add); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if err := open(must(other.Sign(add, v.mgr.signing))); err == nil {
			t.Errorf("a %s history took a record signed for a %s one", kind, other)
		}
		// A person under the key of another member, whose own key was looked up a record earlier.
		if err := open(must(kind.Sign(withKey(add, "usr_new", v.keys["usr_ed"].Fingerprint()), v.mgr.signing))); err == nil {
			t.Errorf("a %s history took a person under another member's key", kind)
		}
		// A replacement key is signed in for the same kind.
		rekey := must(v.mgr.Rekey(MemberPin{User: "usr_ed", Fingerprint: id.PublicKey().Fingerprint()}, id.PublicKey(), nil))
		if !kind.Signed(rekey, v.mgr.signing.Public()) {
			t.Errorf("a new key in a %s vault was signed for another kind", kind)
		}
		if _, err := vault.Kind("group").Sign(add, v.mgr.signing); err == nil {
			t.Error("signed for a kind nobody knows")
		}
	}
	if _, err := newTreeVault(t).mgr.CreateVault(""); err == nil {
		t.Error("made a vault of no kind")
	}
}

// withKey is r with the fingerprint of user's key replaced.
func withKey(r vault.Record, user, fingerprint string) vault.Record {
	r.State.Members = slices.Clone(r.State.Members)
	for i := range r.State.Members {
		if r.State.Members[i].User == user {
			r.State.Members[i].Fingerprint = fingerprint
		}
	}
	return r
}
