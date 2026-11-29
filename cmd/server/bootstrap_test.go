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

// F2: an empty multi-tenant database gets its administrator, in the staff org.
func TestBootstrapAdminMultiTenantStaffOrg(t *testing.T) {
	t.Setenv("KY_ADMIN_PASSWORD", "")
	cfg := multiBootstrapConfig(t)
	st := bootstrapStore(t, cfg)
	if err := bootstrapAdmin(t.Context(), t.TempDir(), st); err != nil {
		t.Fatal(err)
	}
	if orgs := adminOrgs(t, cfg); len(orgs) != 1 || orgs[0] != bootstrapStaff {
		t.Fatalf("admin orgs %v, want the staff org", orgs)
	}
}

// F2: replicas starting together on one empty database create exactly one administrator,
// and none of them fails.
func TestBootstrapAdminTwoReplicasEmptyDatabase(t *testing.T) {
	t.Setenv("KY_ADMIN_PASSWORD", "")
	cfg := multiBootstrapConfig(t)
	replicas := []store.Store{bootstrapStore(t, cfg), bootstrapStore(t, cfg)}
	db := testdb.Open(t, cfg)
	for round := range 8 {
		if _, err := db.ExecContext(t.Context(), `DELETE FROM users`); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		errs := make([]error, len(replicas))
		dirs := []string{t.TempDir(), t.TempDir()}
		var wg sync.WaitGroup
		for i, st := range replicas {
			wg.Go(func() {
				<-start
				errs[i] = bootstrapAdmin(t.Context(), dirs[i], st)
			})
		}
		close(start)
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if orgs := adminOrgs(t, cfg); len(orgs) != 1 || orgs[0] != bootstrapStaff {
			t.Fatalf("round %d: admin orgs %v, want one in the staff org", round, orgs)
		}
		files := 0
		for _, d := range dirs {
			if _, err := os.Stat(filepath.Join(d, "initial-admin-password")); err == nil {
				files++
			}
		}
		if files != 1 {
			t.Fatalf("round %d: %d password files, want the creator's only", round, files)
		}
	}
}

// The live test cell pre-seeded a disabled staff administrator to get past F2. That
// database still starts, creates nothing, and init-admin's reset revives the row.
func TestBootstrapAdminKeepsPreSeededStaffAdmin(t *testing.T) {
	t.Setenv("KY_ADMIN_PASSWORD", "")
	cfg := multiBootstrapConfig(t)
	st := bootstrapStore(t, cfg)
	now := time.Now().UTC()
	if _, err := testdb.Open(t, cfg).ExecContext(t.Context(), `INSERT INTO users(id,username,role,status,org_id,created_at,updated_at) VALUES('usr_seeded','admin','admin','inactive',?,?,?)`, bootstrapStaff, now, now); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := bootstrapAdmin(t.Context(), dir, st); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.Users().CountUsers(t.Context()); n != 1 {
		t.Fatalf("%d users, want the pre-seeded one only", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "initial-admin-password")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("password file written for a database with an account: %v", err)
	}
	if err := st.Users().ResetAdminPassword(t.Context(), "usr_seeded", "hash"); err != nil {
		t.Fatal(err)
	}
	if u, err := st.Users().GetUserByID(t.Context(), "usr_seeded"); err != nil || u.Status != "active" {
		t.Fatalf("pre-seeded admin %+v, %v", u, err)
	}
}
