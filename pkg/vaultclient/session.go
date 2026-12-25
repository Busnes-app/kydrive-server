// Package vaultclient verifies vault membership and keeps revision and editor cryptography on the client.
package vaultclient

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// Identity is an account's vault key pair. The caller owns durable secret storage.
type Identity struct {
	member  *age.HybridIdentity
	signing *hybridsig.PrivateKey
}

// MemberKey contains only the public account keys.
type MemberKey struct {
	Recipient string `json:"recipient"`
	Signing   []byte `json:"signing"`
}

func GenerateIdentity() (*Identity, error) {
	member, err := age.GenerateHybridIdentity()
	if err != nil {
		return nil, err
	}
	signing, err := hybridsig.Generate()
	if err != nil {
		return nil, err
	}
	return &Identity{member, signing}, nil
}

// RestoreIdentity opens credentials read from the client's own keystore.
func RestoreIdentity(recipient string, ml, ed []byte) (*Identity, error) {
	member, err := age.ParseHybridIdentity(recipient)
	if err != nil {
		return nil, errors.New("invalid stored vault identity")
	}
	signing, err := hybridsig.FromSeeds(ml, ed)
	if err != nil {
		return nil, errors.New("invalid stored vault signing key")
	}
	return &Identity{member, signing}, nil
}

// Secrets returns private key material for protected, device-local storage only.
func (i *Identity) Secrets() (recipient string, ml, ed []byte) {
	ml, ed = i.signing.Seeds()
	return i.member.String(), ml, ed
}

// Seal encrypts data to the account's own key, for state a client keeps until it is sent.
func (i *Identity) Seal(data []byte) ([]byte, error) {
	var out bytes.Buffer
	w, err := age.Encrypt(&out, i.member.Recipient())
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Open decrypts what Seal made, up to limit bytes.
func (i *Identity) Open(sealed []byte, limit int64) ([]byte, error) {
	r, err := age.Decrypt(bytes.NewReader(sealed), i.member)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("Invalid sealed data")
	}
	return data, nil
}

func (i *Identity) PublicKey() MemberKey {
	return MemberKey{i.member.Recipient().String(), i.signing.Public().Bytes()}
}

// Session holds one verified open vault. Its caller serializes operations.
type Session struct {
	user, org string
	member    *age.HybridIdentity
	signing   *hybridsig.PrivateKey
	active    *openVault
	floor     map[string]vault.Head // per vault, the newest head this Session opened
	feedFloor map[string]vault.Head // per vault, the newest feed head CheckFeed accepted
	witnessed int64                 // the newest IssuedMS verifyCheckpoint accepted
}

func NewSession(user, org string, identity *Identity) (*Session, error) {
	if !vault.ValidUserID(user) || !vault.ID(org) || identity == nil || identity.member == nil || identity.signing == nil {
		return nil, errors.New("invalid vault account or identity")
	}
	return &Session{user: user, org: org, member: identity.member, signing: identity.signing}, nil
}

func (b *Session) publicKey() MemberKey {
	return MemberKey{b.member.Recipient().String(), b.signing.Public().Bytes()}
}

// VerifyHistory identifies the exact head the caller must obtain from its pinned witness.
func (b *Session) VerifyHistory(in HistoryInput) (Head, error) {
	checked, err := b.verifyHistory(in)
	return checked.head, err
}

// ErrClock: a checkpoint's signature and head are right and only its date does not fit this
// device's clock (vault.ErrClock). The user sets the clock and tries again.
var ErrClock = vault.ErrClock

var errCheckpoint = errors.New("The vault witness checkpoint did not verify")

// OldAnswer: cp is over a minute older than the newest checkpoint date this device accepted since
// it started (newest, 0 for none), so a date refused then is no clock's fault: a newer one passed.
// It can't tell the newest one itself, handed out again once its 5 minutes are over: with a Date
// header to match, that is told as the clock. It stays refused, and a server gets as far by not
// answering. All witnesses of a deployment are taken to agree within that minute.
func OldAnswer(cp vault.Checkpoint, newest int64) bool {
	return cp.IssuedMS < newest-time.Minute.Milliseconds()
}

// Witnessed is the newest checkpoint date this Session accepted or was told of, 0 for none.
func (b *Session) Witnessed() int64 { return b.witnessed }

// RaiseWitnessed tells the Session of a date the device accepted elsewhere since it started: in an
// earlier Session, or from the seen-heads witness. Witnessed never goes down.
func (b *Session) RaiseWitnessed(issuedMS int64) { b.witnessed = max(b.witnessed, issuedMS) }

// verifyCheckpoint is vault.VerifyCheckpoint now, with ErrClock only where the clock can be the
// reason (OldAnswer). A caller with refusals of its own to make returns ErrClock after them, so
// that it means that nothing but the date is wrong.
func (b *Session) verifyCheckpoint(witness *hybridsig.PublicKey, cp vault.Checkpoint, want vault.Head) error {
	err := vault.VerifyCheckpoint(witness, cp, want, time.Now())
	if err == nil {
		b.RaiseWitnessed(cp.IssuedMS)
		return nil
	}
	if errors.Is(err, ErrClock) && !OldAnswer(cp, b.witnessed) {
		return ErrClock
	}
	return errCheckpoint
}

func (b *Session) RefreshCheckpoint(checkpoint Checkpoint) error {
	if b.active == nil {
		return errCheckpoint
	}
	if err := b.verifyCheckpoint(b.active.witness, checkpoint, b.active.head); err != nil {
		return err
	}
	b.active.checkpoint = checkpoint
	return nil
}

// Head is the open vault's verified head. Store it on the device after each open and pass it
// back as HistoryInput.Pin.
func (b *Session) Head() (Head, bool) {
	if b.active == nil {
		return Head{}, false
	}
	return b.active.head, true
}

func (b *Session) Close() { b.active = nil }

// Kind is what the open vault is for, as its founder signed it, or "" with none open.
func (b *Session) Kind() vault.Kind {
	if b.active == nil {
		return ""
	}
	return b.active.kind
}

// CreateVault makes the first record of a new vault of the kind, with this account as its founder.
func (b *Session) CreateVault(kind vault.Kind) (vault.Record, error) {
	key, err := age.GenerateHybridIdentity()
	if err != nil {
		return vault.Record{}, err
	}
	return b.createVault(kind, key)
}

func (b *Session) createVault(kind vault.Kind, key *age.HybridIdentity) (vault.Record, error) {
	if b.member == nil {
		return vault.Record{}, errors.New("Unlock the vault key first")
	}
	wrapped, err := encrypt([]byte(key.String()), b.member.Recipient())
	if err != nil {
		return vault.Record{}, err
	}
	indexKey := make([]byte, 32)
	if _, err := rand.Read(indexKey); err != nil {
		return vault.Record{}, err
	}
	index, err := encrypt(indexKey, key.Recipient())
	if err != nil {
		return vault.Record{}, err
	}
	record := vault.Record{
		Org: b.org, Vault: uuid.NewString(), Sequence: 1, Signer: b.user, Change: "create",
		State: vault.State{Generation: 1, Recipient: key.Recipient().String(), NameIndex: index,
			Members: []vault.Member{{User: b.user, Fingerprint: b.publicKey().Fingerprint(), Role: vault.Manager, Wrap: wrapped}}},
	}
	return kind.Sign(record, b.signing)
}

func encrypt(data []byte, recipient age.Recipient) ([]byte, error) {
	var buffer bytes.Buffer
	w, err := age.Encrypt(&buffer, recipient)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func decrypt(data []byte, identity age.Identity, limit int64) ([]byte, error) {
	r, err := age.Decrypt(bytes.NewReader(data), identity)
	if err != nil {
		return nil, err
	}
	opened, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(opened)) > limit {
		return nil, errors.New("Invalid encrypted vault data")
	}
	return opened, nil
}
