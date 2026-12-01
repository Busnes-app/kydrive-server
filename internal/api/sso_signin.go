package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"
)

const (
	browserSSOState = "web-"
	ssoRecentCookie = "ky_sso_recent"
	ssoReturnCookie = "ky_sso_return_"
)

func (s *Server) handleSignInRoute(w http.ResponseWriter, r *http.Request) {
	if s.multi() || !s.config.SSO.Configured() {
		s.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	if !s.allowAttempt("sso-route:"+s.requestIP(r), 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a minute.")
		return
	}
	var in struct{ Email string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil {
		s.writeError(w, http.StatusBadRequest, "Enter an email address")
		return
	}
	useSSO, valid := s.config.SSO.EmailRoute(strings.TrimSpace(in.Email))
	if !valid {
		s.writeError(w, http.StatusBadRequest, "Enter an email address")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"sso": useSSO})
}

func signInReturn(back string) string {
	if len(back) > 2048 || !localPath(back) {
		return "/"
	}
	u, _ := url.Parse(back)
	// Do not turn a successful sign-in into a second credential request.
	clean := path.Clean(u.Path)
	if strings.HasPrefix(u.Path, "//") || strings.ContainsRune(u.Path, '\\') || strings.ContainsFunc(u.Path, unicode.IsControl) ||
		clean == "/api" || strings.HasPrefix(clean, "/api/") || clean == "/login" {
		return "/"
	}
	return u.String()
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
