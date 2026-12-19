package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/mail"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
)

const (
	browserSSOState = "web-"
	ssoRecentCookie = "__Host-ky_sso_recent"
	ssoReturnCookie = "ky_sso_return_"
)

func (s *Server) handleSignInRoute(w http.ResponseWriter, r *http.Request) {
	if s.multi() || !s.config.SSO.Configured() {
		s.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	if !s.allowAttempt("sso-route:"+s.limiterAddr(r), 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a minute.")
		return
	}
	var in struct{ Email string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil {
		s.writeError(w, http.StatusBadRequest, "Enter an email address")
		return
	}
	email := strings.TrimSpace(in.Email)
	if addr, err := mail.ParseAddress(email); err != nil || addr.Address != email || strings.ContainsAny(email, "\r\n") {
		s.writeError(w, http.StatusBadRequest, "Enter an email address")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"sso": ssoroute.Decide(email, s.signInDomains(r.Context())) == ssoroute.SSO})
}

var nonPathSlash = strings.NewReplacer("%2f", "%2e", "%2F", "%2E")

func signInReturn(back string) string {
	checked := back
	if i := strings.IndexAny(back, "?#"); i >= 0 {
		// Existing deep links use escaped slashes in query values, not in the path.
		checked = back[:i] + nonPathSlash.Replace(back[i:])
	}
	if _, ok := ssoroute.SafeReturnPath(checked); !ok {
		return "/"
	}
	u, err := url.Parse(back)
	if err != nil {
		return "/"
	}
	clean := path.Clean(u.Path)
	if clean == "/api" || strings.HasPrefix(clean, "/api/") || clean == "/login" {
		return "/"
	}
	return back
}

func writeSSOLoopCookie(w http.ResponseWriter, marker string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: ssoRecentCookie, Value: marker, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
}

func signInPage(back string, failed bool) string {
	q := url.Values{"return": {signInReturn(back)}}
	if failed {
		q.Set("sso_failed", "1")
	}
	return "/login?" + q.Encode()
}

func (s *Server) browserSSOCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: s.flowCookie(name), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.config.Security.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) browserSSOReturn(w http.ResponseWriter, r *http.Request, state string) string {
	if c, err := r.Cookie(s.flowCookie(ssoReturnCookie) + state); err == nil {
		s.browserSSOCookie(w, ssoReturnCookie+state, "", -1)
		if decoded, err := base64.RawURLEncoding.DecodeString(c.Value); err == nil {
			return signInReturn(string(decoded))
		}
	}
	return "/"
}
