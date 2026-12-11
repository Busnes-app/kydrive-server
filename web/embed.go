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
// Optional cryptPadOrigins (already validated exact origins) are appended only to connect-src and
// frame-src on the main app document; guest/public pages and the whiteboard keep the base policy.
func Handler(cryptPadOrigins ...string) http.Handler {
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
	appCSP := extendCSP(csp, cryptPadOrigins)
	serveDocument := func(w http.ResponseWriter, r *http.Request, docCSP string) {
		w.Header().Set("Content-Security-Policy", docCSP)
		w.Header().Set("Integrity-Policy", "blocked-destinations=(script)")
		revalidate(w)
		fileServer.ServeHTTP(w, r)
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		switch path {
		case "":
			serveDocument(w, r, appCSP)
			return
		case ".kyverify-csp", ".gitkeep", "sw.js":
			http.NotFound(w, r)
			return
		}
		if info, err := fs.Stat(sub, path); err == nil {
			if info.IsDir() {
				http.NotFound(w, r)
			} else if strings.HasSuffix(path, ".html") {
				serveDocument(w, r, csp)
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
		// Guest and public-share pages never open CryptPad and keep the base CSP.
		docCSP := appCSP
		if path == "g" || strings.HasPrefix(path, "g/") || path == "s" || strings.HasPrefix(path, "s/") {
			docCSP = csp
		}
		r.URL.Path = "/"
		serveDocument(w, r, docCSP)
	})
}

// extendCSP appends exact validated origins to connect-src and frame-src only.
// When no valid origins are supplied it returns base unchanged.
func extendCSP(base string, origins []string) string {
	var clean []string
	for _, o := range origins {
		if !validCSPSourceOrigin(o) {
			return base
		}
		clean = append(clean, o)
	}
	if len(clean) == 0 {
		return base
	}
	extra := strings.Join(clean, " ")
	parts := strings.Split(base, "; ")
	hasConnect, hasFrame := false, false
	for i, d := range parts {
		if strings.HasPrefix(d, "connect-src ") {
			parts[i] = d + " " + extra
			hasConnect = true
		} else if strings.HasPrefix(d, "frame-src ") {
			parts[i] = d + " " + extra
			hasFrame = true
		}
	}
	if !hasConnect {
		parts = append(parts, "connect-src 'self' "+extra)
	}
	if !hasFrame {
		parts = append(parts, "frame-src 'self' "+extra)
	}
	return strings.Join(parts, "; ")
}

func validCSPSourceOrigin(o string) bool {
	if !strings.HasPrefix(o, "https://") && !strings.HasPrefix(o, "http://") {
		return false
	}
	host := o[strings.Index(o, "://")+3:]
	if host == "" {
		return false
	}
	for i := 0; i < len(o); i++ {
		c := o[i]
		if c <= 0x20 || c >= 0x7f || c == ';' || c == ',' || c == '\'' || c == '"' || c == '*' || c == '\\' {
			return false
		}
	}
	return !strings.ContainsAny(host, "/?#@")
}

// revalidate marks an HTML entry document no-cache: it names the current hashed bundles, so a
// tab opened after an upgrade loads the new build. Hashed assets keep their caching, and a
// stricter header set earlier (such as no-store) stays.
func revalidate(w http.ResponseWriter) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-cache")
	}
}
