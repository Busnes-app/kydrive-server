package api_test

import (
	"bytes"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// While a restore holds the clean-up, each pass says so, deletes nothing and dates no erasure; once
// released it does both.
func TestHeldCleanUpAlerts(t *testing.T) { // not parallel: it reads the log
	srv, st, cfg := setupTestServer(t)
	dir := filepath.Join(cfg.Database.DataDir, "blobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	saved, old := filepath.Join(dir, uuid.NewString()), time.Now().Add(-48*time.Hour)
	if err := errors.Join(os.WriteFile(saved, []byte("x"), 0o600), os.Chtimes(saved, old, old), st.Settings().SetSetting(t.Context(), "file_clean_up_held", "20261225-01")); err != nil {
		t.Fatal(err)
	}
	pass := func() string {
		var out bytes.Buffer
		defer log.SetOutput(log.Writer())
		log.SetOutput(&out)
		api.SweepOrphansForTest(srv, t.Context())
		return out.String()
	}
	for range 2 {
		if got := pass(); !strings.Contains(got, "ALERT restore: the clean-up of files that the database does not name is held since a restore (20261225-01). Run missing-files") {
			t.Fatalf("said %q", got)
		}
	}
	if _, err := os.Stat(saved); err != nil {
		t.Fatal(err)
	}
	if v, err := st.Settings().GetSetting(t.Context(), "blob_orphans_hidden_before"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a held pass counts as done: %q, %v", v, err)
	}
	if err := st.Drive().ReleaseFiles(t.Context(), "20261225-01", "all of it is back"); err != nil {
		t.Fatal(err)
	}
	if got := pass(); !strings.Contains(got, "orphan sweep: removed 1 files") {
		t.Fatalf("released, it said %q", got)
	}
	if _, err := os.Stat(saved); !os.IsNotExist(err) {
		t.Fatal("not deleted once released")
	}
	if _, err := st.Settings().GetSetting(t.Context(), "blob_orphans_hidden_before"); err != nil {
		t.Fatal(err)
	}
}
