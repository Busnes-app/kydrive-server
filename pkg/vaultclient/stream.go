package vaultclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Streaming revisions: the same manifest and checks as SealRevision and ReadRevision, for
// bodies of any size, in bounded memory. A failed sealer or opener stays failed.

// RevisionSealer encrypts a revision's plaintext piece by piece.
type RevisionSealer struct {
	session *Session
	doc     vault.Document
	in      RevisionInput
	out     bytes.Buffer
	w       io.WriteCloser
	hash    hash.Hash
	size    int64
	err     error
}

// BeginSeal starts a revision of in.File (in.Body must be empty) to the current generation.
func (b *Session) BeginSeal(in RevisionInput) (*RevisionSealer, error) {
	doc, err := b.currentDocument(in.File, true)
	if err != nil {
		return nil, err
	}
	if in.Number < 1 || len(in.Body) != 0 {
		return nil, errors.New("Invalid file revision")
	}
	s := &RevisionSealer{session: b, doc: doc, in: in, hash: sha256.New()}
	if s.w, err = age.Encrypt(&s.out, b.active.identity.Recipient()); err != nil {
		return nil, err
	}
	return s, nil
}

// drain returns the ciphertext produced so far, counted into the manifest's size and digest.
func (s *RevisionSealer) drain() ([]byte, error) {
	out := bytes.Clone(s.out.Bytes())
	s.out.Reset()
	s.hash.Write(out)
	s.size += int64(len(out))
	if s.size > vault.MaxRevisionBytes {
		s.err = errors.New("Encrypted vault revision exceeds the size limit")
		return nil, s.err
	}
	return out, nil
}

// Write encrypts p and returns the ciphertext ready so far (age holds back up to one chunk).
func (s *RevisionSealer) Write(p []byte) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	if _, err := s.w.Write(p); err != nil {
		s.err = err
		return nil, err
	}
	return s.drain()
}

// End returns the signed manifest over the whole ciphertext and the ciphertext's tail. It
// refuses when the checkpoint went stale or the vault head moved since BeginSeal.
func (s *RevisionSealer) End() (SealedRevision, error) {
	if s.err != nil {
		return SealedRevision{}, s.err
	}
	s.err = errors.New("This vault revision has ended")
	if err := s.w.Close(); err != nil {
		return SealedRevision{}, err
	}
	tail, err := s.drain()
	if err != nil {
		return SealedRevision{}, err
	}
	doc, err := s.session.currentDocument(s.in.File, true)
	if err != nil {
		return SealedRevision{}, err
	}
	if doc != s.doc {
		return SealedRevision{}, errors.New("The vault changed during the upload; seal the file again")
	}
	manifest := vault.Revision{Document: doc, Number: s.in.Number, Digest: hex.EncodeToString(s.hash.Sum(nil)), Size: s.size, Binding: s.in.Binding}
	if s.in.Auto {
		manifest.Auto, manifest.TimeMS = true, time.Now().UnixMilli()
	}
	manifest, err = manifest.Sign(s.session.signing)
	return SealedRevision{manifest, tail}, err
}

// Close abandons the revision.
func (s *RevisionSealer) Close() { s.err = errors.New("This vault revision has ended") }

// RevisionOpener decrypts a revision piece by piece after verifying its manifest. Plaintext it
// returns is authenticated by the generation key chunk by chunk, but the caller must discard
// all of it unless End succeeds: only End checks the whole ciphertext against the manifest.
type RevisionOpener struct {
	manifest vault.Revision
	hash     hash.Hash
	size     int64
	in       chan []byte // ciphertext for the decrypting goroutine; nil is the end
	out      chan opened // its plaintext, each time it needs input or stops
	running  bool
	err      error
}

type opened struct {
	plain []byte
	err   error
	done  bool
}

// BeginOpen verifies in.Manifest exactly as ReadRevision does, except the body it does not
// have yet (in.Body must be empty).
func (b *Session) BeginOpen(in RevisionRead) (*RevisionOpener, error) {
	if len(in.Body) != 0 {
		return nil, errors.New("Invalid file revision")
	}
	key, err := b.revisionKey(in, false)
	if err != nil {
		return nil, err
	}
	o := &RevisionOpener{manifest: in.Manifest, hash: sha256.New(), in: make(chan []byte), out: make(chan opened, 1), running: true}
	go o.decrypt(key)
	if _, err := o.step(); err != nil {
		return nil, err
	}
	return o, nil
}

// decrypt runs age on the pieces fed through o.in. It hands back plaintext whenever it needs
// more ciphertext, so each Write returns everything its piece made decryptable.
func (o *RevisionOpener) decrypt(key age.Identity) {
	f := &feed{o: o}
	r, err := age.Decrypt(f, key)
	if err == nil {
		buf := make([]byte, 64<<10)
		for err == nil {
			var n int
			n, err = r.Read(buf)
			f.plain = append(f.plain, buf[:n]...)
		}
		if err == io.EOF {
			err = nil
		}
	}
	o.out <- opened{f.plain, err, true}
}

type feed struct {
	o     *RevisionOpener
	cur   []byte
	plain []byte
	eof   bool
}

var errAbandoned = errors.New("The vault revision was abandoned")

func (f *feed) Read(p []byte) (int, error) {
	for len(f.cur) == 0 {
		if f.eof {
			return 0, io.EOF
		}
		f.o.out <- opened{plain: f.plain}
		f.plain = nil
		piece, ok := <-f.o.in
		if !ok {
			return 0, errAbandoned
		}
		f.cur, f.eof = piece, piece == nil
	}
	n := copy(p, f.cur)
	f.cur = f.cur[n:]
	return n, nil
}

// step waits for the goroutine to need input or stop.
func (o *RevisionOpener) step() ([]byte, error) {
	r := <-o.out
	if r.done {
		o.running = false
		if r.err != nil {
			o.err = errors.New("The vault revision did not decrypt")
		}
	}
	if o.err != nil {
		o.Close()
		return nil, o.err
	}
	return r.plain, nil
}

// Write decrypts the next piece of ciphertext and returns the plaintext it completed.
func (o *RevisionOpener) Write(p []byte) ([]byte, error) {
	if o.err != nil {
		return nil, o.err
	}
	o.hash.Write(p)
	o.size += int64(len(p))
	if o.size > o.manifest.Size || !o.running {
		o.err = errors.New("The vault revision is longer than its manifest")
		o.Close()
		return nil, o.err
	}
	if len(p) == 0 {
		return nil, nil
	}
	o.in <- p
	return o.step()
}

// End finishes decryption and returns the last plaintext, only if the whole ciphertext had the
// manifest's size and SHA-256.
func (o *RevisionOpener) End() ([]byte, error) {
	if o.err != nil {
		return nil, o.err
	}
	var last []byte
	if o.running {
		o.in <- nil
		var err error
		if last, err = o.step(); err != nil {
			return nil, err
		}
	}
	if o.size != o.manifest.Size || hex.EncodeToString(o.hash.Sum(nil)) != o.manifest.Digest {
		o.err = errors.New("The vault revision does not match its signed manifest")
		return nil, o.err
	}
	o.err = errors.New("This vault revision has ended")
	return last, nil
}

// Close abandons the revision and stops its goroutine.
func (o *RevisionOpener) Close() {
	if o.err == nil {
		o.err = errAbandoned
	}
	if o.running {
		o.running = false
		close(o.in)
		<-o.out
	}
}
