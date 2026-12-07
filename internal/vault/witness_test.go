package vault

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

func TestWitnessMonotonicHead(t *testing.T) {
	ctx := t.Context()
	key := func() *hybridsig.PrivateKey {
		t.Helper()
		out, err := hybridsig.Generate()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	signing, publisher, stranger := key(), key(), key()
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	if _, err := OpenWitness(ctx, db, marker, signing, publisher.Public()); err == nil {
		t.Fatal("opened an absent database")
	}
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	at := time.UnixMilli(time.Now().UnixMilli())
	w.now = func() time.Time { return at }
	first := Link{Sequence: 1, Record: Digest([]byte("genesis"))}
	log := first.Hash()
	sign := func(p *hybridsig.PrivateKey, link Link) Receipt {
		t.Helper()
		out, err := SignReceipt(p, log, link)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	receipt := sign(publisher, first)
	if _, err := w.Advance(ctx, log, []Receipt{sign(stranger, first)}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("untrusted publisher: %v", err)
	}
	genesis, err := w.Advance(ctx, log, []Receipt{receipt})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyCheckpoint(signing.Public(), genesis, genesis.Head, at.Add(MaxCheckpointAge-time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []time.Time{at.Add(-time.Millisecond), at.Add(MaxCheckpointAge)} {
		if err := VerifyCheckpoint(signing.Public(), genesis, genesis.Head, bad); err == nil {
			t.Fatalf("invalid checkpoint age %s passed", bad.Sub(at))
		}
	}
	if err := VerifyCheckpoint(stranger.Public(), genesis, genesis.Head, at); err == nil {
		t.Fatal("stranger verified the checkpoint")
	}
	outcomes := make(chan error, 2)
	var wg sync.WaitGroup
	for _, name := range []string{"remove", "rotate"} {
		next := sign(publisher, Link{Sequence: 2, Previous: log, Record: Digest([]byte(name))})
		wg.Go(func() {
			_, err := w.Advance(ctx, log, []Receipt{receipt, next})
			outcomes <- err
		})
	}
	wg.Wait()
	close(outcomes)
	var successes, conflicts int
	for err := range outcomes {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("advances = %d, conflicts = %d", successes, conflicts)
	}
	if _, err := w.Advance(ctx, log, []Receipt{receipt}); !errors.Is(err, ErrConflict) {
		t.Fatalf("rollback: %v", err)
	}
	head, err := w.Current(ctx, log)
	if err != nil || head.Head.Sequence != 2 || head.Head.Hash == genesis.Head.Hash {
		t.Fatalf("current head = %+v, error = %v", head.Head, err)
	}
	if err := VerifyCheckpoint(signing.Public(), genesis, head.Head, at); err == nil {
		t.Fatal("old checkpoint verified for new head")
	}
	if other, err := OpenWitness(ctx, db, marker, stranger, publisher.Public()); err == nil {
		other.Close()
		t.Fatal("database reopened with different signing key")
	}
}

// A witness database restored from an earlier copy forgets heads it signed. It must never
// serve until the operator accepts it with RestoreWitness, and forwarded receipts then bring it
// back to the true head (vault witness rollback spec).
func TestWitnessRefusesRollback(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	db, backup, marker := filepath.Join(state, "witness.db"), filepath.Join(state, "backup.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	if again, err := InitializeWitness(ctx, filepath.Join(state, "fresh.db"), marker, signing, publisher.Public()); err == nil {
		again.Close()
		t.Fatal("initialized a fresh database over an existing marker")
	}
	links := []Link{{Sequence: 1, Record: Digest([]byte("create"))}}
	log := links[0].Hash()
	links = append(links, Link{Sequence: 2, Previous: log, Record: Digest([]byte("remove"))})
	receipts := make([]Receipt, len(links))
	for i, l := range links {
		if receipts[i], err = SignReceipt(publisher, log, l); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Advance(ctx, log, receipts[:1]); err != nil {
		t.Fatal(err)
	}
	copyDatabase(t, w.db, backup) // the 15-minute backup, before the removal
	if _, err := w.Advance(ctx, log, receipts); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Advance(ctx, log, receipts); err != nil { // an exact retry changes nothing
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if m, err := readMarker(marker); err != nil || m.counter != 2 {
		t.Fatalf("marker = %+v, %v; want counter 2", m, err)
	}

	// The backup is put back: the witness refuses to start, and says so.
	if err := os.Rename(backup, db); err != nil {
		t.Fatal(err)
	}
	if old, err := OpenWitness(ctx, db, marker, signing, publisher.Public()); !errors.Is(err, ErrRolledBack) || !strings.Contains(err.Error(), "1 head changes") {
		if old != nil {
			old.Close()
		}
		t.Fatalf("opened a rolled-back database: %v", err)
	}
	// Without a marker it refuses too, and a database from before the counter needs -restore.
	if err := os.Rename(marker, marker+".kept"); err != nil {
		t.Fatal(err)
	}
	if old, err := OpenWitness(ctx, db, marker, signing, publisher.Public()); err == nil {
		old.Close()
		t.Fatal("opened without a marker")
	}
	if err := os.Rename(marker+".kept", marker); err != nil {
		t.Fatal(err)
	}

	// The operator accepts the restore; the database's own counter becomes the marker.
	r, err := RestoreWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil || r != (Restored{Counter: 1, Replaced: 2, Marker: 3, Lossy: true}) {
		t.Fatalf("restore = %+v, %v", r, err)
	}
	w, err = OpenWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if cp, err := w.Current(ctx, log); err != nil || cp.Head.Sequence != 1 {
		t.Fatalf("restored head = %+v, %v", cp.Head, err)
	}
	// KyDrive still holds the receipts; forwarding them restores the true head.
	cp, err := w.Advance(ctx, log, receipts)
	if err != nil || cp.Head.Sequence != 2 || cp.Head.Hash != links[1].Hash() {
		t.Fatalf("forwarded head = %+v, %v", cp.Head, err)
	}
	if m, err := readMarker(marker); err != nil || m.counter != 4 {
		t.Fatalf("marker after catch-up = %+v, %v; want counter 4", m, err)
	}
}

// A crash between a commit and its marker write leaves the database ahead: that opens, and
// raises the marker. A database made before the counter opens only through RestoreWitness.
func TestWitnessMarkerCatchUpAndUpgrade(t *testing.T) {
	ctx := t.Context()
	signing, _ := hybridsig.Generate()
	publisher, _ := hybridsig.Generate()
	db, marker := filepath.Join(t.TempDir(), "witness.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	link := Link{Sequence: 1, Record: Digest([]byte("create"))}
	receipt, _ := SignReceipt(publisher, link.Hash(), link)
	if _, err := w.Advance(ctx, link.Hash(), []Receipt{receipt}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := writeMarker(marker, markerState{counter: 0}); err != nil { // the lost marker write
		t.Fatal(err)
	}
	w, err = OpenWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	if m, err := readMarker(marker); err != nil || m.counter != 1 {
		t.Fatalf("marker = %+v, %v; want counter 1", m, err)
	}
	if _, err := w.db.ExecContext(ctx, `DROP TABLE witness_counter`); err != nil { // a pre-marker database
		t.Fatal(err)
	}
	w.Close()
	if old, err := OpenWitness(ctx, db, marker, signing, publisher.Public()); err == nil || !strings.Contains(err.Error(), "no rollback counter") {
		if old != nil {
			old.Close()
		}
		t.Fatalf("opened a database without a counter: %v", err)
	}
	if r, err := RestoreWitness(ctx, db, marker, signing, publisher.Public()); err != nil || r != (Restored{Counter: 0, Replaced: 1, Marker: 2, Lossy: true}) {
		t.Fatalf("upgrade restore = %+v, %v", r, err)
	}
	w, err = OpenWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
}

// A marker write that fails after its commit answers 503. A retry of the same receipts, or a
// read of the head, must bring the marker up first, so a backup from before that head is still
// refused (security review of #280).
func TestWitnessMarkerWriteFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the read-only marker directory")
	}
	ctx := t.Context()
	signing, _ := hybridsig.Generate()
	publisher, _ := hybridsig.Generate()
	state, marker := t.TempDir(), markerPath(t)
	markers := filepath.Dir(marker)
	db, backup := filepath.Join(state, "witness.db"), filepath.Join(state, "backup.db")
	link := Link{Sequence: 1, Record: Digest([]byte("create"))}
	log := link.Hash()
	receipt, _ := SignReceipt(publisher, log, link)
	for _, retry := range []string{"advance", "current"} {
		for _, f := range []string{db, backup, marker} {
			_ = os.Remove(f)
		}
		w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
		if err != nil {
			t.Fatal(err)
		}
		copyDatabase(t, w.db, backup)
		if err := os.Chmod(markers, 0500); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Advance(ctx, log, []Receipt{receipt}); err == nil {
			t.Fatalf("%s: answered a head its marker does not hold", retry)
		}
		if _, err := w.Current(ctx, log); err == nil {
			t.Fatalf("%s: served a head its marker does not hold", retry)
		}
		if err := os.Chmod(markers, 0700); err != nil {
			t.Fatal(err)
		}
		if retry == "advance" {
			_, err = w.Advance(ctx, log, []Receipt{receipt})
		} else {
			_, err = w.Current(ctx, log)
		}
		if err != nil {
			t.Fatalf("%s: %v", retry, err)
		}
		if m, err := readMarker(marker); err != nil || m.counter != 1 {
			t.Fatalf("%s: marker = %+v, %v; want counter 1", retry, m, err)
		}
		w.Close()
		if err := os.Rename(backup, db); err != nil {
			t.Fatal(err)
		}
		if old, err := OpenWitness(ctx, db, marker, signing, publisher.Public()); !errors.Is(err, ErrRolledBack) {
			if old != nil {
				old.Close()
			}
			t.Fatalf("%s: opened a backup older than a head it answered: %v", retry, err)
		}
	}
}

// markerPath is a marker path in a new owner-only directory, as the witness requires.
func markerPath(t *testing.T) string {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "marker")
}

// copyDatabase takes a consistent copy, as the witness host's SQLite backups do.
func copyDatabase(t *testing.T, db *sql.DB, to string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `VACUUM INTO ?`, to); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(to, 0600); err != nil {
		t.Fatal(err)
	}
}
