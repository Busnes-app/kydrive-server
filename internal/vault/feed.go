package vault

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// The feed log (rollback spec, "Tree and file rollback: the feed log"). Every feed entry, a
// tree statement, a version manifest or a manager's restart, is a Link in a hash chain the
// witness keeps as it keeps the membership log, so a device can tell a feed that stops before
// one it or the witness saw. The chain is cut into epochs: epoch 0 starts the vault, and each
// restart after a restore from a backup starts the next. Each epoch is its own witness log,
// whose first link is fixed by the membership log and the epoch number, so every log can be
// forwarded again from KyDrive's receipts after the witness itself is restored or replaced.

const (
	feedDomain          = "kydrive-vault-feed-v1"
	feedRestartDomain   = "kydrive-vault-feed-restart-v1"
	feedRestartV2Domain = "kydrive-vault-feed-restart-v2"
	// MaxFeedEpochSkip bounds the epochs one restart may move the feed ahead.
	MaxFeedEpochSkip = 64
	// MaxFeedEpochs bounds a vault's epochs over its lifetime: no restart names epoch 256 or
	// later, which bounds every walk over a feed's epochs (rollback protection §5.3).
	MaxFeedEpochs = 256
)

// NoNotice is a v2 restart's Notice when no operator notice backs it: the discard path.
var NoNotice = strings.Repeat("0", 64)

// FeedAnchor is link 1 of a feed epoch's log: it names the membership log and the epoch.
func FeedAnchor(membership string, epoch int64) Link {
	return Link{Sequence: 1, Record: Digest([]byte(feedDomain + "\x00" + membership + "\x00" + strconv.FormatInt(epoch, 10)))}
}

// FeedLog is a feed epoch's log ID, its anchor's hash.
func FeedLog(membership string, epoch int64) string { return FeedAnchor(membership, epoch).Hash() }

// FeedGenesis is the head of a feed epoch with no entries.
func FeedGenesis(membership string, epoch int64) Head {
	log := FeedLog(membership, epoch)
	return Head{Log: log, Sequence: 1, Hash: log}
}

// FeedRestart is a manager's acknowledgement, after KyDrive was restored from a backup, that
// the feed entries of From's epoch between From (the head the restored KyDrive serves, which
// the manager's device verified) and Lost (the newest head of that epoch the witness or the
// manager's device holds) are gone, and so is every epoch between From's and Epoch. It is the
// first entry of epoch Epoch, normally the next one; a later one when the backup predates an
// earlier restart whose epochs the witness already holds. Document.File is the vault's own ID.
//
// A v2 restart (domain kydrive-vault-feed-restart-v2) carries Notice: the digest of the
// operator's RestoreNotice it was accepted under, or NoNotice. A v1 restart has no Notice
// (omitted, so its signed bytes are unchanged) and reads as NoNotice; only feeds written
// before v2 hold one, and new restarts are always v2.
type FeedRestart struct {
	Document
	From      Head   `json:"from"`
	Lost      Head   `json:"lost"`
	Epoch     int64  `json:"epoch"`
	Notice    string `json:"notice,omitempty"`
	Signature []byte `json:"signature"`
}

func (r FeedRestart) domain() string {
	if r.Notice == "" {
		return feedRestartDomain
	}
	return feedRestartV2Domain
}

// Noticed reports whether an operator notice backs the restart.
func (r FeedRestart) Noticed() bool { return r.Notice != "" && r.Notice != NoNotice }

// WithinCaps reports whether r may follow a feed at epoch epoch under the epoch limits: at
// most MaxFeedEpochSkip ahead, and below MaxFeedEpochs.
func (r FeedRestart) WithinCaps(epoch int64) bool {
	return r.Epoch <= epoch+MaxFeedEpochSkip && r.Epoch < MaxFeedEpochs
}

func (r FeedRestart) unsigned() []byte {
	r.Signature = nil
	data, _ := json.Marshal(r)
	return data
}

func (r FeedRestart) Sign(key *hybridsig.PrivateKey) (FeedRestart, error) {
	var err error
	r.Signature, err = key.Sign(r.domain(), r.unsigned())
	return r, err
}

// Valid checks the restart's shape: the vault names itself, Lost is From or past it in one log,
// and the epoch is a later one. Whether something was lost depends on From's epoch (Restarts).
func (r FeedRestart) Valid() bool {
	return r.Document.valid() && r.File == r.Vault && validLoss(r.From, r.Lost, r.Epoch) &&
		(r.Notice == "" || validDigest(r.Notice))
}

// validLoss: Lost is From or past it in one log, and the epoch is a later one than epoch 0.
func validLoss(from, lost Head, epoch int64) bool {
	return validDigest(from.Log) && from.Log == lost.Log && validDigest(from.Hash) && validDigest(lost.Hash) &&
		from.Sequence >= 1 && lost.Sequence >= from.Sequence && (lost.Sequence > from.Sequence || lost.Hash == from.Hash) && epoch >= 1
}

// Restarts reports whether r may follow a feed at epoch epoch: it starts a later epoch, and
// acknowledges a loss, entries of From's epoch or whole epochs skipped.
func (r FeedRestart) Restarts(epoch int64) bool {
	return r.Epoch > epoch && (r.Lost.Sequence > r.From.Sequence || r.Epoch > epoch+1)
}

func (r FeedRestart) Verify(key *hybridsig.PublicKey) error {
	if !r.Valid() || key == nil || key.Verify(r.domain(), r.unsigned(), r.Signature) != nil {
		return ErrInvalid
	}
	return nil
}

// Record names an entry's content, signatures included: SHA-256 of its JSON without the
// server's cursor. The encoding is Go's encoding/json of these structs; the golden vectors in
// feed_test.go fix it for other implementations.
func (e FeedEntry) Record() string {
	data, _ := json.Marshal(struct {
		Op       *Deletion    `json:"op,omitempty"`
		Revision *Revision    `json:"revision,omitempty"`
		Restart  *FeedRestart `json:"restart,omitempty"`
	}{e.Op, e.Revision, e.Restart})
	return Digest(data)
}

// Valid reports that the entry holds exactly one of a statement, a manifest or a restart.
func (e FeedEntry) Valid() bool {
	n := 0
	for _, set := range []bool{e.Op != nil, e.Revision != nil, e.Restart != nil} {
		if set {
			n++
		}
	}
	return n == 1
}

// FeedLink is the link e adds to a feed whose head is head in epoch epoch, with the epoch it
// lands in: a restart is link 2 of its epoch's log, anything else extends head.
func FeedLink(membership string, epoch int64, head Head, e FeedEntry) (Link, int64) {
	return FeedLinkOf(membership, epoch, head, e, e.Record())
}

// FeedLinkOf is FeedLink for an entry whose Record the caller has.
func FeedLinkOf(membership string, epoch int64, head Head, e FeedEntry, record string) (Link, int64) {
	if e.Restart != nil {
		epoch = e.Restart.Epoch
		head = FeedGenesis(membership, epoch)
	}
	return Link{Sequence: head.Sequence + 1, Previous: head.Hash, Record: record}, epoch
}
