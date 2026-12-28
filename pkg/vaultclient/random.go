package vaultclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"

	"filippo.io/age"
)

// OpenRandom opens a downloaded revision for reads at any position, in bounded memory. It gives
// plaintext only from the revision the confirmed tree records, and only after the whole
// ciphertext in src had its size and SHA-256. in.Body must be empty. It returns the reader and the
// plaintext's size.
//
// src must stay as it was checked: a caller keeps it where nobody else can write, and changing it
// later is not supported. A changed chunk then fails to authenticate when it is next decrypted; one
// the reader still remembers gives its checked plaintext without an error. The reader stays usable after the Session moves on: when access ends is the caller's to
// decide before each read.
func (b *Session) OpenRandom(t *Tree, in RevisionRead, src io.ReaderAt) (io.ReaderAt, int64, error) {
	if t == nil || !t.Confirmed() {
		return nil, 0, errors.New("The vault's files are not confirmed")
	}
	if src == nil || len(in.Body) != 0 {
		return nil, 0, errors.New("Invalid file revision")
	}
	// An older, validly signed revision served instead of this one is a rollback.
	if v, ok := t.Version(in.File, in.Number); !ok || !bytes.Equal(v.Unsigned(), in.Manifest.Unsigned()) {
		return nil, 0, errors.New("The file revision does not match the verified tree")
	}
	key, err := b.revisionKey(in, false)
	if err != nil {
		return nil, 0, err
	}
	size := in.Manifest.Size
	sum := sha256.New()
	// One byte more than the manifest's size, so a longer file is seen.
	n, err := io.Copy(sum, io.NewSectionReader(src, 0, size+1))
	if err != nil {
		return nil, 0, err
	}
	if n != size || hex.EncodeToString(sum.Sum(nil)) != in.Manifest.Digest {
		return nil, 0, errors.New("The vault revision does not match its signed manifest")
	}
	r, plain, err := age.DecryptReaderAt(src, size, key)
	if err != nil {
		return nil, 0, errors.New("The vault revision did not decrypt")
	}
	return r, plain, nil
}
