package sso

import (
	"errors"
	"time"
)

var (
	ErrInvalidState       = errors.New("invalid or expired SSO state")
	ErrInvalidIDToken     = errors.New("invalid ID token")
	ErrProviderDisabled   = errors.New("SSO provider is not enabled")
	ErrInvalidLogoutToken = errors.New("invalid logout token")
)

// IdentityClaims holds the unified identity extracted from any SSO provider.
type IdentityClaims struct {
	Subject           string `json:"sub"`
	Email             string `json:"email"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	Role              string `json:"role,omitempty"`
	// Roles are the user's roles in this app only; a claim of any other shape than a list of
	// names grants nothing.
	Roles    []string `json:"-"`
	Provider string   `json:"provider"` // "kysignon", "oidc", "saml"
	// OrgID is a multi-tenant KyIdentity's org_id claim; a single-tenant one sends none.
	OrgID string `json:"-"`
	// ExportOnly restricts a verified multi-tenant login to personal data export.
	ExportOnly bool `json:"-"`
	// SessionID is the provider's ID token `sid`; back-channel logout names the login by it.
	SessionID string `json:"sid,omitempty"`
	// IssuedAt is the ID token's iat: when the provider vouched for this login.
	IssuedAt time.Time `json:"-"`
	// AuthTime is the ID token's auth_time, when the user last authenticated at the provider; zero if absent.
	AuthTime time.Time `json:"-"`
	// ACR and AMR are the ID token's acr and amr: how the user authenticated.
	ACR string   `json:"-"`
	AMR []string `json:"-"`
	// Issuer is the verified ID token's iss.
	Issuer string `json:"-"`
	// Keyring is the keyring_handoff claim, present only when the authorization carried keyring_pk
	// and a member went through the handoff.
	Keyring *KeyringClaim `json:"-"`
	// Tokens is the provider's access and refresh token from the code exchange.
	Tokens Tokens `json:"-"`
}

// Tokens is an access token for this client, its expiry, and a refresh token ("" when the
// provider issued none).
type Tokens struct {
	Access  string    `json:"access"`
	Refresh string    `json:"refresh,omitempty"`
	Expiry  time.Time `json:"expiry"`
}

// KeyringClaim is KyIdentity's keyring_handoff ID-token claim. Delivered is KyIdentity's own
// evidence that the browser held a device capability; the app never learns it from the browser.
type KeyringClaim struct {
	OrgID          string `json:"org_id"`
	KeyringVersion string `json:"keyring_version"`
	KeyVersion     int    `json:"key_version"`
	Delivered      bool   `json:"delivered"`
}

// MFAACR is the assurance a step-up requests from KyIdentity: a password plus a second factor.
const MFAACR = "urn:kysignon:acr:mfa"

// HasFactor reports whether the sign-in was a real second-factor one: the MFA assurance, a
// password, "mfa" and an OTP, push or WebAuthn method among the methods, and never a recovery
// code. A bare password sign-in, or a token that omits acr/amr, fails.
func (c *IdentityClaims) HasFactor() bool {
	if c == nil || c.ACR != MFAACR {
		return false
	}
	pwd, mfa, factor := false, false, false
	for _, m := range c.AMR {
		switch m {
		case "pwd":
			pwd = true
		case "mfa":
			mfa = true
		case "otp", "urn:kysignon:amr:push", "urn:kysignon:amr:webauthn":
			factor = true
		case "urn:kysignon:amr:recovery":
			return false
		}
	}
	return mfa && factor && (pwd || c.passkey())
}

// passkey is KyIdentity's passwordless WebAuthn result, which carries no "pwd".
// OIDC defines amr as an unordered array, so accept either order of the two entries.
func (c *IdentityClaims) passkey() bool {
	if len(c.AMR) != 2 {
		return false
	}
	a, b := c.AMR[0], c.AMR[1]
	return (a == "urn:kysignon:amr:webauthn" && b == "mfa") || (a == "mfa" && b == "urn:kysignon:amr:webauthn")
}
