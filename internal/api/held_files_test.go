package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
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
	if err := drive.ReleaseFiles(t.Context(), testdb.Open(t, cfg.Database), "20261225-01", "all of it is back"); err != nil {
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

// Staff see why an erasure that is done has no date for the storage.
func TestErasureStatusSaysWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	for _, q := range []string{
		`INSERT INTO drive_erasures(subject,org_id,revision,erased_at) VALUES('sub-gone','org-a',1,2)`,
		`UPDATE drive_orgs SET status='deleted',purged=1 WHERE id='org-b'`,
		`INSERT INTO server_settings(key,value,updated_at) VALUES('file_clean_up_held','20261225-01',CURRENT_TIMESTAMP)`,
	} {
		if _, err := m.db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	status := func(q string) map[string]any {
		t.Helper()
		var out map[string]any
		if w := do(t, m.srv, "GET", "/api/drive/erasure-status?"+q, m.session["staff"]); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", q, w.Code, w.Body)
		}
		return out
	}
	held := map[string]any{"done": true, "storage_erasure_waits_for": "release-file-clean-up", "held_since_restore": "20261225-01"}
	if got := status("subject=sub-gone"); !reflect.DeepEqual(got, held) {
		t.Errorf("a person: %v", got)
	}
	// An organization's own files are hidden all the same; only a write of unclear outcome waits.
	if got := status("org=org-b"); !reflect.DeepEqual(got, map[string]any{"done": true}) {
		t.Errorf("an organization: %v", got)
	}
	if _, err := m.db.Exec(`INSERT INTO drive_unresolved_writes(key,org,at,hidden) VALUES('cells/e/orgs/org-b/blobs/x','org-b',1,0)`); err != nil {
		t.Fatal(err)
	}
	if got := status("org=org-b"); !reflect.DeepEqual(got, held) {
		t.Errorf("an organization with a write of unclear outcome: %v", got)
	}
}
