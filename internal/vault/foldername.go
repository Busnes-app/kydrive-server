package vault

import (
	"encoding/json"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

const folderNameDomain = "kydrive-vault-folder-name-v1"

// FolderName is the name of a people folder: sealed for its members and signed by a manager. Its
// Document names the vault itself as the file, so no name of an item in the folder passes for it.
type FolderName struct {
	Document
	Name      []byte `json:"name"`
	Signature []byte `json:"signature"`
}

func (n FolderName) unsigned() []byte {
	n.Signature = nil
	data, _ := json.Marshal(n)
	return data
}

func (n FolderName) Sign(key *hybridsig.PrivateKey) (FolderName, error) {
	var err error
	n.Signature, err = key.Sign(folderNameDomain, n.unsigned())
	return n, err
}

func (n FolderName) Verify(key *hybridsig.PublicKey) error {
	if !n.Document.valid() || n.File != n.Vault || len(n.Name) == 0 || len(n.Name) > MaxNameBytes ||
		key == nil || key.Verify(folderNameDomain, n.unsigned(), n.Signature) != nil {
		return ErrInvalid
	}
	return nil
}
