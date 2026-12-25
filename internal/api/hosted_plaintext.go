package api

import "net/http"

// errE2EOnly answers every plaintext content route on a hosted (multi-tenant) drive.
const errE2EOnly = "This service stores only end-to-end encrypted files. Use the Krotri Drive app."

// plaintext wraps a route that stores or serves server-readable file bytes: workspace
// uploads, upload sessions, the blank whiteboard, downloads and guest links. Hosted stores
// only vault ciphertext (whole-drive E2E), so a multi-tenant drive answers 403 `e2e_only`
// before authentication, the body or storage. Single mode gets h itself.
func (s *Server) plaintext(h http.HandlerFunc) http.HandlerFunc {
	if !s.multi() {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if s.plaintextForTest.Load() {
			h(w, r)
			return
		}
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": errE2EOnly, "code": "e2e_only"})
	}
}
