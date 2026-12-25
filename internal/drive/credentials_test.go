package drive_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

func TestSweepOrphansKeepsReferencedAndFreshFiles(t *testing.T) {
	t.Parallel()
	st, w, root := fixture(t)
	ctx := context.Background()
	d := st.Drive()
	kept := blob(t, root, "kept")
	if _, err := d.Publish(ctx, "worker", drive.File{Workspace: w.ID, Name: "a.txt"}, kept, 0); err != nil {
		t.Fatal(err)
	}
	orphan, fresh := blob(t, root, "orphan"), blob(t, root, "in flight")
	old := time.Now().Add(-2 * time.Hour)
	touch := func(name string, at time.Time) string {
		p := filepath.Join(root, name)
		if _, err := os.Stat(p); err != nil {
			if err = os.WriteFile(p, []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	touch(kept.Blob, old)
	touch(orphan.Blob, old)
	touch(".upload-stale", old)
	touch(".upload-fresh", time.Now())
	touch("notes.txt", old)
	n, err := d.SweepOrphans(ctx, objects.Dir(root), time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("removed %d: %v", n, err)
	}
	for name, want := range map[string]bool{kept.Blob: true, fresh.Blob: true, ".upload-fresh": true, "notes.txt": true, orphan.Blob: false, ".upload-stale": false} {
		if _, err := os.Stat(filepath.Join(root, name)); (err == nil) != want {
			t.Errorf("%s present=%v, want %v", name, err == nil, want)
		}
	}
}

// After a restore nothing that no row names is deleted before somebody released that very restore.
func TestSweepOrphansWaitsAfterARestore(t *testing.T) {
	t.Parallel()
	st, _, root := fixture(t)
	ctx, d := t.Context(), st.Drive()
	orphan := filepath.Join(root, blob(t, root, "saved after the backup").Blob)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(orphan, old, old); err != nil {
		t.Fatal(err)
	}
	if err := d.ReleaseFiles(ctx, "20261225-01", "no need"); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Fatalf("released without a hold: %v", err)
	}
	if err := st.Settings().SetSetting(ctx, "file_clean_up_held", "20261225-01"); err != nil {
		t.Fatal(err)
	}
	if err := d.ReleaseFiles(ctx, "20261224-01", "no need"); err == nil || !strings.Contains(err.Error(), "20261225-01") {
		t.Fatalf("released by another restore's label: %v", err)
	}
	if n, err := d.SweepOrphans(ctx, objects.Dir(root), time.Hour); n != 0 || !errors.Is(err, drive.ErrFilesHeld) || !strings.Contains(err.Error(), "20261225-01") {
		t.Fatalf("held: removed %d, %v", n, err)
	}
	if _, err := os.Stat(orphan); err != nil {
		t.Fatal(err)
	}
	if err := d.ReleaseFiles(ctx, "20261225-01", "all of it is back"); err != nil {
		t.Fatal(err)
	}
	if n, err := d.SweepOrphans(ctx, objects.Dir(root), time.Hour); n != 1 || err != nil {
		t.Fatalf("released: removed %d, %v", n, err)
	}
}

func TestQuotaUsageUsesWorkspaceIndex(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "EXPLAIN QUERY PLAN")
	st, w, _ := fixture(t)
	plan, err := drive.QueryPlan(context.Background(), st.Drive(), drive.UsedQuery, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(plan, "\n"); !strings.Contains(joined, "drive_files_workspace") {
		t.Fatalf("usage scans drive_files:\n%s", joined)
	}
}

func TestGlobalTrashRetention(t *testing.T) {
	t.Parallel()
	d, w, root := managerFixture(t)
	ctx := context.Background()
	mine, err := d.EnsurePersonalWorkspace(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	trashed := func(workspace, name string) drive.File {
		f, err := d.Publish(ctx, "worker", drive.File{Workspace: workspace, Name: name}, blob(t, root, name), 0)
		if err != nil {
			t.Fatal(err)
		}
		if err = d.SetTrash(ctx, "worker", f.ID, 1, true); err != nil {
			t.Fatal(err)
		}
		return f
	}
	exists := func(f drive.File) bool {
		n, _ := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_files WHERE id=?`, f.ID)
		return n == 1
	}
	day := 24 * time.Hour
	personal := trashed(mine, "p.txt")
	shared := trashed(w.ID, "s.txt")
	if _, err = d.ApplyRetention(ctx, time.Now().Add(365*day), 0); err != nil || !exists(personal) || !exists(shared) {
		t.Fatalf("0 purged: %v", err)
	}
	if _, err = d.ApplyRetention(ctx, time.Now().Add(89*day), 90); err != nil || !exists(personal) {
		t.Fatalf("purged at 89 days: %v", err)
	}
	if err = d.SetRetention(ctx, "admin", w.ID, 200, 0); err != nil {
		t.Fatal(err)
	}
	if _, err = d.ApplyRetention(ctx, time.Now().Add(91*day), 90); err != nil || exists(personal) {
		t.Fatalf("personal trash kept past 90 days: %v", err)
	}
	if !exists(shared) {
		t.Fatal("workspace trash_days 200 did not override the global 90")
	}
	if err = d.SetRetention(ctx, "admin", w.ID, 10, 0); err != nil {
		t.Fatal(err)
	}
	open := trashed(mine, "open.txt")
	if err = drive.ExecSQL(ctx, d, `INSERT INTO drive_editor_sessions(id,file_id,revision,user_id,token_hash,expires,revoked) VALUES('undropped',?,1,'worker','',0,true)`, open.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = d.ApplyRetention(ctx, time.Now().Add(11*day), 90); err != nil || exists(shared) {
		t.Fatalf("workspace trash_days 10 did not override the global 90: %v", err)
	}
	// Euro-Office is removed (D10): a leftover undropped editor row no longer holds the purge back.
	if _, err = d.ApplyRetention(ctx, time.Now().Add(91*day), 90); err != nil || exists(open) {
		t.Fatalf("a leftover editor row held the purge back: %v", err)
	}
}

// Credentials are issued only while the browser sign-in that asked for them is live: a request
// authenticated before a logout or password reset cannot mint one after it.
func TestCredentialsNeedALiveLogin(t *testing.T) {
	t.Parallel()
	st, w, _ := fixture(t)
	d := st.Drive()
	managers(t, d, w)
	if err := drive.ExecSQL(context.Background(), d, `INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('live','worker','','',CURRENT_TIMESTAMP,'2999-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	folder, err := d.AddFolder(context.Background(), "worker", w.ID, "", "shared")
	if err != nil {
		t.Fatal(err)
	}
	challenge := challengeOf(verifier)
	mint := map[string]func(context.Context) error{
		"guest link": func(ctx context.Context) error {
			_, _, err := d.CreateGuestLink(ctx, "worker", "folder", folder.ID, inDays(1), "", false, week)
			return err
		},
		"service token": func(ctx context.Context) error {
			_, err := d.CreateServiceToken(ctx, "worker", w.ID, "Robot", "reader", "svc-"+time.Now().String())
			return err
		},
		"device link": func(ctx context.Context) error {
			_, err := d.ApproveLink(ctx, "worker", "Laptop", "linux", challenge, "http://127.0.0.1:8080/cb")
			return err
		},
	}
	for name, f := range mint {
		if err := f(drive.WithLogin(context.Background(), drive.Login{TokenHash: "ended"})); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s minted through an ended sign-in: %v", name, err)
		}
		if err := f(drive.WithLogin(context.Background(), drive.Login{TokenHash: "live"})); err != nil {
			t.Errorf("%s through a live sign-in: %v", name, err)
		}
	}
}

// A password reset or replacement ends the credentials that outlive a password: service
// tokens and linked computers stop at once, as sessions do.
func TestPasswordChangeRevokesCredentials(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]func(store.Store) error{
		"forced replacement": func(st store.Store) error {
			return st.Users().CompletePasswordChange(ctx, "worker", "old", "new", "")
		},
		"operator reset": func(st store.Store) error {
			return st.Users().ResetAdminPassword(ctx, "worker", "reset")
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, w, _ := fixture(t)
			d := st.Drive()
			managers(t, d, w)
			code, err := d.ApproveLink(signedIn(t, d, "worker"), "worker", "Laptop", "linux", challengeOf(verifier), "http://127.0.0.1:8080/cb")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.CreateServiceToken(ctx, "worker", w.ID, "sync", "editor", "service-secret"); err != nil {
				t.Fatal(err)
			}
			if err = drive.ExecSQL(ctx, d, `UPDATE users SET sso_provider='local',password_hash='old',must_change_password=true WHERE id='worker'`); err != nil {
				t.Fatal(err)
			}
			token := "kyd_device"
			if err = drive.ExecSQL(ctx, d, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used) VALUES('dev','worker','pc','linux',?,'2026-01-01',?)`, drive.TokenHash(token), time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if _, _, err = d.ServiceToken(ctx, "service-secret"); err != nil {
				t.Fatal(err)
			}
			if _, err = d.DeviceUser(ctx, token, anyKey); err != nil {
				t.Fatal(err)
			}
			if err = change(st); err != nil {
				t.Fatal(err)
			}
			if _, _, err = d.RedeemLink(ctx, code, verifier, devKey); !errors.Is(err, drive.ErrDenied) {
				t.Fatalf("a computer link approved before the reset was redeemed after it: %v", err)
			}
			if _, _, err = d.ServiceToken(ctx, "service-secret"); !errors.Is(err, drive.ErrDenied) {
				t.Fatalf("service token survived: %v", err)
			}
			var wipe drive.ErrDeviceRevoked
			if _, err = d.DeviceUser(ctx, token, anyKey); !errors.As(err, &wipe) || wipe.Wipe {
				t.Fatalf("device survived or was wiped: %v", err)
			}
		})
	}
}

// Q3: guest links are session-outliving credentials. A password replacement, operator reset or
// directory deactivation revokes the account's guest links, and reactivation does not bring them
// back.
func TestAccountSecurityRevokesGuestLinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	local := func(st store.Store) error {
		return drive.ExecSQL(ctx, st.Drive(), `UPDATE users SET sso_provider='local',password_hash='old',must_change_password=true WHERE id='worker'`)
	}
	for name, change := range map[string]func(store.Store) error{
		"forced replacement": func(st store.Store) error {
			if err := local(st); err != nil {
				return err
			}
			return st.Users().CompletePasswordChange(ctx, "worker", "old", "new", "")
		},
		"operator reset": func(st store.Store) error {
			if err := local(st); err != nil {
				return err
			}
			return st.Users().ResetAdminPassword(ctx, "worker", "reset")
		},
		"deactivation and reactivation": func(st store.Store) error {
			for _, active := range []bool{false, true} {
				if _, err := st.Users().ApplyDirectoryUser(ctx, &store.DirectoryUser{ID: "worker", Username: "worker", Active: active}); err != nil {
					return err
				}
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, w, _ := fixture(t)
			d := st.Drive()
			managers(t, d, w)
			folder, err := d.AddFolder(ctx, "worker", w.ID, "", "Out")
			if err != nil {
				t.Fatal(err)
			}
			_, guest, err := d.CreateGuestLink(ctx, "worker", "folder", folder.ID, time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.GuestView(ctx, guest, "", ""); err != nil {
				t.Fatal(err)
			}
			if err = change(st); err != nil {
				t.Fatal(err)
			}
			if _, err = d.GuestView(ctx, guest, "", ""); !errors.Is(err, drive.ErrNotFound) {
				t.Fatalf("guest link survived: %v", err)
			}
		})
	}
}

// The request's old login was authenticated before reset, but issuance resumes only after
// reset committed. The request must not leave a new credential behind the revocation.
func TestGuestLinkIssuanceAfterPasswordReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, w, _ := fixture(t)
	d := st.Drive()
	managers(t, d, w)
	folder, err := d.AddFolder(ctx, "worker", w.ID, "", "shared")
	if err != nil {
		t.Fatal(err)
	}
	if err := drive.ExecSQL(ctx, d, `UPDATE users SET sso_provider='local',password_hash='old' WHERE id='worker'`); err != nil {
		t.Fatal(err)
	}
	if err := drive.ExecSQL(ctx, d, `INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('old-login','worker','','',CURRENT_TIMESTAMP,'2999-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	admitted := drive.WithLogin(ctx, drive.Login{TokenHash: "old-login"})
	if err := st.Users().ResetAdminPassword(ctx, "worker", "replacement"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.CreateGuestLink(admitted, "worker", "folder", folder.ID, inDays(1), "", false, week); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("old request issued a guest link after password reset: %v", err)
	}
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_links WHERE created_by='worker' AND scope='guest' AND revoked=0`); err != nil || n != 0 {
		t.Fatalf("unrevoked guest links after refused issuance: count=%d err=%v", n, err)
	}
	if err := drive.ExecSQL(ctx, d, `INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES('fresh-login','worker','','',CURRENT_TIMESTAMP,'2999-01-01 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	fresh := drive.WithLogin(ctx, drive.Login{TokenHash: "fresh-login"})
	if _, _, err := d.CreateGuestLink(fresh, "worker", "folder", folder.ID, inDays(1), "", false, week); err != nil {
		t.Fatalf("fresh login cannot create a guest link: %v", err)
	}
}
