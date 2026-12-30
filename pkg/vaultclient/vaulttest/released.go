package vaulttest

import (
	"errors"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// ReleasedKept is what the device kept of the vault apart from its Storage, for a released open.
type ReleasedKept struct {
	// Records are the membership records of its last open; Feed the feed it sealed then
	// (vaultclient.SealFeed). Either may be missing.
	Records []vault.Record
	Feed    []byte
}

// Released opens a workspace that stays closed after a restore in its older state, to read only
// (rollback spec §5.4), for a device the server confirmed a release to. It compares that state with
// all the device, its record and the witness know, and stores nothing: not the pins, not the
// generation floor. t is asked for the membership, the feed, the record and checkpoints only.
// A refusal is the second result.
func (r *Reference) Released(t Transport, kept ReleasedKept) (released *vaultclient.Released, refusal, err error) {
	reader := *r
	reader.storage = readingStorage{r.storage}
	released, refusal, err = reader.released(t, kept)
	r.Witnessed = max(r.Witnessed, reader.Witnessed)
	return released, refusal, err
}

// readingStorage is a Storage that takes no write.
type readingStorage struct{ Storage }

func (readingStorage) Update(map[string][]byte, []string) error {
	return errors.New("A released workspace stores nothing")
}

func (r *Reference) released(t Transport, kept ReleasedKept) (*vaultclient.Released, error, error) {
	st, err := r.Snapshot()
	if err != nil {
		return nil, nil, err
	}
	var data []byte
	if st.Cancelled != nil {
		data = []byte(*st.Cancelled)
	}
	cancelled, err := vaultclient.DecodeCancelled(r.vault(), data, st.CancelledRecorded)
	if err != nil {
		return nil, err, nil
	}
	read, err := r.readRecord(t, st.SeenPin, st.SeenGeneration)
	if err != nil {
		if Code(err) == Refused {
			return nil, nil, err
		}
		return nil, err, nil
	}
	if !read.available {
		return nil, errUnrecorded, nil
	}
	identity, err := r.cfg.Identity.Identity()
	if err != nil {
		return nil, nil, err
	}
	session, err := vaultclient.NewSession(r.cfg.User, r.cfg.Org, identity)
	if err != nil {
		return nil, nil, err
	}
	session.RaiseWitnessed(r.Witnessed)
	records, cp, err := t.Membership()
	if err != nil {
		return nil, nil, err
	}
	in := vaultclient.ReleasedInput{Held: kept.Records, HistoryInput: vaultclient.HistoryInput{Kind: r.cfg.Kind, Invite: r.cfg.Invite, Records: records, Keys: r.cfg.Keys,
		Recovery: r.cfg.Recovery, Checkpoint: cp, WitnessKey: r.cfg.WitnessKey, Pin: st.MembershipPin, FirstOpen: st.MembershipPin == nil}}
	check := vaultclient.FeedCheck{Pin: st.FeedPin, FirstOpen: st.FeedPin == nil, Cancelled: &cancelled}
	if read.record != nil {
		check.Evidence = read.record.Evidence(r.vault())
		if slot, ok := read.record.Slot(r.vault()); ok {
			in.Pins, check.Record = []vault.Head{slot.Membership}, &slot
		}
	}
	released, err := session.OpenReleased(in)
	if err != nil {
		return nil, err, nil
	}
	refusal, err := r.releasedFeed(released, t, kept.Feed, check)
	r.Witnessed = max(r.Witnessed, released.Witnessed())
	if refusal != nil || err != nil {
		released.Close()
		return nil, refusal, err
	}
	return released, nil, nil
}

func (r *Reference) releasedFeed(released *vaultclient.Released, t Transport, sealed []byte, check vaultclient.FeedCheck) (refusal, err error) {
	if len(sealed) > 0 {
		released.Known(r.cfg.Device, sealed)
	}
	entries, err := t.Feed()
	if err != nil {
		return nil, err
	}
	parts, more := t.(FeedParts)
	for {
		if err := released.VerifyFeed(entries); err != nil {
			return err, nil
		}
		if !more || len(entries) == 0 {
			break
		}
		if entries, err = parts.MoreFeed(); err != nil {
			return nil, err
		}
	}
	logs, err := released.FeedLogs()
	if err != nil {
		return err, nil
	}
	for _, log := range logs {
		cp, ok, err := t.Checkpoint(log)
		if err != nil {
			return nil, err
		}
		if !ok {
			return errors.New("The witness has no checkpoint of an epoch the feed holds"), nil
		}
		check.Checkpoints = append(check.Checkpoints, cp)
	}
	return released.CheckFeed(check), nil
}
