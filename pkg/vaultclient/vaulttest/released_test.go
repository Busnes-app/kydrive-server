package vaulttest

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// readingTransport fails the test when a released open asks for more than it may.
type readingTransport struct {
	*ServedTransport
	t *testing.T
}

func (r readingTransport) Cancel(string) (string, bool, error) {
	r.t.Error("a released open cancelled a write")
	return "", false, nil
}

func (r readingTransport) PutSeen(vaultclient.SeenWrite, int64, string) (string, error) {
	r.t.Error("a released open wrote the device record")
	return PutNoAnswer, nil
}

func (r readingTransport) Notice() (*vault.RestoreNotice, error) {
	r.t.Error("a released open asked for a restart's notice")
	return nil, nil
}

// A device that had the workspace open, later member and file changes, and a restore to before them
// that nobody could close: the ordinary open refuses, the released one shows the older files, the
// ordinary one goes on refusing, and nothing the device stored has changed.
func TestReleasedOpen(t *testing.T) {
	w, err := newWorld(time.Now(), vault.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	folder := uuid.NewString()
	add := func(id string) {
		t.Helper()
		e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: id, Name: id})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.push(e); err != nil {
			t.Fatal(err)
		}
	}
	add(folder)
	before := w.honest(w.entries)
	records := append([]vault.Record(nil), w.records...)
	add(uuid.NewString())
	late := w.honest(w.entries)
	id, err := vaultclient.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.admit("usr_later", id); err != nil {
		t.Fatal(err)
	}
	now := w.honest(w.entries)
	now.Seen = w.noRecord()
	serve := func(s Served) *ServedTransport {
		t.Helper()
		tr, err := NewServedTransport(s)
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	r := NewReference(w.config(editorUser), NewMemoryStorage())
	first := serve(now)
	if res, err := r.Open(first, false); err != nil || res.Code != OK {
		t.Fatalf("open %+v %v", res, err)
	}
	restored := before
	restored.Membership, restored.MembershipCheckpoint, restored.Checkpoints, restored.Seen = records, now.MembershipCheckpoint, late.Checkpoints, now.Seen
	refused := func(when string) {
		t.Helper()
		if res, err := r.Open(serveFrom(t, serve(restored), first), false); err != nil || res.Shown != nil {
			t.Fatalf("%s the ordinary open answers %+v %v", when, res, err)
		}
	}
	refused("before")
	st, err := r.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	released, refusal, err := r.Released(readingTransport{serveFrom(t, serve(restored), first), t}, ReleasedKept{Records: w.records})
	if err != nil || refusal != nil {
		t.Fatal(refusal, err)
	}
	if items := released.Children(""); len(items) != 1 || items[0].ID != folder {
		t.Fatalf("it shows %+v", items)
	}
	if r.Witnessed == 0 {
		t.Error("the witness's date is not counted")
	}
	released.Close()
	after, err := r.Snapshot()
	if err != nil || !reflect.DeepEqual(st, after) {
		t.Errorf("the device stored %+v, %v; it had %+v", after, err, st)
	}
	refused("after")

	refuse := func(name string, want error, change func(*Served), device func(*State)) {
		t.Helper()
		s := restored
		change(&s)
		stored := st
		device(&stored)
		r := NewReference(w.config(editorUser), NewMemoryStorage())
		if err := r.Seed(stored); err != nil {
			t.Fatal(err)
		}
		released, refusal, err := r.Released(readingTransport{serveFrom(t, serve(s), first), t}, ReleasedKept{Records: w.records})
		if released != nil || err != nil || !errors.Is(refusal, want) {
			t.Errorf("%s: %v, %v, want %v", name, refusal, err, want)
		}
	}
	none, same := func(*Served) {}, func(*State) {}
	other := func(h vault.Head) *vault.Head { h.Hash = vault.Digest([]byte("other")); return &h }
	refuse("another list of members", vaultclient.ErrReleasedForked, none, func(s *State) { s.MembershipPin = other(*s.MembershipPin) })
	refuse("another feed", vaultclient.ErrFeedForked, none, func(s *State) { s.FeedPin = other(*s.FeedPin) })
	refuse("a damaged cancelled list", vaultclient.ErrCancelledDamaged, none, func(s *State) { s.CancelledRecorded = 1 })
	refuse("no device record", errUnrecorded, func(s *Served) { s.Seen = nil }, same)
	refuse("a witness that knows less", vaultclient.ErrReleasedUnwitnessed, func(s *Served) {
		s.MembershipCheckpoint = w.sign(w.witness, vault.Head{Log: w.mlog(), Sequence: 1, Hash: w.mlog()}, w.now, 0)
	}, same)
	s := restored
	s.Checkpoints = nil
	if released, refusal, err := r.Released(readingTransport{serveFrom(t, serve(s), first), t}, ReleasedKept{}); released != nil || refusal == nil || err != nil {
		t.Errorf("a feed the witness does not know: %v %v", refusal, err)
	}
}

// serveFrom is tr with the device record as last left it, when tr serves one.
func serveFrom(t *testing.T, tr, last *ServedTransport) *ServedTransport {
	t.Helper()
	if tr.Served.Seen != nil {
		if err := tr.continueFrom(last); err != nil {
			t.Fatal(err)
		}
	}
	return tr
}
