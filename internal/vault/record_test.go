package vault

import (
	"testing"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// Every vault wrap must stay post-quantum hybrid: a classical X25519 recipient is refused.
func TestValidRecipientRequiresHybrid(t *testing.T) {
	hybrid, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	classical, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if !ValidRecipient(hybrid.Recipient().String()) {
		t.Fatal("hybrid mlkem768x25519 recipient refused")
	}
	if ValidRecipient(classical.Recipient().String()) {
		t.Fatal("classical X25519 recipient accepted")
	}
}

// The founder's signature says what a vault is for. No record signed for one kind passes for the other.
func TestRecordsOfOneKind(t *testing.T) {
	key, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	member, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	founding := Record{Org: "11111111-1111-4111-8111-111111111111", Vault: "22222222-2222-4222-8222-222222222222", Sequence: 1, Signer: "usr_a", Change: "create",
		State: State{Generation: 1, Recipient: member.Recipient().String(), NameIndex: []byte{1},
			Members: []Member{{User: "usr_a", Fingerprint: Digest([]byte("a")), Role: Manager, Wrap: []byte{1}}}}}
	for kind, other := range map[Kind]Kind{Workspace: People, People: Workspace} {
		r, err := kind.Sign(founding, key)
		if err != nil {
			t.Fatal(err)
		}
		if got := KindOf(r, key.Public()); got != kind {
			t.Errorf("a %s record is of kind %q", kind, got)
		}
		if err := kind.Verify(nil, r, key.Public()); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		if other.Verify(nil, r, key.Public()) == nil {
			t.Errorf("a %s record passed as %s", kind, other)
		}
	}
	// A kind nobody knows signs nothing, and nothing verifies as one.
	for _, kind := range []Kind{"", "group"} {
		if _, err := kind.Sign(founding, key); err == nil {
			t.Errorf("signed for the kind %q", kind)
		}
		r := founding
		if r.Signature, err = key.Sign(string(kind)+"x", r.message()); err != nil {
			t.Fatal(err)
		}
		if KindOf(r, key.Public()) != "" || kind.Verify(nil, r, key.Public()) == nil {
			t.Errorf("a record of the kind %q verified", kind)
		}
	}
}
