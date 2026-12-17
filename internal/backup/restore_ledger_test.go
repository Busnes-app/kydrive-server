package backup_test

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/objects/s3test"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// restoreEnv is a pinned fixture with one deposited blob, the hosted proxy in front of the
// bucket, and helpers to watch the bucket and the opened database.
type restoreEnv struct {
	*pinnedFixture
	hosted  config.ObjectStorageConfig
	proxy   *s3test.Proxy
	payload recoveryclient.Payload
	blob    string
	live    *sql.DB
}

func newRestoreEnv(t *testing.T, subject string) *restoreEnv {
	t.Helper()
	f := newPinnedFixture(t)
	e := &restoreEnv{pinnedFixture: f, live: testdb.Open(t, f.cfg.Database)}
	if subject != "" {
		e.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject=? WHERE id='u1'`, subject)
	}
	e.blob = f.publish(t, "the plan").Blob
	e.hosted = f.cfg.ObjectStorage
	e.proxy = s3test.HostedPolicy(t, e.hosted.Endpoint, e.hosted.Bucket, e.hosted.Prefix)
	e.hosted.Endpoint = e.proxy.URL
	f.cfg.ObjectStorage = e.hosted
	var err error
	if e.payload, err = backup.Collect(context.Background(), f.cfg, "1.0.0", backup.PurposeDeposit); err != nil {
		t.Fatal("deposit:", err)
	}
	return e
}

func (e *restoreEnv) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := e.live.Exec(q, args...); err != nil {
		t.Fatal(q, err)
	}
}

// current counts the org's current blob objects.
func (e *restoreEnv) current(t *testing.T) int {
	t.Helper()
	out, err := e.raw.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(e.hosted.Bucket), Prefix: aws.String(objects.DefaultAppPrefix + "/" + e.prefix)})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Contents)
}

func (e *restoreEnv) restore(t *testing.T, opened string) error {
	t.Helper()
	return backup.RestorePinned(context.Background(), opened, e.hosted.S3(), e.ledger(t), false)
}

func openedCount(t *testing.T, dir, q string, args ...any) (n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dir+"/data/ky_server.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(q, err)
	}
	return n
}

func isNewBlobWrite(r *http.Request) bool {
	return (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(r.URL.Path, "/blobs/")
}

// A capsule taken before a member erasure, or before its org was deleted, never brings the
// erased data back: bulk-restore applies the live erasure ledger to the opened database first
// and writes nothing for it. Without a ledger it refuses.
func TestPinnedRestoreAppliesTheErasureLedger(t *testing.T) {
	e := newRestoreEnv(t, "sub-u1")
	ctx := context.Background()
	// After the deposit: the member is erased and their blob hidden, as #305 does.
	e.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-u1',?,1)`, e.org)
	if _, err := e.st.Drive().EraseMembers(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	e.proxy.Before(func(r *http.Request) {
		if isNewBlobWrite(r) {
			writes.Add(1)
		}
	})
	opened := openCapsule(t, e.payload)
	if err := backup.RestorePinned(ctx, opened, e.hosted.S3(), nil, false); err == nil {
		t.Fatal("a restore without the erasure ledger ran")
	}
	if err := e.restore(t, opened); err != nil {
		t.Fatal("restore after a member erasure:", err)
	}
	if writes.Load() != 0 || e.current(t) != 0 {
		t.Fatalf("the erased member's blob came back: %d writes, %d current", writes.Load(), e.current(t))
	}
	if openedCount(t, opened, `SELECT COUNT(*) FROM users WHERE id='u1'`)+openedCount(t, opened, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, e.blob) != 0 {
		t.Fatal("the opened database still holds the erased member's data")
	}

	// The org deleted after the deposit: nothing of it is written either.
	e.exec(t, `DELETE FROM drive_erasures`)
	e.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id=?`, e.org)
	purged := openCapsule(t, e.payload)
	if err := e.restore(t, purged); err != nil {
		t.Fatal("restore after an org deletion:", err)
	}
	if writes.Load() != 0 || e.current(t) != 0 || openedCount(t, purged, `SELECT COUNT(*) FROM drive_orgs WHERE id=? AND status='deleted'`, e.org) != 1 {
		t.Fatalf("a deleted org's blob came back or the org is not marked deleted: %d writes", writes.Load())
	}
}

// Every restore write is journalled before it is sent. A PUT the service commits after the
// client gave up stays recorded and is hidden before the restore returns; a copy whose hide
// fails keeps the restore failing until a rerun confirms it hidden. The records stay, marked
// hidden, for the cell to recheck after import.
func TestPinnedRestoreJournalsItsWrites(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	old := objects.PublishLimit
	t.Cleanup(func() { objects.PublishLimit = old })
	objects.PublishLimit = time.Second
	var late atomic.Bool
	late.Store(true)
	e.proxy.After(func(r *http.Request) {
		if late.Load() && isNewBlobWrite(r) {
			select { // stored; the client gives up first
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}
	})
	opened := openCapsule(t, e.payload)
	if err := e.restore(t, opened); err == nil {
		t.Fatal("a restore whose write timed out succeeded")
	}
	time.Sleep(3 * time.Second)
	if e.current(t) != 0 {
		t.Fatal("a copy the service committed after the timeout is current")
	}
	if openedCount(t, opened, `SELECT COUNT(*) FROM drive_unresolved_writes WHERE hidden<>0`) != 1 || openedCount(t, opened, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, e.blob) != 1 {
		t.Fatal("the uncertain write is not recorded hidden, or the database was repointed")
	}
	late.Store(false)
	objects.PublishLimit = old
	if err := e.restore(t, opened); err != nil || e.current(t) != 1 {
		t.Fatalf("rerun: %v, %d current", err, e.current(t))
	}

	// A copy that is not wanted (its reference changed) and whose hide fails.
	changed := openCapsule(t, e.payload)
	cdb, err := sql.Open("sqlite", "file:"+changed+"/data/ky_server.db")
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	e.proxy.After(func(r *http.Request) {
		if isNewBlobWrite(r) {
			if _, err := cdb.Exec(`DELETE FROM drive_versions WHERE blob=?`, e.blob); err != nil {
				t.Error(err)
			}
		}
	})
	e.proxy.Refuse(func(r *http.Request) bool {
		return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/blobs/")
	})
	before := e.current(t)
	if err := e.restore(t, changed); err == nil || !strings.Contains(err.Error(), "not confirmed hidden") {
		t.Fatal("a copy whose hide failed was not reported:", err)
	}
	e.proxy.After(nil)
	e.proxy.Refuse(nil)
	if err := e.restore(t, changed); err != nil || e.current(t) != before {
		t.Fatalf("the rerun did not hide the unwanted copy: %v, %d current, want %d", err, e.current(t), before)
	}
	if e.proxy.Denied() != 0 {
		t.Fatal("the restore made a request the hosted policy denies")
	}
}

// The repoint is an exact compare and swap: a reference row replaced while the blob is copied
// (the same count, another row) is not repointed; the blob is skipped and its copy hidden.
func TestPinnedRestoreRepointIsExact(t *testing.T) {
	e := newRestoreEnv(t, "")
	ctx := context.Background()
	if err := e.blobs.Remove(ctx, e.blob); err != nil {
		t.Fatal(err)
	}
	opened := openCapsule(t, e.payload)
	db, err := sql.Open("sqlite", "file:"+opened+"/data/ky_server.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e.proxy.After(func(r *http.Request) {
		if isNewBlobWrite(r) {
			if _, err := db.Exec(`UPDATE drive_versions SET rowid=rowid+1000 WHERE blob=?`, e.blob); err != nil {
				t.Error(err)
			}
		}
	})
	if err := e.restore(t, opened); err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Fatal("a replaced reference row was repointed:", err)
	}
	e.proxy.After(nil)
	if openedCount(t, opened, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, e.blob) != 1 || e.current(t) != 0 {
		t.Fatalf("the replaced row was repointed or the copy stayed current (%d)", e.current(t))
	}
}
