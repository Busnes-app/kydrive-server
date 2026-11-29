package vault

import "errors"

// ErrRestored refuses a write to a vault restored from a backup until a member replays it.
var ErrRestored = errors.New("vault restored from a backup: replay its log first")

// MaxReplay bounds the records one replay carries.
const MaxReplay = 256

// Replay is the body of POST /api/vaults/{id}/replay (vault spec, "After a capsule restore"):
// the records a device holds past the restored head, the signing keys their pins name, and a
// fresh witness checkpoint of the head they end at. Each record's state, its generation's
// recipient, previous and name index included, is covered by the record's hash.
type Replay struct {
	Records    []Record   `json:"records"`
	Keys       []Key      `json:"keys"`
	Checkpoint Checkpoint `json:"checkpoint"`
}
