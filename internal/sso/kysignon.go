package sso

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"golang.org/x/oauth2"
)

// KySignOnClient manages interactions with the central KySignOn identity provider.
type KySignOnClient struct {
	config config.SSOConfig
	store  store.Store
	flow   *oauthFlow
}

func NewKySignOnClient(cfg config.SSOConfig, st store.Store) *KySignOnClient {
	return &KySignOnClient{
		config: cfg,
		store:  st,
		flow:   newOAuthFlow(cfg.KySignOnIssuer, cfg.KySignOnClientID, cfg.KySignOnSecret),
	}
}

// BuildAuthURL generates the authorization code URL with PKCE for KySignOn. A step-up sends
// max_age=0 so KyIdentity makes the user sign in again rather than reuse its session; factor
// (hosted installs only) adds the MFA assurance. A self-hosted user may have no second factor, and
// KyIdentity answers factor_enrollment_required to one asked for it.
func (k *KySignOnClient) BuildAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string, stepUp, factor bool) (string, error) {
	var opts []oauth2.AuthCodeOption
	if stepUp {
		opts = append(opts, oauth2.SetAuthURLParam("max_age", "0"))
		if factor {
			opts = append(opts, oauth2.SetAuthURLParam("acr_values", MFAACR))
		}
	}
	return k.flow.authCodeURL(ctx, redirectURI, state, verifier, nonce, opts...)
}

// NativeAuthURL is BuildAuthURL for an app that keeps its PKCE verifier and sends only the challenge.
func (k *KySignOnClient) NativeAuthURL(ctx context.Context, redirectURI, state, challenge, nonce string) (string, error) {
	return k.flow.challengeURL(ctx, redirectURI, state, challenge, nonce)
}

// ExchangeCode exchanges the authorization code and verifier for identity claims.
func (k *KySignOnClient) ExchangeCode(ctx context.Context, code, verifier, redirectURI, expectedNonce string) (*IdentityClaims, error) {
	claims, err := k.flow.exchange(ctx, code, verifier, redirectURI, expectedNonce)
	if err != nil {
		return nil, err
	}
	claims.Provider = "kysignon"
	return claims, nil
}

// Refresh redeems a KySignOn refresh token for new tokens.
func (k *KySignOnClient) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	return k.flow.refresh(ctx, refresh)
}

// VerifyLogoutToken verifies a back-channel logout token signed by KySignOn for this client.
func (k *KySignOnClient) VerifyLogoutToken(ctx context.Context, raw string) (*LogoutClaims, error) {
	return k.flow.verifyLogout(ctx, raw)
}

// directoryUser is the SCIM user resource KyIdentity's suite webhook sends. Its roles, if
// any, are ignored: application administration is an operator grant.
type directoryUser struct {
	ID          string `json:"id"`
	UserName    string `json:"userName"`
	DisplayName string `json:"displayName"`
	Name        *struct {
		Formatted string `json:"formatted"`
	} `json:"name"`
	Emails []struct {
		Value   string `json:"value"`
		Primary bool   `json:"primary"`
	} `json:"emails"`
	Active bool `json:"active"`
	// OrgID is the account's org, sent by a multi-tenant KyIdentity only.
	OrgID string `json:"org_id"`
	// Reason is why Active is false (ky_reason): only ReasonOrgNotActive changes anything.
	Reason json.RawMessage `json:"ky_reason"`
	// EventAt is when the event happened, in whole Unix seconds of KyIdentity's clock (ky_event_at),
	// the same at each delivery. An older KyIdentity doesn't send it.
	EventAt json.RawMessage `json:"ky_event_at"`
	Meta    *struct {
		Version string `json:"version"`
	} `json:"meta"`
}

// clockDifference is how far the clocks of KyIdentity's servers may be apart (its contract for
// ky_event_at): the one that signed somebody in need not be the one that handled the reset, nor the
// one that signs the message.
const clockDifference = 10 * time.Second

// endsUpTo is the last moment whose sign-ins a two-step reset ends: clockDifference after EventAt. If
// there is none that can be read, or one later than this delivery can be, it is signed, when this
// delivery was signed.
func (u *directoryUser) endsUpTo(signed time.Time) time.Time {
	var at int64
	if json.Unmarshal(u.EventAt, &at) != nil || at <= 0 || at > signed.Add(clockDifference).Unix() {
		return signed
	}
	return time.Unix(at, 0).UTC().Add(clockDifference)
}

// revisionPattern is the weak ETag carrying KyIdentity's per-account revision. Zero would turn
// ordering off in the store, so only positive revisions are accepted.
var revisionPattern = regexp.MustCompile(`^W/"([1-9][0-9]{0,17})"$`)

// ErrWebhookUnauthorized is a missing secret, bad signature or out-of-window timestamp.
var ErrWebhookUnauthorized = errors.New("webhook signature or timestamp rejected")

// ErrWebhookMalformed is a signed body that is not a usable event.
var ErrWebhookMalformed = errors.New("malformed webhook payload")

// ErrWebhookOrgUnknown is a new account in an org that KyDrive has not read from KyIdentity yet.
var ErrWebhookOrgUnknown = errors.New("webhook names an org that is not known yet")

// removalLimit bounds a removal: disabling, deleting, erasing. It is carried out also if the sender
// no longer waits, as what was too slow now can be too slow each time.
const removalLimit = 30 * time.Second

// HandleSyncWebhook applies one syncauth-signed user event from KyIdentity's suite webhook.
// Events apply only when their revision is newer than the account's last applied one; a
// redelivery or an out-of-order older event is acknowledged without effect.
func (k *KySignOnClient) HandleSyncWebhook(ctx context.Context, headers syncauth.Headers, body []byte) error {
	if len(k.config.KySignOnHMACSecret) < crypto.MinHMACKeyBytes {
		return ErrWebhookUnauthorized
	}
	event, err := syncauth.Verify([]byte(k.config.KySignOnHMACSecret), headers, body, syncauth.Options{})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrWebhookUnauthorized, err)
	}

	var user directoryUser
	if err := json.Unmarshal(body, &user); err != nil {
		return fmt.Errorf("%w: %v", ErrWebhookMalformed, err)
	}
	if user.ID == "" || user.Meta == nil {
		return ErrWebhookMalformed
	}
	match := revisionPattern.FindStringSubmatch(user.Meta.Version)
	if match == nil {
		return ErrWebhookMalformed
	}
	revision, _ := strconv.ParseInt(match[1], 10, 64)
	if event.Type == "user.deleted" || event.Type == "user.erased" || !user.Active && event.Type != "user.mfa_reset" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), removalLimit)
		defer cancel()
	}

	// Multi-tenant: the signed body names the org, and an account never changes org. Single-tenant
	// ignores the field.
	d := k.store.Drive()
	multi := d != nil && d.Multi()
	org := ""
	if multi {
		if org = user.OrgID; org == "" {
			return ErrWebhookMalformed
		}
	}
	existing, err := store.DirectorySubject(ctx, k.store.Users(), user.ID)
	ends := event.Type == "user.deleted" || (event.Type == "user.created" || event.Type == "user.updated") && !user.Active
	if errors.Is(err, store.ErrNotFound) && ends {
		// Nobody to disable yet. What was sent before this can still come, and must create nobody.
		if err = k.store.Users().RemoveBeforeCreate(ctx, user.ID, revision, event.At); !errors.Is(err, store.ErrAlreadyExists) {
			return ignoreStale(err, user.ID, revision)
		}
		if existing, err = store.DirectorySubject(ctx, k.store.Users(), user.ID); err != nil {
			return err
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	// Revoking credentials only takes access away, so an MFA reset applies whatever the org.
	if multi && existing != nil && event.Type != "user.mfa_reset" {
		have, err := d.UserOrg(ctx, existing.ID)
		if err != nil {
			return err
		}
		if have != org {
			k.auditMismatch(ctx, existing.ID)
			return fmt.Errorf("%w: account is in another org", ErrWebhookMalformed)
		}
	}
	switch event.Type {
	case "user.created", "user.updated":
		if multi && existing == nil {
			switch known, err := d.OrgStanding(ctx, org); {
			case known && errors.Is(err, drive.ErrDenied):
				return nil // deleted, for good: there is nothing to be a member of
			case errors.Is(err, drive.ErrDenied):
				return ErrWebhookOrgUnknown
			case !known:
				return err
			}
		}
		du := &store.DirectoryUser{Provider: "kysignon", Subject: user.ID, Username: user.UserName, Email: user.email(),
			DisplayName: user.displayName(), Active: user.Active, Paused: !user.Active && knownReason(user.Reason) == ReasonOrgNotActive, KeepFiles: !user.Active && knownReason(user.Reason) == ReasonSignInAgain, Revision: revision, OrgID: org}
		if existing != nil {
			du.ID = existing.ID
		}
		_, err = k.store.Users().ApplyDirectoryUser(ctx, du)
	case "user.deleted":
		if multi {
			// The account is disabled: its files stay, and only an erasure (user.erased) removes
			// the person. The username is free, as in KyIdentity.
			_, err = k.store.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: existing.ID, Subject: user.ID, Active: false, Deleted: true, Revision: revision, OrgID: org})
			break
		}
		err = k.store.Users().DeleteDirectoryUser(ctx, existing.ID, revision, event.At)
	case "user.erased":
		// Delete everything, multi-tenant only. The record outlives the account, so the person
		// can never sign in or be provisioned again.
		if !multi {
			return nil
		}
		err = k.store.Users().EraseDirectoryUser(ctx, user.ID, org, revision)
	case "user.mfa_reset":
		// The person's second factor may have been lost or taken. Whatever was signed in or
		// minted with it ends, whatever the revision, also a first login still in flight. What was
		// made since stays, also when the message comes late.
		err = k.store.Users().RevokeDirectoryCredentials(ctx, user.ID, user.endsUpTo(event.At), event.ID)
	default:
		return nil // acknowledge events this version does not consume
	}
	err = ignoreStale(err, user.ID, revision)
	if errors.Is(err, store.ErrErased) {
		return nil
	}
	if errors.Is(err, store.ErrInvalidUsername) {
		return fmt.Errorf("%w: %v", ErrWebhookMalformed, err)
	}
	return err
}

// ignoreStale drops a store.ErrStale: the event is acknowledged without effect. A lower revision than
// the applied one is logged: with KyIdentity's clock set back every event has one.
func ignoreStale(err error, subject string, revision int64) error {
	if errors.Is(err, store.ErrOlder) {
		log.Printf("sso: directory webhook: ignored revision %d of %q, a higher one is applied", revision, subject)
	}
	if errors.Is(err, store.ErrStale) {
		return nil
	}
	return err
}

// auditMismatch records that the directory named account user in another org.
func (k *KySignOnClient) auditMismatch(ctx context.Context, user string) {
	if err := k.store.Audit().LogAudit(ctx, &store.AuditRecord{UserID: user, Action: "tenancy.org_mismatch", Resource: "user", Details: "entry=webhook"}); err != nil {
		log.Printf("audit tenancy.org_mismatch not recorded: %s", qmark.LogText(err))
	}
}

// email is the primary address, else the first.
func (u directoryUser) email() string {
	for _, e := range u.Emails {
		if e.Primary {
			return e.Value
		}
	}
	if len(u.Emails) > 0 {
		return u.Emails[0].Value
	}
	return ""
}

func (u directoryUser) displayName() string {
	if u.DisplayName == "" && u.Name != nil {
		return u.Name.Formatted
	}
	return u.DisplayName
}
