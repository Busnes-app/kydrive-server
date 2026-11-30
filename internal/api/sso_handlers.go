package api

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"golang.org/x/oauth2"
)

func (s *Server) handleKySignOnLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stepUp := q.Get("step_up") == "1"
	browser := s.multi() && !stepUp && q.Get("web") == "1"
	back := signInReturn(q.Get("return"))
	fail := func(status int, message string) {
		if browser {
			http.Redirect(w, r, signInPage(back, true), http.StatusSeeOther)
		} else {
			s.writeError(w, status, message)
		}
	}
	if !s.config.SSO.Enabled {
		fail(http.StatusNotFound, "Sign-on is disabled")
		return
	}
	state := crypto.RandomHex(16)
	if browser {
		if _, err := r.Cookie(s.flowCookie(ssoRecentCookie)); err == nil && q.Get("retry") != "1" {
			fail(http.StatusConflict, "Sign-in already attempted")
			return
		}
		state = browserSSOState + state
	}
	nonce := crypto.RandomHex(16)
	verifier := oauth2.GenerateVerifier()
	if stepUp {
		// A step-up re-proves the signed-in directory account; the callback returns to the page.
		user, _, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			s.writeError(w, http.StatusUnauthorized, "Authentication required")
			return
		}
		if stepUpMethod(user) != "sso" {
			s.writeError(w, http.StatusConflict, "Confirm it's you with your password")
			return
		}
		back := q.Get("return")
		if !localPath(back) {
			back = "/"
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "ky_stepup_" + state,
			Value:    s.stepUpCookie(state, strconv.FormatInt(s.now().Unix(), 10)+"|"+back),
			Path:     "/api/sso/kysignon/callback",
			MaxAge:   300,
			HttpOnly: true,
			Secure:   s.config.Security.CookieSecure,
			SameSite: http.SameSiteLaxMode,
		})
	}

	redirectURI := fmt.Sprintf("%s/api/sso/kysignon/callback", s.config.Server.AppURL)
	var opts []oauth2.AuthCodeOption
	if hint := q.Get("login_hint"); !s.multi() && !stepUp && s.config.SSO.Configured() {
		if useSSO, _ := s.config.SSO.EmailRoute(hint); useSSO {
			w.Header().Set("Referrer-Policy", "no-referrer")
			opts = append(opts, oauth2.SetAuthURLParam("login_hint", hint))
		}
	}
	authURL, err := s.kysignon.BuildAuthURL(r.Context(), redirectURI, state, verifier, nonce, stepUp, opts...)
	if err != nil {
		log.Printf("sso: authorization URL: %v", err)
		fail(http.StatusBadGateway, "Sign-on provider unavailable")
		return
	}

	// Store verifier in short-lived cookie
	http.SetCookie(w, &http.Cookie{
		Name:     s.flowCookie("ky_pkce_") + state,
		Value:    verifier,
		Path:     "/",
		MaxAge:   300,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     s.flowCookie("ky_nonce_") + state,
		Value:    nonce,
		Path:     "/",
		MaxAge:   300,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})

	if browser {
		s.browserSSOCookie(w, ssoRecentCookie, "1", 60)
		s.browserSSOCookie(w, ssoReturnCookie+state, base64.RawURLEncoding.EncodeToString([]byte(back)), 300)
	}
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleKySignOnCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	browser := s.multi() && (strings.HasPrefix(state, browserSSOState) || state == "" && r.Header.Get("Sec-Fetch-Mode") == "navigate")
	back := "/"
	if browser {
		back = s.browserSSOReturn(w, r, state)
	}
	fail := func(status int, message string) {
		if browser {
			http.Redirect(w, r, signInPage(back, true), http.StatusSeeOther)
		} else {
			s.writeError(w, status, message)
		}
	}
	// KY_SSO_ENABLED=false closes sign-in, not just the button; back-channel logout stays open.
	if !s.config.SSO.Enabled {
		fail(http.StatusNotFound, "Sign-on is disabled")
		return
	}
	code := q.Get("code")
	if browser && (code == "" || q.Has("error")) {
		fail(http.StatusBadRequest, "Sign-in was not completed")
		return
	}

	cookie, err := r.Cookie(s.flowCookie("ky_pkce_") + state)
	if err != nil || cookie.Value == "" {
		fail(http.StatusBadRequest, "Invalid or expired SSO state")
		return
	}
	verifier := cookie.Value
	nonceCookie, err := r.Cookie(s.flowCookie("ky_nonce_") + state)
	if err != nil || nonceCookie.Value == "" {
		fail(http.StatusBadRequest, "Invalid or expired SSO nonce")
		return
	}

	redirectURI := fmt.Sprintf("%s/api/sso/kysignon/callback", s.config.Server.AppURL)
	claims, err := s.kysignon.ExchangeCode(r.Context(), code, verifier, redirectURI, nonceCookie.Value)
	if err != nil {
		fail(http.StatusUnauthorized, "SSO verification failed")
		return
	}
	if c, err := r.Cookie("ky_stepup_" + state); err == nil {
		if s.multi() && claims.ExportOnly {
			fail(http.StatusForbidden, "Export-only sign-in cannot step up")
			return
		}
		s.finishSSOStepUp(w, r, state, c.Value, claims)
		return
	}

	// Multi-tenant: ordinary sign-in requires an active org. A verified export-only
	// claim takes the separate admission check below and never provisions an account.
	multi, org := s.multi(), ""
	exportOnly := multi && claims.ExportOnly
	if multi {
		if org = claims.OrgID; org == "" {
			fail(http.StatusForbidden, "User account not provisioned")
			return
		}
		if !exportOnly {
			if active, err := s.orgActive(r.Context(), org); err != nil {
				fail(http.StatusInternalServerError, "Authentication error")
				return
			} else if !active {
				fail(http.StatusForbidden, "Account is inactive")
				return
			}
		}
	}
	user, err := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject)
	if err == nil && !s.inOrg(r, user, org, "sign-in") {
		fail(http.StatusForbidden, "User account not provisioned")
		return
	}
	if errors.Is(err, store.ErrNotFound) && (s.config.SSO.AutoProvision || multi) && !exportOnly {
		user, err = s.store.Users().ApplyDirectoryUser(r.Context(), &store.DirectoryUser{
			Provider: "kysignon", Subject: claims.Subject, Username: claims.PreferredUsername,
			Email: claims.Email, DisplayName: claims.Name, Active: true, OrgID: org,
		})
		if errors.Is(err, store.ErrInvalidUsername) || errors.Is(err, store.ErrAlreadyExists) || errors.Is(err, store.ErrErased) {
			fail(http.StatusForbidden, "User account not provisioned")
			return
		}
		if err != nil {
			log.Printf("sso: auto-provision: %v", err)
			fail(http.StatusInternalServerError, "Failed to provision SSO user")
			return
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		fail(http.StatusForbidden, "User account not provisioned")
		return
	}
	if err != nil {
		fail(http.StatusInternalServerError, "Authentication error")
		return
	}

	var active bool
	if exportOnly {
		active, err = s.store.Drive().ExportPrincipal(r.Context(), user.ID)
	} else {
		active, err = store.ActivePrincipal(r.Context(), s.store, user)
	}
	if err != nil {
		fail(http.StatusInternalServerError, "Authentication error")
		return
	} else if !active {
		fail(403, "Account is inactive")
		return
	}
	if exportOnly {
		_, _, err = s.sessions.IssueExportSession(r.Context(), w, r, user, claims.SessionID, claims.IssuedAt)
	} else {
		_, _, err = s.sessions.IssueSSOSession(r.Context(), w, r, user, claims.SessionID, claims.IssuedAt)
	}
	if errors.Is(err, store.ErrSSOSessionEnded) {
		fail(http.StatusUnauthorized, "SSO session already ended")
		return
	}
	if err != nil {
		fail(http.StatusInternalServerError, "Session creation failed")
		return
	}

	if exportOnly {
		back = "/api/export"
	}
	if browser {
		// Keep the validated path and fragment intact instead of cleaning them together.
		w.Header().Set("Location", back)
		w.WriteHeader(http.StatusFound)
		return
	}
	http.Redirect(w, r, back, http.StatusFound)
}

// inOrg reports whether account u is in org, which a multi-tenant directory asserted at entry.
// A mismatch is audited as tenancy.org_mismatch. Single-tenant (org "") is always true.
func (s *Server) inOrg(r *http.Request, u *store.User, org, entry string) bool {
	if !s.multi() {
		return true
	}
	have, err := s.store.Drive().UserOrg(r.Context(), u.ID)
	if err == nil && have == org && org != "" {
		return true
	}
	s.audit(r.Context(), &store.AuditRecord{UserID: u.ID, Action: "tenancy.org_mismatch", Resource: "user", Details: "entry=" + entry, IPAddress: s.requestIP(r)})
	return false
}

// flowCookie names a sign-in flow cookie host-only (__Host-, as the session cookie is) on a
// secure deployment without a shared cookie domain, so a sibling subdomain cannot plant its own
// PKCE verifier and nonce and sign this browser into the planter's account.
func (s *Server) flowCookie(base string) string {
	if s.config.Security.CookieSecure && s.config.Security.CookieDomain == "" {
		return "__Host-" + base
	}
	return base
}

// localPath reports whether back is a path on this site: no scheme, host, backslash or control
// character (browsers drop tabs and newlines, so "/\t/evil" would read as "//evil").
func localPath(back string) bool {
	u, err := url.Parse(back)
	return err == nil && u.Scheme == "" && u.Host == "" && strings.HasPrefix(back, "/") && !strings.HasPrefix(back, "//") &&
		!strings.ContainsFunc(back, func(r rune) bool { return r == '\\' || r < 0x20 || r == 0x7f })
}

// stepUpCookie carries the step-up start and return path, MACed with the session secret and
// bound to the OAuth state, so the browser cannot edit the start or reuse it for another state;
// finishSSOStepUp refuses a flow older than the cookie's five minutes, so a saved one cannot be replayed.
func (s *Server) stepUpCookie(state, value string) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(value))
	return payload + "." + crypto.ComputeHMACSHA256([]byte("ky-stepup:"+state+"|"+payload), s.config.Security.SessionSecret)
}

// finishSSOStepUp dates the current session's step-up from the KyIdentity auth_time, which
// max_age=0 made fresh. It never signs anyone in: the token must name the session's own account.
func (s *Server) finishSSOStepUp(w http.ResponseWriter, r *http.Request, state, cookie string, claims *sso.IdentityClaims) {
	payload, mac, _ := strings.Cut(cookie, ".")
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	startText, back, found := strings.Cut(string(raw), "|")
	start, perr := strconv.ParseInt(startText, 10, 64)
	if !crypto.VerifyHMACSHA256([]byte("ky-stepup:"+state+"|"+payload), s.config.Security.SessionSecret, mac) || err != nil || !found || perr != nil ||
		s.now().Sub(time.Unix(start, 0)) > 6*time.Minute { // the cookie's 300 s plus a minute of skew
		s.writeError(w, http.StatusBadRequest, "Invalid or expired SSO state")
		return
	}
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, "Sign in again to continue")
		return
	}
	owner, err := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject)
	if err != nil || owner.ID != user.ID || !s.inOrg(r, user, claims.OrgID, "step-up") {
		s.writeError(w, http.StatusForbidden, "That KyIdentity account is not the one signed in here")
		return
	}
	// One minute of clock skew either way; a missing auth_time never passes.
	const skew = time.Minute
	if claims.AuthTime.IsZero() || claims.AuthTime.Before(time.Unix(start, 0).Add(-skew)) || claims.AuthTime.After(s.now().Add(skew)) {
		s.writeError(w, http.StatusForbidden, "KyIdentity did not ask you to sign in again, so this was not confirmed")
		return
	}
	if err := s.store.Sessions().StepUp(r.Context(), sess.TokenHash, claims.AuthTime); err != nil {
		s.writeError(w, http.StatusUnauthorized, "Sign in again to continue")
		return
	}
	s.audit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "auth.step_up", Resource: "session", Details: "method=sso", IPAddress: s.requestIP(r)})
	http.Redirect(w, r, back, http.StatusFound)
}

func (s *Server) handleKySignOnSyncWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}

	// 401 only for authentication, so the sender retries outages (500) but not bad input (400).
	if err := s.kysignon.HandleSyncWebhook(r.Context(), syncauth.FromRequest(r), body); err != nil {
		switch {
		case errors.Is(err, sso.ErrWebhookUnauthorized):
			s.writeError(w, http.StatusUnauthorized, "Invalid webhook signature or timestamp")
		case errors.Is(err, sso.ErrWebhookMalformed):
			s.writeError(w, http.StatusBadRequest, "Malformed webhook payload")
		default:
			log.Printf("sso: directory webhook: %v", err)
			s.writeError(w, http.StatusInternalServerError, "Directory sync failed")
		}
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]bool{"synced": true})
}

// handleKySignOnBackchannelLogout is the OpenID Connect Back-Channel Logout receiver: KySignOn
// POSTs a signed logout_token when a login ends, and every local session of it ends here.
// Not rate-limited: a KyIdentity restore sends a burst, and a 429 spends its few retries.
func (s *Server) handleKySignOnBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	claims, err := s.kysignon.VerifyLogoutToken(r.Context(), r.PostFormValue("logout_token"))
	if err != nil || (s.multi() && claims.OrgID == "") {
		s.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	// A token acts once, spent with the revocation it carries: a replay answers like the first
	// delivery and changes nothing, and a failed revocation leaves it for the retry.
	token := store.LogoutToken{JTI: claims.JTI, Expires: claims.Expires}
	rec := &store.AuditRecord{Action: "auth.sso_backchannel_logout", Resource: "session", IPAddress: s.requestIP(r)}
	fenceUntil := time.Now().Add(store.SSOLogoutFence)
	if claims.SessionID != "" {
		org := ""
		if s.multi() {
			org = claims.OrgID
		}
		var other int
		other, err = s.store.Sessions().EndSSOSession(r.Context(), claims.SessionID, org, fenceUntil, token)
		// A sid is one login of one account, so another org's session is a KyIdentity bug: it
		// is left alone and reported.
		if other > 0 {
			log.Printf("ALERT sso: back-channel logout for sid in org %s also matched %d session(s) elsewhere; left them", claims.OrgID, other)
		}
	} else {
		// iat has whole-second precision: round up so a login from that same second ends too.
		err = s.store.Sessions().EndSSOSubject(r.Context(), "kysignon", claims.Subject, claims.IssuedAt.Add(time.Second), fenceUntil, token)
		if user, lookupErr := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject); err == nil && lookupErr == nil {
			rec.UserID = user.ID
			// A subject is one account in one org, so a mismatch is a KyIdentity bug. The logout
			// still applies: it only takes access away.
			if !s.inOrg(r, user, claims.OrgID, "logout") {
				log.Printf("ALERT sso: back-channel logout for %s names another org", user.ID)
			}
		}
	}
	if errors.Is(err, store.ErrLogoutTokenSpent) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err != nil {
		log.Printf("sso: back-channel logout: %v", err)
		s.writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
	s.audit(r.Context(), rec)
	w.WriteHeader(http.StatusOK)
}
