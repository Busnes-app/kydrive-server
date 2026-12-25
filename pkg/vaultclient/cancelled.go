package vaultclient

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Write intents and the cancelled list (rollback protection spec §4.4). Before a device sends a
// write it stores an intent: the head H the write produces and the record digest of every feed
// entry it carries. Reconciliation settles each intent against the verified feed and KyDrive's
// cancel answer. A cancelled write is moved to the device's cancelled list, kept with the pins
// for the vault's lifetime and never pruned, and every CheckFeed refuses a served feed that holds
// a cancelled head or any entry whose record digest is listed, at any position: KyDrive saved a
// write it said was cancelled, or replayed its entries later.
//
// All of that is for writes from before entries named their place (vault.FeedEntry.After). One that
// does (WriteIntent.Item) is valid directly after its base alone: once the feed went on without it, it
// is dead for every device by calculation, and nothing is recorded.

// MaxCancelled bounds a vault's cancelled list on one device, matching the record's
// MaxSeenVaultEvidence. Past it a cancelled write is not recorded and its intent is kept, so the
// vault stays held (read-only), and the record holds it for every device (SeenSlot.Held), until a
// manager moves it to a new workspace (reseed, §5.3); the
// list, the intent and the record's evidence are kept, as the old vault stays read-only.
const MaxCancelled = 4096

// MaxIntentRecords bounds the feed entries one write carries.
const MaxIntentRecords = 64

// MaxIntentBytes bounds a stored intent, checked before it is parsed: a full one is under 6 KiB.
const MaxIntentBytes = 16 << 10

var (
	// ErrFeedCancelledSaved: the served feed holds a write this device cancelled. Nothing from
	// it is shown or published.
	ErrFeedCancelledSaved = errors.New("A change this device cancelled was saved anyway. Tell your administrator.")
	// ErrFeedCancelledElsewhere: the served feed holds a write another device of the account
	// cancelled (the seen-heads record's evidence). It is an ErrFeedCancelledSaved.
	ErrFeedCancelledElsewhere error = cancelledElsewhere{}
	// ErrTooManyCancelled: the cancelled list or the record's evidence is full; the intent, the
	// list and the evidence stay and the vault is held, read-only, until it is reseeded (§5.3).
	ErrTooManyCancelled = errors.New("This workspace has too many cancelled changes, so it is read-only. To keep working, a manager must move its files to a new workspace; this one stays read-only. Keep this device's data until then.")
	// ErrAccountTooManyCancelled: the record's evidence is full for the whole account
	// (MaxSeenEvidence). It is an ErrTooManyCancelled, held the same way, but moving the files to
	// a new workspace does not help: the record keeps every item for the account's lifetime, so
	// the new vault's first cancellation is refused too (docs/VAULT-INTEGRATION.md, "Record caps").
	ErrAccountTooManyCancelled error = accountTooManyCancelled{}
	// ErrCancelledDamaged: the stored list does not parse or verify; the vault stays closed.
	ErrCancelledDamaged = errors.New("This device's record of cancelled changes for this workspace is damaged, so the workspace stays closed here. Open it on another of your devices, or ask a manager to move its files to a new workspace. Keep this device's data and tell your administrator.")
	// ErrIntentDamaged: a stored write intent does not parse or verify; the vault stays closed.
	ErrIntentDamaged = errors.New("This stored change is damaged. The workspace stays closed; tell your administrator.")
)

type accountTooManyCancelled struct{}

func (accountTooManyCancelled) Error() string {
	return "This account has too many cancelled changes across its encrypted workspaces, so this workspace is read-only. Moving its files to a new workspace won't help. Keep this device's data and tell your administrator."
}

func (accountTooManyCancelled) Is(target error) bool { return target == ErrTooManyCancelled }

type cancelledElsewhere struct{}

func (cancelledElsewhere) Error() string {
	return "A change one of your devices cancelled was saved anyway. Tell your administrator."
}

func (cancelledElsewhere) Is(target error) bool { return target == ErrFeedCancelledSaved }

// CancelledWrite is one cancelled write: the head it would have produced and the record digest
// of every entry it carried.
type CancelledWrite struct {
	Head    vault.Head `json:"head"`
	Records []string   `json:"records"`
}

// Cancelled is one vault's cancelled list on one device.
type Cancelled struct {
	Vault  string           `json:"vault"`
	Writes []CancelledWrite `json:"writes"`
}

func validHead(h vault.Head) bool {
	return vault.ValidDigest(h.Log) && vault.ValidDigest(h.Hash) && h.Sequence >= 1
}

func (c Cancelled) check(vaultID string) error {
	if c.Vault != vaultID || len(c.Writes) > MaxCancelled {
		return ErrCancelledDamaged
	}
	for _, w := range c.Writes {
		if !validHead(w.Head) || len(w.Records) == 0 || len(w.Records) > MaxIntentRecords {
			return ErrCancelledDamaged
		}
		for _, r := range w.Records {
			if !vault.ValidDigest(r) {
				return ErrCancelledDamaged
			}
		}
	}
	return nil
}

// DecodeCancelled reads a vault's stored list. data is nil only when no list is stored, and
// recorded is how many cancelled writes this device has recorded for the vault, kept with the
// pins in the same write as the list (Cancelled.Recorded). Absent data is an empty list only
// while recorded is 0. Present data, a zero-byte value included, must parse exactly, name this
// vault, hold valid writes and hold exactly recorded writes, as the list is never pruned.
// Anything else is ErrCancelledDamaged and the vault stays closed, so a list that was erased or
// cut short cannot hide a cancellation.
func DecodeCancelled(vaultID string, data []byte, recorded int) (Cancelled, error) {
	if recorded < 0 || recorded > MaxCancelled {
		return Cancelled{}, ErrCancelledDamaged
	}
	if data == nil {
		if recorded != 0 {
			return Cancelled{}, ErrCancelledDamaged
		}
		return Cancelled{Vault: vaultID}, nil
	}
	var c Cancelled
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || c.check(vaultID) != nil || len(c.Writes) != recorded {
		return Cancelled{}, ErrCancelledDamaged
	}
	return c, nil
}

// Recorded is the count the device stores with the pins, in the same write as Encode's bytes.
func (c Cancelled) Recorded() int { return len(c.Writes) }

// Encode is what the device stores with the pins, beside Recorded.
func (c Cancelled) Encode() []byte {
	data, _ := json.Marshal(c)
	return data
}

// WriteIntent is a write a device stores before sending it.
type WriteIntent struct {
	// ID is the intent's ID: 12 hex digits of Unix-millisecond time, then 80 random bits.
	ID    string     `json:"intent_id"`
	Vault string     `json:"vault"`
	Base  vault.Head `json:"base"`
	// Records are the FeedEntry.Record digests of every entry the write carries.
	Records []string   `json:"records"`
	Head    vault.Head `json:"head"`
	// Item is what the write changes, set when its one entry names its place in the feed.
	Item string `json:"item,omitempty"`
}

// NewIntentID makes an intent ID: the time in Unix milliseconds as 12 hex digits, then 80
// random bits as 20.
func NewIntentID(now time.Time) (string, error) {
	random := make([]byte, 10)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	ms := strconv.FormatInt(now.UnixMilli(), 16)
	for len(ms) < 12 {
		ms = "0" + ms
	}
	return ms + hex.EncodeToString(random), nil
}

// ValidIntentID admits an intent ID as NewIntentID makes them.
func ValidIntentID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 16 && hex.EncodeToString(raw) == id
}

func (in WriteIntent) valid() bool {
	if !ValidIntentID(in.ID) || !vault.ID(in.Vault) || !validHead(in.Base) || !validHead(in.Head) ||
		len(in.Records) == 0 || len(in.Records) > MaxIntentRecords || in.Item != "" && (!vault.ID(in.Item) || len(in.Records) != 1) {
		return false
	}
	for _, r := range in.Records {
		if !vault.ValidDigest(r) {
			return false
		}
	}
	return true
}

// Encode is what the device stores under the intent's own key.
func (in WriteIntent) Encode() []byte {
	data, _ := json.Marshal(in)
	return data
}

// DecodeIntent reads an intent stored under its own key for vaultID and id. Anything that does
// not parse exactly, verify, name this vault or carry this ID is ErrIntentDamaged.
func DecodeIntent(vaultID, id string, data []byte) (WriteIntent, error) {
	if len(data) > MaxIntentBytes {
		return WriteIntent{}, ErrIntentDamaged
	}
	var in WriteIntent
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(new(json.RawMessage)) != io.EOF || !in.valid() || in.Vault != vaultID || in.ID != id {
		return WriteIntent{}, ErrIntentDamaged
	}
	return in, nil
}

// IntentOutcome is what reconciliation does with an intent.
type IntentOutcome int

const (
	// IntentKeep: keep the intent; the vault stays held.
	IntentKeep IntentOutcome = iota
	// IntentPublish: the verified feed holds H; publish it, then delete the intent once a
	// seen-heads checkpoint names an entry holding it.
	IntentPublish
	// IntentCancelled: the write was recorded in the cancelled list; store the list, then delete
	// the intent.
	IntentCancelled
	// IntentDead: the write named its place and isn't there. Delete the intent, nothing is recorded.
	// While the feed's head is still the intent's base (Tree.Holds, FeedHead), only the server's word
	// says it won't come: a device keeps it aside to say so if it does.
	IntentDead
)

// Cancel answers KyDrive gives (POST /api/vaults/{id}/intents/{intent_id}/cancel).
const (
	CancelCommitted = "committed"
	CancelCancelled = "cancelled"
	CancelExpired   = "expired"
)

// Holds reports whether the verified feed holds exactly h, not merely a restart covering it.
func (t *Tree) Holds(h vault.Head) bool { return t.holdsHead(h) }

// holdsHead reports whether the verified feed holds exactly h.
func (t *Tree) holdsHead(h vault.Head) bool {
	hash, ok := t.links[feedPos{h.Log, h.Sequence}]
	return ok && hash == h.Hash
}

// SettleIntent reconciles one intent against a verified feed (CheckFeed accepted t) and
// KyDrive's cancel answer ("" when none was asked or none came). A feed holding H publishes it,
// whatever the answer. Otherwise a cancelled or expired write is added to c, unless c is full
// (ErrTooManyCancelled, and the intent is kept); any other answer keeps the intent. When the
// feed holds one of the cancelled write's entries at another position, the write is still added
// (IntentCancelled) and ErrFeedCancelledSaved unconfirms the tree: store c, delete the intent
// and show nothing. A write that names its place (WriteIntent.Item) is never added to c: it is dead
// once the feed went on from its base, whatever the answer, and before that with the answer. The caller
// runs this under the per-vault lock and stores c before deleting the intent.
func (b *Session) SettleIntent(t *Tree, in WriteIntent, answer string, c *Cancelled) (IntentOutcome, error) {
	if !t.Confirmed() {
		return IntentKeep, errors.New("Check the vault feed before settling its writes")
	}
	if !in.valid() || in.Vault != t.vault {
		return IntentKeep, ErrIntentDamaged
	}
	if c == nil || c.check(t.vault) != nil {
		return IntentKeep, ErrCancelledDamaged
	}
	if t.holdsHead(in.Head) {
		return IntentPublish, nil
	}
	if in.Item != "" {
		if t.feed != in.Base || answer == CancelCancelled || answer == CancelExpired {
			return IntentDead, nil
		}
		return IntentKeep, nil
	}
	// Already on the list: an earlier open cancelled it, and its evidence is still to count in
	// the record before the intent goes.
	if slices.ContainsFunc(c.Writes, func(w CancelledWrite) bool { return w.Head == in.Head && slices.Equal(w.Records, in.Records) }) {
		return IntentCancelled, nil
	}
	if answer != CancelCancelled && answer != CancelExpired {
		return IntentKeep, nil
	}
	if len(c.Writes) >= MaxCancelled {
		return IntentKeep, ErrTooManyCancelled
	}
	c.Writes = append(c.Writes, CancelledWrite{Head: in.Head, Records: append([]string(nil), in.Records...)})
	// The feed this settles against may already hold the cancelled entries at another position:
	// the write is recorded as cancelled all the same, and nothing from this feed is shown.
	for _, r := range in.Records {
		if t.records[r] {
			t.confirmed = false
			return IntentCancelled, ErrFeedCancelledSaved
		}
	}
	return IntentCancelled, nil
}

// checkCancelled refuses a served feed holding a cancelled head, or any entry whose record a
// cancelled write carried: on this device's list, or in the record's evidence.
func (t *Tree) checkCancelled(c *Cancelled, evidence []SeenEvidence) error {
	if c != nil {
		if c.check(t.vault) != nil {
			return ErrCancelledDamaged
		}
		for _, w := range c.Writes {
			if t.holdsHead(w.Head) {
				return ErrFeedCancelledSaved
			}
			for _, r := range w.Records {
				if t.records[r] {
					return ErrFeedCancelledSaved
				}
			}
		}
	}
	if len(evidence) == 0 {
		return nil
	}
	heads := make(map[string]bool, len(t.links))
	for _, hash := range t.links {
		heads[hash] = true
	}
	for _, v := range evidence {
		switch {
		case v.Vault != t.vault:
			return ErrSeenRefused
		case v.Kind == EvidenceHead && heads[v.Digest], v.Kind == EvidenceRecord && t.records[v.Digest]:
			return ErrFeedCancelledElsewhere
		case v.Kind != EvidenceHead && v.Kind != EvidenceRecord:
			return ErrSeenRefused
		}
	}
	return nil
}
