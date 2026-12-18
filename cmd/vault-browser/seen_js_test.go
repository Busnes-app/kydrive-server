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
