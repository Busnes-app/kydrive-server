package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

func TestInitialAdminPasswordFileIsPrivateAndWriteOnce(t *testing.T) {
	dir := t.TempDir()
	path, err := writeInitialAdminPassword(dir, "generated-secret")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, err %v", info.Mode(), err)
	}
	if b, _ := os.ReadFile(path); string(b) != "generated-secret\n" {
		t.Fatalf("content %q", b)
	}
	if _, err := writeInitialAdminPassword(dir, "second"); err == nil {
		t.Fatal("overwrote an existing password file")
	}
	if b, _ := os.ReadFile(path); string(b) != "generated-secret\n" {
		t.Fatal("existing password file changed")
	}
}

const bootstrapStaff = "00000000-0000-0000-0000-000000000099"

func bootstrapStore(t *testing.T, cfg config.DatabaseConfig) store.Store {
	t.Helper()
	st, err := store.Open(t.Context(), cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func multiBootstrapConfig(t *testing.T) config.DatabaseConfig {
	t.Helper()
	if !testdb.Postgres() {
		t.Skip("multi-tenant mode runs on PostgreSQL")
	}
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg = "multi", bootstrapStaff
	return cfg
}

func adminOrgs(t *testing.T, cfg config.DatabaseConfig) []string {
	t.Helper()
	rows, err := testdb.Open(t, cfg).QueryContext(t.Context(), `SELECT org_id FROM users WHERE role='admin' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var orgs []string
	for rows.Next() {
		var org string
		if err := rows.Scan(&org); err != nil {
			t.Fatal(err)
		}
		orgs = append(orgs, org)
	}
	return orgs
}

func TestBootstrapAdminSingleTenantDefaultOrg(t *testing.T) {
	t.Setenv("KY_ADMIN_PASSWORD", "")
	cfg := testdb.Config(t)
	st, dir := bootstrapStore(t, cfg), t.TempDir()
	if err := bootstrapAdmin(t.Context(), dir, st); err != nil {
		t.Fatal(err)
	}
	u, err := st.Users().GetUserByUsername(t.Context(), "admin")
	if err != nil || u.Role != "admin" || !u.MustChangePassword {
		t.Fatalf("bootstrap admin %+v, %v", u, err)
	}
	if orgs := adminOrgs(t, cfg); len(orgs) != 1 || orgs[0] != drive.DefaultOrg {
		t.Fatalf("admin orgs %v, want the default org", orgs)
	}
	if _, err := os.Stat(filepath.Join(dir, "initial-admin-password")); err != nil {
		t.Fatal(err)
	}
	// A second start creates nothing and leaves the password file alone.
	if err := bootstrapAdmin(t.Context(), t.TempDir(), st); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Users().CountUsers(t.Context()); n != 1 {
		t.Fatalf("%d users after a second start", n)
	}
}

// An empty multi-tenant database stays empty at a start: no local administrator and no password
// file, also when replicas start together. KyIdentity makes the administrators.
func TestMultiTenantStartMakesNoAccount(t *testing.T) {
	t.Setenv("KY_ADMIN_PASSWORD", "SuperSecretPass123!")
	cfg := multiBootstrapConfig(t)
	dir := t.TempDir()
	startTogether(t, dir, bootstrapStore(t, cfg), bootstrapStore(t, cfg))
	if n, err := bootstrapStore(t, cfg).Users().CountUsers(t.Context()); err != nil || n != 0 {
		t.Fatalf("%d accounts, %v", n, err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("files written: %v, %v", left, err)
	}
}

func startTogether(t *testing.T, dir string, replicas ...store.Store) {
	t.Helper()
	errs := make([]error, len(replicas))
	var wg sync.WaitGroup
	for i, st := range replicas {
		wg.Go(func() { errs[i] = bootstrapAdmin(t.Context(), dir, st) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// Local accounts an earlier release or a restored database left end at a multi-tenant start:
// disabled, their sessions gone, each audited once however many replicas start. They are not
// deleted, directory accounts are untouched, and no operator command brings a role back.
func TestMultiTenantStartEndsLocalAccounts(t *testing.T) {
	cfg := multiBootstrapConfig(t)
	st := bootstrapStore(t, cfg)
	db := testdb.Open(t, cfg)
	now := time.Now().UTC()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range [][3]string{{"usr_admin", "local", "active"}, {"usr_off", "local", "inactive"}, {"usr_person", "kysignon", "active"}} {
		exec(`INSERT INTO users(id,username,role,status,sso_provider,sso_subject,org_id,created_at,updated_at) VALUES(?,?,'admin',?,?,?,?,?,?)`, u[0], u[0], u[2], u[1], "sub-"+u[0], bootstrapStaff, now, now)
		if u[2] != "active" {
			continue
		}
		if err := st.Sessions().CreateSession(t.Context(), &store.Session{TokenHash: "h-" + u[0], UserID: u[0], ExpiresAt: now.Add(time.Hour), CreatedAt: now}, "", false); err != nil {
			t.Fatal(err)
		}
	}
	startTogether(t, t.TempDir(), st, bootstrapStore(t, cfg))
	startTogether(t, t.TempDir(), st)
	for id, want := range map[string]string{"usr_admin": "inactive", "usr_off": "inactive", "usr_person": "active"} {
		if u, err := st.Users().GetUserByID(t.Context(), id); err != nil || u.Status != want || u.Role != "admin" {
			t.Errorf("%s: %+v, %v, want %s", id, u, err, want)
		}
	}
	count := func(q string) (n int) {
		t.Helper()
		if err := db.QueryRowContext(t.Context(), q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if a, b := count(`SELECT COUNT(*) FROM sessions WHERE user_id='usr_admin'`), count(`SELECT COUNT(*) FROM sessions WHERE user_id='usr_person'`); a != 0 || b != 1 {
		t.Errorf("sessions: local %d, directory %d", a, b)
	}
	if n := count(`SELECT COUNT(*) FROM audit_records WHERE action='auth.local_account_ended'`); n != 1 {
		t.Errorf("audited %d times", n)
	}
	if err := st.Users().ResetAdminPassword(t.Context(), "usr_admin", "hash"); !errors.Is(err, store.ErrIdentityRoles) {
		t.Errorf("password reset: %v", err)
	}
	if err := st.Users().SetDirectoryRole(t.Context(), "sub-usr_person", "admin"); !errors.Is(err, store.ErrIdentityRoles) {
		t.Errorf("set-directory-role: %v", err)
	}
}
