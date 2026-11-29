package api

import (
	"net/http"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// replayVault takes back the records a member's device held past a restored vault's head.
func (s *Server) replayVault(w http.ResponseWriter, r *http.Request, user string) {
	var in vault.Replay
	id := r.PathValue("id")
	if !vault.ID(id) || vault.Decode(http.MaxBytesReader(w, r.Body, vault.MaxReplayBytes), &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	head, restored, err := s.store.Drive().ReplayVault(r.Context(), user, id, in, s.config.Vault.Witness, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	// restored: a staged batch below the witness's head; send the next one.
	s.writeJSON(w, http.StatusOK, struct {
		vault.Head
		Restored bool `json:"restored"`
	}{head, restored})
}
