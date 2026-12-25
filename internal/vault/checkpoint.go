package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

const (
	receiptDomain    = "kydrive-vault-receipt-v1"
	checkpointDomain = "kydrive-vault-checkpoint-v1"
	MaxCheckpointAge = 5 * time.Minute
	// MaxCheckpointAhead is how far a checkpoint may be dated ahead of the clock that checks it,
	// so a slightly slow clock opens and saves. It ends no later than without it: a checkpoint
	// dated ahead is accepted anyway once that clock reaches its date, and until MaxCheckpointAge
	// after that date either way.
	MaxCheckpointAhead = 2 * time.Minute
)

var (
	ErrDenied   = errors.New("vault access denied")
	ErrInvalid  = errors.New("invalid vault data")
	ErrConflict = errors.New("vault state changed")
	ErrMissing  = errors.New("vault data not found")
	// ErrClock: the witness signed the checkpoint and it names the expected head, but its date is
	// outside the range from now. The checking clock is wrong, or the answer is an old one.
	ErrClock = errors.New("vault checkpoint date does not fit this clock")
)

// Link commits to one signed vault record without revealing its author, keys or membership.
type Link struct {
	Sequence int64  `json:"sequence"`
	Previous string `json:"previous"`
	Record   string `json:"record"`
}

type Receipt struct {
	Log       string `json:"log"`
	Link      Link   `json:"link"`
	Signature []byte `json:"signature"`
}

type Head struct {
	Log      string `json:"log"`
	Sequence int64  `json:"sequence"`
	Hash     string `json:"hash"`
}

type Checkpoint struct {
	Head     Head  `json:"head"`
	IssuedMS int64 `json:"issued_ms"`
	// RestoredMS is when the witness last took back a database that lost heads it had signed
	// (Unix ms, 0 if never). Its head may then be older than one it signed before; KyDrive
	// replays only with a manager's confirmation (drive.ReplayVault). Omitted when 0, so
	// checkpoints of a witness never restored sign the same bytes as before.
	RestoredMS int64  `json:"restored_ms,omitempty"`
	Signature  []byte `json:"signature"`
}

func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ValidDigest reports whether s is written as Digest writes one.
func ValidDigest(s string) bool {
	if len(s) != sha256.Size*2 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (l Link) valid() bool {
	return ValidDigest(l.Record) && (l.Sequence == 1 && l.Previous == "" ||
		l.Sequence > 1 && ValidDigest(l.Previous))
}

func (l Link) Hash() string {
	data, _ := json.Marshal(l)
	return Digest(data)
}

func (r Receipt) message() []byte {
	data, _ := json.Marshal(struct {
		Log  string `json:"log"`
		Link Link   `json:"link"`
	}{r.Log, r.Link})
	return data
}

// SignReceipt is called for a committed vault link with a dedicated publisher key.
func SignReceipt(key *hybridsig.PrivateKey, log string, link Link) (Receipt, error) {
	r := Receipt{Log: log, Link: link}
	if !r.valid() {
		return Receipt{}, ErrInvalid
	}
	sig, err := key.Sign(receiptDomain, r.message())
	r.Signature = sig
	return r, err
}

func (r Receipt) valid() bool {
	return ValidDigest(r.Log) && r.Link.valid() && (r.Link.Sequence != 1 || r.Link.Hash() == r.Log)
}

func (r Receipt) verify(key *hybridsig.PublicKey) error {
	if !r.valid() || key.Verify(receiptDomain, r.message(), r.Signature) != nil {
		return ErrInvalid
	}
	return nil
}

func (c Checkpoint) message() []byte {
	data, _ := json.Marshal(struct {
		Head       Head  `json:"head"`
		IssuedMS   int64 `json:"issued_ms"`
		RestoredMS int64 `json:"restored_ms,omitempty"`
	}{c.Head, c.IssuedMS, c.RestoredMS})
	return data
}

// SignCheckpoint is a witness's signature of head at issued, with its restored stamp (0 if never
// restored). The witness signs only heads it advanced to; conformance fixtures
// (pkg/vaultclient/vaulttest) sign the heads a scenario's witness holds.
func SignCheckpoint(key *hybridsig.PrivateKey, head Head, issued time.Time, restoredMS int64) (Checkpoint, error) {
	c := Checkpoint{Head: head, IssuedMS: issued.UnixMilli(), RestoredMS: restoredMS}
	var err error
	c.Signature, err = key.Sign(checkpointDomain, c.message())
	return c, err
}

// CheckAge is ErrClock unless c's date is at most MaxCheckpointAhead past now and less than
// MaxCheckpointAge before it.
func (c Checkpoint) CheckAge(now time.Time) error {
	if age := now.Sub(time.UnixMilli(c.IssuedMS)); age < -MaxCheckpointAhead || age >= MaxCheckpointAge {
		return ErrClock
	}
	return nil
}

// VerifyCheckpoint binds the independent witness to the exact expected head and age. The age is
// checked last: ErrClock means that nothing but the date is wrong.
func VerifyCheckpoint(key *hybridsig.PublicKey, c Checkpoint, want Head, now time.Time) error {
	if err := VerifyHistoricalCheckpoint(key, c, want); err != nil {
		return err
	}
	return c.CheckAge(now)
}

// VerifyHistoricalCheckpoint checks a checkpoint's signature and exact head without its age:
// it proves only that the witness once named want, for a record of the past such as a restore
// notice. Anything that decides what is current uses VerifyCheckpoint.
func VerifyHistoricalCheckpoint(key *hybridsig.PublicKey, c Checkpoint, want Head) error {
	if key == nil || c.Head != want || !ValidDigest(want.Log) || !ValidDigest(want.Hash) ||
		want.Sequence < 1 || c.IssuedMS <= 0 || c.RestoredMS < 0 ||
		key.Verify(checkpointDomain, c.message(), c.Signature) != nil {
		return ErrInvalid
	}
	return nil
}
