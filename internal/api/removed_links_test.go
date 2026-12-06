package api_test

import (
	"net/http"
	"testing"
)

// Organisation links, KyPost's plaintext links and fetch routes and the picker (whose modes
// fed them) are retired (whole-drive E2E decision 6, OQ4 a): each of their routes answers 404,
// signed in or not. Guest links keep DELETE /api/drive/links/{id}.
func TestRemovedLinksAnswer404(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	admin := loginAs(t, srv, st, "linksadmin", "admin")
	for _, rt := range []struct{ method, path string }{
		{"GET", "/api/drive/files/x/links"}, {"POST", "/api/drive/files/x/links"},
		{"GET", "/api/drive/folders/x/links"}, {"POST", "/api/drive/folders/x/links"},
		{"POST", "/api/drive/links/open"},
		{"POST", "/api/suite/kypost/links"}, {"POST", "/api/suite/kypost/fetch"},
		{"GET", "/l"}, {"GET", "/l/"},
		{"GET", "/pick?origin=https://post.example&mode=copy"},
		{"GET", "/api/drive/pick?origin=https://post.example&mode=copy"}, {"POST", "/api/drive/pick"},
	} {
		for _, cookie := range []*http.Cookie{admin, nil} {
			if got := send(t, srv, rt.method, rt.path, `{}`, cookie, ""); got.Code != http.StatusNotFound {
				t.Errorf("%s %s (signed in %v): %d, want 404", rt.method, rt.path, cookie != nil, got.Code)
			}
		}
	}
}
