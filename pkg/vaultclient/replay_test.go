package vaultclient

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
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

// Medium #3 (review r2): ConfirmReplay fails early when a manager added or promoted only in a
// later batch past the restored witness head cannot stage an earlier batch, and when a
// non-manager attempts to confirm. An earlier manager succeeds and gets ConfirmHead set to the
// verified head on the final batch.
func TestConfirmReplayRefusesLateAddedManagerMultiBatch(t *testing.T) {
	t.Parallel()
	org := uuid.NewString()
	witness, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	stampedCheckpoint := func(head vault.Head, restoredMS int64) vault.Checkpoint {
		cp := vault.Checkpoint{Head: head, IssuedMS: time.Now().UnixMilli(), RestoredMS: restoredMS}
		msg, _ := json.Marshal(struct {
			Head       vault.Head `json:"head"`
			IssuedMS   int64      `json:"issued_ms"`
			RestoredMS int64      `json:"restored_ms,omitempty"`
		}{cp.Head, cp.IssuedMS, cp.RestoredMS})
		if cp.Signature, err = witness.Sign("kydrive-vault-checkpoint-v1", msg); err != nil {
			t.Fatal(err)
		}
		return cp
	}
	wrap := func(to age.Recipient, data string) []byte {
		var b bytes.Buffer
		w, err := age.Encrypt(&b, to)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}

	mgrID, earlyMgrID, promotedID, lateMgrID := mustIdentity(t), mustIdentity(t), mustIdentity(t), mustIdentity(t)
	mgr, err := NewSession("mgr", org, mgrID)
	if err != nil {
		t.Fatal(err)
	}
	earlyMgr, err := NewSession("earlymgr", org, earlyMgrID)
	if err != nil {
		t.Fatal(err)
	}
	promoted, err := NewSession("promoted", org, promotedID)
	if err != nil {
		t.Fatal(err)
	}
	lateMgr, err := NewSession("latemgr", org, lateMgrID)
	if err != nil {
		t.Fatal(err)
	}

	keys := map[string]MemberKey{
		"mgr":      mgrID.PublicKey(),
		"earlymgr": earlyMgrID.PublicKey(),
		"promoted": promotedID.PublicKey(),
		"latemgr":  lateMgrID.PublicKey(),
	}
	create, err := mgr.CreateVault()
	if err != nil {
		t.Fatal(err)
	}
	invite := Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}}
	records := []vault.Record{create}
	mgrRecipient, err := age.ParseHybridRecipient(mgrID.PublicKey().Recipient)
	if err != nil {
		t.Fatal(err)
	}
	earlyMgrRecipient, err := age.ParseHybridRecipient(earlyMgrID.PublicKey().Recipient)
	if err != nil {
		t.Fatal(err)
	}
	promotedRecipient, err := age.ParseHybridRecipient(promotedID.PublicKey().Recipient)
	if err != nil {
		t.Fatal(err)
	}
	lateMgrRecipient, err := age.ParseHybridRecipient(lateMgrID.PublicKey().Recipient)
	if err != nil {
		t.Fatal(err)
	}

	// Open genesis to extract the first generation key and name index for fast rotation records.
	witnessKeyB64 := base64.StdEncoding.EncodeToString(witness.Public().Bytes())
	genesisHead := vault.Head{Log: create.Link().Hash(), Sequence: 1, Hash: create.Link().Hash()}
	if _, err := mgr.OpenHistory(HistoryInput{
		Invite: invite, Records: records, Keys: keys, FirstOpen: true,
		WitnessKey: witnessKeyB64, Checkpoint: stampedCheckpoint(genesisHead, 0),
	}); err != nil {
		t.Fatal(err)
	}
	// Seq 2: add promoted as editor (present at the restored head, not yet a manager).
	addPromoted, err := mgr.ChangeMembership(MembershipChange{
		Action: "add", Role: vault.Editor,
		Target: MemberPin{"promoted", promotedID.PublicKey().Fingerprint()}, Key: promotedID.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, addPromoted)
	restoredHead := vault.Head{Log: genesisHead.Log, Sequence: addPromoted.Sequence, Hash: addPromoted.Link().Hash()}

	genKey := mgr.active.identity
	index := mgr.active.index
	// Seq 3: add earlymgr as manager (inside batch 1). Members are sorted by user ID.
	addEarly := addPromoted
	addEarly.Sequence, addEarly.Previous, addEarly.Change, addEarly.Target = 3, addPromoted.Link().Hash(), "add", "earlymgr"
	addEarly.State.Members = []vault.Member{
		{User: "earlymgr", Role: vault.Manager, Fingerprint: earlyMgrID.PublicKey().Fingerprint(), Wrap: wrap(earlyMgrRecipient, genKey.String())},
		addPromoted.State.Members[0],
		addPromoted.State.Members[1],
	}
	addEarly, err = addEarly.Sign(mgrID.signing)
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, addEarly)

	// Push past MaxReplay (seq 4..258 = 255 rotations), so batch 1 is seq 3..258.
	for range vault.MaxReplay - 1 {
		next, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		prev := records[len(records)-1]
		r := prev
		r.Sequence, r.Previous, r.Change, r.Target = prev.Sequence+1, prev.Link().Hash(), "rotate", ""
		r.State.Generation++
		r.State.Recipient = next.Recipient().String()
		r.State.Previous = wrap(next.Recipient(), genKey.String())
		r.State.NameIndex = wrap(next.Recipient(), string(index))
		r.State.Members = []vault.Member{
			{User: "earlymgr", Role: vault.Manager, Fingerprint: earlyMgrID.PublicKey().Fingerprint(), Wrap: wrap(earlyMgrRecipient, next.String())},
			{User: "mgr", Role: vault.Manager, Fingerprint: mgrID.PublicKey().Fingerprint(), Wrap: wrap(mgrRecipient, next.String())},
			{User: "promoted", Role: vault.Editor, Fingerprint: promotedID.PublicKey().Fingerprint(), Wrap: wrap(promotedRecipient, next.String())},
		}
		r, err = r.Sign(mgrID.signing)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
		genKey = next
	}
	// Seq 259 (batch 2): promote `promoted` to manager (rotates generation).
	next, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	prev := records[len(records)-1]
	promo := prev
	promo.Sequence, promo.Previous, promo.Change, promo.Target = prev.Sequence+1, prev.Link().Hash(), "role", "promoted"
	promo.State.Generation++
	promo.State.Recipient = next.Recipient().String()
	promo.State.Previous = wrap(next.Recipient(), genKey.String())
	promo.State.NameIndex = wrap(next.Recipient(), string(index))
	promo.State.Members = []vault.Member{
		{User: "earlymgr", Role: vault.Manager, Fingerprint: earlyMgrID.PublicKey().Fingerprint(), Wrap: wrap(earlyMgrRecipient, next.String())},
		{User: "mgr", Role: vault.Manager, Fingerprint: mgrID.PublicKey().Fingerprint(), Wrap: wrap(mgrRecipient, next.String())},
		{User: "promoted", Role: vault.Manager, Fingerprint: promotedID.PublicKey().Fingerprint(), Wrap: wrap(promotedRecipient, next.String())},
	}
	promo, err = promo.Sign(mgrID.signing)
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, promo)
	genKey = next

	// Seq 260 (batch 2): add `latemgr` as manager (sorted between earlymgr and mgr).
	addLate := promo
	addLate.Sequence, addLate.Previous, addLate.Change, addLate.Target = promo.Sequence+1, promo.Link().Hash(), "add", "latemgr"
	addLate.State.Members = []vault.Member{
		promo.State.Members[0],
		{User: "latemgr", Role: vault.Manager, Fingerprint: lateMgrID.PublicKey().Fingerprint(), Wrap: wrap(lateMgrRecipient, genKey.String())},
		promo.State.Members[1],
		promo.State.Members[2],
	}
	addLate, err = addLate.Sign(mgrID.signing)
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, addLate)
	latestHead := vault.Head{Log: genesisHead.Log, Sequence: addLate.Sequence, Hash: addLate.Link().Hash()}

	cp := stampedCheckpoint(restoredHead, time.Now().UnixMilli())
	in := HistoryInput{
		Invite: invite, Records: records, Keys: keys, FirstOpen: true,
		WitnessKey: witnessKeyB64, Checkpoint: cp,
	}

	// Late-added manager (absent in batch 1 and at cp.Head) is refused early.
	if _, err := lateMgr.ConfirmReplay(in, restoredHead); err == nil || !strings.Contains(err.Error(), "not a member") {
		t.Fatalf("late-added manager ConfirmReplay = %v, want early refusal", err)
	}
	// Editor promoted to manager only in batch 2 (still editor at end of batch 1) is refused early.
	if _, err := promoted.ConfirmReplay(in, restoredHead); err == nil || !strings.Contains(err.Error(), "not yet a manager") {
		t.Fatalf("late-promoted manager ConfirmReplay = %v, want early refusal", err)
	}
	// Non-manager at the verified head is refused early.
	editorOnly := in
	editorOnly.Records = records[:2]
	if _, err := promoted.ConfirmReplay(editorOnly, restoredHead); err == nil || !strings.Contains(err.Error(), "Only a vault manager") {
		t.Fatalf("non-manager ConfirmReplay = %v, want early refusal", err)
	}
	// Manager present from genesis and manager added inside batch 1 both succeed across multiple batches.
	for _, s := range []*Session{mgr, earlyMgr} {
		batches, err := s.ConfirmReplay(in, restoredHead)
		if err != nil {
			t.Fatalf("%s ConfirmReplay failed: %v", s.user, err)
		}
		if len(batches) < 2 {
			t.Fatalf("%s ConfirmReplay batches = %d, want >= 2", s.user, len(batches))
		}
		for i, batch := range batches[:len(batches)-1] {
			if batch.ConfirmHead != nil {
				t.Fatalf("%s batch %d unexpectedly set ConfirmHead", s.user, i)
			}
		}
		last := batches[len(batches)-1]
		if last.ConfirmHead == nil || *last.ConfirmHead != latestHead {
			t.Fatalf("%s final batch ConfirmHead = %+v, want %+v", s.user, last.ConfirmHead, latestHead)
		}
	}
}
