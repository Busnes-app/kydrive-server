package api_test

import (
	"net/http"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// The pool connections one signed-in read takes, on PostgreSQL. Each is a round trip at
// least, and under load a wait for a free connection (ky-launch capacity finding).
func TestDriveReadsTakeTwoPoolConnections(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("counts PostgreSQL pool checkouts")
	}
	m := setupMultiServer(t)
	counter, ok := m.st.(interface{ Checkouts() int64 })
	if !ok {
		t.Fatal("store does not count checkouts")
	}
	ws := m.ids["org-a"]["workspace"]
	for _, path := range []string{
		"/api/drive/workspaces",
		"/api/drive/workspaces/" + ws + "/files",
		"/api/drive/workspaces/" + ws + "/folders",
		"/api/drive/workspaces/" + ws + "/files?trash=true",
	} {
		if w := m.call("a1", "", http.MethodGet, path); w.Code != http.StatusOK { // warms the org key cache
			t.Fatal(path, w.Code, w.Body.String())
		}
		const n = 5
		before := counter.Checkouts()
		for range n {
			if w := m.call("a1", "", http.MethodGet, path); w.Code != http.StatusOK {
				t.Fatal(path, w.Code, w.Body.String())
			}
		}
		got := float64(counter.Checkouts()-before) / n
		t.Logf("GET %s: %.1f pool checkouts per request", path, got)
		if got > 2 {
			t.Errorf("GET %s takes %.1f pool connections per request, want at most 2", path, got)
		}
	}
}
