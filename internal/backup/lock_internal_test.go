package backup

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A program that is being started has a copy of every open file until it runs. The lock is
// free once it is released all the same.
func TestLockIsFreeWithACopyOfItsFileOpen(t *testing.T) {
	dir := t.TempDir()
	release, err := lockFile(dir, bulkLock, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile(dir, bulkLock, false); err == nil {
		t.Fatal("locked twice")
	}
	copied, err := unix.Dup(openAs(t, filepath.Join(dir, bulkLock)))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(copied)
	release()
	again, err := lockFile(dir, bulkLock, false)
	if err != nil {
		t.Fatalf("still locked: %v", err)
	}
	again()
}

// openAs finds the descriptor under which this process has the file at p open.
func openAs(t *testing.T, p string) int {
	t.Helper()
	var want, got unix.Stat_t
	if err := unix.Stat(p, &want); err != nil {
		t.Fatal(err)
	}
	for fd := range 1 << 16 {
		if unix.Fstat(fd, &got) == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			return fd
		}
	}
	t.Fatal("the lock file is not open")
	return -1
}
