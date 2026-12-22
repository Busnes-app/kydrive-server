package api

import (
	"context"
	"errors"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"log"
	"net/http"
	"strings"
	"time"
)

// ApplyInstaller compares desired configuration with the server's immutable
// startup snapshot. A committed configuration awaiting restart stays pending.
func (s *Server) ApplyInstaller(ctx context.Context, raw []byte, check bool) (applysetup.Report, error) {
	if s.multi() {
		return applysetup.Report{}, errors.New("the installer channel is single-tenant")
	}
	var b applysetup.Common
	if err := applysetup.DecodeRaw(raw, &b); err != nil {
		return applysetup.Report{}, err
	}
	want := *s.config
	if err := config.ApplyInstallerConfiguration(&want, b); err != nil {
		return applysetup.Report{}, err
	}
	r, err := s.store.ApplyInstaller(ctx, b, check)
	if err != nil {
		return r, err
	}
	if want.SSO != s.config.SSO || want.Backup != s.config.Backup {
		r.Pending = append(r.Pending, applysetup.Object{Kind: "activation", Name: "restart"})
	}
	return r, nil
}

// Dedicated installer administrators can manage shared workspace access, but
// cannot create personal data, read files or obtain a service credential.
func (s *Server) allowInstallerActor(w http.ResponseWriter, r *http.Request, user *store.User) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/drive/") {
		return true
	}
	dedicated, err := s.store.InstallerAdministrator(r.Context(), user.ID)
	return s.allowDedicated(w, r, dedicated, err)
}

// reportInstallerRecord logs the server_settings key of an unreadable installer record, never
// its value, at most once a minute per key, so an operator knows which row to repair while
// dedicated-administrator separation keeps refusing.
func (s *Server) reportInstallerRecord(err error) {
	key := "unknown"
	var bad *store.InstallerRecordError
	if errors.As(err, &bad) {
		key = bad.Key
	}
	now := time.Now()
	s.installerLogMu.Lock()
	if s.installerLogged == nil {
		s.installerLogged = map[string]time.Time{}
	}
	last, seen := s.installerLogged[key]
	if seen && now.Sub(last) < time.Minute {
		s.installerLogMu.Unlock()
		return
	}
	for k, at := range s.installerLogged {
		if now.Sub(at) >= time.Minute {
			delete(s.installerLogged, k)
		}
	}
	s.installerLogged[key] = now
	s.installerLogMu.Unlock()
	log.Printf("ALERT installer: the installer ownership record in server_settings key %q cannot be read; drive requests that need administrator separation are refused until it is repaired or removed", key)
}

// allowDedicated is allowInstallerActor given the account's InstallerAdministrator answer.
func (s *Server) allowDedicated(w http.ResponseWriter, r *http.Request, dedicated bool, err error) bool {
	if !strings.HasPrefix(r.URL.Path, "/api/drive/") {
		return true
	}
	if errors.Is(err, store.ErrInstallerRecord) {
		s.reportInstallerRecord(err)
		s.writeError(w, 500, "Administrator separation unavailable")
		return false
	}
	if err != nil {
		s.writeUnavailable(w, err)
		return false
	}
	if !dedicated {
		return true
	}
	switch r.Pattern {
	case "GET /api/drive/workspaces", "GET /api/drive/workspaces/{id}/directory", "GET /api/drive/workspaces/{id}/grants", "PUT /api/drive/workspaces/{id}/grants/{group}", "DELETE /api/drive/tokens/{id}",
		"GET /api/drive/guest-links-policy", "GET /api/drive/device-policy": // read by Settings > Guest links and Computers
		return true
	}
	s.writeError(w, 403, "Use your everyday identity for personal files and editing")
	return false
}
