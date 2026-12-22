package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// stepUpWindow is how long a re-proof of identity stays usable.
const stepUpWindow = 5 * time.Minute

// Two actions take a step-up of their own, proved for that action alone and spent by it: a
// wipe (per device) and the approval of a linked device, which can enrol a first vault key.
// Every other guarded route takes the general step-up, action "", good for stepUpWindow.
const (
	stepUpApprove = "approve"
	wipePrefix    = "wipe:"

	hostedStepUpError = "Password step-up is not available on a hosted deployment; confirm with KyIdentity and a second factor"
)

func stepUpWipe(deviceID string) string { return wipePrefix + deviceID }

// validStepUpAction accepts the general step-up or one of the two bound actions.
// Device IDs allow only ASCII identifier characters so an action cannot split the
// "|"-delimited step-up cookie or inject spaces into audit details.
func validStepUpAction(a string) bool {
	if a == "" || a == stepUpApprove {
		return true
	}
	id, wipe := strings.CutPrefix(a, wipePrefix)
	if !wipe || id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type sessionKey struct{}

// stepUpMethod is how this account re-proves itself: its local password, or a fresh KyIdentity sign-in.
func stepUpMethod(u *store.User) string {
	if u.SSOProvider == "local" && u.PasswordHash != "" {
		return "password"
	}
	return "sso"
}

// stepUpFresh reports whether sess holds an unspent, unexpired step-up for action: the general
// one for "", otherwise the one proved for that action.
func (s *Server) stepUpFresh(sess *store.Session, action string) bool {
	at := sess.StepUpAt
	if action != "" {
		if sess.StepUpAction != action {
			return false
		}
		at = sess.BoundStepUpAt
	}
	return !at.IsZero() && s.now().Sub(at) <= stepUpWindow
}

// requireStepUp guards creation of credentials that outlive the session (service tokens,
// guest links, backup keys): the session must have re-proved its user within stepUpWindow.
// Bearer callers have no session and are refused the same way.
func (s *Server) requireStepUp(h http.HandlerFunc) http.HandlerFunc {
	return s.requireStepUpFor("", h)
}

// requireStepUpFor is requireStepUp for one bound action, whose proof the request spends.
func (s *Server) requireStepUpFor(action string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.stepUpOK(w, r, action) {
			h(w, r)
		}
	}
}

// takeStepUp checks the session's step-up for action and, for a bound action, spends it.
func (s *Server) takeStepUp(r *http.Request, action string) bool {
	sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
	if sess == nil || !s.stepUpFresh(sess, action) {
		return false
	}
	if action == "" {
		return true
	}
	ok, err := s.store.Sessions().SpendStepUp(r.Context(), sess.TokenHash, action, s.now().Add(-stepUpWindow))
	return err == nil && ok
}

// stepUpOK is requireStepUp's check for a handler that needs it only on some requests; it
// writes the step_up_required answer when it returns false.
func (s *Server) stepUpOK(w http.ResponseWriter, r *http.Request, action string) bool {
	if s.takeStepUp(r, action) {
		return true
	}
	method := stepUpMethod(s.driveUser(r))
	if s.multi() && method == "password" {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": hostedStepUpError, "code": "step_up_mfa_required"})
		return false
	}
	s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Confirm it's you to continue", "code": "step_up_required", "method": method, "action": action})
	return false
}

// handleStepUp re-proves a local account by its password, under the login limits.
func (s *Server) handleStepUp(w http.ResponseWriter, r *http.Request) {
	user := s.driveUser(r)
	sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
	if sess == nil {
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if stepUpMethod(user) != "password" {
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "Confirm it's you with KyIdentity", "code": "step_up_sso"})
		return
	}
	// Hosted step-ups require a second factor from KyIdentity; Drive has no local MFA, so
	// local break-glass accounts cannot step up (and cannot approve devices or confirm wipes).
	if s.multi() {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": hostedStepUpError, "code": "step_up_mfa_required"})
		return
	}
	var in struct {
		Password   string `json:"password"`
		Action     string `json:"action"`
		ProofToken string `json:"proof_token"`
	}
	if decodeDrive(r, &in) != nil || in.Password == "" || !validStepUpAction(in.Action) {
		s.writeError(w, http.StatusBadRequest, "Password is required")
		return
	}
	if !s.allowPerIP(r, "login", 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many attempts. Wait a few minutes and try again.")
		return
	}
	switch s.allowGuess(r, user.Username, in.ProofToken) {
	case guessNeedsProof:
		s.writeProofRequired(w)
		return
	case guessRefused:
		s.writeError(w, http.StatusTooManyRequests, "Too many attempts. Wait a few minutes and try again.")
		return
	}
	if ok, err := password.Verify(in.Password, user.PasswordHash); err != nil || !ok {
		s.writeError(w, http.StatusForbidden, "Incorrect password")
		return
	}
	s.rightGuess(r, user.Username)
	if err := s.store.Sessions().StepUp(r.Context(), sess.TokenHash, s.now(), in.Action); errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	} else if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.audit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "auth.step_up", Resource: "session", Details: "method=password action=" + in.Action})
	s.writeJSON(w, http.StatusOK, map[string]bool{"confirmed": true})
}
