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
	// ErrFeedForked: a floor names the same log and sequence as the served feed with another
	// hash, or two floors do. Neither wins; the vault stays closed. It starts as
	// ErrFeedRolledBack does, so the web vault shows the same refusal.
	ErrFeedForked = errors.New("This workspace's files are not the ones this device or your other devices have seen. The server may have been changed. Do not add files; tell your administrator.")
	// ErrFeedPastHold: the record holds the vault (SeenSlot.Held) and the served feed is not
	// exactly its held head: a write one of the account's devices cancelled, whose evidence the
	// record could not take, may be in it. Nothing from it is shown.
	ErrFeedPastHold = errors.New("This workspace is read-only on all your devices because one of them could not record a cancelled change, and its files have changed since then, so they are not shown. To keep working, a manager must move its files to a new workspace. Tell your administrator.")
	// ErrRestoreNotCovered: a restart would not cover a floor this device holds.
	ErrRestoreNotCovered = errors.New("This restored copy does not cover what this device has seen")
	// ErrRestoreNotice: the restore notice does not verify or does not bind the restart.
	ErrRestoreNotice = errors.New("The restore notice does not match this restored copy")
	// ErrRestoreEpochCap: the restart would pass the per-restart or lifetime epoch cap.
	ErrRestoreEpochCap = errors.New("This workspace has been restored too many times to accept another restored copy")
)

// FeedCheck is what CheckFeed compares the verified feed with.
type FeedCheck struct {
	// Pin is the newest feed head this device confirmed for the vault (CheckFeed's result),
	// kept on the device. A nil Pin with no Pins and no Record needs FirstOpen.
	Pin       *vault.Head
	FirstOpen bool
	// Pins are further floors (rollback protection §4.3), each checked on its own: held by the
	// served feed, or covered by a verified restart in it.
	Pins []vault.Head
	// Cancelled is this device's cancelled list for the vault (DecodeCancelled), which every
	// check needs: a feed holding a cancelled head or a listed entry record is refused.
	Cancelled *Cancelled
	// Evidence is the verified seen-heads record head's cancellation evidence for the vault
	// (SeenRecord.Evidence): another device of the account cancelled these heads and records.
	Evidence []SeenEvidence
	// Record is the vault's slot in the verified seen-heads record head (VerifySeen), if any.
	// Its feed head is a floor too, and a non-zero Via must be a restart the served feed holds,
	// starting the slot's epoch. A held slot (SeenSlot.Held) admits its feed head alone.
	Record *SeenSlot
	// Checkpoints are the witness's fresh checkpoints of every epoch's log (FeedLogs, all but
	// the last, skipped epochs included), asked for after forwarding the receipts each lacked.
	Checkpoints []vault.Checkpoint
	// NextUnknown: the witness answered that it has no log for the next epoch (FeedLogs' last),
	// so no restart beyond the served feed was ever forwarded.
	NextUnknown bool
}

// floors are every floor in, the local pin first.
func (in FeedCheck) floors() []vault.Head {
	var out []vault.Head
	if in.Pin != nil {
		out = append(out, *in.Pin)
	}
	out = append(out, in.Pins...)
	if in.Record != nil {
		out = append(out, in.Record.Feed)
	}
	return out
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
func (t *Tree) holdsFeed(p vault.Head) bool { return t.checkFloor(p) == nil }

// checkFloor checks one floor on its own against the served feed: nil when the feed holds it or
// a verified restart covers it, ErrFeedForked when the feed holds another hash at its log and
// sequence (a closed epoch's Lost included), and ErrFeedRolledBack otherwise.
func (t *Tree) checkFloor(p vault.Head) error {
	if hash, ok := t.links[feedPos{p.Log, p.Sequence}]; ok {
		if hash == p.Hash {
			return nil
		}
		return ErrFeedForked
	}
	if t.skipped[p.Log] {
		// A skipped epoch's anchor is fixed: its genesis head is the log ID itself. Every later
		// position was lost whole.
		switch {
		case p.Sequence < 1:
			return ErrFeedRolledBack
		case p.Sequence == 1 && p.Hash != p.Log:
			return ErrFeedForked
		}
		return nil
	}
	if c, ok := t.closed[p.Log]; ok {
		switch {
		case p == c[1] || p.Sequence > c[0].Sequence && p.Sequence < c[1].Sequence:
			return nil
		case p.Sequence == c[1].Sequence:
			return ErrFeedForked
		}
	}
	return ErrFeedRolledBack
}

// CheckFeed accepts the verified feed only if every floor (the device's pin, Pins, the record
// slot and the Session's floor) is, on its own, held or covered by a verified restart, a record
// slot's Via is a restart the feed holds, every closed epoch's witness head is one it holds or
// its restart acknowledged lost, the current epoch's checkpoint names exactly its head, no
// later epoch exists, and a held record slot names exactly that head (ErrFeedPastHold). It
// returns the head for the caller to store as the next pin (never lowering a stored one).
func (b *Session) CheckFeed(t *Tree, in FeedCheck) (vault.Head, error) {
	logs, err := b.FeedLogs(t)
	if err != nil {
		return vault.Head{}, err
	}
	floors := in.floors()
	if len(floors) == 0 && !in.FirstOpen {
		return vault.Head{}, errors.New("Pass the feed head this device saw last, or FirstOpen")
	}
	if err := t.checkCancelled(in.Cancelled, in.Evidence); err != nil {
		return vault.Head{}, err
	}
	if floor, floored := b.feedFloor[t.vault]; floored {
		floors = append(floors, floor)
	}
	// A fork anywhere wins over a rollback anywhere: neither floor is chosen. Two floors that
	// disagree at one position fork even where a restart covers that position.
	if floorsDisagree(floors) {
		return vault.Head{}, ErrFeedForked
	}
	var refusal error
	for _, p := range floors {
		if err := t.checkFloor(p); errors.Is(err, ErrFeedForked) {
			return vault.Head{}, err
		} else if err != nil {
			refusal = err
		}
	}
	if refusal != nil {
		return vault.Head{}, refusal
	}
	if r := in.Record; r != nil && r.Via != "" {
		if epoch, ok := t.restarts[r.Via]; !ok || epoch != r.Epoch {
			return vault.Head{}, ErrFeedForked
		}
	}
	if r := in.Record; r != nil && r.Held && t.feed != r.Feed {
		return vault.Head{}, ErrFeedPastHold
	}
	if len(in.Checkpoints) != len(logs)-1 {
		return vault.Head{}, errors.New("Ask the witness about every epoch of the feed")
	}
	var clock *vault.Checkpoint // the oldest whose date does not fit
	for i, cp := range in.Checkpoints {
		if cp.Head.Log != logs[i] {
			return vault.Head{}, errCheckpoint
		}
		if err := b.verifyCheckpoint(b.active.witness, cp, cp.Head); errors.Is(err, ErrClock) {
			if clock == nil || cp.IssuedMS < clock.IssuedMS {
				clock = &cp
			}
		} else if err != nil {
			return vault.Head{}, err
		}
		if i < len(in.Checkpoints)-1 && !t.holdsFeed(cp.Head) {
			refusal = ErrFeedRolledBack
			break
		}
	}
	cp := in.Checkpoints[len(in.Checkpoints)-1]
	switch {
	case refusal != nil:
	case cp.Head.Sequence > t.feed.Sequence:
		refusal = ErrFeedBehind
	case cp.Head != t.feed || !in.NextUnknown:
		refusal = ErrFeedRolledBack
	}
	// A date that does not fit proves nothing about the heads: it is the clock only if they all
	// match, and no rollback either. Asked again whether it is an old answer: one accepted after it
	// may be the newer one.
	if clock != nil && (refusal != nil || OldAnswer(*clock, b.witnessed)) {
		return vault.Head{}, errCheckpoint
	} else if clock != nil {
		return vault.Head{}, ErrClock
	} else if refusal != nil {
		return vault.Head{}, refusal
	}
	if b.feedFloor == nil {
		b.feedFloor = map[string]vault.Head{}
	}
	b.feedFloor[t.vault], t.confirmed = t.feed, true
	return t.feed, nil
}

// floorsDisagree reports two floors at the same log and sequence with different hashes.
func floorsDisagree(floors []vault.Head) bool {
	seen := make(map[feedPos]string, len(floors))
	for _, f := range floors {
		pos := feedPos{f.Log, f.Sequence}
		if hash, ok := seen[pos]; ok && hash != f.Hash {
			return true
		}
		seen[pos] = f.Hash
	}
	return false
}

// feedEpoch is the epoch of one of the open vault's feed logs, or -1.
func (b *Session) feedEpoch(log string) int64 {
	for e := int64(0); e < vault.MaxFeedEpochs; e++ {
		if vault.FeedLog(b.active.head.Log, e) == log {
			return e
		}
	}
	return -1
}

// RestartInput is what a manager's SignFeedRestart signs a restart from.
type RestartInput struct {
	// Checkpoint is the feed witness's fresh checkpoint of the current epoch's log.
	Checkpoint vault.Checkpoint
	// Floors are the manager device's floors for the vault: its local pin and its verified
	// record slot's feed head.
	Floors []vault.Head
	// FirstUnknown is the first epoch the witness does not know (FeedLog, then the witness).
	FirstUnknown int64
	// Notice is the operator's notice for this restore, or nil for the discard path (a restart
	// whose Notice is vault.NoNotice). Trust comes from the device's own configuration.
	Notice *vault.RestoreNotice
	Trust  vault.NoticeTrust
}

// SignFeedRestart is a manager's acknowledgement that the current epoch's entries past the
// verified head were lost in a restore, up to the witness's head in in.Checkpoint (the current
// epoch's), and that every epoch between the current one and the restart's was lost. The epoch
// is max(in.FirstUnknown, the highest floor's epoch + 1), at most vault.MaxFeedEpochSkip ahead
// and below vault.MaxFeedEpochs. When the witness was itself restored with loss (a non-zero
// RestoredMS), Lost may extend to a floor of the current epoch that the feed does not hold.
// Every floor must be covered: a floor of the current epoch past Lost, or of a closed epoch the
// feed does not hold, is refused. With a notice, the restart is exactly the notice's (vault,
// From, Lost, Epoch) and the notice must verify (vault.VerifyRestoreNotice); otherwise it is
// refused. ErrClock is told only when nothing else is wrong. Post it with the membership checkpoint
// and this feed checkpoint.
func (b *Session) SignFeedRestart(t *Tree, in RestartInput) (vault.FeedRestart, error) {
	head, err := b.FeedHead(t)
	if err != nil {
		return vault.FeedRestart{}, err
	}
	doc, err := b.undatedDocument(t.vault, true)
	if err != nil {
		return vault.FeedRestart{}, err
	}
	age := b.checkpointAge()
	if age != nil && !errors.Is(age, ErrClock) {
		return vault.FeedRestart{}, age
	}
	if member, _ := b.active.records[len(b.active.records)-1].State.Member(b.user); member.Role != vault.Manager {
		return vault.FeedRestart{}, errors.New("Only a vault manager can accept a restored copy")
	}
	checkpoint := in.Checkpoint
	if checkpoint.Head.Log != head.Log {
		return vault.FeedRestart{}, errCheckpoint
	}
	now := time.Now()
	if err := b.verifyCheckpoint(b.active.witness, checkpoint, checkpoint.Head); errors.Is(err, ErrClock) {
		// Told last. Until then the notice is held against the witness's own date.
		age, now = err, time.UnixMilli(checkpoint.IssuedMS)
	} else if err != nil {
		return vault.FeedRestart{}, err
	}
	if floorsDisagree(in.Floors) {
		return vault.FeedRestart{}, ErrFeedForked
	}
	lost, epoch := checkpoint.Head, in.FirstUnknown
	for _, f := range in.Floors {
		fe := b.feedEpoch(f.Log)
		switch {
		case fe < 0:
			return vault.FeedRestart{}, ErrRestoreNotCovered
		case fe > t.epoch:
			epoch = max(epoch, fe+1) // a later epoch than the served feed's: skipped, lost whole
		case fe < t.epoch:
			if !t.holdsFeed(f) {
				return vault.FeedRestart{}, ErrRestoreNotCovered
			}
		case f.Sequence > lost.Sequence && checkpoint.RestoredMS != 0 && t.checkFloor(f) == ErrFeedRolledBack:
			lost = f
		}
	}
	for _, f := range in.Floors {
		if f.Log == head.Log && !t.holdsFeed(f) && f != lost && (f.Sequence <= head.Sequence || f.Sequence >= lost.Sequence) {
			return vault.FeedRestart{}, ErrRestoreNotCovered
		}
	}
	notice := vault.NoNotice
	if in.Notice != nil {
		notice = in.Notice.Digest()
	}
	r := vault.FeedRestart{Document: doc, From: head, Lost: lost, Epoch: epoch, Notice: notice}
	if lost.Sequence < head.Sequence || !r.Restarts(t.epoch) || !r.Valid() {
		return vault.FeedRestart{}, errors.New("Nothing newer than this copy was seen, so there is nothing to accept")
	}
	if !r.WithinCaps(t.epoch) {
		return vault.FeedRestart{}, ErrRestoreEpochCap
	}
	if in.Notice != nil && vault.VerifyRestoreNotice(*in.Notice, r, in.Trust, b.active.witness, checkpoint, now) != nil {
		return vault.FeedRestart{}, ErrRestoreNotice
	}
	if age != nil {
		return vault.FeedRestart{}, age
	}
	return r.Sign(b.signing)
}

// Restarts are the verified restarts in the feed, oldest first.
func (t *Tree) Restarts() []vault.FeedRestart { return t.restartList }

// CheckRestartNotice checks a restart read from a verified feed against the notice KyDrive
// serves for it: the notice verifies as issued under trust and binds r exactly. Freshness was
// checked when the restart was accepted; a later reader checks only the binding.
func (b *Session) CheckRestartNotice(r vault.FeedRestart, n vault.RestoreNotice, trust vault.NoticeTrust) error {
	if b.active == nil {
		return errors.New("Open a verified vault first")
	}
	if !r.Noticed() || n.VerifyIssued(trust, b.active.witness) != nil || !n.Binds(r) {
		return ErrRestoreNotice
	}
	return nil
}
