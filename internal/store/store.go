package store

import (
	"context"
	"errors"
	"fmt"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"time"
)

var (
	ErrNotFound       = errors.New("record not found")
	ErrAlreadyExists  = errors.New("record already exists")
	ErrSessionExpired = errors.New("session expired")
	// ErrSSOSessionEnded means the identity provider already ended the login being signed in.
	ErrSSOSessionEnded = errors.New("SSO session already ended")
	// ErrLogoutTokenSpent is a back-channel logout token already acted on.
	ErrLogoutTokenSpent = errors.New("logout token already spent")
	// ErrPauseSettling reports an update that says "active" too soon after PauseDirectoryUser.
	ErrPauseSettling = errors.New("the account was just paused; the update must come again")
	// ErrStale reports a directory event no newer than the last one applied to the account.
	ErrStale = errors.New("directory event is not newer than the applied state")
	// ErrOlder is ErrStale for an event with a lower revision than the applied one: it came late, or
	// KyIdentity's clock was set back. An equal one is only sent again.
	ErrOlder           = fmt.Errorf("%w: its revision is lower", ErrStale)
	ErrInvalidUsername = errors.New("directory username must be 1-254 letters, digits or ._@+-")
	// ErrErased refuses an account KyIdentity erased (Delete everything): never created or
	// reactivated again.
	ErrErased = errors.New("directory subject was erased")
	// ErrOtherOrg is an erasure naming an account that is in another org.
	ErrOtherOrg = errors.New("account is in another org")
	// ErrHeld is drive.ErrHeld: the cell, not the person, refuses (Authenticated.Bar).
	ErrHeld = drive.ErrHeld
	// ErrOrgNotActive is drive.ErrOrgNotActive: the org or the app is stopped for the person.
	ErrOrgNotActive = drive.ErrOrgNotActive
)

// ErasedSince is the server_settings key holding the revision the next read of KyIdentity's
// erased list starts after. A restore deletes it, so the whole list is read again.
const ErasedSince = "erased_since"

// Store defines the unified storage contract implemented across SQLite, PostgreSQL, and MySQL.
type Store interface {
	Drive() *drive.Store
	Users() UserStore
	Sessions() SessionStore
	Groups() GroupStore
	Audit() AuditStore
	Settings() SettingsStore
	ApplyInstaller(context.Context, applysetup.Common, bool) (applysetup.Report, error)
	InstallerAdministrator(context.Context, string) (bool, error)

	// UpdateReplicaConfig checks or accepts multi-mode shared settings atomically with audit.
	UpdateReplicaConfig(context.Context, map[string]string, bool) ([]string, error)

	// WithReplicaLock owns a multi-mode PostgreSQL session through work; loss cancels its context.
	WithReplicaLock(context.Context, string, func(context.Context) error) (bool, error)
	// Shared is the replicas' shared security state; nil outside multi-tenant PostgreSQL.
	Shared() *Shared

	Driver() string
	Ping(ctx context.Context) error
	Close() error
	// ResetAfterRestore invalidates restored bearer grants without changing accounts or content.
	ResetAfterRestore(context.Context) error
	// FenceRestored is ResetAfterRestore for a restored multi-tenant database, once per restore.
	FenceRestored(ctx context.Context, f drive.RestoredFence, report, app string) (bool, error)
}

// LogoutToken is a back-channel logout token's jti and expiry. The zero value spends nothing.
type LogoutToken struct {
	JTI     string
	Expires time.Time
	// Restored: the sign-ins end only because KyIdentity was restored from a backup, so on a
	// multi-tenant store their browsers may keep the keyring key (EndRestored).
	Restored bool
}

// PauseSettles is how long PauseDirectoryUser's pause is not lifted. KyIdentity gives up on sending
// an update after five seconds, and a stop replaces those not sent yet.
const PauseSettles = time.Minute

// UserStore defines repository operations for accounts.
type UserStore interface {
	CreateUser(ctx context.Context, u *User) error
	// CreateFirstUser creates u only while no account exists, counting and inserting in one
	// transaction under an advisory lock on PostgreSQL, so replicas starting together on an
	// empty database create one. It reports whether it created u.
	CreateFirstUser(ctx context.Context, u *User) (bool, error)
	GetUserByID(ctx context.Context, id string) (*User, error)
	GetUserByUsername(ctx context.Context, username string) (*User, error)
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	GetUserBySSO(ctx context.Context, provider, subject string) (*User, error)
	UpdateUser(ctx context.Context, u *User) error
	// ApplyDirectoryUser is the one directory (SCIM, KySignOn) write path; see DirectoryUser.
	ApplyDirectoryUser(ctx context.Context, d *DirectoryUser) (*User, error)
	// DirectoryRevision is the revision of the last KyIdentity update applied to account id, 0 if
	// there was none.
	DirectoryRevision(ctx context.Context, id string) (int64, error)
	// PauseDirectoryUser pauses account id ahead of KyIdentity's own update (drive.UserPaused),
	// unless it is not active or an update came after revision, and reports whether it did. For
	// PauseSettles an update that would lift the pause is ErrPauseSettling: it may have been sent
	// before the stop. The stop's own update ends that wait.
	PauseDirectoryUser(ctx context.Context, id string, revision int64) (bool, error)
	// DeleteDirectoryUser deletes a directory account; revision orders it like ApplyDirectoryUser. signed
	// is when KyIdentity signed the event, unused without a revision.
	DeleteDirectoryUser(ctx context.Context, id string, revision int64, signed time.Time) error
	// RemoveBeforeCreate remembers that the access of a person without an account ended at revision, in
	// an event that KyIdentity signed at signed, so that an older update or sign-in makes none
	// (ErrStale). ErrAlreadyExists if there is one by now, ErrOlder if a newer end is remembered already.
	RemoveBeforeCreate(ctx context.Context, subject string, revision int64, signed time.Time) error
	// EraseDirectoryUser records that KyIdentity erased subject in org (Delete everything),
	// for good, and disables its account if there is one. Repeating it changes nothing.
	EraseDirectoryUser(ctx context.Context, subject, org string, revision int64) error
	// RevokeDirectoryCredentials ends what subject signed in, linked and made a token for up to at, the
	// second of at included, by KyIdentity's clock, after an MFA reset there, and leaves the account
	// active. This server's clock has no part in it. A first login still in flight is refused too, so it also works without an account.
	// event is the event's ID: a repeat of one that was carried out ends nothing.
	RevokeDirectoryCredentials(ctx context.Context, subject string, at time.Time, event string) error
	ResetAdminPassword(ctx context.Context, userID, newHash string) error
	RenameLocalAdmin(ctx context.Context, oldName, newName string) error
	// SetDirectoryRole is the operator's grant; ErrIdentityRoles on a multi-tenant server.
	SetDirectoryRole(ctx context.Context, subject, role string) error
	// SetTokenRole records the role a verified sign-in of an active directory account gave it.
	SetTokenRole(ctx context.Context, id, subject, role string) error
	// EndLocalAccounts disables every local account of a multi-tenant server and ends its
	// sessions and credentials. The accounts stay.
	EndLocalAccounts(ctx context.Context) error
	CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error
	DeleteUser(ctx context.Context, id string) error
	// OpenInNewTab is the user's choice to open files in a new browser tab (default true).
	// It lives outside User so profile and directory updates never overwrite it.
	OpenInNewTab(ctx context.Context, userID string) (bool, error)
	SetOpenInNewTab(ctx context.Context, userID string, v bool) error
	ListUsers(ctx context.Context, offset, limit int, search string) ([]*User, int, error)
	// ListDirectoryUsers pages SCIM-provisioned accounts only.
	ListDirectoryUsers(ctx context.Context, offset, limit int) ([]*User, int, error)
	CountUsers(ctx context.Context) (int, error)
}

// KeyringApproveWindow is how long after a delivered claim one browser link may skip step-up.
const KeyringApproveWindow = 60 * time.Second

// SessionStore defines repository operations for active login sessions.
// Authenticated is what SessionStore.Authenticate reads.
type Authenticated struct {
	Session *Session
	User    *User
	// Active: the account may use the session (ActivePrincipal, or drive's ExportPrincipal for
	// an export-only session).
	Active bool
	// Bar is why an account that is not Active is refused for no reason of its own: its cell
	// holds the org (ErrHeld), or the org or the app is stopped (ErrOrgNotActive). The session is
	// refused with that error, and kept.
	Bar drive.Bar
	// Installer is InstallerAdministrator for the account; InstallerErr is set instead when an
	// installer record is unreadable, as InstallerAdministrator would fail.
	Installer    bool
	InstallerErr error
}

type SessionStore interface {
	// CreateSession refuses when the password or the MFA state changed since the caller checked them.
	CreateSession(ctx context.Context, s *Session, expectedPasswordHash string, mfaEnabled bool) error
	GetSession(ctx context.Context, tokenHash string) (*Session, error)
	// Authenticate is GetSession together with what authorizing it needs, all read in one
	// statement. ErrNotFound when the session or account is gone.
	Authenticate(ctx context.Context, tokenHash string) (Authenticated, error)
	// TouchSession advances a live sliding session's activity and idle expiry without extending
	// an existing hard_expires_at. ErrNotFound when the session is gone or already expired.
	TouchSession(ctx context.Context, tokenHash string, activeAt, expiresAt, hardExpiresAt time.Time) error
	// StepUp records at as the session's general step-up, or, for a non-empty action, its step-up
	// for that action alone (replacing any unspent one); ErrNotFound when the session is gone.
	StepUp(ctx context.Context, tokenHash string, at time.Time, action string) error
	// SpendStepUp consumes the session's step-up if it is for the non-empty action and
	// bound_step_up_at is at or after since, in one statement, so two requests cannot both
	// use it and a stalled request cannot spend an expired proof.
	SpendStepUp(ctx context.Context, tokenHash, action string, since time.Time) (bool, error)
	// SetKeyringBinding records the single-use handoff binding a keyring sign-in made, claimable
	// until the given time. delivered is KyIdentity's ID-token verdict, never the browser's.
	SetKeyringBinding(ctx context.Context, tokenHash, binding string, delivered bool, until time.Time) error
	// ClaimKeyringBinding returns and deletes the binding in one statement; ErrNotFound when none is
	// live (never set, spent or past until). A delivered binding also opens the session's
	// approve-only window until now+KeyringApproveWindow.
	ClaimKeyringBinding(ctx context.Context, tokenHash string, now time.Time) (string, error)
	// SpendKeyringApprove consumes the approve-only window and returns its end; 0 when none is open.
	SpendKeyringApprove(ctx context.Context, tokenHash string, now time.Time) (int64, error)
	// RefundKeyringApprove restores a spent window (same end) after the approval it covered failed.
	RefundKeyringApprove(ctx context.Context, tokenHash string, until int64, now time.Time) error
	DeleteSession(ctx context.Context, tokenHash string) error
	// ExpireSession deletes a session whose time ran out at end and, on a multi-tenant store, notes
	// that for EndedSession.
	ExpireSession(ctx context.Context, tokenHash string, end time.Time) error
	// EndedSession says why and when a hosted sign-in ended, for KeptKeyTTL after it, while its account
	// may sign in. Only an end that lets the browser keep its keyring key is noted, and any later
	// logout or revocation of the sign-in or its account removes the note: ErrNotFound for every other.
	EndedSession(ctx context.Context, tokenHash string) (reason string, at time.Time, err error)
	// DropEnd forgets what is noted of an ended sign-in, and DropEnds of those of sid in org, or with no
	// sid of subject's from before cutoff.
	DropEnd(ctx context.Context, tokenHash string) error
	DropEnds(ctx context.Context, sid, subject, org string, cutoff time.Time) error
	DeleteUserSessions(ctx context.Context, userID string) error
	// EndSSOSubject ends the provider subject's sessions whose credentials were verified
	// before cutoff and fences that subject's earlier logins until fenceUntil.
	// A non-zero token is spent in the transaction that ends the sessions (ErrLogoutTokenSpent
	// if it already was), so a failed revocation leaves it unspent for the retry.
	EndSSOSubject(ctx context.Context, provider, subject string, cutoff, fenceUntil time.Time, token LogoutToken) error
	// EndSSOSession ends every session of an SSO login and fences its sid until fenceUntil.
	// A non-empty org limits it to accounts in that org, and returns how many of the sid's
	// sessions it left because their account is elsewhere. token is spent as EndSSOSubject's.
	EndSSOSession(ctx context.Context, sid, org string, fenceUntil time.Time, token LogoutToken) (otherOrg int, err error)
	// EndExportSignIns ends the export-only sessions in org of the KyIdentity sign-in sid, or with none of
	// every one of subject from before cutoff, and until fenceUntil refuses one still being made from them.
	// Nothing else ends. It returns how many did.
	EndExportSignIns(ctx context.Context, sid, subject, org string, cutoff, fenceUntil time.Time) (int64, error)
	// NoteLogout records until then that a stopped org's logout of subject was carried out;
	// LogoutNoted reports whether one is. notice is the sid it names, "" for the whole account, or
	// what the caller calls another kind.
	NoteLogout(ctx context.Context, subject, notice string, until time.Time) error
	LogoutNoted(ctx context.Context, subject, notice string) (bool, error)
	// EndLinkedDevices disconnects the computers and phones the provider subject linked before
	// cutoff, telling them what end says, and revokes the service tokens it made or renewed before then; no
	// session ends (drive.RevokeLinkedDevices). A non-empty org limits it to that org, and returns how many
	// live devices and service tokens it left because they belong elsewhere. token is spent as
	// EndSSOSubject's.
	EndLinkedDevices(ctx context.Context, provider, subject, org string, cutoff time.Time, end drive.LinksEnd, token LogoutToken) (otherOrg int, err error)
	EndSession(ctx context.Context, tokenHash string) error
	CleanExpiredSessions(ctx context.Context) error
	CleanExpiredMFAChallenges(ctx context.Context) error
	CreateMFAChallenge(ctx context.Context, challenge *MFAChallenge, expectedPasswordHash string) error
	ConsumeMFAChallenge(ctx context.Context, tokenHash string) (userID, passwordHash string, err error)
}

// GroupStore defines repository operations for SCIM and RBAC groups.
type GroupStore interface {
	CreateGroup(ctx context.Context, g *Group) error
	ReplaceGroup(ctx context.Context, g *Group, create bool) error
	GetGroupByExternalID(ctx context.Context, id string) (*Group, error)
	GetGroupByID(ctx context.Context, id string) (*Group, error)
	GetGroupByName(ctx context.Context, name string) (*Group, error)
	UpdateGroup(ctx context.Context, g *Group) error
	DeleteGroup(ctx context.Context, id string) error
	ListGroups(ctx context.Context, offset, limit int) ([]*Group, int, error)
	AddGroupMember(ctx context.Context, groupID, userID string) error
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
	GetUserGroups(ctx context.Context, userID string) ([]*Group, error)
}

// AuditStore logs security events.
type AuditStore interface {
	LogAudit(ctx context.Context, r *AuditRecord) error
	ListAuditRecords(ctx context.Context, offset, limit int) ([]*AuditRecord, int, error)
}

// SettingsStore handles persistent key-value configuration.
type SettingsStore interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, val string) error
	DeleteSetting(ctx context.Context, key string) error
	GetAllSettings(ctx context.Context) (map[string]string, error)
}

// DirectorySubject finds a directory account by OIDC subject / SCIM externalId: the KySignOn
// row first, then the SCIM row, so sign-on and webhooks resolve the same account.
func DirectorySubject(ctx context.Context, users UserStore, subject string) (*User, error) {
	user, err := users.GetUserBySSO(ctx, "kysignon", subject)
	if errors.Is(err, ErrNotFound) {
		user, err = users.GetUserBySSO(ctx, "scim", subject)
	}
	return user, err
}

// Principal is the test Standing applies (drive.Principal).
type Principal = drive.Principal

// The tests Standing applies: an active principal (active, in an active, enabled org); an
// administrator (role admin, an active principal and, on a multi-tenant drive, in the staff
// org, D9); an export-only member (drive.ExportPrincipal).
const (
	Member   = drive.Member
	Admin    = drive.Admin
	Exporter = drive.Exporter
)

// Standing is nil when u passes p, else why not (drive.Standing): ErrHeld, ErrOrgNotActive or
// drive.ErrDenied, or the store's failure. A store without a drive (PostgreSQL) has no orgs and
// holds nothing.
func Standing(ctx context.Context, st Store, u *User, p Principal) error {
	if st.Drive() != nil {
		return st.Drive().Standing(ctx, u.ID, p)
	}
	if u.Status == "active" && (p != Admin || u.Role == "admin") && p != Exporter {
		return nil
	}
	return drive.ErrDenied
}
