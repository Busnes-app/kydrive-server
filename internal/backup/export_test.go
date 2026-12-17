package backup

import (
	"path/filepath"
	"sync"
	"testing"
)

var testBulkRepos sync.Map

func init() {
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
