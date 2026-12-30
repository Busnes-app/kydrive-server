package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kydrive-server/internal/appversion"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

type LoginRequest struct {
	Username     string `json:"username"`
	Password     string `json:"password"`
	CaptchaToken string `json:"captcha_token,omitempty"`
}

// passwordRoute is a route that takes a password. A multi-tenant server signs people in through
// KyIdentity only, so ServeHTTP answers each as if it did not exist, whatever the request.
type passwordRoute http.HandlerFunc

func (h passwordRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) { h(w, r) }

func isPasswordRoute(h http.Handler) bool {
	_, ok := h.(passwordRoute)
	return ok
}

// dummyHash is verified for unknown accounts so their timing matches a real one.
var dummyHash = sync.OnceValue(func() string {
	h, err := password.Hash(crypto.RandomHex(16))
	if err != nil {
		panic(err)
	}
	return h
})

func (s *Server) handlePoWChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	challenge, err := auth.GeneratePoWChallenge(s.config.Captcha.DifficultyPoW, s.config.Security.SessionSecret)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to generate PoW challenge")
		return
	}

	s.writeJSON(w, http.StatusOK, challenge)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !s.allowPerIP(r, "login", 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many login attempts")
		return
	}

	var req LoginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		s.writeError(w, http.StatusBadRequest, "Username and password are required")
		return
	}

	// Verify PoW CAPTCHA if enabled
	if s.config.Captcha.Provider == "pow" {
		if req.CaptchaToken == "" || !s.powSpent.Verify(req.CaptchaToken, s.config.Security.SessionSecret) {
			s.writeError(w, http.StatusForbidden, "Security check failed. Please complete the CAPTCHA puzzle.")
			return
		}
	}

	// An exhausted client window looks like a wrong password, and only to that client.
	if !s.allowGuess(r, req.Username) {
		s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}

	// Unknown, inactive and wrong-password logins cost the same hash and get the same answer;
	// status, and a hold of the cell, are revealed only to a caller who proved the password.
	user, err := s.store.Users().GetUserByUsername(r.Context(), req.Username)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.refundGuess(r, req.Username) // not a guess
		s.writeError(w, http.StatusInternalServerError, "Authentication error")
		return
	}
	hash := dummyHash()
	if user != nil && user.PasswordHash != "" {
		hash = user.PasswordHash
	}
	ok, verr := password.Verify(req.Password, hash)
	if user == nil || user.PasswordHash == "" || verr != nil || !ok {
		s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	}
	switch err := store.Standing(r.Context(), s.store, user, store.Member); {
	case errors.Is(err, drive.ErrDenied):
		s.writeError(w, http.StatusUnauthorized, "Invalid credentials")
		return
	case errors.Is(err, store.ErrHeld), errors.Is(err, store.ErrOrgNotActive):
		s.refundGuess(r, req.Username) // the password was right: retrying is not guessing
		s.writeUnavailable(w, err)
		return
	case err != nil:
		s.refundGuess(r, req.Username) // not a guess
		s.writeError(w, http.StatusInternalServerError, "Authentication error")
		return
	}
	s.rightGuess(r, req.Username) // the account windows count guesses, not sign-ins

	// Issue active session
	_, _, err = s.sessions.IssueSession(r.Context(), w, r, user)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to issue session")
		return
	}

	s.audit(r.Context(), &store.AuditRecord{
		UserID:   user.ID,
		Action:   "auth.login",
		Resource: "session",
	})

	s.writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"user":          user,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if err := s.sessions.RevokeSession(r.Context(), w, r); err != nil {
		// Sign-out did not finish, so the cookies stay and the page says so. The session may be
		// gone already while its grants were not yet revoked; a retry ends whatever is left.
		s.writeUnavailable(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"logged_out": true})
}

// sessionEndLimit is how often a minute one browser may ask why its last sign-in ended.
const sessionEndLimit = 60

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil && !auth.SignedOut(err) {
		// An outage is not a sign-out: the page keeps its session and tries again.
		s.writeUnavailable(w, err)
		return
	}
	if err != nil {
		out := map[string]any{"authenticated": false}
		// Why the last sign-in of this browser ended, if that lets it keep its keyring key, and until
		// when. Without this the page forgets the key.
		if hash := s.sessions.EndHash(r); s.multi() && hash != "" {
			if !s.allowLocal("session-end:"+hash, sessionEndLimit, time.Minute) { // no answer, so no sign-out
				s.writeError(w, http.StatusTooManyRequests, "Too many attempts")
				return
			}
			reason, at, err := s.store.Sessions().EndedSession(r.Context(), hash)
			if err == nil {
				out["ended"], out["key_until"] = reason, at.Add(store.KeptKeyTTL).Format(time.RFC3339)
			} else if !errors.Is(err, store.ErrNotFound) {
				s.writeUnavailable(w, err)
				return
			}
		}
		s.writeJSON(w, http.StatusOK, out)
		return
	}
	s.sessions.RefreshCSRF(w, r, sess)
	newTab, err := s.store.Users().OpenInNewTab(r.Context(), user.ID)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}

	out := map[string]any{
		"authenticated":   true,
		"user":            user,
		"open_in_new_tab": newTab,
		"version":         appversion.String(),
	}
	if sess.ExportOnly {
		out["export_only"] = true
		until, err := s.store.Drive().ExportUntil(r.Context(), user.ID)
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		if !until.IsZero() {
			out["export_until"] = until.Format(time.RFC3339)
		}
	}
	// The browser caches the keyring key for exactly this [issuer, org_id, user_id, client_id].
	if s.multi() && user.SSOSubject != "" {
		// UserOrg answers "" for a user without an org, so an error is the store failing: a
		// session without its keyring scope would send the page to the passphrase flow.
		org, err := s.store.Drive().UserOrg(r.Context(), user.ID)
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		if org != "" {
			out["keyring_scope"] = []string{strings.TrimRight(s.config.SSO.KySignOnIssuer, "/"), org, user.SSOSubject, s.config.SSO.KySignOnClientID}
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleSetPreferences stores the signed-in user's own display preferences.
func (s *Server) handleSetPreferences(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OpenInNewTab *bool `json:"open_in_new_tab"`
	}
	if decodeDrive(r, &in) != nil || in.OpenInNewTab == nil {
		s.writeError(w, http.StatusBadRequest, "Invalid preferences")
		return
	}
	if err := s.store.Users().SetOpenInNewTab(r.Context(), s.driveUser(r).ID, *in.OpenInNewTab); err != nil {
		s.writeError(w, http.StatusInternalServerError, "Failed to save preferences")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"open_in_new_tab": *in.OpenInNewTab})
}
