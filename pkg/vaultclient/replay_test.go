package vaultclient

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	create, err := mgr.CreateVault(vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]MemberKey{"mgr": mgrID.PublicKey(), "member": memberID.PublicKey()}
	records := []vault.Record{create}
	open := func() vault.Head {
		t.Helper()
		in := HistoryInput{Kind: vault.Workspace, FirstOpen: true, Invite: Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}},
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
	create, err := mgr.CreateVault(vault.Workspace)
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
		Kind:   vault.Workspace,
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
	addEarly, err = vault.Workspace.Sign(addEarly, mgrID.signing)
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
		r, err = vault.Workspace.Sign(r, mgrID.signing)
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
	promo, err = vault.Workspace.Sign(promo, mgrID.signing)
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
	addLate, err = vault.Workspace.Sign(addLate, mgrID.signing)
	if err != nil {
		t.Fatal(err)
	}
	records = append(records, addLate)
	latestHead := vault.Head{Log: genesisHead.Log, Sequence: addLate.Sequence, Hash: addLate.Link().Hash()}

	cp := stampedCheckpoint(restoredHead, time.Now().UnixMilli())
	in := HistoryInput{
		Kind:   vault.Workspace,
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

// Medium #1 (review r3): ConfirmReplay must include ConfirmHead before checking
// vault.MaxReplayBytes. When a multi-record final batch falls just under the limit without
// ConfirmHead, it splits so every batch fits. When a single final record plus ConfirmHead
// exceeds the limit, it emits that record as a staging batch followed by an empty confirming
// batch.
func TestConfirmReplayRespectsMaxReplayBytes(t *testing.T) {
	t.Parallel()
	org := uuid.NewString()
	witness, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	witnessKeyB64 := base64.StdEncoding.EncodeToString(witness.Public().Bytes())
	stampedCheckpoint := func(head vault.Head) vault.Checkpoint {
		cp := vault.Checkpoint{Head: head, IssuedMS: time.Now().UnixMilli(), RestoredMS: time.Now().UnixMilli()}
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
	marshalLen := func(r Replay) int {
		t.Helper()
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return len(b)
	}
	padBytes := func(seed byte, n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = seed + byte(i)
		}
		return b
	}
	newRecipient := func() string {
		t.Helper()
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id.Recipient().String()
	}

	t.Run("multi-record final batch within 200 bytes of limit", func(t *testing.T) {
		mgrID := mustIdentity(t)
		mgr, err := NewSession("mgr", org, mgrID)
		if err != nil {
			t.Fatal(err)
		}
		create, err := mgr.CreateVault(vault.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		invite := Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}}
		keys := map[string]MemberKey{"mgr": mgrID.PublicKey()}
		records := []vault.Record{create}
		genesisHead := vault.Head{Log: create.Link().Hash(), Sequence: 1, Hash: create.Link().Hash()}
		cp := stampedCheckpoint(genesisHead)

		makeRotate := func(prev vault.Record, padLen int, seed byte) vault.Record {
			r := prev
			r.Sequence, r.Previous, r.Change, r.Target = prev.Sequence+1, prev.Link().Hash(), "rotate", ""
			r.State.Generation++
			r.State.Recipient = newRecipient()
			r.State.Previous = padBytes(seed, padLen)
			r.State.NameIndex = padBytes(seed+1, padLen)
			r.State.Members = []vault.Member{{
				User: "mgr", Role: vault.Manager,
				Fingerprint: mgrID.PublicKey().Fingerprint(),
				Wrap:        padBytes(seed+2, padLen),
			}}
			signed, err := vault.Workspace.Sign(r, mgrID.signing)
			if err != nil {
				t.Fatal(err)
			}
			return signed
		}

		// Add ~23 KiB rotation records until adding one max-size (~39 KiB) record would
		// cross vault.MaxReplayBytes; because 23 KiB < the 32 KiB tunable span of the final
		// record, binary-searching the final record's padding always lands right under the limit.
		for {
			cand := makeRotate(records[len(records)-1], 4096, byte(len(records)))
			probeMax := makeRotate(records[len(records)-1], 8192, byte(len(records)))
			probe := Replay{
				Records:    append(append([]vault.Record(nil), records[1:]...), probeMax),
				Keys:       []vault.Key{vault.Key(mgrID.PublicKey())},
				Checkpoint: cp,
			}
			if marshalLen(probe) > vault.MaxReplayBytes-40 {
				break
			}
			records = append(records, cand)
		}

		// Tune the final rotation record's field lengths so without ConfirmHead it lands
		// within 100 bytes of MaxReplayBytes, and with ConfirmHead it exceeds MaxReplayBytes.
		base := records[len(records)-1]
		measure := func(extra int) (vault.Record, int) {
			p1 := min(8192, 1+extra)
			rem := max(0, extra-(p1-1))
			p2 := min(8192, 1+rem)
			rem = max(0, rem-(p2-1))
			p3 := min(8192, 1+rem)
			r := base
			r.Sequence, r.Previous, r.Change, r.Target = base.Sequence+1, base.Link().Hash(), "rotate", ""
			r.State.Generation++
			r.State.Recipient = newRecipient()
			r.State.Previous = padBytes(0x41, p1)
			r.State.NameIndex = padBytes(0x42, p2)
			r.State.Members = []vault.Member{{
				User: "mgr", Role: vault.Manager,
				Fingerprint: mgrID.PublicKey().Fingerprint(),
				Wrap:        padBytes(0x43, p3),
			}}
			signed, err := vault.Workspace.Sign(r, mgrID.signing)
			if err != nil {
				t.Fatal(err)
			}
			n := marshalLen(Replay{
				Records:    append(append([]vault.Record(nil), records[1:]...), signed),
				Keys:       []vault.Key{vault.Key(mgrID.PublicKey())},
				Checkpoint: cp,
			})
			return signed, n
		}
		lo, hi := 0, 3*8191
		var finalRec vault.Record
		var withoutConfirm int
		for lo <= hi {
			mid := (lo + hi) / 2
			rec, sz := measure(mid)
			if sz <= vault.MaxReplayBytes-40 {
				finalRec, withoutConfirm = rec, sz
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		records = append(records, finalRec)
		latestHead := vault.Head{Log: genesisHead.Log, Sequence: finalRec.Sequence, Hash: finalRec.Link().Hash()}
		withConfirm := marshalLen(Replay{
			Records:     records[1:],
			Keys:        []vault.Key{vault.Key(mgrID.PublicKey())},
			Checkpoint:  cp,
			ConfirmHead: &latestHead,
		})
		if withoutConfirm > vault.MaxReplayBytes || vault.MaxReplayBytes-withoutConfirm > 200 || withConfirm <= vault.MaxReplayBytes {
			t.Fatalf("fixture sizing failed: withoutConfirm=%d withConfirm=%d limit=%d", withoutConfirm, withConfirm, vault.MaxReplayBytes)
		}

		in := HistoryInput{
			Kind:   vault.Workspace,
			Invite: invite, Records: records, Keys: keys, FirstOpen: true,
			WitnessKey: witnessKeyB64, Checkpoint: cp,
		}
		batches, err := mgr.ConfirmReplay(in, genesisHead)
		if err != nil {
			t.Fatalf("ConfirmReplay failed: %v", err)
		}
		if len(batches) < 2 {
			t.Fatalf("expected split into >= 2 batches, got %d", len(batches))
		}
		var replayed []vault.Record
		for i, batch := range batches {
			if sz := marshalLen(batch); sz > vault.MaxReplayBytes {
				t.Fatalf("batch %d exceeds MaxReplayBytes: %d > %d", i, sz, vault.MaxReplayBytes)
			}
			if i < len(batches)-1 && batch.ConfirmHead != nil {
				t.Fatalf("non-final batch %d set ConfirmHead", i)
			}
			replayed = append(replayed, batch.Records...)
		}
		last := batches[len(batches)-1]
		if last.ConfirmHead == nil || *last.ConfirmHead != latestHead {
			t.Fatalf("final batch ConfirmHead = %+v, want %+v", last.ConfirmHead, latestHead)
		}
		if len(replayed) != len(records)-1 {
			t.Fatalf("replayed %d records, want %d", len(replayed), len(records)-1)
		}
		for i, r := range replayed {
			if r.Link() != records[i+1].Link() {
				t.Fatalf("replayed record %d mismatch", i)
			}
		}
	})

	t.Run("single record plus ConfirmHead exceeds limit", func(t *testing.T) {
		mgrID := mustIdentity(t)
		targetOld, targetNew := mustIdentity(t), mustIdentity(t)
		recKey1, err := GenerateRecoveryKey()
		if err != nil {
			t.Fatal(err)
		}
		recKey2, err := GenerateRecoveryKey()
		if err != nil {
			t.Fatal(err)
		}
		mgr, err := NewSession("mgr", org, mgrID)
		if err != nil {
			t.Fatal(err)
		}
		create, err := mgr.CreateVault(vault.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		invite := Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}}
		keys := map[string]MemberKey{
			"mgr": mgrID.PublicKey(),
			"u00": targetNew.PublicKey(),
		}
		records := []vault.Record{create}

		// Add u00 (using targetOld) plus u01..u62 (sharing mgrID's valid key) to reach 64 members.
		addMember := func(user string, key MemberKey, role string) {
			prev := records[len(records)-1]
			r := prev
			r.Sequence, r.Previous, r.Change, r.Target = prev.Sequence+1, prev.Link().Hash(), "add", user
			members := append([]vault.Member(nil), prev.State.Members...)
			members = append(members, vault.Member{
				User: user, Role: role, Fingerprint: key.Fingerprint(),
				Wrap: padBytes(0x11, 8192),
			})
			// Keep members sorted by user ID.
			for i := len(members) - 1; i > 0 && members[i].User < members[i-1].User; i-- {
				members[i], members[i-1] = members[i-1], members[i]
			}
			r.State.Members = members
			signed, err := vault.Workspace.Sign(r, mgrID.signing)
			if err != nil {
				t.Fatal(err)
			}
			records = append(records, signed)
		}
		addMember("u00", targetOld.PublicKey(), vault.Editor)
		for i := 1; i <= 62; i++ {
			u := fmt.Sprintf("u%02d", i)
			keys[u] = mgrID.PublicKey()
			addMember(u, mgrID.PublicKey(), vault.Reader)
		}
		beforeRekey := records[len(records)-1]
		serverHead := vault.Head{Log: create.Link().Hash(), Sequence: beforeRekey.Sequence, Hash: beforeRekey.Link().Hash()}
		cp := stampedCheckpoint(serverHead)

		// Build a recovery chain for u00 long enough that one rekey record + its recovery proof
		// sits just below vault.MaxReplayBytes without ConfirmHead. Move through an intermediate
		// identity so the shortest replacement segment from targetOld to targetNew keeps every link.
		reg, err := RegisterRecovery(org, "u00", targetOld, recKey1)
		if err != nil {
			t.Fatal(err)
		}
		targetMid := mustIdentity(t)
		firstRep, err := ReplaceIdentity(reg.Record, recKey1, targetMid)
		if err != nil {
			t.Fatal(err)
		}
		chain := []RecoveryRecord{reg.Record, firstRep.Record}
		curRec, altRec := recKey1, recKey2
		for range 37 {
			rot, err := RotateRecovery(chain[len(chain)-1], targetMid, curRec, altRec)
			if err != nil {
				t.Fatal(err)
			}
			chain = append(chain, rot.Record)
			curRec, altRec = altRec, curRec
		}
		rep, err := ReplaceIdentity(chain[len(chain)-1], curRec, targetNew)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, rep.Record)

		buildRekey := func(pad int) (vault.Record, int) {
			r := beforeRekey
			r.Sequence, r.Previous, r.Change, r.Target = beforeRekey.Sequence+1, beforeRekey.Link().Hash(), "rekey", "u00"
			r.State.Generation++
			r.State.Recipient = newRecipient()
			r.State.Previous = padBytes(0x51, 8192)
			r.State.NameIndex = padBytes(0x52, 8192)
			members := make([]vault.Member, len(beforeRekey.State.Members))
			rem := pad
			for i, m := range beforeRekey.State.Members {
				wLen := 1 + min(8191, rem)
				rem -= wLen - 1
				fp := m.Fingerprint
				if m.User == "u00" {
					fp = targetNew.PublicKey().Fingerprint()
				}
				members[i] = vault.Member{
					User: m.User, Role: m.Role, Fingerprint: fp,
					Wrap: padBytes(byte(0x60+i), wLen),
				}
			}
			r.State.Members = members
			signed, err := vault.Workspace.Sign(r, mgrID.signing)
			if err != nil {
				t.Fatal(err)
			}
			n := marshalLen(Replay{
				Records:    []vault.Record{signed},
				Keys:       []vault.Key{vault.Key(mgrID.PublicKey())},
				Checkpoint: cp,
				Recovery:   map[int64][]RecoveryRecord{signed.Sequence: chain},
			})
			return signed, n
		}
		lo, hi := 0, len(beforeRekey.State.Members)*8191
		var rekeyRec vault.Record
		var withoutConfirm int
		for lo <= hi {
			mid := (lo + hi) / 2
			rec, sz := buildRekey(mid)
			if sz <= vault.MaxReplayBytes-40 {
				rekeyRec, withoutConfirm = rec, sz
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		records = append(records, rekeyRec)
		latestHead := vault.Head{Log: serverHead.Log, Sequence: rekeyRec.Sequence, Hash: rekeyRec.Link().Hash()}
		withConfirm := marshalLen(Replay{
			Records:     []vault.Record{rekeyRec},
			Keys:        []vault.Key{vault.Key(mgrID.PublicKey())},
			Checkpoint:  cp,
			Recovery:    map[int64][]RecoveryRecord{rekeyRec.Sequence: chain},
			ConfirmHead: &latestHead,
		})
		if withoutConfirm > vault.MaxReplayBytes || vault.MaxReplayBytes-withoutConfirm > 200 || withConfirm <= vault.MaxReplayBytes {
			t.Fatalf("single-record fixture sizing failed: withoutConfirm=%d withConfirm=%d limit=%d", withoutConfirm, withConfirm, vault.MaxReplayBytes)
		}

		in := HistoryInput{
			Kind:   vault.Workspace,
			Invite: invite, Records: records, Keys: keys,
			Recovery:   map[string][]RecoveryRecord{"u00": chain},
			FirstOpen:  true,
			WitnessKey: witnessKeyB64, Checkpoint: cp,
		}
		batches, err := mgr.ConfirmReplay(in, serverHead)
		if err != nil {
			t.Fatalf("ConfirmReplay failed on oversized single+confirm record: %v", err)
		}
		if len(batches) != 2 {
			t.Fatalf("expected 2 batches (stage + empty confirm), got %d", len(batches))
		}
		for i, batch := range batches {
			if sz := marshalLen(batch); sz > vault.MaxReplayBytes {
				t.Fatalf("batch %d exceeds MaxReplayBytes: %d > %d", i, sz, vault.MaxReplayBytes)
			}
		}
		if len(batches[0].Records) != 1 || batches[0].Records[0].Link() != rekeyRec.Link() || batches[0].ConfirmHead != nil {
			t.Fatalf("batch 0 = records:%d confirmHead:%+v, want 1 staging record without ConfirmHead", len(batches[0].Records), batches[0].ConfirmHead)
		}
		if len(batches[1].Records) != 0 || batches[1].ConfirmHead == nil || *batches[1].ConfirmHead != latestHead {
			t.Fatalf("batch 1 = records:%d confirmHead:%+v, want empty confirming batch for %+v", len(batches[1].Records), batches[1].ConfirmHead, latestHead)
		}
	})
}
