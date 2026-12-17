package api

import (
	"net/http"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// vaultIntentHeader carries a feed write's intent (rollback spec §4.4): base64url JSON
// {"id": 32 lowercase hex digits, "base": the feed head the write extends}. Tree statements,
// single-request versions and upload completions take it; a write without it commits as before.
const vaultIntentHeader = "Kydrive-Vault-Intent"

// vaultIntentOf reads the optional intent header. A present but malformed one is invalid.
func vaultIntentOf(r *http.Request) (drive.VaultIntent, error) {
	var in drive.VaultIntent
	if len(r.Header.Values(vaultIntentHeader)) == 0 {
		return in, nil
	}
	if decodeVaultHeader(r, vaultIntentHeader, &in) != nil || !in.Valid() {
		return drive.VaultIntent{}, vault.ErrInvalid
	}
	return in, nil
}

// cancelVaultIntent answers a write intent's outcome: {"state":"committed","head":H} when its
// write committed, else {"state":"cancelled"}, recorded so the write can never commit. The
// answer is the same on every call while the outcome is kept (drive.VaultIntentRetention).
func (s *Server) cancelVaultIntent(w http.ResponseWriter, r *http.Request, user string) {
	out, err := s.store.Drive().CancelVaultIntent(r.Context(), user, r.PathValue("id"), r.PathValue("intent"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}
