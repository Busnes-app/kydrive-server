package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// errE2EOnly answers every plaintext content route on a hosted (multi-tenant) drive.
const errE2EOnly = "This service stores only end-to-end encrypted files. Use the Krotri Drive app."

// plaintext wraps a route that stores or serves server-readable file bytes (workspace uploads,
// upload sessions, the blank whiteboard, downloads and guest links) or takes the name of a file
// or folder (new folder, move or rename, copy): a vault keeps names sealed. Hosted stores
// only vault ciphertext (whole-drive E2E), so a multi-tenant drive answers 403 `e2e_only`
// before authentication, the body or storage. A linked device is first told why its link isn't
// admitted, as on every other route: a program that hosted doesn't admit gets the same 401 in the
// middle of a sync too, and one that is to erase its files learns it here. Single mode gets h itself.
func (s *Server) plaintext(h http.HandlerFunc) http.HandlerFunc {
	if !s.multi() {
		return h
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if s.plaintextForTest.Load() {
			h(w, r)
			return
		}
		if s.deviceRefused(w, r) {
			return
		}
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": errE2EOnly, "code": "e2e_only"})
	}
}

// deviceRefused answers a request whose device token gets no further on any route. It reads no body.
// A phone that only reads is admitted elsewhere, so it isn't refused here. The lookup comes after the
// vault routes' per-address budget (VaultBudget.IP): anyone can send a made-up device token.
func (s *Server) deviceRefused(w http.ResponseWriter, r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(token, drive.DevicePrefix) {
		return false
	}
	if !s.allowLocal("vault-ip:"+s.limiterAddr(r), s.vaultBudget.IP, time.Minute) {
		s.vaultBusy(w)
		return true
	}
	if s.deviceClockOff(r) {
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "device_clock"})
		return true
	}
	_, err := s.store.Drive().DeviceAuth(r.Context(), token, func(device string, key *drive.DeviceKey) error {
		_, err := s.verifyDeviceSignature(r, device, key)
		return err
	})
	if err == nil || errors.Is(err, drive.ErrReadOnly) {
		return false
	}
	s.writeDeviceRefusal(w, err)
	return true
}
