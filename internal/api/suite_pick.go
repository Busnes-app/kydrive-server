package api

import (
	"errors"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// The picker (docs/SUITE.md, contract I). Another suite app opens /pick in a popup; the page
// asks GET /api/drive/pick whether it may serve that origin, and the confirming click posts the
// chosen files to POST /api/drive/pick, which records the picks the page then posts to the
// opener. Only copy mode is left: link mode made organisation links, which are removed
// (whole-drive E2E 6, OQ4 a). Under /api/drive/, so dedicated administrators are refused
// (allowInstallerActor) and POST needs the CSRF token.

const pickMaxFiles = 20

var pickMime = regexp.MustCompile(`^[a-z0-9]+/[a-z0-9.+-]+$`)

// pickType is the media type KyDrive serves f.Name as, without parameters, or ""
// when unknown or not plain enough for a receiver to put on a header or iCalendar line.
func pickType(name string) string {
	t, _, err := mime.ParseMediaType(mime.TypeByExtension(path.Ext(name)))
	if err != nil || len(t) > 127 || !pickMime.MatchString(t) {
		return ""
	}
	return t
}

func (s *Server) pickRoutes() {
	s.mux.HandleFunc("GET /api/drive/pick", s.requireAuthenticated(s.drivePickCheck))
	s.mux.HandleFunc("POST /api/drive/pick", s.requireAuthenticated(s.drivePick))
}

// pickApp is the suite app id whose https origin is exactly origin, for this user, in copy
// mode, the only mode: that origin must also be the paired KyPost's and the user's KyPost
// switch on.
func (s *Server) pickApp(r *http.Request, user *store.User, origin, mode string) (string, int, string) {
	if mode != "copy" {
		return "", 400, "bad_mode"
	}
	app := ""
	if u, err := url.Parse(origin); err == nil && u.Scheme == "https" && u.Host != "" && origin == u.Scheme+"://"+u.Host {
		for _, a := range s.userSuiteApps(r, user) {
			if v, err := url.Parse(a.URL); err == nil && v.Scheme == "https" && v.Scheme+"://"+v.Host == origin {
				app = a.ID
				break
			}
		}
	}
	if app == "" {
		return "", 403, "bad_origin"
	}
	p := s.kypost.peer.Load()
	if p == nil || !sameOrigin(origin, p.URL) {
		return "", 403, "copy_not_allowed"
	}
	on, err := s.kypostEnabled(r.Context(), user.ID, p)
	if err != nil {
		log.Printf("pick: kypost switch: %v", err)
		return "", 503, "unavailable"
	}
	if !on {
		return "", 409, "sharing_off"
	}
	return app, 0, ""
}

func (s *Server) pickRefuse(w http.ResponseWriter, status int, code string) {
	s.writeJSON(w, status, map[string]string{"error": http.StatusText(status), "code": code})
}

func (s *Server) drivePickCheck(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("mode")
	app, status, code := s.pickApp(r, s.driveUser(r), q.Get("origin"), mode)
	if code != "" {
		s.pickRefuse(w, status, code)
		return
	}
	name := app
	for _, a := range s.userSuiteApps(r, s.driveUser(r)) {
		if a.ID == app {
			name = a.Name
		}
	}
	s.writeJSON(w, 200, map[string]string{"app": name, "origin": q.Get("origin"), "mode": mode})
}

func (s *Server) drivePick(w http.ResponseWriter, r *http.Request) {
	user := s.driveUser(r)
	var in struct {
		Origin string   `json:"origin"`
		Mode   string   `json:"mode"`
		Files  []string `json:"files"`
	}
	if decodeDrive(r, &in) != nil || len(in.Files) == 0 || len(in.Files) > pickMaxFiles {
		s.pickRefuse(w, 400, "bad_body")
		return
	}
	if !s.allowAttempt("pick:"+user.ID, 30, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.pickRefuse(w, 429, "rate_limited")
		return
	}
	app, status, code := s.pickApp(r, user, in.Origin, in.Mode)
	if code != "" {
		s.pickRefuse(w, status, code)
		return
	}
	d := s.store.Drive()
	out := make([]map[string]any, 0, len(in.Files))
	seen := map[string]bool{}
	for _, id := range in.Files {
		f, err := d.File(r.Context(), user.ID, id, 1)
		if err != nil || f.Trashed || seen[id] {
			s.pickRefuse(w, 404, "not_found")
			return
		}
		seen[id] = true
		item := map[string]any{"name": f.Name, "size": f.Size, "file_id": id}
		if t := pickType(f.Name); t != "" {
			item["mime"] = t
		}
		out = append(out, item)
	}
	if err := d.RecordPicks(r.Context(), user.ID, in.Files); err != nil {
		if errors.Is(err, drive.ErrDenied) || errors.Is(err, drive.ErrNotFound) || errors.Is(err, drive.ErrConflict) {
			s.pickRefuse(w, 404, "not_found")
			return
		}
		s.driveError(w, err)
		return
	}
	for _, id := range in.Files {
		s.audit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "suite.pick", Resource: "file:" + id, Details: "app=" + app + " mode=copy", IPAddress: s.requestIP(r)})
	}
	s.writeJSON(w, 200, map[string]any{"files": out})
}

// rfc3339 is an expiry for the wire: nil for none.
func rfc3339(expires int64) *string {
	if expires == 0 {
		return nil
	}
	v := time.Unix(expires, 0).UTC().Format(time.RFC3339)
	return &v
}
