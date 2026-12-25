package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Keyring sign-in (KyIdentity docs/KEYRING.md, "Cross-origin OIDC key handoff"). The browser
// holds the X-Wing seed; this server sees only the public key, a single-use binding of the
// handoff's coordinates, and KyIdentity's verdict on whether the key was delivered. It never
// sees the sealed subkey: #kh= stays in the browser.
const (
	keyringCookie = "ky_kpk_"
	// keyringFlowTTL is KyIdentity's handoff interaction TTL: the flow cookies outlive the
	// default five minutes so an unlock on the handoff page does not expire the sign-in.
	keyringFlowTTL = 10 * time.Minute
)

// keyringCookieValue binds the browser's keyring_pk to the OAuth state.
func (s *Server) keyringCookieValue(state, pk string) string {
	return pk + "." + crypto.ComputeHMACSHA256([]byte("ky-keyring-pk:"+state+"|"+pk), s.config.Security.SessionSecret)
}

// keyringCookiePK returns the keyring_pk a flow cookie carries, or "" when it fails its check.
func (s *Server) keyringCookiePK(state, value string) string {
	pk, mac, _ := strings.Cut(value, ".")
	if keyringhandoff.ValidatePublicKey(pk) != nil || !crypto.VerifyHMACSHA256([]byte("ky-keyring-pk:"+state+"|"+pk), s.config.Security.SessionSecret, mac) {
		return ""
	}
	return pk
}

// keyringReturn accepts only a same-origin relative path without a fragment: the handoff's
// #kh= follows a fragment-free Location, so anything that can leave the origin would hand the
// key to another site.
func keyringReturn(back string) bool {
	return back != "" && strings.HasPrefix(back, "/") && !strings.HasPrefix(back, "//") &&
		!strings.ContainsAny(back, "\\#\x7f") && !strings.ContainsFunc(back, func(r rune) bool { return r < 32 }) &&
		signInReturn(back) == back
}

// handleKeyringStart is the only way to begin a keyring sign-in: the public key is POSTed, so it
// never appears in a request line, and the authorize URL comes back for the SPA to check.
func (s *Server) handleKeyringStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.multi() || !s.config.SSO.Enabled {
		s.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	if !s.allowSSOStart(r, "keyring-start") {
		s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a minute.")
		return
	}
	var in struct {
		KeyringPK string `json:"keyring_pk"`
		Return    string `json:"return"`
		Retry     bool   `json:"retry"`
	}
	if decodeDrive(r, &in) != nil || keyringhandoff.ValidatePublicKey(in.KeyringPK) != nil || !keyringReturn(in.Return) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
		return
	}
	s.startKySignOn(w, r, ssoStart{browser: true, json: true, retry: in.Retry, back: in.Return, keyringPK: in.KeyringPK})
}

// recordKeyringBinding stores what the SPA needs to open #kh=, on the new session, for one
// claim within keyringhandoff.BindingTTL. The coordinates are ours and KyIdentity's, never URL
// parameters the browser could alter. A failure leaves the app locked, not unprotected.
func (s *Server) recordKeyringBinding(r *http.Request, sess *store.Session, user *store.User, claims *sso.IdentityClaims, keyringPK, code, nonce, redirectURI string) {
	// Staff administrators bypass the handoff and run without E2EE surfaces.
	expected := claims.Keyring != nil && user.Role != "admin"
	delivered := expected && claims.Keyring.Delivered
	raw, err := json.Marshal(keyringhandoff.Binding{
		HandoffExpected: expected, Issuer: claims.Issuer, OrgID: claims.OrgID, UserID: claims.Subject,
		ClientID: s.config.SSO.KySignOnClientID, RedirectURI: redirectURI, Code: code, Nonce: nonce, KeyringPK: keyringPK,
	})
	if err == nil && sess != nil {
		err = s.store.Sessions().SetKeyringBinding(r.Context(), sess.TokenHash, string(raw), delivered, s.now().Add(keyringhandoff.BindingTTL))
	}
	if err != nil {
		log.Printf("sso: keyring binding not recorded: %s", qmark.LogText(err))
	}
}

// handleKeyringBinding hands the SPA its single-use binding. A delivered one also opens the
// session's approve-only window (store.KeyringApproveWindow).
func (s *Server) handleKeyringBinding(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
	if sess == nil {
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !s.allowAttempt("keyring-binding:"+sess.TokenHash, 10, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, http.StatusTooManyRequests, "Too many attempts")
		return
	}
	raw, err := s.store.Sessions().ClaimKeyringBinding(r.Context(), sess.TokenHash, s.now())
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "No keyring binding")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Keyring binding unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, raw)
}

// exportLinks bounds the browser links one person's export-only sign-ins ask for in a minute.
const exportLinks = 10

// requireStepUpOrKeyring is requireStepUp for the approval of a browser link: a session whose
// keyring sign-in KyIdentity vouched for ("delivered") may link one vault browser within the
// approve-only window without step-up. Computers and other credentials, and every other
// step-up route, keep the normal check.
func (s *Server) requireStepUpOrKeyring(h http.HandlerFunc) http.HandlerFunc {
	strict := s.requireStepUpFor(stepUpApprove, h)
	return func(w http.ResponseWriter, r *http.Request) {
		sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
		// An export-only sign-in cannot step up. What it links (handleApproveDevice: a browser) only
		// reads what its own GET /api/export does not cover, and ends with it.
		if sess != nil && sess.ExportOnly {
			if !s.allowAttempt("export-link:"+sess.UserID, exportLinks, time.Minute) {
				w.Header().Set("Retry-After", "60")
				s.writeError(w, http.StatusTooManyRequests, "Too many attempts")
				return
			}
			rec := &statusRecorder{ResponseWriter: w}
			h(rec, r)
			if rec.status < 400 {
				s.audit(r.Context(), &store.AuditRecord{UserID: sess.UserID, Action: "device.approve_export", Resource: "session"})
			}
			return
		}
		if sess != nil && !s.stepUpFresh(sess, stepUpApprove) {
			if until := s.spendKeyringApprove(r, sess); until != 0 {
				s.audit(r.Context(), &store.AuditRecord{UserID: sess.UserID, Action: "device.approve_keyring", Resource: "session"})
				rec := &statusRecorder{ResponseWriter: w}
				h(rec, r)
				// A refused or failed approval linked nothing, so it must not use up the one window.
				if rec.status >= 400 {
					_ = s.store.Sessions().RefundKeyringApprove(r.Context(), sess.TokenHash, until, s.now())
				}
				return
			}
		}
		strict(w, r)
	}
}

// spendKeyringApprove consumes the window only for a request that names the vault-browser platform.
func (s *Server) spendKeyringApprove(r *http.Request, sess *store.Session) int64 {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 64<<10))
	r.Body = io.NopCloser(bytes.NewReader(body))
	var in struct {
		Platform string `json:"platform"`
	}
	if err != nil || json.Unmarshal(body, &in) != nil || in.Platform != drive.VaultBrowserPlatform {
		return 0
	}
	until, err := s.store.Sessions().SpendKeyringApprove(r.Context(), sess.TokenHash, s.now())
	if err != nil {
		return 0
	}
	return until
}

// statusRecorder remembers the status a handler wrote (200 when it wrote only a body).
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
