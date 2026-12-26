package vaultclient

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// pieces cycles through write sizes around age's 64 KiB chunk.
var pieces = []int{1, 4093, 65536, 65537, 1 << 20}

// roleVault is a treeVault with a reader too.
func roleVault(t *testing.T) (*treeVault, *Session) {
	t.Helper()
	v := newTreeVault(t)
	ri, _ := GenerateIdentity()
	rd, _ := NewSession("usr_rd", v.org, ri)
	v.keys["usr_rd"] = ri.PublicKey()
	add, err := v.mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{User: "usr_rd", Fingerprint: ri.PublicKey().Fingerprint()}, Key: ri.PublicKey(), Role: vault.Reader})
	if err != nil {
		t.Fatal(err)
	}
	v.commit(add)
	openTest(t, rd, v.records, v.keys)
	return v, rd
}

// treeAt is a tree on which r is its file's next version.
func treeAt(r vault.Revision) *Tree {
	t := NewTree(r.Vault)
	t.latest[r.File] = r.Number - 1
	return t
}

// sealStream seals size bytes of seeded plaintext in pieces into w.
func sealStream(b *Session, in RevisionInput, size int64, w io.Writer, peak *uint64) (vault.Revision, [32]byte, error) {
	plain := sha256.New()
	src := rand.NewChaCha8([32]byte{byte(size)})
	s, err := b.BeginSeal(in)
	if err != nil {
		return vault.Revision{}, [32]byte{}, err
	}
	buf := make([]byte, pieces[len(pieces)-1])
	for i, left := 0, size; left > 0; i++ {
		p := buf[:min(int64(pieces[i%len(pieces)]), left)]
		src.Read(p)
		plain.Write(p)
		left -= int64(len(p))
		out, err := s.Write(p)
		if err != nil {
			return vault.Revision{}, [32]byte{}, err
		}
		w.Write(out)
		sample(peak)
	}
	sealed, err := s.End()
	w.Write(sealed.Body)
	if err != nil {
		return vault.Revision{}, [32]byte{}, err
	}
	signed, err := b.SignRevision(treeAt(sealed.Manifest), sealed.Manifest)
	return signed, [32]byte(plain.Sum(nil)), err
}

// openStream opens ciphertext from r in pieces and returns the plaintext's digest and size.
func openStream(b *Session, in RevisionRead, r io.Reader, peak *uint64) ([32]byte, int64, error) {
	plain := sha256.New()
	var n int64
	o, err := b.BeginOpen(in)
	if err != nil {
		return [32]byte{}, 0, err
	}
	buf := make([]byte, pieces[len(pieces)-1])
	for i := 0; ; i++ {
		k, rerr := io.ReadFull(r, buf[:pieces[i%len(pieces)]])
		out, err := o.Write(buf[:k])
		if err != nil {
			return [32]byte{}, 0, err
		}
		plain.Write(out)
		n += int64(len(out))
		sample(peak)
		if rerr != nil {
			break
		}
	}
	last, err := o.End()
	if err != nil {
		return [32]byte{}, 0, err
	}
	plain.Write(last)
	return [32]byte(plain.Sum(nil)), n + int64(len(last)), nil
}

func sample(peak *uint64) {
	if peak == nil {
		return
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	*peak = max(*peak, m.HeapAlloc)
}

func TestStreamRevisionRoundTrip(t *testing.T) {
	v, rd := roleVault(t)
	for i, size := range []int64{0, 1, 65535, 65536, 65537, 2 << 16, 70 << 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			file := uuid.NewString()
			path := filepath.Join(t.TempDir(), "body")
			f, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var peak uint64
			runtime.GC()
			manifest, want, err := sealStream(v.ed, RevisionInput{File: file, Number: int64(i + 1)}, size, f, &peak)
			if err != nil {
				t.Fatal(err)
			}
			if st, _ := f.Stat(); st.Size() != manifest.Size || manifest.Verify(v.ed.signing.Public()) != nil {
				t.Fatalf("ciphertext %d bytes, manifest %d", st.Size(), manifest.Size)
			}
			if got := PlainSize(manifest.Size); got != size {
				t.Fatalf("PlainSize(%d) = %d, sealed %d", manifest.Size, got, size)
			}
			for _, reader := range []*Session{v.mgr, rd} {
				f.Seek(0, io.SeekStart)
				got, n, err := openStream(reader, RevisionRead{File: file, Number: int64(i + 1), Manifest: manifest}, f, &peak)
				if err != nil || got != want || n != size {
					t.Fatalf("opened %d bytes, error %v, match %v", n, err, got == want)
				}
			}
			// A whole-file buffer would be at least 70 MiB.
			t.Logf("heap peak %d MiB", peak>>20)
			if size > 64<<20 && peak > 40<<20 {
				t.Fatalf("heap peaked at %d MiB", peak>>20)
			}
		})
	}
}

func TestStreamMatchesWholeRevisions(t *testing.T) {
	t.Parallel()
	v, _ := roleVault(t)
	file := uuid.NewString()
	body := bytes.Repeat([]byte("vault "), 30000)
	sealed, err := v.ed.SealRevision(RevisionInput{File: file, Number: 1, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	sealed.Manifest = must(v.ed.SignRevision(treeAt(sealed.Manifest), sealed.Manifest))
	read := RevisionRead{File: file, Number: 1, Manifest: sealed.Manifest}
	got, n, err := openStream(v.mgr, read, bytes.NewReader(sealed.Body), nil)
	if err != nil || got != sha256.Sum256(body) || n != int64(len(body)) {
		t.Fatalf("a SealRevision body did not stream open: %v", err)
	}
	var ciphertext bytes.Buffer
	manifest, want, err := sealStream(v.ed, RevisionInput{File: file, Number: 2, Auto: true}, 200000, &ciphertext, nil)
	if err != nil || !manifest.Auto || manifest.TimeMS == 0 {
		t.Fatalf("auto manifest %+v, %v", manifest, err)
	}
	plain, err := v.mgr.ReadRevision(RevisionRead{File: file, Number: 2, Manifest: manifest, Body: ciphertext.Bytes()})
	if err != nil || sha256.Sum256(plain) != want {
		t.Fatalf("ReadRevision refused a streamed revision: %v", err)
	}
}

func TestStreamOpenRefuses(t *testing.T) {
	t.Parallel()
	v, rd := roleVault(t)
	file := uuid.NewString()
	var ciphertext bytes.Buffer
	manifest, _, err := sealStream(v.ed, RevisionInput{File: file, Number: 1}, 3<<16+5, &ciphertext, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := ciphertext.Bytes()
	outsider, _ := hybridsig.Generate()
	resign := func(m vault.Revision, key *hybridsig.PrivateKey) vault.Revision {
		m, err := m.Sign(key)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	edit := func(f func(*vault.Revision)) vault.Revision {
		m := manifest
		f(&m)
		return resign(m, v.ed.signing)
	}
	tampered := bytes.Clone(body)
	tampered[len(body)/2] ^= 1
	sum := sha256.Sum256([]byte("other"))
	cases := []struct {
		name    string
		in      RevisionRead
		body    []byte
		atBegin bool
	}{
		{"tampered byte", RevisionRead{File: file, Number: 1, Manifest: manifest}, tampered, false},
		{"truncated", RevisionRead{File: file, Number: 1, Manifest: manifest}, body[:len(body)-20], false},
		{"truncated at a chunk", RevisionRead{File: file, Number: 1, Manifest: manifest}, body[:len(body)-21], false},
		{"trailing byte", RevisionRead{File: file, Number: 1, Manifest: manifest}, append(bytes.Clone(body), 0), false},
		{"wrong digest", RevisionRead{File: file, Number: 1, Manifest: edit(func(m *vault.Revision) { m.Digest = fmt.Sprintf("%x", sum) })}, body, false},
		{"longer size", RevisionRead{File: file, Number: 1, Manifest: edit(func(m *vault.Revision) { m.Size++ })}, body, false},
		{"shorter size", RevisionRead{File: file, Number: 1, Manifest: edit(func(m *vault.Revision) { m.Size-- })}, body, false},
		{"non-member signer", RevisionRead{File: file, Number: 1, Manifest: func() vault.Revision {
			m := manifest
			m.Signer = "usr_out"
			return resign(m, outsider)
		}()}, body, true},
		{"forged member signature", RevisionRead{File: file, Number: 1, Manifest: resign(manifest, outsider)}, body, true},
		{"reader signer", RevisionRead{File: file, Number: 1, Manifest: func() vault.Revision {
			m := manifest
			m.Signer = "usr_rd"
			return resign(m, rd.signing)
		}()}, body, true},
		{"wrong file", RevisionRead{File: uuid.NewString(), Number: 1, Manifest: manifest}, body, true},
		{"wrong number", RevisionRead{File: file, Number: 2, Manifest: manifest}, body, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o, err := v.mgr.BeginOpen(c.in)
			if (err != nil) != c.atBegin {
				t.Fatalf("BeginOpen error %v, want refusal %v", err, c.atBegin)
			}
			if o != nil {
				o.Close()
			}
			if _, _, err := openStream(v.mgr, c.in, bytes.NewReader(c.body), nil); err == nil {
				t.Fatal("a bad revision opened")
			}
			c.in.Body = c.body
			if _, err := v.mgr.ReadRevision(c.in); err == nil {
				t.Fatal("ReadRevision accepted a bad revision")
			}
		})
	}
	// Abandoning an opener mid-stream stops it.
	o, err := v.mgr.BeginOpen(RevisionRead{File: file, Number: 1, Manifest: manifest})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Write(body[:100]); err != nil {
		t.Fatal(err)
	}
	o.Close()
	if _, err := o.End(); err == nil {
		t.Fatal("an abandoned opener ended")
	}
}

func TestStreamSealRefuses(t *testing.T) {
	t.Parallel()
	v, rd := roleVault(t)
	file := uuid.NewString()
	stale := time.Now().Add(-vault.MaxCheckpointAge).UnixMilli()
	for _, in := range []RevisionInput{{File: file}, {File: file, Number: 1, Body: []byte("x")}, {File: "x", Number: 1}} {
		if _, err := v.ed.BeginSeal(in); err == nil {
			t.Fatalf("sealed %+v", in)
		}
	}
	if _, err := rd.BeginSeal(RevisionInput{File: file, Number: 1}); err == nil {
		t.Fatal("a reader began a revision")
	}

	fresh := v.ed.active.checkpoint
	v.ed.active.checkpoint.IssuedMS = stale
	if _, err := v.ed.BeginSeal(RevisionInput{File: file, Number: 1}); err == nil {
		t.Fatal("began a revision on a stale checkpoint")
	}
	v.ed.active.checkpoint = fresh
	s, err := v.ed.BeginSeal(RevisionInput{File: file, Number: 1})
	if err != nil {
		t.Fatal(err)
	}
	s.Write([]byte("hello"))
	v.ed.active.checkpoint.IssuedMS = stale
	old := must(s.End())
	if _, err := v.ed.SignRevision(treeAt(old.Manifest), old.Manifest); err == nil {
		t.Fatal("signed a revision on a stale checkpoint")
	}
	v.ed.active.checkpoint = fresh

	// The head moves (a member is added, which keeps the key) between begin and end.
	s, err = v.ed.BeginSeal(RevisionInput{File: file, Number: 1})
	if err != nil {
		t.Fatal(err)
	}
	oi, _ := GenerateIdentity()
	v.keys["usr_other"] = oi.PublicKey()
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{User: "usr_other", Fingerprint: oi.PublicKey().Fingerprint()}, Key: oi.PublicKey(), Role: vault.Reader})))
	sealed := must(s.End())
	signed, err := v.ed.SignRevision(treeAt(sealed.Manifest), sealed.Manifest)
	if err != nil || signed.Head != v.ed.active.head || signed.Head == sealed.Manifest.Head || signed.Digest != sealed.Manifest.Digest {
		t.Fatalf("after a membership change: %+v, %v", signed.Head, err)
	}
	for name, spoil := range map[string]func(*vault.Revision){"another head for its rooms": func(r *vault.Revision) { r.Binding = vault.Digest([]byte("rooms")) }, "another key": func(r *vault.Revision) { r.Generation++ }} {
		r := sealed.Manifest
		spoil(&r)
		if _, err := v.ed.SignRevision(treeAt(r), r); !errors.Is(err, ErrRekeyed) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	taken := treeAt(sealed.Manifest)
	taken.latest[file] = 1
	if _, err := v.ed.SignRevision(taken, sealed.Manifest); !errors.Is(err, ErrRevisionTaken) {
		t.Fatalf("a number that is taken: %v", err)
	}
	// A new role changes the key.
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "role", Target: MemberPin{User: "usr_rd"}, Role: vault.Editor})))
	if _, err := v.ed.SignRevision(treeAt(sealed.Manifest), sealed.Manifest); !errors.Is(err, ErrRekeyed) {
		t.Fatalf("after the key changed: %v", err)
	}
	if _, err := s.Write([]byte("x")); err == nil {
		t.Fatal("an ended sealer took more data")
	}
}

func TestMembershipRoles(t *testing.T) {
	t.Parallel()
	v, rd := roleVault(t)
	if m, _ := v.records[len(v.records)-1].State.Member("usr_rd"); m.Role != vault.Reader {
		t.Fatalf("added as %q", m.Role)
	}
	if m, _ := v.records[1].State.Member("usr_ed"); m.Role != vault.Editor {
		t.Fatalf("an add without a role gave %q", m.Role)
	}
	oi, _ := GenerateIdentity()
	pin := MemberPin{User: "usr_other", Fingerprint: oi.PublicKey().Fingerprint()}
	if _, err := v.mgr.ChangeMembership(MembershipChange{Action: "add", Target: pin, Key: oi.PublicKey(), Role: "owner"}); err == nil {
		t.Fatal("added with an unknown role")
	}
	for _, in := range []MembershipChange{
		{Action: "role", Target: MemberPin{User: "usr_rd"}, Role: vault.Reader},
		{Action: "role", Target: MemberPin{User: "usr_rd"}, Role: ""},
		{Action: "role", Target: MemberPin{User: "usr_other"}, Role: vault.Editor},
	} {
		if _, err := v.mgr.ChangeMembership(in); err == nil {
			t.Fatalf("changed %+v", in)
		}
	}
	if _, err := v.ed.ChangeMembership(MembershipChange{Action: "role", Target: MemberPin{User: "usr_rd"}, Role: vault.Editor}); err == nil {
		t.Fatal("an editor changed a role")
	}

	// A reader cannot write.
	if _, err := rd.SealRevision(RevisionInput{File: uuid.NewString(), Number: 1, Body: []byte("x")}); err == nil {
		t.Fatal("a reader sealed a revision")
	}
	if _, err := rd.SignTreeChange(NewTree(v.records[0].Vault), TreeChange{Action: Create, Kind: FileItem, Item: uuid.NewString(), Name: "a"}); err == nil {
		t.Fatal("a reader signed a tree change")
	}

	before := v.records[len(v.records)-1]
	promote, err := v.mgr.ChangeMembership(MembershipChange{Action: "role", Target: MemberPin{User: "usr_rd"}, Role: vault.Editor})
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Workspace.Verify(&before, promote, v.mgr.signing.Public()); err != nil || promote.State.Generation != before.State.Generation+1 {
		t.Fatalf("VerifyRecord: %v, generation %d", err, promote.State.Generation)
	}
	v.commit(promote)
	openTest(t, rd, v.records, v.keys) // replays every record through VerifyRecord
	if _, err := rd.SealRevision(RevisionInput{File: uuid.NewString(), Number: 1, Body: []byte("x")}); err != nil {
		t.Fatalf("a promoted member cannot write: %v", err)
	}
	demote, err := v.mgr.ChangeMembership(MembershipChange{Action: "role", Target: MemberPin{User: "usr_rd"}, Role: vault.Reader})
	if err != nil {
		t.Fatal(err)
	}
	v.commit(demote)
	openTest(t, rd, v.records, v.keys)
	if _, err := rd.BeginSeal(RevisionInput{File: uuid.NewString(), Number: 1}); err == nil {
		t.Fatal("a demoted member began a revision")
	}
}

// A file sealed again has nothing of the first try: a page does so when the key changed meanwhile.
func TestSealAgainIsFresh(t *testing.T) {
	v := newTreeVault(t)
	file := uuid.NewString()
	seal := func() ([]byte, SealedRevision) {
		s, err := v.ed.BeginSeal(RevisionInput{File: file, Number: 1})
		if err != nil {
			t.Fatal(err)
		}
		out, err := s.Write(bytes.Repeat([]byte("private"), 20_000))
		if err != nil {
			t.Fatal(err)
		}
		end, err := s.End()
		if err != nil {
			t.Fatal(err)
		}
		return append(out, end.Body...), end
	}
	a, first := seal()
	b, second := seal()
	if first.Manifest.Digest == second.Manifest.Digest {
		t.Fatal("two seals share a manifest")
	}
	// The recipient's stanza holds the file key, and each 64 KiB chunk is sealed under a key of its own.
	at := bytes.Index(a, []byte("\n--- "))
	if at < 0 || bytes.Equal(a[:at], b[:at]) || bytes.Equal(a[len(a)-1000:], b[len(b)-1000:]) {
		t.Fatal("two seals share a key")
	}
}
