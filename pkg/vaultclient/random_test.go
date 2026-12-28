package vaultclient

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// confirmedAt is a confirmed tree that records r.
func confirmedAt(r vault.Revision) *Tree {
	t := NewTree(r.Vault)
	r.Signature = nil
	t.versions[r.File] = []vault.Revision{r}
	t.confirmed = true
	return t
}

// sealed is a revision of body with its signed manifest, sealed by the vault's editor.
func (v *treeVault) sealed(t *testing.T, file string, number int64, body []byte) SealedRevision {
	t.Helper()
	s, err := v.ed.SealRevision(RevisionInput{File: file, Number: number, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	s.Manifest = must(v.ed.SignRevision(treeAt(s.Manifest), s.Manifest))
	return s
}

func TestOpenRandomReadsAnywhere(t *testing.T) {
	t.Parallel()
	v, rd := roleVault(t)
	const chunk = 64 << 10
	for _, size := range []int{0, 1, chunk - 1, chunk, chunk + 1, 3*chunk + 5} {
		body := make([]byte, size)
		for i := range body {
			body[i] = byte(i * 7 >> 3)
		}
		file := uuid.NewString()
		s := v.sealed(t, file, 1, body)
		r, n, err := rd.OpenRandom(confirmedAt(s.Manifest), RevisionRead{File: file, Number: 1, Manifest: s.Manifest}, bytes.NewReader(s.Body))
		if err != nil || n != int64(size) {
			t.Fatalf("%d bytes: opened as %d, %v", size, n, err)
		}
		for _, off := range []int{2 * chunk, chunk - 3, chunk, 0, size - 1, size} {
			for _, length := range []int{1, 10, chunk, 2*chunk + 1} {
				if off < 0 || off > size {
					continue
				}
				got := make([]byte, length)
				k, err := r.ReadAt(got, int64(off))
				want := body[off:min(size, off+length)]
				if !bytes.Equal(got[:k], want) || err != nil && !errors.Is(err, io.EOF) || k < length && err == nil {
					t.Fatalf("%d bytes, read %d at %d: %d bytes, %v", size, length, off, k, err)
				}
			}
		}
	}
}

func TestOpenRandomRefuses(t *testing.T) {
	t.Parallel()
	v, rd := roleVault(t)
	file := uuid.NewString()
	body := bytes.Repeat([]byte("vault "), 40000)
	first, second := v.sealed(t, file, 1, body), v.sealed(t, file, 1, append(bytes.Clone(body), '!'))
	good := RevisionRead{File: file, Number: 1, Manifest: first.Manifest}
	unconfirmed := confirmedAt(first.Manifest)
	unconfirmed.confirmed = false
	changed := bytes.Clone(first.Body)
	changed[len(changed)/2] ^= 1
	forged := first.Manifest
	forged.Signature = second.Manifest.Signature
	empty := NewTree(first.Manifest.Vault)
	empty.confirmed = true
	whole := good
	whole.Body = first.Body
	for _, c := range []struct {
		name string
		tree *Tree
		in   RevisionRead
		body []byte
	}{
		{"no tree", nil, good, first.Body},
		{"a tree nobody confirmed", unconfirmed, good, first.Body},
		{"a file the tree does not hold", empty, good, first.Body},
		{"another signed revision than the tree's", confirmedAt(first.Manifest), RevisionRead{File: file, Number: 1, Manifest: second.Manifest}, second.Body},
		{"a signature that is not this manifest's", confirmedAt(first.Manifest), RevisionRead{File: file, Number: 1, Manifest: forged}, first.Body},
		{"another number", confirmedAt(first.Manifest), RevisionRead{File: file, Number: 2, Manifest: first.Manifest}, first.Body},
		{"a body in the request", confirmedAt(first.Manifest), whole, first.Body},
		{"a changed byte", confirmedAt(first.Manifest), good, changed},
		{"a missing byte", confirmedAt(first.Manifest), good, first.Body[:len(first.Body)-1]},
		{"a byte too many", confirmedAt(first.Manifest), good, append(bytes.Clone(first.Body), 0)},
		{"another revision's ciphertext", confirmedAt(first.Manifest), good, second.Body},
		{"nothing", confirmedAt(first.Manifest), good, nil},
	} {
		if r, _, err := rd.OpenRandom(c.tree, c.in, bytes.NewReader(c.body)); err == nil || r != nil {
			t.Errorf("%s was opened", c.name)
		}
	}
	if r, _, err := rd.OpenRandom(confirmedAt(first.Manifest), good, nil); err == nil || r != nil {
		t.Error("no source was opened")
	}
	if _, _, err := rd.OpenRandom(confirmedAt(first.Manifest), good, bytes.NewReader(first.Body)); err != nil {
		t.Fatal(err)
	}
}

// A chunk that changes after the check is an error, and the ones around it still open.
func TestOpenRandomChangedLater(t *testing.T) {
	t.Parallel()
	v, rd := roleVault(t)
	file := uuid.NewString()
	body := bytes.Repeat([]byte("vault "), 60000)
	s := v.sealed(t, file, 1, body)
	r, _, err := rd.OpenRandom(confirmedAt(s.Manifest), RevisionRead{File: file, Number: 1, Manifest: s.Manifest}, bytes.NewReader(s.Body))
	if err != nil {
		t.Fatal(err)
	}
	s.Body[len(s.Body)/2] ^= 1
	buf := make([]byte, 100)
	if n, err := r.ReadAt(buf, int64(len(body)/2)); err == nil || n != 0 {
		t.Fatalf("a changed chunk gave %d bytes", n)
	}
	if n, err := r.ReadAt(buf, 0); err != nil || !bytes.Equal(buf[:n], body[:100]) {
		t.Fatalf("an unchanged chunk: %v", err)
	}
}
