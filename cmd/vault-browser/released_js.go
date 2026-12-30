package main

import (
	"encoding/json"
	"errors"
	"syscall/js"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// A workspace that stays closed after a restore, open to read for the manager it was released to
// (rollback spec §5.4). Only these actions reach it: the ordinary ones go on refusing the
// workspace, and nothing here is stored or signed.

// releasedOpener is a file of the released workspace being read.
type releasedOpener struct{ *vaultclient.RevisionOpener }

// knownFeed is the feed this browser stored sealed of the vault, if the page still has it.
func (j jsTransport) knownFeed() ([]byte, error) {
	fn := j.t.Get("knownFeed")
	if fn.Type() != js.TypeFunction {
		return nil, nil
	}
	v, err := await(fn.Call("call", j.t))
	if err != nil || !v.InstanceOf(js.Global().Get("Uint8Array")) || v.Length() > vaultclient.MaxStoredFeed {
		return nil, err
	}
	out := make([]byte, v.Length())
	js.CopyBytesToGo(out, v)
	return out, nil
}

// releasedOpen checks and opens the older state; a close, a lock or another vault meanwhile discards it.
func (b *browser) releasedOpen(d *vaulttest.Reference, t jsTransport, held []vault.Record, generation int) error {
	b.closeReleased()
	run := b.releasedRun
	feed, err := t.knownFeed()
	if err != nil {
		return err
	}
	released, refusal, err := d.Released(t, vaulttest.ReleasedKept{Records: held, Feed: feed})
	if err := errors.Join(refusal, err); err != nil {
		return err
	}
	if b.generation != generation || b.releasedRun != run {
		released.Close()
		return errors.New("The vault was closed during the check")
	}
	b.released = released
	return nil
}

func (b *browser) releasedAction(action string, input json.RawMessage) (any, error) {
	if action == "releasedClose" {
		b.closeReleased()
		return nil, nil
	}
	if b.released == nil {
		return nil, errors.New("Open the released workspace first")
	}
	if action == "releasedList" {
		var in struct{ Parent string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return listed(b.released.Children(in.Parent), b.released.OpenName, b.released.Version), nil
	}
	var in vaultclient.RevisionRead
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	return b.begin(func() (stream, error) {
		o, err := b.released.BeginOpen(in)
		if err != nil {
			return nil, err
		}
		return releasedOpener{o}, nil
	})
}

// closeReleased forgets the released workspace, also one still being opened, and stops what is still
// read from it.
func (b *browser) closeReleased() {
	b.releasedRun++
	if b.released == nil {
		return
	}
	b.released.Close()
	b.released = nil
	for h, s := range b.streams {
		if _, ok := s.(releasedOpener); ok {
			s.Close()
			delete(b.streams, h)
		}
	}
}
