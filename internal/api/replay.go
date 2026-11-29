package api

import (
	"net/http"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// replayVault takes back the records a member's device held past a restored vault's head.
func (s *Server) replayVault(w http.ResponseWriter, r *http.Request, user string) {
	var in vault.Replay
	id := r.PathValue("id")
	if !vault.ID(id) || vault.Decode(http.MaxBytesReader(w, r.Body, 8<<20), &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	head, err := s.store.Drive().ReplayVault(r.Context(), user, id, in, s.config.Vault.Witness, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, head)
}
