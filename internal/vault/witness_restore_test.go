//go:build unix

package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

type witnessFixture struct {
	t                  *testing.T
	ctx                context.Context
	db, marker         string
	signing, publisher *hybridsig.PrivateKey
	log                string
	links              []Link
}

func newWitnessFixture(t *testing.T) *witnessFixture {
	signing, _ := hybridsig.Generate()
	publisher, _ := hybridsig.Generate()
	f := &witnessFixture{t: t, ctx: t.Context(), db: filepath.Join(t.TempDir(), "witness.db"), marker: markerPath(t), signing: signing, publisher: publisher}
	f.links = []Link{{Sequence: 1, Record: Digest([]byte("record 1"))}}
	f.log = f.links[0].Hash()
	w, err := InitializeWitness(f.ctx, f.db, f.marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	return f
}

func (f *witnessFixture) open() (*Witness, error) {
	return OpenWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public())
}

func (f *witnessFixture) restore() Restored {
	f.t.Helper()
	r, err := RestoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public())
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// advance witnesses one more head: the log's next link, or its first.
func (f *witnessFixture) advance(w *Witness) Checkpoint {
	f.t.Helper()
	if cp, err := w.Current(f.ctx, f.log); err == nil && cp.Head.Sequence == int64(len(f.links)) {
		last := f.links[len(f.links)-1]
		f.links = append(f.links, Link{Sequence: last.Sequence + 1, Previous: last.Hash(), Record: Digest([]byte{byte(len(f.links))})})
	}
	receipts := make([]Receipt, len(f.links))
	for i, l := range f.links {
		receipts[i], _ = SignReceipt(f.publisher, f.log, l)
	}
	cp, err := w.Advance(f.ctx, f.log, receipts)
	if err != nil {
		f.t.Fatal(err)
	}
	return cp
}

func (f *witnessFixture) backup(w *Witness, name string) string {
	f.t.Helper()
	to := filepath.Join(filepath.Dir(f.db), name)
	copyDatabase(f.t, w.db, to)
	return to
}

func (f *witnessFixture) put(backup string) {
	f.t.Helper()
	data, err := os.ReadFile(backup)
	if err == nil {
		err = os.WriteFile(f.db, data, 0600)
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// A restore never lowers the marker: after restoring one backup and a few new heads, a backup
// that is newer than the first but older than the heads the witness signed before the restore
// is still refused (independent review #2).
func TestWitnessRestoreKeepsMarkerMonotonic(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.advance(w) // counter 1
	early := f.backup(w, "early.db")
	f.advance(w)
	f.advance(w) // counter 3
	later := f.backup(w, "later.db")
	f.advance(w) // counter 4: the heads both backups lack
	w.Close()

	f.put(early)
	if r := f.restore(); r != (Restored{Counter: 1, Replaced: 4, Marker: 5, Lossy: true}) {
		t.Fatalf("restore = %+v", r)
	}
	w, err = f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.links = f.links[:1]
	f.advance(w) // one new head after the restore
	w.Close()
	f.put(later) // its counter 3 is above everything the restored copy has counted since
	if w, err := f.open(); !errors.Is(err, ErrRolledBack) {
		if w != nil {
			w.Close()
		}
		t.Fatalf("opened a backup older than heads signed before the restore: %v", err)
	}
}

// A restore that lost heads stamps every later checkpoint with its time, on new and old logs,
// and a later restore never moves the stamp back. A witness never restored signs the old bytes.
func TestWitnessLossyRestoreStampsCheckpoints(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	if cp := f.advance(w); cp.RestoredMS != 0 || strings.Contains(string(cp.message()), "restored") {
		t.Fatalf("a witness never restored stamped %d: %s", cp.RestoredMS, cp.message())
	}
	early := f.backup(w, "early.db")
	f.advance(w)
	w.Close()
	f.put(early)
	r := f.restore()
	if !r.Lossy {
		t.Fatalf("restore = %+v", r)
	}
	w, err = f.open()
	if err != nil {
		t.Fatal(err)
	}
	cp, err := w.Current(f.ctx, f.log)
	if err != nil || cp.RestoredMS == 0 {
		t.Fatalf("restored witness checkpoint %+v, %v", cp, err)
	}
	if VerifyCheckpoint(f.signing.Public(), cp, cp.Head, w.now()) != nil {
		t.Fatal("stamped checkpoint does not verify")
	}
	forged := cp
	forged.RestoredMS = 0
	if VerifyCheckpoint(f.signing.Public(), forged, cp.Head, w.now()) == nil {
		t.Fatal("the stamp is not signed")
	}
	first := cp.RestoredMS
	f.links = f.links[:1]
	if next := f.advance(w); next.RestoredMS != first {
		t.Fatalf("an advance after the restore carried %d, want %d", next.RestoredMS, first)
	}
	w.Close()
	// Restoring a copy that is not behind (nothing lost) keeps the stamp.
	if r := f.restore(); r.Lossy {
		t.Fatalf("a current copy restored as lossy: %+v", r)
	}
	w, err = f.open()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if cp, err := w.Current(f.ctx, f.log); err != nil || cp.RestoredMS != first {
		t.Fatalf("stamp after a lossless restore = %d, %v; want %d", cp.RestoredMS, err, first)
	}
}

// The one-time upgrade (a database from before the counter, no marker) loses nothing it can
// know of and stamps nothing; a database with a counter and no marker (the host was lost) may
// have lost heads and is stamped.
func TestWitnessRestoreUpgradeAndLostHost(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.advance(w)
	if _, err := w.db.ExecContext(f.ctx, `DROP TABLE witness_counter`); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := os.Remove(f.marker); err != nil {
		t.Fatal(err)
	}
	if r := f.restore(); r != (Restored{Counter: 0, Replaced: -1, Marker: 1}) {
		t.Fatalf("upgrade = %+v", r)
	}
	if err := os.Remove(f.marker); err != nil { // now the host and its marker are lost
		t.Fatal(err)
	}
	if r := f.restore(); r != (Restored{Counter: 1, Replaced: -1, Marker: 2, Lossy: true}) {
		t.Fatalf("lost host = %+v", r)
	}
}

// The marker must be a regular file in an owner-only directory that is not a link, and one
// process at a time holds it (independent review #8).
func TestWitnessMarkerFileAndLock(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	// A second process, serving or restoring, is refused while the first runs.
	if other, err := f.open(); err == nil {
		other.Close()
		t.Fatal("two witnesses opened one marker")
	}
	if _, err := RestoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public()); err == nil || !strings.Contains(err.Error(), "another witness process") {
		t.Fatalf("restored under a running witness: %v", err)
	}
	if again, err := InitializeWitness(f.ctx, filepath.Join(t.TempDir(), "other.db"), f.marker, f.signing, f.publisher.Public()); err == nil {
		again.Close()
		t.Fatal("initialized under a running witness")
	}
	w.Close()

	refused := func(why string) {
		t.Helper()
		if w, err := f.open(); err == nil {
			w.Close()
			t.Fatalf("opened with %s", why)
		}
	}
	dir := filepath.Dir(f.marker)
	data, err := os.ReadFile(f.marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.marker, []byte("not a number\n"), 0600); err != nil {
		t.Fatal(err)
	}
	refused("a malformed marker")
	elsewhere := filepath.Join(t.TempDir(), "marker")
	if err := os.WriteFile(elsewhere, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, f.marker); err != nil {
		t.Fatal(err)
	}
	refused("a marker that is a link")
	if err := os.Remove(f.marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.marker, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	refused("a marker directory others can read and list")
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(dir, linked); err != nil {
		t.Fatal(err)
	}
	if w, err := OpenWitness(f.ctx, f.db, filepath.Join(linked, filepath.Base(f.marker)), f.signing, f.publisher.Public()); err == nil {
		w.Close()
		t.Fatal("opened through a linked marker directory")
	}
	w, err = f.open() // and the genuine marker still opens
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
}
