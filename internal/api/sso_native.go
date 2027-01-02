package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Sign-in on a phone, hosted only. The app starts here with a one-time X-Wing public key and a PKCE
// challenge, signs in at KyIdentity in the browser, gets the code on its App Link
// androidCallbackPath, and exchanges it here for a link that only reads (drive.SignInPhone). As in
// the keyring sign-in of a browser, #kh= never reaches this server.
//
// A sign-in under way is stored nowhere: its state carries an expiry and a MAC over it, the challenge
// and the key. KyIdentity's code works once, and only with the verifier and the nonce.

const (
	androidCallbackPath = "/auth/android/callback"
	// nativeFlowTTL is how long a person may take at KyIdentity, its unlock page included.
	nativeFlowTTL = 18 * time.Minute
	// nativeBody bounds an exchange. A hybrid device key is under 3 KiB in base64.
	nativeBody = 64 << 10
)

const androidFallbackScript = `history.replaceState(null,"",location.pathname);`

var androidFallbackCSP = func() string {
	sum := sha256.Sum256([]byte(androidFallbackScript))
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
}()

const androidFallbackHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<title>Return to Drive</title>
</head>
<body>
<main>
  <h1>Sign-in did not open the app</h1>
  <p>Return to Drive and try signing in again.</p>
</main>
<script>` + androidFallbackScript + `</script>
</body>
</html>
`

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

// nativeOn reports whether phones may sign in here: a hosted install that names its apps
// (KY_ANDROID_ASSETLINKS_JSON) and has encrypted workspaces, the only thing such a link reads.
func (s *Server) nativeOn() bool {
	return s.multi() && s.config.SSO.Enabled && s.config.SSO.KySignOnIssuer != "" && s.config.Server.AndroidAssetLinks != "" &&
		s.config.Vault.Publisher != nil && s.config.Vault.Witness != nil
}

// nativeApp admits only the app: a page must not drive a sign-in with what its visitor's browser sends.
func (s *Server) nativeApp(w http.ResponseWriter, r *http.Request) bool {
	noStore(w)
	if !s.nativeOn() {
		s.writeError(w, http.StatusNotFound, "Not found")
		return false
	}
	browser := r.Header.Get("Origin") != "" || s.sessions.SessionToken(r) != ""
	for h := range r.Header {
		browser = browser || strings.HasPrefix(h, "Sec-Fetch-")
	}
	if browser {
		s.writeError(w, http.StatusForbidden, "This sign-in is for the Drive app")
		return false
	}
	return true
}

func (s *Server) nativeBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	s.writeError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a minute.")
}

func validPKCEChallenge(c string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(c)
	return err == nil && len(raw) == sha256.Size
}

// validPKCEVerifier is RFC 7636's code_verifier: 43-128 unreserved characters.
func validPKCEVerifier(v string) bool {
	return len(v) >= 43 && len(v) <= 128 && !strings.ContainsFunc(v, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r))
	})
}

func s256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// nativeStateData is what a state's MAC covers. No part can hold a "|".
func nativeStateData(id, expiry, challenge, keyringPK string) []byte {
	return []byte("ky-native-state:" + id + "|" + expiry + "|" + challenge + "|" + crypto.SHA256Hex([]byte(keyringPK)))
}

// nativeState makes the state of a new sign-in.
func (s *Server) nativeState(challenge, keyringPK string) string {
	id, expiry := crypto.RandomHex(16), strconv.FormatInt(s.now().Add(nativeFlowTTL).Unix(), 10)
	return id + "." + expiry + "." + crypto.ComputeHMACSHA256(nativeStateData(id, expiry, challenge, keyringPK), s.config.Security.SessionSecret)
}

// nativeStateCheck reports whether state was made here for challenge and keyringPK, and whether its
// time is up.
func (s *Server) nativeStateCheck(state, challenge, keyringPK string) (ours, over bool) {
	part := strings.Split(state, ".")
	if len(part) != 3 || !crypto.VerifyHMACSHA256(nativeStateData(part[0], part[1], challenge, keyringPK), s.config.Security.SessionSecret, part[2]) {
		return false, false
	}
	until, err := strconv.ParseInt(part[1], 10, 64)
	return err == nil, s.now().Unix() >= until
}

// nativeNonce is the ID token nonce that goes with a state.
func (s *Server) nativeNonce(state string) string {
	return crypto.ComputeHMACSHA256([]byte("ky-native-nonce:"+state), s.config.Security.SessionSecret)
}

func (s *Server) nativeRedirect() string { return s.config.Server.AppURL + androidCallbackPath }

// handleNativeStart answers KyIdentity's authorize URL, which the app checks, and the state.
func (s *Server) handleNativeStart(w http.ResponseWriter, r *http.Request) {
	if !s.nativeApp(w, r) {
		return
	}
	if !s.allowSSOStart(r, "native-start") {
		s.nativeBusy(w)
		return
	}
	var in struct {
		KeyringPK string `json:"keyring_pk"`
		Challenge string `json:"code_challenge"`
		Method    string `json:"code_challenge_method"`
	}
	if decodeDrive(r, &in) != nil || keyringhandoff.ValidatePublicKey(in.KeyringPK) != nil || in.Method != "S256" || !validPKCEChallenge(in.Challenge) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in request")
		return
	}
	state := s.nativeState(in.Challenge, in.KeyringPK)
	authURL, err := s.kysignon.NativeAuthURL(r.Context(), s.nativeRedirect(), state, in.Challenge, s.nativeNonce(state))
	if err == nil {
		authURL, err = keyringhandoff.WithKeyringPK(authURL, in.KeyringPK)
	}
	if err != nil || !sameOrigin(authURL, s.config.SSO.KySignOnIssuer) {
		log.Printf("sso: no authorize URL for a phone sign-in") // the provider's error can quote its answer
		s.writeError(w, http.StatusBadGateway, "The sign-in provider could not be reached")
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]string{"authorize_url": authURL, "state": state})
}

// nativeExchange is the body of an exchange. DeviceID names the link to renew; such a request is
// also signed as that device, with whichever of its keys the phone thinks the link holds.
type nativeExchange struct {
	Code      string `json:"code"`
	State     string `json:"state"`
	Verifier  string `json:"code_verifier"`
	KeyringPK string `json:"keyring_pk"`
	PublicKey string `json:"public_key"` // signs the link's requests from now on, std base64
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	DeviceID  string `json:"device_id"`
}

// handleNativeExchange turns a finished sign-in into a read-only link, or renews the one the phone
// has. Everything that can refuse without KyIdentity comes first, so that the code is not spent.
func (s *Server) handleNativeExchange(w http.ResponseWriter, r *http.Request) {
	if !s.nativeApp(w, r) {
		return
	}
	if !s.allowAttempt("native-exchange:"+s.limiterAddr(r), 20, time.Minute) {
		s.nativeBusy(w)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, nativeBody))
	var in nativeExchange
	if err == nil {
		r.Body = io.NopCloser(bytes.NewReader(body))
		err = decodeDrive(r, &in)
		r.Body = io.NopCloser(bytes.NewReader(body)) // its digest is part of the signature
	}
	key, keyErr := base64.StdEncoding.DecodeString(in.PublicKey)
	if keyErr == nil {
		_, keyErr = drive.ParseDeviceKey(key)
	}
	if err != nil || keyErr != nil || in.Code == "" || len(in.Code) > 512 || !validPKCEVerifier(in.Verifier) || keyringhandoff.ValidatePublicKey(in.KeyringPK) != nil ||
		!drive.ValidPhoneLink(in.Name, in.Platform) {
		s.writeError(w, http.StatusBadRequest, "Invalid sign-in exchange request")
		return
	}
	// A phone that was revoked hears it here too, whatever became of this sign-in.
	link, linkKey, ok := s.renewableLink(w, r, in.DeviceID)
	if !ok {
		return
	}
	if ours, over := s.nativeStateCheck(in.State, s256Challenge(in.Verifier), in.KeyringPK); !ours {
		s.writeError(w, http.StatusBadRequest, "Sign-in verification failed")
		return
	} else if over {
		s.writeError(w, http.StatusNotFound, "Invalid or expired sign-in state")
		return
	}
	nonce := s.nativeNonce(in.State)
	claims, err := s.kysignon.ExchangeCode(r.Context(), in.Code, in.Verifier, s.nativeRedirect(), nonce)
	if sso.CodeRefused(err) {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Authorization code expired; try again", "code": "code_expired"})
		return
	}
	if err != nil {
		log.Printf("sso: code exchange of a phone sign-in failed") // never the provider's own text
		s.writeError(w, http.StatusUnauthorized, "Sign-in failed; try again")
		return
	}
	if claims.ExportOnly || claims.OrgID == "" || claims.SessionID == "" || claims.Issuer != strings.TrimRight(s.config.SSO.KySignOnIssuer, "/") ||
		claims.Keyring != nil && claims.Keyring.OrgID != claims.OrgID {
		s.writeError(w, http.StatusForbidden, "This account can't sign in to the Drive app")
		return
	}
	// Staff sign in on the web, where their sessions are shorter.
	if claims.OrgID == s.store.Drive().LocalOrg() {
		s.writeError(w, http.StatusForbidden, "This account signs in on the web")
		return
	}
	user, ok := s.nativeMember(w, r, claims)
	if !ok {
		return
	}
	if link.UserID != "" && link.UserID != user.ID {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "This phone is linked to another account. Sign out there first.", "code": "different_account"})
		return
	}
	if link.DeviceID == "" && !s.allowNewLink(w, user.ID) {
		return
	}
	// A member always has a handoff to expect: the app refuses a sign-in that comes back without one.
	binding, err := json.Marshal(keyringhandoff.Binding{
		HandoffExpected: true, Issuer: claims.Issuer, OrgID: claims.OrgID, UserID: claims.Subject,
		ClientID: s.config.SSO.KySignOnClientID, RedirectURI: s.nativeRedirect(), Code: in.Code, Nonce: nonce, KeyringPK: in.KeyringPK,
	})
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	token, device, err := s.store.Drive().SignInPhone(r.Context(), drive.PhoneSignIn{
		User: user.ID, SID: claims.SessionID, IssuedAt: claims.IssuedAt, Name: in.Name, Platform: in.Platform, Key: key,
		Binding: string(binding), BindingUntil: s.now().Add(keyringhandoff.BindingTTL), Renew: link.DeviceID, RenewKey: linkKey,
	})
	switch {
	case errors.Is(err, drive.ErrSignInAgain):
		s.writeError(w, http.StatusUnauthorized, "This sign-in was ended at the provider; start again")
		return
	case errors.Is(err, drive.ErrDenied):
		s.writeError(w, http.StatusForbidden, "Account is inactive")
		return
	case errors.Is(err, drive.ErrQuota):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "This account has too many linked computers and phones. Unlink one in Drive's settings first.", "code": "too_many_devices"})
		return
	case err != nil:
		s.writeUnavailable(w, err)
		return
	}
	s.keepSeenTokens(r.Context(), drive.PhoneSignInKey(token), claims.Tokens)
	out, err := s.deviceIdentity(r.Context(), user)
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	s.audit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "sso.native_login", Resource: "session"})
	out["token"], out["device_id"], out["org_id"], out["subject"] = token, device, claims.OrgID, claims.Subject
	s.writeJSON(w, http.StatusOK, out)
}

// renewableLink authenticates the request to renew the link device; "" asks for a new one. A key
// that is not the link's, or a link this server no longer knows, is device_key: the phone then tries
// its other key, or signs in without the link, with the same code. The principal is empty when the
// link's time is up.
func (s *Server) renewableLink(w http.ResponseWriter, r *http.Request, device string) (drive.DevicePrincipal, *drive.DeviceKey, bool) {
	if device == "" {
		return drive.DevicePrincipal{}, nil, true
	}
	if s.deviceClockOff(r) {
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "device_clock"})
		return drive.DevicePrincipal{}, nil, false
	}
	p, key, err := s.store.Drive().RenewablePhone(r.Context(), device, func(id string, key *drive.DeviceKey) error {
		return s.verifyDeviceRequest(r, id, key)
	})
	switch {
	case err == nil:
		return p, key, true
	case errors.Is(err, errDeviceSignature), errors.Is(err, drive.ErrNotFound):
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "device_key"})
	default:
		s.writeDeviceRefusal(w, err)
	}
	return drive.DevicePrincipal{}, nil, false
}

// nativeMember is the account behind claims, made if it is new, when it may hold a phone's link: a
// member in good standing who is no administrator.
func (s *Server) nativeMember(w http.ResponseWriter, r *http.Request, claims *sso.IdentityClaims) (*store.User, bool) {
	refused := func(err error) {
		if errors.Is(err, drive.ErrDenied) {
			s.writeError(w, http.StatusForbidden, "Account is inactive")
			return
		}
		s.writeUnavailable(w, err)
	}
	if err := s.orgStanding(r.Context(), claims.OrgID); err != nil {
		refused(err)
		return nil, false
	}
	user, ok := s.ssoAccount(r, claims, claims.OrgID, true, func(status int, message string) { s.writeError(w, status, message) })
	if !ok {
		return nil, false
	}
	if user.Role != "user" {
		s.writeError(w, http.StatusForbidden, "This account signs in on the web")
		return nil, false
	}
	if err := store.Standing(r.Context(), s.store, user, store.Member); err != nil {
		refused(err)
		return nil, false
	}
	return user, true
}

// handleNativeBinding hands the phone the binding that opens its handoff, once, for a signed request
// of the link that the sign-in made.
func (s *Server) handleNativeBinding(w http.ResponseWriter, r *http.Request) {
	if !s.nativeApp(w, r) {
		return
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(token, drive.DevicePrefix) {
		s.writeError(w, http.StatusUnauthorized, "Device credential required")
		return
	}
	p, ok := s.deviceAuth(w, r.WithContext(drive.WithReadOnly(r.Context())), token)
	if !ok {
		return
	}
	if !s.allowAttempt("native-binding:"+p.DeviceID, 10, time.Minute) {
		s.nativeBusy(w)
		return
	}
	binding, err := s.store.Drive().ClaimPhoneBinding(r.Context(), token)
	if errors.Is(err, drive.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "No keyring binding")
		return
	}
	if err != nil {
		s.writeUnavailable(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, binding)
}

// handleAndroidCallback is the page a browser shows when Android did not hand the App Link to the
// app. It reads nothing from the address, and clears it at once: #kh= is in it.
func (s *Server) handleAndroidCallback(w http.ResponseWriter, r *http.Request) {
	if !s.nativeOn() {
		http.NotFound(w, r)
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Security-Policy", androidFallbackCSP)
	_, _ = io.WriteString(w, androidFallbackHTML)
}

// handleAndroidAssetLinks names the apps Android may open androidCallbackPath in.
func (s *Server) handleAndroidAssetLinks(w http.ResponseWriter, r *http.Request) {
	if !s.nativeOn() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	_, _ = io.WriteString(w, s.config.Server.AndroidAssetLinks)
}

// readOnly lets a phone's read-only link use a route (drive.WithReadOnly). It marks each route that
// the app needs, never a class of them; TestReadOnlyLinkReachesNothingElse holds the list.
func readOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h(w, r.WithContext(drive.WithReadOnly(r.Context()))) }
}

// readOnlySignedOut is readOnly for a route that also answers once the link's sign-in is over.
func readOnlySignedOut(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(drive.WithReadOnlySignedOut(r.Context())))
	}
}

// phonePersonalWrite lets a phone's link use a vault write route only for the caller's own
// personal encrypted workspace (My files), and never for a purge (drive.WithPersonalWrite).
func phonePersonalWrite(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(drive.WithPersonalWrite(r.Context())))
	}
}
