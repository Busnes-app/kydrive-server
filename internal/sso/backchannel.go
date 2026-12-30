package sso

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

const backchannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"

// LogoutClaims names the login an OpenID Connect Back-Channel Logout token ended.
// SessionID is empty when the provider ended every login of Subject issued by IssuedAt.
type LogoutClaims struct {
	Subject   string
	SessionID string
	IssuedAt  time.Time
	OrgID     string    // multi-tenant KyIdentity only
	JTI       string    // the token's own ID, spent once (store.LogoutToken)
	Expires   time.Time // when the token stops verifying, so its JTI can be forgotten
	// DevicesBefore is set when the token ends no login but the computers and phones Subject
	// linked, and the service tokens it made, before then: the account signed out everywhere.
	// SessionID is then empty.
	DevicesBefore time.Time
	// Reason is the token's ky_reason, why the login ended when the person is not the cause:
	// ReasonOrgNotActive, ReasonSignInAgain, ReasonAccessRevoked, or "" for anything else, which ends it as ever.
	Reason string
	// Restored is the token's ky_restored: the login ended only because KyIdentity was restored from a
	// backup. Nothing but true says so, and never beside ReasonAccessRevoked.
	Restored bool
}

// The values of KyIdentity's ky_reason (its docs/INTEGRATIONS.md and docs/PROVISIONING.md). An
// unknown value counts as none.
const (
	// ReasonOrgNotActive: the org was suspended, its deletion was scheduled, or the app was turned
	// off. Nothing is revoked; the org's or the account's status refuses the requests.
	ReasonOrgNotActive = "org_not_active"
	// ReasonSignInAgain: KyIdentity was restored from a backup, or the password changed. The login
	// ends as expired.
	ReasonSignInAgain = "sign_in_again"
	// ReasonAccessRevoked: the person or an administrator revoked the account's sign-ins and devices
	// on purpose, as after a loss. Linked computers and phones erase their files.
	ReasonAccessRevoked = "access_revoked"
)

// knownReason is raw's value when this version knows it, else "": an unknown value, a wrong type
// included, never fails the event that carries it.
func knownReason(raw json.RawMessage) string {
	var reason string
	if json.Unmarshal(raw, &reason) != nil || reason != ReasonOrgNotActive && reason != ReasonSignInAgain && reason != ReasonAccessRevoked {
		return ""
	}
	return reason
}

// devicesSID starts the sid of a token about linked devices: "devices.<unix seconds>.<random>",
// the seconds being when the account signed out everywhere (KyIdentity docs/INTEGRATIONS.md).
// KyIdentity gives no login a sid with a dot.
const devicesSID = "devices."

// devicesBefore reads the time out of a linked-devices sid's part after devicesSID. A token
// speaks for nothing later than its own iat.
func devicesBefore(rest string, iat time.Time) (time.Time, error) {
	seconds, random, ok := strings.Cut(rest, ".")
	at, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil || !ok || random == "" || at <= 0 {
		return time.Time{}, ErrInvalidLogoutToken
	}
	if at < iat.Unix() {
		return time.Unix(at, 0).UTC(), nil
	}
	return iat, nil
}

// verifyLogout checks a logout token per OpenID Connect Back-Channel Logout 1.0 §2.6:
// provider signature, issuer, audience and expiry, then the claims that keep an ID
// token from being replayed as one.
func (f *oauthFlow) verifyLogout(ctx context.Context, raw string) (*LogoutClaims, error) {
	if _, _, err := f.config(ctx, ""); err != nil {
		return nil, err
	}
	// Same verifier as ID tokens, so logout tokens share the JWKS key floor.
	token, err := f.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, ErrInvalidLogoutToken
	}
	if typ, err := jwtType(raw); err != nil || (typ != "" && typ != "logout+jwt" && typ != "application/logout+jwt") {
		return nil, ErrInvalidLogoutToken
	}
	var claims struct {
		Sub    string                     `json:"sub"`
		SID    string                     `json:"sid"`
		OrgID  string                     `json:"org_id"`
		JTI    string                     `json:"jti"`
		IAT    int64                      `json:"iat"`
		Reason json.RawMessage            `json:"ky_reason"`
		Back   json.RawMessage            `json:"ky_restored"`
		Nonce  *json.RawMessage           `json:"nonce"`
		Events map[string]json.RawMessage `json:"events"`
	}
	if err := token.Claims(&claims); err != nil || claims.Nonce != nil || claims.IAT == 0 || claims.JTI == "" || len(claims.JTI) > 255 || (claims.Sub == "" && claims.SID == "") {
		return nil, ErrInvalidLogoutToken
	}
	var event map[string]any
	if err := json.Unmarshal(claims.Events[backchannelLogoutEvent], &event); err != nil || event == nil {
		return nil, ErrInvalidLogoutToken
	}
	out := &LogoutClaims{Subject: claims.Sub, SessionID: claims.SID, IssuedAt: time.Unix(claims.IAT, 0).UTC(), OrgID: claims.OrgID, JTI: claims.JTI, Expires: token.Expiry.UTC(), Reason: knownReason(claims.Reason)}
	out.Restored = string(claims.Back) == "true" && out.Reason != ReasonAccessRevoked
	if rest, ok := strings.CutPrefix(claims.SID, devicesSID); ok {
		if out.SessionID = ""; claims.Sub == "" {
			return nil, ErrInvalidLogoutToken
		}
		if out.DevicesBefore, err = devicesBefore(rest, out.IssuedAt); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// jwtType reads the protected header's typ; call it only after the signature verified.
func jwtType(raw string) (string, error) {
	header, _, _ := strings.Cut(raw, ".")
	decoded, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return "", err
	}
	var h struct {
		Typ string `json:"typ"`
	}
	err = json.Unmarshal(decoded, &h)
	return strings.ToLower(h.Typ), err
}
