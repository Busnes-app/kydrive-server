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
		in := vaultclient.HistoryInput{Invite: vaultclient.Invitation{Vault: records[0].Vault, Owner: pin(manager, mgrKey.PublicKey())},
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
	commit(must(device.CreateVault()))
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
	replay(eveDevice, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, Confirm: true}, 403)
	f.do(eveDevice, "POST", path+"/check", map[string]any{"checkpoint": cp, "edit": true}, 409)

	// The manager's device holds the removal. The witness names an older head, so the device
	// cannot open its own records; it confirms them instead.
	if _, err := device.OpenHistory(input(cp)); err == nil {
		t.Fatal("opened the device's head against an older checkpoint")
	}
	batches := must(device.ConfirmReplay(input(cp), before))
	if len(batches) != 1 || !batches[0].Confirm || len(batches[0].Records) != 1 {
		t.Fatalf("confirm batches = %+v", batches)
	}
	staged := batches[0]
	staged.Confirm = false
	if got := replay(mgr, staged, 200); !got.Restored || got.Head != before {
		t.Fatalf("an unconfirmed batch past the restored witness installed %+v", got)
	}
	if got := replay(mgr, batches[0], 200); got.Restored || got.Head != removed {
		t.Fatalf("confirmed replay = %+v, want %+v", got, removed)
	}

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
	replay(mgr, vault.Replay{Keys: []vault.Key{}, Checkpoint: cp, Confirm: true}, 409)
	batches[0].Checkpoint = cp
	// Nor can a different record at the witness's sequence be confirmed.
	fork := records[2]
	fork.State.NameIndex = append([]byte("another index "), fork.State.NameIndex...)
	forked := batches[0]
	forked.Records = []vault.Record{must(fork.Sign(signingKey(t, mgrKey)))}
	replay(mgr, forked, 409)
	if got := replay(mgr, batches[0], 200); got.Restored || got.Head != removed {
		t.Fatalf("confirmed replay to the witness's head = %+v", got)
	}
}
