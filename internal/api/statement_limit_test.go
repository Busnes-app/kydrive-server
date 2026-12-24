package api_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// A request gives its connection back when the database doesn't answer; an export goes on waiting.
func TestRequestsEndSlowStatements(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	m := setupMultiServer(t)
	api.SetStatementLimitForTest(m.srv, 300*time.Millisecond)
	if _, err := m.st.Drive().EnsurePersonalWorkspace(t.Context(), "a1"); err != nil {
		t.Fatal(err)
	}
	tx, err := m.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`LOCK TABLE drive_files IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	if w := do(t, m.srv, "GET", "/api/drive/workspaces/"+m.ids["org-a"]["workspace"]+"/files", m.session["a1"]); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("a list while the table is locked: %d %s", w.Code, w.Body)
	}
	export := make(chan *httptest.ResponseRecorder, 1)
	go func() { export <- do(t, m.srv, "GET", "/api/export", m.session["a1"]) }()
	select {
	case w := <-export:
		t.Fatalf("the export didn't wait: %d", w.Code)
	case <-time.After(time.Second):
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if w := <-export; w.Code != 200 {
		t.Fatalf("the export after the wait: %d", w.Code)
	}
}
