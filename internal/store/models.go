package store

import (
	"time"
)

// User represents an identity within the system.
type User struct {
	ID                 string     `json:"id"`
	Username           string     `json:"username"`
	Email              string     `json:"email"`
	DisplayName        string     `json:"display_name"`
	PasswordHash       string     `json:"-"`            // Never serialized to JSON
	Role               string     `json:"role"`         // "admin", "user", "manager"
	Status             string     `json:"status"`       // "active", "suspended", "inactive"
	SSOProvider        string     `json:"sso_provider"` // "local", "kysignon", "oidc", "saml", "scim"
	SSOSubject         string     `json:"sso_subject,omitempty"`
	TOTPSecretEnc      string     `json:"-"` // AES-256-GCM encrypted
	TOTPEnabled        bool       `json:"totp_enabled"`
	TOTPLastCounter    int64      `json:"-"` // last RFC 6238 counter accepted; refuses replay inside the skew window
	RecoveryCodesHash  string     `json:"-"` // JSON array of sha256 hashes
	MustChangePassword bool       `json:"must_change_password"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	LastLoginAt        *time.Time `json:"last_login_at,omitempty"`
}

// DirectoryUser is what a directory may assert about an account. It has no role: new accounts
// are "user" and application administration is an operator grant (SetDirectoryRole), or on a multi-tenant
// server what the sign-in says (SetTokenRole).
// ID empty creates a Provider ("scim" or "kysignon") account; otherwise it updates that
// directory account. A nonzero Revision (the directory's per-account version) applies only when
// newer than the account's last applied one, else ErrStale.
type DirectoryUser struct {
	ID          string
	Provider    string
	Subject     string
	Username    string
	Email       string
	DisplayName string
	Active      bool
	// Paused, with Active false: the app was turned off for the person, whose own access did not
	// end. The account is refused (drive.ErrOrgNotActive) and nothing it holds is revoked. One
	// whose access already ended stays ended.
	Paused bool
	// KeepFiles, with Active false: the person only has to sign in again (drive.RequireSignInAgain).
	KeepFiles bool
	// Deleted, with Active false: the person is gone for good, so the row gives up its username
	// (freeUsername).
	Deleted bool
	// KeepStatus: this update of an account says nothing about its access (Active and Paused are
	// not read). Its status stays as the row has it, so an edit of a name never ends or lifts a
	// pause, nor lifts a disablement, one that came in meanwhile included.
	KeepStatus bool
	Revision   int64
	// SignedIn is when KyIdentity signed the sign-in that creates the account, which has no Revision.
	SignedIn time.Time
	// OrgID is the account's org on a multi-tenant drive, set at creation only; "" leaves the
	// column default (the default org; refused on a multi-tenant database).
	OrgID string
}

// Session represents an active authenticated user session.
type Session struct {
	TokenHash string    `json:"token_hash"`
	UserID    string    `json:"user_id"`
	UserAgent string    `json:"user_agent"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// HardExpiresAt is the absolute ceiling for a sliding multi-tenant session; zero in single mode.
	HardExpiresAt time.Time `json:"-"`
	// LastActiveAt is the last recorded activity time for idle enforcement; zero in single mode.
	LastActiveAt time.Time `json:"-"`
	// ExportOnly never authorizes ordinary product operations.
	ExportOnly bool `json:"-"`
	// SSOSID is the identity provider's sid for an SSO login; empty for local sign-in.
	SSOSID string `json:"-"`
	// StepUpAt is when the user last re-proved who they are in this session, for any action that
	// takes only a general step-up; zero if never.
	StepUpAt time.Time `json:"-"`
	// StepUpAction and BoundStepUpAt are a step-up for that one action, until it is spent; empty if none.
	StepUpAction  string    `json:"-"`
	BoundStepUpAt time.Time `json:"-"`
}

type MFAChallenge struct {
	TokenHash string
	UserID    string
	ExpiresAt time.Time
}

// Group represents a SCIM/RBAC user group.
type Group struct {
	ID          string    `json:"id"`
	DisplayName string    `json:"display_name"`
	ExternalID  string    `json:"external_id,omitempty"`
	Members     []string  `json:"members,omitempty"` // User IDs
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// AuditRecord logs security and operational events with tamper-evident structure.
type AuditRecord struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	Action    string    `json:"action"` // e.g. "auth.login", "scim.user_created"
	Resource  string    `json:"resource"`
	Details   string    `json:"details,omitempty"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
}

// Setting represents a durable server-wide key-value configuration entry.
type Setting struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}
