package specs_test

import (
	"crypto/sha256"
	"encoding/base32"
	"os"
	"strings"
	"testing"
)

// Exercise the two formulas in §2.2 directly. The client and KyIdentity
// implementations must run the same vectors against their own handoff paths.
func TestDesktopHandoffCodeBindsClientNonce(t *testing.T) {
	spec, err := os.ReadFile("2026-12-11-native-vault-clients.md")
	if err != nil {
		t.Fatal(err)
	}
	const domain = "kydrive-desktop-handoff-code-v1"
	encoding := base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ")
	type interaction struct {
		pk    [1216]byte
		nonce [32]byte
		fp    [32]byte
	}
	code := func(name string, ctx interaction) string {
		t.Helper()
		prefix := "`" + name + ` = crockford32(SHA-256("` + domain + `\x00" || `
		_, rest, found := strings.Cut(string(spec), prefix)
		fields, _, end := strings.Cut(rest, "))[:8]`")
		if !found || !end {
			t.Fatalf("missing %s formula", name)
		}
		h := sha256.New()
		h.Write([]byte(domain + "\x00"))
		for _, field := range strings.Split(fields, " || ") {
			switch name + ":" + field {
			case "handoff_code:keyring_pk", "expected:ctx.keyringPK":
				h.Write(ctx.pk[:])
			case "handoff_code:desktop_nonce", "expected:ctx.desktopNonce":
				h.Write(ctx.nonce[:])
			case "handoff_code:device_key_fp", "expected:ctx.deviceKeyFP":
				h.Write(ctx.fp[:])
			default:
				t.Fatalf("unexpected %s input %q", name, field)
			}
		}
		return encoding.EncodeToString(h.Sum(nil)[:5])
	}

	var desktop interaction
	desktop.pk[0], desktop.nonce[0], desktop.fp[0] = 1, 2, 3
	submitted := code("handoff_code", desktop)
	if submitted != "3SQY5K5C" {
		t.Errorf("desktop code = %q, want 3SQY5K5C", submitted)
	}
	if code("expected", desktop) != submitted {
		t.Fatal("KyIdentity rejected the matching desktop code")
	}
	for field, change := range map[string]func(*interaction){
		"desktop_nonce": func(i *interaction) { i.nonce[0]++ },
		"device_key_fp": func(i *interaction) { i.fp[0]++ },
		"keyring_pk":    func(i *interaction) { i.pk[0]++ },
	} {
		t.Run(field, func(t *testing.T) {
			server := desktop
			change(&server)
			if code("expected", server) == submitted {
				t.Errorf("server-initiated interaction accepted desktop code with different %s", field)
			}
		})
	}
}
