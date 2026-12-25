package vaultclient

import "errors"

const localNoteAAD = "kydrive-local-note-v1"

// ErrLocalNote: the note is not one this account made on this device for this vault.
var ErrLocalNote = errors.New("The note cannot be opened")

// SealLocal seals a note that this device keeps for itself about a vault, such as where an upload
// belongs whose file is not placed yet. Only the account's own identity opens it, on this device.
// A note says nothing about the vault: its caller checks it against a confirmed tree.
func (b *Session) SealLocal(vaultID, device, note string) ([]byte, error) {
	if !ValidID(vaultID) || device == "" {
		return nil, ErrLocalNote
	}
	aead, err := b.localCipher()
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nil, []byte(note), b.noteAuth(vaultID, device)), nil
}

// OpenLocal opens what SealLocal made.
func (b *Session) OpenLocal(vaultID, device string, sealed []byte) (string, error) {
	aead, err := b.localCipher()
	if err != nil {
		return "", err
	}
	note, err := aead.Open(nil, nil, sealed, b.noteAuth(vaultID, device))
	if err != nil {
		return "", ErrLocalNote
	}
	return string(note), nil
}

func (b *Session) noteAuth(vaultID, device string) []byte {
	return []byte(localNoteAAD + "\x00" + b.org + "\x00" + b.user + "\x00" + device + "\x00" + vaultID)
}
