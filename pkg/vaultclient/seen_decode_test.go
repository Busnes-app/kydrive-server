//go:build !js

package vaultclient

import (
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// decodeSeen admits only canonical evidence, as encode writes it: CheckSeenFloors and
// HoldsEvidence search the items in order, so raw bytes holding unsorted or duplicate items,
// or a kind other than head (1) or record (2), are refused, not decoded into a slice they would
// search wrongly. The bytes are edited after encoding, bucket and count left valid.
func TestSeenDecodeRefusesNonCanonicalEvidence(t *testing.T) {
	t.Parallel()
	v := uuid.NewString()
	e := SeenEntry{Org: uuid.NewString(), User: "usr_a", Device: uuid.NewString(), Sequence: 2, Previous: vault.Digest([]byte("log")),
		Slots: []SeenSlot{slot(v, 1, 2, 0, "")},
		Evidence: []SeenEvidence{
			{Vault: v, Kind: EvidenceHead, Digest: vault.Digest([]byte("head"))},
			{Vault: v, Kind: EvidenceRecord, Digest: vault.Digest([]byte("record a"))},
			{Vault: v, Kind: EvidenceRecord, Digest: vault.Digest([]byte("record b"))},
		}}
	slices.SortFunc(e.Evidence, compareEvidence)
	encoded := must(e.encode())
	if got, err := decodeSeen(encoded); err != nil || !slices.Equal(got.Evidence, e.Evidence) {
		t.Fatalf("canonical evidence: %v", err)
	}
	start := len(encoded) - seenEvidenceBuckets[0]*seenEvidenceBytes
	kind := 16 // after the vault ID
	for name, edit := range map[string]func(b []byte){
		"unsorted kinds":   func(b []byte) { swapEvidence(b, start, 0, 1) },
		"unsorted digests": func(b []byte) { swapEvidence(b, start, 1, 2) },
		"duplicate": func(b []byte) {
			copy(b[start+2*seenEvidenceBytes:], b[start+seenEvidenceBytes:start+2*seenEvidenceBytes])
		},
		"kind 0": func(b []byte) { b[start+kind] = 0 },
		"kind 3": func(b []byte) { b[start+2*seenEvidenceBytes+kind] = 3 },
	} {
		bad := slices.Clone(encoded)
		edit(bad)
		if slices.Equal(bad, encoded) {
			t.Fatalf("%s: the edit changed nothing", name)
		}
		if _, err := decodeSeen(bad); err == nil {
			t.Errorf("%s evidence decoded", name)
		}
	}
}

// swapEvidence exchanges evidence items i and j of an encoding whose items start at start.
func swapEvidence(b []byte, start, i, j int) {
	a := slices.Clone(b[start+i*seenEvidenceBytes : start+(i+1)*seenEvidenceBytes])
	copy(b[start+i*seenEvidenceBytes:], b[start+j*seenEvidenceBytes:start+(j+1)*seenEvidenceBytes])
	copy(b[start+j*seenEvidenceBytes:], a)
}
