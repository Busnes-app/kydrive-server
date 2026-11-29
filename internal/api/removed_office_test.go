package api_test

import (
	"net/http"
	"testing"
)

// Euro-Office, its editor sessions and KyPost viewing copies are retired (whole-drive E2E
// decision 10): each of their routes answers 404, signed in or not.
func TestRemovedOfficeAnswers404(t *testing.T) {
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
