package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Recovery limits per account: a lost-device recovery needs one fetch and one commit.
const (
	recoveryFetches = 10
	recoveryCommits = 10
	recoveryWindow  = time.Hour
)

func (s *Server) auditRecovery(ctx context.Context, r *http.Request, user, action string, err error) {
	result, ip := "ok", ""
	if err != nil {
		result, ip = "refused", s.hashIP(r)
	}
	s.audit(ctx, &store.AuditRecord{UserID: user, Action: action, Resource: "vault-recovery", Details: "result=" + result, IPAddress: ip})
}

var errRecoveryLimit = errors.New("recovery rate limit")

func (s *Server) recoveryError(w http.ResponseWriter, err error) {
	if errors.Is(err, errRecoveryLimit) {
		s.writeError(w, http.StatusTooManyRequests, "Too many recovery attempts. Try again later.")
		return
	}
	s.vaultError(w, err)
}

// commitVaultRecovery registers, rotates, or replaces the account key under a recovery
// signature. Refused attempts are audited and counted like successful ones.
func (s *Server) commitVaultRecovery(w http.ResponseWriter, r *http.Request, user string) {
	var in drive.VaultRecovery
	err := errRecoveryLimit
	if s.allowAttempt("vault-recovery-commit:"+user, recoveryCommits, recoveryWindow) {
		err = vault.ErrInvalid
		if vault.Decode(r.Body, &in) == nil {
			err = s.store.Drive().CommitVaultRecovery(r.Context(), user, in)
		}
	}
	s.auditRecovery(r.Context(), r, user, "vault.recovery_commit", err)
	if err != nil {
		s.recoveryError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// resealVaultRecovery replaces the keyring envelope beside the account's recovery copy, after the
// organisation's keyring lost the key it was made under. It takes the web page's own sign-in, its
// linked browser of the same account and a confirmation for this alone, spent by it. The route is not
// under /api/vault-recovery/: there a request passes without the CSRF check.
func (s *Server) resealVaultRecovery(w http.ResponseWriter, r *http.Request, user string) {
	if !s.multi() {
		s.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	var in struct {
		Head     string `json:"head"`
		Envelope []byte `json:"keyring_envelope"`
	}
	err := errRecoveryLimit
	if signedIn := s.driveUser(r); signedIn == nil || signedIn.ID != user {
		err = vault.ErrDenied
	} else if s.allowAttempt("vault-recovery-commit:"+user, recoveryCommits, recoveryWindow) {
		err = vault.ErrInvalid
		if vault.Decode(r.Body, &in) == nil && len(in.Envelope) != 0 {
			if !s.stepUpOK(w, r, stepUpReseal) {
				return
			}
			err = s.store.Drive().ResealVaultRecovery(r.Context(), user, in.Head, in.Envelope)
		}
	}
	s.auditRecovery(r.Context(), r, user, "vault.recovery_reseal", err)
	if err != nil {
		s.recoveryError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// vaultRecoveryCopy returns the caller's own ciphertext copy. A device was linked after
// step-up, and the copy opens only with the offline recovery key, so step-up adds nothing here.
func (s *Server) vaultRecoveryCopy(w http.ResponseWriter, r *http.Request, user string) {
	var out drive.VaultRecovery
	err := errRecoveryLimit
	if s.allowAttempt("vault-recovery-fetch:"+user, recoveryFetches, recoveryWindow) {
		out, err = s.store.Drive().VaultRecoveryCopy(r.Context(), user)
	}
	s.auditRecovery(r.Context(), r, user, "vault.recovery_fetch", err)
	if err != nil {
		s.recoveryError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// vaultRecoveryHistory serves one page of an org member's public chain, never a copy:
// ?key=<fingerprint> starts at the first record holding that key, ?after=<sequence> continues.
func (s *Server) vaultRecoveryHistory(w http.ResponseWriter, r *http.Request, user string) {
	target, key, from := r.PathValue("user"), r.URL.Query().Get("key"), r.URL.Query().Get("after")
	var after int64
	var err error
	if from != "" {
		after, err = strconv.ParseInt(from, 10, 64)
	}
	if !vault.ValidUserID(target) || err != nil || after < 0 || len(key) > 64 || (key != "" && from != "") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	records, more, err := s.store.Drive().VaultRecoveryHistory(r.Context(), user, target, key, after)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, struct {
		Records []vault.RecoveryRecord `json:"records"`
		More    bool                   `json:"more,omitempty"`
	}{records, more})
}
