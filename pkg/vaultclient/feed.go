package vaultclient

import (
	"errors"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The feed log (rollback spec, "Tree and file rollback: the feed log"). After VerifyFeed has
// read the whole feed, CheckFeed refuses a feed older than the device's pin, the Session's own
// floor or the witness's heads, so a server cannot show older files or versions as current.
// Until CheckFeed accepts the feed as it stands, the tree is not Confirmed: callers show
// nothing from it and sign nothing on it.

var (
	// ErrFeedRolledBack: the feed is older than one this device or the witness has seen.
	ErrFeedRolledBack = errors.New("This workspace's files are older than this device or the witness has seen. The server may have been restored from a backup or changed. Do not add files; tell your administrator.")
	// ErrFeedBehind: the witness names a newer head of the current epoch. Read the feed again
	// (another device may just have written) and check again; if it persists, the feed was
	// rolled back, and a manager may restart it (SignFeedRestart) only after a known restore.
	ErrFeedBehind = errors.New("The workspace's files changed on the witness after they were read")
)

// FeedCheck is what CheckFeed compares the verified feed with.
type FeedCheck struct {
	// Pin is the newest feed head this device confirmed for the vault (CheckFeed's result),
	// kept on the device. A nil Pin needs FirstOpen.
	Pin       *vault.Head
	FirstOpen bool
	// Checkpoints are the witness's fresh checkpoints of every epoch's log (FeedLogs, all but
	// the last, skipped epochs included), asked for after forwarding the receipts each lacked.
	Checkpoints []vault.Checkpoint
	// NextUnknown: the witness answered that it has no log for the next epoch (FeedLogs' last),
	// so no restart beyond the served feed was ever forwarded.
	NextUnknown bool
}

// FeedHead is the head of the feed's current epoch: its log is the one to forward receipts for.
func (b *Session) FeedHead(t *Tree) (vault.Head, error) {
	if err := b.initFeed(t); err != nil {
		return vault.Head{}, err
	}
	return t.feed, nil
}

// FeedLogs lists the log of every epoch up to the current one, oldest first, then the next
// epoch's, which the witness must not know. Skipped epochs are included: their anchors are
// forwarded and witnessed too, so a rebuilt witness still knows every epoch a restart passed
// and a feed served without that restart is refused (NextUnknown).
func (b *Session) FeedLogs(t *Tree) ([]string, error) {
	if err := b.initFeed(t); err != nil {
		return nil, err
	}
	logs := make([]string, 0, t.epoch+2)
	for e := int64(0); e <= t.epoch+1; e++ {
		logs = append(logs, vault.FeedLog(b.active.head.Log, e))
	}
	return logs, nil
}

// FeedLog is the log of one epoch of the open vault's feed, for a manager looking for the first
// epoch the witness does not know before a restart.
func (b *Session) FeedLog(epoch int64) (string, error) {
	if b.active == nil || epoch < 0 {
		return "", errors.New("Open a verified vault first")
	}
	return vault.FeedLog(b.active.head.Log, epoch), nil
}

// Epoch is the feed's current epoch: a restart starts one past it, or later (SignFeedRestart).
func (t *Tree) Epoch() int64 { return t.epoch }

// Epochs are every epoch up to the current one, skipped ones included, in FeedLogs' order.
func (t *Tree) Epochs() []int64 {
	out := make([]int64, 0, t.epoch+1)
	for e := int64(0); e <= t.epoch; e++ {
		out = append(out, e)
	}
	return out
}

// Confirmed reports that CheckFeed accepted the tree and nothing was applied since.
func (t *Tree) Confirmed() bool { return t.confirmed }

// holdsFeed reports whether p is a head of the verified feed, of a closed epoch between its
// restart's From and Lost, or of an epoch a restart skipped: a manager acknowledged both lost.
func (t *Tree) holdsFeed(p vault.Head) bool {
	if hash, ok := t.links[feedPos{p.Log, p.Sequence}]; ok {
		return hash == p.Hash
	}
	if t.skipped[p.Log] {
		return true
	}
	c, ok := t.closed[p.Log]
	return ok && (p == c[1] || p.Sequence > c[0].Sequence && p.Sequence < c[1].Sequence)
}

// CheckFeed accepts the verified feed only if it holds the device's pin and the Session's floor,
// every closed epoch's witness head is one it holds or its restart acknowledged lost, the
// current epoch's checkpoint names exactly its head, and no later epoch exists. It returns the
// head for the caller to store as the next pin (never lowering a stored one).
func (b *Session) CheckFeed(t *Tree, in FeedCheck) (vault.Head, error) {
	logs, err := b.FeedLogs(t)
	if err != nil {
		return vault.Head{}, err
	}
	if in.Pin == nil && !in.FirstOpen {
		return vault.Head{}, errors.New("Pass the feed head this device saw last, or FirstOpen")
	}
	floor, floored := b.feedFloor[t.vault]
	if in.Pin != nil && !t.holdsFeed(*in.Pin) || floored && !t.holdsFeed(floor) {
		return vault.Head{}, ErrFeedRolledBack
	}
	if len(in.Checkpoints) != len(logs)-1 {
		return vault.Head{}, errors.New("Ask the witness about every epoch of the feed")
	}
	for i, cp := range in.Checkpoints {
		if vault.VerifyCheckpoint(b.active.witness, cp, cp.Head, time.Now()) != nil || cp.Head.Log != logs[i] {
			return vault.Head{}, errors.New("The vault witness checkpoint did not verify")
		}
		if i < len(in.Checkpoints)-1 && !t.holdsFeed(cp.Head) {
			return vault.Head{}, ErrFeedRolledBack
		}
	}
	cp := in.Checkpoints[len(in.Checkpoints)-1]
	if cp.Head.Sequence > t.feed.Sequence {
		return vault.Head{}, ErrFeedBehind
	}
	if cp.Head != t.feed || !in.NextUnknown {
		return vault.Head{}, ErrFeedRolledBack
	}
	if b.feedFloor == nil {
		b.feedFloor = map[string]vault.Head{}
	}
	b.feedFloor[t.vault], t.confirmed = t.feed, true
	return t.feed, nil
}

// SignFeedRestart is a manager's acknowledgement that the current epoch's entries past the
// verified head were lost in a restore, up to the witness's head in checkpoint (the current
// epoch's), and that every epoch between the current one and epoch was lost. epoch is the
// first epoch the witness does not know: the next one, or a later one when the backup predates
// an earlier restart. When the witness was itself restored with loss (a non-zero RestoredMS),
// the manager's own pin may name a later head of the current epoch, which the restart then
// covers too. Post it with the membership checkpoint and this feed checkpoint; afterwards every
// device whose pin it covers opens the feed.
func (b *Session) SignFeedRestart(t *Tree, checkpoint vault.Checkpoint, pin *vault.Head, epoch int64) (vault.FeedRestart, error) {
	head, err := b.FeedHead(t)
	if err != nil {
		return vault.FeedRestart{}, err
	}
	doc, err := b.currentDocument(t.vault, true)
	if err != nil {
		return vault.FeedRestart{}, err
	}
	if member, _ := b.active.records[len(b.active.records)-1].State.Member(b.user); member.Role != vault.Manager {
		return vault.FeedRestart{}, errors.New("Only a vault manager can accept a restored copy")
	}
	if vault.VerifyCheckpoint(b.active.witness, checkpoint, checkpoint.Head, time.Now()) != nil || checkpoint.Head.Log != head.Log {
		return vault.FeedRestart{}, errors.New("The vault witness checkpoint did not verify")
	}
	lost := checkpoint.Head
	if pin != nil && pin.Log == head.Log && pin.Sequence > lost.Sequence && checkpoint.RestoredMS != 0 && !t.holdsFeed(*pin) {
		lost = *pin
	}
	r := vault.FeedRestart{Document: doc, From: head, Lost: lost, Epoch: epoch}
	if lost.Sequence < head.Sequence || !r.Restarts(t.epoch) || epoch > t.epoch+maxEpochSkip || !r.Valid() {
		return vault.FeedRestart{}, errors.New("Nothing newer than this copy was seen, so there is nothing to accept")
	}
	return r.Sign(b.signing)
}
