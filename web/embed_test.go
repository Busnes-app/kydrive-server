package web

import (
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
)

// The entry document names the current hashed bundles, so browsers must revalidate it: a tab
// opened after an upgrade then loads the new build. Hashed assets keep their caching, and a
// stricter header set before this handler stays.
func TestEntryDocumentRevalidatesAndAssetsKeepCaching(t *testing.T) {
	asset := ""
	_ = fs.WalkDir(distFS, "dist/assets", func(path string, d fs.DirEntry, err error) error {
		if err == nil && asset == "" && strings.HasSuffix(path, ".js") {
			asset = strings.TrimPrefix(path, "dist")
		}
		return nil
	})
	if asset == "" {
		t.Skip("web/dist is not built")
	}
	get := func(path, preset string) string {
		rec := httptest.NewRecorder()
		if preset != "" {
			rec.Header().Set("Cache-Control", preset)
		}
		Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		return rec.Header().Get("Cache-Control")
	}
	paths := []string{"/", "/settings/appearance"}
	pages, _ := fs.Glob(distFS, "dist/*.html")
	for _, page := range pages {
		if page != "dist/index.html" { // index.html redirects to "/"
			paths = append(paths, strings.TrimPrefix(page, "dist"))
		}
	}
	for _, path := range paths {
		if got := get(path, ""); got != "no-cache" {
			t.Errorf("%s: Cache-Control %q, want no-cache", path, got)
		}
	}
	if got := get(asset, ""); got != "" {
		t.Errorf("%s: Cache-Control %q, want none (unchanged)", asset, got)
	}
	if got := get("/g/shared-link", "no-store"); got != "no-store" {
		t.Errorf("a stricter Cache-Control was replaced: %q", got)
	}
}

func TestExtendCSPAndHandlerCryptPadOrigins(t *testing.T) {
	base := "default-src 'none'; script-src 'sha384-abc' 'wasm-unsafe-eval'; script-src-attr 'none'; style-src 'self'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; frame-src 'self'; object-src 'none'; base-uri 'none'; worker-src 'none'; frame-ancestors 'self'; form-action 'self'; manifest-src 'self'"
	// Unconfigured: byte-for-byte identical.
	if got := extendCSP(base, nil); got != base {
		t.Fatalf("unconfigured CSP changed: %q", got)
	}
	// Configured: only connect-src and frame-src gain the exact origins.
	main, sandbox := "https://pad.example.test", "https://sandbox.example.test"
	got := extendCSP(base, []string{main, sandbox})
	want := strings.Replace(
		strings.Replace(base, "connect-src 'self'", "connect-src 'self' "+main+" "+sandbox, 1),
		"frame-src 'self'", "frame-src 'self' "+main+" "+sandbox, 1,
	)
	if got != want {
		t.Fatalf("extended CSP:\n got: %s\nwant: %s", got, want)
	}
	// Malformed or wildcard origins fail closed and return base unchanged.
	for _, bad := range [][]string{
		{"https://*.example.test", sandbox},
		{"https://pad.example.test; script-src 'unsafe-inline'", sandbox},
		{"https://pad.example.test/path", sandbox},
		{"javascript:alert(1)", sandbox},
		{"pad.example.test", sandbox},
	} {
		if got := extendCSP(base, bad); got != base {
			t.Errorf("bad origins %v widened CSP: %q", bad, got)
		}
	}

	// Handler serves the extended CSP on app routes and keeps guest/public pages strict.
	h := Handler(main, sandbox)
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"/", true},
		{"/drive/workspaces", true},
		{"/g/secret", false},
		{"/s/share", false},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", tc.path, nil))
		csp := rec.Header().Get("Content-Security-Policy")
		hasMain := strings.Contains(csp, main)
		hasSandbox := strings.Contains(csp, sandbox)
		if hasMain != tc.want || hasSandbox != tc.want {
			t.Errorf("%s: CSP=%q (want cryptpad=%v)", tc.path, csp, tc.want)
		}
	}
}
