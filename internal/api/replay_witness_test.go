package api_test

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// T5 in the vault witness rollback spec (independent review #1): KyDrive and the witness are
// both restored to before a removal, the witness first with -restore. Its fresh checkpoint names
// the old head, so it says nothing about what is newest: the removed member cannot reopen the
// vault with an empty replay. The manager's device holds the removal past the witness's head;
// it confirms it, KyDrive installs it, and KyDrive's receipts bring the witness back. A later
// KyDrive-only restore unfreezes at the witness's head as before.
func TestVaultReplayAfterCoordinatedRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, st, cfg := setupTestServer(t)
	publisher, witnessKey := must(hybridsig.Generate()), must(hybridsig.Generate())
	witnessDB, marker := filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t)
	witness := must(vault.InitializeWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public()}
	srv := api.NewServer(cfg, st)
	f := recoveryFixture{t: t, srv: srv}
	origin := api.DeviceOriginForTest(srv)
	const manager, eve = "usr_t5mgr", "usr_t5eve"
	mgr := linkSigned(t, srv, loginAs(t, srv, st, "t5mgr", "user"), origin)
	eveDevice := linkSigned(t, srv, loginAs(t, srv, st, "t5eve", "user"), origin)
	mgrKey, eveKey := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity())
	f.do(mgr, "PUT", "/api/vault-keys", mgrKey.PublicKey(), 204)
	f.do(eveDevice, "PUT", "/api/vault-keys", eveKey.PublicKey(), 204)
	device := must(vaultclient.NewSession(manager, drive.DefaultOrg, mgrKey))
	d := st.Drive()

	var records []vault.Record
	input := func(cp vault.Checkpoint) vaultclient.HistoryInput {
		head, seen := device.Head()
		in := vaultclient.HistoryInput{Kind: vault.Workspace, Invite: vaultclient.Invitation{Vault: records[0].Vault, Owner: pin(manager, mgrKey.PublicKey())},
			Records: records, Keys: map[string]vaultclient.MemberKey{manager: mgrKey.PublicKey(), eve: eveKey.PublicKey()},
			Checkpoint: cp, WitnessKey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes()), FirstOpen: !seen}
		if seen {
			in.Pin = &head
		}
		return in
	}
	commit := func(r vault.Record) vault.Head {
		t.Helper()
		head := must(d.CommitVaultRecord(ctx, manager, r))
		records = append(records, r)
		receipts := make([]vault.Receipt, len(records))
		for i, r := range records {
			receipts[i] = must(vault.SignReceipt(publisher, head.Log, r.Link()))
		}
		must(device.OpenHistory(input(must(witness.Advance(ctx, head.Log, receipts)))))
		return head
	}
	commit(must(device.CreateVault(vault.Workspace)))
	before := commit(must(device.ChangeMembership(vaultclient.MembershipChange{Action: "add",
		Target: vaultclient.MemberPin{User: eve, Fingerprint: eveKey.PublicKey().Fingerprint()}, Key: eveKey.PublicKey()})))
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	backup := must(os.ReadFile(witnessDB)) // the witness's backup and KyDrive's capsule both hold Eve
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	removed := commit(must(device.ChangeMembership(vaultclient.MembershipChange{Action: "remove",
		Target: vaultclient.MemberPin{User: eve, Fingerprint: eveKey.PublicKey().Fingerprint()}})))

	// The coordinated restore: the witness from its backup with -restore, then KyDrive.
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(witnessDB, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if r := must(vault.RestoreWitness(ctx, witnessDB, marker, witnessKey, publisher.Public())); !r.Lossy {
		t.Fatalf("restore = %+v", r)
	}
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	t.Cleanup(func() { witness.Close() })
	db := testdb.Open(t, cfg.Database)
	cp := rewindVaultForReplay(t, db, records[0].Vault, before, witness)
	if cp.RestoredMS == 0 || cp.Head != before {
		t.Fatalf("restored witness checkpoint %+v", cp)
	}

	path := "/api/vaults/" + records[0].Vault
	type result struct {
		vault.Head
		Restored bool `json:"restored"`
	}
	replay := func(device *signer, in vault.Replay, want int) result {
		t.Helper()
		var got result
		f.decode(f.do(device, "POST", path+"/replay", in, want), &got)
		return got
	}
	// Eve is a member at the restored head, but the restored witness's head cannot prove that
	// nothing newer existed, so her empty replay leaves the vault restored, and she cannot
	// confirm it: only a manager can.
	replay(eveDevice, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp}, 409)
	replay(eveDevice, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &before}, 403)
	f.do(eveDevice, "POST", path+"/check", map[string]any{"checkpoint": cp, "edit": true}, 409)

	// The manager's device holds the removal. The witness names an older head, so the device
	// cannot open its own records; it confirms them instead.
	if _, err := device.OpenHistory(input(cp)); err == nil {
		t.Fatal("opened the device's head against an older checkpoint")
	}
	batches := must(device.ConfirmReplay(input(cp), before))
	if len(batches) != 1 || batches[0].ConfirmHead == nil || *batches[0].ConfirmHead != removed || len(batches[0].Records) != 1 {
		t.Fatalf("confirm batches = %+v", batches)
	}
	staged := batches[0]
	staged.ConfirmHead = nil
	if got := replay(mgr, staged, 200); !got.Restored || got.Head != before {
		t.Fatalf("an unconfirmed batch past the restored witness installed %+v", got)
	}
	if got := replay(mgr, batches[0], 200); got.Restored || got.Head != removed {
		t.Fatalf("confirmed replay = %+v, want %+v", got, removed)
	}
	given := func(want string) { // which records came back, and on whose word
		t.Helper()
		var got string
		if err := db.QueryRowContext(ctx, `SELECT MAX(CASE WHEN sequence=1 THEN replayed END)||' '||MAX(CASE WHEN sequence=2 THEN replayed END)||' '||MAX(CASE WHEN sequence=3 THEN replayed END) FROM drive_vault_records`).Scan(&got); err != nil || got != want {
			t.Fatalf("records given back: %q (%v), want %q", got, err, want)
		}
	}
	given("0 0 2") // the witness doesn't know the third

	// KyDrive serves the removal with its receipt again; forwarding it brings the witness up.
	var history struct {
		Receipts []vault.Receipt `json:"receipts"`
	}
	f.decode(f.do(mgr, "GET", path+"/records", nil, 200), &history)
	current := must(witness.Advance(ctx, removed.Log, history.Receipts))
	if current.Head != removed {
		t.Fatalf("witness head %+v, want %+v", current.Head, removed)
	}
	f.do(mgr, "POST", path+"/check", map[string]any{"checkpoint": current, "edit": true}, 204)
	f.do(eveDevice, "POST", path+"/check", map[string]any{"checkpoint": current, "edit": false}, 404)

	// The vault now records that witness restore: a later KyDrive-only restore unfreezes at the
	// witness's head with an empty replay, as before.
	later := rewindVaultForReplay(t, db, records[0].Vault, removed, witness)
	if got := replay(mgr, vault.Replay{Keys: []vault.Key{}, Checkpoint: later}, 200); got.Restored || got.Head != removed {
		t.Fatalf("KyDrive-only restore after the witness restore: %+v", got)
	}

	// The witness host is lost and rebuilt from a current copy: the loss is unknown, so it
	// stamps again. KyDrive was intact and records the stamp on the next verified checkpoint.
	lostHost := func() vault.Checkpoint {
		t.Helper()
		if err := witness.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if r := must(vault.RestoreWitness(ctx, witnessDB, marker, witnessKey, publisher.Public())); !r.Lossy {
			t.Fatalf("lost host restore = %+v", r)
		}
		witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
		return must(witness.Current(ctx, removed.Log))
	}
	stamped := lostHost()
	if stamped.RestoredMS <= cp.RestoredMS {
		t.Fatalf("second stamp %d, first %d", stamped.RestoredMS, cp.RestoredMS)
	}
	f.do(mgr, "POST", path+"/check", map[string]any{"checkpoint": stamped, "edit": true}, 204)
	later = rewindVaultForReplay(t, db, records[0].Vault, removed, witness)
	if got := replay(mgr, vault.Replay{Keys: []vault.Key{}, Checkpoint: later}, 200); got.Restored {
		t.Fatalf("a stamp KyDrive recorded before its capsule blocked the replay: %+v", got)
	}

	// A confirmed head must contain the witness's: KyDrive's capsule ends before the head the
	// (again restored) witness holds, so confirming the capsule's head would never unfreeze.
	lostHost()
	cp = rewindVaultForReplay(t, db, records[0].Vault, before, witness)
	if cp.Head != removed {
		t.Fatalf("witness head %+v", cp.Head)
	}
	replay(mgr, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &before}, 409)
	batches[0].Checkpoint = cp
	// Nor can a different record at the witness's sequence be confirmed.
	fork := records[2]
	fork.State.NameIndex = append([]byte("another index "), fork.State.NameIndex...)
	forked := batches[0]
	forked.Records = []vault.Record{must(vault.Workspace.Sign(fork, signingKey(t, mgrKey)))}
	forkHead := vault.Head{Log: removed.Log, Sequence: fork.Sequence, Hash: forked.Records[0].Link().Hash()}
	forked.ConfirmHead = &forkHead
	replay(mgr, forked, 409)
	if got := replay(mgr, batches[0], 200); got.Restored || got.Head != removed {
		t.Fatalf("confirmed replay to the witness's head = %+v", got)
	}
	given("0 0 1")
}

// High #1 (review r2): ConfirmHead binds confirmation to an explicit target head. An empty
// confirming replay never silently installs arbitrary staged records at tip: it installs
// ConfirmHead and deletes staged records above it. With records, end must equal ConfirmHead.
// When the witness lost heads, only a manager may stage records past the witness checkpoint head.
func TestVaultConfirmHeadBindsTargetAndManagerStages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, st, cfg := setupTestServer(t)
	publisher, witnessKey := must(hybridsig.Generate()), must(hybridsig.Generate())
	witnessDB, marker := filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t)
	witness := must(vault.InitializeWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public()}
	srv := api.NewServer(cfg, st)
	f := recoveryFixture{t: t, srv: srv}
	origin := api.DeviceOriginForTest(srv)
	const mgrAUser, mgrBUser, eveUser = "usr_r3mgra", "usr_r3mgrb", "usr_r3eve"
	mgrADev := linkSigned(t, srv, loginAs(t, srv, st, "r3mgra", "user"), origin)
	mgrBDev := linkSigned(t, srv, loginAs(t, srv, st, "r3mgrb", "user"), origin)
	eveDev := linkSigned(t, srv, loginAs(t, srv, st, "r3eve", "user"), origin)
	mgrAKey, mgrBKey, eveKey := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity())
	f.do(mgrADev, "PUT", "/api/vault-keys", mgrAKey.PublicKey(), 204)
	f.do(mgrBDev, "PUT", "/api/vault-keys", mgrBKey.PublicKey(), 204)
	f.do(eveDev, "PUT", "/api/vault-keys", eveKey.PublicKey(), 204)
	sessA := must(vaultclient.NewSession(mgrAUser, drive.DefaultOrg, mgrAKey))
	sessB := must(vaultclient.NewSession(mgrBUser, drive.DefaultOrg, mgrBKey))
	d := st.Drive()

	var records []vault.Record
	keys := map[string]vaultclient.MemberKey{mgrAUser: mgrAKey.PublicKey(), mgrBUser: mgrBKey.PublicKey(), eveUser: eveKey.PublicKey()}
	historyFor := func(sess *vaultclient.Session, recs []vault.Record, cp vault.Checkpoint) vaultclient.HistoryInput {
		head, seen := sess.Head()
		in := vaultclient.HistoryInput{
			Kind:       vault.Workspace,
			Invite:     vaultclient.Invitation{Vault: recs[0].Vault, Owner: pin(mgrAUser, mgrAKey.PublicKey())},
			Records:    recs,
			Keys:       keys,
			Checkpoint: cp,
			WitnessKey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes()),
			FirstOpen:  !seen,
		}
		if seen {
			in.Pin = &head
		}
		return in
	}
	commit := func(r vault.Record) vault.Head {
		t.Helper()
		head := must(d.CommitVaultRecord(ctx, mgrAUser, r))
		records = append(records, r)
		receipts := make([]vault.Receipt, len(records))
		for i, rec := range records {
			receipts[i] = must(vault.SignReceipt(publisher, head.Log, rec.Link()))
		}
		cp := must(witness.Advance(ctx, head.Log, receipts))
		must(sessA.OpenHistory(historyFor(sessA, records, cp)))
		return head
	}
	// Seq 1: create (mgrA), Seq 2: add mgrB (manager), Seq 3: add eve (editor).
	commit(must(sessA.CreateVault(vault.Workspace)))
	commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "add", Role: vault.Manager,
		Target: vaultclient.MemberPin{User: mgrBUser, Fingerprint: mgrBKey.PublicKey().Fingerprint()}, Key: mgrBKey.PublicKey(),
	})))
	before := commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "add", Role: vault.Editor,
		Target: vaultclient.MemberPin{User: eveUser, Fingerprint: eveKey.PublicKey().Fingerprint()}, Key: eveKey.PublicKey(),
	})))
	beforeRecords := append([]vault.Record(nil), records...)
	// Manager B only saw up to seq 3 (before).
	must(sessB.OpenHistory(historyFor(sessB, beforeRecords, must(witness.Current(ctx, before.Log)))))

	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	backup := must(os.ReadFile(witnessDB))
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	// Seq 4: demote eve to reader; Seq 5: remove eve. Both are lost in the coordinated restore.
	step4 := commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "role", Role: vault.Reader,
		Target: vaultclient.MemberPin{User: eveUser, Fingerprint: eveKey.PublicKey().Fingerprint()},
	})))
	step5 := commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "remove",
		Target: vaultclient.MemberPin{User: eveUser, Fingerprint: eveKey.PublicKey().Fingerprint()},
	})))

	// Coordinated restore back to seq 3 (before).
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(witnessDB, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if r := must(vault.RestoreWitness(ctx, witnessDB, marker, witnessKey, publisher.Public())); !r.Lossy {
		t.Fatalf("restore = %+v", r)
	}
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	t.Cleanup(func() { witness.Close() })
	db := testdb.Open(t, cfg.Database)
	cp := rewindVaultForReplay(t, db, records[0].Vault, before, witness)

	path := "/api/vaults/" + records[0].Vault
	type result struct {
		vault.Head
		Restored bool `json:"restored"`
	}
	replay := func(dev *signer, in vault.Replay, want int) result {
		t.Helper()
		var got result
		f.decode(f.do(dev, "POST", path+"/replay", in, want), &got)
		return got
	}
	maxSeq := func() int64 {
		t.Helper()
		var seq int64
		if err := db.QueryRowContext(ctx, `SELECT MAX(sequence) FROM drive_vault_records WHERE org_id=? AND vault_id=?`, drive.DefaultOrg, records[0].Vault).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}

	// 1. When lost is true, a non-manager (Eve) cannot stage genuine records past cp.Head.
	allKeys := []vault.Key{vault.Key(mgrAKey.PublicKey())}
	replay(eveDev, vault.Replay{Records: records[3:4], Keys: allKeys, Checkpoint: cp}, 403)
	replay(eveDev, vault.Replay{Records: records[3:5], Keys: allKeys, Checkpoint: cp}, 403)
	if got := maxSeq(); got != before.Sequence {
		t.Fatalf("non-manager staged records past cp.Head: max seq = %d, want %d", got, before.Sequence)
	}

	// 2. With records, ConfirmHead must equal the staged batch's end (including Log).
	wrongLogStep4 := step4
	wrongLogStep4.Log = vault.Digest([]byte("other-log"))
	replay(mgrADev, vault.Replay{Records: records[3:4], Keys: allKeys, Checkpoint: cp, ConfirmHead: &before}, 409)
	replay(mgrADev, vault.Replay{Records: records[3:4], Keys: allKeys, Checkpoint: cp, ConfirmHead: &step5}, 409)
	replay(mgrADev, vault.Replay{Records: records[3:4], Keys: allKeys, Checkpoint: cp, ConfirmHead: &wrongLogStep4}, 409)
	if got := maxSeq(); got != before.Sequence {
		t.Fatalf("mismatched ConfirmHead.Log staged records: max seq = %d, want %d", got, before.Sequence)
	}

	// 3. Manager A stages seq 4..5 without confirming, then disconnects.
	if got := replay(mgrADev, vault.Replay{Records: records[3:5], Keys: allKeys, Checkpoint: cp}, 200); !got.Restored || got.Head != before {
		t.Fatalf("manager staging = %+v, want restored at %+v", got, before)
	}
	if got := maxSeq(); got != step5.Sequence {
		t.Fatalf("staged max seq = %d, want %d", got, step5.Sequence)
	}

	// 4. Empty batch validation: wrong log, wrong hash, below current, above tip, or non-manager
	// all fail without deleting the staged records.
	wrongLogBefore := before
	wrongLogBefore.Log = vault.Digest([]byte("other-log"))
	wrongLogStep5 := step5
	wrongLogStep5.Log = vault.Digest([]byte("other-log"))
	wrongHash := before
	wrongHash.Hash = step5.Hash
	belowCurrent := vault.Head{Log: before.Log, Sequence: 2, Hash: records[1].Link().Hash()}
	aboveTip := vault.Head{Log: before.Log, Sequence: step5.Sequence + 1, Hash: step5.Hash}
	replay(mgrBDev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &wrongLogBefore}, 409)
	replay(mgrADev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &wrongLogStep5}, 409)
	replay(mgrBDev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &wrongHash}, 409)
	replay(mgrBDev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &belowCurrent}, 409)
	replay(mgrBDev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &aboveTip}, 409)
	replay(eveDev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &before}, 403)
	if got := maxSeq(); got != step5.Sequence {
		t.Fatalf("failed confirms modified staged records: max seq = %d, want %d", got, step5.Sequence)
	}

	// 5. Manager B (holding only seq 1..3) confirms before: installs before (NOT staged step5)
	// and discards staged records 4..5.
	confirmBefore := must(sessB.ConfirmReplay(historyFor(sessB, beforeRecords, cp), before))
	if len(confirmBefore) != 1 || len(confirmBefore[0].Records) != 0 || confirmBefore[0].ConfirmHead == nil || *confirmBefore[0].ConfirmHead != before {
		t.Fatalf("manager B empty confirm batches = %+v", confirmBefore)
	}
	if got := replay(mgrBDev, confirmBefore[0], 200); got.Restored || got.Head != before {
		t.Fatalf("manager B empty confirm installed %+v, want %+v", got, before)
	}
	if got := maxSeq(); got != before.Sequence {
		t.Fatalf("empty confirm left stale staged records: max seq = %d, want %d", got, before.Sequence)
	}

	// 6. Empty batch confirming an intermediate staged head (step4) installs step4 and discards step5.
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(witnessDB, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if r := must(vault.RestoreWitness(ctx, witnessDB, marker, witnessKey, publisher.Public())); !r.Lossy {
		t.Fatalf("second restore = %+v", r)
	}
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	cp = rewindVaultForReplay(t, db, records[0].Vault, before, witness)
	if got := replay(mgrADev, vault.Replay{Records: records[3:5], Keys: allKeys, Checkpoint: cp}, 200); !got.Restored {
		t.Fatalf("staging for intermediate confirm = %+v", got)
	}
	if got := replay(mgrBDev, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &step4}, 200); got.Restored || got.Head != step4 {
		t.Fatalf("intermediate confirm installed %+v, want %+v", got, step4)
	}
	if got := maxSeq(); got != step4.Sequence {
		t.Fatalf("intermediate confirm left records above ConfirmHead: max seq = %d, want %d", got, step4.Sequence)
	}
}

// Medium #2 (review r2): Procedure B key rotation (-initialize -restored) combined with
// Procedure C (KyDrive capsule restore) stamps checkpoints from the start so a removed member
// cannot reopen the restored vault with an empty replay.
func TestVaultReplayAfterKeyRotationAndCapsuleRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, st, cfg := setupTestServer(t)
	publisher, oldWitnessKey := must(hybridsig.Generate()), must(hybridsig.Generate())
	oldDB, oldMarker := filepath.Join(t.TempDir(), "old.db"), witnessMarker(t)
	oldWitness := must(vault.InitializeWitness(ctx, oldDB, oldMarker, oldWitnessKey, publisher.Public()))
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: oldWitnessKey.Public()}
	srv := api.NewServer(cfg, st)
	f := recoveryFixture{t: t, srv: srv}
	origin := api.DeviceOriginForTest(srv)
	const manager, eve = "usr_rotmgr", "usr_roteve"
	mgr := linkSigned(t, srv, loginAs(t, srv, st, "rotmgr", "user"), origin)
	eveDevice := linkSigned(t, srv, loginAs(t, srv, st, "roteve", "user"), origin)
	mgrKey, eveKey := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity())
	f.do(mgr, "PUT", "/api/vault-keys", mgrKey.PublicKey(), 204)
	f.do(eveDevice, "PUT", "/api/vault-keys", eveKey.PublicKey(), 204)
	device := must(vaultclient.NewSession(manager, drive.DefaultOrg, mgrKey))
	d := st.Drive()

	var records []vault.Record
	commit := func(r vault.Record) vault.Head {
		t.Helper()
		head := must(d.CommitVaultRecord(ctx, manager, r))
		records = append(records, r)
		receipts := make([]vault.Receipt, len(records))
		for i, rec := range records {
			receipts[i] = must(vault.SignReceipt(publisher, head.Log, rec.Link()))
		}
		cp := must(oldWitness.Advance(ctx, head.Log, receipts))
		must(device.OpenHistory(vaultclient.HistoryInput{
			Kind:       vault.Workspace,
			Invite:     vaultclient.Invitation{Vault: records[0].Vault, Owner: pin(manager, mgrKey.PublicKey())},
			Records:    records,
			Keys:       map[string]vaultclient.MemberKey{manager: mgrKey.PublicKey(), eve: eveKey.PublicKey()},
			Checkpoint: cp,
			WitnessKey: base64.StdEncoding.EncodeToString(oldWitnessKey.Public().Bytes()),
			FirstOpen:  true,
		}))
		return head
	}
	commit(must(device.CreateVault(vault.Workspace)))
	before := commit(must(device.ChangeMembership(vaultclient.MembershipChange{
		Action: "add", Target: vaultclient.MemberPin{User: eve, Fingerprint: eveKey.PublicKey().Fingerprint()}, Key: eveKey.PublicKey(),
	})))
	oldWitness.Close()

	// Rotate the witness key with InitializeRestoredWitness (-initialize -restored) and reconfigure
	// KyDrive with the new witness key, while KyDrive is restored from its capsule at `before`.
	newWitnessKey := must(hybridsig.Generate())
	newDB, newMarker := filepath.Join(t.TempDir(), "new.db"), witnessMarker(t)
	newWitness := must(vault.InitializeRestoredWitness(ctx, newDB, newMarker, newWitnessKey, publisher.Public()))
	t.Cleanup(func() { newWitness.Close() })
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: newWitnessKey.Public()}
	srv = api.NewServer(cfg, st)
	f = recoveryFixture{t: t, srv: srv}

	// Re-forward receipts for the restored head to the empty replacement witness.
	receipts := make([]vault.Receipt, len(records))
	for i, rec := range records {
		receipts[i] = must(vault.SignReceipt(publisher, before.Log, rec.Link()))
	}
	must(newWitness.Advance(ctx, before.Log, receipts))
	db := testdb.Open(t, cfg.Database)
	cp := rewindVaultForReplay(t, db, records[0].Vault, before, newWitness)
	if cp.RestoredMS <= 0 {
		t.Fatalf("replacement witness checkpoint not stamped: %+v", cp)
	}

	path := "/api/vaults/" + records[0].Vault
	type result struct {
		vault.Head
		Restored bool `json:"restored"`
	}
	replay := func(dev *signer, in vault.Replay, want int) result {
		t.Helper()
		var got result
		f.decode(f.do(dev, "POST", path+"/replay", in, want), &got)
		return got
	}
	// Eve cannot reopen the vault with an empty replay or confirm it.
	replay(eveDevice, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp}, 409)
	replay(eveDevice, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, ConfirmHead: &before}, 403)
	// The manager confirms `before` explicitly.
	in := vaultclient.HistoryInput{
		Kind:       vault.Workspace,
		Invite:     vaultclient.Invitation{Vault: records[0].Vault, Owner: pin(manager, mgrKey.PublicKey())},
		Records:    records,
		Keys:       map[string]vaultclient.MemberKey{manager: mgrKey.PublicKey(), eve: eveKey.PublicKey()},
		Checkpoint: cp,
		WitnessKey: base64.StdEncoding.EncodeToString(newWitnessKey.Public().Bytes()),
		FirstOpen:  true,
	}
	batches := must(device.ConfirmReplay(in, before))
	if got := replay(mgr, batches[0], 200); got.Restored || got.Head != before {
		t.Fatalf("manager confirm after key rotation = %+v, want %+v", got, before)
	}
}

// Low #2 (review r3): when the witness lost heads (lost == true), only a manager at the
// relevant state may stage records at all — even at or below cp.Head — so a non-manager
// cannot overwrite/DELETE a manager's staged records above their batch.
func TestVaultLostWitnessNonManagerCannotStageOrDelete(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, st, cfg := setupTestServer(t)
	publisher, witnessKey := must(hybridsig.Generate()), must(hybridsig.Generate())
	witnessDB, marker := filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t)
	witness := must(vault.InitializeWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public()}
	srv := api.NewServer(cfg, st)
	f := recoveryFixture{t: t, srv: srv}
	origin := api.DeviceOriginForTest(srv)
	const mgrAUser, mgrBUser, eveUser = "usr_r4mgra", "usr_r4mgrb", "usr_r4eve"
	mgrADev := linkSigned(t, srv, loginAs(t, srv, st, "r4mgra", "user"), origin)
	mgrBDev := linkSigned(t, srv, loginAs(t, srv, st, "r4mgrb", "user"), origin)
	eveDev := linkSigned(t, srv, loginAs(t, srv, st, "r4eve", "user"), origin)
	mgrAKey, mgrBKey, eveKey := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity())
	f.do(mgrADev, "PUT", "/api/vault-keys", mgrAKey.PublicKey(), 204)
	f.do(mgrBDev, "PUT", "/api/vault-keys", mgrBKey.PublicKey(), 204)
	f.do(eveDev, "PUT", "/api/vault-keys", eveKey.PublicKey(), 204)
	sessA := must(vaultclient.NewSession(mgrAUser, drive.DefaultOrg, mgrAKey))
	d := st.Drive()

	var records []vault.Record
	keys := map[string]vaultclient.MemberKey{mgrAUser: mgrAKey.PublicKey(), mgrBUser: mgrBKey.PublicKey(), eveUser: eveKey.PublicKey()}
	commit := func(r vault.Record) vault.Head {
		t.Helper()
		head := must(d.CommitVaultRecord(ctx, mgrAUser, r))
		records = append(records, r)
		receipts := make([]vault.Receipt, len(records))
		for i, rec := range records {
			receipts[i] = must(vault.SignReceipt(publisher, head.Log, rec.Link()))
		}
		cp := must(witness.Advance(ctx, head.Log, receipts))
		h, seen := sessA.Head()
		in := vaultclient.HistoryInput{
			Kind:       vault.Workspace,
			Invite:     vaultclient.Invitation{Vault: records[0].Vault, Owner: pin(mgrAUser, mgrAKey.PublicKey())},
			Records:    records,
			Keys:       keys,
			Checkpoint: cp,
			WitnessKey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes()),
			FirstOpen:  !seen,
		}
		if seen {
			in.Pin = &h
		}
		must(sessA.OpenHistory(in))
		return head
	}
	// Seq 1: create (mgrA); Seq 2: add eve (editor); Seq 3: add mgrB (manager).
	seq1 := commit(must(sessA.CreateVault(vault.Workspace)))
	commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "add", Role: vault.Editor,
		Target: vaultclient.MemberPin{User: eveUser, Fingerprint: eveKey.PublicKey().Fingerprint()}, Key: eveKey.PublicKey(),
	})))
	seq3 := commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "add", Role: vault.Manager,
		Target: vaultclient.MemberPin{User: mgrBUser, Fingerprint: mgrBKey.PublicKey().Fingerprint()}, Key: mgrBKey.PublicKey(),
	})))

	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	backup := must(os.ReadFile(witnessDB)) // witness backup holds up to seq 3
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	// Seq 4: remove eve (lost in coordinated restore).
	seq4 := commit(must(sessA.ChangeMembership(vaultclient.MembershipChange{
		Action: "remove",
		Target: vaultclient.MemberPin{User: eveUser, Fingerprint: eveKey.PublicKey().Fingerprint()},
	})))

	// Coordinated restore: witness restored to seq 3 (lossy), KyDrive capsule rewound to seq 1.
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(witnessDB, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if r := must(vault.RestoreWitness(ctx, witnessDB, marker, witnessKey, publisher.Public())); !r.Lossy {
		t.Fatalf("restore = %+v", r)
	}
	witness = must(vault.OpenWitness(ctx, witnessDB, marker, witnessKey, publisher.Public()))
	t.Cleanup(func() { witness.Close() })
	db := testdb.Open(t, cfg.Database)
	cp := rewindVaultForReplay(t, db, records[0].Vault, seq1, witness)
	if cp.Head != seq3 || cp.RestoredMS == 0 {
		t.Fatalf("restored witness cp = %+v, want head %+v with RestoredMS > 0", cp, seq3)
	}

	path := "/api/vaults/" + records[0].Vault
	type result struct {
		vault.Head
		Restored bool `json:"restored"`
	}
	replay := func(dev *signer, in vault.Replay, want int) result {
		t.Helper()
		var got result
		f.decode(f.do(dev, "POST", path+"/replay", in, want), &got)
		return got
	}
	maxSeq := func() int64 {
		t.Helper()
		var seq int64
		if err := db.QueryRowContext(ctx, `SELECT MAX(sequence) FROM drive_vault_records WHERE org_id=? AND vault_id=?`, drive.DefaultOrg, records[0].Vault).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}

	allKeys := []vault.Key{vault.Key(mgrAKey.PublicKey())}
	// Manager A stages seq 2..4 without confirming yet.
	if got := replay(mgrADev, vault.Replay{Records: records[1:4], Keys: allKeys, Checkpoint: cp}, 200); !got.Restored || got.Head != seq1 {
		t.Fatalf("manager A staging = %+v", got)
	}
	if got := maxSeq(); got != seq4.Sequence {
		t.Fatalf("staged max seq = %d, want %d", got, seq4.Sequence)
	}

	// Non-manager Eve tries to stage seq 2 (below cp.Head) or seq 2..3 (at cp.Head), both
	// without and with Membership=&records[2]. Every attempt must be refused 403 and must NOT
	// DELETE manager A's staged records 3..4.
	replay(eveDev, vault.Replay{Records: records[1:2], Keys: allKeys, Checkpoint: cp}, 403)
	replay(eveDev, vault.Replay{Records: records[1:3], Keys: allKeys, Checkpoint: cp}, 403)
	replay(eveDev, vault.Replay{Records: records[1:2], Keys: allKeys, Checkpoint: cp, Membership: &records[2]}, 403)
	if got := maxSeq(); got != seq4.Sequence {
		t.Fatalf("non-manager deleted manager's staged records: max seq = %d, want %d", got, seq4.Sequence)
	}

	// Manager B (absent at seq 2, manager at cp.Head seq 3) can stage seq 2 using Membership=&records[2],
	// and Manager A can still confirm seq 4.
	if got := replay(mgrBDev, vault.Replay{Records: records[1:2], Keys: allKeys, Checkpoint: cp, Membership: &records[2]}, 200); !got.Restored {
		t.Fatalf("manager B staging earlier batch with Membership = %+v", got)
	}
	if got := replay(mgrADev, vault.Replay{Records: records[2:4], Keys: allKeys, Checkpoint: cp, ConfirmHead: &seq4}, 200); got.Restored || got.Head != seq4 {
		t.Fatalf("manager A confirm = %+v, want %+v", got, seq4)
	}
}
