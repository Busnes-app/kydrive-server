package vaulttest

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// Test-only signer. vaultclient's record writer refuses entries that break the floor rule or
// sit at the wrong position, so the scenarios for those cases sign them here: a second,
// independent encoding of SeenEntry (pkg/vaultclient/seen.go), signed and sealed with the
// account's own keys exactly as a dishonest writer holding them would. TestForgeMatchesWriter
// keeps it in step with the writer. Never use it outside conformance fixtures.

const (
	forgeUserBytes      = 128
	forgeRecipientBytes = 2048
	forgeSlotBytes      = 16 + 2*(32+8+32) + 8 + 32 + 1
	forgeEvidenceBytes  = 16 + 1 + 32
	seenDomain          = "kydrive-seen-heads-v1"
)

var errForge = errors.New("vaulttest: entry cannot be encoded")

func forgeBucket(n int, buckets ...int) int {
	for _, b := range buckets {
		if n <= b {
			return b
		}
	}
	return 0
}

func forgeDigest(s string) []byte {
	if s == "" {
		return make([]byte, 32)
	}
	raw, _ := hex.DecodeString(s)
	return raw
}

func forgeID(s string) []byte {
	id := uuid.MustParse(s)
	return id[:]
}

func forgeU64(w *bytes.Buffer, v int64) { w.Write(binary.BigEndian.AppendUint64(nil, uint64(v))) }

func forgeHead(w *bytes.Buffer, h vault.Head) {
	w.Write(forgeDigest(h.Log))
	forgeU64(w, h.Sequence)
	w.Write(forgeDigest(h.Hash))
}

// forgeEncode is SeenEntry's fixed-width encoding without the writer's rules.
func forgeEncode(e vaultclient.SeenEntry) ([]byte, error) {
	bucket := forgeBucket(len(e.Slots), 16, 64, vaultclient.MaxSeenVaults)
	evidence := forgeBucket(len(e.Evidence), 64, 256, 1024, 4096, vaultclient.MaxSeenEvidence)
	if bucket == 0 || evidence == 0 || len(e.User) > forgeUserBytes {
		return nil, errForge
	}
	var w bytes.Buffer
	w.WriteString("KYSH")
	w.WriteByte(2)
	w.WriteByte(byte(e.Kind))
	if e.NoContinuity {
		w.WriteByte(1)
	} else {
		w.WriteByte(0)
	}
	w.Write(forgeID(e.Org))
	w.WriteByte(byte(len(e.User)))
	w.Write(append([]byte(e.User), make([]byte, forgeUserBytes-len(e.User))...))
	w.Write(forgeID(e.Device))
	forgeU64(&w, e.Log)
	forgeU64(&w, e.Sequence)
	w.Write(forgeDigest(e.Previous))
	forgeU64(&w, e.SeenRestoredMS)
	w.Write(forgeDigest(e.Cites))
	if e.Key == nil {
		w.Write(make([]byte, hybridsig.PublicKeyBytes+2+forgeRecipientBytes))
	} else {
		w.Write(e.Key.Signing)
		w.Write(binary.BigEndian.AppendUint16(nil, uint16(len(e.Key.Recipient))))
		w.Write(append([]byte(e.Key.Recipient), make([]byte, forgeRecipientBytes-len(e.Key.Recipient))...))
	}
	w.Write(binary.BigEndian.AppendUint16(nil, uint16(bucket)))
	w.Write(binary.BigEndian.AppendUint16(nil, uint16(len(e.Slots))))
	for _, s := range e.Slots {
		w.Write(forgeID(s.Vault))
		forgeHead(&w, s.Membership)
		forgeHead(&w, s.Feed)
		forgeU64(&w, s.Epoch)
		w.Write(forgeDigest(s.Via))
		if s.Held {
			w.WriteByte(1)
		} else {
			w.WriteByte(0)
		}
	}
	w.Write(make([]byte, (bucket-len(e.Slots))*forgeSlotBytes))
	w.Write(binary.BigEndian.AppendUint16(nil, uint16(evidence)))
	w.Write(binary.BigEndian.AppendUint16(nil, uint16(len(e.Evidence))))
	for _, v := range e.Evidence {
		w.Write(forgeID(v.Vault))
		w.WriteByte(byte(v.Kind))
		w.Write(forgeDigest(v.Digest))
	}
	w.Write(make([]byte, (evidence-len(e.Evidence))*forgeEvidenceBytes))
	return w.Bytes(), nil
}

// forgeSeen signs e with the identity in s and seals it to that identity and a discarded
// padding key, as the writer seals a normal entry.
func forgeSeen(s Secrets, e vaultclient.SeenEntry) (vaultclient.SeenLink, error) {
	encoded, err := forgeEncode(e)
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	signer, err := hybridsig.FromSeeds(s.ML, s.Ed)
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	sig, err := signer.Sign(seenDomain, encoded)
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	id, err := s.Identity()
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	own, err := age.ParseHybridRecipient(id.PublicKey().Recipient)
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	pad, err := age.GenerateHybridIdentity()
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, own, pad.Recipient())
	if err != nil {
		return vaultclient.SeenLink{}, err
	}
	if _, err := w.Write(append(encoded, sig...)); err != nil {
		return vaultclient.SeenLink{}, err
	}
	if err := w.Close(); err != nil {
		return vaultclient.SeenLink{}, err
	}
	return vaultclient.SeenLink{Link: vault.Link{Sequence: e.Sequence, Previous: e.Previous, Record: vault.Digest(out.Bytes())}, Sealed: out.Bytes()}, nil
}
