package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"golang.org/x/oauth2"
)

func (s *Server) handleKySignOnLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stepUp := q.Get("step_up") == "1"
	// keyring_pk starts only by POST (handleKeyringStart), so it never reaches an access log.
	if q.Has("keyring_pk") {
		s.writeError(w, http.StatusBadRequest, "keyring_pk must be sent by POST")
		return
	}
	s.startKySignOn(w, r, ssoStart{
		stepUp: stepUp, action: q.Get("action"), browser: s.multi() && !stepUp && q.Get("web") == "1", back: signInReturn(q.Get("return")),
		retry: q.Get("retry") == "1", failed: q.Get("sso_failed") == "1", hint: q.Get("login_hint"),
	})
}

// ssoStart is one sign-in start. keyringPK is set only by the POST start; json answers
// {"url"} instead of redirecting.
type ssoStart struct {
	stepUp, browser, retry, failed, json bool
	back, hint, keyringPK, action        string
}

func (s *Server) startKySignOn(w http.ResponseWriter, r *http.Request, o ssoStart) {
	stepUp, browser, back := o.stepUp, o.browser, o.back
	fail := func(status int, message string) {
		if browser && !o.json {
			http.Redirect(w, r, signInPage(back, true), http.StatusSeeOther)
		} else {
			s.writeError(w, status, message)
		}
	}
	if !s.config.SSO.Enabled {
		fail(http.StatusNotFound, "Sign-on is disabled")
		return
	}
	ttl := 300
	if o.keyringPK != "" {
		ttl = int(keyringFlowTTL / time.Second)
	}
	state := crypto.RandomHex(16)
	var loopMarker string
	if browser {
		mac := hmac.New(sha256.New, []byte(s.config.Security.SessionSecret))
		_, _ = mac.Write([]byte("kydrive:sso-loop:v1"))
		key, now := mac.Sum(nil), s.now()
		var marker string
		if c, err := r.Cookie(ssoRecentCookie); err == nil {
			marker = c.Value
		}
		if !o.retry && !ssoroute.ShouldAutoRedirect(key, marker, now, o.failed) {
			fail(http.StatusConflict, "Sign-in already attempted")
			return
		}
		loopMarker, _ = ssoroute.NewLoopMarker(key, now)
		state = browserSSOState + state
	}
	nonce := crypto.RandomHex(16)
	verifier := oauth2.GenerateVerifier()
	if stepUp {
		// A step-up re-proves the signed-in directory account; the callback returns to the page.
		user, _, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			s.writeAuthFailure(w, err)
			return
		}
		if stepUpMethod(user) != "sso" {
			if s.multi() {
				s.writeJSON(w, http.StatusForbidden, map[string]string{"error": hostedStepUpError, "code": "step_up_mfa_required"})
				return
			}
			s.writeError(w, http.StatusConflict, "Confirm it's you with your password")
			return
		}
		if !validStepUpAction(o.action) {
			s.writeError(w, http.StatusBadRequest, "Unknown step-up action")
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "ky_stepup_" + state,
			Value:    s.stepUpCookie(state, strconv.FormatInt(s.now().Unix(), 10)+"|"+o.action+"|"+back),
			Path:     "/api/sso/kysignon/callback",
			MaxAge:   300,
			HttpOnly: true,
			Secure:   s.config.Security.CookieSecure,
			SameSite: http.SameSiteLaxMode,
		})
	}

	redirectURI := fmt.Sprintf("%s/api/sso/kysignon/callback", s.config.Server.AppURL)
	authURL, err := s.kysignon.BuildAuthURL(r.Context(), redirectURI, state, verifier, nonce, stepUp, s.multi())
	if err == nil && o.keyringPK != "" {
		authURL, err = keyringhandoff.WithKeyringPK(authURL, o.keyringPK)
	}
	if err != nil {
		log.Printf("sso: authorization URL: %s", qmark.LogText(err))
		fail(http.StatusBadGateway, "Sign-on provider unavailable")
		return
	}
	if hint := o.hint; hint != "" && !s.multi() && !stepUp && s.config.SSO.Configured() &&
		ssoroute.Decide(hint, s.signInDomains(r.Context())) == ssoroute.SSO {
		if withHint, err := ssoroute.WithLoginHint(authURL, hint); err == nil {
			w.Header().Set("Referrer-Policy", "no-referrer")
			authURL = withHint
		}
	}

	// Store verifier in short-lived cookie
	http.SetCookie(w, &http.Cookie{
		Name:     s.flowCookie("ky_pkce_") + state,
		Value:    verifier,
		Path:     "/",
		MaxAge:   ttl,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     s.flowCookie("ky_nonce_") + state,
		Value:    nonce,
		Path:     "/",
		MaxAge:   ttl,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	if o.keyringPK != "" {
		s.browserSSOCookie(w, keyringCookie+state, s.keyringCookieValue(state, o.keyringPK), ttl)
	}

	if browser {
		writeSSOLoopCookie(w, loopMarker, int(ssoroute.LoopWindow/time.Second))
		s.browserSSOCookie(w, ssoReturnCookie+state, base64.RawURLEncoding.EncodeToString([]byte(back)), ttl)
	}
	if o.json {
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, map[string]string{"url": authURL})
		return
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
		switch {
		case browser:
			http.Redirect(w, r, signInPage(back, true), http.StatusSeeOther)
		case status == http.StatusServiceUnavailable:
			s.writeUnavailable(w, store.ErrHeld) // with Retry-After
		default:
			s.writeError(w, status, message)
		}
	}
	// refused answers a standing read of the org or the account that did not pass.
	refused := func(err error) {
		switch {
		case errors.Is(err, store.ErrHeld):
			fail(http.StatusServiceUnavailable, "KyDrive is temporarily unavailable; try again")
		case errors.Is(err, store.ErrOrgNotActive) && !browser:
			s.writeUnavailable(w, err) // 403 with its code
		case errors.Is(err, store.ErrOrgNotActive), errors.Is(err, drive.ErrDenied):
			fail(http.StatusForbidden, "Account is inactive")
		default:
			fail(http.StatusInternalServerError, "Authentication error")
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

	keyringPK := ""
	if c, err := r.Cookie(s.flowCookie(keyringCookie) + state); err == nil {
		s.browserSSOCookie(w, keyringCookie+state, "", -1)
		if keyringPK = s.keyringCookiePK(state, c.Value); keyringPK == "" {
			fail(http.StatusBadRequest, "Invalid or expired SSO state")
			return
		}
	}

	redirectURI := fmt.Sprintf("%s/api/sso/kysignon/callback", s.config.Server.AppURL)
	claims, err := s.kysignon.ExchangeCode(r.Context(), code, verifier, redirectURI, nonceCookie.Value)
	if err != nil {
		fail(http.StatusUnauthorized, "SSO verification failed")
		return
	}
	// The SPA checks the binding's issuer against the configured one, so a different iss is refused here.
	if keyringPK != "" && (!s.multi() || claims.Issuer != strings.TrimRight(s.config.SSO.KySignOnIssuer, "/") ||
		claims.Keyring != nil && claims.Keyring.OrgID != claims.OrgID) {
		fail(http.StatusForbidden, "Keyring claim refused")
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
			// Served and held in one read: a hold that ends meanwhile is never "inactive".
			if err := s.orgStanding(r.Context(), org); err != nil {
				refused(err)
				return
			}
		}
	}
	user, ok := s.ssoAccount(r, claims, org, (s.config.SSO.AutoProvision || multi) && !exportOnly, fail)
	if !ok {
		return
	}
	need := store.Member
	if exportOnly {
		need = store.Exporter
	}
	asked := time.Now()
	err = store.Standing(r.Context(), s.store, user, need)
	if exportOnly && (errors.Is(err, store.ErrOrgNotActive) || errors.Is(err, drive.ErrDenied)) {
		// KyIdentity says that this person may export, and the org list here can be a poll behind it.
		ctx, cancel := context.WithTimeout(r.Context(), exportPollWait)
		if pollErr := s.pollOrgsAfter(ctx, asked); pollErr != nil {
			log.Printf("export sign-in: suite orgs: %s", qmark.LogText(pollErr))
		}
		cancel()
		err = store.Standing(r.Context(), s.store, user, need)
	}
	if err != nil {
		refused(err)
		return
	}
	var issued *store.Session
	if exportOnly {
		issued, _, err = s.sessions.IssueExportSession(r.Context(), w, r, user, claims.SessionID, claims.IssuedAt)
	} else {
		issued, _, err = s.sessions.IssueSSOSession(r.Context(), w, r, user, claims.SessionID, claims.IssuedAt)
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
		back = "/"
	}
	s.keepSeenTokens(r.Context(), issued.TokenHash, claims.Tokens)
	if keyringPK != "" {
		// A fragment on Location would be replaced by the handoff's #kh=; the SPA keeps it aside.
		back, _, _ = strings.Cut(back, "#")
		s.recordKeyringBinding(r, issued, user, claims, keyringPK, code, nonceCookie.Value, redirectURI)
	}
	if browser {
		writeSSOLoopCookie(w, "", -1)
		// Keep the validated path and fragment intact instead of cleaning them together.
		w.Header().Set("Location", back)
		w.WriteHeader(http.StatusFound)
		return
	}
	http.Redirect(w, r, back, http.StatusFound)
}

// ssoAccount is the account that claims, already checked, sign in, with the role they give it. create
// makes one for a subject that has none. fail answers a refusal.
func (s *Server) ssoAccount(r *http.Request, claims *sso.IdentityClaims, org string, create bool, fail func(status int, message string)) (*store.User, bool) {
	user, err := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject)
	if errors.Is(err, store.ErrNotFound) && create {
		user, err = s.store.Users().ApplyDirectoryUser(r.Context(), &store.DirectoryUser{
			Provider: "kysignon", Subject: claims.Subject, Username: claims.PreferredUsername,
			Email: claims.Email, DisplayName: claims.Name, Active: true, OrgID: org, SignedIn: claims.IssuedAt,
		})
		if errors.Is(err, store.ErrAlreadyExists) {
			// Two first sign-ins at once make one account, and this one lost. Else the name is taken.
			if made, lookupErr := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject); lookupErr == nil {
				user, err = made, nil
			}
		}
		if errors.Is(err, store.ErrInvalidUsername) || errors.Is(err, store.ErrAlreadyExists) || errors.Is(err, store.ErrErased) || errors.Is(err, store.ErrStale) {
			fail(http.StatusForbidden, "User account not provisioned")
			return nil, false
		}
		if err != nil {
			log.Printf("sso: auto-provision: %s", qmark.LogText(err))
			fail(http.StatusInternalServerError, "Failed to provision SSO user")
			return nil, false
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		fail(http.StatusForbidden, "User account not provisioned")
		return nil, false
	}
	if err != nil {
		fail(http.StatusInternalServerError, "Authentication error")
		return nil, false
	}
	if ok, err := s.inOrg(r, user, org, "sign-in"); err != nil {
		fail(http.StatusInternalServerError, "Authentication error")
		return nil, false
	} else if !ok {
		fail(http.StatusForbidden, "User account not provisioned")
		return nil, false
	}

	if user, err = s.tokenRole(r.Context(), user, claims); errors.Is(err, store.ErrNotFound) {
		fail(http.StatusForbidden, "User account not provisioned")
		return nil, false
	} else if err != nil {
		fail(http.StatusInternalServerError, "Authentication error")
		return nil, false
	}
	return user, true
}

// exportPollWait bounds the org poll that an export-only sign-in waits for.
const exportPollWait = 15 * time.Second

// adminRole is the KyIdentity app role that makes a person of the staff org an administrator here.
const adminRole = "kydrive.admin"

// tokenRole makes a verified ID token of a multi-tenant KyIdentity decide the account's role: an
// administrator only in the staff org and with adminRole, else an ordinary user. Every request reads
// the role again, so taking it away ends it in open sessions too. The caller has checked the org, and
// goes on with the account this returns, as it is stored now: u still has the role from before.
func (s *Server) tokenRole(ctx context.Context, u *store.User, claims *sso.IdentityClaims) (*store.User, error) {
	if !s.multi() {
		return u, nil
	}
	role, staff := "user", s.store.Drive().LocalOrg()
	if staff != "" && claims.OrgID == staff && !claims.ExportOnly &&
		claims.Issuer == strings.TrimRight(s.config.SSO.KySignOnIssuer, "/") && slices.Contains(claims.Roles, adminRole) {
		role = "admin"
	}
	if err := s.store.Users().SetTokenRole(ctx, u.ID, claims.Subject, role); err != nil {
		return nil, err
	}
	return s.store.Users().GetUserByID(ctx, u.ID)
}

// inOrg reports whether account u is in org, which a multi-tenant directory asserted at entry.
// A mismatch is audited as tenancy.org_mismatch. Single-tenant (org "") is always true.
func (s *Server) inOrg(r *http.Request, u *store.User, org, entry string) (bool, error) {
	if !s.multi() {
		return true, nil
	}
	have, err := s.store.Drive().UserOrg(r.Context(), u.ID)
	if err != nil {
		return false, err // the store failing is not a mismatch
	}
	if have == org && org != "" {
		return true, nil
	}
	s.audit(r.Context(), &store.AuditRecord{UserID: u.ID, Action: "tenancy.org_mismatch", Resource: "user", Details: "entry=" + entry, IPAddress: s.hashIP(r)})
	return false, nil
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
	startText, rest, found := strings.Cut(string(raw), "|")
	action, back, found2 := strings.Cut(rest, "|")
	start, perr := strconv.ParseInt(startText, 10, 64)
	if !crypto.VerifyHMACSHA256([]byte("ky-stepup:"+state+"|"+payload), s.config.Security.SessionSecret, mac) || err != nil || !found || !found2 || !validStepUpAction(action) || perr != nil ||
		s.now().Sub(time.Unix(start, 0)) > 6*time.Minute { // the cookie's 300 s plus a minute of skew
		s.writeError(w, http.StatusBadRequest, "Invalid or expired SSO state")
		return
	}
	user, sess, err := s.sessions.AuthenticateRequest(r)
	if err != nil && !auth.SignedOut(err) && !auth.Restricted(err) {
		s.writeUnavailable(w, err)
		return
	}
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, "Sign in again to continue")
		return
	}
	owner, err := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeUnavailable(w, err)
		return
	}
	same := err == nil && owner.ID == user.ID
	if same {
		if same, err = s.inOrg(r, user, claims.OrgID, "step-up"); err != nil {
			s.writeUnavailable(w, err)
			return
		}
	}
	if !same {
		s.writeError(w, http.StatusForbidden, "That KyIdentity account is not the one signed in here")
		return
	}
	if user, err = s.tokenRole(r.Context(), user, claims); errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusUnauthorized, "Sign in again to continue")
		return
	} else if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	// One minute of clock skew either way; a missing auth_time never passes.
	const skew = time.Minute
	if claims.AuthTime.IsZero() || claims.AuthTime.Before(time.Unix(start, 0).Add(-skew)) || claims.AuthTime.After(s.now().Add(skew)) {
		s.writeError(w, http.StatusForbidden, "KyIdentity did not ask you to sign in again, so this was not confirmed")
		return
	}
	// A hosted account has a second factor, so a fresh password sign-in alone does not confirm it.
	if s.multi() && !claims.HasFactor() {
		s.writeError(w, http.StatusForbidden, "KyIdentity did not confirm a second factor, so this was not confirmed")
		return
	}
	if err := s.store.Sessions().StepUp(r.Context(), sess.TokenHash, claims.AuthTime, action); errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusUnauthorized, "Sign in again to continue")
		return
	} else if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.audit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "auth.step_up", Resource: "session", Details: "method=sso action=" + action})
	http.Redirect(w, r, signInReturn(back), http.StatusFound)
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

	ctx, cancel := context.WithTimeout(r.Context(), syncAnswerLimit)
	defer cancel()
	headers := syncauth.FromRequest(r)
	err = s.kysignon.HandleSyncWebhook(ctx, headers, body)
	if errors.Is(err, sso.ErrWebhookOrgUnknown) && s.askForOrgs(ctx) {
		err = s.kysignon.HandleSyncWebhook(ctx, headers, body)
	}
	// 401 only for authentication, and 400 for bad input, which is not sent again. An outage is a
	// 503: KyIdentity sends the event again, or the newer one that replaced it. That is safe if this
	// one was applied after all: its revision is no longer newer then (a second MFA reset only ends
	// more sessions). After a 500, or no answer, it holds the account's updates for an operator.
	if err != nil {
		switch {
		case errors.Is(err, sso.ErrWebhookUnauthorized):
			s.writeError(w, http.StatusUnauthorized, "Invalid webhook signature or timestamp")
		case errors.Is(err, sso.ErrWebhookMalformed):
			s.writeError(w, http.StatusBadRequest, "Malformed webhook payload")
		case errors.Is(err, store.ErrPauseSettling):
			w.Header().Set("Retry-After", strconv.Itoa(int(store.PauseSettles.Seconds())))
			s.writeError(w, http.StatusServiceUnavailable, "unavailable")
		case errors.Is(err, sso.ErrWebhookOrgUnknown):
			w.Header().Set("Retry-After", strconv.Itoa(int(orgKnownAfter.Seconds())))
			s.writeError(w, http.StatusServiceUnavailable, "unavailable")
		default:
			log.Printf("sso: directory webhook: %s", qmark.LogText(err))
			s.writeError(w, http.StatusServiceUnavailable, "unavailable")
		}
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]bool{"synced": true})
}

const (
	// syncAnswerLimit is when the directory webhook answers at the latest, a removal excepted
	// (sso.removalLimit): KyIdentity waits five seconds.
	syncAnswerLimit = 4 * time.Second
	// orgAskPause is how long askForOrgs reads nothing again: a new org comes with many people.
	orgAskPause = 10 * time.Second
	// orgKnownAfter is when RunSuiteOrgs has read a new org.
	orgKnownAfter = suiteOrgsPoll + 10*time.Second
)

// askForOrgs reads the orgs for a webhook that names an unknown one, and reports whether it did.
func (s *Server) askForOrgs(ctx context.Context) bool {
	last, now := s.orgsAsked.Load(), s.now().UnixNano()
	if now-last < int64(orgAskPause) || !s.orgsAsked.CompareAndSwap(last, now) {
		return false
	}
	if err := s.pollOrgs(ctx); err != nil {
		log.Printf("suite orgs: %s", qmark.LogText(err))
		return false
	}
	return true
}

// handleKySignOnBackchannelLogout is the OpenID Connect Back-Channel Logout receiver: KySignOn
// POSTs a signed logout_token when a login ends, and every local session of it ends here. When
// the account signs out everywhere, one more token disconnects its linked devices and
// revokes its service tokens. A token whose reason is the account's own org's
// (sso.ReasonOrgNotActive) ends nothing if KyDrive refuses the account itself (keepForOrg).
// Not rate-limited: a KyIdentity restore sends a burst, and a 429 spends its few retries.
func (s *Server) handleKySignOnBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	claims, err := s.kysignon.VerifyLogoutToken(r.Context(), r.PostFormValue("logout_token"))
	if err != nil || (s.multi() && claims.OrgID == "") {
		s.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	served := false // a stopped org's token names an account that KyDrive cannot refuse itself
	if claims.Reason == sso.ReasonOrgNotActive {
		if err := s.endExports(r.Context(), claims); err != nil {
			s.logoutWaits(w, err)
			return
		}
		// The sign-in may stay, but no logout leaves the key of one that is over.
		if s.multi() && !claims.Restored {
			sid, cutoff := claims.SessionID, claims.IssuedAt
			if !claims.DevicesBefore.IsZero() {
				sid, cutoff = "", claims.DevicesBefore
			}
			if err := s.store.Sessions().DropEnds(r.Context(), sid, claims.Subject, claims.OrgID, cutoff.Add(time.Second)); err != nil {
				s.logoutWaits(w, err)
				return
			}
		}
		var done bool
		if served, done = s.keepForOrg(w, r, claims); done {
			return
		}
	}
	// A token acts once, spent with the revocation it carries: a replay answers like the first
	// delivery and changes nothing, and a failed revocation leaves it for the retry.
	token := store.LogoutToken{JTI: claims.JTI, Expires: claims.Expires, Restored: claims.Restored}
	rec := &store.AuditRecord{Action: "auth.sso_backchannel_logout", Resource: "session"}
	if !claims.DevicesBefore.IsZero() {
		rec.Resource = "device"
		// A KyIdentity restored from a backup asks for a new sign-in (sso.ReasonSignInAgain): the
		// devices end as expired and keep their files. So they do for a stopped org. Somebody who
		// revoked their access themselves, or an administrator, may have lost a device: computers and
		// phones erase their files (sso.ReasonAccessRevoked). Without a reason it can be either, so they are
		// unlinked and keep them. Sessions and vault browsers end alike for every reason:
		// neither is ever wiped.
		end := drive.LinksRevoked
		if claims.Reason == sso.ReasonSignInAgain || served {
			end = drive.LinksExpired
		} else if claims.Reason == sso.ReasonAccessRevoked {
			end = drive.LinksWiped
		}
		// Whole seconds again: round up so a device or service token from that same second goes too.
		var other int
		other, err = s.store.Sessions().EndLinkedDevices(r.Context(), "kysignon", claims.Subject, s.logoutOrg(claims), claims.DevicesBefore.Add(time.Second), end, token)
		if other > 0 {
			log.Printf("ALERT sso: back-channel logout in org %s also named %d linked device(s) or service token(s) elsewhere; left them", claims.OrgID, other)
		}
		if user, lookupErr := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject); err == nil && lookupErr == nil {
			// The record goes to the account's own org, which this token may not be about.
			if ok, orgErr := s.inOrg(r, user, claims.OrgID, "logout"); orgErr != nil {
				log.Printf("sso: back-channel logout for the devices of %s: org not checked: %s", user.ID, qmark.LogText(orgErr))
			} else if ok {
				rec.UserID = user.ID
			} else {
				log.Printf("ALERT sso: back-channel logout for the devices of %s names another org", user.ID)
			}
		}
	} else if err = s.endSignIn(r.Context(), claims, served, token); claims.SessionID == "" {
		if user, lookupErr := store.DirectorySubject(r.Context(), s.store.Users(), claims.Subject); err == nil && lookupErr == nil {
			rec.UserID = user.ID
			// A subject is one account in one org, so a mismatch is a KyIdentity bug. The logout
			// still applies: it only takes access away.
			if ok, orgErr := s.inOrg(r, user, claims.OrgID, "logout"); orgErr != nil {
				log.Printf("sso: back-channel logout for %s: org not checked: %s", user.ID, qmark.LogText(orgErr))
			} else if !ok {
				log.Printf("ALERT sso: back-channel logout for %s names another org", user.ID)
			}
		}
	}
	spent := errors.Is(err, store.ErrLogoutTokenSpent)
	if err != nil && !spent {
		log.Printf("sso: back-channel logout: %s", qmark.LogText(err))
		s.writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
	if served && !spent {
		if err := s.noteStop(context.WithoutCancel(r.Context()), claims); err != nil {
			log.Printf("sso: back-channel logout for a stopped org not noted: %s", qmark.LogText(err))
		}
	}
	if !spent {
		s.audit(r.Context(), rec)
	}
	w.WriteHeader(http.StatusOK)
}

// endExports ends the export-only sign-ins that a stopped org's logout names, whatever the org list here
// says: it can be a poll behind KyIdentity, which no longer lets them export. The person signs in again if
// they still may. Everything ordinary is keepForOrg's.
func (s *Server) endExports(ctx context.Context, claims *sso.LogoutClaims) error {
	if !s.multi() {
		return nil
	}
	cutoff := claims.IssuedAt
	if !claims.DevicesBefore.IsZero() {
		cutoff = claims.DevicesBefore
	}
	// Whole seconds: round up, so that a sign-in from that same second ends too.
	ended, err := s.store.Sessions().EndExportSignIns(context.WithoutCancel(ctx), claims.SessionID, claims.Subject, claims.OrgID, cutoff.Add(time.Second), s.now().Add(store.SSOLogoutFence))
	if err == nil && ended > 0 {
		s.audit(ctx, &store.AuditRecord{Action: "auth.sso_backchannel_logout", Resource: "session", Details: "reason=" + orgNotActive + " export ended"})
	}
	return err
}

// noteStop records that a stopped org's logout was carried out, for stopPerson.
func (s *Server) noteStop(ctx context.Context, claims *sso.LogoutClaims) error {
	return s.store.Sessions().NoteLogout(ctx, claims.Subject, noticeOf(claims), s.now().Add(logoutRepeats))
}

// noticeOf tells apart a subject's notices about one sign-in, the whole account ("") and its linked
// devices. No sign-in has a sid like the last (sso.LogoutClaims.DevicesBefore).
func noticeOf(claims *sso.LogoutClaims) string {
	if !claims.DevicesBefore.IsZero() {
		return "devices."
	}
	return claims.SessionID
}

// logoutOrg is the org a verified logout is limited to, "" on a single-tenant install.
func (s *Server) logoutOrg(claims *sso.LogoutClaims) string {
	if !s.multi() {
		return ""
	}
	return claims.OrgID
}

// endSignIn ends the sign-in a verified logout names, its sid's or every earlier one of its
// subject, fences it and spends token with that. With linked, the account's linked devices and
// service tokens from before the logout end first, as expired.
func (s *Server) endSignIn(ctx context.Context, claims *sso.LogoutClaims, linked bool, token store.LogoutToken) error {
	if linked {
		if _, err := s.store.Sessions().EndLinkedDevices(ctx, "kysignon", claims.Subject, s.logoutOrg(claims), claims.IssuedAt.Add(time.Second), drive.LinksExpired, store.LogoutToken{Restored: token.Restored}); err != nil {
			return err
		}
	}
	fenceUntil := s.now().Add(store.SSOLogoutFence)
	if claims.SessionID == "" {
		// iat has whole-second precision: round up so a login from that same second ends too.
		return s.store.Sessions().EndSSOSubject(ctx, "kysignon", claims.Subject, claims.IssuedAt.Add(time.Second), fenceUntil, token)
	}
	other, err := s.store.Sessions().EndSSOSession(ctx, claims.SessionID, s.logoutOrg(claims), fenceUntil, token)
	// A sid is one login of one account, so another org's session is a KyIdentity bug: it is left
	// alone and reported.
	if other > 0 {
		log.Printf("ALERT sso: back-channel logout for sid in org %s also matched %d session(s) elsewhere; left them", claims.OrgID, other)
	}
	return err
}

// orgReadLimit bounds the org reading a logout waits for, personReadLimit the question about the
// person after it: KyIdentity gives up on a delivery after ten seconds.
const (
	orgReadLimit    = 6 * time.Second
	personReadLimit = 3 * time.Second
)

// maxPersonReads is how many of the questions about a person run at once. One that gets no turn
// within personReadLimit has no answer.
const maxPersonReads = 4

// logoutRepeats is longer than KyIdentity repeats a logout whose answer it did not get: five
// attempts in about a quarter of an hour, each a new token.
const logoutRepeats = 20 * time.Minute

// keepForOrg answers a logout whose only cause is that the org, or the app, was stopped, if
// KyDrive refuses the account by now, or can from here on. Every request of it is then 403
// org_not_active and works again later, so nothing ends, and the token is not spent: when the
// person's own access ends, the same logout comes without a reason.
//
// The org is read from KyIdentity first. While that fails the org is held on every replica
// (drive.HoldOrg): each request of its people is 503, whatever it uses, until a reading succeeds.
// The answer is 503 too, and KyIdentity sends the token again.
//
// An org that is active leaves two causes: the stop is over, or the app is off for everyone, which
// only the account's own update says, and that may be late or lost. stopPerson asks KyIdentity
// which. It reports served when that gives no sure answer: then the sign-in the token names and
// the account's linked devices and service tokens end, as expired.
//
// A token that does not name the org its account is in is a logout like one without a reason.
func (s *Server) keepForOrg(w http.ResponseWriter, r *http.Request, claims *sso.LogoutClaims) (served, done bool) {
	// KyIdentity may give up on the delivery meanwhile; what is found out counts all the same.
	base := context.WithoutCancel(r.Context())
	user, own, err := s.ownOrg(base, claims)
	if err != nil {
		return false, s.logoutWaits(w, err)
	}
	if !own {
		return false, false
	}
	d, stopped, repeat := s.store.Drive(), false, false
	if s.multi() && claims.OrgID != d.LocalOrg() { // the list does not decide the staff org
		known, err := d.OrgStanding(base, claims.OrgID)
		serving := err == nil
		if serving || !known && errors.Is(err, drive.ErrDenied) {
			ctx, cancel := context.WithTimeout(base, orgReadLimit)
			err = s.pollOrgs(ctx)
			cancel()
			if err != nil && serving {
				err = errors.Join(err, d.HoldOrg(base, claims.OrgID))
			} else if err == nil {
				_, err = d.OrgStanding(base, claims.OrgID)
			}
		}
		if err != nil && !errors.Is(err, drive.ErrOrgNotActive) && !errors.Is(err, drive.ErrDenied) {
			return false, s.logoutWaits(w, err)
		}
		stopped = err != nil
	}
	if !stopped {
		if served, repeat, err = s.stopPerson(base, user, claims); err != nil {
			return false, s.logoutWaits(w, err)
		}
		if served {
			return true, false
		}
	}
	if !repeat {
		if err := s.noteStop(base, claims); err != nil {
			return false, s.logoutWaits(w, err)
		}
	}
	s.audit(r.Context(), &store.AuditRecord{Action: "auth.sso_backchannel_logout", Resource: "session", Details: "reason=" + orgNotActive + " kept"})
	w.WriteHeader(http.StatusOK)
	return false, true
}

// stopPerson settles a stopped org's logout for an account whose org is active. KyIdentity says
// what the person may open now. KyDrive among it: the stop is over, nothing is to end. Not: the
// account is paused at once, if KyIdentity keeps it up to date, since it then sends an update when
// the app is on again. Without a clear answer, or updates, served is true: a pause could last for
// good. If the same logout was carried out before, it is only a repeat, and changes nothing:
// KyIdentity repeats one whose answer it did not get.
func (s *Server) stopPerson(ctx context.Context, user *store.User, claims *sso.LogoutClaims) (served, repeat bool, err error) {
	users := s.store.Users()
	askCtx, cancel := context.WithTimeout(ctx, personReadLimit)
	defer cancel()
	for range 3 { // an update that comes during the question may be older than the answer: ask again
		if user.Status != "active" {
			return false, false, nil
		}
		revision, err := users.DirectoryRevision(ctx, user.ID)
		if err != nil {
			return false, false, err
		}
		open, err := s.mayOpen(askCtx, claims.Subject)
		if err != nil {
			log.Printf("sso: back-channel logout for a stopped org: the person's access was not read: %s", qmark.LogText(err))
			break
		}
		if open {
			return false, false, nil
		}
		if revision == 0 {
			return true, false, nil
		}
		if paused, err := users.PauseDirectoryUser(ctx, user.ID, revision); err != nil || paused {
			return false, false, err
		}
		if user, err = users.GetUserByID(ctx, user.ID); err != nil {
			return false, false, err
		}
	}
	// The account's own update may have arrived meanwhile.
	if user, err = users.GetUserByID(ctx, user.ID); err != nil || user.Status != "active" {
		return false, false, err
	}
	repeat, err = s.store.Sessions().LogoutNoted(ctx, claims.Subject, noticeOf(claims))
	return !repeat, repeat, err
}

// mayOpen asks KyIdentity whether subject may open KyDrive now. KyIdentity lists nothing at all
// for someone who may not open the app that asks (its docs/SUITE-DIRECTORY.md), so any entry is a
// yes. KyDrive's own entry is no better sign: the launcher's settings can hide it from someone who
// may open KyDrive.
func (s *Server) mayOpen(ctx context.Context, subject string) (bool, error) {
	client, ok := s.suiteClient()
	if !ok {
		return false, errNoSuite
	}
	select {
	case s.personReads <- struct{}{}:
		defer func() { <-s.personReads }()
	case <-ctx.Done():
		return false, ctx.Err()
	}
	apps, err := client.Apps(ctx, subject)
	return len(apps) > 0, err
}

// logoutWaits refuses a stopped org's logout that cannot be judged now: KyIdentity sends it again.
func (s *Server) logoutWaits(w http.ResponseWriter, err error) bool {
	log.Printf("sso: back-channel logout for a stopped org waits: %s", qmark.LogText(err))
	w.Header().Set("Retry-After", "30")
	s.writeError(w, http.StatusServiceUnavailable, "unavailable")
	return true
}

// ownOrg reports the account a verified logout names, and whether that is in the org it names.
// KyIdentity always names the account (sub).
func (s *Server) ownOrg(ctx context.Context, claims *sso.LogoutClaims) (*store.User, bool, error) {
	if claims.Subject == "" {
		return nil, false, nil
	}
	user, err := store.DirectorySubject(ctx, s.store.Users(), claims.Subject)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil || !s.multi() {
		return user, err == nil, err
	}
	org, err := s.store.Drive().UserOrg(ctx, user.ID)
	return user, org == claims.OrgID, err
}
