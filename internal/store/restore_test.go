package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// restoreStore includes both content authorization and each kind of persisted access grant.
func restoreStore(t *testing.T) (*SQLStore, drive.File) {
	t.Helper()
	ctx := context.Background()
	st, err := Open(ctx, config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "drive.db")}, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := st.(*SQLStore)
	u := &User{ID: "owner", Username: "owner", PasswordHash: "retained-password-hash", Role: "user", Status: "active", SSOProvider: "local"}
	if err := s.Users().CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	ws, err := s.Drive().EnsurePersonalWorkspace(ctx, u.ID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := s.Drive().Publish(ctx, u.ID, drive.File{Workspace: ws, Name: "retained.txt"}, drive.Version{Blob: "blob", Size: 4, Digest: strings.Repeat("a", 64), Sealed: true}, 0)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.Sessions().CreateSession(ctx, &Session{TokenHash: "session", UserID: u.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, u.PasswordHash, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Sessions().CreateMFAChallenge(ctx, &MFAChallenge{TokenHash: "challenge", UserID: u.ID, ExpiresAt: now.Add(time.Hour)}, u.PasswordHash); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO groups(id,display_name,created_at,updated_at) VALUES('g','Group',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		`INSERT INTO group_members VALUES('g','owner')`,
		`INSERT INTO drive_grants VALUES('` + ws + `','g','reader')`,
		`INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('share','` + ws + `','file','` + f.ID + `','user','owner','reader','owner','now')`,
		`INSERT INTO drive_app_passwords(id,user_id,name,hash,created,scope) VALUES('dav','owner','DAV','dav-hash','now','dav'),('agent','owner','Agent','agent-hash','now','mcp:read')`,
		`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used) VALUES('device','owner','Desktop','linux','device-hash','now',1)`,
		`INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires,used) VALUES('code','owner','Desktop','linux','challenge',1,0)`,
		`INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires) VALUES('service','owner','` + ws + `','Service','reader','service-hash',1)`,
		`INSERT INTO drive_links(id,workspace,resource_kind,resource_id,role,scope,token_hash,created_by,created) VALUES('org','` + ws + `','file','` + f.ID + `','reader','org','org-hash','owner','now'),('guest','` + ws + `','file','` + f.ID + `','reader','guest','guest-hash','owner','now')`,
		`INSERT INTO drive_link_users VALUES('org','owner','now')`,
		`INSERT INTO session_ends(token_hash,user_id,created_at,reason,ended_at) VALUES('ended','owner',CURRENT_TIMESTAMP,'expired',CURRENT_TIMESTAMP)`,
		`INSERT INTO drive_editor_sessions(id,file_id,revision,user_id,token_hash,expires) VALUES('editor','` + f.ID + `',1,'owner','editor-hash',1)`,
		`INSERT INTO drive_editor_documents(key,file_id,base_revision,current_revision,closed) VALUES('document','` + f.ID + `',1,1,false)`,
		`INSERT INTO drive_editor_saves(key,digest,revision) VALUES('document','digest',1)`,
		`INSERT INTO drive_upload_sessions(id,owner,workspace,parent,name,name_hmac,file,expected,size,expires) VALUES('upload','owner','` + ws + `','','upload','name-hash','',0,4,1)`,
		`INSERT INTO drive_upload_segments VALUES('upload',0,'segment',4)`,
		`INSERT INTO drive_upload_receipts(session,owner,workspace,parent,name,file,revision,saved,ticket,token_hash,pairing) VALUES('saved','owner','` + ws + `','','n','` + f.ID + `',1,1,'ticket-0','spent-hash','pairing')`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := s.Settings().SetSetting(ctx, "backup_interval_sec", "3600"); err != nil {
		t.Fatal(err)
	}
	if err := s.Settings().SetSetting(ctx, "installer.integration", "retained-config-reference"); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{drive.OrgsFreshUntil, ErasedSince, config.ReplicaConfigSetting} {
		if err := s.Settings().SetSetting(ctx, key, "99999999999"); err != nil {
			t.Fatal(err)
		}
	}
	return s, f
}

func TestResetAfterRestore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, file := restoreStore(t)
	if _, err := s.db.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=5,grant_expires=99999999999,report_inflight=1`); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if err := s.ResetAfterRestore(ctx); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"sessions", "session_ends", "mfa_challenges", "drive_app_passwords", "drive_devices", "drive_device_codes", "drive_service_tokens", "drive_links", "drive_link_users", "drive_editor_sessions", "drive_editor_documents", "drive_editor_saves", "drive_upload_sessions", "drive_upload_segments", "drive_upload_receipts"} {
			var n int
			if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s contains restored grants: %d, %v", table, n, err)
			}
		}
		got, err := s.Drive().File(ctx, "owner", file.ID, 1)
		if err != nil || got.Name != file.Name || got.Digest != file.Digest || got.Size != file.Size || got.Revision != file.Revision {
			t.Fatalf("content or owner access changed: %+v, %v", got, err)
		}
		for _, table := range []string{"groups", "group_members", "drive_grants", "drive_shares", "drive_personal_workspaces", "drive_versions"} {
			var n int
			if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil || n != 1 {
				t.Errorf("%s lost retained data: %d, %v", table, n, err)
			}
		}
		u, err := s.Users().GetUserByID(ctx, "owner")
		if err != nil || u.PasswordHash != "retained-password-hash" || u.MustChangePassword {
			t.Fatalf("account credentials changed: %+v, %v", u, err)
		}
		if value, err := s.Settings().GetSetting(ctx, "installer.integration"); err != nil || value != "retained-config-reference" {
			t.Fatal("integration configuration changed", value, err)
		}
		var grants int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_orgs WHERE grant_ceiling IS NOT NULL OR grant_expires<>0 OR report_inflight<>0`).Scan(&grants); err != nil || grants != 0 {
			t.Fatal("a restore kept storage grants", grants, err)
		}
		for _, key := range []string{drive.OrgsFreshUntil, ErasedSince, config.ReplicaConfigSetting} {
			if value, err := s.Settings().GetSetting(ctx, key); err == nil || value != "" {
				t.Fatal("a restore kept "+key, value, err)
			}
		}
		if value, err := s.Settings().GetSetting(ctx, "backup_interval_sec"); err != nil || value != "0" {
			t.Fatal("restored copy keeps depositing on schedule", value, err)
		}
		var audits int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_records WHERE action='system.restore_reset' AND user_id='system'`).Scan(&audits); err != nil || audits != attempt {
			t.Fatal("missing reset audit", audits, err)
		}
	}
}

func TestResetAfterRestoreRollsBackOnFailure(t *testing.T) {
	t.Parallel()
	s, _ := restoreStore(t)
	if _, err := s.db.Exec(`CREATE TRIGGER refuse_restore_reset BEFORE DELETE ON drive_devices BEGIN SELECT RAISE(ABORT,'fixture reset failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetAfterRestore(context.Background()); err == nil {
		t.Fatal("failed reset returned success")
	}
	for table, want := range map[string]int{"sessions": 1, "mfa_challenges": 1, "drive_app_passwords": 2, "drive_devices": 1} {
		var got int
		if err := s.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&got); err != nil || got != want {
			t.Fatal("reset did not roll back", table, got, err)
		}
	}
	var audits int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM audit_records WHERE action='system.restore_reset'`).Scan(&audits); err != nil || audits != 0 {
		t.Fatal("failed reset was audited as success", audits, err)
	}
}

func TestRestoreClearsStagedSuiteFeedAndCursor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "drive.db"), Tenancy: "multi", StaffOrg: "00000000-0000-4000-8000-000000000001"}
	st, err := Open(ctx, cfg, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := st.Drive()
	g := suitedir.GroupChange{OrgID: cfg.StaffOrg, Revision: 1, Group: suitedir.Group{ID: "staged", Name: "Staged", Slug: "staged", State: suitedir.GroupActive, Members: []string{"late"}}}
	var start drive.SuiteFeedCursor
	cursor := drive.SuiteFeedCursor{Position: "1.staged", Generation: "epoch"}
	if err := d.StageSuiteFeed(ctx, start, cursor, []suitedir.GroupChange{g}); err != nil {
		t.Fatal(err)
	}
	if err := d.StageSuiteFeed(ctx, start, drive.SuiteFeedCursor{Generation: "stale"}, nil); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("stale fetch advanced the cursor: %v", err)
	}
	if err := st.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := d.SuiteFeedCursor(ctx); err != nil || got != start {
		t.Fatalf("restored Drive retained group cursor %+v: %v", got, err)
	}
	if err := d.ReconcileSuiteFeed(ctx, start); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.(*SQLStore).db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_suite_groups`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("old staged group survived restore: %d, %v", n, err)
	}
}

// A restore ends every link, but not what was final when the backup was made: such a device still
// hears that it is to erase its files. A disabled account may be active again, so its devices don't.
func TestRestoreKeepsFinalWipes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := restoreStore(t)
	now := time.Now().Unix()
	for _, q := range []string{
		`INSERT INTO drive_orgs(id,status) VALUES('gone','active')`,
		`INSERT INTO drive_ended_devices(hash,ended,wipe) VALUES('deleted-before',` + strconv.FormatInt(now, 10) + `,1)`,
		`UPDATE users SET status='inactive' WHERE id='owner'`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	for hash, d := range map[string][4]any{ // org, revoked, wipe, platform
		"confirmed": {drive.DefaultOrg, now, 1, "linux"}, "disabled": {drive.DefaultOrg, now, 3, "ios"}, "queued": {drive.DefaultOrg, now, 2, "ios"}, "unlinked": {drive.DefaultOrg, now, 0, "ios"},
		"org-gone": {"gone", 0, 0, "android"}, "org-gone-older-release": {"gone", 0, 0, "ios"}, "org-gone-computer": {"gone", 0, 0, "macos"}, "browser": {drive.DefaultOrg, now, 1, drive.VaultBrowserPlatform},
	} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used,revoked_at,wipe) VALUES(?,'owner',?,'Phone',?,?,'now',?,?,?)`, hash, d[0], d[3], hash, now, d[1], d[2]); err != nil {
			t.Fatal(hash, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE drive_orgs SET status='deleted' WHERE id='gone'`); err != nil {
		t.Fatal(err)
	}
	// What reading that deletion says to the org's phones (drive endGoneOrg).
	if _, err := s.db.ExecContext(ctx, `UPDATE drive_devices SET wipe=1,revoked_at=? WHERE hash='org-gone'`, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetAfterRestore(ctx); err != nil {
		t.Fatal(err)
	}
	var kept string
	if err := s.db.QueryRowContext(ctx, `SELECT group_concat(hash||' '||wipe,', ') FROM (SELECT hash,wipe FROM drive_ended_devices ORDER BY hash)`).Scan(&kept); err != nil || kept != "confirmed 1, deleted-before 1, org-gone 1, org-gone-older-release 1" {
		t.Fatalf("kept %q, %v", kept, err)
	}
}
