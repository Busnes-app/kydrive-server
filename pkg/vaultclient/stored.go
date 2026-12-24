package vaultclient

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// A device may store the feed it verified, so that it need not verify every signature again after
// a restart. What it stores is sealed with a key of the account's own, for one device, vault and
// version of the rules, and holds each entry without its signature but with its Record, which
// covers the signature. It proves nothing about now: a tree opened from it is unconfirmed, and
// only ContinueFeed and CheckFeed, with the witness's current checkpoint, make it one to show.

// StoredRules is the version of the rules VerifyFeed and SealFeed apply. Raise it with every
// change to them, a fixed mistake in checking signatures above all: an entry is verified only
// when it is first read, so a feed stored under older rules must not be used again.
// TestStoredRulesVersion fails when they change and it does not.
const StoredRules = 2

// MaxStoredFeed is the largest sealed feed SealFeed makes and OpenFeed reads.
const MaxStoredFeed = 64 << 20

const (
	localKeyInfo  = "kydrive-local-storage-key-v1"
	storedFeedAAD = "kydrive-stored-feed-v1"
)

// ErrStoredFeed: the stored feed is not one this device can continue. Read the whole feed.
var ErrStoredFeed = errors.New("The stored vault history cannot be used")

type storedEntry struct {
	vault.FeedEntry
	Record string `json:"record"`
}

// unsigned is e without the signature of its statement or manifest. A restart keeps its own: a
// feed has few, and a client may hand one on.
func (e storedEntry) unsigned() storedEntry {
	if e.Op != nil {
		op := *e.Op
		op.Signature, e.Op = nil, &op
	}
	if e.Revision != nil {
		r := *e.Revision
		r.Signature, e.Revision = nil, &r
	}
	return e
}

type storedFeed struct {
	Members vault.Head     `json:"members"` // the exact member list it was verified with
	Feed    vault.Head     `json:"feed"`    // its last entry's position and link
	Epoch   int64          `json:"epoch"`
	Tree    vault.TreeHead `json:"tree"`
	Entries []storedEntry  `json:"entries"`
}

// SealFeed seals t for this device to store. t must be confirmed and of the open vault, at its
// current members.
func (b *Session) SealFeed(t *Tree, device string) ([]byte, error) {
	if !b.Continues(t) || !t.confirmed || device == "" {
		return nil, ErrStoredFeed
	}
	data, err := json.Marshal(storedFeed{Members: t.members, Feed: t.feed, Epoch: t.epoch, Tree: t.head, Entries: t.log})
	if err != nil {
		return nil, err
	}
	aead, err := b.localCipher()
	if err != nil || len(data)+aead.Overhead() > MaxStoredFeed {
		return nil, errors.Join(ErrStoredFeed, err)
	}
	return aead.Seal(nil, nil, data, b.storedAuth(t.vault, device)), nil
}

// OpenFeed opens what SealFeed made for the open vault, on the same device and with the same
// members. The tree is unconfirmed, and may be older than one the device had since: only a check
// of what follows it, with the witness's current checkpoint, says what it is worth.
func (b *Session) OpenFeed(vaultID, device string, sealed []byte) (*Tree, error) {
	if b.active == nil || device == "" || len(sealed) > MaxStoredFeed {
		return nil, ErrStoredFeed
	}
	aead, err := b.localCipher()
	if err != nil {
		return nil, err
	}
	data, err := aead.Open(nil, nil, sealed, b.storedAuth(vaultID, device))
	if err != nil {
		return nil, ErrStoredFeed
	}
	var in storedFeed
	if json.Unmarshal(data, &in) != nil || in.Members != b.active.head {
		return nil, ErrStoredFeed
	}
	t := NewTree(vaultID)
	if err := b.addFeed(t, in.Entries, true); err != nil {
		return nil, errors.Join(ErrStoredFeed, err)
	}
	if t.feed != in.Feed || t.epoch != in.Epoch || t.head.Sequence != in.Tree.Sequence {
		return nil, ErrStoredFeed
	}
	t.head = in.Tree
	return t, nil
}

// storedAuth binds a stored feed to its account, device, vault and version of the rules.
func (b *Session) storedAuth(vaultID, device string) []byte {
	return []byte(storedFeedAAD + "\x00" + b.org + "\x00" + b.user + "\x00" + device + "\x00" + vaultID + "\x00" + strconv.Itoa(StoredRules))
}

// localCipher encrypts what a device stores for itself, under a key only the account's own
// identity gives.
func (b *Session) localCipher() (cipher.AEAD, error) {
	secret, err := hkdf.Key(sha256.New, []byte(b.member.String()), nil, localKeyInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}
