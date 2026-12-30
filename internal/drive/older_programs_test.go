package drive_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The switch that lets a hosted store use programs again is for tests alone.
func TestOnlyTestsAdmitOlderPrograms(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	seen := 0
	for _, dir := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			seen++
			own := path == filepath.Join(root, "internal", "drive", "devices.go")
			if !own && (strings.Contains(string(b), "AdmitOlderProgramsForTest(") || strings.Contains(string(b), "olderPrograms.Store")) {
				t.Errorf("%s switches the rule for programs off", path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if seen < 100 {
		t.Fatalf("only %d files looked at", seen)
	}
}
