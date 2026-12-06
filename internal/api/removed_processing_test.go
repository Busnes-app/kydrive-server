package api_test

import (
	"net/http"
	"testing"
)

// Server search, previews, thumbnails and leaver handover are retired (whole-drive E2E
// decisions 1A, 2A, 14A): each of their routes answers 404 to a signed-in administrator.
func TestRemovedProcessingAnswers404(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	admin := loginAs(t, srv, st, "processadmin", "admin")
	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/drive/search?q=plan"}, {"GET", "/api/drive/search?type=documents"},
		{"GET", "/api/drive/files/x/preview"}, {"GET", "/api/drive/files/x/thumbnail"},
		{"GET", "/api/drive/leavers"}, {"POST", "/api/drive/leavers/x/handover"},
	} {
		if got := send(t, srv, rt.method, rt.path, `{}`, admin, ""); got.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", rt.method, rt.path, got.Code)
		}
	}
}
