package backup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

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
		`UPDATE drive_orgs SET grant_ceiling=1099511627776,grant_expires=extract(epoch from now())::bigint+3600,report_inflight=0`,
		`INSERT INTO server_settings(key,value,updated_at) VALUES('orgs_fresh_until','99999999999',CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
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

// pinSize is the stored size of the one blob m pins.
func pinSize(m backup.BulkManifest) int64 {
	return drive.OrgSealedSize(m.Files[0].Org, m.Files[0].Size)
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
// its capsule pins the blob's S3 version, a drill restores a copy to a scratch name without
// touching the blob, and a restore brings back a blob deleted after the deposit. Deposit,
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

	// While the blob is current, the drill restores a copy of it to a scratch name and hides
	// that again, leaving the blob as it was.
	scratch := aws.String(objects.DefaultAppPrefix + "/" + strings.TrimSuffix(f.prefix, "blobs/") + "restore-drill/")
	drilled := func() (versions, markers int) {
		t.Helper()
		out, err := f.raw.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(f.cfg.ObjectStorage.Bucket), Prefix: scratch})
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range out.Versions {
			if aws.ToInt64(v.Size) != pinSize(m) {
				t.Fatal("a drill copy differs in size")
			}
		}
		return len(out.Versions), len(out.DeleteMarkers)
	}
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), true); err != nil {
		t.Fatal("drill:", err)
	}
	if got, err := f.read(t, v); err != nil || got != "the plan" {
		t.Fatal("a drill changed the blob:", got, err)
	}
	if n, mk := drilled(); n != 1 || mk != 1 {
		t.Fatalf("the drill did not restore and hide one copy: %d versions, %d markers", n, mk)
	}

	// Purged after the deposit: the drill still finds the pinned version but copies nothing,
	// so no erased bytes gain another copy, and the blob stays deleted.
	if err = f.blobs.Remove(ctx, v.Blob); err != nil {
		t.Fatal(err)
	}
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), true); err != nil {
		t.Fatal("drill check:", err)
	}
	if _, err = f.read(t, v); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a drill restored the blob itself:", err)
	}
	if n, mk := drilled(); n != 1 || mk != 1 {
		t.Fatalf("a drill copied a deleted blob: %d versions, %d markers", n, mk)
	}
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), false); err != nil {
		t.Fatal("restore under the hosted policy:", err)
	}
	if got, err := f.read(t, v); err != nil || got != "the plan" {
		t.Fatalf("restored %q %v", got, err)
	}
	// Idempotent: a second restore finds the restored copy current already.
	if err = backup.RestorePinned(ctx, opened, hosted.S3(), false); err != nil {
		t.Fatal("restore rerun:", err)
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
	if err = backup.RestorePinned(ctx, tampered, f.cfg.ObjectStorage.S3(), true); err == nil {
		t.Fatal("a manifest that differs from the database passed")
	}

	// A pinned version destroyed outright fails the drill and the restore.
	if _, err = f.raw.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(f.cfg.ObjectStorage.Bucket), Key: aws.String(objects.DefaultAppPrefix + "/" + f.prefix + v.Blob), VersionId: aws.String(m.Files[0].Version)}); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{true, false} {
		if err = backup.RestorePinned(ctx, opened, hosted.S3(), check); err == nil {
			t.Fatal("a destroyed pinned version passed, check:", check)
		}
	}
	// The restored copy is a version of its own: delete it too, and the blob is missing.
	if err = f.blobs.Remove(ctx, v.Blob); err != nil {
		t.Fatal(err)
	}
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
