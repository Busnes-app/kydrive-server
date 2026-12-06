package vaultclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"filippo.io/age"
)

// sealLink seals plain in pieces and returns the ciphertext and the link key.
func sealLink(t *testing.T, name string, plain []byte) ([]byte, string) {
	t.Helper()
	s, key, err := BeginLinkSeal(name)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	for i, at := 0, 0; at < len(plain); i++ {
		n := min(pieces[i%len(pieces)], len(plain)-at)
		ct, err := s.Write(plain[at : at+n])
		if err != nil {
			t.Fatal(err)
		}
		out.Write(ct)
		at += n
	}
	tail, err := s.End()
	if err != nil {
		t.Fatal(err)
	}
	out.Write(tail)
	return out.Bytes(), key
}

// openLink opens ct in pieces and returns the name and plaintext End vouched for.
func openLink(key string, ct []byte, peak *uint64) (string, []byte, error) {
	o, err := BeginLinkOpen(key)
	if err != nil {
		return "", nil, err
	}
	var plain bytes.Buffer
	for i, at := 0, 0; at < len(ct); i++ {
		n := min(pieces[(i+2)%len(pieces)], len(ct)-at)
		out, err := o.Write(ct[at : at+n])
		if err != nil {
			return "", nil, err
		}
		plain.Write(out)
		at += n
		sample(peak)
	}
	name, last, err := o.End()
	if err != nil {
		return "", nil, err
	}
	plain.Write(last)
	return name, plain.Bytes(), nil
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.NewChaCha8([32]byte{byte(n), byte(n >> 8)}).Read(b)
	return b
}

func TestLinkRoundTrip(t *testing.T) {
	t.Parallel()
	for _, size := range []int{0, 1, 65536 - 21, 65536, 65537, 3 << 16, 5 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			plain := randomBytes(size)
			ct, key := sealLink(t, "Plan é 2026.pdf", plain)
			name, got, err := openLink(key, ct, nil)
			if err != nil || name != "Plan é 2026.pdf" || !bytes.Equal(got, plain) {
				t.Fatalf("opened %q, %d bytes, %v", name, len(got), err)
			}
			// The key and the name are never part of the ciphertext.
			for _, secret := range []string{key, strings.ToLower(key), key[len(key)-24:], "Plan é 2026"} {
				if bytes.Contains(ct, []byte(secret)) {
					t.Fatalf("the ciphertext carries %q", secret)
				}
			}
		})
	}
}

func TestLinkStreamsInBoundedMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 70 << 20
	var peak uint64
	runtime.GC()
	s, key, err := BeginLinkSeal("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	src, buf := rand.NewChaCha8([32]byte{7}), make([]byte, 1<<20)
	for left := size; left > 0; left -= len(buf) {
		src.Read(buf)
		out, err := s.Write(buf)
		if err != nil {
			t.Fatal(err)
		}
		f.Write(out)
		sample(&peak)
	}
	tail, _ := s.End()
	f.Write(tail)
	f.Seek(0, io.SeekStart)
	o, err := BeginLinkOpen(key)
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for {
		k, rerr := io.ReadFull(f, buf)
		out, err := o.Write(buf[:k])
		if err != nil {
			t.Fatal(err)
		}
		n += len(out)
		sample(&peak)
		if rerr != nil {
			break
		}
	}
	name, last, err := o.End()
	if err != nil || name != "big.bin" || n+len(last) != size {
		t.Fatalf("opened %q, %d bytes, %v", name, n+len(last), err)
	}
	// A whole-file buffer would be at least 70 MiB.
	if peak > 40<<20 {
		t.Fatalf("heap peaked at %d MiB", peak>>20)
	}
}

func TestLinkOpenRefuses(t *testing.T) {
	t.Parallel()
	plain := randomBytes(200000)
	ct, key := sealLink(t, "a.txt", plain)
	other, _ := age.GenerateHybridIdentity()
	cases := map[string]struct {
		key string
		ct  []byte
	}{
		"wrong key": {other.String(), ct},
		"truncated": {key, ct[:len(ct)-1]},
		// The envelope is 200020 bytes: three full 64 KiB chunks, then 3412 bytes and a tag.
		"final chunk dropped": {key, ct[:len(ct)-(200020-3*65536+16)]},
		"tampered":            {key, flip(ct, len(ct)/2)},
		"tampered tail":       {key, flip(ct, len(ct)-3)},
		"trailing data":       {key, append(bytes.Clone(ct), 0)},
		"empty":               {key, nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := openLink(c.key, c.ct, nil); err == nil {
				t.Fatal("opened")
			}
		})
	}
	for _, bad := range []string{"", "AGE-SECRET-KEY-1QQQ", "not a key"} {
		if _, err := BeginLinkOpen(bad); err == nil {
			t.Fatalf("key %q accepted", bad)
		}
	}
}

func flip(b []byte, i int) []byte {
	out := bytes.Clone(b)
	out[i] ^= 1
	return out
}

// envelope encrypts raw plaintext to a fresh key, as a sealer that broke the format would.
func envelope(t *testing.T, plain []byte) ([]byte, string) {
	t.Helper()
	id, _ := age.GenerateHybridIdentity()
	var out bytes.Buffer
	w, err := age.Encrypt(&out, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	w.Write(plain)
	w.Close()
	return out.Bytes(), id.String()
}

func TestLinkHeaderBounds(t *testing.T) {
	t.Parallel()
	head := func(n int, json string) []byte { return append(binary.BigEndian.AppendUint32(nil, uint32(n)), json...) }
	exact := func(json string) []byte { return head(len(json), json) }
	good := `{"name":"a.txt","later":1}`
	ct, key := envelope(t, append(exact(good), "body"...))
	if name, got, err := openLink(key, ct, nil); err != nil || name != "a.txt" || string(got) != "body" {
		t.Fatalf("a well-formed envelope: %q %q %v", name, got, err)
	}
	long := `{"name":"a.txt","pad":"` + strings.Repeat("x", MaxLinkHeader) + `"}`
	for name, plain := range map[string][]byte{
		"zero length":       head(0, ""),
		"oversized":         exact(long),
		"huge":              head(1<<31, good),
		"short length":      {0, 0},
		"header cut off":    head(len(good)+10, good),
		"malformed json":    exact("{nam:"),
		"not an object":     exact("[]"),
		"no name":           exact("{}"),
		"slash in name":     exact(`{"name":"a/b"}`),
		"dot dot":           exact(`{"name":".."}`),
		"nul in name":       exact(`{"name":"a\u0000"}`),
		"invalid utf8 name": exact(`{"name":"` + "\xff" + `"}`),
	} {
		t.Run(name, func(t *testing.T) {
			ct, key := envelope(t, plain)
			if _, _, err := openLink(key, ct, nil); err == nil {
				t.Fatal("opened")
			}
		})
	}
}

func TestLinkSealValidatesName(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00", strings.Repeat("n", 256), "\xff"} {
		if _, _, err := BeginLinkSeal(bad); err == nil {
			t.Fatalf("name %q accepted", bad)
		}
	}
	s, key, err := BeginLinkSeal(strings.Repeat("n", 255))
	if err != nil || s == nil || !strings.HasPrefix(key, "AGE-SECRET-KEY-PQ-1") {
		t.Fatalf("a 255-byte name: %v, key %.20s", err, key)
	}
	// Each link gets its own key.
	_, again, _ := BeginLinkSeal("n")
	if again == key {
		t.Fatal("a link key was reused")
	}
}
