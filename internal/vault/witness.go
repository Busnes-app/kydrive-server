//go:build !js && !android

package vault

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	_ "modernc.org/sqlite"
)

const (
	MaxReceipts = 32

	// maxAdvanceBatch bounds how many concurrent Advance calls share one SQLite commit and
	// marker fsync.
	maxAdvanceBatch           = 64
	witnessHeadCacheCap       = 65536
	witnessCheckpointCacheCap = 16384
)

type advanceReq struct {
	ctx      context.Context
	log      string
	receipts []Receipt
	done     chan advanceResult
	promote  chan struct{}
	waiting  bool // guarded by w.batchMu; true while caller is still waiting in Advance
}

type advanceResult struct {
	cp  Checkpoint
	err error
}

func (r advanceResult) unpack() (Checkpoint, error) {
	if r.err != nil {
		return Checkpoint{}, r.err
	}
	return r.cp, nil
}

// ErrRolledBack: the database is older than the witness's marker, so it was restored from a
// copy and has forgotten heads it signed. Only RestoreWitness accepts it.
var ErrRolledBack = errors.New("witness database is older than its rollback marker")

type markerState struct {
	counter    int64
	restoredMS int64
}

// Witness uses its own database and key. Its publisher key authorizes only opaque log receipts.
// Every head change bumps a counter in the database and then in the marker file, which lives
// outside the database's directory and its backups; a database behind the marker never opens.
// One process at a time holds the marker's directory locked.
type Witness struct {
	db        *sql.DB
	key       *hybridsig.PrivateKey
	publisher *hybridsig.PublicKey
	marker    string
	lock      *os.File

	mu      sync.RWMutex          // guards marked, dbState, heads, cpCache and orders marker/DB writes
	marked  markerState           // the state last written to the marker
	dbState markerState           // the latest committed DB counter and restore stamp
	heads   map[string]Head       // committed heads observed or written by this process
	cpCache map[string]Checkpoint // short-lived Current() checkpoint cache

	batchMu      sync.Mutex
	batchRunning bool
	batchPending []*advanceReq

	now    func() time.Time
	onSign func(Head) // test hook invoked inside sign while w.mu is held
}

// InitializeWitness creates a new database and its marker. It refuses an existing marker: a
// new database is older than whatever that marker counted. OpenWitness only opens initialized
// state.
func InitializeWitness(ctx context.Context, path, marker string, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey) (*Witness, error) {
	return initializeWitness(ctx, path, marker, key, publisher, false, time.Now)
}

// InitializeRestoredWitness is InitializeWitness for a replacement witness whose predecessor
// may have lost heads (for example key rotation alongside a KyDrive capsule restore): its
// checkpoints carry a non-zero RestoredMS stamp from the start, recorded in the marker too.
func InitializeRestoredWitness(ctx context.Context, path, marker string, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey) (*Witness, error) {
	return initializeWitness(ctx, path, marker, key, publisher, true, time.Now)
}

func initializeWitness(ctx context.Context, path, marker string, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey, restored bool, now func() time.Time) (*Witness, error) {
	lock, err := lockMarker(marker)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(marker); !errors.Is(err, fs.ErrNotExist) {
		lock.Close()
		return nil, errors.Join(errors.New("a rollback marker already exists; restore the newest witness database instead"), err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		lock.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		lock.Close()
		_ = os.Remove(path)
		return nil, err
	}
	var restoredMS int64
	if restored {
		restoredMS = max(now().UnixMilli(), 1)
	}
	witness, err := openWitness(ctx, path, marker, lock, key, publisher, true, restoredMS)
	if err == nil {
		witness.now = now
		state := markerState{counter: 0, restoredMS: restoredMS}
		if err = writeMarker(marker, state); err != nil {
			witness.Close()
		} else {
			witness.marked = state
			witness.dbState = state
		}
	}
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return witness, nil
}

// OpenWitness opens initialized state whose counter and restore stamp have reached the marker.
func OpenWitness(ctx context.Context, path, marker string, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey) (*Witness, error) {
	lock, err := lockMarker(marker)
	if err != nil {
		return nil, err
	}
	w, err := openWitness(ctx, path, marker, lock, key, publisher, false, 0)
	if err != nil {
		return nil, err
	}
	state, err := w.counterState(ctx)
	if err != nil {
		w.Close()
		return nil, fmt.Errorf("witness database has no rollback counter; if it is the newest copy, run -restore: %w", err)
	}
	stored, err := readMarker(marker)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = errors.New("witness rollback marker is missing; if this database is the newest copy, run -restore")
	case err == nil && state.counter < stored.counter:
		err = fmt.Errorf("%w: %d head changes are missing; see the restore procedure", ErrRolledBack, stored.counter-state.counter)
	case err == nil && state.restoredMS < stored.restoredMS:
		err = fmt.Errorf("%w: restore stamp is behind the marker; see the restore procedure", ErrRolledBack)
	}
	if err == nil {
		w.marked = stored
		w.dbState = state
		err = w.markTo(state) // a crash after a commit and before its marker write
	}
	if err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}

// Restored reports a RestoreWitness: the database's counter, the marker it replaced (-1 when
// there was none), the marker now, and whether heads may have been lost.
type Restored struct {
	Counter, Replaced, Marker int64
	Lossy                     bool
}

// RestoreWitness accepts the database as the witness's state after a restore (or the upgrade
// that added the marker). The counter and the marker both move past the higher of the two, so
// the marker never goes down and an older copy is still refused. A restore that may have lost
// heads (the database is behind the marker, or a database with a counter has no marker) stamps
// every later checkpoint with the restore's time (Checkpoint.RestoredMS), never below the
// stamp recorded in either the database or the marker.
func RestoreWitness(ctx context.Context, path, marker string, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey) (Restored, error) {
	return restoreWitness(ctx, path, marker, key, publisher, time.Now)
}

func restoreWitness(ctx context.Context, path, marker string, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey, now func() time.Time) (Restored, error) {
	var r Restored
	lock, err := lockMarker(marker)
	if err != nil {
		return r, err
	}
	stored, err := readMarker(marker)
	if errors.Is(err, fs.ErrNotExist) {
		stored, err = markerState{counter: -1}, nil
	}
	if err != nil {
		lock.Close()
		return r, err
	}
	w, err := openWitness(ctx, path, marker, lock, key, publisher, false, 0)
	if err != nil {
		return r, err
	}
	defer w.Close()
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	var dbCounter, dbRestoredMS int64
	noCounter := tx.QueryRowContext(ctx, `SELECT value, restored_ms FROM witness_counter WHERE id=1`).Scan(&dbCounter, &dbRestoredMS)
	if noCounter != nil {
		if _, err := tx.ExecContext(ctx, witnessCounterSchema+`INSERT OR IGNORE INTO witness_counter(id,value,restored_ms) VALUES(1,0,0);`); err != nil {
			return r, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT value, restored_ms FROM witness_counter WHERE id=1`).Scan(&dbCounter, &dbRestoredMS); err != nil {
			return r, err
		}
	}
	r.Counter = dbCounter
	r.Replaced = stored.counter
	r.Marker = max(r.Counter, r.Replaced) + 1
	r.Lossy = r.Replaced > r.Counter || dbRestoredMS < stored.restoredMS || r.Replaced < 0 && noCounter == nil
	restoredMS := max(dbRestoredMS, stored.restoredMS)
	if r.Lossy {
		restoredMS = max(now().UnixMilli(), restoredMS+1)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE witness_counter SET value=?, restored_ms=? WHERE id=1`, r.Marker, restoredMS); err != nil {
		return r, err
	}
	if err := tx.Commit(); err != nil {
		return r, err
	}
	return r, writeMarker(marker, markerState{counter: r.Marker, restoredMS: restoredMS})
}

func checkDatabaseFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() == 0 {
		return errors.New("witness database must be a nonempty owner-only regular file")
	}
	return nil
}

const witnessCounterSchema = `CREATE TABLE IF NOT EXISTS witness_counter (
id INTEGER PRIMARY KEY CHECK(id=1), value INTEGER NOT NULL CHECK(value>=0),
restored_ms INTEGER NOT NULL DEFAULT 0 CHECK(restored_ms>=0));`

// markTo raises the marker to target before any head it covers is answered. Hold w.mu.
func (w *Witness) markTo(target markerState) error {
	next := markerState{counter: max(w.marked.counter, target.counter), restoredMS: max(w.marked.restoredMS, target.restoredMS)}
	if next == w.marked {
		return nil
	}
	if err := writeMarker(w.marker, next); err != nil {
		return err
	}
	w.marked = next
	return nil
}

func (w *Witness) counterState(ctx context.Context) (markerState, error) {
	var s markerState
	err := w.db.QueryRowContext(ctx, `SELECT value, restored_ms FROM witness_counter WHERE id=1`).Scan(&s.counter, &s.restoredMS)
	return s, err
}

// lockMarker checks that the marker's directory is owner-only and not a link, and holds an
// exclusive lock on it until the witness closes: two processes never share one marker.
func lockMarker(marker string) (*os.File, error) {
	dir := filepath.Dir(marker)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("witness marker directory must be an owner-only directory, not a link")
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := lockExclusive(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("another witness process holds the marker: %w", err)
	}
	return f, nil
}

func readMarker(path string) (markerState, error) {
	if info, err := os.Lstat(path); err != nil {
		return markerState{}, err
	} else if !info.Mode().IsRegular() {
		return markerState{}, errors.New("witness rollback marker must be a regular file, not a link")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return markerState{}, err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 1 && len(fields) != 2 {
		return markerState{}, errors.New("witness rollback marker is malformed")
	}
	counter, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || counter < 0 {
		return markerState{}, errors.New("witness rollback marker is malformed")
	}
	var restoredMS int64
	if len(fields) == 2 {
		restoredMS, err = strconv.ParseInt(fields[1], 10, 64)
		if err != nil || restoredMS < 0 {
			return markerState{}, errors.New("witness rollback marker is malformed")
		}
	}
	return markerState{counter: counter, restoredMS: restoredMS}, nil
}

// writeMarker replaces the marker durably: a temporary file, fsync, rename, directory fsync.
func writeMarker(path string, state markerState) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".marker-*")
	if err != nil {
		return err
	}
	line := strconv.FormatInt(state.counter, 10)
	if state.restoredMS > 0 {
		line += " " + strconv.FormatInt(state.restoredMS, 10)
	}
	_, err = f.WriteString(line + "\n")
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// openWitness takes over lock, releasing it on failure.
func openWitness(ctx context.Context, path, marker string, lock *os.File, key *hybridsig.PrivateKey, publisher *hybridsig.PublicKey, initialize bool, restoredMS int64) (*Witness, error) {
	if key == nil || publisher == nil || bytes.Equal(key.Public().Bytes(), publisher.Bytes()) {
		lock.Close()
		return nil, ErrInvalid
	}
	if !initialize {
		if err := checkDatabaseFile(path); err != nil {
			lock.Close()
			return nil, err
		}
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		lock.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if initialize {
		err = createWitnessSchema(ctx, db, key.Public(), publisher, restoredMS)
	} else {
		err = checkWitnessSchema(ctx, db, key.Public(), publisher)
	}
	if err != nil {
		db.Close()
		lock.Close()
		return nil, err
	}
	return &Witness{
		db:        db,
		key:       key,
		publisher: publisher,
		marker:    marker,
		lock:      lock,
		heads:     make(map[string]Head),
		cpCache:   make(map[string]Checkpoint),
		now:       time.Now,
	}, nil
}

func createWitnessSchema(ctx context.Context, db *sql.DB, signing, publisher *hybridsig.PublicKey, restoredMS int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE witness_heads (
log TEXT PRIMARY KEY, sequence INTEGER NOT NULL CHECK(sequence>0), hash TEXT NOT NULL);
CREATE TABLE witness_identity (
id INTEGER PRIMARY KEY CHECK(id=1), signing BLOB NOT NULL, publisher BLOB NOT NULL);
`+witnessCounterSchema); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO witness_counter(id,value,restored_ms) VALUES(1,0,?)`, restoredMS); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO witness_identity(id,signing,publisher) VALUES(1,?,?)`,
		signing.Bytes(), publisher.Bytes()); err != nil {
		return err
	}
	return tx.Commit()
}

func checkWitnessSchema(ctx context.Context, db *sql.DB, signing, publisher *hybridsig.PublicKey) error {
	var storedSigning, storedPublisher []byte
	var empty int
	err := db.QueryRowContext(ctx, `SELECT signing,publisher,
		(SELECT COUNT(*) FROM witness_heads WHERE 1=0)
		FROM witness_identity WHERE id=1`).Scan(&storedSigning, &storedPublisher, &empty)
	if err != nil {
		return err
	}
	if !bytes.Equal(storedSigning, signing.Bytes()) || !bytes.Equal(storedPublisher, publisher.Bytes()) {
		return errors.New("witness database belongs to a different signing key or publisher")
	}
	return nil
}

func (w *Witness) Close() error { return errors.Join(w.db.Close(), w.lock.Close()) }

func (w *Witness) sign(head Head, at time.Time, restored int64) (Checkpoint, error) {
	if w.onSign != nil {
		w.onSign(head)
	}
	return SignCheckpoint(w.key, head, at, restored)
}

func (w *Witness) markerSyncedLocked() bool {
	return w.marked.counter >= w.dbState.counter && w.marked.restoredMS >= w.dbState.restoredMS
}

func (w *Witness) putHeadLocked(log string, h Head) {
	if h.Sequence <= 0 {
		return
	}
	if _, exists := w.heads[log]; !exists && len(w.heads) >= witnessHeadCacheCap {
		for k := range w.heads {
			delete(w.heads, k)
			delete(w.cpCache, k)
			break
		}
	}
	w.heads[log] = h
}

func (w *Witness) putCheckpointLocked(log string, cp Checkpoint) {
	if _, exists := w.cpCache[log]; !exists && len(w.cpCache) >= witnessCheckpointCacheCap {
		for k := range w.cpCache {
			delete(w.cpCache, k)
			break
		}
	}
	w.cpCache[log] = cp
}

func (w *Witness) Current(ctx context.Context, log string) (Checkpoint, error) {
	if !ValidDigest(log) {
		return Checkpoint{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	var head Head
	var restored int64
	var cp Checkpoint
	var err error
	haveHead := false

	w.mu.RLock()
	if w.markerSyncedLocked() {
		if h, ok := w.heads[log]; ok {
			at := w.now()
			if cached, ok := w.cpCache[log]; ok && cached.Head == h && cached.RestoredMS == w.dbState.restoredMS && cached.IssuedMS == at.UnixMilli() {
				w.mu.RUnlock()
				return cached, nil
			}
			head = h
			restored = w.dbState.restoredMS
			haveHead = true
			// Sign under RLock so concurrent Current calls sign in parallel while Advance
			// cannot supersede head before signing finishes.
			cp, err = w.sign(head, at, restored)
		}
	}
	w.mu.RUnlock()

	if haveHead {
		if err != nil {
			return Checkpoint{}, err
		}
		w.mu.Lock()
		if w.markerSyncedLocked() && w.dbState.restoredMS == restored {
			if cur, ok := w.heads[log]; ok && cur == head {
				if existing, ok := w.cpCache[log]; !ok || existing.Head != head || existing.RestoredMS != restored || cp.IssuedMS >= existing.IssuedMS {
					w.putCheckpointLocked(log, cp)
				}
			}
		}
		w.mu.Unlock()
		return cp, nil
	}

	head = Head{Log: log}
	var counter int64
	w.mu.Lock()
	defer w.mu.Unlock()
	err = w.db.QueryRowContext(ctx, `SELECT h.sequence, h.hash, c.value, c.restored_ms FROM witness_heads h, witness_counter c
WHERE h.log=? AND c.id=1`, log).Scan(&head.Sequence, &head.Hash, &counter, &restored)
	if errors.Is(err, sql.ErrNoRows) {
		return Checkpoint{}, ErrMissing
	}
	if err != nil {
		return Checkpoint{}, err
	}
	w.dbState = markerState{counter: max(w.dbState.counter, counter), restoredMS: max(w.dbState.restoredMS, restored)}
	// A head whose marker write failed is answered only once the marker holds it.
	if err := w.markTo(w.dbState); err != nil {
		return Checkpoint{}, err
	}
	w.putHeadLocked(log, head)
	restored = w.dbState.restoredMS
	at := w.now()
	if cached, ok := w.cpCache[log]; ok && cached.Head == head && cached.RestoredMS == restored && cached.IssuedMS == at.UnixMilli() {
		return cached, nil
	}
	cp, err = w.sign(head, at, restored)
	if err != nil {
		return Checkpoint{}, err
	}
	w.putCheckpointLocked(log, cp)
	return cp, nil
}

// Advance accepts a contiguous extension or an exact retry of the current head.
// Concurrent valid calls across distinct logs are group-committed (at most one request per
// log per commit) into a single SQLite transaction and rollback-marker sync, while receipt
// verification runs outside the witness lock and checkpoints are signed before releasing w.mu
// so no superseded head is ever signed.
func (w *Witness) Advance(ctx context.Context, log string, receipts []Receipt) (Checkpoint, error) {
	if !ValidDigest(log) || len(receipts) == 0 || len(receipts) > MaxReceipts {
		return Checkpoint{}, ErrInvalid
	}
	for i, r := range receipts {
		if r.Log != log || r.verify(w.publisher) != nil {
			return Checkpoint{}, ErrInvalid
		}
		if i > 0 {
			previous := receipts[i-1].Link
			if r.Link.Sequence != previous.Sequence+1 || r.Link.Previous != previous.Hash() {
				return Checkpoint{}, ErrConflict
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}

	req := &advanceReq{
		ctx:      ctx,
		log:      log,
		receipts: receipts,
		done:     make(chan advanceResult, 1),
		promote:  make(chan struct{}, 1),
		waiting:  true,
	}
	w.batchMu.Lock()
	w.batchPending = append(w.batchPending, req)
	isLeader := !w.batchRunning
	if isLeader {
		w.batchRunning = true
	}
	w.batchMu.Unlock()

	if isLeader {
		w.runLeaderBatch()
		return (<-req.done).unpack()
	}

	// Always prefer a ready result over context cancellation or leadership promotion
	// so a head that already committed is never reported as ctx.Err().
	select {
	case res := <-req.done:
		return res.unpack()
	default:
	}

	select {
	case res := <-req.done:
		return res.unpack()
	case <-req.promote:
		if err := ctx.Err(); err != nil {
			w.batchMu.Lock()
			req.waiting = false
			w.handoffLeaderLocked()
			w.batchMu.Unlock()
			select {
			case res := <-req.done:
				return res.unpack()
			default:
				return Checkpoint{}, err
			}
		}
		w.runLeaderBatch()
		return (<-req.done).unpack()
	case <-ctx.Done():
		w.batchMu.Lock()
		req.waiting = false
		// If leadership was handed to this waiter concurrently with cancellation,
		// pass it on to the next live waiter before returning so none are stranded.
		select {
		case <-req.promote:
			w.handoffLeaderLocked()
		default:
		}
		w.batchMu.Unlock()
		select {
		case res := <-req.done:
			return res.unpack()
		default:
			return Checkpoint{}, ctx.Err()
		}
	}
}

// runLeaderBatch commits one batch (guaranteed to contain the current leader's own request
// because the leader sits at the head of batchPending) and immediately hands leadership to
// the next live waiter so no leader is starved serving subsequent batches under load.
func (w *Witness) runLeaderBatch() {
	w.batchMu.Lock()
	batch := w.popAdvanceBatchLocked()
	if len(batch) == 0 {
		w.handoffLeaderLocked()
		w.batchMu.Unlock()
		return
	}
	w.batchMu.Unlock()

	defer func() {
		w.batchMu.Lock()
		w.handoffLeaderLocked()
		w.batchMu.Unlock()
	}()
	w.processAdvanceBatch(batch)
}

func (w *Witness) popAdvanceBatchLocked() []*advanceReq {
	if len(w.batchPending) == 0 {
		return nil
	}
	capHint := min(len(w.batchPending), maxAdvanceBatch)
	seen := make(map[string]struct{}, capHint)
	batch := make([]*advanceReq, 0, capHint)
	var deferred []*advanceReq
	for _, req := range w.batchPending {
		if !req.waiting {
			continue
		}
		if len(batch) < maxAdvanceBatch {
			if _, dup := seen[req.log]; !dup {
				seen[req.log] = struct{}{}
				batch = append(batch, req)
				continue
			}
		}
		deferred = append(deferred, req)
	}
	w.batchPending = deferred
	return batch
}

func (w *Witness) handoffLeaderLocked() {
	n := 0
	for _, req := range w.batchPending {
		if req.waiting {
			w.batchPending[n] = req
			n++
		}
	}
	clear(w.batchPending[n:])
	w.batchPending = w.batchPending[:n]
	if n == 0 {
		w.batchPending = nil
		w.batchRunning = false
		return
	}
	w.batchPending[0].promote <- struct{}{}
}

func (w *Witness) processAdvanceBatch(batch []*advanceReq) {
	active := make([]*advanceReq, 0, len(batch))
	for _, req := range batch {
		if err := req.ctx.Err(); err != nil {
			req.done <- advanceResult{err: err}
			continue
		}
		active = append(active, req)
	}
	if len(active) == 0 {
		return
	}

	type batchOutcome struct {
		head Head
		cp   Checkpoint
		err  error
	}
	failAll := func(err error, outcomes []batchOutcome) {
		for i, req := range active {
			if outcomes != nil && outcomes[i].err != nil {
				req.done <- advanceResult{err: outcomes[i].err}
			} else {
				req.done <- advanceResult{err: err}
			}
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	txCtx := context.Background()
	tx, err := w.db.BeginTx(txCtx, nil)
	if err != nil {
		failAll(err, nil)
		return
	}
	defer tx.Rollback()

	staged := make(map[string]Head, len(active))
	changedLogs := make(map[string]Head)
	outcomes := make([]batchOutcome, len(active))
	var changedCount int64
	succeeded := make([]int, 0, len(active))

	for i, req := range active {
		var head Head
		if cached, cachedOK := w.heads[req.log]; cachedOK {
			head = cached
		} else {
			head = Head{Log: req.log}
			err := tx.QueryRowContext(txCtx, `SELECT sequence, hash FROM witness_heads WHERE log=?`, req.log).Scan(&head.Sequence, &head.Hash)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				failAll(err, outcomes)
				return
			}
		}
		cur := head
		changed := false
		var reqErr error
		for _, r := range req.receipts {
			switch {
			case r.Link.Sequence < cur.Sequence:
				continue
			case r.Link.Sequence == cur.Sequence && r.Link.Hash() == cur.Hash:
				continue
			case r.Link.Sequence == cur.Sequence+1 && r.Link.Previous == cur.Hash:
				cur.Sequence, cur.Hash = r.Link.Sequence, r.Link.Hash()
				changed = true
			default:
				reqErr = ErrConflict
			}
			if reqErr != nil {
				break
			}
		}
		if reqErr == nil && req.receipts[len(req.receipts)-1].Link.Sequence < cur.Sequence {
			reqErr = ErrConflict
		}
		if reqErr != nil {
			outcomes[i].err = reqErr
			continue
		}
		succeeded = append(succeeded, i)
		staged[req.log] = cur
		if changed {
			changedLogs[req.log] = cur
			changedCount++
		}
		outcomes[i].head = cur
	}

	if len(succeeded) == 0 {
		for i, req := range active {
			req.done <- advanceResult{err: outcomes[i].err}
		}
		return
	}

	var counter, restored int64
	if changedCount > 0 {
		for log, h := range changedLogs {
			if _, err = tx.ExecContext(txCtx, `INSERT INTO witness_heads(log, sequence, hash) VALUES(?,?,?)
ON CONFLICT(log) DO UPDATE SET sequence=excluded.sequence, hash=excluded.hash`, log, h.Sequence, h.Hash); err != nil {
				failAll(err, outcomes)
				return
			}
		}
		if err = tx.QueryRowContext(txCtx, `UPDATE witness_counter SET value=value+? WHERE id=1 RETURNING value, restored_ms`, changedCount).Scan(&counter, &restored); err != nil {
			failAll(err, outcomes)
			return
		}
	} else if err = tx.QueryRowContext(txCtx, `SELECT value, restored_ms FROM witness_counter WHERE id=1`).Scan(&counter, &restored); err != nil {
		failAll(err, outcomes)
		return
	}

	at := w.now()
	if err = tx.Commit(); err != nil {
		failAll(err, outcomes)
		return
	}

	w.dbState = markerState{counter: max(w.dbState.counter, counter), restoredMS: max(w.dbState.restoredMS, restored)}
	for log, h := range staged {
		w.putHeadLocked(log, h)
	}
	for log := range changedLogs {
		delete(w.cpCache, log)
	}

	// The head is answered only once the marker holds it, on a retry too: a restore can then
	// never start on a database older than a head a device was given.
	if err := w.markTo(w.dbState); err != nil {
		failAll(err, outcomes)
		return
	}

	// Sign every accepted head while still holding w.mu so no subsequent batch or Current
	// can supersede any committed head in this batch before its checkpoint is signed.
	if len(succeeded) == 1 {
		idx := succeeded[0]
		outcomes[idx].cp, outcomes[idx].err = w.sign(outcomes[idx].head, at, restored)
	} else {
		workers := min(len(succeeded), max(runtime.GOMAXPROCS(0), 1))
		jobs := make(chan int, len(succeeded))
		for _, idx := range succeeded {
			jobs <- idx
		}
		close(jobs)
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for idx := range jobs {
					outcomes[idx].cp, outcomes[idx].err = w.sign(outcomes[idx].head, at, restored)
				}
			})
		}
		wg.Wait()
	}

	for _, idx := range succeeded {
		if outcomes[idx].err == nil {
			w.putCheckpointLocked(active[idx].log, outcomes[idx].cp)
		}
	}
	for i, req := range active {
		req.done <- advanceResult{cp: outcomes[i].cp, err: outcomes[i].err}
	}
}

func (w *Witness) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/logs/{log}", func(resp http.ResponseWriter, r *http.Request) {
		cp, err := w.Current(r.Context(), r.PathValue("log"))
		writeCheckpoint(resp, cp, err)
	})
	mux.HandleFunc("POST /v1/logs/{log}", func(resp http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(resp, r.Body, 256<<10)
		var receipts []Receipt
		if err := Decode(r.Body, &receipts); err != nil {
			writeCheckpoint(resp, Checkpoint{}, ErrInvalid)
			return
		}
		cp, err := w.Advance(r.Context(), r.PathValue("log"), receipts)
		writeCheckpoint(resp, cp, err)
	})
	return mux
}

func Decode(r io.Reader, value any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return err
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF {
		return ErrInvalid
	}
	return nil
}

func writeCheckpoint(w http.ResponseWriter, cp Checkpoint, err error) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	switch {
	case errors.Is(err, ErrInvalid):
		http.Error(w, "invalid receipt", http.StatusBadRequest)
	case errors.Is(err, ErrMissing):
		http.Error(w, "unknown log", http.StatusNotFound)
	case errors.Is(err, ErrConflict):
		http.Error(w, "checkpoint conflict", http.StatusConflict)
	case err != nil:
		http.Error(w, "witness unavailable", http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(cp)
	}
}
