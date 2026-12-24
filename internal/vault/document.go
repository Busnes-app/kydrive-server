package vault

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

const (
	// MaxDocumentBytes bounds an in-memory document: a single-request version and an editor
	// checkpoint. Larger versions use resumable uploads, up to the server's file size limit.
	MaxDocumentBytes = 32 << 20
	// MaxRevisionBytes is a protocol sanity bound; KYDRIVE_MAX_FILE_SIZE is the real limit.
	MaxRevisionBytes = 1 << 40
	MaxRooms         = 8
	MaxEditorBlobs   = 64
	revisionDomain   = "kydrive-vault-file-revision-v1"
	bindingDomain    = "kydrive-vault-editor-binding-v1"
)

// Document identifies the file and exact membership state for a signed operation.
type Document struct {
	Org        string `json:"org"`
	Vault      string `json:"vault"`
	File       string `json:"file"`
	Generation int64  `json:"generation"`
	Head       Head   `json:"head"`
	Signer     string `json:"signer"`
}

func (d Document) valid() bool {
	return ID(d.Org) && ID(d.Vault) && ID(d.File) && d.Generation > 0 &&
		ValidDigest(d.Head.Log) && ValidDigest(d.Head.Hash) && d.Head.Sequence > 0 &&
		ValidUserID(d.Signer)
}

// Revision is a member-signed version manifest. Auto marks an automatic export (the editor's
// timer, D7) and TimeMS is when its signer sealed it. Both are signed and omitted when unset, so
// a manifest from before them keeps its signed bytes and reads as a manual save. A manager's
// client thins only automatic revisions (pkg/vaultclient ThinPlan); the server stores them and
// checks only that the time is near its own clock. After is the version's place in the feed
// (FeedEntry.After).
type Revision struct {
	Document
	Number    int64  `json:"number"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Binding   string `json:"binding,omitempty"`
	Auto      bool   `json:"auto,omitempty"`
	TimeMS    int64  `json:"time_ms,omitempty"`
	After     string `json:"after,omitempty"`
	Signature []byte `json:"signature"`
}

func (r Revision) Unsigned() []byte {
	r.Signature = nil
	data, _ := json.Marshal(r)
	return data
}

func (r Revision) Verify(key *hybridsig.PublicKey) error {
	if !r.Document.valid() || r.Number < 1 || !ValidDigest(r.Digest) || r.Size < 1 ||
		r.Size > MaxRevisionBytes || (r.Binding != "" && !ValidDigest(r.Binding)) || r.TimeMS < 0 || r.Auto && r.TimeMS == 0 || r.After != "" && !ValidDigest(r.After) ||
		key == nil || key.Verify(revisionDomain, r.Unsigned(), r.Signature) != nil {
		return ErrInvalid
	}
	return nil
}

func (r Revision) Sign(key *hybridsig.PrivateKey) (Revision, error) {
	var err error
	r.Signature, err = key.Sign(revisionDomain, r.Unsigned())
	return r, err
}

// Binding reserves fresh Netflux rooms for one version and membership generation.
// Room identifiers are public routing metadata. An editor capability is encrypted
// to an individual recipient so readers can receive only their view capability.
type Binding struct {
	Document
	Source    int64         `json:"source"`
	Rooms     []string      `json:"rooms"`
	Grants    []EditorGrant `json:"grants"`
	Blobs     []string      `json:"blobs,omitempty"`
	Signature []byte        `json:"signature"`
}

type EditorGrant struct {
	User    string `json:"user"`
	Role    string `json:"role"`
	Wrapped []byte `json:"wrapped"`
}

func (b Binding) unsigned() []byte {
	b.Signature = nil
	data, _ := json.Marshal(b)
	return data
}

func (b Binding) ID() string {
	data, _ := json.Marshal(b)
	return Digest(data)
}

func (b Binding) Sign(key *hybridsig.PrivateKey) (Binding, error) {
	var err error
	b.Signature, err = key.Sign(bindingDomain, b.unsigned())
	return b, err
}

func (b Binding) Verify(key *hybridsig.PublicKey) error {
	if !b.Document.valid() || b.Source < 1 || len(b.Rooms) < 1 || len(b.Rooms) > MaxRooms ||
		len(b.Blobs) > MaxEditorBlobs || !slices.IsSorted(b.Blobs) || len(b.Grants) == 0 || len(b.Grants) > MaxMembers || !slices.IsSorted(b.Rooms) ||
		key == nil || key.Verify(bindingDomain, b.unsigned(), b.Signature) != nil {
		return ErrInvalid
	}
	for _, g := range b.Grants {
		if !ValidUserID(g.User) || (g.Role != Reader && g.Role != Editor && g.Role != Manager) ||
			len(g.Wrapped) == 0 || len(g.Wrapped) > 8192 {
			return ErrInvalid
		}
	}
	for i, blob := range b.Blobs {
		if !ValidEditorBlob(blob) || (i > 0 && b.Blobs[i-1] == blob) {
			return ErrInvalid
		}
	}
	for i, room := range b.Rooms {
		if !ValidRoom(room) || (i != 0 && b.Rooms[i-1] == room) {
			return ErrInvalid
		}
	}
	return nil
}

func ValidRoom(room string) bool {
	return (len(room) == 32 || len(room) == 34) && lowerHex(room)
}

func ValidEditorBlob(blob string) bool {
	return len(blob) == 48 && lowerHex(blob)
}

func lowerHex(value string) bool {
	return strings.IndexFunc(value, func(c rune) bool {
		return !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f')
	}) == -1
}

// Tree statement actions. A statement lets every member tell a member's change to the vault
// tree from one the server forged: create and move place an item under a parent with a sealed
// name; trash, restore and purge are the deletion statements of S1. It does not protect
// availability: the server can still destroy ciphertext, but it cannot make that look
// member-made. The type keeps its S1 name, Deletion.
const (
	Create         = "create"
	Move           = "move"
	Trash          = "trash"
	Restore        = "restore"
	Purge          = "purge"
	FileItem       = "file"
	FolderItem     = "folder"
	MaxNameBytes   = 4096
	deletionDomain = "kydrive-vault-deletion-v1"
)

// Deletion is a member-signed statement about one item (Document.File, a file or folder ID).
// Revision n > 0 purges one older file version. Nonce, 32 random bytes in hex, is single-use
// per vault.
//
// Kind set marks a tree statement (S2): Sequence and Previous chain it to the vault's tree
// head (Previous is Hash of the statement at Sequence-1, "" for the first), so a member can
// tell a dropped, reordered or cross-vault statement. Create and move carry the new Parent
// ("" is the vault root), the client-sealed Name and its keyed collision Tag. The tree fields
// are omitted from an S1 statement, so its signed bytes are unchanged. After is the statement's
// place in the feed (FeedEntry.After), "" for one from before it was signed.
type Deletion struct {
	Document
	Action    string `json:"action"`
	Revision  int64  `json:"revision"`
	Nonce     string `json:"nonce"`
	Kind      string `json:"kind,omitempty"`
	Parent    string `json:"parent,omitempty"`
	Name      []byte `json:"name,omitempty"`
	Tag       string `json:"tag,omitempty"`
	Sequence  int64  `json:"sequence,omitempty"`
	Previous  string `json:"previous,omitempty"`
	After     string `json:"after,omitempty"`
	Signature []byte `json:"signature"`
}

func (d Deletion) unsigned() []byte {
	d.Signature = nil
	data, _ := json.Marshal(d)
	return data
}

// Hash names the signed statement in the tree chain.
func (d Deletion) Hash() string {
	data, _ := json.Marshal(d)
	return Digest(data)
}

func (d Deletion) Sign(key *hybridsig.PrivateKey) (Deletion, error) {
	var err error
	d.Signature, err = key.Sign(deletionDomain, d.unsigned())
	return d, err
}

func (d Deletion) Verify(key *hybridsig.PublicKey) error {
	if !d.Document.valid() || !ValidDigest(d.Nonce) || d.Revision < 0 || !d.validTree() ||
		(d.Revision != 0 && (d.Action != Purge || d.Kind == FolderItem)) ||
		key == nil || key.Verify(deletionDomain, d.unsigned(), d.Signature) != nil {
		return ErrInvalid
	}
	return nil
}

func (d Deletion) validTree() bool {
	places := d.Action == Create || d.Action == Move
	deletes := d.Action == Trash || d.Action == Restore || d.Action == Purge
	if d.Kind == "" {
		return deletes && d.Parent == "" && d.Name == nil && d.Tag == "" && d.Sequence == 0 && d.Previous == "" && d.After == ""
	}
	if (d.Kind != FileItem && d.Kind != FolderItem) || d.Sequence < 1 || (d.Sequence == 1) != (d.Previous == "") ||
		(d.Previous != "" && !ValidDigest(d.Previous)) || d.After != "" && !ValidDigest(d.After) {
		return false
	}
	switch {
	case places:
		return (d.Parent == "" || ID(d.Parent)) && d.Parent != d.File && len(d.Name) > 0 && len(d.Name) <= MaxNameBytes && ValidDigest(d.Tag)
	case deletes:
		return d.Parent == "" && d.Name == nil && d.Tag == ""
	}
	return false
}

// FeedEntry is one entry of a vault's change feed: a tree statement, a version's signed
// revision manifest or a manager's restart after a restore (feed.go). Seq is the server's
// cursor and is not signed; the feed log (Record, Next), the statement chain and each file's
// contiguous revision numbers are what a client checks (pkg/vaultclient Tree).
type FeedEntry struct {
	Seq      int64        `json:"seq"`
	Op       *Deletion    `json:"op,omitempty"`
	Revision *Revision    `json:"revision,omitempty"`
	Restart  *FeedRestart `json:"restart,omitempty"`
}

// After is the hash of the feed head a statement or version was signed for, "" when its signer named
// none. It covers everything before it, the vault's members at the start and the epoch, so the
// entry is valid directly after that head and nowhere else: refused there, it can never be added later.
func (e FeedEntry) After() string {
	switch {
	case e.Op != nil:
		return e.Op.After
	case e.Revision != nil:
		return e.Revision.After
	}
	return ""
}

// TreeHead is the newest tree statement: its Sequence and Hash.
type TreeHead struct {
	Sequence int64  `json:"sequence"`
	Hash     string `json:"hash"`
}

// TreeItem is one placed, unpurged item of a snapshot: the create or move that set its parent
// and sealed name (Placement), the statement behind its state, and its newest revision.
type TreeItem struct {
	ID        string   `json:"id"`
	Kind      string   `json:"kind"`
	Parent    string   `json:"parent"`
	State     string   `json:"state"`
	Placement Deletion `json:"placement"`
	Statement Deletion `json:"statement"`
	Latest    int64    `json:"latest"`
}
