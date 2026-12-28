package vaultmobile

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

var errAnswer = errors.New("KyDrive's answer can't be read")

// transport is vaulttest.Transport over the app's requests, for one run of the device.
type transport struct {
	*record // SeenHeads, SeenCheckpoint and PutSeen

	c       *client
	vault   string
	history *history
	witness witness

	// members is the members' checkpoint this run compared with. newest holds the feed checkpoints read
	// with the feed, until the device appends to its record: from then on it needs later ones.
	// given is what the device was answered, by log (nil: the witness has no such log).
	members *vault.Checkpoint
	newest  map[string]*vault.Checkpoint
	given   map[string]*vault.Checkpoint
}

var _ vaulttest.Transport = (*transport)(nil)

func newTransport(c *client, r *record, id string, h *history) *transport {
	return &transport{record: r, c: c, vault: id, history: h, witness: c.feedWitness(id),
		newest: map[string]*vault.Checkpoint{}, given: map[string]*vault.Checkpoint{}}
}

// Membership asks once a run: Client.once has compared the members' keys under the same checkpoint.
func (t *transport) Membership() ([]vault.Record, vault.Checkpoint, error) {
	h := t.history
	if t.members != nil {
		return h.records, *t.members, nil
	}
	cp, err := t.witness.forward(h.head.Log, h.receipts)
	if err != nil {
		return nil, vault.Checkpoint{}, err
	}
	if cp == nil {
		return nil, vault.Checkpoint{}, errNoCheckpoint
	}
	// A witness ahead has seen a record the history lacks: it is read again.
	if cp.Head.Sequence > int64(len(h.records)) {
		return nil, vault.Checkpoint{}, errMembersMoved
	}
	t.members = cp
	return h.records, *cp, nil
}

// Feed reads the whole feed, then gives the witness the receipts it lacks.
func (t *transport) Feed() ([]vault.FeedEntry, error) {
	var entries []vault.FeedEntry
	var restored, members bool
	for after, first := int64(0), true; ; first = false {
		var page struct {
			Entries  []vault.FeedEntry `json:"entries"`
			Next     int64             `json:"next"`
			More     bool              `json:"more"`
			Restored bool              `json:"restored"`
			Members  bool              `json:"membership_restored"`
		}
		err := t.c.get(fmt.Sprintf("/api/vaults/%s/feed?after=%d", t.vault, after), nil, &page)
		if isStatus(err, http.StatusConflict) {
			return nil, errRestoreClosed
		}
		if err != nil {
			return nil, err
		}
		if first {
			restored, members = page.Restored, page.Members
		} else if page.Restored != restored || page.Members != members {
			return nil, errRestoreMoved // its pages would be of two states
		}
		if entries = append(entries, page.Entries...); len(entries) > maxFeed {
			return nil, errCheckSize
		}
		if !page.More || len(page.Entries) == 0 {
			break
		}
		if page.Next <= after {
			return nil, errAnswer
		}
		after = page.Next
	}
	lengths, err := countFeed(entries)
	if err != nil {
		return nil, err
	}
	return entries, t.forwardFeed(lengths)
}

// countFeed is the length of every epoch's log. Each starts with its anchor, and an epoch a restart
// skipped holds that alone.
func countFeed(entries []vault.FeedEntry) ([]int64, error) {
	lengths := []int64{1}
	for _, e := range entries {
		if e.Restart != nil {
			if e.Restart.Epoch < 0 || e.Restart.Epoch >= vault.MaxFeedEpochs {
				return nil, errAnswer
			}
			for int64(len(lengths)) <= e.Restart.Epoch {
				lengths = append(lengths, 1)
			}
		}
		lengths[len(lengths)-1]++
	}
	return lengths, nil
}

func (t *transport) forwardFeed(lengths []int64) error {
	membership := t.history.head.Log
	for epoch, length := range lengths {
		log := vault.FeedLog(membership, int64(epoch))
		cp, err := t.forwardEpoch(epoch, log, length)
		if err != nil {
			return err
		}
		t.newest[log] = cp
	}
	// An epoch the feed does not hold but the witness knows is a restart the server hides.
	next := vault.FeedLog(membership, int64(len(lengths)))
	cp, err := t.witness.known(next)
	if err != nil {
		return err
	}
	t.newest[next] = cp
	return nil
}

func (t *transport) forwardEpoch(epoch int, log string, length int64) (*vault.Checkpoint, error) {
	cp, err := t.witness.known(log)
	if err != nil {
		return nil, err
	}
	var after int64
	if cp != nil {
		after = cp.Head.Sequence
	}
	for after < length {
		var page struct {
			Log      string          `json:"log"`
			Receipts []vault.Receipt `json:"receipts"`
		}
		if err := t.c.get(fmt.Sprintf("/api/vaults/%s/feed/receipts?epoch=%d&after=%d", t.vault, epoch, after), nil, &page); err != nil {
			return nil, err
		}
		if page.Log != log {
			return nil, errAnswer
		}
		if len(page.Receipts) == 0 {
			break
		}
		last := page.Receipts[len(page.Receipts)-1].Link.Sequence
		if last <= after {
			return nil, errAnswer
		}
		next, err := t.witness.post(log, page.Receipts)
		if err != nil {
			return nil, err
		}
		if next == nil {
			break
		}
		after, cp = last, next
	}
	return cp, nil
}

func (t *transport) Checkpoint(log string) (vault.Checkpoint, bool, error) {
	cp, ok := t.newest[log]
	if !ok {
		var err error
		if cp, err = t.witness.known(log); err != nil {
			return vault.Checkpoint{}, false, err
		}
	}
	t.given[log] = cp
	if cp == nil {
		return vault.Checkpoint{}, false, nil
	}
	return *cp, true, nil
}

func (t *transport) Cancel(id string) (string, bool, error) {
	clear(t.newest)
	var out struct {
		State string `json:"state"`
	}
	if t.c.call("POST", "/api/vaults/"+t.vault+"/intents/"+id+"/cancel", nil, struct{}{}, &out) != nil {
		return "", false, nil // the intent stays
	}
	return out.State, true, nil
}

func (t *transport) PutSeen(w vaultclient.SeenWrite, generation int64, reserve string) (string, error) {
	clear(t.newest)
	return t.record.PutSeen(w, generation, reserve)
}

// Notice is for signing a restart, which this client does not do.
func (t *transport) Notice() (*vault.RestoreNotice, error) { return nil, nil }

// sameCheckpoint reports whether two answers name the same head and the same restore.
func sameCheckpoint(a, b *vault.Checkpoint) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Head == b.Head && a.RestoredMS == b.RestoredMS
}
