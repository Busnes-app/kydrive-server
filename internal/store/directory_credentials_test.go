package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Disabling a directory account ends its credentials, so enabling it again revives none.
func TestDirectoryDisableEndsCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "scim", Subject: "s-cred", Username: "bob@example.com", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := st.Drive().EnsurePersonalWorkspace(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	const token = "svc_directory_disable_test_token_0123456789"
	if _, err = st.Drive().CreateServiceToken(ctx, u.ID, ws, "Robot", "editor", token); err != nil {
		t.Fatal(err)
	}
	for _, active := range []bool{false, true} {
		if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: u.ID, Username: "bob@example.com", Active: active}); err != nil {
			t.Fatal(err)
		}
	}
	if id, _, err := st.Drive().ServiceToken(ctx, token); err == nil {
		t.Fatalf("service token revived for %s", id)
	}
}

// An MFA reset ends sessions and credentials but leaves the account active; a local account
// is none of KyIdentity's.
func TestRevokeDirectoryCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "kysignon", Subject: "s-mfa", Username: "carol@example.com", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "mfa", UserID: u.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "", false); err != nil {
		t.Fatal(err)
	}
	ws, err := st.Drive().EnsurePersonalWorkspace(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	const token = "svc_directory_mfa_reset_test_token_0123456789"
	if _, err = st.Drive().CreateServiceToken(ctx, u.ID, ws, "Robot", "editor", token); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().RevokeDirectoryCredentials(ctx, "s-mfa", time.Now(), "evt"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sessions().GetSession(ctx, "mfa"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("session kept", err)
	}
	if id, _, err := st.Drive().ServiceToken(ctx, token); err == nil {
		t.Fatalf("service token kept for %s", id)
	}
	if got, _ := st.Users().GetUserByID(ctx, u.ID); got.Status != "active" {
		t.Fatalf("account disabled: %+v", got)
	}
	if err := st.Users().CreateUser(ctx, &store.User{ID: "local-mfa", Username: "admin2", Role: "admin", Status: "active", SSOProvider: "local", SSOSubject: "s-local"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "local", UserID: "local-mfa", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "", false); err != nil {
		t.Fatal(err)
	}
	if err := st.Users().RevokeDirectoryCredentials(ctx, "s-local", time.Now(), "evt-local"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Sessions().GetSession(ctx, "local"); err != nil {
		t.Fatalf("a local account's session: %v", err)
	}
}

// An SSO callback already holding a pre-reset ID token cannot sign in after the MFA reset; a
// login issued after it can.
func TestRevokeDirectoryCredentialsFencesPendingLogins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "kysignon", Subject: "s-fence", Username: "dave@example.com", Active: true})
	if err != nil {
		t.Fatal(err)
	}
	// The login and the cutoff can be expressed in different time zones.
	verified := time.Now().Add(-time.Minute).In(time.FixedZone("east", 5*60*60))
	if err := st.Users().RevokeDirectoryCredentials(ctx, "s-fence", time.Now(), "evt"); err != nil {
		t.Fatal(err)
	}
	session := func(hash string, iat time.Time) error {
		return st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: u.ID, CreatedAt: iat, ExpiresAt: time.Now().Add(time.Hour), SSOSID: hash}, "", false)
	}
	if err := session("pending", verified); !errors.Is(err, store.ErrSSOSessionEnded) {
		t.Fatalf("pre-reset callback: %v", err)
	}
	if _, err := st.Sessions().GetSession(ctx, "pending"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("pre-reset session kept", err)
	}
	if err := session("fresh", time.Now().Add(2*time.Second).In(time.FixedZone("west", -5*60*60))); err != nil {
		t.Fatalf("post-reset login: %v", err)
	}
}

// A password makes no local account, and no administrator, of one that KyIdentity manages.
func TestPasswordsAreForLocalAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	for _, provider := range []string{"kysignon", "scim"} {
		u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: provider, Subject: "s-" + provider, Username: provider + "@example.com", Active: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: provider, UserID: u.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "", false); err != nil {
			t.Fatal(err)
		}
		if err := st.Users().ResetAdminPassword(ctx, u.ID, "new"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: administrator's reset: %v", provider, err)
		}
		if err := st.Users().CompletePasswordChange(ctx, u.ID, u.PasswordHash, "new", ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: change: %v", provider, err)
		}
		got, err := st.Users().GetUserByID(ctx, u.ID)
		if err != nil || got.PasswordHash != u.PasswordHash || got.Role != "user" || got.MustChangePassword {
			t.Fatalf("%s: %+v %v", provider, got, err)
		}
		if _, err := st.Sessions().GetSession(ctx, provider); err != nil {
			t.Fatalf("%s: session: %v", provider, err)
		}
	}
}
