package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

func TestApplyDirectoryUserOwnsNoRoleAndRevokesOnDisable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "scim", Subject: "s-1", Username: "erin@example.com", Active: true})
	if err != nil || u.Role != "user" || u.Status != "active" || u.SSOProvider != "scim" {
		t.Fatalf("create: %+v %v", u, err)
	}
	if err := st.Users().SetDirectoryRole(ctx, "s-1", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "live", UserID: u.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "", false); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateMFAChallenge(ctx, &store.MFAChallenge{TokenHash: "mfa", UserID: u.ID, ExpiresAt: time.Now().Add(time.Hour)}, ""); err != nil {
		t.Fatal(err)
	}
	if u, err = st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: u.ID, Username: "erin@example.com", Active: false}); err != nil || u.Role != "admin" || u.Status != "inactive" {
		t.Fatalf("disable: %+v %v", u, err)
	}
	if _, err := st.Sessions().GetSession(ctx, "live"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("disable kept the session", err)
	}
	if _, _, err := st.Sessions().ConsumeMFAChallenge(ctx, "mfa"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("disable kept the MFA challenge", err)
	}
}

func TestApplyDirectoryUserRefusesBadInputAndLocalAccounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "local", Username: "Admin", Role: "admin", Status: "active", SSOProvider: "local"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "has space", "tab\t", "ünïcode", strings.Repeat("a", 255)} {
		if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "scim", Username: name, Active: true}); !errors.Is(err, store.ErrInvalidUsername) {
			t.Fatalf("username %q: %v", name, err)
		}
	}
	if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "scim", Username: "admin", Active: true}); !errors.Is(err, store.ErrAlreadyExists) {
		t.Fatalf("case-variant of the local admin: %v", err)
	}
	if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "local", Username: "x-local", Active: true}); err == nil {
		t.Fatal("created a local account")
	}
	if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "local", Username: "Admin", Active: false}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("updated the local account: %v", err)
	}
	if err := st.Users().DeleteDirectoryUser(ctx, "local", 0, time.Time{}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted the local account: %v", err)
	}
	if u, err := st.Users().GetUserByID(ctx, "local"); err != nil || u.Status != "active" {
		t.Fatal("local account changed", u, err)
	}
}

// A username can be a mail address, which has up to 254 characters.
func TestApplyDirectoryUserTakesTheLongestAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	name := func(first string) string {
		n := strings.Repeat(first, 64) + "@" + strings.Repeat(strings.Repeat("d", 50)+".", 3) + "example"
		return n + strings.Repeat("s", 254-len(n))
	}
	for _, id := range []string{"scim", "kysignon"} {
		made, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: id, Subject: "s-" + id, Username: name(id[:1]), Email: name(id[:1]), Active: true})
		if err != nil || made.Username != name(id[:1]) {
			t.Fatalf("%s: create: %+v %v", id, made, err)
		}
		renamed := strings.ToUpper(name("r"))[:254-len(id)] + id
		if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: made.ID, Username: renamed, Active: true}); err != nil {
			t.Fatalf("%s: rename: %v", id, err)
		}
		if u, err := st.Users().GetUserByUsername(ctx, renamed); err != nil || u.ID != made.ID || u.Username != renamed {
			t.Fatalf("%s: read: %+v %v", id, u, err)
		}
		if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: made.ID, Username: renamed + "x", Active: true}); !errors.Is(err, store.ErrInvalidUsername) {
			t.Fatalf("%s: 255 characters: %v", id, err)
		}
		// The deleted account keeps it as its display name, and somebody new can have it.
		if err := st.Users().DeleteDirectoryUser(ctx, made.ID, 0, time.Time{}); err != nil {
			t.Fatalf("%s: delete: %v", id, err)
		}
		if next, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: id, Subject: "n-" + id, Username: renamed, Active: true}); err != nil || next.ID == made.ID {
			t.Fatalf("%s: the name again: %+v %v", id, next, err)
		}
	}
}

func TestCleanExpiredRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "u", Username: "u", Role: "user", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	past, future := time.Now().UTC().Add(-time.Minute), time.Now().UTC().Add(time.Hour)
	for hash, exp := range map[string]time.Time{"old": past, "new": future} {
		if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: hash, UserID: "u", CreatedAt: past, ExpiresAt: exp}, "", false); err != nil {
			t.Fatal(err)
		}
		if err := st.Sessions().CreateMFAChallenge(ctx, &store.MFAChallenge{TokenHash: hash, UserID: "u", ExpiresAt: exp}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Sessions().CleanExpiredSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CleanExpiredMFAChallenges(ctx); err != nil {
		t.Fatal(err)
	}
	// An expired row still present reads as ErrSessionExpired; a deleted one as ErrNotFound.
	if _, err := st.Sessions().GetSession(ctx, "old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expired session kept", err)
	}
	if _, _, err := st.Sessions().ConsumeMFAChallenge(ctx, "old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expired MFA challenge kept", err)
	}
	if _, err := st.Sessions().GetSession(ctx, "new"); err != nil {
		t.Fatal("live session removed", err)
	}
	if _, _, err := st.Sessions().ConsumeMFAChallenge(ctx, "new"); err != nil {
		t.Fatal("live MFA challenge removed", err)
	}
}

func TestDirectoryRevisionTieFavoursTheRestrictiveEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	const at = 7
	u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{Provider: "kysignon", Subject: "s", Username: "tie", Active: true, Revision: at - 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: u.ID, Username: "tie", Active: true, Revision: at}); err != nil {
		t.Fatal(err)
	}
	if err = st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "tie", UserID: u.ID, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "", false); err != nil {
		t.Fatal(err)
	}
	if u, err = st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: u.ID, Username: "tie", Active: false, Revision: at}); err != nil || u.Status != "inactive" {
		t.Fatalf("same-revision deactivation: %+v %v", u, err)
	}
	if _, err = st.Sessions().GetSession(ctx, "tie"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("same-revision deactivation kept the session", err)
	}
	if _, err = st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: u.ID, Username: "tie", Active: true, Revision: at}); !errors.Is(err, store.ErrStale) {
		t.Fatalf("same-revision reactivation applied: %v", err)
	}
	if err = st.Users().DeleteDirectoryUser(ctx, u.ID, at, time.Time{}); err != nil {
		t.Fatalf("same-revision delete: %v", err)
	}
}

func TestDirectoryDeactivatesLegacyUsername(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "legacy", Username: "jürgen", Role: "user", Status: "active", SSOProvider: "scim", SSOSubject: "j"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Sessions().CreateSession(ctx, &store.Session{TokenHash: "legacy", UserID: "legacy", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, "", false); err != nil {
		t.Fatal(err)
	}
	if u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "legacy", Username: "jürgen", Active: false}); err != nil || u.Status != "inactive" || u.Username != "jürgen" {
		t.Fatalf("legacy deactivation: %+v %v", u, err)
	}
	if _, err := st.Sessions().GetSession(ctx, "legacy"); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("legacy deactivation kept the session", err)
	}
	if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "legacy", Username: "jürgen", Active: true}); !errors.Is(err, store.ErrInvalidUsername) {
		t.Fatalf("legacy reactivation skipped validation: %v", err)
	}
	// Edited while disabled or paused: the username it has may stay, another must be valid.
	for _, status := range []string{"inactive", "paused"} {
		if err := st.Users().UpdateUser(ctx, &store.User{ID: "legacy", Username: "jürgen", Role: "user", Status: status, SSOProvider: "scim", SSOSubject: "j"}); err != nil {
			t.Fatal(err)
		}
		if u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "legacy", Username: "jürgen", Email: status + "@example.com", KeepStatus: true, Active: true}); err != nil || u.Status != status || u.Username != "jürgen" || u.Email != status+"@example.com" {
			t.Fatalf("edit of a %s account with an older username: %+v %v", status, u, err)
		}
		if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "legacy", Username: "jörgen", KeepStatus: true}); !errors.Is(err, store.ErrInvalidUsername) {
			t.Fatalf("new invalid username on a %s account: %v", status, err)
		}
	}
	if u, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "legacy", Username: "jurgen", KeepStatus: true}); err != nil || u.Username != "jurgen" || u.Status != "paused" {
		t.Fatalf("older username made valid: %+v %v", u, err)
	}
}

// A login that read the account before its stored totp_enabled changed must not get a session after it.
func TestSessionRefusedWhenMFAChangedSinceLogin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.Users().CreateUser(ctx, &store.User{ID: "m", Username: "m", PasswordHash: "h", Role: "user", Status: "active", TOTPSecretEnc: "sealed", RecoveryCodesHash: "[]"}); err != nil {
		t.Fatal(err)
	}
	seen, err := st.Users().GetUserByID(ctx, "m") // the login's view: totp_enabled off
	if err != nil || seen.TOTPEnabled {
		t.Fatal(seen, err)
	}
	changed := *seen
	changed.TOTPEnabled = true
	if err = st.Users().UpdateUser(ctx, &changed); err != nil {
		t.Fatal(err)
	}
	sess := &store.Session{TokenHash: "late", UserID: "m", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
	if err = st.Sessions().CreateSession(ctx, sess, seen.PasswordHash, seen.TOTPEnabled); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session issued after totp_enabled changed: %v", err)
	}
	if err = st.Sessions().CreateSession(ctx, sess, "h", true); err != nil {
		t.Fatalf("session for the current totp_enabled refused: %v", err)
	}
}
