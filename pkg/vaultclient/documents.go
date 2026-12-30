package vaultclient

import (
	"errors"
	"slices"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Leave room for age's 16-byte tag per 64 KiB chunk and the hybrid
// recipient header, authentication data, and payload nonce.
const RevisionPlaintextLimit = vault.MaxDocumentBytes - (16 << 10)

// ageHeader is the length of the header age writes for a revision's one recipient, and
// ageChunk of the plaintext each 16-byte tag covers.
const (
	ageHeader = 1627
	ageChunk  = 64 << 10
)

// PlainSize is the number of plaintext bytes in a revision of sealed bytes (its manifest's Size),
// as this package seals one. It only informs: a member with another client can pad the header.
func PlainSize(sealed int64) int64 {
	body := sealed - ageHeader - 16 // the payload nonce
	chunks := (body + ageChunk + 15) / (ageChunk + 16)
	return max(0, body-16*chunks)
}

type RevisionInput struct {
	File    string
	Number  int64
	Body    []byte
	Binding string
	Auto    bool // an automatic export (the editor's timer); manual saves are never thinned
}

var (
	// ErrRekeyed: the vault has another key since the revision was sealed. Seal the file again.
	ErrRekeyed = errors.New("The workspace's key changed while this was prepared. Try again.")
	// ErrRevisionTaken: the file has another version by now, or is no longer where it was.
	ErrRevisionTaken = errors.New("This file was changed, moved to the trash or deleted while it was being saved. Look at it before you save it again.")
)

type RevisionRead struct {
	File     string
	Number   int64
	Manifest vault.Revision
	Body     []byte
}

// SealedRevision is an encrypted revision. Its manifest is unsigned: SignRevision signs it for its
// place in the feed when it is sent, again for each new place, and Body stays the same.
type SealedRevision struct {
	Manifest vault.Revision `json:"manifest"`
	Body     []byte         `json:"body"`
}

func (b *Session) currentDocument(file string, edit bool) (vault.Document, error) {
	doc, err := b.undatedDocument(file, edit)
	if err == nil {
		err = b.checkpointAge()
	}
	if err != nil {
		return vault.Document{}, err
	}
	return doc, nil
}

// checkpointAge is ErrClock when the clock was set back since the open vault's checkpoint was
// accepted, and asks for a newer one when it is too old.
func (b *Session) checkpointAge() error {
	now, cp := time.Now(), b.active.checkpoint
	switch {
	case cp.CheckAge(now) == nil:
		return nil
	case now.UnixMilli() < cp.IssuedMS:
		return ErrClock
	}
	return errors.New("Refresh the vault checkpoint")
}

// undatedDocument is currentDocument for a caller that calls checkpointAge itself, after its own
// refusals.
func (b *Session) undatedDocument(file string, edit bool) (vault.Document, error) {
	if b.active == nil || !vault.ID(file) {
		return vault.Document{}, errors.New("Open a verified vault and choose a file")
	}
	active := b.active
	last := active.records[len(active.records)-1]
	member, ok := last.State.Member(b.user)
	if !ok || edit && member.Role == vault.Reader {
		return vault.Document{}, errors.New("Vault access refused")
	}
	return vault.Document{Org: last.Org, Vault: last.Vault, File: file, Generation: last.State.Generation, Head: active.head, Signer: b.user}, nil
}

func (b *Session) SealRevision(in RevisionInput) (SealedRevision, error) {
	document, err := b.currentDocument(in.File, true)
	if err != nil {
		return SealedRevision{}, err
	}
	if in.Number < 1 || len(in.Body) > RevisionPlaintextLimit {
		return SealedRevision{}, errors.New("Invalid file revision or size")
	}
	encrypted, err := encrypt(in.Body, b.active.identity.Recipient())
	if err != nil {
		return SealedRevision{}, err
	}
	if len(encrypted) > vault.MaxDocumentBytes {
		return SealedRevision{}, errors.New("Encrypted vault revision exceeds the size limit")
	}
	return SealedRevision{vault.Revision{Document: document, Number: in.Number, Digest: vault.Digest(encrypted), Size: int64(len(encrypted)), Binding: in.Binding, Auto: in.Auto}, encrypted}, nil
}

// SignRevision signs r, a sealed revision's manifest, as the next entry of the verified feed. After
// a conflict read the feed and sign it again: the encrypted file stays the same unless the vault's
// key changed (ErrRekeyed).
func (b *Session) SignRevision(t *Tree, r vault.Revision) (vault.Revision, error) {
	doc, err := b.currentDocument(r.File, true)
	if err != nil {
		return vault.Revision{}, err
	}
	feed, err := b.FeedHead(t)
	if err != nil {
		return vault.Revision{}, err
	}
	if doc.Vault != t.vault || r.Vault != doc.Vault || r.Org != doc.Org {
		return vault.Revision{}, errors.New("The tree belongs to another vault")
	}
	// An editor's rooms belong to one member list (vault.Binding).
	if r.Generation != doc.Generation || r.Binding != "" && r.Head != doc.Head {
		return vault.Revision{}, ErrRekeyed
	}
	if r.Number != t.latest[r.File]+1 || !t.takesVersion(r.File) {
		return vault.Revision{}, ErrRevisionTaken
	}
	r.Document, r.After, r.TimeMS = doc, feed.Hash, 0
	if r.Auto {
		r.TimeMS = time.Now().UnixMilli()
	}
	return r.Sign(b.signing)
}

func (b *Session) ReadRevision(in RevisionRead) ([]byte, error) {
	key, err := b.revisionKey(in, true)
	if err != nil {
		return nil, err
	}
	return decrypt(in.Body, key, vault.MaxDocumentBytes)
}

// revisionKey verifies a manifest's scope, signer, head and generation, and with whole its
// size and digest against in.Body, and returns the generation's vault key. The date comes last: a
// manifest that is wrong is told as that, whatever the clock shows.
func (b *Session) revisionKey(in RevisionRead, whole bool) (*age.HybridIdentity, error) {
	key, err := b.undatedRevisionKey(in, whole)
	if err == nil {
		err = b.checkpointAge()
	}
	if err != nil {
		return nil, err
	}
	return key, nil
}

// undatedRevisionKey is revisionKey without the checkpoint's date.
func (b *Session) undatedRevisionKey(in RevisionRead, whole bool) (*age.HybridIdentity, error) {
	doc, err := b.undatedDocument(in.File, false)
	if err != nil {
		return nil, err
	}
	revision := in.Manifest
	if revision.File != doc.File || revision.Org != doc.Org || revision.Vault != doc.Vault || revision.Head.Log != doc.Head.Log ||
		revision.Head.Sequence < 1 || revision.Head.Sequence > int64(len(b.active.records)) || revision.Number != in.Number ||
		whole && (revision.Size != int64(len(in.Body)) || revision.Digest != vault.Digest(in.Body)) {
		return nil, errors.New("The requested vault revision did not verify")
	}
	record := b.active.records[revision.Head.Sequence-1]
	member, found := record.State.Member(revision.Signer)
	public, err := hybridsig.ParsePublicKey(b.active.keys[member.Fingerprint].Signing)
	if !found || member.Role == vault.Reader || record.Link().Hash() != revision.Head.Hash || record.State.Generation != revision.Generation ||
		err != nil || revision.Verify(public) != nil {
		return nil, errors.New("The vault revision signer or head did not verify")
	}
	return b.generationIdentity(revision.Generation)
}

// generationIdentity returns the vault key of a verified generation, walking previous back
// from the newest.
func (b *Session) generationIdentity(generation int64) (*age.HybridIdentity, error) {
	records := b.active.records
	if generation < 1 || generation > records[len(records)-1].State.Generation {
		return nil, errors.New("Unknown vault key generation")
	}
	key := b.active.identity
	for index := len(records) - 1; index > 0 && records[index].State.Generation > generation; index-- {
		state, previous := records[index].State, records[index-1].State
		if previous.Generation == state.Generation {
			continue
		}
		var err error
		if key, err = unwrapIdentity(state.Previous, key, previous.Recipient); err != nil {
			return nil, err
		}
	}
	return key, nil
}

type EditorInput struct {
	File           string
	Source         int64
	Rooms          []string
	Blobs          []string
	EditCapability string
	ViewCapability string
}

type EditorOpen struct {
	File    string
	Binding vault.Binding
}

type EditorSession struct {
	Binding    string           `json:"binding"`
	Capability string           `json:"capability"`
	Rooms      []string         `json:"rooms"`
	Edit       bool             `json:"edit"`
	Checkpoint vault.Checkpoint `json:"checkpoint"`
}

func (b *Session) BindEditor(in EditorInput) (vault.Binding, error) {
	doc, err := b.currentDocument(in.File, true)
	if err != nil {
		return vault.Binding{}, err
	}
	if len(in.EditCapability) == 0 || len(in.EditCapability) > 4096 || in.ViewCapability == in.EditCapability || len(in.ViewCapability) > 4096 {
		return vault.Binding{}, errors.New("Supply a valid separate editor capability for each mode")
	}
	current := b.active.records[len(b.active.records)-1]
	binding := vault.Binding{Document: doc, Source: in.Source, Rooms: in.Rooms, Blobs: in.Blobs}
	slices.Sort(binding.Rooms)
	slices.Sort(binding.Blobs)
	for _, member := range current.State.Members {
		capability := in.EditCapability
		if member.Role == vault.Reader {
			capability = in.ViewCapability
		}
		if capability == "" {
			return vault.Binding{}, errors.New("The reader needs a view capability")
		}
		recipient, err := age.ParseHybridRecipient(b.active.keys[member.Fingerprint].Recipient)
		if err != nil {
			return vault.Binding{}, err
		}
		encrypted, err := encrypt([]byte(capability), recipient)
		if err != nil {
			return vault.Binding{}, err
		}
		binding.Grants = append(binding.Grants, vault.EditorGrant{User: member.User, Role: member.Role, Wrapped: encrypted})
	}
	signed, err := binding.Sign(b.signing)
	if err != nil {
		return vault.Binding{}, err
	}
	if err := signed.Verify(b.signing.Public()); err != nil {
		return vault.Binding{}, errors.New("The editor binding is invalid")
	}
	return signed, nil
}

// OpenEditor looks at the date last, as revisionKey does.
func (b *Session) OpenEditor(in EditorOpen) (EditorSession, error) {
	doc, err := b.undatedDocument(in.File, false)
	if err != nil {
		return EditorSession{}, err
	}
	binding := in.Binding
	if binding.Org != doc.Org || binding.Vault != doc.Vault || binding.File != doc.File || binding.Generation != doc.Generation || binding.Head != doc.Head {
		return EditorSession{}, errors.New("The editor binding does not match the verified vault head")
	}
	state := b.active.records[len(b.active.records)-1].State
	signer, ok := state.Member(binding.Signer)
	key, err := hybridsig.ParsePublicKey(b.active.keys[signer.Fingerprint].Signing)
	if !ok || signer.Role == vault.Reader || err != nil || binding.Verify(key) != nil || len(binding.Grants) != len(state.Members) {
		return EditorSession{}, errors.New("The editor binding did not verify")
	}
	var grant vault.EditorGrant
	for i, candidate := range binding.Grants {
		member := state.Members[i]
		if candidate.User != member.User || candidate.Role != member.Role {
			return EditorSession{}, errors.New("The editor grants do not match current membership")
		}
		if candidate.User == doc.Signer {
			grant = candidate
		}
	}
	capability, err := decrypt(grant.Wrapped, b.member, 4096)
	if err != nil || len(capability) == 0 {
		return EditorSession{}, errors.New("The editor capability did not open")
	}
	if err := b.checkpointAge(); err != nil {
		return EditorSession{}, err
	}
	return EditorSession{binding.ID(), string(capability), binding.Rooms, grant.Role != vault.Reader, b.active.checkpoint}, nil
}
