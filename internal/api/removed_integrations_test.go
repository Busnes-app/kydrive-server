package api_test

import (
	"net/http"
	"testing"
)

// WebDAV, app passwords, MCP, agent tokens, the agent skill and server folder zips are retired
// (whole-drive E2E decisions 3A, 5A, 14A): each of their routes answers 404 to a signed-in user.
func TestRemovedIntegrationsAnswer404(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "remover", "user")
	for _, rt := range []struct{ method, path string }{
		{"GET", "/dav"}, {"GET", "/dav/"}, {"PROPFIND", "/dav/"}, {"PUT", "/dav/My%20files/a.txt"},
		{"POST", "/mcp"}, {"GET", "/mcp"},
		{"GET", "/agent/skills/kydrive/SKILL.md"},
		{"GET", "/api/auth/app-passwords"}, {"POST", "/api/auth/app-passwords"},
		{"PATCH", "/api/auth/app-passwords/x"}, {"DELETE", "/api/auth/app-passwords/x"},
		{"GET", "/api/drive/folders/x/zip"},
	} {
		if got := send(t, srv, rt.method, rt.path, `{}`, user, ""); got.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", rt.method, rt.path, got.Code)
		}
	}
}
