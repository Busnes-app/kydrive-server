package drive_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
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

func TestOrgUsageUpgradeBackfillFromSchema55AndIndexes(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "tests SQLite schema 56 -> 57 upgrade")
	ctx := t.Context()
	db := testdb.Open(t, testdb.Config(t))
	// Bootstrap main schema first via store/drive at schema 55.
	st, _, _ := fixture(t)
	st.Close()

	// Create a fresh SQLite DB at schema 56 directly.
	cfg := testdb.Config(t)
	db = testdb.Open(t, cfg)
	// Seed minimal users/groups tables that drive expects, then open at schema 56.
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
	d55, err := drive.OpenAt(ctx, db, testdb.Key, 56)
	if err != nil {
		t.Fatalf("OpenAt 55: %v", err)
	}
	ws, err := d55.EnsurePersonalWorkspace(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if _, err := d55.Publish(ctx, "u1", drive.File{Workspace: ws, Name: "pre-upgrade.bin"}, blob(t, root, strings.Repeat("z", 777)), 0); err != nil {
		t.Fatal(err)
	}
	// Seed a vault with a feed row at schema 56 to verify schema 57 backfills cached feed heads.
	vID, vLog := uuid.NewString(), vault.Digest([]byte("pre57-log"))
	opBody := `{"action":"create","kind":"file","sequence":1,"nonce":"n1"}`
	var preOp vault.Deletion
	_ = json.Unmarshal([]byte(opBody), &preOp)
	genesis := vault.FeedGenesis(vLog, 0)
	wantLink, wantEpoch := vault.FeedLink(vLog, 0, genesis, vault.FeedEntry{Op: &preOp})
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,feed_sequence) VALUES(?,?,?,1,'h',1)`, drive.DefaultOrg, vID, vLog); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_vault_feed(org_id,vault_id,seq,body,kind,epoch,link_sequence,link_previous) VALUES(?,?,1,?,'op',?,?,?)`,
		drive.DefaultOrg, vID, opBody, wantEpoch, wantLink.Sequence, wantLink.Previous); err != nil {
		t.Fatal(err)
	}
	// Now upgrade to latest (schema 57).
	if _, err := drive.New(ctx, db, testdb.Key); err != nil {
		t.Fatalf("upgrade to 57: %v", err)
	}
	var bytes int64
	if err := db.QueryRowContext(ctx, `SELECT bytes FROM drive_org_usage WHERE org_id=?`, drive.DefaultOrg).Scan(&bytes); err != nil {
		t.Fatalf("read backfilled drive_org_usage: %v", err)
	}
	if bytes != 777 {
		t.Fatalf("backfilled bytes = %d, want 777", bytes)
	}
	var gotEpoch, gotLinkSeq int64
	var gotHash string
	if err := db.QueryRowContext(ctx, `SELECT feed_epoch,feed_link_seq,feed_head_hash FROM drive_vaults WHERE org_id=? AND id=?`, drive.DefaultOrg, vID).Scan(&gotEpoch, &gotLinkSeq, &gotHash); err != nil {
		t.Fatalf("read backfilled cached feed head: %v", err)
	}
	if gotEpoch != wantEpoch || gotLinkSeq != wantLink.Sequence || gotHash != wantLink.Hash() {
		t.Fatalf("backfilled feed head = (%d,%d,%s), want (%d,%d,%s)", gotEpoch, gotLinkSeq, gotHash, wantEpoch, wantLink.Sequence, wantLink.Hash())
	}
	// Verify all 5 new schema 57 indexes exist.
	for _, want := range []string{
		"drive_vault_feed_epoch_link",
		"drive_public_links_blob",
		"drive_unresolved_writes_org",
		"drive_completions_org",
		"drive_vault_editor_blobs_pending",
	} {
		var n int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, want).Scan(&n); err != nil || n != 1 {
			t.Fatalf("index %s missing after schema 57 upgrade (n=%d, err=%v)", want, n, err)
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

func TestOrgUsageBucketsShardAcrossMultipleBuckets(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	ctx := o.ctx

	const numFiles = 32
	for i := range numFiles {
		name := fmt.Sprintf("shard-%02d.bin", i)
		if _, err := o.d.Publish(ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: name}, o.blob(t, o.teamA.ID, strings.Repeat("s", 100+i)), 0); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	var buckets int
	if err := o.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_org_usage_buckets WHERE org_id='org-a' AND bytes>0`).Scan(&buckets); err != nil {
		t.Fatal(err)
	}
	if buckets < 12 {
		t.Fatalf("expected 32 files to spread across >=12 buckets, got %d", buckets)
	}
	var want, got int64
	if err := o.db.QueryRowContext(ctx, bruteForceOrgBytes, "org-a").Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := o.db.QueryRowContext(ctx, incrementalOrgBytes, "org-a").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("sharded view orgBytes = %d, brute-force = %d", got, want)
	}
}

type testVaultHandle struct {
	id       string
	head     vault.Head
	cp       vault.Checkpoint
	sess     *vaultclient.Session
	identity *vaultclient.Identity
	store    *drive.Store
}

// setupTestVaults creates count vaults in org owned by user with a shared witness and returns
// handles ready to sign and publish real ciphertext revisions.
func setupTestVaults(t testing.TB, ctx context.Context, d *drive.Store, org, user string, count int) ([]testVaultHandle, *hybridsig.PublicKey) {
	t.Helper()
	identity, err := vaultclient.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.EnrollVaultKey(ctx, user, drive.VaultKey(identity.PublicKey())); err != nil {
		t.Fatal(err)
	}
	pubKey, err := hybridsig.ParsePublicKey(identity.PublicKey().Signing)
	if err != nil {
		t.Fatal(err)
	}
	witnessKey, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	wDir := filepath.Join(t.TempDir(), "witness")
	if err := os.Mkdir(wDir, 0o700); err != nil {
		t.Fatal(err)
	}
	witness, err := vault.InitializeWitness(ctx, filepath.Join(wDir, "witness.db"), filepath.Join(wDir, "marker"), witnessKey, pubKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = witness.Close() })

	_, ml, ed := identity.Secrets()
	signingKey, err := hybridsig.FromSeeds(ml, ed)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]testVaultHandle, count)
	for i := range count {
		sess, err := vaultclient.NewSession(user, org, identity)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := sess.CreateVault(vault.Workspace)
		if err != nil {
			t.Fatal(err)
		}
		head, err := d.CommitVaultRecord(ctx, user, rec)
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := vault.SignReceipt(signingKey, head.Log, rec.Link())
		if err != nil {
			t.Fatal(err)
		}
		cp, err := witness.Advance(ctx, head.Log, []vault.Receipt{receipt})
		if err != nil {
			t.Fatal(err)
		}
		out[i] = testVaultHandle{id: rec.Vault, head: head, cp: cp, sess: sess, identity: identity, store: d}
	}
	return out, witnessKey.Public()
}

func signTestVaultRevision(t testing.TB, h testVaultHandle, org, user, fileID string, number int64, payload []byte) (vault.Revision, []byte) {
	t.Helper()
	_, ml, ed := h.identity.Secrets()
	signingKey, err := hybridsig.FromSeeds(ml, ed)
	if err != nil {
		t.Fatal(err)
	}
	body := append([]byte("age-encryption.org/v1\n"), payload...)
	sum := sha256.Sum256(body)
	after, err := drive.FeedAfter(t.Context(), h.store, org, h.id)
	if err != nil {
		t.Fatal(err)
	}
	rev := vault.Revision{
		Document: vault.Document{
			Org:        org,
			Vault:      h.id,
			File:       fileID,
			Generation: 1,
			Head:       h.head,
			Signer:     user,
		},
		Number: number,
		Digest: hex.EncodeToString(sum[:]),
		Size:   int64(len(body)),
		TimeMS: time.Now().UnixMilli(),
		After:  after,
	}
	signed, err := rev.Sign(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	return signed, body
}

// verifyCachedFeedHead checks that drive_vaults.(feed_head_seq, feed_epoch, feed_link_seq, feed_head_hash)
// matches feed_sequence and the exact link hash recomputed from the latest drive_vault_feed row.
func verifyCachedFeedHead(t *testing.T, ctx context.Context, db *sql.DB, org, vaultID string) {
	t.Helper()
	var feedSeq, cachedHeadSeq, cachedEpoch, cachedSeq int64
	var cachedHash, logID string
	if err := db.QueryRowContext(ctx, `SELECT log_id,feed_sequence,feed_head_seq,feed_epoch,feed_link_seq,feed_head_hash FROM drive_vaults WHERE org_id=? AND id=?`, org, vaultID).
		Scan(&logID, &feedSeq, &cachedHeadSeq, &cachedEpoch, &cachedSeq, &cachedHash); err != nil {
		t.Fatalf("read drive_vaults %s: %v", vaultID, err)
	}
	var tailSeq, epoch, linkSeq int64
	var prev, kind, body string
	err := db.QueryRowContext(ctx, `SELECT seq,epoch,link_sequence,link_previous,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? ORDER BY seq DESC LIMIT 1`, org, vaultID).
		Scan(&tailSeq, &epoch, &linkSeq, &prev, &kind, &body)
	if errors.Is(err, sql.ErrNoRows) {
		if feedSeq != 0 || cachedHeadSeq != 0 || cachedEpoch != 0 || cachedSeq != 0 || cachedHash != "" {
			t.Fatalf("empty vault %s cached head = (seq=%d headSeq=%d epoch=%d linkSeq=%d hash=%q), want zeros", vaultID, feedSeq, cachedHeadSeq, cachedEpoch, cachedSeq, cachedHash)
		}
		return
	}
	if err != nil {
		t.Fatalf("read latest feed %s: %v", vaultID, err)
	}
	var e vault.FeedEntry
	switch kind {
	case "op":
		e.Op = new(vault.Deletion)
		if err := json.Unmarshal([]byte(body), e.Op); err != nil {
			t.Fatal(err)
		}
	case "version":
		e.Revision = new(vault.Revision)
		if err := json.Unmarshal([]byte(body), e.Revision); err != nil {
			t.Fatal(err)
		}
	case "restart":
		e.Restart = new(vault.FeedRestart)
		if err := json.Unmarshal([]byte(body), e.Restart); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown feed kind %q", kind)
	}
	link := vault.Link{Sequence: linkSeq, Previous: prev, Record: e.Record()}
	if feedSeq != tailSeq || cachedHeadSeq != tailSeq || cachedEpoch != epoch || cachedSeq != linkSeq || cachedHash != link.Hash() {
		t.Fatalf("vault %s cached head = (seq=%d headSeq=%d epoch=%d linkSeq=%d hash=%s), feed tail = (seq=%d epoch=%d linkSeq=%d hash=%s)",
			vaultID, feedSeq, cachedHeadSeq, cachedEpoch, cachedSeq, cachedHash, tailSeq, epoch, linkSeq, link.Hash())
	}
}

// setupMultiOrgForVaults adds a canonical UUID org and active user to a multi-tenant store
// (vault records require canonical UUID org IDs).
func setupMultiOrgForVaults(t testing.TB, ctx context.Context, d *drive.Store, db *sql.DB, rev int64, ceiling int64) (orgID, userID string) {
	t.Helper()
	orgID = uuid.NewString()
	userID = "vu-" + orgID[:8]
	if _, err := d.ApplyOrgs(ctx, []suitedir.Org{{ID: orgID, Status: suitedir.OrgActive, Revision: rev, Enabled: true}}, rev); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=?,grant_expires=unixepoch()+900,report_inflight=0,report_due=0 WHERE id=?`, ceiling, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,role,status,sso_provider,sso_subject,org_id,created_at,updated_at) VALUES(?,?,'user','active','kysignon',?,?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`,
		userID, userID, userID, orgID); err != nil {
		t.Fatal(err)
	}
	return orgID, userID
}

func TestVaultFeedHeadCachedParity(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	ctx := o.ctx
	orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, 1<<30)
	vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, 1)
	vh := vaults[0]

	verifyCachedFeedHead(t, ctx, o.db, orgID, vh.id)

	blobs := objects.Dir(o.root)
	fileID := uuid.NewString()
	for revNum := int64(1); revNum <= 5; revNum++ {
		rev, body := signTestVaultRevision(t, vh, orgID, userID, fileID, revNum, []byte(fmt.Sprintf("revision-%d-ciphertext", revNum)))
		if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body), time.Now); err != nil {
			t.Fatalf("write rev %d: %v", revNum, err)
		}
		verifyCachedFeedHead(t, ctx, o.db, orgID, vh.id)
	}
	// Verify VaultFeedLinks reads the cached epoch cleanly and returns all 6 links (anchor + 5 versions).
	_, links, err := o.d.VaultFeedLinks(ctx, userID, vh.id, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 6 {
		t.Fatalf("VaultFeedLinks returned %d links, want 6", len(links))
	}
}

// oldReplicaAppendFeed simulates a pre-schema-57 replica appending one feed row: it
// increments drive_vaults.feed_sequence and inserts into drive_vault_feed linked from
// the real feed tail, without updating drive_vaults.(feed_epoch, feed_link_seq, feed_head_hash).
func oldReplicaAppendFeed(t *testing.T, ctx context.Context, db *sql.DB, orgID, vaultID, logID, nonce string) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var seq int64
	if err := tx.QueryRowContext(ctx, `UPDATE drive_vaults SET feed_sequence=feed_sequence+1 WHERE org_id=? AND id=? RETURNING feed_sequence`, orgID, vaultID).Scan(&seq); err != nil {
		t.Fatalf("old replica increment feed_sequence: %v", err)
	}
	head, epoch := vault.FeedGenesis(logID, 0), int64(0)
	var rowEpoch, rowLinkSeq int64
	var prev, kind, body string
	err = tx.QueryRowContext(ctx, `SELECT epoch,link_sequence,link_previous,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? ORDER BY seq DESC LIMIT 1`, orgID, vaultID).
		Scan(&rowEpoch, &rowLinkSeq, &prev, &kind, &body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old replica read feed tail: %v", err)
	}
	if err == nil {
		var e vault.FeedEntry
		switch kind {
		case "op":
			e.Op = new(vault.Deletion)
			_ = json.Unmarshal([]byte(body), e.Op)
		case "version":
			e.Revision = new(vault.Revision)
			_ = json.Unmarshal([]byte(body), e.Revision)
		case "restart":
			e.Restart = new(vault.FeedRestart)
			_ = json.Unmarshal([]byte(body), e.Restart)
		}
		l := vault.Link{Sequence: rowLinkSeq, Previous: prev, Record: e.Record()}
		head = vault.Head{Log: vault.FeedLog(logID, rowEpoch), Sequence: rowLinkSeq, Hash: l.Hash()}
		epoch = rowEpoch
	}
	opBody := fmt.Sprintf(`{"action":"create","kind":"file","sequence":%d,"nonce":%q}`, seq, nonce)
	var op vault.Deletion
	if err := json.Unmarshal([]byte(opBody), &op); err != nil {
		t.Fatal(err)
	}
	link, nextEpoch := vault.FeedLink(logID, epoch, head, vault.FeedEntry{Op: &op})
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_feed(org_id,vault_id,seq,body,kind,epoch,link_sequence,link_previous) VALUES(?,?,?,?,?,?,?,?)`,
		orgID, vaultID, seq, opBody, "op", nextEpoch, link.Sequence, link.Previous); err != nil {
		t.Fatalf("old replica insert feed row: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("old replica commit: %v", err)
	}
}

// verifyFeedChain asserts that every drive_vault_feed row for (orgID, vaultID) forms one
// unbroken, fork-free link chain from genesis with exact count wantCount.
func verifyFeedChain(t *testing.T, ctx context.Context, db *sql.DB, orgID, vaultID, logID string, wantCount int) {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT seq,epoch,link_sequence,link_previous,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? ORDER BY seq`, orgID, vaultID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	head, epoch := vault.FeedGenesis(logID, 0), int64(0)
	count := 0
	for rows.Next() {
		count++
		var seq, rowEpoch, linkSeq int64
		var prev, kind, body string
		if err := rows.Scan(&seq, &rowEpoch, &linkSeq, &prev, &kind, &body); err != nil {
			t.Fatal(err)
		}
		if seq != int64(count) {
			t.Fatalf("feed row %d: seq=%d, want %d", count, seq, count)
		}
		var e vault.FeedEntry
		switch kind {
		case "op":
			e.Op = new(vault.Deletion)
			if err := json.Unmarshal([]byte(body), e.Op); err != nil {
				t.Fatal(err)
			}
		case "version":
			e.Revision = new(vault.Revision)
			if err := json.Unmarshal([]byte(body), e.Revision); err != nil {
				t.Fatal(err)
			}
		case "restart":
			e.Restart = new(vault.FeedRestart)
			if err := json.Unmarshal([]byte(body), e.Restart); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unknown kind %q", kind)
		}
		wantLink, wantEpoch := vault.FeedLink(logID, epoch, head, e)
		if rowEpoch != wantEpoch || linkSeq != wantLink.Sequence || prev != wantLink.Previous {
			t.Fatalf("feed fork/duplicate at seq=%d: got (epoch=%d link_seq=%d prev=%s), want (epoch=%d link_seq=%d prev=%s)",
				seq, rowEpoch, linkSeq, prev, wantEpoch, wantLink.Sequence, wantLink.Previous)
		}
		head = vault.Head{Log: vault.FeedLog(logID, wantEpoch), Sequence: wantLink.Sequence, Hash: wantLink.Hash()}
		epoch = wantEpoch
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != wantCount {
		t.Fatalf("feed row count = %d, want %d", count, wantCount)
	}
}

func TestVaultFeedStaleCacheRollingAndRollback(t *testing.T) {
	t.Parallel()
	t.Run("old_then_new_rolling_update", func(t *testing.T) {
		t.Parallel()
		o := multiTenant(t)
		ctx := o.ctx
		orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, 1<<30)
		vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, 1)
		vh := vaults[0]
		blobs := objects.Dir(o.root)
		fileID := uuid.NewString()

		rev1, body1 := signTestVaultRevision(t, vh, orgID, userID, fileID, 1, []byte("new-1"))
		if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev1, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body1), time.Now); err != nil {
			t.Fatalf("new write 1: %v", err)
		}
		// Old replica appends seq 2 without updating cached head columns.
		oldReplicaAppendFeed(t, ctx, o.db, orgID, vh.id, vh.head.Log, "old-rolling-2")
		// Reader path (vaultFeedHead) must also work cleanly while cache is stale.
		if _, links, err := o.d.VaultFeedLinks(ctx, userID, vh.id, 0, 0); err != nil || len(links) != 3 {
			t.Fatalf("VaultFeedLinks on stale cache: len=%d err=%v, want 3 (anchor + 2 entries)", len(links), err)
		}

		// New replica appends seq 3; must detect stale cache, repair it, and chain after seq 2.
		rev2, body2 := signTestVaultRevision(t, vh, orgID, userID, fileID, 2, []byte("new-3"))
		if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev2, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body2), time.Now); err != nil {
			t.Fatalf("new write after old append: %v", err)
		}
		verifyFeedChain(t, ctx, o.db, orgID, vh.id, vh.head.Log, 3)
		verifyCachedFeedHead(t, ctx, o.db, orgID, vh.id)
	})

	t.Run("rollback_and_rollforward", func(t *testing.T) {
		t.Parallel()
		o := multiTenant(t)
		ctx := o.ctx
		orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, 1<<30)
		vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, 2)
		vh, vhEmpty := vaults[0], vaults[1]
		blobs := objects.Dir(o.root)

		// Non-empty vault: new writes 1..2, rollback old writes 3..4, roll-forward new writes 5.
		fileA := uuid.NewString()
		for r := int64(1); r <= 2; r++ {
			rev, body := signTestVaultRevision(t, vh, orgID, userID, fileA, r, []byte(fmt.Sprintf("pre-rollback-%d", r)))
			if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body), time.Now); err != nil {
				t.Fatalf("pre-rollback write %d: %v", r, err)
			}
		}
		oldReplicaAppendFeed(t, ctx, o.db, orgID, vh.id, vh.head.Log, "rollback-3")
		oldReplicaAppendFeed(t, ctx, o.db, orgID, vh.id, vh.head.Log, "rollback-4")
		rev5, body5 := signTestVaultRevision(t, vh, orgID, userID, fileA, 3, []byte("rollforward-5"))
		if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev5, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body5), time.Now); err != nil {
			t.Fatalf("rollforward write 5: %v", err)
		}
		verifyFeedChain(t, ctx, o.db, orgID, vh.id, vh.head.Log, 5)
		verifyCachedFeedHead(t, ctx, o.db, orgID, vh.id)

		// Empty vault: old writes seq 1 while cache is empty, then roll-forward new writes seq 2.
		oldReplicaAppendFeed(t, ctx, o.db, orgID, vhEmpty.id, vhEmpty.head.Log, "empty-old-1")
		fileB := uuid.NewString()
		rev2, body2 := signTestVaultRevision(t, vhEmpty, orgID, userID, fileB, 1, []byte("empty-new-2"))
		if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev2, drive.VaultIntent{}, vhEmpty.cp, witnessPub, bytes.NewReader(body2), time.Now); err != nil {
			t.Fatalf("empty vault rollforward write: %v", err)
		}
		verifyFeedChain(t, ctx, o.db, orgID, vhEmpty.id, vhEmpty.head.Log, 2)
		verifyCachedFeedHead(t, ctx, o.db, orgID, vhEmpty.id)
	})

	t.Run("concurrent_new_writers_on_stale_cache", func(t *testing.T) {
		t.Parallel()
		o := multiTenant(t)
		ctx := o.ctx
		orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, 1<<30)
		vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, 1)
		vh := vaults[0]
		blobs := objects.Dir(o.root)

		seedFile := uuid.NewString()
		rev1, body1 := signTestVaultRevision(t, vh, orgID, userID, seedFile, 1, []byte("seed-1"))
		if err := o.d.WriteVaultVersion(ctx, blobs, userID, rev1, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body1), time.Now); err != nil {
			t.Fatalf("seed write: %v", err)
		}
		oldReplicaAppendFeed(t, ctx, o.db, orgID, vh.id, vh.head.Log, "old-before-race-2")

		// Two new writers race concurrently for the same place while the vault's cached head is stale:
		// one of them gets it, and the other signs its version again for the next.
		fileA, fileB := uuid.NewString(), uuid.NewString()
		write := func(file string) error {
			rev, body := signTestVaultRevision(t, vh, orgID, userID, file, 1, []byte("race-"+file))
			return o.d.WriteVaultVersion(ctx, blobs, userID, rev, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body), time.Now)
		}
		revs, bodies, errs := [2]vault.Revision{}, [2][]byte{}, [2]error{}
		for i, file := range []string{fileA, fileB} {
			revs[i], bodies[i] = signTestVaultRevision(t, vh, orgID, userID, file, 1, []byte("race-"+file))
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				<-start
				errs[i] = o.d.WriteVaultVersion(ctx, blobs, userID, revs[i], drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(bodies[i]), time.Now)
			})
		}
		close(start)
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs[:]...), vault.ErrConflict) {
			t.Fatalf("concurrent writes on stale cache: %v", errs)
		}
		for i, file := range []string{fileA, fileB} {
			if errs[i] != nil && write(file) != nil {
				t.Fatal("the version signed again was refused")
			}
		}
		verifyFeedChain(t, ctx, o.db, orgID, vh.id, vh.head.Log, 4)
		verifyCachedFeedHead(t, ctx, o.db, orgID, vh.id)
	})
}

func TestPostgresSchema57BackfillsBucketsAndFeedHead(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL schema 56 -> 57 backfill test")
	}
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg)
	for _, q := range append(append([]string{}, dropSchema57Postgres...), `DELETE FROM drive_schema WHERE version >= 57`) {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Seed pre-schema-57 workspace file + vault feed row.
	vID, vLog := uuid.NewString(), vault.Digest([]byte("pg-pre57-log"))
	opBody := `{"action":"create","kind":"file","sequence":1,"nonce":"pg-n1"}`
	var preOp vault.Deletion
	_ = json.Unmarshal([]byte(opBody), &preOp)
	wantLink, wantEpoch := vault.FeedLink(vLog, 0, vault.FeedGenesis(vLog, 0), vault.FeedEntry{Op: &preOp})
	for _, q := range []string{
		`INSERT INTO drive_workspaces(id,name,quota) VALUES('ws-pre56','Pre56',1048576)`,
		`INSERT INTO drive_files(id,workspace,parent,name,name_hmac,revision) VALUES('f-pre56','ws-pre56','','n','hm',1)`,
		`INSERT INTO drive_versions(file_id,revision,blob,digest,size,created) VALUES('f-pre56',1,'b1','d1',512,'now')`,
		fmt.Sprintf(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,feed_sequence) VALUES('%s','%s','%s',1,'h',1)`, drive.DefaultOrg, vID, vLog),
		fmt.Sprintf(`INSERT INTO drive_vault_feed(org_id,vault_id,seq,body,kind,epoch,link_sequence,link_previous) VALUES('%s','%s',1,'%s','op',%d,%d,'%s')`,
			drive.DefaultOrg, vID, opBody, wantEpoch, wantLink.Sequence, wantLink.Previous),
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	up, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatalf("upgrade 56->57: %v", err)
	}
	defer up.Close()

	var used int64
	if err := db.QueryRowContext(ctx, `SELECT bytes FROM drive_org_usage WHERE org_id=?`, drive.DefaultOrg).Scan(&used); err != nil || used != 512 {
		t.Fatalf("backfilled PG org usage = %d (%v), want 512", used, err)
	}
	verifyCachedFeedHead(t, ctx, db, drive.DefaultOrg, vID)
}

func TestConcurrentSameOrgVaultWritesNoRetryStorm(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	if o.cfg.Driver == "postgres" {
		o.db.SetMaxOpenConns(8)
		o.db.SetMaxIdleConns(4)
	}
	ctx := o.ctx
	orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, 1<<30) // 1 GiB headroom (>> 16 MiB fast-path threshold)

	const (
		numVaults = 24
		revsEach  = 5
	)
	vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, numVaults)
	blobs := objects.Dir(o.root)

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		latencies = make([]time.Duration, 0, numVaults*revsEach)
		errs      = make(chan error, numVaults*revsEach)
	)
	// Concurrently freeze reports mid-burst to verify FOR SHARE / FOR UPDATE fencing.
	doneWriting := make(chan struct{})
	var reportWg sync.WaitGroup
	reportWg.Go(func() {
		for {
			select {
			case <-doneWriting:
				return
			default:
			}
			// Keep grant refreshed so writes stay within headroom while testing lock interaction.
			reps, _, err := o.d.BeginReports(ctx, false, "")
			if err == nil && len(reps) > 0 {
				var ans []suitedir.StorageResult
				for _, r := range reps {
					ans = append(ans, okAnswer(r, 1<<30))
				}
				_, _ = o.d.ApplyReports(ctx, ans)
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	for i := range numVaults {
		vh := vaults[i]
		fileID := uuid.NewString()
		wg.Go(func() {
			for revNum := int64(1); revNum <= revsEach; revNum++ {
				rev, body := signTestVaultRevision(t, vh, orgID, userID, fileID, revNum, []byte(fmt.Sprintf("vault-%02d-rev-%02d-%s", i, revNum, strings.Repeat("x", 1024))))
				start := time.Now()
				err := drive.RetryPool(ctx, func() error {
					return o.d.WriteVaultVersion(ctx, blobs, userID, rev, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body), time.Now)
				})
				d := time.Since(start)
				mu.Lock()
				latencies = append(latencies, d)
				mu.Unlock()
				if err != nil {
					errs <- fmt.Errorf("vault %d rev %d: %w", i, revNum, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(doneWriting)
	reportWg.Wait()
	close(errs)

	for err := range errs {
		t.Fatal(err)
	}
	slices.Sort(latencies)
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	p99 := latencies[(len(latencies)*99)/100]
	t.Logf("same-org %d vaults x %d revs (%d writes): p50=%v p95=%v p99=%v max=%v",
		numVaults, revsEach, len(latencies), p50, p95, p99, latencies[len(latencies)-1])

	// Verify exact org usage parity and cached feed head parity across all 24 vaults.
	var want, got int64
	if err := o.db.QueryRowContext(ctx, bruteForceOrgBytes, orgID).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := o.db.QueryRowContext(ctx, incrementalOrgBytes, orgID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("after concurrent vault writes: incremental orgBytes=%d, brute-force=%d", got, want)
	}
	for _, vh := range vaults {
		verifyCachedFeedHead(t, ctx, o.db, orgID, vh.id)
	}
}

// TestConcurrentSameOrgVaultWritesNearQuotaCeiling proves that when remaining org headroom
// is tight, concurrent vault saves across different vaults strictly respect the ceiling with
// zero overshoot.
func TestConcurrentSameOrgVaultWritesNearQuotaCeiling(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	if o.cfg.Driver == "postgres" {
		o.db.SetMaxOpenConns(8)
		o.db.SetMaxIdleConns(4)
	}
	ctx := o.ctx

	// Exact body size = len("age-encryption.org/v1\n") + 100 = 122 bytes.
	// Ceiling = 150 admits at most 1 of the 8 concurrent saves.
	orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, 150)

	const numVaults = 8
	vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, numVaults)
	blobs := objects.Dir(o.root)
	payload := bytes.Repeat([]byte("q"), 100)

	var wg sync.WaitGroup
	errs := make(chan error, numVaults)
	for i := range numVaults {
		vh := vaults[i]
		fileID := uuid.NewString()
		rev, body := signTestVaultRevision(t, vh, orgID, userID, fileID, 1, payload)
		wg.Go(func() {
			errs <- o.d.WriteVaultVersion(ctx, blobs, userID, rev, drive.VaultIntent{}, vh.cp, witnessPub, bytes.NewReader(body), time.Now)
		})
	}
	wg.Wait()
	close(errs)

	landed := 0
	for err := range errs {
		switch {
		case err == nil:
			landed++
		case !errors.Is(err, drive.ErrQuota):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if landed != 1 {
		t.Fatalf("%d of %d concurrent vault writes landed with room for 1", landed, numVaults)
	}
	var want, got int64
	if err := o.db.QueryRowContext(ctx, bruteForceOrgBytes, orgID).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := o.db.QueryRowContext(ctx, incrementalOrgBytes, orgID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want || want != 122 {
		t.Fatalf("org usage = %d (brute-force %d), want 122", got, want)
	}
}

// TestConcurrentOrgQuotaOutsideMarginNoOvershoot proves exact org-pool quota admission when
// starting well outside 16 MiB headroom (32 MiB budget) with 40 concurrent 1 MiB writes across
// 40 independent vaults in the same org (40 MiB combined > 32 MiB budget): at most 32 succeed
// and final authoritative org usage never exceeds the budget by even 1 byte.
func TestConcurrentOrgQuotaOutsideMarginNoOvershoot(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	if o.cfg.Driver == "postgres" {
		o.db.SetMaxOpenConns(8)
		o.db.SetMaxIdleConns(4)
	}
	ctx := o.ctx

	const (
		writeSize = int64(1 << 20) // 1 MiB exact body size
		budget    = 32 * writeSize // 32 MiB headroom
		numWrites = 40             // 40 MiB combined > 32 MiB budget
	)
	orgID, userID := setupMultiOrgForVaults(t, ctx, o.d, o.db, 100, budget)
	vaults, witnessPub := setupTestVaults(t, ctx, o.d, orgID, userID, numWrites)
	blobs := objects.Dir(o.root)

	payload := bytes.Repeat([]byte("m"), int(writeSize)-len("age-encryption.org/v1\n"))
	type writeJob struct {
		vh   testVaultHandle
		rev  vault.Revision
		body []byte
	}
	jobs := make([]writeJob, numWrites)
	for i := range numWrites {
		rev, body := signTestVaultRevision(t, vaults[i], orgID, userID, uuid.NewString(), 1, payload)
		if int64(len(body)) != writeSize {
			t.Fatalf("body size = %d, want %d", len(body), writeSize)
		}
		jobs[i] = writeJob{vh: vaults[i], rev: rev, body: body}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, numWrites)
	for i := range numWrites {
		job := jobs[i]
		wg.Go(func() {
			<-start
			errs <- o.d.WriteVaultVersion(ctx, blobs, userID, job.rev, drive.VaultIntent{}, job.vh.cp, witnessPub, bytes.NewReader(job.body), time.Now)
		})
	}
	close(start)
	wg.Wait()
	close(errs)

	landed := 0
	for err := range errs {
		switch {
		case err == nil:
			landed++
		case !errors.Is(err, drive.ErrQuota):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if landed != 32 {
		t.Fatalf("%d of %d concurrent 1 MiB vault writes landed with 32 MiB budget, want 32", landed, numWrites)
	}
	var want, got int64
	if err := o.db.QueryRowContext(ctx, bruteForceOrgBytes, orgID).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if err := o.db.QueryRowContext(ctx, incrementalOrgBytes, orgID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want || want > budget || want != 32*writeSize {
		t.Fatalf("org usage = %d (brute-force %d), budget = %d, want %d", got, want, budget, 32*writeSize)
	}
}

// TestConcurrentSingleTenantWorkspaceQuotaOutsideMarginNoOvershoot proves exact single-tenant
// workspace quota admission (quotaFits) when starting with 32 MiB headroom and launching 40
// concurrent 1 MiB writes (36 independent vaults on READ COMMITTED plus 4 plaintext Publish
// calls on SERIALIZABLE charging the same workspace): exactly 32 succeed with 0-byte overshoot.
func TestConcurrentSingleTenantWorkspaceQuotaOutsideMarginNoOvershoot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := migrated.Single(t)
	if cfg.Driver == "postgres" {
		cfg.MaxOpenConns = 8
		cfg.MaxIdleConns = 4
	}
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, u := range []*store.User{
		{ID: "admin", Username: "admin", Email: "admin@local.test", Role: "admin", Status: "active", SSOProvider: "local"},
		{ID: "worker", Username: "worker", Email: "worker@local.test", Role: "user", Status: "active", SSOProvider: "scim"},
	} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	d := st.Drive()

	const (
		writeSize    = int64(1 << 20) // 1 MiB
		budget       = 32 * writeSize // 32 MiB quota
		numVaults    = 36
		numPlaintext = 4
		numWrites    = numVaults + numPlaintext
	)
	ws, err := d.EnsurePersonalWorkspace(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Quota(ctx, "admin", ws, budget); err != nil {
		t.Fatal(err)
	}

	vaults, witnessPub := setupTestVaults(t, ctx, d, drive.DefaultOrg, "worker", numVaults)
	blobs := objects.Dir(root)

	payload := bytes.Repeat([]byte("s"), int(writeSize)-len("age-encryption.org/v1\n"))
	type writeJob struct {
		vh   testVaultHandle
		rev  vault.Revision
		body []byte
	}
	jobs := make([]writeJob, numVaults)
	for i := range numVaults {
		rev, body := signTestVaultRevision(t, vaults[i], drive.DefaultOrg, "worker", uuid.NewString(), 1, payload)
		if int64(len(body)) != writeSize {
			t.Fatalf("body size = %d, want %d", len(body), writeSize)
		}
		jobs[i] = writeJob{vh: vaults[i], rev: rev, body: body}
	}
	plainVersions := make([]drive.Version, numPlaintext)
	plainData := strings.Repeat("p", int(writeSize))
	for i := range numPlaintext {
		v, err := drive.WriteBlob(blobs, drive.Deployment(testKey), strings.NewReader(plainData), writeSize)
		if err != nil {
			t.Fatal(err)
		}
		plainVersions[i] = v
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, numWrites)
	for i := range numVaults {
		job := jobs[i]
		wg.Go(func() {
			<-start
			errs <- d.WriteVaultVersion(ctx, blobs, "worker", job.rev, drive.VaultIntent{}, job.vh.cp, witnessPub, bytes.NewReader(job.body), time.Now)
		})
	}
	for i := range numPlaintext {
		v := plainVersions[i]
		name := fmt.Sprintf("plain-%d.bin", i)
		wg.Go(func() {
			<-start
			_, err := d.Publish(ctx, "worker", drive.File{Workspace: ws, Name: name}, v, 0)
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)

	landed := 0
	for err := range errs {
		switch {
		case err == nil:
			landed++
		case !errors.Is(err, drive.ErrQuota):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if landed != 32 {
		t.Fatalf("%d of %d concurrent 1 MiB single-tenant writes landed with 32 MiB quota, want 32", landed, numWrites)
	}
	workspaces, err := d.Workspaces(ctx, "worker", false)
	if err != nil {
		t.Fatal(err)
	}
	var used int64
	found := false
	for _, w := range workspaces {
		if w.ID == ws {
			used = w.Used
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("workspace %s not found", ws)
	}
	if used > budget || used != 32*writeSize {
		t.Fatalf("single-tenant workspace used = %d, quota = %d, want %d", used, budget, 32*writeSize)
	}
}

func BenchmarkConcurrentSameOrgVaultWrites(b *testing.B) {
	ctx := context.Background()
	cfg := testdb.Config(b)
	cfg.Tenancy = drive.TenancyMulti
	cfg.StaffOrg = drive.TestStaffOrg
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { st.Close() })
	db := testdb.Open(b, cfg)
	d := st.Drive()
	orgID, userID := setupMultiOrgForVaults(b, ctx, d, db, 1, int64(10)<<30)

	const numVaults = 16
	vaults, witnessPub := setupTestVaults(b, ctx, d, orgID, userID, numVaults)
	blobs := objects.Dir(b.TempDir())
	payload := bytes.Repeat([]byte("b"), 4096)

	type worker struct {
		vh     testVaultHandle
		fileID string
		rev    int64
		mu     sync.Mutex
	}
	workers := make([]*worker, numVaults)
	for i := range numVaults {
		workers[i] = &worker{vh: vaults[i], fileID: uuid.NewString()}
	}
	ch := make(chan *worker, numVaults)
	for _, w := range workers {
		ch <- w
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			w := <-ch
			w.mu.Lock()
			w.rev++
			revNum := w.rev
			w.mu.Unlock()
			rev, body := signTestVaultRevision(b, w.vh, orgID, userID, w.fileID, revNum, payload)
			err := d.WriteVaultVersion(ctx, blobs, userID, rev, drive.VaultIntent{}, w.vh.cp, witnessPub, bytes.NewReader(body), time.Now)
			ch <- w
			if err != nil {
				b.Errorf("WriteVaultVersion: %v", err)
				return
			}
		}
	})
	b.StopTimer()
}
