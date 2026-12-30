package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Public links (docs/PUBLIC-LINKS.md): the owner's browser uploads ciphertext whose key stays
// in the URL fragment /s/#<id>.<key>; anyone with the URL downloads it without an account.

// publicLimit is each client's anonymous requests per minute on /api/public/{id}.
const publicLimit = 60

func (s *Server) publicLinkRoutes() {
	// Owner: a signed-in session (cookie and CSRF; no Bearer credential reaches these paths).
	s.mux.HandleFunc("GET /api/public-links/status", s.requireAuthenticated(s.publicStatus))
	s.mux.HandleFunc("POST /api/public-links/warnings/{id}/acknowledge", s.requireAuthenticated(s.publicAcknowledge))
	s.mux.HandleFunc("GET /api/public-links", s.requireAuthenticated(s.publicList))
	s.mux.HandleFunc("POST /api/public-links", s.requireAuthenticated(s.requireStepUp(s.publicCreate)))
	s.mux.HandleFunc("GET /api/public-links/{id}/upload", s.requireAuthenticated(s.publicUploadStatus))
	s.mux.HandleFunc("PUT /api/public-links/{id}/upload", s.requireAuthenticated(s.publicAppend))
	s.mux.HandleFunc("POST /api/public-links/{id}/complete", s.tracked(s.requireAuthenticated(s.publicComplete)))
	s.mux.HandleFunc("DELETE /api/public-links/{id}", s.requireAuthenticated(s.publicRevoke))
	// Anonymous: no session, per-client limit, one 404 for every unusable link.
	s.mux.HandleFunc("GET /api/public/{id}", s.publicInfo)
	s.mux.HandleFunc("GET /api/public/{id}/content", s.publicContent)
	// Staff: copyright takedown hooks; each write is audited with its notice.
	s.mux.HandleFunc("GET /api/staff/public-links", s.orgAdmin(s.staffPublicLinks))
	s.mux.HandleFunc("GET /api/staff/public-links/{id}", s.platformAdmin(s.staffPublicLink)) // finds the org, so names none
	s.mux.HandleFunc("GET /api/staff/public-strikes", s.orgAdmin(s.staffStrikes))
	s.mux.HandleFunc("POST /api/staff/public-links/takedown", s.orgAdmin(s.staffTakeDown))
	s.mux.HandleFunc("POST /api/staff/public-strikes", s.orgAdmin(s.staffStrike))
	s.mux.HandleFunc("POST /api/staff/public-strikes/{id}/restore", s.orgAdmin(s.staffRestore))
}

func (s *Server) publicStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.Drive().PublicSharing(r.Context(), s.driveUser(r).ID)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, st)
}

func (s *Server) publicAcknowledge(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Drive().AcknowledgeStrike(r.Context(), s.driveUser(r).ID, r.PathValue("id")); err != nil {
		s.driveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) publicList(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().PublicLinks(r.Context(), s.driveUser(r).ID)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

func (s *Server) publicCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Size         int64 `json:"size"`
		Days         *int  `json:"expires_in_days"`
		MaxDownloads *int  `json:"max_downloads"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	days, downloads := drive.PublicDefaultDays, drive.PublicMaxDownloads
	if in.Days != nil {
		days = *in.Days
	}
	if in.MaxDownloads != nil {
		downloads = *in.MaxDownloads
	}
	if days < 1 || days > drive.PublicMaxDays || downloads < 1 || downloads > drive.PublicMaxDownloads {
		s.writeError(w, 400, "expires_in_days is 1 to 30 and max_downloads 1 to 100")
		return
	}
	user := s.driveUser(r)
	if dedicated, err := s.store.InstallerAdministrator(r.Context(), user.ID); err != nil && !errors.Is(err, store.ErrInstallerRecord) {
		s.writeUnavailable(w, err)
		return
	} else if err != nil || dedicated {
		if err != nil {
			s.reportInstallerRecord(err)
		}
		s.writeError(w, 403, "Use your everyday identity for personal files and editing")
		return
	}
	var l drive.PublicLink
	err := drive.RetryPool(r.Context(), func() error {
		var cerr error
		l, cerr = s.store.Drive().CreatePublicLink(r.Context(), user.ID, in.Size, days, downloads, s.config.Drive.MaxFileSize)
		return cerr
	})
	if errors.Is(err, drive.ErrSharingOff) {
		st, serr := s.store.Drive().PublicSharing(r.Context(), user.ID)
		if serr != nil {
			s.driveError(w, serr)
			return
		}
		s.writeJSON(w, 403, map[string]any{"error": "Public links are off for this account", "code": "public_links_off", "reason": st.Reason, "until": st.Until})
		return
	}
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 201, map[string]any{"link": l, "path": "/s/#" + l.ID, "upload": "/api/public-links/" + l.ID + "/upload", "chunk_limit": chunkLimit})
}

func (s *Server) publicUploadStatus(w http.ResponseWriter, r *http.Request) {
	l, err := s.store.Drive().PublicLinkUpload(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, l)
}

// publicAppend takes one chunk as "Content-Range: bytes start-end/total", as file uploads do.
func (s *Server) publicAppend(w http.ResponseWriter, r *http.Request) {
	d, user, id := s.store.Drive(), s.driveUser(r).ID, r.PathValue("id")
	start, end, total, ok := contentRange(r.Header.Get("Content-Range"))
	if !ok {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	if end-start+1 > chunkLimit {
		s.driveError(w, errChunkLimit)
		return
	}
	l, err := d.PublicLinkUpload(r.Context(), user, id)
	if err == nil && total != l.Size {
		err = drive.ErrInvalid
	}
	if err == nil {
		l, err = d.AppendPublicLink(r.Context(), s.stagingRoot(), user, id, start, end-start+1, r.Body)
	}
	if errors.Is(err, drive.ErrConflict) {
		if l, err = d.PublicLinkUpload(r.Context(), user, id); err == nil {
			w.Header().Set("Upload-Offset", strconv.FormatInt(l.Received, 10))
			err = drive.ErrConflict
		}
	}
	if err != nil {
		s.driveError(w, err)
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(l.Received, 10))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) publicComplete(w http.ResponseWriter, r *http.Request) {
	// As file completion: the re-seal can outlast KY_WRITE_TIMEOUT.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	l, err := s.store.Drive().CompletePublicLink(r.Context(), s.stagingRoot(), s.blobRoot(), s.driveUser(r).ID, r.PathValue("id"))
	if err != nil {
		s.driveError(w, completionErr(err))
		return
	}
	s.writeJSON(w, 201, l)
}

func (s *Server) publicRevoke(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Drive().RevokePublicLink(r.Context(), s.driveUser(r).ID, r.PathValue("id")); err != nil {
		s.driveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// publicGate limits anonymous requests per client and answers every unusable ID the same 404.
func (s *Server) publicGate(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !s.allowAttempt("public-link:"+s.limiterAddr(r), publicLimit, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, http.StatusTooManyRequests, "Too many requests")
		return "", false
	}
	id := r.PathValue("id")
	if !drive.ValidPublicID(id) {
		s.writeError(w, http.StatusNotFound, "Not found")
		return "", false
	}
	return id, true
}

func (s *Server) publicInfo(w http.ResponseWriter, r *http.Request) {
	id, ok := s.publicGate(w, r)
	if !ok {
		return
	}
	size, expires, err := s.store.Drive().PublicLinkInfo(r.Context(), id)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]int64{"size": size, "expires_at": expires})
}

// publicContent sends the whole ciphertext: no Range and no HEAD, since each GET is one counted
// download whose bytes are reserved before the first is sent.
func (s *Server) publicContent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	id, ok := s.publicGate(w, r)
	if !ok {
		return
	}
	body, size, err := s.store.Drive().OpenPublicLink(r.Context(), s.blobRoot(), id)
	if err != nil {
		s.driveError(w, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(s.steady(w), body)
}

func (s *Server) staffPublicLinks(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().StaffPublicLinks(r.Context(), s.driveUser(r).ID, r.URL.Query().Get("account"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

func (s *Server) staffPublicLink(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().StaffPublicLink(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

func (s *Server) staffStrikes(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().Strikes(r.Context(), s.driveUser(r).ID, r.URL.Query().Get("account"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

type staffNotice struct {
	Account string `json:"account"`
	Link    string `json:"link"`
	Notice  string `json:"notice"`
}

func (s *Server) staffTakeDown(w http.ResponseWriter, r *http.Request) {
	var in staffNotice
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	n, err := s.store.Drive().TakeDown(r.Context(), s.driveUser(r).ID, in.Account, in.Link, in.Notice)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]int64{"revoked": n})
}

func (s *Server) staffStrike(w http.ResponseWriter, r *http.Request) {
	var in staffNotice
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	k, err := s.store.Drive().RecordStrike(r.Context(), s.driveUser(r).ID, in.Account, in.Link, in.Notice)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 201, k)
}

func (s *Server) staffRestore(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Notice string `json:"notice"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	n, err := s.store.Drive().RestoreStrike(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Notice)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]int64{"restored": n})
}
