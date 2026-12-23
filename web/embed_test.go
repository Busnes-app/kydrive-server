package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

// The entry document names the current hashed bundles, so browsers must revalidate it: a tab
// opened after an upgrade then loads the new build. A stricter header set before this handler stays.
func TestEntryDocumentRevalidates(t *testing.T) {
	if _, err := fs.Stat(distFS, "dist/index.html"); err != nil {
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
	if got := get("/g/shared-link", "no-store"); got != "no-store" {
		t.Errorf("a stricter Cache-Control was replaced: %q", got)
	}
}

// Only a file with a hash of its content in its name and an integrity value may be kept: after an
// upgrade any other name can mean other bytes, and wrong ones of a font would stay unnoticed. A packed answer unpacks to the same file and says that it is packed.
func TestAssetsAreKeptAndPacked(t *testing.T) {
	zip := func(s string) []byte {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = z.Write([]byte(s))
		_ = z.Close()
		return b.Bytes()
	}
	module, font := "\x00asm\x01\x00\x00\x00"+strings.Repeat("module", 300), "\x00\x01\x00\x00"+strings.Repeat("font", 300)
	files := assets{fs: fstest.MapFS{
		"assets/vault-0123456789abcdef.wasm":     {Data: []byte(module)},
		"_gz/assets/vault-0123456789abcdef.wasm": {Data: zip(module)},
		"assets/plain.js":                        {Data: []byte("1")},
		"assets/index-BTTZkJCi.css":              {Data: []byte("a{}")},
		"assets/index-BN8X-1_S.js":               {Data: []byte("1")},
		"assets/Font-gm-uSS1B.woff2":             {Data: []byte("wOF2")},
		"fonts/a.nosuchtype":                     {Data: []byte(font)},
		"_gz/fonts/a.nosuchtype":                 {Data: zip(font)},
	}}
	get := func(name string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "/"+name, nil)
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		files.serve(rec, r, name)
		if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("%s: no Vary", name)
		}
		return rec
	}
	year := "public, max-age=31536000, immutable"
	for name, want := range map[string]string{
		"assets/vault-0123456789abcdef.wasm": year, "assets/index-BTTZkJCi.css": year, "assets/index-BN8X-1_S.js": year,
		"assets/Font-gm-uSS1B.woff2": "no-cache", "assets/plain.js": "no-cache", "fonts/a.nosuchtype": "no-cache",
	} {
		if got := get(name).Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string][2]string{"assets/vault-0123456789abcdef.wasm": {module, "application/wasm"}, "fonts/a.nosuchtype": {font, "font/ttf"}} {
		for accept, coding := range map[string]string{"gzip, deflate, br": "gzip", "br;q=1, GZIP ; q=0.5": "gzip", "gzip;q=0": "", "gzip;q=0.0, br": "", "br": "", "": ""} {
			rec := get(name, "Accept-Encoding", accept)
			body := rec.Body.Bytes()
			if coding == "gzip" {
				z, err := gzip.NewReader(rec.Body)
				if err != nil {
					t.Fatal(err)
				}
				body, _ = io.ReadAll(z)
			}
			if h := rec.Header(); rec.Code != 200 || h.Get("Content-Encoding") != coding || string(body) != want[0] || !strings.HasPrefix(h.Get("Content-Type"), want[1]) {
				t.Errorf("%s for %q: %d, encoding %q, type %q", name, accept, rec.Code, h.Get("Content-Encoding"), h.Get("Content-Type"))
			}
		}
	}
	// The same file again costs no bytes; its packed and plain bytes are two versions of it.
	tags := map[string]bool{}
	for _, accept := range []string{"", "gzip"} {
		tag := get("fonts/a.nosuchtype", "Accept-Encoding", accept).Header().Get("ETag")
		if again := get("fonts/a.nosuchtype", "Accept-Encoding", accept, "If-None-Match", tag); tag == "" || again.Code != 304 || again.Body.Len() != 0 {
			t.Errorf("asked again with %q: %d", tag, again.Code)
		}
		tags[tag] = true
	}
	if len(tags) != 2 {
		t.Error("packed and plain bytes share an ETag")
	}
}

// The built page: every script, stylesheet and module is kept and no other file, a file of another release is not remembered as
// missing, and the packed copies have no address of their own.
func TestBuiltAssets(t *testing.T) {
	names, _ := fs.Glob(distFS, "dist/assets/*")
	if len(names) == 0 {
		t.Skip("web/dist is not built")
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec, r := httptest.NewRecorder(), httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept-Encoding", "gzip")
		Handler().ServeHTTP(rec, r)
		return rec
	}
	for _, name := range names {
		rec := get(strings.TrimPrefix(name, "dist"))
		if kept := strings.Contains(rec.Header().Get("Cache-Control"), "immutable"); kept == strings.HasSuffix(name, ".woff2") {
			t.Errorf("%s: kept %v", name, kept)
		}
		if strings.HasSuffix(name, ".wasm") && rec.Header().Get("Content-Encoding") != "gzip" {
			t.Errorf("%s is sent unpacked", name)
		}
	}
	if rec := get("/assets/index-gone0000.js"); rec.Code != 404 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("a missing asset: %d, %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := get("/_gz/" + strings.TrimPrefix(names[0], "dist/")); rec.Code != 404 {
		t.Errorf("a packed copy has an address: %d", rec.Code)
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
