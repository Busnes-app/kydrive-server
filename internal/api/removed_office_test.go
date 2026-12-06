package api_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Euro-Office, its editor sessions and KyPost viewing copies are retired (whole-drive E2E
// decision 10): each of their routes answers 404, signed in or not.
func TestRemovedOfficeAnswers404(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	admin := loginAs(t, srv, st, "officeadmin", "admin")
	for _, rt := range []struct{ method, path string }{
		{"GET", "/editor.html?file=x"}, {"GET", "/editor-bootstrap.js"},
		{"GET", "/view.html?id=x"}, {"GET", "/view-bootstrap.js"},
		{"POST", "/api/drive/files/x/editor"},
		{"GET", "/api/editor/download/x"}, {"POST", "/api/editor/callback"},
		{"GET", "/api/editor/view/x"},
		{"POST", "/api/drive/view-copies/x/editor"}, {"POST", "/api/drive/view-copies/x/close"},
		{"POST", "/api/suite/kypost/view-tickets"}, {"PUT", "/api/suite/view/x"},
	} {
		for _, cookie := range []*http.Cookie{admin, nil} {
			if got := send(t, srv, rt.method, rt.path, `{}`, cookie, ""); got.Code != http.StatusNotFound {
				t.Errorf("%s %s (signed in %v): %d, want 404", rt.method, rt.path, cookie != nil, got.Code)
			}
		}
	}
}

// Viewing copies left on an upgraded install are swept once they are an hour old.
func TestLeftoverViewingCopiesAreSwept(t *testing.T) {
	t.Parallel()
	srv, _, cfg := setupTestServer(t)
	dir := filepath.Join(cfg.Database.DataDir, "view")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Copies were stored under blob names (UUIDs), the only names the sweep touches.
	old, fresh := filepath.Join(dir, uuid.NewString()), filepath.Join(dir, uuid.NewString())
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(old, time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.RunRetention(ctx); close(done) }()
	deadline := time.Now().Add(20 * time.Second)
	for _, err := os.Stat(old); err == nil && time.Now().Before(deadline); _, err = os.Stat(old) {
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an hour-old leftover viewing copy was kept: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a fresh file was swept: %v", err)
	}
}
