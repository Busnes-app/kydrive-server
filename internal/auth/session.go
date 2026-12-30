package auth

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Base cookie names. Secure host-only deployments add the __Host- prefix (see cookieName),
// so a sibling subdomain cannot plant them.
const (
	SessionCookieName = "ky_session"
	CSRFCookieName    = "ky_csrf"
	// EndCookieName names a hosted sign-in after it ended, so the page can ask why it did
	// (EndHash). It signs nobody in.
	EndCookieName = "ky_session_end"
	HeaderCSRF    = "X-CSRF-Token"

	// Hosted multi-tenant web session ceilings (single-tenant keeps fixed SessionTTL).
	HostedSessionAbsoluteTTL   = 24 * time.Hour
	HostedSessionIdleTTL       = 8 * time.Hour
	HostedSessionTouchInterval = 5 * time.Minute
	ExportOnlySessionTTL       = time.Hour
)

var ErrPasswordChangeRequired = errors.New("password change required")

var ErrExportOnly = errors.New("export-only session")

// exportRoutes are the only requests an export-only session is accepted for: the export itself, and
// what the page needs to open the person's encrypted files for reading (its key, the list of
// workspaces, and the link of this browser, which then reads what drive.WithExportReads admits).
var exportRoutes = map[string]bool{
	"GET /api/auth/me":                   true,
	"POST /api/auth/logout":              true,
	"GET /api/export":                    true,
	"GET /api/export/workspaces":         true,
	"GET /api/vault/config":              true,
	"POST /api/auth/sso/keyring-binding": true,
	"POST /api/devices/approve":          true,
}

// SignedOut reports whether an Authenticate error means the request has no valid session: no
// cookie, no such session, or one that expired or was refused. Any other error that is not
// Restricted must never read as signed out: the store failing to answer, or a session kept while
// its org is held (store.ErrHeld) or not active (store.ErrOrgNotActive).
func SignedOut(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrSessionExpired)
}

// Restricted reports whether an Authenticate error is a valid session this route refuses:
// export-only, or waiting for a password change.
func Restricted(err error) bool {
	return errors.Is(err, ErrExportOnly) || errors.Is(err, ErrPasswordChangeRequired)
}

type SessionManager struct {
	store  store.Store
	config config.SecurityConfig
	now    func() time.Time
}

func NewSessionManager(st store.Store, cfg config.SecurityConfig) *SessionManager {
	return &SessionManager{
		store:  st,
		config: cfg,
		now:    time.Now,
	}
}

// SetClock replaces the session manager's clock (nil restores time.Now). For tests.
func (sm *SessionManager) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	sm.now = now
}

func (sm *SessionManager) nowTime() time.Time {
	if sm.now != nil {
		return sm.now()
	}
	return time.Now()
}

func (sm *SessionManager) multi() bool {
	return sm.store != nil && sm.store.Drive() != nil && sm.store.Drive().Multi()
}

// IssueSession creates an active session in the database and writes HttpOnly cookie + CSRF token.
// The password was just verified, so the session starts with a general step-up.
func (sm *SessionManager) IssueSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User) (*store.Session, string, error) {
	now := sm.nowTime().UTC()
	return sm.issue(ctx, w, r, user, now, "", now, false)
}

// IssueSSOSession issues a session for an SSO login the provider names by sid and dates
// it by the ID token's issuedAt, so a back-channel logout for that sid or subject ends it.
// It fails with store.ErrSSOSessionEnded when the provider already ended that login.
func (sm *SessionManager) IssueSSOSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, sid string, issuedAt time.Time) (*store.Session, string, error) {
	return sm.issue(ctx, w, r, user, issuedAt.UTC(), sid, time.Time{}, false)
}

// IssueExportSession retains the verified login binding but grants at most one hour to export.
func (sm *SessionManager) IssueExportSession(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, sid string, issuedAt time.Time) (*store.Session, string, error) {
	return sm.issue(ctx, w, r, user, issuedAt.UTC(), sid, time.Time{}, true)
}

func (sm *SessionManager) issue(ctx context.Context, w http.ResponseWriter, r *http.Request, user *store.User, authenticatedAt time.Time, sid string, stepUpAt time.Time, exportOnly bool) (*store.Session, string, error) {
	rawToken := crypto.RandomHex(32)
	tokenHash := crypto.SHA256Hex([]byte(rawToken))

	now := sm.nowTime().UTC()
	ttl := sm.config.SessionTTL
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}

	multi := sm.multi()
	if multi && ttl > HostedSessionAbsoluteTTL {
		ttl = HostedSessionAbsoluteTTL
	}
	if exportOnly && ttl > ExportOnlySessionTTL {
		ttl = ExportOnlySessionTTL
	}

	expiresAt := now.Add(ttl)
	var hardExpiresAt, lastActiveAt time.Time
	cookieExpires := expiresAt
	if multi {
		hardExpiresAt = now.Add(ttl)
		lastActiveAt = now
		idleTTL := HostedSessionIdleTTL
		if idleTTL > ttl {
			idleTTL = ttl
		}
		expiresAt = now.Add(idleTTL)
		cookieExpires = hardExpiresAt
	}

	sess := &store.Session{
		ExportOnly:    exportOnly,
		TokenHash:     tokenHash,
		UserID:        user.ID,
		CreatedAt:     authenticatedAt,
		ExpiresAt:     expiresAt,
		HardExpiresAt: hardExpiresAt,
		LastActiveAt:  lastActiveAt,
		SSOSID:        sid,
		StepUpAt:      stepUpAt,
	}

	if err := sm.store.Sessions().CreateSession(ctx, sess, user.PasswordHash, user.TOTPEnabled); err != nil {
		return nil, "", err
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sm.cookieName(SessionCookieName),
		Value:    rawToken,
		Path:     "/",
		Expires:  cookieExpires,
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
	sm.writeCSRFCookie(w, rawToken, cookieExpires)
	if multi {
		if old := sm.EndHash(r); old != "" { // this sign-in takes the last one's place
			if err := sm.store.Sessions().DropEnd(ctx, old); err != nil {
				log.Printf("note of the last sign-in not deleted: %s", qmark.LogText(err))
			}
		}
		if exportOnly {
			sm.writeEndCookie(w, "", time.Unix(0, 0))
		} else {
			sm.writeEndCookie(w, tokenHash+"."+sm.endMAC(tokenHash), hardExpiresAt.Add(store.KeptKeyTTL))
		}
	}

	return sess, rawToken, nil
}

func (sm *SessionManager) endMAC(tokenHash string) string {
	return crypto.ComputeHMACSHA256([]byte("ky-session-end:"+tokenHash), sm.config.SessionSecret)
}

func (sm *SessionManager) writeEndCookie(w http.ResponseWriter, value string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sm.cookieName(EndCookieName),
		Value:    value,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}

// EndHash is the token hash the end cookie names, for store.Sessions.EndedSession, "" without a genuine one.
func (sm *SessionManager) EndHash(r *http.Request) string {
	cookie, err := r.Cookie(sm.cookieName(EndCookieName))
	if err != nil {
		return ""
	}
	hash, mac, _ := strings.Cut(cookie.Value, ".")
	if !crypto.VerifyHMACSHA256([]byte("ky-session-end:"+hash), sm.config.SessionSecret, mac) {
		return ""
	}
	return hash
}

// AuthenticateRequest reads the session cookie and returns the user. Sessions are cookie-only so
// the CSRF check always applies; Bearer is reserved for drive service tokens.
func (sm *SessionManager) AuthenticateRequest(r *http.Request) (*store.User, *store.Session, error) {
	a, err := sm.Authenticate(r)
	return a.User, a.Session, err
}

// Authenticate is AuthenticateRequest with everything its one statement read, the installer
// administrator answer included. A change committed before the request is always honoured;
// a request already past this read may finish.
func (sm *SessionManager) Authenticate(r *http.Request) (store.Authenticated, error) {
	rawToken := sm.SessionToken(r)
	if rawToken == "" {
		return store.Authenticated{}, store.ErrNotFound
	}

	tokenHash := crypto.SHA256Hex([]byte(rawToken))
	// One statement reads the session, the account and whether it may sign in, so they agree:
	// a password change clears its flag and deletes the sessions in one transaction.
	a, err := sm.store.Sessions().Authenticate(r.Context(), tokenHash)
	if err != nil {
		return store.Authenticated{}, err
	}
	sess, user := a.Session, a.User

	multi := sm.multi()
	now := sm.nowTime().UTC()
	var hard, lastActive time.Time
	if multi {
		hard = sess.HardExpiresAt
		if hard.IsZero() {
			capTTL := HostedSessionAbsoluteTTL
			if sess.ExportOnly {
				capTTL = ExportOnlySessionTTL
			}
			hard = sess.CreatedAt.UTC().Add(capTTL)
			if sess.ExpiresAt.Before(hard) {
				hard = sess.ExpiresAt
			}
		}
		lastActive = sess.LastActiveAt
		if lastActive.IsZero() {
			lastActive = sess.CreatedAt.UTC()
		}
		if !now.Before(hard) || !now.Before(lastActive.Add(HostedSessionIdleTTL)) {
			end := lastActive.Add(HostedSessionIdleTTL)
			if hard.Before(end) {
				end = hard
			}
			if err := sm.store.Sessions().ExpireSession(r.Context(), tokenHash, end); err != nil {
				log.Printf("expired hosted session not deleted: %s", qmark.LogText(err))
			}
			return store.Authenticated{}, store.ErrSessionExpired
		}
		sess.HardExpiresAt = hard
	}

	// A bar is the cell's state or the org's, not the person's: the session stays, and the
	// request is refused with it below, once its use is recorded. Only an answer about the person
	// ends a session as inactive.
	if !a.Active && a.Bar == drive.NotBarred {
		if err := sm.store.Sessions().DeleteSession(r.Context(), tokenHash); err != nil {
			log.Printf("session of inactive account not deleted: %s", qmark.LogText(err))
		}
		return store.Authenticated{}, store.ErrNotFound
	}

	if sess.ExportOnly && !exportRoutes[r.Method+" "+r.URL.Path] {
		return store.Authenticated{}, ErrExportOnly
	}

	// A restricted session never authorizes product operations or private settings.
	if user.MustChangePassword && !((r.Method == http.MethodGet && r.URL.Path == "/api/auth/me") || (r.Method == http.MethodPost && (r.URL.Path == "/api/auth/change-password" || r.URL.Path == "/api/auth/logout"))) {
		return store.Authenticated{}, ErrPasswordChangeRequired
	}

	if multi && (sess.LastActiveAt.IsZero() || now.Sub(lastActive) >= HostedSessionTouchInterval) {
		nextExpires := now.Add(HostedSessionIdleTTL)
		if nextExpires.After(hard) {
			nextExpires = hard
		}
		if err := sm.store.Sessions().TouchSession(r.Context(), tokenHash, now, nextExpires, hard); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return store.Authenticated{}, store.ErrNotFound
			}
			// The session was already checked above; the touch only extends its life, so the request goes on.
			log.Printf("session touch failed: %s", qmark.LogText(err))
		} else {
			sess.LastActiveAt = now
			sess.ExpiresAt = nextExpires
			sess.HardExpiresAt = hard
		}
	}
	// A barred session that keeps asking is in use: the idle limit never ends it for the bar.
	if !a.Active {
		return store.Authenticated{}, a.Bar.Or(store.ErrNotFound)
	}
	return a, nil
}

func (sm *SessionManager) cookieExpires(sess *store.Session) time.Time {
	if sm.multi() {
		if !sess.HardExpiresAt.IsZero() {
			return sess.HardExpiresAt
		}
		capTTL := HostedSessionAbsoluteTTL
		if sess.ExportOnly {
			capTTL = ExportOnlySessionTTL
		}
		capAt := sm.nowTime().UTC().Add(capTTL)
		if sess.ExpiresAt.Before(capAt) {
			return sess.ExpiresAt
		}
		return capAt
	}
	return sess.ExpiresAt
}

func (sm *SessionManager) cookieName(base string) string {
	if sm.config.CookieSecure && sm.config.CookieDomain == "" {
		return "__Host-" + base
	}
	return base
}

// SessionToken is the raw session token the request presents, or "".
func (sm *SessionManager) SessionToken(r *http.Request) string {
	if cookie, err := r.Cookie(sm.cookieName(SessionCookieName)); err == nil {
		return cookie.Value
	}
	return ""
}

// CSRFToken is derived from the session token, so only the session's own page can know it.
func (sm *SessionManager) CSRFToken(rawSession string) string {
	return crypto.ComputeHMACSHA256([]byte("ky-csrf:"+rawSession), sm.config.SessionSecret)
}

// ValidateCSRF compares the header with the token recomputed from the session cookie. The CSRF
// cookie only carries the value to the SPA; a planted one proves nothing.
func (sm *SessionManager) ValidateCSRF(r *http.Request) bool {
	raw, header := sm.SessionToken(r), r.Header.Get(HeaderCSRF)
	return raw != "" && header != "" && crypto.VerifyHMACSHA256([]byte("ky-csrf:"+raw), sm.config.SessionSecret, header)
}

// RefreshCSRF rewrites the CSRF cookie for the presented session (lost or pre-upgrade cookie).
func (sm *SessionManager) RefreshCSRF(w http.ResponseWriter, r *http.Request, sess *store.Session) {
	sm.writeCSRFCookie(w, sm.SessionToken(r), sm.cookieExpires(sess))
}

func (sm *SessionManager) writeCSRFCookie(w http.ResponseWriter, rawSession string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sm.cookieName(CSRFCookieName),
		Value:    sm.CSRFToken(rawSession),
		Path:     "/",
		Expires:  expires,
		HttpOnly: false, // read by the SPA into the X-CSRF-Token header
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})
}

// RevokeSession ends the active session and clears the browser cookies.
func (sm *SessionManager) RevokeSession(ctx context.Context, w http.ResponseWriter, r *http.Request) error {
	hash := sm.EndHash(r) // the sign-in ran out just before
	if raw := sm.SessionToken(r); raw != "" {
		hash = crypto.SHA256Hex([]byte(raw))
	}
	if hash != "" {
		// A session that could not be ended keeps its cookies, so a retry really ends it.
		if err := sm.store.Sessions().EndSession(ctx, hash); err != nil {
			return err
		}
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sm.cookieName(SessionCookieName),
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})

	if sm.multi() {
		sm.writeEndCookie(w, "", time.Unix(0, 0))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sm.cookieName(CSRFCookieName),
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		HttpOnly: false,
		Secure:   sm.config.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Domain:   sm.config.CookieDomain,
	})

	return nil
}
