package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// TestSeenSign: the KyIdentity request signature covers the token's hex SHA-256 as the page
// got it from KyDrive's relay, and nothing else stands in for it.
func TestSeenSign(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{device: key}
	sum := hexSum([]byte("access-token"))
	sign := func(token string) (map[string]string, error) {
		in, _ := json.Marshal(map[string]any{"Origin": "https://id.example.test", "Method": "PUT", "Path": "/api/v1/drive/seen-heads",
			"IfMatch": "h", "TokenSHA256": token, "Body": []byte("{}")})
		out, err := b.seenSign(in)
		if err != nil {
			return nil, err
		}
		return out.(map[string]string), nil
	}
	h, err := sign(sum)
	if err != nil {
		t.Fatal(err)
	}
	msg := strings.Join([]string{"kyidentity-seen-heads-request-v1", "https://id.example.test", "PUT", "/api/v1/drive/seen-heads",
		h["KyIdentity-Date"], h["KyIdentity-Nonce"], "h", hexSum([]byte("{}")), sum}, "|")
	digest := sha256.Sum256([]byte(msg))
	signature, _ := base64.StdEncoding.DecodeString(h["KyIdentity-Signature"])
	if !ecdsa.VerifyASN1(&key.PublicKey, digest[:], signature) {
		t.Fatal("the signature does not cover the token hash")
	}
	for _, bad := range []string{"", "access-token", strings.ToUpper(sum), sum[:62], sum + "00"} {
		if _, err := sign(bad); err == nil {
			t.Errorf("signed with token hash %q", bad)
		}
	}
}

// TestSeenOpReset: a reset signs only the record reset that keeps the unlocked key, over that
// key's own fingerprint at the generation given (KyIdentity docs/SEEN-HEADS.md, "Reset"); the
// page cannot name another fingerprint, and nothing signs before the key is unlocked.
func TestSeenOpReset(t *testing.T) {
	op := func(b *browser, fields []string, generation int64) (map[string]string, error) {
		in, _ := json.Marshal(map[string]any{"Op": "reset", "Origin": "https://id.example.test", "Sub": "sub-1", "Generation": generation, "Fields": fields})
		out, err := b.seenOp(in)
		if err != nil {
			return nil, err
		}
		return out.(map[string]string), nil
	}
	if _, err := op(&browser{}, nil, 3); err == nil {
		t.Fatal("signed a reset with no unlocked key")
	}
	id, err := vaultclient.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{identity: id}
	out, err := op(b, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := base64.StdEncoding.DecodeString(out["record_key"])
	sig, _ := base64.StdEncoding.DecodeString(out["signature"])
	pub, err := hybridsig.ParsePublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	msg := strings.Join([]string{"kydrive-seen-heads-op-v1", "reset", "https://id.example.test", "sub-1", "3", hexSum(key)}, "|")
	if err := pub.Verify("kydrive-seen-heads-op-v1", []byte(msg), sig); err != nil {
		t.Fatalf("the reset does not verify over the key's own fingerprint: %v", err)
	}
	for _, bad := range []struct {
		fields     []string
		generation int64
	}{{[]string{strings.Repeat("0", 64)}, 3}, {nil, 0}} {
		if _, err := op(b, bad.fields, bad.generation); err == nil {
			t.Errorf("signed a reset with fields %v at generation %d", bad.fields, bad.generation)
		}
	}
}
