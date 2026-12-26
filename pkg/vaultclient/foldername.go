package vaultclient

import (
	"errors"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The name of a people folder (vault.FolderName) is sealed like the name of an item in it, but for
// the vault itself, and signed by a manager.

// CreatePeopleFolder makes a people folder's first record and its name, which the server stores
// together or not at all.
func (b *Session) CreatePeopleFolder(name string) (vault.Record, vault.FolderName, error) {
	key, err := age.GenerateHybridIdentity()
	if err != nil {
		return vault.Record{}, vault.FolderName{}, err
	}
	record, err := b.createVault(vault.People, key)
	if err != nil {
		return vault.Record{}, vault.FolderName{}, err
	}
	hash := record.Link().Hash()
	sealed, err := b.nameFolder(record, vault.Head{Log: hash, Sequence: 1, Hash: hash}, key, name)
	return record, sealed, err
}

// RenamePeopleFolder signs a new name for the open people folder.
func (b *Session) RenamePeopleFolder(name string) (vault.FolderName, error) {
	if b.Kind() != vault.People {
		return vault.FolderName{}, errors.New("Open a folder that people share first")
	}
	last := b.active.records[len(b.active.records)-1]
	if m, _ := last.State.Member(b.user); m.Role != vault.Manager {
		return vault.FolderName{}, errors.New("Only a manager names this folder")
	}
	return b.nameFolder(last, b.active.head, b.active.identity, name)
}

func (b *Session) nameFolder(record vault.Record, head vault.Head, key *age.HybridIdentity, name string) (vault.FolderName, error) {
	if !ValidName(name) {
		return vault.FolderName{}, errors.New("Invalid folder name")
	}
	aead, err := nameCipher(key)
	if err != nil {
		return vault.FolderName{}, err
	}
	doc := vault.Document{Org: record.Org, Vault: record.Vault, File: record.Vault, Generation: record.State.Generation, Head: head, Signer: b.user}
	return vault.FolderName{Document: doc, Name: aead.Seal(nil, nil, []byte(name), nameAuth(doc, doc.File, doc.Generation))}.Sign(b.signing)
}

// OpenFolderName reads the name of the open people folder, once a manager's signature on it is
// checked against the member list it was signed under. The server can still show an older name.
func (b *Session) OpenFolderName(n vault.FolderName) (string, error) {
	refused := errors.New("The name of this folder did not verify")
	if b.Kind() != vault.People || n.Org != b.org || n.Vault != b.active.records[0].Vault || n.Head.Log != b.active.head.Log ||
		n.Head.Sequence < 1 || !b.active.holds(n.Head) {
		return "", refused
	}
	record := b.active.records[n.Head.Sequence-1]
	member, _ := record.State.Member(n.Signer)
	signer, err := hybridsig.ParsePublicKey(b.active.keys[member.Fingerprint].Signing)
	if err != nil || member.Role != vault.Manager || record.State.Generation != n.Generation || n.Verify(signer) != nil {
		return "", refused
	}
	key, err := b.generationIdentity(n.Generation)
	if err != nil {
		return "", err
	}
	aead, err := nameCipher(key)
	if err != nil {
		return "", err
	}
	name, err := aead.Open(nil, nil, n.Name, nameAuth(n.Document, n.File, n.Generation))
	if err != nil || !ValidName(string(name)) {
		return "", refused
	}
	return string(name), nil
}

// FolderName reads the name of a people folder that is not open, for a list of folders, and leaves
// the open one as it is. No witness was asked, so opening the folder may still refuse it.
func (b *Session) FolderName(in HistoryInput, n vault.FolderName) (string, error) {
	verified, err := b.verifyHistory(in)
	if err != nil {
		return "", err
	}
	open, err := b.unwrap(verified)
	if err != nil {
		return "", err
	}
	other := *b
	other.active = open
	return other.OpenFolderName(n)
}
