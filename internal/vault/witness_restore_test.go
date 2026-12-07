//go:build unix

package vault

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A replacement witness initialized during key rotation alongside a KyDrive capsule restore
// stamps its checkpoints from the start and records the stamp in the marker (review r2 #2).
func TestInitializeRestoredWitnessStampsCheckpoints(t *testing.T) {
	signing, _ := hybridsig.Generate()
	publisher, _ := hybridsig.Generate()
	ctx := t.Context()
	db, marker := filepath.Join(t.TempDir(), "witness.db"), markerPath(t)
	w, err := InitializeRestoredWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	link := Link{Sequence: 1, Record: Digest([]byte("genesis"))}
	log := link.Hash()
	receipt, err := SignReceipt(publisher, log, link)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := w.Advance(ctx, log, []Receipt{receipt})
	if err != nil {
		t.Fatal(err)
	}
	if cp.RestoredMS <= 0 {
		t.Fatalf("restored replacement witness did not stamp checkpoint: %+v", cp)
	}
	if err := VerifyCheckpoint(signing.Public(), cp, cp.Head, w.now()); err != nil {
		t.Fatalf("stamped checkpoint did not verify: %v", err)
	}
	m, err := readMarker(marker)
	if err != nil || m.counter != 1 || m.restoredMS != cp.RestoredMS {
		t.Fatalf("marker = %+v, %v; want counter 1 and restoredMS %d", m, err, cp.RestoredMS)
	}
	w.Close()
	w, err = OpenWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if cur, err := w.Current(ctx, log); err != nil || cur.RestoredMS != cp.RestoredMS {
		t.Fatalf("reopened Current = %+v, %v; want restoredMS %d", cur, err, cp.RestoredMS)
	}
}

// A second lossy restore from a pre-first-restore backup on a host whose clock is behind never
// moves restored_ms backwards, because the marker records the highest stamp too (review r2 #4).
func TestWitnessRestoreStampNeverMovesBackOnLaggingClock(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.advance(w) // counter 1
	early := f.backup(w, "early.db")
	f.advance(w) // counter 2
	w.Close()

	firstAt := time.UnixMilli(2_000_000_000_000)
	f.put(early)
	r1, err := restoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public(), func() time.Time { return firstAt })
	if err != nil || !r1.Lossy {
		t.Fatalf("first restore = %+v, %v", r1, err)
	}
	m1, err := readMarker(f.marker)
	if err != nil || m1.restoredMS != firstAt.UnixMilli() {
		t.Fatalf("marker after first restore = %+v, %v; want restoredMS %d", m1, err, firstAt.UnixMilli())
	}

	// Restore the same pre-first-restore backup (restored_ms=0) while the host clock is behind.
	f.put(early)
	behind := firstAt.Add(-time.Minute)
	r2, err := restoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public(), func() time.Time { return behind })
	if err != nil || !r2.Lossy {
		t.Fatalf("second restore = %+v, %v", r2, err)
	}
	w, err = f.open()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cp, err := w.Current(f.ctx, f.log)
	if err != nil {
		t.Fatal(err)
	}
	if cp.RestoredMS <= firstAt.UnixMilli() {
		t.Fatalf("restored_ms went backwards: got %d, first was %d", cp.RestoredMS, firstAt.UnixMilli())
	}
	m2, err := readMarker(f.marker)
	if err != nil || m2.restoredMS != cp.RestoredMS {
		t.Fatalf("marker after second restore = %+v, %v; want restoredMS %d", m2, err, cp.RestoredMS)
	}
}

// RestoreWitness validates the marker before creating or modifying witness_counter in the
// database, so a failed restore on a bad marker never turns an upgrade into a lossy restore
// (review r2 #5a).
func TestWitnessRestoreValidatesMarkerBeforeTouchingDatabase(t *testing.T) {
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

	// Write a malformed marker and attempt RestoreWitness: it must fail without touching the DB.
	if err := os.WriteFile(f.marker, []byte("not a number\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public()); err == nil {
		t.Fatal("RestoreWitness succeeded with a malformed marker")
	}

	// Removing the malformed marker and retrying must still see a pre-marker upgrade (Lossy: false),
	// proving witness_counter was not written before the marker check failed.
	if err := os.Remove(f.marker); err != nil {
		t.Fatal(err)
	}
	r, err := RestoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	if r.Lossy {
		t.Fatalf("failed marker validation mutated the database before failing: retry = %+v", r)
	}
}

// Low #4a (review r3): OpenWitness refuses a database whose restore stamp is behind the
// marker even when its counter has caught up to the marker.
func TestOpenWitnessRefusesRestoreStampBehindMarker(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.advance(w) // counter 1
	f.advance(w) // counter 2, restored_ms 0
	w.Close()

	if err := os.WriteFile(f.marker, []byte("2 1700000000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err = f.open()
	if !errors.Is(err, ErrRolledBack) || !strings.Contains(err.Error(), "restore stamp is behind the marker") {
		if w != nil {
			w.Close()
		}
		t.Fatalf("OpenWitness with restore stamp behind marker = %v, want ErrRolledBack (restore stamp behind)", err)
	}
}

// Low #4b (review r3): RestoreWitness marks Lossy when dbRestoredMS < stored.restoredMS even
// when the database counter is not behind the marker counter.
func TestRestoreWitnessMarksLossyWhenRestoreStampBehindMarker(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.advance(w) // counter 1
	f.advance(w) // counter 2, restored_ms 0
	w.Close()

	const markerStamp int64 = 1_700_000_000_000
	if err := os.WriteFile(f.marker, []byte("2 1700000000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	restoreAt := time.UnixMilli(1_800_000_000_000)
	r, err := restoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public(), func() time.Time { return restoreAt })
	if err != nil {
		t.Fatal(err)
	}
	want := Restored{Counter: 2, Replaced: 2, Marker: 3, Lossy: true}
	if r != want {
		t.Fatalf("restore = %+v, want %+v", r, want)
	}
	m, err := readMarker(f.marker)
	if err != nil || m.counter != 3 || m.restoredMS != restoreAt.UnixMilli() || m.restoredMS <= markerStamp {
		t.Fatalf("marker = %+v, %v; want counter 3, restoredMS %d", m, err, restoreAt.UnixMilli())
	}
	w, err = f.open()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if cp, err := w.Current(f.ctx, f.log); err != nil || cp.RestoredMS != restoreAt.UnixMilli() {
		t.Fatalf("Current after restore = %+v, %v; want RestoredMS %d", cp, err, restoreAt.UnixMilli())
	}
}

// Low #4c (review r3): readMarker/OpenWitness reject malformed markers ("5 -1", "5 abc",
// empty file), and opening with a legacy single-field "5" marker upgrades it to carry the
// database's existing restored_ms > 0.
func TestWitnessMarkerParseErrorsAndLegacyUpgrade(t *testing.T) {
	f := newWitnessFixture(t)
	w, err := f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.advance(w) // counter 1
	early := f.backup(w, "early.db")
	f.advance(w) // counter 2
	w.Close()

	// Lossy restore at a fixed stamp -> counter 3, restored_ms = stamp.
	const stamp int64 = 1_750_000_000_000
	f.put(early)
	if r, err := restoreWitness(f.ctx, f.db, f.marker, f.signing, f.publisher.Public(), func() time.Time { return time.UnixMilli(stamp) }); err != nil || !r.Lossy {
		t.Fatalf("restore = %+v, %v", r, err)
	}
	// Advance twice more so the DB holds counter=5, restored_ms=stamp.
	w, err = f.open()
	if err != nil {
		t.Fatal(err)
	}
	f.links = f.links[:1]
	f.advance(w) // counter 4
	f.advance(w) // counter 5
	w.Close()

	for name, content := range map[string]string{
		"empty":              "",
		"negative restored":  "5 -1\n",
		"non-numeric second": "5 abc\n",
	} {
		if err := os.WriteFile(f.marker, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readMarker(f.marker); err == nil || !strings.Contains(err.Error(), "malformed") {
			t.Fatalf("%s: readMarker = %v, want malformed error", name, err)
		}
		if w, err := f.open(); err == nil {
			w.Close()
			t.Fatalf("%s: OpenWitness accepted malformed marker %q", name, content)
		}
	}

	// Legacy single-field "5" marker: OpenWitness accepts it and upgrades the marker file to
	// carry the database's restored_ms > 0.
	if err := os.WriteFile(f.marker, []byte("5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	w, err = f.open()
	if err != nil {
		t.Fatalf("OpenWitness refused legacy marker: %v", err)
	}
	w.Close()
	m, err := readMarker(f.marker)
	if err != nil || m != (markerState{counter: 5, restoredMS: stamp}) {
		t.Fatalf("upgraded marker state = %+v, %v; want {counter:5 restoredMS:%d}", m, err, stamp)
	}
	raw, err := os.ReadFile(f.marker)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "5 1750000000000\n" {
		t.Fatalf("upgraded marker bytes = %q, want %q", string(raw), "5 1750000000000\n")
	}
}
