package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Releases of workspaces that stay closed after a restore (rollback spec §5.4, docs/RESTORE.md).
func (s *Server) vaultReleaseRoutes() {
	s.mux.HandleFunc("GET /api/vaults/{id}/release", s.vaultDevice(s.vaultRelease))
	s.mux.HandleFunc("GET /api/vaults/{id}/release/files/{file}/versions/{revision}", s.vaultDevice(s.readReleasedVersion))
}

// staffReleaseRoutes are there without encrypted workspaces too, so staff can always end a release.
func (s *Server) staffReleaseRoutes() {
	s.mux.HandleFunc("GET /api/staff/vault-releases", s.orgAdmin(s.staffVaultReleases))
	s.mux.HandleFunc("POST /api/staff/vault-releases", s.orgAdmin(s.staffOpenRelease))
	s.mux.HandleFunc("POST /api/staff/vault-releases/{id}/revoke", s.orgAdmin(s.staffRevokeRelease))
}

// releaseRecheck is how old a check may be when the next piece of an answer goes out.
const releaseRecheck = time.Second

// checkRelease is the user's open release, by KyDrive's data and KyIdentity's answer, and when to check
// again. drive.ErrNoRelease: there is none, or it has just ended for good. Any other error only pauses it.
func (s *Server) checkRelease(r *http.Request, user, id string) (drive.VaultRelease, time.Time, error) {
	next := s.now().Add(releaseRecheck)
	rel, err := s.store.Drive().UserVaultRelease(r.Context(), user, id)
	if err != nil {
		return rel, next, err
	}
	a, asked, err := s.userStanding(r.Context(), rel.ID, rel.Org, rel.Subject)
	if err != nil {
		return rel, next, err
	}
	if !a.user() {
		if err := s.store.Drive().DirectoryEndsRelease(r.Context(), rel); err != nil {
			return rel, next, err
		}
		return rel, next, drive.ErrNoRelease
	}
	if used := asked.Add(suiteStandingTTL); used.Before(next) {
		next = used
	}
	return rel, next, nil
}

// releaseWriter checks the release again before a piece of the answer when the last check is used up.
// http.ServeContent writes pieces of at most 32 KiB to a writer without ReadFrom.
type releaseWriter struct {
	steadyWriter
	now   func() time.Time
	check func() (time.Time, error)
	next  time.Time
	cut   error
}

func (w *releaseWriter) Write(b []byte) (int, error) {
	if w.cut == nil && !w.now().Before(w.next) {
		w.next, w.cut = w.check()
	}
	if w.cut != nil {
		return 0, w.cut
	}
	return w.steadyWriter.Write(b)
}

func (s *Server) releaseError(w http.ResponseWriter, err error) {
	if errors.Is(err, drive.ErrNoRelease) {
		s.writeJSON(w, http.StatusNotFound, map[string]string{"code": "release_ended", "error": "This workspace is not released to you"})
		return
	}
	log.Printf("vault release: %s", qmark.LogText(err))
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "release_paused", "error": "The release can't be checked at the moment. Try again in a minute"})
}

// releaseBrowser refuses a program: a release is for the person's browser.
func (s *Server) releaseBrowser(w http.ResponseWriter, r *http.Request) bool {
	if !s.vaultBrowser(r) {
		s.vaultError(w, vault.ErrDenied)
		return false
	}
	if !vault.ID(r.PathValue("id")) {
		s.vaultError(w, vault.ErrInvalid)
		return false
	}
	return true
}

func (s *Server) vaultRelease(w http.ResponseWriter, r *http.Request, user string) {
	if !s.releaseBrowser(w, r) {
		return
	}
	id := r.PathValue("id")
	rel, _, err := s.checkRelease(r, user, id)
	if errors.Is(err, drive.ErrNoRelease) {
		rel, err = s.store.Drive().OtherVaultRelease(r.Context(), user, id)
		if errors.Is(err, vault.ErrMissing) || errors.Is(err, vault.ErrDenied) {
			err = drive.ErrNoRelease
		}
	}
	if err != nil {
		s.releaseError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"until_ms": rel.Until, "yours": rel.User == user, "user": rel.User})
}

func (s *Server) readReleasedVersion(w http.ResponseWriter, r *http.Request, user string) {
	if !s.releaseBrowser(w, r) {
		return
	}
	id, file := r.PathValue("id"), r.PathValue("file")
	number, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil || number < 1 || !vault.ID(file) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	_, next, err := s.checkRelease(r, user, id)
	if err != nil {
		s.releaseError(w, err)
		return
	}
	src, manifest, err := s.store.Drive().ReadReleasedVersion(r.Context(), s.blobRoot(), user, id, file, number)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		log.Printf("vault release: content missing: %s", qmark.LogText(err))
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Vault unavailable", "code": "content_missing"})
		return
	case errors.Is(err, vault.ErrMissing):
		s.vaultError(w, err)
		return
	case err != nil:
		s.releaseError(w, err)
		return
	}
	defer src.Close()
	data, _ := json.Marshal(manifest)
	w.Header().Set(vaultManifestHeader, base64.RawURLEncoding.EncodeToString(data))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("Cache-Control", "no-store")
	out := &releaseWriter{steadyWriter: s.steady(w), now: s.now, next: next, check: func() (time.Time, error) {
		_, next, err := s.checkRelease(r, user, id)
		return next, err
	}}
	http.ServeContent(out, r, "", time.Time{}, src)
	if out.cut != nil {
		log.Printf("vault release: answer cut: %s", qmark.LogText(out.cut))
		panic(http.ErrAbortHandler) // closes the connection: a short answer must not look complete
	}
}

func (s *Server) staffVaultReleases(w http.ResponseWriter, r *http.Request) {
	closed, releases, err := s.store.Drive().StaffVaultReleases(r.Context(), s.driveUser(r).ID)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"closed": closed, "releases": releases})
}

// staffOpenRelease asks KyIdentity about the administrator who confirmed and about the person before
// it opens the release. Both answers are fresh and have to be complete.
func (s *Server) staffOpenRelease(w http.ResponseWriter, r *http.Request) {
	var in drive.VaultReleaseRequest
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	staff := s.driveUser(r).ID
	org, subject, err := s.store.Drive().VaultReleaseSubject(r.Context(), staff, in)
	if err != nil {
		s.driveError(w, err)
		return
	}
	for _, ask := range []struct {
		sub, code, text string
		good            func(suiteStanding) bool
	}{
		{in.ConfirmedBy, "administrator_refused", "KyIdentity does not name them as an active administrator of this organisation", suiteStanding.admin},
		{subject, "person_refused", "KyIdentity says this person may not open KyDrive now", suiteStanding.user},
	} {
		a, err := s.askStanding(r.Context(), org, ask.sub)
		if err != nil {
			log.Printf("vault release: %s", qmark.LogText(err))
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"code": "directory_unavailable", "error": "KyIdentity gave no complete answer. Nothing was released"})
			return
		}
		if !ask.good(a) {
			s.writeJSON(w, http.StatusConflict, map[string]string{"code": ask.code, "error": ask.text})
			return
		}
	}
	rel, err := s.store.Drive().OpenVaultRelease(r.Context(), staff, subject, in)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, rel)
}

func (s *Server) staffRevokeRelease(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Drive().RevokeVaultRelease(r.Context(), s.driveUser(r).ID, r.PathValue("id")); err != nil {
		s.driveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
