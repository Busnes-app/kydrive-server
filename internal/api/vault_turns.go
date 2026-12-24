package api

import "net/http"

// takeVaultTurn puts the page in the vault's line, or renews its turn: {"yours":true,"ahead":0}, or
// {"yours":false,"ahead":n} until its turn comes (drive.TakeVaultTurn). It gives no right.
func (s *Server) takeVaultTurn(w http.ResponseWriter, r *http.Request, user string) {
	turn, err := s.store.Drive().TakeVaultTurn(r.Context(), user, vaultDeviceOf(r), r.PathValue("id"), r.PathValue("turn"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, turn)
}

func (s *Server) endVaultTurn(w http.ResponseWriter, r *http.Request, user string) {
	if err := s.store.Drive().EndVaultTurn(r.Context(), user, vaultDeviceOf(r), r.PathValue("id"), r.PathValue("turn")); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
