package drive_test

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/google/uuid"
)

// bruteForceOrgBytes computes the exact 7-table SUM for org to verify drive_org_usage parity.
const bruteForceOrgBytes = `SELECT
 (SELECT COALESCE(SUM(v.size),0) FROM drive_versions v JOIN drive_files f ON f.id=v.file_id JOIN drive_workspaces w ON w.id=f.workspace WHERE w.org_id=?1)
+(SELECT COALESCE(SUM(size),0) FROM drive_vault_versions WHERE org_id=?1)
+(SELECT COALESCE(SUM(x.checkpoint_size),0) FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=?1 AND (x.checkpoint_digest IS NOT NULL OR x.checkpoint_until>unixepoch()))
+(SELECT COALESCE(SUM(size),0) FROM drive_vault_uploads WHERE org_id=?1)
+(SELECT COALESCE(SUM(r.history_bytes+r.history_pending),0) FROM drive_vault_rooms r JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=?1)
+(SELECT COALESCE(SUM(u.size),0) FROM drive_upload_sessions u JOIN drive_workspaces w ON w.id=u.workspace WHERE w.org_id=?1 AND u.reserved=true)
+(SELECT COALESCE(SUM(size),0) FROM drive_public_links WHERE org_id=?1 AND released=0)`

const incrementalOrgBytes = `SELECT COALESCE((SELECT bytes FROM drive_org_usage WHERE org_id=?1),0)
+(SELECT COALESCE(SUM(x.checkpoint_size),0) FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=?1 AND x.checkpoint_digest IS NULL AND x.checkpoint_until>unixepoch())`

func TestOrgUsageParityAcrossAllSevenTables(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	ctx := o.ctx

	assertParity := func(step string) {
		t.Helper()
		for _, org := range []string{"org-a", "org-b"} {
			var want, got int64
			if err := o.db.QueryRowContext(ctx, bruteForceOrgBytes, org).Scan(&want); err != nil {
				t.Fatalf("%s (%s) brute force: %v", step, org, err)
			}
			if err := o.db.QueryRowContext(ctx, incrementalOrgBytes, org).Scan(&got); err != nil {
				t.Fatalf("%s (%s) incremental: %v", step, org, err)
			}
			if got != want {
				t.Fatalf("%s (%s): incremental orgBytes = %d, brute-force 7-table SUM = %d", step, org, got, want)
			}
		}
	}

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := o.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	assertParity("initial fixture")

	// 1. drive_versions: insert, update, delete
	f, err := o.d.Publish(ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: "parity.txt"}, o.blob(t, o.teamA.ID, strings.Repeat("a", 123)), 0)
	if err != nil {
		t.Fatal(err)
	}
	assertParity("after file publish")
	exec(`UPDATE drive_versions SET size=size+77 WHERE file_id=? AND revision=?`, f.ID, f.Revision)
	assertParity("after drive_versions size update")
	if err := o.d.SetTrash(ctx, "a1", f.ID, f.Revision, true); err != nil {
		t.Fatal(err)
	}
	if _, err := o.d.PurgeFile(ctx, "a1", f.ID); err != nil {
		t.Fatal(err)
	}
	assertParity("after file purge")

	// 2. drive_vault_versions + 3. drive_vault_uploads + 4. drive_vault_rooms + 5. drive_vault_editor_blobs
	exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a','v1','log1',1,'h1')`)
	exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a','v1','f1',1,'vb1','d1',500,'{}')`)
	assertParity("after drive_vault_versions insert")
	exec(`UPDATE drive_vault_versions SET size=650 WHERE org_id='org-a' AND vault_id='v1' AND file_id='f1' AND revision=1`)
	assertParity("after drive_vault_versions update")

	exec(`INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires) VALUES('vu1','org-a','v1','f2',1,'a1','dev1','{}',300,unixepoch()+3600)`)
	assertParity("after drive_vault_uploads insert")

	exec(`INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES('org-a','v1','f1','h1','bind1','{}')`)
	exec(`INSERT INTO drive_vault_rooms(room,binding_id,history_bytes,history_pending) VALUES('room1','bind1',100,50)`)
	assertParity("after drive_vault_rooms insert")
	exec(`UPDATE drive_vault_rooms SET history_bytes=220,history_pending=0 WHERE room='room1'`)
	assertParity("after drive_vault_rooms update")

	// Pending checkpoint (checkpoint_digest IS NULL, checkpoint_until > unixepoch()): counted via partial index, not drive_org_usage.
	exec(`INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_size,checkpoint_until,checkpoint_digest) VALUES('eb1','bind1','obj1',400,unixepoch()+600,NULL)`)
	assertParity("after pending editor checkpoint insert")
	// Commit checkpoint (checkpoint_digest IS NOT NULL, checkpoint_until = 0): moves into drive_org_usage cleanly.
	exec(`UPDATE drive_vault_editor_blobs SET checkpoint_digest='dig1',checkpoint_until=0 WHERE blob='eb1'`)
	assertParity("after committed editor checkpoint update")
	// Expired pending checkpoint (checkpoint_digest IS NULL, checkpoint_until <= unixepoch()): excluded from both.
	exec(`INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_size,checkpoint_until,checkpoint_digest) VALUES('eb2','bind1','obj2',999,unixepoch()-10,NULL)`)
	assertParity("after expired pending editor checkpoint insert")

	// Cascade delete via drive_vault_bindings (rooms + editor_blobs).
	exec(`DELETE FROM drive_vault_bindings WHERE binding_id='bind1'`)
	assertParity("after drive_vault_bindings cascade delete")

	// Cascade delete via drive_vaults (vault_versions + vault_uploads).
	exec(`DELETE FROM drive_vaults WHERE org_id='org-a' AND id='v1'`)
	assertParity("after drive_vaults cascade delete")

	// 6. drive_upload_sessions (reserved=false vs reserved=true)
	exec(`INSERT INTO drive_upload_sessions(id,owner,workspace,parent,name,name_hmac,file,expected,size,expires,reserved) VALUES('us1','a1',?,'','u1','hm1','',0,800,unixepoch()+3600,false)`, o.teamA.ID)
	assertParity("after unreserved drive_upload_sessions insert")
	exec(`UPDATE drive_upload_sessions SET reserved=true WHERE id='us1'`)
	assertParity("after drive_upload_sessions reserved=true")
	exec(`DELETE FROM drive_upload_sessions WHERE id='us1'`)
	assertParity("after drive_upload_sessions delete")

	// 7. drive_public_links (released=0 vs released=1)
	exec(`INSERT INTO drive_public_links(id,org_id,owner,size,upload_expires,created,expires,max_downloads,released) VALUES('pl1','org-a','a1',1024,unixepoch()+3600,unixepoch(),unixepoch()+86400,5,0)`)
	assertParity("after drive_public_links insert")
	exec(`UPDATE drive_public_links SET released=1 WHERE id='pl1'`)
	assertParity("after drive_public_links released=1")
	exec(`DELETE FROM drive_public_links WHERE id='pl1'`)
	assertParity("after drive_public_links delete")
}

func TestOrgUsageUpgradeBackfillFromSchema54AndIndexes(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "tests SQLite schema 54 -> 55 upgrade")
	ctx := t.Context()
	db := testdb.Open(t, testdb.Config(t))
	// Bootstrap main schema first via store/drive at schema 54.
	st, _, _ := fixture(t)
	st.Close()

	// Create a fresh SQLite DB at schema 54 directly.
	cfg := testdb.Config(t)
	db = testdb.Open(t, cfg)
	// Seed minimal users/groups tables that drive expects, then open at schema 54.
	if _, err := db.ExecContext(ctx, `
CREATE TABLE users(id TEXT PRIMARY KEY,username TEXT NOT NULL,email TEXT NOT NULL,display_name TEXT NOT NULL DEFAULT '',password_hash TEXT NOT NULL DEFAULT '',role TEXT NOT NULL DEFAULT 'user',status TEXT NOT NULL DEFAULT 'active',sso_provider TEXT NOT NULL DEFAULT 'local',sso_subject TEXT NOT NULL DEFAULT '',recovery_codes_hash TEXT NOT NULL DEFAULT '[]',created_at DATETIME DEFAULT CURRENT_TIMESTAMP,updated_at DATETIME DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE groups(id TEXT PRIMARY KEY,display_name TEXT NOT NULL,external_id TEXT NOT NULL DEFAULT '');
CREATE TABLE group_members(group_id TEXT NOT NULL,user_id TEXT NOT NULL,PRIMARY KEY(group_id,user_id));
CREATE TABLE audit_records(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,action TEXT NOT NULL,resource TEXT NOT NULL,details TEXT NOT NULL DEFAULT '',ip_address TEXT NOT NULL DEFAULT '',created_at DATETIME DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE server_settings(key TEXT PRIMARY KEY,value TEXT NOT NULL,updated_at DATETIME DEFAULT CURRENT_TIMESTAMP);
CREATE TABLE sessions(token_hash TEXT PRIMARY KEY,user_id TEXT NOT NULL,expires_at DATETIME NOT NULL,sso_sid TEXT NOT NULL DEFAULT '',created_at DATETIME DEFAULT CURRENT_TIMESTAMP,hard_expires_at DATETIME);
CREATE TABLE session_logouts(token_hash TEXT PRIMARY KEY,expires_at DATETIME NOT NULL);
CREATE TABLE sso_logouts(sid TEXT NOT NULL,org_id TEXT NOT NULL DEFAULT '',expires_at DATETIME NOT NULL,PRIMARY KEY(sid,org_id));
CREATE TABLE sso_subject_logouts(provider TEXT NOT NULL,subject TEXT NOT NULL,cutoff DATETIME NOT NULL,expires_at DATETIME NOT NULL,PRIMARY KEY(provider,subject));
INSERT INTO users(id,username,email) VALUES('u1','u1','u1@example.com');
`); err != nil {
		t.Fatal(err)
	}
	d54, err := drive.OpenAt(ctx, db, testdb.Key, 54)
	if err != nil {
		t.Fatalf("OpenAt 54: %v", err)
	}
	ws, err := d54.EnsurePersonalWorkspace(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := d54.Publish(ctx, "u1", drive.File{Workspace: ws, Name: "pre-upgrade.bin"}, blob(t, root, strings.Repeat("z", 777)), 0); err != nil {
		t.Fatal(err)
	}
	// Now upgrade to latest (schema 55).
	if _, err := drive.New(ctx, db, testdb.Key); err != nil {
		t.Fatalf("upgrade to 55: %v", err)
	}
	var bytes int64
	if err := db.QueryRowContext(ctx, `SELECT bytes FROM drive_org_usage WHERE org_id=?`, drive.DefaultOrg).Scan(&bytes); err != nil {
		t.Fatalf("read backfilled drive_org_usage: %v", err)
	}
	if bytes != 777 {
		t.Fatalf("backfilled bytes = %d, want 777", bytes)
	}
	// Verify all 5 new schema 55 indexes exist.
	for _, want := range []string{
		"drive_vault_feed_epoch_link",
		"drive_public_links_blob",
		"drive_unresolved_writes_org",
		"drive_completions_org",
		"drive_vault_editor_blobs_pending",
	} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, want).Scan(&n); err != nil || n != 1 {
			t.Fatalf("index %s missing after schema 55 upgrade (n=%d, err=%v)", want, n, err)
		}
	}
}

func TestDeviceKeyCacheReusesParsedKey(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	ctx := t.Context()

	priv, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	code, err := d.ApprovePhone(signedIn(t, d, "worker"), "worker")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := d.RedeemPhone(ctx, code, "Bench Phone", "android", priv.Public().Bytes())
	if err != nil {
		t.Fatal(err)
	}

	var ptr1, ptr2 *drive.DeviceKey
	p1, err := d.DeviceAuth(ctx, token, func(_ string, k *drive.DeviceKey) error {
		ptr1 = k
		return nil
	})
	if err != nil || p1.UserID != "worker" || p1.DeviceID == "" || p1.OrgID == "" {
		t.Fatalf("first DeviceAuth: p=%+v err=%v", p1, err)
	}
	p2, err := d.DeviceAuth(ctx, token, func(_ string, k *drive.DeviceKey) error {
		ptr2 = k
		return nil
	})
	if err != nil || p2 != p1 {
		t.Fatalf("second DeviceAuth: p=%+v err=%v", p2, err)
	}
	if ptr1 == nil || ptr1 != ptr2 {
		t.Fatalf("expected DeviceAuth to reuse cached *DeviceKey pointer (%p vs %p)", ptr1, ptr2)
	}

	// Changing the stored pubkey in DB must miss the cache and parse the new key.
	priv2, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := drive.ExecSQL(ctx, d, `UPDATE drive_devices SET pubkey=? WHERE id=?`, base64.StdEncoding.EncodeToString(priv2.Public().Bytes()), p1.DeviceID); err != nil {
		t.Fatal(err)
	}
	var ptr3 *drive.DeviceKey
	if _, err := d.DeviceAuth(ctx, token, func(_ string, k *drive.DeviceKey) error {
		ptr3 = k
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ptr3 == nil || ptr3 == ptr1 {
		t.Fatal("expected updated pubkey to bypass old cached *DeviceKey")
	}
}

func TestChangesBatchedOrderingAndRemoved(t *testing.T) {
	t.Parallel()
	st, w, root := fixture(t)
	d := st.Drive()
	ctx := t.Context()
	if err := d.Quota(ctx, "admin", w.ID, 1<<20); err != nil {
		t.Fatal(err)
	}

	// Create 550 files (> changeBatchSize=500) and 20 folders, trash some, update some twice.
	const numFiles = 550
	const numFolders = 20
	var wantOrder []string
	var trashedFiles = map[string]bool{}
	var trashedFolders = map[string]bool{}

	for i := range numFolders {
		fld, err := d.AddFolder(ctx, "worker", w.ID, "", fmt.Sprintf("folder-%03d", i))
		if err != nil {
			t.Fatal(err)
		}
		wantOrder = append(wantOrder, "folder:"+fld.ID)
		if i%5 == 0 {
			if err := d.SetFolderTrash(ctx, "worker", fld.ID, true); err != nil {
				t.Fatal(err)
			}
			trashedFolders[fld.ID] = true
		}
	}
	for i := range numFiles {
		name := fmt.Sprintf("file-%04d.txt", i)
		f, err := d.Publish(ctx, "worker", drive.File{Workspace: w.ID, Name: name}, blob(t, root, name), 0)
		if err != nil {
			t.Fatal(err)
		}
		wantOrder = append(wantOrder, "file:"+f.ID)
		if i%50 == 0 {
			// Update again: must still appear only once at its FIRST appearance position.
			if _, err := d.Publish(ctx, "worker", drive.File{ID: f.ID, Workspace: w.ID, Name: name}, blob(t, root, name+"-v2"), 1); err != nil {
				t.Fatal(err)
			}
		} else if i%37 == 0 {
			if err := d.SetTrash(ctx, "worker", f.ID, 1, true); err != nil {
				t.Fatal(err)
			}
			trashedFiles[f.ID] = true
		}
	}

	cs, _, more, err := d.Changes(ctx, "worker", w.ID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if more {
		t.Fatal("expected all changes within limit 1000")
	}
	gotOrder := make([]string, len(cs))
	for i, c := range cs {
		gotOrder[i] = c.Kind + ":" + c.ID
		if c.Kind == "file" {
			if trashedFiles[c.ID] {
				if !c.Removed || c.File != nil {
					t.Fatalf("trashed file %s not marked removed: %+v", c.ID, c)
				}
			} else if c.Removed || c.File == nil || !strings.HasPrefix(c.File.Name, "file-") {
				t.Fatalf("live file %s malformed: %+v", c.ID, c)
			}
		} else {
			if trashedFolders[c.ID] {
				if !c.Removed || c.Folder != nil {
					t.Fatalf("trashed folder %s not marked removed: %+v", c.ID, c)
				}
			} else if c.Removed || c.Folder == nil || !strings.HasPrefix(c.Folder.Name, "folder-") {
				t.Fatalf("live folder %s malformed: %+v", c.ID, c)
			}
		}
	}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("Changes order mismatch: got %d items, want %d items", len(gotOrder), len(wantOrder))
	}
}

func TestSweepOrphansBatchedAcrossAllFourSources(t *testing.T) {
	t.Parallel()
	st, w, root := fixture(t)
	d := st.Drive()
	ctx := t.Context()
	if err := d.Quota(ctx, "admin", w.ID, 1<<20); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().Add(-2 * time.Hour)
	writeOldBlob := func(id string) {
		t.Helper()
		p := filepath.Join(root, id)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Live file version blob.
	f, err := d.Publish(ctx, "worker", drive.File{Workspace: w.ID, Name: "keep.txt"}, blob(t, root, "keep"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(root, f.Blob), oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 2. Live vault version blob + 3. live & expired editor checkpoint blobs.
	vaultBlob := uuid.NewString()
	liveCkpt := uuid.NewString()
	expiredCkpt := uuid.NewString()
	liveLinkBlob := uuid.NewString()
	releasedLinkBlob := uuid.NewString()
	for _, id := range []string{vaultBlob, liveCkpt, expiredCkpt, liveLinkBlob, releasedLinkBlob} {
		writeOldBlob(id)
	}
	for _, q := range []string{
		`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('` + drive.DefaultOrg + `','sv1','slog1',1,'sh1')`,
		`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('` + drive.DefaultOrg + `','sv1','sf1',1,'` + vaultBlob + `','d1',1,'{}')`,
		`INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES('` + drive.DefaultOrg + `','sv1','sf1','sh1','sbind1','{}')`,
		`INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_size,checkpoint_until,checkpoint_digest) VALUES('eb-live','sbind1','` + liveCkpt + `',1,0,'dig-live')`,
		`INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_size,checkpoint_until,checkpoint_digest) VALUES('eb-exp','sbind1','` + expiredCkpt + `',1,unixepoch()-60,NULL)`,
		`INSERT INTO drive_public_links(id,org_id,owner,size,blob,upload_expires,created,expires,max_downloads,released) VALUES('pl-live','` + drive.DefaultOrg + `','worker',1,'` + liveLinkBlob + `',unixepoch()+3600,unixepoch(),unixepoch()+3600,1,0)`,
		`INSERT INTO drive_public_links(id,org_id,owner,size,blob,upload_expires,created,expires,max_downloads,released) VALUES('pl-rel','` + drive.DefaultOrg + `','worker',1,'` + releasedLinkBlob + `',unixepoch()+3600,unixepoch(),unixepoch()+3600,1,1)`,
	} {
		if err := drive.ExecSQL(ctx, d, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// Create 550 unreferenced orphan blobs (> orphanCheckBatch=500).
	const numOrphans = 550
	for range numOrphans {
		writeOldBlob(uuid.NewString())
	}

	removed, err := d.SweepOrphans(ctx, objects.Dir(root), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Expect 550 unreferenced orphans + expiredCkpt + releasedLinkBlob = 552 removed.
	if want := numOrphans + 2; removed != want {
		t.Fatalf("SweepOrphans removed %d, want %d", removed, want)
	}
	for _, keep := range []string{f.Blob, vaultBlob, liveCkpt, liveLinkBlob} {
		if _, err := os.Stat(filepath.Join(root, keep)); err != nil {
			t.Fatalf("referenced blob %s was wrongly removed: %v", keep, err)
		}
	}
	for _, gone := range []string{expiredCkpt, releasedLinkBlob} {
		if _, err := os.Stat(filepath.Join(root, gone)); !os.IsNotExist(err) {
			t.Fatalf("unreferenced/expired blob %s still exists: %v", gone, err)
		}
	}
}
