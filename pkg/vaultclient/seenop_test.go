package vaultclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// seenResetVector is testdata/seen-reset-op.json, a record reset signed by SeenResetOp. The same
// file is in KyIdentity-server (internal/api/testdata/seen-reset-op.json), whose
// TestKyDriveSeenResetOpVerifies checks it with KyIdentity's own reset verifier, so the two
// formats cannot drift apart. The seeds are a test key's.
type seenResetVector struct {
	Origin     string `json:"origin"`
	Sub        string `json:"sub"`
	Generation int64  `json:"generation"`
	ML         string `json:"ml_seed"`
	Ed         string `json:"ed_seed"`
	Key        string `json:"new_key"`
	Message    string `json:"message"`
	Signature  string `json:"signature"`
}

// TestSeenResetOpVector: SeenResetOp signs "reset" at the given generation over the key's own
// fingerprint, under kydrive-seen-heads-op-v1, exactly as the committed vector. Regenerate with
// KYDRIVE_UPDATE_SEEN_RESET=1 and copy the file to KyIdentity-server.
func TestSeenResetOpVector(t *testing.T) {
	const path = "testdata/seen-reset-op.json"
	if os.Getenv("KYDRIVE_UPDATE_SEEN_RESET") == "1" {
		id, err := GenerateIdentity()
		if err != nil {
			t.Fatal(err)
		}
		_, ml, ed := id.Secrets()
		v := seenResetVector{Origin: "https://identity.example", Sub: "8b0f5c1e-3d42-4a7b-9e61-2f0c7d9a5b13", Generation: 8,
			ML: base64.StdEncoding.EncodeToString(ml), Ed: base64.StdEncoding.EncodeToString(ed)}
		key, sig, err := SeenResetOp(id, v.Origin, v.Sub, v.Generation)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(key)
		msg, _ := SeenOpMessage("reset", v.Origin, v.Sub, v.Generation, hex.EncodeToString(sum[:]))
		v.Key, v.Message, v.Signature = base64.StdEncoding.EncodeToString(key), string(msg), base64.StdEncoding.EncodeToString(sig)
		out, _ := json.MarshalIndent(v, "", "  ")
		if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v seenResetVector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	ml, _ := base64.StdEncoding.DecodeString(v.ML)
	ed, _ := base64.StdEncoding.DecodeString(v.Ed)
	// Only the signing half signs a reset; the vector holds no age identity.
	signing, err := hybridsig.FromSeeds(ml, ed)
	if err != nil {
		t.Fatal(err)
	}
	id := &Identity{signing: signing}
	key, sig, err := SeenResetOp(id, v.Origin, v.Sub, v.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if base64.StdEncoding.EncodeToString(key) != v.Key {
		t.Fatal("SeenResetOp offers another key than the vector")
	}
	sum := sha256.Sum256(key)
	want := strings.Join([]string{"kydrive-seen-heads-op-v1", "reset", v.Origin, v.Sub, "8", hex.EncodeToString(sum[:])}, "|")
	msg, err := SeenOpMessage("reset", v.Origin, v.Sub, v.Generation, hex.EncodeToString(sum[:]))
	if err != nil || string(msg) != want || v.Message != want {
		t.Fatalf("message %q, vector %q, want %q", msg, v.Message, want)
	}
	pub, err := hybridsig.ParsePublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	committed, _ := base64.StdEncoding.DecodeString(v.Signature)
	for name, s := range map[string][]byte{"fresh": sig, "committed": committed} {
		if err := pub.Verify(SeenOpDomain, msg, s); err != nil {
			t.Fatalf("%s signature does not verify: %v", name, err)
		}
	}
	// The reset signs only this key's own fingerprint and refuses what KyIdentity would refuse.
	other, _ := SeenOpMessage("reset", v.Origin, v.Sub, v.Generation, strings.Repeat("0", 64))
	if pub.Verify(SeenOpDomain, other, sig) == nil || bytes.Equal(other, msg) {
		t.Fatal("a reset signature verifies over another fingerprint")
	}
	for _, bad := range []struct {
		origin, sub string
		generation  int64
	}{{"", v.Sub, 8}, {v.Origin, "a|b", 8}, {v.Origin, v.Sub, 0}} {
		if _, _, err := SeenResetOp(id, bad.origin, bad.sub, bad.generation); err == nil {
			t.Fatalf("SeenResetOp(%q, %q, %d) signed", bad.origin, bad.sub, bad.generation)
		}
	}
}
