package vaultclient

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A device that verified a vault's log past a restored server's head replays exactly the
// records the server lacks, with their signers' keys and its own witness checkpoint, and
// refuses a server log that is not a prefix of its own.
func TestSessionReplay(t *testing.T) {
	t.Parallel()
	org := uuid.NewString()
	witness, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	checkpoint := func(head vault.Head) vault.Checkpoint {
		cp := vault.Checkpoint{Head: head, IssuedMS: time.Now().UnixMilli()}
		msg, _ := json.Marshal(struct {
			Head     vault.Head `json:"head"`
			IssuedMS int64      `json:"issued_ms"`
		}{cp.Head, cp.IssuedMS})
		if cp.Signature, err = witness.Sign("kydrive-vault-checkpoint-v1", msg); err != nil {
			t.Fatal(err)
		}
		return cp
	}
	mgrID, memberID := mustIdentity(t), mustIdentity(t)
	mgr, err := NewSession("mgr", org, mgrID)
	if err != nil {
		t.Fatal(err)
	}
	create, err := mgr.CreateVault()
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]MemberKey{"mgr": mgrID.PublicKey(), "member": memberID.PublicKey()}
	records := []vault.Record{create}
	open := func() vault.Head {
		t.Helper()
		in := HistoryInput{FirstOpen: true, Invite: Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}},
			Records: records, Keys: keys, WitnessKey: base64.StdEncoding.EncodeToString(witness.Public().Bytes())}
		head, err := mgr.VerifyHistory(in)
		if err != nil {
			t.Fatal(err)
		}
		in.Checkpoint = checkpoint(head)
		if _, err = mgr.OpenHistory(in); err != nil {
			t.Fatal(err)
		}
		return head
	}
	open()
	add, err := mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{"member", memberID.PublicKey().Fingerprint()}, Key: memberID.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, add)
	restored := open() // the backup's head
	remove, err := mgr.ChangeMembership(MembershipChange{Action: "remove", Target: MemberPin{"member", memberID.PublicKey().Fingerprint()}})
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, remove)
	latest := open()

	batches, err := mgr.Replay(restored)
	if err != nil || len(batches) != 1 {
		t.Fatal(len(batches), err)
	}
	in := batches[0]
	if len(in.Records) != 1 || in.Records[0].Link() != remove.Link() || in.Checkpoint.Head != latest ||
		len(in.Keys) != 1 || in.Keys[0].Fingerprint() != mgrID.PublicKey().Fingerprint() {
		t.Fatalf("replay %+v", in)
	}
	if batches, err = mgr.Replay(latest); err != nil || len(batches) != 1 || len(batches[0].Records) != 0 {
		t.Fatal("a server at the device's head has only the empty confirming call", err)
	}
	forked := restored
	forked.Hash = latest.Hash
	other := restored
	other.Log = latest.Hash
	ahead := latest
	ahead.Sequence++
	for _, server := range []vault.Head{forked, other, ahead} {
		if _, err := mgr.Replay(server); err == nil {
			t.Fatalf("replayed onto a server log that is not a prefix: %+v", server)
		}
	}
}

func mustIdentity(t *testing.T) *Identity {
	t.Helper()
	id, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
