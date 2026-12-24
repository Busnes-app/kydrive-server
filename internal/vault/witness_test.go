package vault

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	// off is the checking clock against the witness's: slow is negative.
	for off, ok := range map[time.Duration]bool{
		-2 * time.Second: true, -90 * time.Second: true, -2 * time.Minute: true, -2*time.Minute - time.Millisecond: false, -3 * time.Minute: false,
		4 * time.Minute: true, 5*time.Minute - time.Millisecond: true, 5 * time.Minute: false, 6 * time.Minute: false,
	} {
		if err := VerifyCheckpoint(signing.Public(), genesis, genesis.Head, at.Add(off)); ok && err != nil || !ok && !errors.Is(err, ErrClock) {
			t.Errorf("a clock %s off: %v", off, err)
		}
		// ErrClock never stands for anything else that is wrong, whatever the date.
		altered := genesis
		altered.IssuedMS++
		for what, err := range map[string]error{
			"another witness": VerifyCheckpoint(stranger.Public(), genesis, genesis.Head, at.Add(off)),
			"another head":    VerifyCheckpoint(signing.Public(), genesis, Head{Log: log, Sequence: 2, Hash: log}, at.Add(off)),
			"another date":    VerifyCheckpoint(signing.Public(), altered, genesis.Head, at.Add(off)),
			"no witness":      VerifyCheckpoint(nil, genesis, genesis.Head, at.Add(off)),
		} {
			if err == nil || errors.Is(err, ErrClock) {
				t.Errorf("%s, a clock %s off: %v", what, off, err)
			}
		}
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

// Concurrent Advance calls across distinct logs share group-commit flushes while isolating
// per-caller conflicts and maintaining the rollback marker counter strictly >= every answered head.
func TestWitnessConcurrentAdvanceGroupCommit(t *testing.T) {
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
	defer w.Close()

	// Seed a shared log that two callers will race on inside the same concurrent wave.
	sharedGenesis := Link{Sequence: 1, Record: Digest([]byte("shared-genesis"))}
	sharedLog := sharedGenesis.Hash()
	sharedR1, err := SignReceipt(publisher, sharedLog, sharedGenesis)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Advance(ctx, sharedLog, []Receipt{sharedR1}); err != nil {
		t.Fatal(err)
	}
	copyDatabase(t, w.db, backup)

	const distinctLogs = 32
	type job struct {
		log     string
		receipt Receipt
	}
	jobs := make([]job, distinctLogs)
	for i := range distinctLogs {
		l := Link{Sequence: 1, Record: Digest([]byte{byte(i), byte(i >> 8), 'g'})}
		r, err := SignReceipt(publisher, l.Hash(), l)
		if err != nil {
			t.Fatal(err)
		}
		jobs[i] = job{log: l.Hash(), receipt: r}
	}
	raceA, err := SignReceipt(publisher, sharedLog, Link{Sequence: 2, Previous: sharedLog, Record: Digest([]byte("race-a"))})
	if err != nil {
		t.Fatal(err)
	}
	raceB, err := SignReceipt(publisher, sharedLog, Link{Sequence: 2, Previous: sharedLog, Record: Digest([]byte("race-b"))})
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	distinctErrs := make([]error, distinctLogs)
	distinctCPs := make([]Checkpoint, distinctLogs)
	for i := range distinctLogs {
		wg.Go(func() {
			<-start
			distinctCPs[i], distinctErrs[i] = w.Advance(ctx, jobs[i].log, []Receipt{jobs[i].receipt})
		})
	}
	raceErrs := make(chan error, 2)
	for _, r := range []Receipt{raceA, raceB} {
		wg.Go(func() {
			<-start
			_, err := w.Advance(ctx, sharedLog, []Receipt{sharedR1, r})
			raceErrs <- err
		})
	}
	close(start)
	wg.Wait()
	close(raceErrs)

	now := time.Now()
	for i := range distinctLogs {
		if distinctErrs[i] != nil {
			t.Fatalf("distinct log %d failed: %v", i, distinctErrs[i])
		}
		want := Head{Log: jobs[i].log, Sequence: 1, Hash: jobs[i].log}
		if err := VerifyCheckpoint(signing.Public(), distinctCPs[i], want, now); err != nil {
			t.Fatalf("distinct log %d checkpoint invalid: %v", i, err)
		}
	}
	var raceOK, raceConflict int
	for err := range raceErrs {
		switch {
		case err == nil:
			raceOK++
		case errors.Is(err, ErrConflict):
			raceConflict++
		default:
			t.Fatalf("unexpected race error: %v", err)
		}
	}
	if raceOK != 1 || raceConflict != 1 {
		t.Fatalf("shared log race: ok=%d conflict=%d, want 1 and 1", raceOK, raceConflict)
	}

	// Marker must reflect all 1 (seed) + 32 (distinct) + 1 (race winner) = 34 head changes.
	m, err := readMarker(marker)
	if err != nil || m.counter != 1+distinctLogs+1 {
		t.Fatalf("marker = %+v, err=%v; want counter %d", m, err, 1+distinctLogs+1)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, db); err != nil {
		t.Fatal(err)
	}
	if old, err := OpenWitness(ctx, db, marker, signing, publisher.Public()); !errors.Is(err, ErrRolledBack) {
		if old != nil {
			old.Close()
		}
		t.Fatalf("opened rolled-back backup after group commit: %v", err)
	}
}

func TestWitnessCurrentCacheInvalidatesOnAdvanceAndExpiry(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	now := time.UnixMilli(time.Now().UnixMilli())
	w.now = func() time.Time { return now }

	l1 := Link{Sequence: 1, Record: Digest([]byte("one"))}
	log := l1.Hash()
	r1, err := SignReceipt(publisher, log, l1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Advance(ctx, log, []Receipt{r1}); err != nil {
		t.Fatal(err)
	}

	cp1, err := w.Current(ctx, log)
	if err != nil {
		t.Fatal(err)
	}
	// Within the same millisecond, Current coalesces and reuses the signed checkpoint.
	cp2, err := w.Current(ctx, log)
	if err != nil {
		t.Fatal(err)
	}
	if cp2.IssuedMS != cp1.IssuedMS || string(cp2.Signature) != string(cp1.Signature) {
		t.Fatalf("expected coalesced checkpoint in same millisecond, got %d vs %d", cp2.IssuedMS, cp1.IssuedMS)
	}

	// Advancing even 1 millisecond re-signs at the newer timestamp (preserving restore-fence freshness).
	now = now.Add(time.Millisecond)
	cp3, err := w.Current(ctx, log)
	if err != nil {
		t.Fatal(err)
	}
	if cp3.IssuedMS != now.UnixMilli() {
		t.Fatalf("millisecond advance did not refresh: got %d, want %d", cp3.IssuedMS, now.UnixMilli())
	}

	// Advance invalidates the cache immediately even within the same millisecond.
	l2 := Link{Sequence: 2, Previous: log, Record: Digest([]byte("two"))}
	r2, err := SignReceipt(publisher, log, l2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Advance(ctx, log, []Receipt{r2}); err != nil {
		t.Fatal(err)
	}
	cp4, err := w.Current(ctx, log)
	if err != nil {
		t.Fatal(err)
	}
	if cp4.Head.Sequence != 2 || cp4.Head.Hash != l2.Hash() {
		t.Fatalf("Current returned stale cached head after Advance: %+v", cp4.Head)
	}
}

// Concurrent Advance calls targeting the same log (including contiguous counters arriving
// while a batch is active) must never commit a later head before signing an earlier one:
// at most one request per log enters each group-commit batch, and every checkpoint is signed
// while its head is the exact live committed head and marker >= counter.
func TestWitnessSameLogConcurrentAdvancesNeverSignSupersededHead(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	const chainLen = 16
	links := make([]Link, chainLen)
	links[0] = Link{Sequence: 1, Record: Digest([]byte("same-log-genesis"))}
	logID := links[0].Hash()
	for i := 1; i < chainLen; i++ {
		links[i] = Link{
			Sequence: int64(i + 1),
			Previous: links[i-1].Hash(),
			Record:   Digest([]byte(fmt.Sprintf("same-log-step-%d", i+1))),
		}
	}
	receipts := make([]Receipt, chainLen)
	for i, l := range links {
		receipts[i], err = SignReceipt(publisher, logID, l)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Seed genesis so every subsequent step extends an existing log.
	if _, err := w.Advance(ctx, logID, receipts[:1]); err != nil {
		t.Fatal(err)
	}

	// Build distinct-log receipts to mix into the same concurrent waves.
	const otherLogs = 12
	otherReceipts := make([]Receipt, otherLogs)
	for i := range otherLogs {
		l := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("other-log-%d", i)))}
		otherReceipts[i], err = SignReceipt(publisher, l.Hash(), l)
		if err != nil {
			t.Fatal(err)
		}
	}

	var checkMu sync.Mutex
	var maxSignedSeq int64 = 1
	var violations []string
	var signedCount int
	w.onSign = func(head Head) {
		// Pause briefly to let concurrent same-log advances accumulate in batchPending.
		time.Sleep(300 * time.Microsecond)
		var dbSeq int64
		var dbHash string
		err := w.db.QueryRow(`SELECT sequence, hash FROM witness_heads WHERE log=?`, head.Log).Scan(&dbSeq, &dbHash)
		live, liveOK := w.heads[head.Log]
		markedCounter := w.marked.counter
		dbCounter := w.dbState.counter

		checkMu.Lock()
		defer checkMu.Unlock()
		signedCount++
		if err != nil {
			violations = append(violations, fmt.Sprintf("db read failed for %+v: %v", head, err))
			return
		}
		if !liveOK || live != head {
			violations = append(violations, fmt.Sprintf("signed superseded in-memory head %+v while live is %+v", head, live))
		}
		if dbSeq != head.Sequence || dbHash != head.Hash {
			violations = append(violations, fmt.Sprintf("signed superseded DB head %+v while DB holds (%d,%s)", head, dbSeq, dbHash))
		}
		if markedCounter < dbCounter {
			violations = append(violations, fmt.Sprintf("marker %d behind db counter %d when signing %+v", markedCounter, dbCounter, head))
		}
		if head.Log == logID {
			if head.Sequence < maxSignedSeq {
				violations = append(violations, fmt.Sprintf("signed non-monotonic seq %d after %d", head.Sequence, maxSignedSeq))
			}
			if head.Sequence > maxSignedSeq {
				maxSignedSeq = head.Sequence
			}
		}
	}

	// Enqueue overlapping contiguous prefixes (seq 1..2, 1..3, ..., 1..chainLen) plus
	// exact retries and distinct-log advances simultaneously.
	start := make(chan struct{})
	var wg sync.WaitGroup
	type outcome struct {
		cp  Checkpoint
		err error
	}
	resCh := make(chan outcome, (chainLen-1)*2+otherLogs)
	for k := 2; k <= chainLen; k++ {
		prefix := receipts[:k]
		wg.Go(func() {
			<-start
			cp, err := w.Advance(ctx, logID, prefix)
			resCh <- outcome{cp: cp, err: err}
		})
		// Duplicate contiguous request to exercise exact-retry / conflict isolation on the same log.
		wg.Go(func() {
			<-start
			cp, err := w.Advance(ctx, logID, prefix)
			resCh <- outcome{cp: cp, err: err}
		})
	}
	for i := range otherLogs {
		r := otherReceipts[i]
		wg.Go(func() {
			<-start
			cp, err := w.Advance(ctx, r.Log, []Receipt{r})
			resCh <- outcome{cp: cp, err: err}
		})
	}
	close(start)
	wg.Wait()
	close(resCh)

	now := time.Now()
	sameLogOK := 0
	otherOK := 0
	for res := range resCh {
		switch {
		case res.err == nil:
			if err := VerifyCheckpoint(signing.Public(), res.cp, res.cp.Head, now); err != nil {
				t.Fatalf("invalid checkpoint %+v: %v", res.cp.Head, err)
			}
			if res.cp.Head.Log == logID {
				sameLogOK++
			} else {
				otherOK++
			}
		case errors.Is(res.err, ErrConflict):
			// Shorter prefix arriving after a longer prefix committed is an expected ErrConflict.
		default:
			t.Fatalf("unexpected Advance error: %v", res.err)
		}
	}
	if len(violations) > 0 {
		t.Fatalf("signing invariant violations:\n%s", strings.Join(violations, "\n"))
	}
	if sameLogOK == 0 || otherOK != otherLogs || signedCount == 0 {
		t.Fatalf("unexpected counts: sameLogOK=%d otherOK=%d signedCount=%d", sameLogOK, otherOK, signedCount)
	}
	cur, err := w.Current(ctx, logID)
	if err != nil || cur.Head.Sequence != chainLen || cur.Head.Hash != links[chainLen-1].Hash() {
		t.Fatalf("final head = %+v, err=%v; want seq %d", cur.Head, err, chainLen)
	}
	m, err := readMarker(marker)
	if err != nil {
		t.Fatal(err)
	}
	state, err := w.counterState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m.counter < state.counter || state.counter < 1+otherLogs+1 {
		t.Fatalf("marker=%d dbCounter=%d", m.counter, state.counter)
	}
}

// Interleaving Current() and Advance() on the same log must never sign or return a checkpoint
// for a head that was already superseded before signing.
func TestWitnessCurrentAdvanceInterleavingNeverSignsSupersededHead(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	var clockMS atomic.Int64
	clockMS.Store(time.Now().UnixMilli())
	// Advance time by 1ms on every now() call so Current() never short-circuits on the cache.
	w.now = func() time.Time { return time.UnixMilli(clockMS.Add(1)) }

	const steps = 24
	links := make([]Link, steps)
	links[0] = Link{Sequence: 1, Record: Digest([]byte("interleave-genesis"))}
	logID := links[0].Hash()
	for i := 1; i < steps; i++ {
		links[i] = Link{
			Sequence: int64(i + 1),
			Previous: links[i-1].Hash(),
			Record:   Digest([]byte(fmt.Sprintf("interleave-%d", i+1))),
		}
	}
	receipts := make([]Receipt, steps)
	for i, l := range links {
		receipts[i], err = SignReceipt(publisher, logID, l)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := w.Advance(ctx, logID, receipts[:1]); err != nil {
		t.Fatal(err)
	}

	// Deterministic interlock: block inside Current()'s signing of seq 1 while an Advance to
	// seq 2 tries to commit. Advance must wait until Current finishes signing seq 1.
	inSign := make(chan struct{})
	releaseSign := make(chan struct{})
	var blockedOnce atomic.Bool
	w.onSign = func(head Head) {
		if head.Sequence == 1 && blockedOnce.CompareAndSwap(false, true) {
			close(inSign)
			<-releaseSign
		}
	}

	type cpRes struct {
		cp  Checkpoint
		err error
	}
	curDone := make(chan cpRes, 1)
	go func() {
		cp, err := w.Current(ctx, logID)
		curDone <- cpRes{cp: cp, err: err}
	}()
	<-inSign

	advDone := make(chan cpRes, 1)
	go func() {
		cp, err := w.Advance(ctx, logID, receipts[1:2])
		advDone <- cpRes{cp: cp, err: err}
	}()

	select {
	case r := <-advDone:
		t.Fatalf("Advance committed seq 2 while Current was still signing seq 1: %+v (%v)", r.cp.Head, r.err)
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseSign)

	curRes := <-curDone
	advRes := <-advDone
	if curRes.err != nil || curRes.cp.Head.Sequence != 1 {
		t.Fatalf("interlocked Current = %+v (%v), want seq 1", curRes.cp.Head, curRes.err)
	}
	if advRes.err != nil || advRes.cp.Head.Sequence != 2 {
		t.Fatalf("interlocked Advance = %+v (%v), want seq 2", advRes.cp.Head, advRes.err)
	}
	if curRes.cp.IssuedMS > advRes.cp.IssuedMS {
		t.Fatalf("Current IssuedMS %d > Advance IssuedMS %d", curRes.cp.IssuedMS, advRes.cp.IssuedMS)
	}

	// Continuous interleaving stress: 8 concurrent Current() readers vs sequential Advance()
	// through seq 3..steps, verifying every signed head matches live committed state.
	var checkMu sync.Mutex
	var maxSignedSeq int64 = 2
	var violations []string
	var totalSigned int
	w.onSign = func(head Head) {
		live, ok := w.heads[head.Log]
		markedCounter := w.marked.counter
		dbCounter := w.dbState.counter
		checkMu.Lock()
		defer checkMu.Unlock()
		totalSigned++
		if !ok || live != head {
			violations = append(violations, fmt.Sprintf("signed superseded head %+v while live is %+v", head, live))
		}
		if markedCounter < dbCounter {
			violations = append(violations, fmt.Sprintf("marker %d < db counter %d", markedCounter, dbCounter))
		}
		if head.Sequence < maxSignedSeq {
			violations = append(violations, fmt.Sprintf("signed seq %d after seq %d", head.Sequence, maxSignedSeq))
		}
		if head.Sequence > maxSignedSeq {
			maxSignedSeq = head.Sequence
		}
	}

	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	readerErrs := make(chan error, 8)
	for range 8 {
		readerWG.Go(func() {
			var lastSeq int64
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				cp, err := w.Current(ctx, logID)
				if err != nil {
					readerErrs <- err
					return
				}
				if cp.Head.Sequence < lastSeq {
					readerErrs <- fmt.Errorf("Current went backwards: %d after %d", cp.Head.Sequence, lastSeq)
					return
				}
				lastSeq = cp.Head.Sequence
				if err := VerifyCheckpoint(signing.Public(), cp, cp.Head, time.UnixMilli(cp.IssuedMS)); err != nil {
					readerErrs <- fmt.Errorf("invalid Current checkpoint: %w", err)
					return
				}
			}
		})
	}

	for i := 2; i < steps; i++ {
		cp, err := w.Advance(ctx, logID, receipts[i:i+1])
		if err != nil {
			t.Fatalf("Advance step %d: %v", i+1, err)
		}
		if cp.Head.Sequence != int64(i+1) || cp.Head.Hash != links[i].Hash() {
			t.Fatalf("Advance step %d head = %+v", i+1, cp.Head)
		}
		if err := VerifyCheckpoint(signing.Public(), cp, cp.Head, time.UnixMilli(cp.IssuedMS)); err != nil {
			t.Fatalf("Advance step %d invalid checkpoint: %v", i+1, err)
		}
	}
	close(stopReaders)
	readerWG.Wait()
	close(readerErrs)

	for err := range readerErrs {
		t.Fatal(err)
	}
	if len(violations) > 0 {
		t.Fatalf("interleaving signing invariant violations:\n%s", strings.Join(violations, "\n"))
	}
	if totalSigned < steps-2 {
		t.Fatalf("expected >= %d signed checkpoints, got %d", steps-2, totalSigned)
	}
}

// Under sustained concurrent Advance traffic that keeps batchPending continuously non-empty,
// the initial leader must commit its own batch, hand leadership to the next queued waiter, and
// return its committed checkpoint within its deadline rather than starving while draining later
// batches for other callers.
func TestWitnessAdvanceLeaderNotStarvedUnderSustainedLoad(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	leaderLink := Link{Sequence: 1, Record: Digest([]byte("leader-head"))}
	leaderLog := leaderLink.Hash()
	leaderReceipt, err := SignReceipt(publisher, leaderLog, leaderLink)
	if err != nil {
		t.Fatal(err)
	}

	const floodWorkers = 16
	floodLogs := make([]string, floodWorkers)
	floodReceipts := make([]Receipt, floodWorkers)
	for i := range floodWorkers {
		l := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("flood-%d", i)))}
		floodLogs[i] = l.Hash()
		floodReceipts[i], err = SignReceipt(publisher, floodLogs[i], l)
		if err != nil {
			t.Fatal(err)
		}
	}

	leaderInSign := make(chan struct{})
	floodQueued := make(chan struct{})
	stopFlood := make(chan struct{})
	var leaderSignOnce sync.Once
	var postLeaderSigns atomic.Int64

	w.onSign = func(head Head) {
		if head.Log == leaderLog {
			leaderSignOnce.Do(func() {
				close(leaderInSign)
				<-floodQueued
			})
			return
		}
		postLeaderSigns.Add(1)
		select {
		case <-stopFlood:
		case <-time.After(15 * time.Millisecond):
		}
	}

	leaderCtx, leaderCancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer leaderCancel()

	type leaderOutcome struct {
		cp  Checkpoint
		err error
	}
	leaderResCh := make(chan leaderOutcome, 1)
	go func() {
		cp, err := w.Advance(leaderCtx, leaderLog, []Receipt{leaderReceipt})
		leaderResCh <- leaderOutcome{cp: cp, err: err}
	}()

	<-leaderInSign

	// Start sustained concurrent Advances across 16 distinct logs so batchPending stays
	// non-empty while the leader finishes batch 1 and hands off leadership.
	var floodWG sync.WaitGroup
	floodErrCh := make(chan error, floodWorkers)
	for i := range floodWorkers {
		logID := floodLogs[i]
		r := floodReceipts[i]
		floodWG.Add(1)
		go func() {
			defer floodWG.Done()
			for {
				select {
				case <-stopFlood:
					return
				default:
				}
				cp, err := w.Advance(ctx, logID, []Receipt{r})
				if err != nil {
					select {
					case floodErrCh <- err:
					default:
					}
					return
				}
				if cp.Head.Log != logID || cp.Head.Sequence != 1 {
					select {
					case floodErrCh <- fmt.Errorf("unexpected flood checkpoint %+v for %s", cp.Head, logID):
					default:
					}
					return
				}
			}
		}()
	}

	// Wait until multiple flood callers are queued behind batch 1 before letting the leader
	// finish signing batch 1.
	queueDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(queueDeadline) {
		w.batchMu.Lock()
		n := len(w.batchPending)
		w.batchMu.Unlock()
		if n >= floodWorkers/2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(floodQueued)

	// The leader must return promptly with its committed checkpoint while the flood is still active.
	select {
	case res := <-leaderResCh:
		if res.err != nil {
			close(stopFlood)
			floodWG.Wait()
			t.Fatalf("leader Advance failed under sustained load: %v", res.err)
		}
		if err := VerifyCheckpoint(signing.Public(), res.cp, Head{Log: leaderLog, Sequence: 1, Hash: leaderLink.Hash()}, time.Now()); err != nil {
			close(stopFlood)
			floodWG.Wait()
			t.Fatalf("leader checkpoint invalid: %v", err)
		}
	case <-time.After(450 * time.Millisecond):
		close(stopFlood)
		floodWG.Wait()
		t.Fatal("leader Advance starved past its deadline under sustained load")
	}

	// Confirm handed-off leaders continue committing subsequent flood batches after the initial
	// leader already returned.
	handoffDeadline := time.Now().Add(2 * time.Second)
	for postLeaderSigns.Load() < floodWorkers && time.Now().Before(handoffDeadline) {
		time.Sleep(2 * time.Millisecond)
	}
	close(stopFlood)
	floodWG.Wait()
	close(floodErrCh)

	for err := range floodErrCh {
		t.Fatalf("flood Advance failed: %v", err)
	}
	if got := postLeaderSigns.Load(); got < floodWorkers {
		t.Fatalf("post-leader signs = %d, want >= %d (leadership handoff stalled)", got, floodWorkers)
	}
}

// Once a caller's head has committed and req.done holds its result, Advance must return that
// committed checkpoint rather than ctx.Err() even if ctx was cancelled concurrently.
func TestWitnessAdvancePrefersCommittedResultOverCancelledContext(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	// Exercise both initial-leader and promoted-leader paths 20 times each so a non-prioritized
	// select between req.done and ctx.Done() would reliably fail.
	for iter := range 20 {
		l := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("initial-leader-cancel-%d", iter)))}
		logID := l.Hash()
		r, err := SignReceipt(publisher, logID, l)
		if err != nil {
			t.Fatal(err)
		}
		reqCtx, cancel := context.WithCancel(ctx)
		w.onSign = func(head Head) {
			if head.Log == logID {
				cancel()
			}
		}
		cp, err := w.Advance(reqCtx, logID, []Receipt{r})
		cancel()
		if err != nil {
			t.Fatalf("iter %d initial leader returned %v after commit; want committed checkpoint", iter, err)
		}
		if err := VerifyCheckpoint(signing.Public(), cp, Head{Log: logID, Sequence: 1, Hash: l.Hash()}, time.Now()); err != nil {
			t.Fatalf("iter %d invalid checkpoint: %v", iter, err)
		}
	}

	for iter := range 20 {
		blockLink := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("promo-block-%d", iter)))}
		blockLog := blockLink.Hash()
		blockReceipt, err := SignReceipt(publisher, blockLog, blockLink)
		if err != nil {
			t.Fatal(err)
		}
		promoLink := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("promo-target-%d", iter)))}
		promoLog := promoLink.Hash()
		promoReceipt, err := SignReceipt(publisher, promoLog, promoLink)
		if err != nil {
			t.Fatal(err)
		}

		blockInSign := make(chan struct{})
		releaseBlock := make(chan struct{})
		promoCtx, promoCancel := context.WithCancel(ctx)
		w.onSign = func(head Head) {
			switch head.Log {
			case blockLog:
				close(blockInSign)
				<-releaseBlock
			case promoLog:
				promoCancel()
			}
		}

		blockDone := make(chan error, 1)
		go func() {
			_, err := w.Advance(ctx, blockLog, []Receipt{blockReceipt})
			blockDone <- err
		}()
		<-blockInSign

		type outcome struct {
			cp  Checkpoint
			err error
		}
		promoDone := make(chan outcome, 1)
		go func() {
			cp, err := w.Advance(promoCtx, promoLog, []Receipt{promoReceipt})
			promoDone <- outcome{cp: cp, err: err}
		}()

		// Wait until the promoted waiter is queued in batchPending before releasing batch 1.
		waitUntil := time.Now().Add(time.Second)
		for time.Now().Before(waitUntil) {
			w.batchMu.Lock()
			n := len(w.batchPending)
			w.batchMu.Unlock()
			if n >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		close(releaseBlock)

		if err := <-blockDone; err != nil {
			promoCancel()
			t.Fatalf("iter %d blocker failed: %v", iter, err)
		}
		res := <-promoDone
		promoCancel()
		if res.err != nil {
			t.Fatalf("iter %d promoted leader returned %v after commit; want committed checkpoint", iter, res.err)
		}
		if err := VerifyCheckpoint(signing.Public(), res.cp, Head{Log: promoLog, Sequence: 1, Hash: promoLink.Hash()}, time.Now()); err != nil {
			t.Fatalf("iter %d invalid promoted checkpoint: %v", iter, err)
		}
	}
}

// Cancelling the waiter at the front of batchPending (before or concurrently with leadership
// handoff) must pass leadership on so subsequent live waiters never hang.
func TestWitnessAdvanceCancelledPromotedWaiterHandsOffLeadership(t *testing.T) {
	ctx := t.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	db, marker := filepath.Join(t.TempDir(), "state.db"), markerPath(t)
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	for iter := range 20 {
		blockLink := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("handoff-block-%d", iter)))}
		blockLog := blockLink.Hash()
		blockReceipt, err := SignReceipt(publisher, blockLog, blockLink)
		if err != nil {
			t.Fatal(err)
		}
		w1Link := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("handoff-cancel-%d", iter)))}
		w1Log := w1Link.Hash()
		w1Receipt, err := SignReceipt(publisher, w1Log, w1Link)
		if err != nil {
			t.Fatal(err)
		}
		w2Link := Link{Sequence: 1, Record: Digest([]byte(fmt.Sprintf("handoff-live-%d", iter)))}
		w2Log := w2Link.Hash()
		w2Receipt, err := SignReceipt(publisher, w2Log, w2Link)
		if err != nil {
			t.Fatal(err)
		}

		blockInSign := make(chan struct{})
		releaseBlock := make(chan struct{})
		w.onSign = func(head Head) {
			if head.Log == blockLog {
				close(blockInSign)
				<-releaseBlock
			}
		}

		blockDone := make(chan error, 1)
		go func() {
			_, err := w.Advance(ctx, blockLog, []Receipt{blockReceipt})
			blockDone <- err
		}()
		<-blockInSign

		w1Ctx, w1Cancel := context.WithCancel(ctx)
		w1Done := make(chan error, 1)
		go func() {
			_, err := w.Advance(w1Ctx, w1Log, []Receipt{w1Receipt})
			w1Done <- err
		}()

		// Ensure w1 is queued ahead of w2.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			w.batchMu.Lock()
			n := len(w.batchPending)
			w.batchMu.Unlock()
			if n >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		type outcome struct {
			cp  Checkpoint
			err error
		}
		w2Done := make(chan outcome, 1)
		go func() {
			cp, err := w.Advance(ctx, w2Log, []Receipt{w2Receipt})
			w2Done <- outcome{cp: cp, err: err}
		}()
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			w.batchMu.Lock()
			n := len(w.batchPending)
			w.batchMu.Unlock()
			if n >= 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		if iter < 10 {
			// Cancel w1 before releasing batch 1 so handoffLeaderLocked skips the departed waiter.
			w1Cancel()
			select {
			case err := <-w1Done:
				if !errors.Is(err, context.Canceled) {
					close(releaseBlock)
					t.Fatalf("iter %d pre-handoff cancelled waiter err = %v, want context.Canceled", iter, err)
				}
			case <-time.After(time.Second):
				close(releaseBlock)
				t.Fatalf("iter %d pre-handoff cancelled waiter did not exit", iter)
			}
			close(releaseBlock)
		} else {
			// Race w1 cancellation directly against batch 1 releasing and promoting w1.
			close(releaseBlock)
			w1Cancel()
			select {
			case err := <-w1Done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("iter %d racing waiter unexpected err = %v", iter, err)
				}
			case <-time.After(time.Second):
				t.Fatalf("iter %d racing waiter did not exit", iter)
			}
		}

		if err := <-blockDone; err != nil {
			t.Fatalf("iter %d blocker failed: %v", iter, err)
		}
		select {
		case res := <-w2Done:
			if res.err != nil {
				t.Fatalf("iter %d live waiter failed: %v", iter, res.err)
			}
			if err := VerifyCheckpoint(signing.Public(), res.cp, Head{Log: w2Log, Sequence: 1, Hash: w2Link.Hash()}, time.Now()); err != nil {
				t.Fatalf("iter %d live waiter invalid checkpoint: %v", iter, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d live waiter hung after promoted waiter cancelled", iter)
		}
	}
}

func BenchmarkWitnessAdvanceConcurrent(b *testing.B) {
	ctx := b.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		b.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		b.Fatal(err)
	}
	dir := b.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		b.Fatal(err)
	}
	db, marker := filepath.Join(b.TempDir(), "bench.db"), filepath.Join(dir, "marker")
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	// Pre-sign receipts outside the timed loop so the benchmark measures witness throughput.
	const poolSize = 256
	logs := make([]string, poolSize)
	receipts := make([]Receipt, poolSize)
	for i := range poolSize {
		l := Link{Sequence: 1, Record: Digest([]byte{byte(i), byte(i >> 8), 'b'})}
		r, err := SignReceipt(publisher, l.Hash(), l)
		if err != nil {
			b.Fatal(err)
		}
		logs[i], receipts[i] = l.Hash(), r
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			idx := i % poolSize
			i++
			if _, err := w.Advance(ctx, logs[idx], []Receipt{receipts[idx]}); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkWitnessCurrentCached(b *testing.B) {
	ctx := b.Context()
	signing, err := hybridsig.Generate()
	if err != nil {
		b.Fatal(err)
	}
	publisher, err := hybridsig.Generate()
	if err != nil {
		b.Fatal(err)
	}
	dir := b.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		b.Fatal(err)
	}
	db, marker := filepath.Join(b.TempDir(), "bench.db"), filepath.Join(dir, "marker")
	w, err := InitializeWitness(ctx, db, marker, signing, publisher.Public())
	if err != nil {
		b.Fatal(err)
	}
	defer w.Close()

	l := Link{Sequence: 1, Record: Digest([]byte("cached"))}
	r, err := SignReceipt(publisher, l.Hash(), l)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := w.Advance(ctx, l.Hash(), []Receipt{r}); err != nil {
		b.Fatal(err)
	}
	fixed := time.UnixMilli(time.Now().UnixMilli())
	w.now = func() time.Time { return fixed }
	if _, err := w.Current(ctx, l.Hash()); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := w.Current(ctx, l.Hash()); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
