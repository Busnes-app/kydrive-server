package vault

import "errors"

// ErrKeyChange refuses a write to a people folder that somebody left, until a manager's device has
// made a new key without them.
var ErrKeyChange = errors.New("a member is gone: a manager must make a new key first")

// ErrRestored refuses a write to a vault restored from a backup until a member replays it.
var ErrRestored = errors.New("vault restored from a backup: replay its log first")

// ErrFeedRestored refuses a tree statement or version for a vault restored from a backup until a
// device shows the witness agrees with the restored feed or a manager restarts it.
var ErrFeedRestored = errors.New("vault files restored from a backup: confirm or restart the feed first")

// MaxReplay bounds the records one replay carries.
const MaxReplay = 256

// MaxReplayBytes bounds the encoded replay request, including optional proofs.
// It matches the signed JSON request limit applied before the replay handler.
const MaxReplayBytes = 1 << 20

// Replay is the body of POST /api/vaults/{id}/replay (vault spec, "After a capsule restore"):
// the records a device holds past the restored head, the signing keys their pins name, and a
// fresh witness checkpoint of the head they end at. Each record's state, its generation's
// recipient, previous and name index included, is covered by the record's hash.
type Replay struct {
	Records    []Record   `json:"records"`
	Keys       []Key      `json:"keys"`
	Checkpoint Checkpoint `json:"checkpoint"`
	// Membership is the terminal record named by Checkpoint, for callers absent from the batch.
	Membership *Record `json:"membership,omitempty"`
	// Recovery holds public authority proofs keyed by the sequence of each replayed rekey.
	Recovery map[int64][]RecoveryRecord `json:"recovery,omitempty"`
	// ConfirmHead, from a manager, names the exact head to install when the witness was restored
	// since the vault's capsule state (Checkpoint.RestoredMS): its head then cannot say which is
	// newest. With records, the staged end must equal ConfirmHead; with an empty batch, staged
	// records above ConfirmHead are discarded and ConfirmHead is installed.
	ConfirmHead *Head `json:"confirm_head,omitempty"`
}
