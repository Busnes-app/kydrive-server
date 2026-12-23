package backup_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/objects/s3test"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

// pinnedFixture is a multi-tenant PostgreSQL drive whose blobs live in a fresh versioned bucket.
type pinnedFixture struct {
	cfg    *config.Config
	st     store.Store
	raw    *s3.Client
	blobs  objects.Store
	prefix string // the org's blob prefix, under the app prefix
	org    string
}

func newPinnedFixture(t *testing.T) *pinnedFixture {
	t.Helper()
	if !testdb.Postgres() || os.Getenv("KY_TEST_S3_ENDPOINT") == "" {
		t.Skip("requires KY_TEST_POSTGRES_DSN and KY_TEST_S3_*")
	}
	ctx := context.Background()
	f := &pinnedFixture{cfg: &config.Config{}, org: uuid.NewString()}
	backup.SetCommitSettle(t, time.Second) // the late-commit recheck, at test speed
	f.cfg.Server.AppName = "KyDrive"
	f.cfg.Database = testdb.Config(t)
	f.cfg.Database.Tenancy, f.cfg.Database.StaffOrg, f.cfg.Database.Cells = "multi", uuid.NewString(), []string{"e2e-1"}
	f.cfg.Database.DataDir = t.TempDir()
	f.cfg.Security.EncryptionKey = bytes.Repeat([]byte{3}, 32)
	f.cfg.ObjectStorage = config.ObjectStorageConfig{Endpoint: os.Getenv("KY_TEST_S3_ENDPOINT"), Region: "us-east-1",
		Bucket: "drive-pins-" + uuid.NewString(), AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), PathStyle: true, Prefix: objects.DefaultAppPrefix}
	creds := aws.Credentials{AccessKeyID: f.cfg.ObjectStorage.AccessKey, SecretAccessKey: f.cfg.ObjectStorage.SecretKey}
	f.raw = s3.New(s3.Options{BaseEndpoint: aws.String(f.cfg.ObjectStorage.Endpoint), Region: "us-east-1", UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil })})
	bucket := aws.String(f.cfg.ObjectStorage.Bucket)
	if _, err := f.raw.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}); err != nil {
		t.Fatal(err)
	}
	b, err := objects.NewBucket(f.cfg.ObjectStorage.S3(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, prefix := range []string{"cells/", "versioning-probe/"} {
			if err := b.PurgePrefix(ctx, prefix); err != nil {
				t.Error(err)
			}
		}
		if _, err := f.raw.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: bucket}); err != nil {
			t.Error(err)
		}
	})
	f.versioning(t, types.BucketVersioningStatusEnabled)

	if f.st, err = store.Open(ctx, f.cfg.Database, f.cfg.Security.EncryptionKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.st.Close() })
	d := f.st.Drive()
	if err = d.ConfigureCells(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = d.ApplyOrgs(ctx, []suitedir.Org{{ID: f.org, HomeRegion: "e2e-1", Status: suitedir.OrgActive, Enabled: true, Revision: 1}}, 1); err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, f.cfg.Database)
	for _, q := range []string{
		`UPDATE drive_orgs SET grant_ceiling=1099511627776,grant_expires=extract(epoch from now())::bigint+900,report_inflight=0`,
		`INSERT INTO server_settings(key,value,updated_at) VALUES('orgs_fresh_until',CAST(unixepoch()+86400 AS TEXT),CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		`INSERT INTO users(id,username,email,display_name,role,status,sso_provider,created_at,updated_at,org_id) VALUES('u1','u1','u1@local.test','U','user','active','scim',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'` + f.org + `')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}
	prefix, err := d.ObjectPrefix(ctx, f.org)
	if err != nil {
		t.Fatal(err)
	}
	f.prefix = prefix + "blobs/"
	f.blobs = b.Store(f.prefix)
	return f
}

func (f *pinnedFixture) versioning(t *testing.T, status types.BucketVersioningStatus) {
	t.Helper()
	if _, err := f.raw.PutBucketVersioning(context.Background(), &s3.PutBucketVersioningInput{Bucket: aws.String(f.cfg.ObjectStorage.Bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: status}}); err != nil {
		t.Fatal(err)
	}
}

// publish uploads one file into u1's My files, sealed for the org, as an upload does.
func (f *pinnedFixture) publish(t *testing.T, content string) drive.Version {
	t.Helper()
	ctx := context.Background()
	ws, err := f.st.Drive().EnsurePersonalWorkspace(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	k, err := f.st.Drive().KeysFor(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	v, err := drive.WriteBlob(f.blobs, k, strings.NewReader(content), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.Drive().Publish(ctx, "u1", drive.File{Workspace: ws, Name: content + ".txt"}, v, 0); err != nil {
		t.Fatal(err)
	}
	return v
}

// ledger is the live database bulk-restore takes the fence on and reads the ledger from.
func (f *pinnedFixture) ledger(t *testing.T) *sql.DB {
	t.Helper()
	return testdb.Open(t, f.cfg.Database)
}

func (f *pinnedFixture) read(t *testing.T, v drive.Version) (string, error) {
	t.Helper()
	ctx := context.Background()
	ws, _ := f.st.Drive().EnsurePersonalWorkspace(ctx, "u1")
	k, err := f.st.Drive().KeysFor(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	r, err := drive.OpenBlob(f.blobs, v.Blob, k, true, v.Size)
	if err != nil {
		return "", err
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	return string(body), err
}

// Finding 5: with one file in a multi-tenant drive, a deposit pinned nothing and failed. Now
// its capsule pins the blob's S3 version, a drill reads it back without writing, and a
// restore brings back a blob deleted after the deposit. Deposit,
// drill and restore run under the hosted bucket policy (s3test.HostedPolicy, #303).
func TestPinnedBulkBackupInMultiMode(t *testing.T) {
	f := newPinnedFixture(t)
	ctx := context.Background()
	v := f.publish(t, "the plan")
	hosted := f.cfg.ObjectStorage
	proxy := s3test.HostedPolicy(t, hosted.Endpoint, hosted.Bucket, hosted.Prefix)
	hosted.Endpoint = proxy.URL
	f.cfg.ObjectStorage = hosted // deposits too run as the hosted key

	payload, err := backup.Collect(ctx, f.cfg, "1.0.0", backup.PurposeDeposit)
	if err != nil {
		t.Fatal("multi-mode deposit with one file:", err)
	}
	opened := openCapsule(t, payload)
	raw, err := os.ReadFile(opened + "/" + backup.BulkManifestPath)
	if err != nil {
		t.Fatal("no bulk manifest:", err)
	}
	var m backup.BulkManifest
	if err = json.Unmarshal(raw, &m); err != nil || m.Version != 3 || len(m.Files) != 1 || m.Files[0].Blob != v.Blob || m.Files[0].Org != f.org || m.Files[0].Version == "" {
		t.Fatalf("manifest %s: %v", raw, err)
	}

	// Purged after the deposit: a drill reads the pinned version back and writes nothing, so
	// the blob stays deleted and no erased bytes gain a copy.
	if err = f.blobs.Remove(ctx, v.Blob); err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int32
	proxy.Before(func(r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writes.Add(1)
		}
	})
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), nil, true); err != nil {
		t.Fatal("drill:", err)
	}
	proxy.Before(nil)
	if _, err = f.read(t, v); !errors.Is(err, os.ErrNotExist) || writes.Load() != 0 {
		t.Fatalf("a drill wrote (%d requests) or restored the blob: %v", writes.Load(), err)
	}
	// bulk-restore never writes a name the drive uses. It reads the pinned version, seals it
	// again under a fresh name and repoints the opened database to it, so whatever happens to
	// the old name meanwhile is left alone (#303 round 3).
	oldKey := objects.DefaultAppPrefix + "/" + f.prefix + v.Blob
	bucket := aws.String(f.cfg.ObjectStorage.Bucket)
	current := func(key string) (string, bool) {
		t.Helper()
		out, err := f.raw.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String(key)})
		if err != nil {
			return "", false
		}
		defer out.Body.Close()
		body, _ := io.ReadAll(out.Body)
		return string(body), true
	}
	openedDB := func(dir string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", "file:"+dir+"/data/ky_server.db")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	refsTo := func(db *sql.DB, blob string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT COUNT(*) FROM drive_versions WHERE blob=?`, blob).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var touchedOld, restoreWrites atomic.Int32
	proxy.Before(func(r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			restoreWrites.Add(1)
			if strings.HasSuffix(r.URL.Path, "/"+v.Blob) {
				touchedOld.Add(1)
			}
		}
	})
	newWrite := func(r *http.Request) bool {
		return (r.Method == http.MethodPut || r.Method == http.MethodPost) && strings.Contains(r.URL.Path, "/blobs/")
	}

	// A failed write leaves the database and the old name as they were: nothing stale current.
	proxy.Refuse(newWrite)
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), f.ledger(t), false); err == nil {
		t.Fatal("a restore whose write failed reported success")
	}
	proxy.Refuse(nil)
	if refsTo(openedDB(opened), v.Blob) != 1 {
		t.Fatal("a failed restore repointed the database")
	}
	if _, ok := current(oldKey); ok {
		t.Fatal("a failed restore revived the deleted blob")
	}

	// Another writer takes the old name while the restore writes: its write stays current.
	var raced atomic.Bool
	proxy.After(func(r *http.Request) {
		if newWrite(r) && raced.CompareAndSwap(false, true) {
			if _, err := f.raw.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String(oldKey), Body: strings.NewReader("concurrent")}); err != nil {
				t.Error(err)
			}
		}
	})
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), f.ledger(t), false); err != nil {
		t.Fatal("restore under the hosted policy:", err)
	}
	proxy.After(nil)
	db := openedDB(opened)
	var restored string
	if err = db.QueryRow(`SELECT blob FROM drive_versions WHERE blob<>?`, v.Blob).Scan(&restored); err != nil || refsTo(db, v.Blob) != 0 {
		t.Fatal("the opened database was not repointed:", err)
	}
	moved := v
	moved.Blob = restored
	if got, err := f.read(t, moved); err != nil || got != "the plan" {
		t.Fatalf("the restored blob reads %q %v", got, err)
	}
	if got, ok := current(oldKey); !ok || !raced.Load() || got != "concurrent" || touchedOld.Load() != 0 {
		t.Fatalf("the old name was touched: %q, %d writes to it", got, touchedOld.Load())
	}
	// Idempotent: the journal skips what is done, and nothing is written.
	restoreWrites.Store(0)
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), f.ledger(t), false); err != nil || restoreWrites.Load() != 0 {
		t.Fatalf("restore rerun: %v, %d writes", err, restoreWrites.Load())
	}

	// A reference that changes while the blob is copied is skipped and reported; the copy is
	// hidden and the database keeps the change.
	backup.ClearFence(t, f.ledger(t)) // a second restore of the cell
	changed := openCapsule(t, payload)
	cdb := openedDB(changed)
	proxy.After(func(r *http.Request) {
		if newWrite(r) {
			if _, err := cdb.Exec(`DELETE FROM drive_versions WHERE blob=?`, v.Blob); err != nil {
				t.Error(err)
			}
		}
	})
	before, _ := f.raw.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: aws.String(objects.DefaultAppPrefix + "/" + f.prefix)})
	if err = backup.RestorePinned(ctx, changed, hosted.S3(), f.ledger(t), false); err == nil || !strings.Contains(err.Error(), "skipped") {
		t.Fatal("a changed reference was not reported:", err)
	}
	proxy.After(nil)
	after, _ := f.raw.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: aws.String(objects.DefaultAppPrefix + "/" + f.prefix)})
	if len(after.Contents) != len(before.Contents) || refsTo(cdb, v.Blob) != 0 {
		t.Fatalf("a skipped blob left its copy current (%d objects, then %d)", len(before.Contents), len(after.Contents))
	}
	if proxy.Denied() != 0 {
		t.Fatal("deposit, drill or restore made a request the hosted policy denies")
	}

	// A manifest that differs from the database's binding is refused, even where S3 cannot tell.
	tampered := openCapsule(t, payload)
	m.Files[0].Digest = strings.Repeat("0", 64)
	raw, _ = json.Marshal(m)
	if err = os.WriteFile(tampered+"/"+backup.BulkManifestPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = backup.RestorePinned(ctx, tampered, f.cfg.ObjectStorage.S3(), nil, true); err == nil {
		t.Fatal("a manifest that differs from the database passed")
	}

	// A pinned version destroyed outright fails the drill and the restore.
	if _, err = f.raw.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.cfg.ObjectStorage.Bucket), Key: aws.String(objects.DefaultAppPrefix + "/" + f.prefix + v.Blob), VersionId: aws.String(m.Files[0].Version)}); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{true, false} {
		if err = backup.RestorePinned(ctx, opened, hosted.S3(), f.ledger(t), check); err == nil {
			t.Fatal("a destroyed pinned version passed, check:", check)
		}
	}
	// The live database still names the old blob, whose pinned version is gone and whose
	// current object a concurrent writer replaced: a deposit refuses it.
	if _, err = backup.Collect(ctx, f.cfg, "1.0.0", backup.PurposeDeposit); err == nil {
		t.Fatal("a deposit pinned a missing blob")
	}

	// Pins mean nothing if a delete can destroy what they name: a deposit into a bucket that
	// keeps no versions is refused. (A fresh bucket: SeaweedFS never removes the null delete
	// marker a probe leaves under suspended versioning, so that bucket could not be cleaned.)
	plain := f.cfg.ObjectStorage
	plain.Bucket = "drive-unversioned-" + uuid.NewString()
	if _, err = f.raw.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(plain.Bucket)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := f.raw.DeleteBucket(context.Background(), &s3.DeleteBucketInput{Bucket: aws.String(plain.Bucket)}); err != nil {
			t.Error(err)
		}
	})
	plain.Endpoint = s3test.HostedPolicy(t, os.Getenv("KY_TEST_S3_ENDPOINT"), plain.Bucket, plain.Prefix).URL
	unversioned := *f.cfg
	unversioned.ObjectStorage = plain
	if _, err = backup.Collect(ctx, &unversioned, "1.0.0", backup.PurposeDeposit); !errors.Is(err, objects.ErrNotVersioned) {
		t.Fatal("unversioned bucket:", err)
	}
}
