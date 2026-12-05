package vaultclient

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
)

// Public links (docs/PUBLIC-LINKS.md): a copy of one file encrypted to a fresh age hybrid
// identity, the link key, whose text travels only in the URL fragment. The plaintext is an
// envelope: a 4-byte big-endian header length, the JSON header {"name": ...}, then the file.

// MaxLinkHeader bounds the envelope header an opener accepts.
const MaxLinkHeader = 4096

type linkHeader struct {
	Name string `json:"name"`
}

// LinkSealer encrypts one file to a fresh link key, piece by piece.
type LinkSealer struct {
	out bytes.Buffer
	w   io.WriteCloser
	err error
}

// BeginLinkSeal starts a link for a file called name. It returns the link key's text, which
// must never be sent to the server.
func BeginLinkSeal(name string) (*LinkSealer, string, error) {
	if !ValidName(name) {
		return nil, "", errors.New("Invalid file name")
	}
	key, err := age.GenerateHybridIdentity()
	if err != nil {
		return nil, "", err
	}
	header, err := json.Marshal(linkHeader{name})
	if err != nil {
		return nil, "", err
	}
	s := &LinkSealer{}
	if s.w, err = age.Encrypt(&s.out, key.Recipient()); err != nil {
		return nil, "", err
	}
	if _, err := s.w.Write(binary.BigEndian.AppendUint32(nil, uint32(len(header)))); err != nil {
		return nil, "", err
	}
	if _, err := s.w.Write(header); err != nil {
		return nil, "", err
	}
	return s, key.String(), nil
}

func (s *LinkSealer) drain() []byte {
	out := bytes.Clone(s.out.Bytes())
	s.out.Reset()
	return out
}

// Write encrypts p and returns the ciphertext ready so far (age holds back up to one chunk).
func (s *LinkSealer) Write(p []byte) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	if _, err := s.w.Write(p); err != nil {
		s.err = err
		return nil, err
	}
	return s.drain(), nil
}

// End returns the ciphertext's tail.
func (s *LinkSealer) End() ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	s.err = errors.New("This link upload has ended")
	if err := s.w.Close(); err != nil {
		return nil, err
	}
	return s.drain(), nil
}

// Close abandons the link.
func (s *LinkSealer) Close() { s.err = errors.New("This link upload has ended") }

// LinkOpener decrypts a link's ciphertext and returns the file's bytes without the envelope.
// The caller must discard all of it unless End succeeds: only End means age authenticated the
// whole stream, final chunk included, so a truncated download is refused there.
type LinkOpener struct {
	dec  *decryptor
	head []byte // the envelope read so far, until the header is complete
	name string
	err  error
}

var errLink = errors.New("This link's file did not decrypt")

// BeginLinkOpen starts opening a link's ciphertext with the key from its URL.
func BeginLinkOpen(key string) (*LinkOpener, error) {
	identity, err := age.ParseHybridIdentity(strings.ToUpper(strings.TrimSpace(key)))
	if err != nil {
		return nil, errors.New("This link is incomplete")
	}
	return &LinkOpener{dec: startDecrypt(identity)}, nil
}

// Write decrypts the next piece of ciphertext and returns the file bytes it completed.
func (o *LinkOpener) Write(p []byte) ([]byte, error) {
	if o.err != nil {
		return nil, o.err
	}
	if len(p) == 0 {
		return nil, nil
	}
	return o.next(p)
}

func (o *LinkOpener) next(p []byte) ([]byte, error) {
	plain, err := o.dec.next(p)
	if err == nil {
		plain, err = o.strip(plain)
	}
	if err != nil {
		o.err = errLink
		o.Close()
		return nil, o.err
	}
	return plain, nil
}

// strip takes the envelope header off the front of the plaintext.
func (o *LinkOpener) strip(plain []byte) ([]byte, error) {
	if o.name != "" {
		return plain, nil
	}
	o.head = append(o.head, plain...)
	if len(o.head) < 4 {
		return nil, nil
	}
	n := binary.BigEndian.Uint32(o.head)
	if n == 0 || n > MaxLinkHeader {
		return nil, errors.New("invalid link header length")
	}
	if len(o.head) < 4+int(n) {
		return nil, nil
	}
	var h linkHeader // unknown fields are left for later versions
	if raw := o.head[4 : 4+n]; !utf8.Valid(raw) || json.Unmarshal(raw, &h) != nil || !ValidName(h.Name) {
		return nil, errors.New("invalid link header")
	}
	rest := o.head[4+n:]
	o.name, o.head = h.Name, nil
	return rest, nil
}

// End finishes decryption. It returns the file's name and last bytes only if age
// authenticated the whole stream and the envelope was complete.
func (o *LinkOpener) End() (string, []byte, error) {
	if o.err != nil {
		return "", nil, o.err
	}
	last, err := o.next(nil)
	if err != nil {
		return "", nil, err
	}
	if o.name == "" {
		o.err = errLink
		return "", nil, o.err
	}
	o.err = errors.New("This link download has ended")
	return o.name, last, nil
}

// Close abandons the download and stops its goroutine.
func (o *LinkOpener) Close() {
	if o.err == nil {
		o.err = errAbandoned
	}
	o.dec.stop()
}
