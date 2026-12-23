package backup_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// erase records a KyIdentity erasure of sub-u1 on the live cell, as its poll does.
func (e *restoreEnv) erase(t *testing.T, revision int64) error {
	t.Helper()
	return e.st.Users().EraseDirectoryUser(context.Background(), "sub-u1", e.org, revision)
}

func (e *restoreEnv) liveCount(t *testing.T, q string, args ...any) (n int) {
	t.Helper()
	if err := e.live.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(q, err)
	}
	return n
}

// The fence holds every erasure from the restore's ledger read through the import: one that
// arrives during the copies, between the last copy and the import, or during the import is
// not recorded on the live cell (the account is closed at once, and the erasure stays with
// KyIdentity, which the restored cell reads again from the start). The live cell carries out
// no member erasure or org deletion meanwhile. An erasure recorded before the fence is applied
// to the opened database (TestPinnedRestoreAppliesTheErasureLedger).
func TestRestoreFenceHoldsErasuresThroughImport(t *testing.T) {
	e := newRestoreEnv(t, "sub-u1", "the budget")
	ctx := context.Background()
	for _, b := range append([]string{e.blob}, e.extra...) {
		if err := e.blobs.Remove(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	var duringCopies atomic.Value
	var writes atomic.Int32
	e.proxy.After(func(r *http.Request) {
		if isNewBlobWrite(r) && writes.Add(1) == 1 {
			duringCopies.Store(errors.Join(e.erase(t, 1), errors.New("")))
		}
	})
	opened := openCapsule(t, e.payload)
	if err := e.restore(t, opened); err != nil {
		t.Fatal("restore:", err)
	}
	e.proxy.After(nil)
	if err, _ := duringCopies.Load().(error); err == nil || !errors.Is(err, drive.ErrRestoreFenced) {
		t.Fatal("an erasure during the copies was not held:", err)
	}
	// Between the last copy and the import.
	if err := e.erase(t, 2); !errors.Is(err, drive.ErrRestoreFenced) {
		t.Fatal("an erasure after the restore was not held:", err)
	}
	if _, err := e.st.Drive().EraseMembers(ctx); err != nil {
		t.Fatal(err)
	}
	// During the import.
	finish, err := backup.BeginImport(ctx, opened+"/data", e.live)
	if err != nil || finish == nil {
		t.Fatal("begin import:", err)
	}
	if err := e.erase(t, 3); !errors.Is(err, drive.ErrRestoreFenced) {
		t.Fatal("an erasure during the import was not held:", err)
	}
	if err := finish(ctx); err != nil {
		t.Fatal("finish import:", err)
	}
	// Imported: the live database is superseded, stays fenced, and serves no org.
	if err := e.erase(t, 4); !errors.Is(err, drive.ErrRestoreFenced) {
		t.Fatal("an erasure after the import was recorded on the superseded database:", err)
	}
	if _, active, err := e.st.Drive().OrgActive(ctx, e.org); err != nil || active {
		t.Fatal("the superseded database still serves the org:", err)
	}
	if e.liveCount(t, `SELECT COUNT(*) FROM drive_erasures`) != 0 || e.liveCount(t, `SELECT COUNT(*) FROM users WHERE id='u1' AND status='active'`) != 0 {
		t.Fatal("an erasure was recorded under the fence, or the account was left open")
	}
	// The restored cell reads KyIdentity's erasures from the start, so the held ones reach it.
	if openedCount(t, opened, `SELECT COUNT(*) FROM server_settings WHERE key IN ('erased_since','orgs_fresh_until')`) != 0 {
		t.Fatal("the restored cell would not read the held erasures again")
	}
}

// A lease that lapses aborts the restore: its copies are hidden at once, the restore refuses to
// run or be imported again, and the live cell (which recorded each copy) resumes erasures.
func TestRestoreFenceLapseAbortsAndHides(t *testing.T) {
	e := newRestoreEnv(t, "sub-u1")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	var lapsed atomic.Int32
	e.proxy.After(func(r *http.Request) {
		if isNewBlobWrite(r) {
			// Once the copy is written, so recorded, however slow the restore was until then.
			if err := backup.LapseFence(e.live); err != nil {
				t.Error(err)
			}
			lapsed.Add(1)
		}
	})
	opened := openCapsule(t, e.payload)
	if err := e.restore(t, opened); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatal("a restore whose fence lapsed did not abort:", err)
	}
	e.proxy.After(nil)
	if lapsed.Load() != 1 {
		t.Fatalf("the restore wrote %d copies, want 1", lapsed.Load())
	}
	if e.current(t) != 0 {
		t.Fatal("an aborted restore left its copy current")
	}
	if e.liveCount(t, `SELECT COUNT(*) FROM drive_unresolved_writes`) != 1 {
		t.Fatal("the live cell has no record of the restore's copy")
	}
	if err := e.restore(t, opened); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatal("an aborted restore ran again:", err)
	}
	if _, err := backup.BeginImport(ctx, opened+"/data", e.live); err == nil {
		t.Fatal("an aborted restore could be imported")
	}
	if err := e.erase(t, 1); err != nil || e.liveCount(t, `SELECT COUNT(*) FROM drive_erasures`) != 1 {
		t.Fatal("erasures did not resume after the lease lapsed:", err)
	}
}

// A restore that stops after a repoint commits, before its file journal records the blob,
// finishes on a rerun: the repoint's own transaction recorded the blob done.
func TestPinnedRestoreCrashAfterRepoint(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	backup.SetRepointedHook(t, func() { panic("crash") })
	opened := openCapsule(t, e.payload)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the restore did not stop at the hook")
			}
		}()
		e.restore(t, opened)
	}()
	backup.SetRepointedHook(t, nil)
	var writes atomic.Int32
	e.proxy.Before(func(r *http.Request) {
		if isNewBlobWrite(r) {
			writes.Add(1)
		}
	})
	if err := e.restore(t, opened); err != nil || writes.Load() != 0 || e.current(t) != 1 {
		t.Fatalf("rerun after a crash past the repoint: %v, %d writes, %d current", err, writes.Load(), e.current(t))
	}
	if openedCount(t, opened, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, e.blob) != 0 {
		t.Fatal("the database is not repointed")
	}
}

// A copy whose write failed is checked again a settling time after it was hidden, before a
// restore reports success: here the service commits it right after the successful run's first
// hide, and that run hides it again before it returns.
func TestPinnedRestoreHidesALateCommit(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	backup.SetCommitSettle(t, 3*time.Second)
	var failed atomic.Value
	e.proxy.Refuse(func(r *http.Request) bool {
		if isNewBlobWrite(r) {
			failed.Store(strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)[1])
			return true
		}
		return false
	})
	opened := openCapsule(t, e.payload)
	if err := e.restore(t, opened); err == nil {
		t.Fatal("a restore whose write failed succeeded")
	}
	e.proxy.Refuse(nil)
	key, _ := failed.Load().(string)
	var committed atomic.Bool
	e.proxy.Before(func(r *http.Request) {
		if r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/"+key) && committed.CompareAndSwap(false, true) {
			go func() { // the service commits the failed write just after this check
				time.Sleep(500 * time.Millisecond)
				if _, err := e.raw.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.hosted.Bucket), Key: aws.String(key), Body: strings.NewReader("late")}); err != nil {
					t.Error(err)
				}
			}()
		}
	})
	if err := e.restore(t, opened); err != nil {
		t.Fatal("rerun:", err)
	}
	e.proxy.Before(nil)
	time.Sleep(time.Second)
	if !committed.Load() || e.current(t) != 1 {
		t.Fatalf("a copy the service committed after its hide is current (%d current, want only the restored copy)", e.current(t))
	}
}

// An org deleted while the fence is held is recorded on the live cell at once (its accounts
// are served no more; only the purge waits). The import then refuses the changed ledger, and a
// rerun of bulk-restore leaves the org out and hides the copies it had made for it.
func TestRestoreFenceOrgDeletedBeforeImport(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	opened := openCapsule(t, e.payload)
	if err := e.restore(t, opened); err != nil || e.current(t) != 1 {
		t.Fatalf("restore: %v, %d current", err, e.current(t))
	}
	if _, err := e.st.Drive().ApplyOrgs(ctx, []suitedir.Org{{ID: e.org, HomeRegion: "e2e-1", Status: suitedir.OrgDeleted, Revision: 9}}, 99); err != nil {
		t.Fatal(err)
	}
	if _, active, err := e.st.Drive().OrgActive(ctx, e.org); err != nil || active || e.liveCount(t, `SELECT COUNT(*) FROM drive_orgs WHERE id=? AND status='deleted' AND purged=0`, e.org) != 1 {
		t.Fatal("an org deleted under the fence is still served, or was purged:", err)
	}
	if _, err := backup.BeginImport(ctx, opened+"/data", e.live); err == nil || !strings.Contains(err.Error(), "ledger changed") {
		t.Fatal("an import went ahead after an org deletion:", err)
	}
	if err := e.restore(t, opened); err != nil {
		t.Fatal("rerun:", err)
	}
	if e.current(t) != 0 || openedCount(t, opened, `SELECT COUNT(*) FROM drive_orgs WHERE id=? AND status='deleted'`, e.org) != 1 {
		t.Fatalf("the deleted org's copy stayed current (%d) or the org is not deleted in the opened database", e.current(t))
	}
	if finish, err := backup.BeginImport(ctx, opened+"/data", e.live); err != nil || finish == nil {
		t.Fatal("import after the rerun:", err)
	}
}

// A restore refused its fence (another restore holds the cell) leaves no fence in its journal:
// a retry once the cell is free takes a fresh fence and completes, rather than aborting.
func TestRestoreFenceRefusedThenRetried(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	opened := openCapsule(t, e.payload)
	other := drive.RestoreFence{Holder: "another-restore", Expires: time.Now().Add(time.Hour)}
	e.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?)`, drive.RestoreFenceSetting, other.String(), time.Now().UTC())
	if err := e.restore(t, opened); err == nil || !strings.Contains(err.Error(), "another restore holds") {
		t.Fatal("a restore ran while another held the fence:", err)
	}
	backup.ClearFence(t, e.live)
	if err := e.restore(t, opened); err != nil || e.current(t) != 1 {
		t.Fatalf("retry after a refused fence: %v, %d current", err, e.current(t))
	}
	if finish, err := backup.BeginImport(ctx, opened+"/data", e.live); err != nil || finish == nil {
		t.Fatal("the retried restore cannot be imported:", err)
	}
}

// A member erasure whose recorder holds drive_erasures when the ledger read starts, and commits
// while the read waits for its lock, is in the ledger: the read's snapshot follows the lock.
func TestReadLedgerSeesARecorderItWaitedFor(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("requires KY_TEST_POSTGRES_DSN")
	}
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	recorder, reader, watcher := testdb.Open(t, cfg), testdb.Open(t, cfg), testdb.Open(t, cfg)

	tx, err := recorder.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if fenced, err := drive.RecordErasureFenced(ctx, tx, true, time.Now()); err != nil || fenced {
		t.Fatal("recorder:", fenced, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-waited','org',1)`); err != nil {
		t.Fatal(err)
	}
	type result struct {
		l   *backup.Ledger
		err error
	}
	done := make(chan result, 1)
	go func() {
		l, err := backup.ReadLedger(ctx, reader)
		done <- result{l, err}
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting bool
		if err := watcher.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND relation='drive_erasures'::regclass)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the ledger read never waited for the recorder's lock")
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	if !slices.Contains(r.l.Erasures, backup.LedgerErasure{Subject: "sub-waited", Org: "org", Revision: 1}) {
		t.Fatalf("the ledger missed an erasure committed while its lock waited: %+v", r.l.Erasures)
	}
}

// touchFence commits a write to the fence row from another session, so a fence transaction
// whose snapshot is older fails to lock it with a serialization failure (SQLSTATE 40001).
// It is read committed: a serializable one could itself be the one refused.
func (e *restoreEnv) touchFence(t *testing.T) {
	tx, err := e.live.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Error(err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE server_settings SET updated_at=CURRENT_TIMESTAMP WHERE key='restore_fence'`); err == nil {
		err = tx.Commit()
	}
	if err != nil {
		t.Error(err)
	}
}

// A serialization failure on a fence write is retried, as every serializable transaction is:
// here each fence transaction's first attempt meets a concurrent write to the fence row.
func TestRestoreFenceRetriesASerializationFailure(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	// The row exists before the restore, so every touch is a concurrent update of it.
	e.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES('restore_fence','',CURRENT_TIMESTAMP)`)
	live := e.ledger(t)
	var attempts, touched atomic.Int32
	backup.PauseFence(t, live, func() {
		if attempts.Add(1)%2 == 1 {
			touched.Add(1)
			e.touchFence(t)
		}
	})
	if err := backup.RestorePinned(ctx, openCapsule(t, e.payload), e.hosted.S3(), live, false); err != nil {
		t.Fatal("a serialization failure on the fence failed the restore:", err)
	}
	// Acquire, the renewal before the copy and the one at the end: each failed once.
	if touched.Load() < 3 || attempts.Load() < 2*touched.Load() || e.current(t) != 1 {
		t.Fatalf("%d fence attempts, %d conflicts, %d current", attempts.Load(), touched.Load(), e.current(t))
	}
}

// The closing fence write failing for good leaves the copy current and the restore
// unfinished; the error names the SQLSTATE and nothing of the database, and a rerun finishes it.
func TestRestoreFenceFailureAtTheEndIsRepairedByARerun(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	live := e.ledger(t)
	var copied atomic.Bool
	e.proxy.After(func(r *http.Request) {
		if isNewBlobWrite(r) {
			copied.Store(true)
		}
	})
	backup.PauseFence(t, live, func() {
		if copied.Load() {
			e.touchFence(t) // every attempt after the copy, so the retries run out
		}
	})
	opened := openCapsule(t, e.payload)
	err := backup.RestorePinned(ctx, opened, e.hosted.S3(), live, false)
	if err == nil || err.Error() != "restore fence: cannot read the ledger database (SQLSTATE 40001)" {
		t.Fatalf("the closing fence write: %v", err)
	}
	if e.current(t) != 1 {
		t.Fatalf("%d current after the copy", e.current(t))
	}
	if _, err := backup.BeginImport(ctx, opened+"/data", live); err == nil || !strings.Contains(err.Error(), "has not finished") {
		t.Fatal("an unfinished restore could be imported:", err)
	}
	copied.Store(false)
	if err := backup.RestorePinned(ctx, opened, e.hosted.S3(), live, false); err != nil || e.current(t) != 1 {
		t.Fatalf("rerun: %v, %d current", err, e.current(t))
	}
	finish, err := backup.BeginImport(ctx, opened+"/data", live)
	if err != nil || finish == nil {
		t.Fatal("the rerun did not finish the restore:", err)
	}
}
