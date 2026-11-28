package api_test

import (
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Browser-origin hardening, after Joplin's Web Clipper flaw (GHSA-9728-v7ww-mxjv): a pairing
// endpoint with wildcard CORS and no Origin check let any web page mint a full-access token.

const evilOrigin = "https://evil.example"

// No response ever grants "*" or a foreign origin; routes reflect only the app's own origin.
// Euro-Office and Excalidraw routes included.
func TestCORSNeverGrantsAnotherOrigin(t *testing.T) {
	srv, _, cfg := setupTestServer(t)
	routes := []struct{ method, path string }{
		{"GET", "/editor.html"}, {"GET", "/editor-bootstrap.js"}, {"POST", "/api/editor/callback"},
		{"GET", "/api/editor/download/x"}, {"GET", "/api/editor/convert/x"},
		{"GET", "/excalidraw/fonts/Xiaolai/x.woff2"}, {"GET", "/whiteboard.html"},
		{"GET", "/api/drive/workspaces"}, {"OPTIONS", "/api/devices"}, {"POST", "/api/devices/approve"},
		{"GET", "/"}, {"GET", "/healthz"},
	}
	for _, rt := range routes {
		for _, origin := range []string{"", evilOrigin, "null", cfg.Server.AppURL} {
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader("{}"))
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			acao := rec.Header().Get("Access-Control-Allow-Origin")
			switch {
			case acao == "*" || (acao != "" && acao != cfg.Server.AppURL):
				t.Errorf("%s %s Origin %q: Access-Control-Allow-Origin %q", rt.method, rt.path, origin, acao)
			case origin == cfg.Server.AppURL && acao != origin:
				t.Errorf("%s %s: the app's own origin not reflected (%q)", rt.method, rt.path, acao)
			case rec.Header().Get("Access-Control-Allow-Credentials") != "" && acao == "":
				t.Errorf("%s %s Origin %q: credentials allowed without an origin grant", rt.method, rt.path, origin)
			}
			if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
				t.Errorf("%s %s: no Vary: Origin, so a cache could mix origins", rt.method, rt.path)
			}
		}
	}
	// Only ServeHTTP may set CORS headers: a new source must be reviewed against this test.
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == "dist") {
			return skipDir(d, err)
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "Access-Control-Allow") && filepath.ToSlash(p) != "../../internal/api/server.go" {
			t.Errorf("%s sets CORS headers; only ServeHTTP may", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func skipDir(d fs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	return fs.SkipDir
}
