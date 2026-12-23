package web

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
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

	files := assets{fs: sub}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasPrefix(path, packedDir) {
			http.NotFound(w, r)
			return
		}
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
				files.serve(w, r, path)
			}
			return
		}
		for _, prefix := range []string{"assets/", "excalidraw/fonts/", "fonts/"} {
			if strings.HasPrefix(path, prefix) {
				w.Header().Set("Cache-Control", "no-store") // it may be another release's, and there again soon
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

// packedDir holds the gzip copies release-assets.mjs makes of the files that shrink.
const packedDir = "_gz/"

// checked matches the files whose name has a hash of their content and whose bytes the browser checks
// against an integrity value (release-assets.mjs, src/vault/bridge.ts).
var checked = regexp.MustCompile(`^assets/.+-[A-Za-z0-9_-]{8,}\.(js|css|wasm)$`)

// assets serves the page's files other than its documents. Browsers keep the checked ones for a year:
// the name always means the same bytes, and wrong ones are refused. Any other file, whose wrong bytes
// nobody would notice, is asked for again each time and answered 304 while it is the same.
type assets struct {
	fs   fs.FS
	tags sync.Map // the path of a file that is not checked: its ETag
}

func (a *assets) serve(w http.ResponseWriter, r *http.Request, name string) {
	h := w.Header()
	h.Add("Vary", "Accept-Encoding")
	var file io.ReadSeeker
	from := packedDir + name
	if AcceptsGzip(r) {
		file = a.open(from)
	}
	packed := file != nil
	if !packed {
		from = name
		if file = a.open(from); file == nil {
			http.NotFound(w, r)
			return
		}
	}
	keep := "public, max-age=31536000, immutable"
	if !checked.MatchString(name) {
		keep = "no-cache"
		h.Set("ETag", a.tag(from, file))
	}
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", keep)
	}
	if packed {
		h.Set("Content-Encoding", "gzip")
		// ServeContent would name the type of the packed bytes.
		kind := mime.TypeByExtension(path.Ext(name))
		if plain := a.open(name); kind == "" && plain != nil {
			start := make([]byte, 512)
			n, _ := io.ReadFull(plain, start)
			kind = http.DetectContentType(start[:n])
		}
		h.Set("Content-Type", kind)
	}
	http.ServeContent(w, r, name, time.Time{}, file)
}

// open opens an embedded file, which has nothing to close; nil when there is none.
func (a *assets) open(name string) io.ReadSeeker {
	f, err := a.fs.Open(name)
	if err != nil {
		return nil
	}
	file, _ := f.(io.ReadSeeker)
	return file
}

// tag is the ETag of the bytes sent, so a packed file and its plain one have different ones.
func (a *assets) tag(name string, file io.ReadSeeker) string {
	if tag, ok := a.tags.Load(name); ok {
		return tag.(string)
	}
	sum := sha256.New()
	_, _ = io.Copy(sum, file)
	_, _ = file.Seek(0, io.SeekStart)
	tag := `"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"`
	a.tags.Store(name, tag)
	return tag
}

// AcceptsGzip reports whether the request takes a gzip answer.
func AcceptsGzip(r *http.Request) bool {
	for _, coding := range strings.Split(strings.Join(r.Header.Values("Accept-Encoding"), ","), ",") {
		name, weight, _ := strings.Cut(coding, ";")
		if strings.EqualFold(strings.TrimSpace(name), "gzip") {
			_, q, given := strings.Cut(weight, "=")
			return !given || strings.Trim(strings.TrimSpace(q), "0.") != "" // q=0 refuses it
		}
	}
	return false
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
// tab opened after an upgrade loads the new build. Other files follow assets, and a
// stricter header set earlier (such as no-store) stays.
func revalidate(w http.ResponseWriter) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-cache")
	}
}
