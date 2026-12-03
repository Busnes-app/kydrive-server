package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"
)

//go:embed dist/*
var distFS embed.FS

// Handler returns an http.Handler that serves the embedded React frontend with SPA fallback.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	policy, _ := fs.ReadFile(sub, ".kyverify-csp")
	csp := string(policy)
	if csp == "" {
		// A Go-only source build has no frontend assets.
		csp = "default-src 'none'; object-src 'none'; base-uri 'none'; worker-src 'none'; frame-ancestors 'self'"
	}
	serveDocument := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("Integrity-Policy", "blocked-destinations=(script)")
		revalidate(w)
		fileServer.ServeHTTP(w, r)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		switch path {
		case "":
			serveDocument(w, r)
			return
		case ".kyverify-csp", ".gitkeep", "sw.js":
			http.NotFound(w, r)
			return
		}
		if info, err := fs.Stat(sub, path); err == nil {
			if info.IsDir() {
				http.NotFound(w, r)
			} else if strings.HasSuffix(path, ".html") {
				serveDocument(w, r)
			} else {
				fileServer.ServeHTTP(w, r)
			}
			return
		}
		for _, prefix := range []string{"assets/", "excalidraw/fonts/", "fonts/"} {
			if strings.HasPrefix(path, prefix) {
				http.NotFound(w, r)
				return
			}
		}

		// SPA aliases serve the same entry bytes, without request-specific markup.
		r.URL.Path = "/"
		serveDocument(w, r)
	})
}

// revalidate marks an HTML entry document no-cache: it names the current hashed bundles, so a
// tab opened after an upgrade loads the new build. Hashed assets keep their caching, and a
// stricter header set earlier (such as no-store) stays.
func revalidate(w http.ResponseWriter) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-cache")
	}
}
