//go:build !js

package vaultclient

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// markerPath is a marker path in a new owner-only directory, as the witness requires.
func markerPath(t *testing.T) string {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "marker")
}

// A witness restored from a backup signs its old head with a fresh time. A device pinned at
// the newer head refuses that history and a fork at its pin; a device with no pin cannot tell
// (the residual the rollback spec names). Once the receipts are forwarded the witness signs
// the true head again and the pinned device opens it.
func TestPinRefusesRolledBackWitness(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	org := uuid.NewString()
	witnessKey, publisher := must(hybridsig.Generate()), must(hybridsig.Generate())
	dir := t.TempDir()
	db, marker := filepath.Join(dir, "witness.db"), markerPath(t)
	witness := must(vault.InitializeWitness(ctx, db, marker, witnessKey, publisher.Public()))

	mgrID, memberID := mustIdentity(t), mustIdentity(t)
	mgr := must(NewSession("mgr", org, mgrID))
	create := must(mgr.CreateVault(vault.Workspace))
	keys := map[string]MemberKey{"mgr": mgrID.PublicKey(), "member": memberID.PublicKey()}
	invite := Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}}
	log := create.Link().Hash()
	forward := func(records []vault.Record) vault.Checkpoint {
		t.Helper()
		receipts := make([]vault.Receipt, len(records))
		for i, r := range records {
			receipts[i] = must(vault.SignReceipt(publisher, log, r.Link()))
		}
		return must(witness.Advance(ctx, log, receipts))
	}
	input := func(records []vault.Record, pin *vault.Head) HistoryInput {
		return HistoryInput{Kind: vault.Workspace, Invite: invite, Records: records, Keys: keys, Pin: pin, FirstOpen: pin == nil,
			WitnessKey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes()), Checkpoint: must(witness.Current(ctx, log))}
	}
	open := func(records []vault.Record, pin *vault.Head) error {
		t.Helper()
		_, err := mgr.OpenHistory(input(records, pin))
		return err
	}

	records := []vault.Record{create}
	forward(records)
	if err := open(records, nil); err != nil {
		t.Fatal(err)
	}
	add := must(mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{"member", memberID.PublicKey().Fingerprint()}, Key: memberID.PublicKey()}))
	records = append(records, add)
	forward(records)
	if err := open(records, nil); err != nil {
		t.Fatal(err)
	}
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	backup := must(os.ReadFile(db)) // the witness's backup, with the member still in
	witness = must(vault.OpenWitness(ctx, db, marker, witnessKey, publisher.Public()))
	remove := must(mgr.ChangeMembership(MembershipChange{Action: "remove", Target: MemberPin{"member", memberID.PublicKey().Fingerprint()}}))
	role := must(mgr.ChangeMembership(MembershipChange{Action: "role", Target: MemberPin{"member", memberID.PublicKey().Fingerprint()}, Role: vault.Reader}))
	records = append(records, remove)
	forward(records)
	if err := open(records, nil); err != nil {
		t.Fatal(err)
	}
	pin, ok := mgr.Head()
	if !ok || pin.Sequence != 3 {
		t.Fatalf("pin = %+v, %v", pin, ok)
	}

	// The witness database is put back from the backup and the restore accepted.
	if err := witness.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.RestoreWitness(ctx, db, marker, witnessKey, publisher.Public()); err != nil {
		t.Fatal(err)
	}
	witness = must(vault.OpenWitness(ctx, db, marker, witnessKey, publisher.Public()))
	defer witness.Close()

	// KyDrive serves the backup's log, which the restored witness signs fresh.
	old := records[:2]
	if err := open(old, &pin); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("pinned device opened the rolled-back head: %v", err)
	}
	// The Session remembers the head it opened, so even a caller that drops the pin is refused.
	if err := open(old, nil); err == nil || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("the Session reopened an older head than it opened before: %v", err)
	}
	// Leaving the pin out must be explicit.
	unpinned := input(old, nil)
	unpinned.FirstOpen = false
	if _, err := must(NewSession("mgr", org, mgrID)).OpenHistory(unpinned); err == nil || !strings.Contains(err.Error(), "FirstOpen") {
		t.Fatalf("opened without a pin or FirstOpen: %v", err)
	}
	// A new device has nothing to compare: the residual the rollback spec names.
	if _, err := must(NewSession("mgr", org, mgrID)).OpenHistory(input(old, nil)); err != nil {
		t.Fatalf("a device without a pin cannot detect the rollback, as the spec states: %v", err)
	}
	// A fork at the pinned sequence: a valid record, but not the one the device saw.
	forked := append(append([]vault.Record{}, old...), role)
	forward(forked)
	if err := open(forked, &pin); err == nil || !strings.Contains(err.Error(), "rolled back or forked") {
		t.Fatalf("pinned device opened a fork: %v", err)
	}

	verify := func(pin vault.Head) error {
		_, err := must(NewSession("mgr", org, mgrID)).VerifyHistory(HistoryInput{Kind: vault.Workspace, Invite: invite, Records: records, Keys: keys, Pin: &pin})
		return err
	}
	if err := verify(pin); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []vault.Head{
		{Log: log, Sequence: 3, Hash: create.Link().Hash()},
		{Log: log, Sequence: 2, Hash: remove.Link().Hash()}, // a fork below the head: the log moved on from another record 2
		{Log: strings.Repeat("0", 64), Sequence: 1, Hash: create.Link().Hash()},
		{Log: log, Sequence: 4, Hash: pin.Hash},
		{Log: log, Sequence: 0, Hash: pin.Hash},
	} {
		if err := verify(bad); err == nil {
			t.Fatalf("verified against pin %+v", bad)
		}
	}
}

// After an honest witness restore an intact KyDrive still holds every receipt: forwarding them
// gives the pinned device a checkpoint of the true head, which it opens.
func TestPinAcceptsHonestWitnessRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	org := uuid.NewString()
	witnessKey, publisher := must(hybridsig.Generate()), must(hybridsig.Generate())
	db, marker := filepath.Join(t.TempDir(), "witness.db"), markerPath(t)
	witness := must(vault.InitializeWitness(ctx, db, marker, witnessKey, publisher.Public()))
	mgrID, memberID := mustIdentity(t), mustIdentity(t)
	mgr := must(NewSession("mgr", org, mgrID))
	create := must(mgr.CreateVault(vault.Workspace))
	log := create.Link().Hash()
	keys := map[string]MemberKey{"mgr": mgrID.PublicKey(), "member": memberID.PublicKey()}
	in := func(records []vault.Record, pin *vault.Head) HistoryInput {
		return HistoryInput{Kind: vault.Workspace, Invite: Invitation{Vault: create.Vault, Owner: MemberPin{"mgr", mgrID.PublicKey().Fingerprint()}},
			Records: records, Keys: keys, Pin: pin, FirstOpen: pin == nil, WitnessKey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes())}
	}
	receipts := func(records []vault.Record) []vault.Receipt {
		out := make([]vault.Receipt, len(records))
		for i, r := range records {
			out[i] = must(vault.SignReceipt(publisher, log, r.Link()))
		}
		return out
	}
	records := []vault.Record{create}
	must(witness.Advance(ctx, log, receipts(records)))
	h := in(records, nil)
	h.Checkpoint = must(witness.Current(ctx, log))
	must(mgr.OpenHistory(h))
	witness.Close()
	backup := must(os.ReadFile(db))
	witness = must(vault.OpenWitness(ctx, db, marker, witnessKey, publisher.Public()))
	records = append(records, must(mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{"member", memberID.PublicKey().Fingerprint()}, Key: memberID.PublicKey()})))
	h = in(records, nil)
	h.Checkpoint = must(witness.Advance(ctx, log, receipts(records)))
	must(mgr.OpenHistory(h))
	pin, _ := mgr.Head()
	witness.Close()
	if err := os.WriteFile(db, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.RestoreWitness(ctx, db, marker, witnessKey, publisher.Public()); err != nil {
		t.Fatal(err)
	}
	witness = must(vault.OpenWitness(ctx, db, marker, witnessKey, publisher.Public()))
	defer witness.Close()

	h = in(records, &pin)
	h.Checkpoint = must(witness.Current(ctx, log)) // the restored, older head
	if _, err := mgr.OpenHistory(h); err == nil {
		t.Fatal("opened against a checkpoint of an older head")
	}
	h.Checkpoint = must(witness.Advance(ctx, log, receipts(records))) // the device forwards
	if _, err := mgr.OpenHistory(h); err != nil {
		t.Fatalf("honest restore: %v", err)
	}
}
