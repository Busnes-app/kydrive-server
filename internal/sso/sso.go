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
	Provider          string `json:"provider"` // "kysignon", "oidc", "saml"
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
	// Issuer is the verified ID token's iss.
	Issuer string `json:"-"`
	// Keyring is the keyring_handoff claim, present only when the authorization carried keyring_pk
	// and a member went through the handoff.
	Keyring *KeyringClaim `json:"-"`
}

// KeyringClaim is KyIdentity's keyring_handoff ID-token claim. Delivered is KyIdentity's own
// evidence that the browser held a device capability; the app never learns it from the browser.
type KeyringClaim struct {
	OrgID          string `json:"org_id"`
	KeyringVersion string `json:"keyring_version"`
	KeyVersion     int    `json:"key_version"`
	Delivered      bool   `json:"delivered"`
}
