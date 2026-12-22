package backup

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

var testBulkRepos sync.Map

// testFencePauses holds, per ledger database, what PauseFence runs inside its fence writes.
var testFencePauses sync.Map

func init() {
	testFencePause = func(live *sql.DB) {
		if f, ok := testFencePauses.Load(live); ok {
			f.(func())()
		}
	}
	testBulkRepoOverride = func(dataDir string) (string, bool) {
		v, ok := testBulkRepos.Load(filepath.Clean(dataDir))
		if !ok {
			return "", false
		}
		return v.(string), true
	}
}

// SetTestRepository binds a bulk repository path to dataDir for one test so parallel tests
// do not need to mutate KYDRIVE_BULK_BACKUP_REPOSITORY globally.
func SetTestRepository(t testing.TB, dataDir, repo string) {
	key := filepath.Clean(dataDir)
	testBulkRepos.Store(key, repo)
	t.Cleanup(func() { testBulkRepos.Delete(key) })
}

// ClearTestRepository removes any per-dataDir test repository override.
func ClearTestRepository(dataDir string) {
	testBulkRepos.Delete(filepath.Clean(dataDir))
}

// SetFreeSpace replaces the free-space lookup for one test.
func SetFreeSpace(t testing.TB, f func(string) (uint64, error)) {
	old := freeSpace
	freeSpace = f
	t.Cleanup(func() { freeSpace = old })
}

// SetDBPartBytes lowers the database part size for one test.
func SetDBPartBytes(t testing.TB, n int) {
	old := dbPartBytes
	dbPartBytes = n
	t.Cleanup(func() { dbPartBytes = old })
}

// SizeWarningFor is the capsule size warning for n bytes of members.
func SizeWarningFor(n int64) string { return sizeWarning(n) }

// SetRepointHook runs fn between each confirmed restore copy and its repoint.
func SetRepointHook(t testing.TB, fn func()) {
	repointHook = fn
	t.Cleanup(func() { repointHook = nil })
}

// SetRepointedHook runs fn after each restore repoint commits, before the file journal.
func SetRepointedHook(t testing.TB, fn func()) {
	repointedHook = fn
	t.Cleanup(func() { repointedHook = nil })
}

// LapseFence ends the lease of the restore fence held on live, as time does.
func LapseFence(live *sql.DB) error {
	return updateFence(context.Background(), live, func(cur drive.RestoreFence, now time.Time) (drive.RestoreFence, error) {
		if !cur.Held(now) {
			return cur, errors.New("no restore fence is held")
		}
		cur.Expires = now.Add(-time.Second)
		return cur, nil
	})
}

// SetCommitSettle sets how long after its deadline an unconfirmed restore copy is checked.
func SetCommitSettle(t testing.TB, d time.Duration) {
	old := commitSettle
	commitSettle = d
	t.Cleanup(func() { commitSettle = old })
}

// PauseFence runs pause inside every fence transaction on live, after its first statement
// (which takes its snapshot) and before it reads the fence under a row lock.
func PauseFence(t testing.TB, live *sql.DB, pause func()) {
	testFencePauses.Store(live, pause)
	t.Cleanup(func() { testFencePauses.Delete(live) })
}

// ClearFence drops the live cell's restore fence, as if an earlier restore's lease lapsed, so
// a test can run a second restore against the same cell.
func ClearFence(t testing.TB, live *sql.DB) {
	t.Helper()
	if _, err := live.Exec(`DELETE FROM server_settings WHERE key='restore_fence'`); err != nil {
		t.Fatal(err)
	}
}
