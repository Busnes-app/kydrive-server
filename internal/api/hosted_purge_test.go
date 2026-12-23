package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/objects/s3test"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

// A hosted org purge completes under the hosted bucket policy, which denies every version
// delete: the org's objects are hidden behind delete markers (their versions stay for the
// bucket lifecycle), its rows and key go, it is marked purged, and platform staff see when
// its objects leave storage. Runs on SQLite and PostgreSQL.
func TestHostedOrgPurgeUnderHostedBucketPolicy(t *testing.T) {
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("requires KY_TEST_S3_*")
	}
	ctx := t.Context()
	const cell = "test-cell"
	cfg := config.ObjectStorageConfig{Endpoint: endpoint, Bucket: "drive-purge-" + uuid.NewString(), Region: "us-east-1", PathStyle: true,
		Prefix: objects.DefaultAppPrefix, AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY")}
	root, err := objects.NewBucket(cfg.S3(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	admin := s3.New(s3.Options{BaseEndpoint: &endpoint, Region: cfg.Region, UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: cfg.AccessKey, SecretAccessKey: cfg.SecretKey}, nil
		}),
	})
	if _, err := admin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &cfg.Bucket}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := root.PurgePrefix(ctx, "cells/"); err != nil {
			t.Error(err)
		}
		if _, err := admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &cfg.Bucket}); err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: &cfg.Bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	proxy := s3test.HostedPolicy(t, endpoint, cfg.Bucket, cfg.Prefix)
	cfg.Endpoint = proxy.URL

	m := setupEmptyMultiServer(t, cell)
	m.cfg.ObjectStorage = cfg
	m.srv = api.NewServer(m.cfg, m.st)
	t.Cleanup(m.srv.Close)
	if err := m.srv.StorageConfigurationError(); err != nil {
		t.Fatal(err)
	}
	d := m.st.Drive()
	if err := d.ConfigureCells(ctx); err != nil {
		t.Fatal(err)
	}
	org := uuid.NewString()
	if _, err := d.ApplyOrgs(ctx, []suitedir.Org{{ID: org, HomeRegion: cell, Status: suitedir.OrgActive, Revision: 1, Enabled: true}}, 1); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE drive_orgs SET grant_ceiling=1099511627776,grant_expires=unixepoch()+900 WHERE id='` + org + `'`,
		`INSERT INTO users(id,username,email,display_name,password_hash,role,status,sso_provider,recovery_codes_hash,created_at,updated_at,org_id) VALUES('member','member','member@test.local','','','user','active','local','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'` + org + `')`,
		`INSERT INTO users(id,username,email,display_name,password_hash,role,status,sso_provider,recovery_codes_hash,created_at,updated_at,org_id) VALUES('staff','staff','staff@test.local','','','admin','active','local','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'` + testStaffOrg + `')`,
	} {
		if _, err := m.db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	prefix, err := d.ObjectPrefix(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	// A file in the member's My files, and staging left behind, through the hosted key.
	hosted, err := objects.NewBucket(cfg.S3(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := d.EnsurePersonalWorkspace(ctx, "member")
	if err != nil {
		t.Fatal(err)
	}
	k, err := d.KeysFor(ctx, ws)
	if err != nil {
		t.Fatal(err)
	}
	v, err := drive.WriteBlob(hosted.Store(prefix+"blobs/"), k, strings.NewReader("org data"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Publish(ctx, "member", drive.File{Workspace: ws, Name: "plan.txt"}, v, 0); err != nil {
		t.Fatal(err)
	}
	w, err := hosted.Tree(prefix + "staging/").Sub("session").Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("segment"))
	if err := w.Publish("0"); err != nil {
		t.Fatal(err)
	}

	if _, err := d.ApplyOrgs(ctx, []suitedir.Org{{ID: org, HomeRegion: cell, Status: suitedir.OrgDeleted, Revision: 2, Enabled: false}}, 2); err != nil {
		t.Fatal(err)
	}
	api.PurgeLifecycleForTest(m.srv, ctx)

	if proxy.Denied() != 0 {
		t.Fatal("the purge made a request the hosted policy denies")
	}
	count := func(q string) int { return m.count(t, q, org) }
	if count(`SELECT COUNT(*) FROM drive_orgs WHERE id=? AND purged=1 AND storage_erasure_due IS NULL`) != 1 ||
		count(`SELECT COUNT(*) FROM drive_org_keys WHERE org_id=?`) != 0 || count(`SELECT COUNT(*) FROM users WHERE org_id=?`) != 0 {
		t.Fatal("the org purge did not complete, or was dated before its write fence")
	}
	// A pass after the write fence hides the prefix again, finds it empty and dates it.
	fenced := time.Now().Add(drive.WriteFence())
	d.SetClock(func() time.Time { return fenced })
	t.Cleanup(func() { d.SetClock(nil) })
	api.PurgeLifecycleForTest(m.srv, ctx)
	if count(`SELECT COUNT(*) FROM drive_orgs WHERE id=? AND storage_erasure_due IS NOT NULL`) != 1 || proxy.Denied() != 0 {
		t.Fatal("a hide after the fence did not date the purge")
	}
	current, err := admin.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &cfg.Bucket, Prefix: aws.String(objects.DefaultAppPrefix + "/" + prefix)})
	if err != nil || len(current.Contents) != 0 {
		t.Fatalf("objects still current: %v %v", current.Contents, err)
	}
	versions, err := admin.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: &cfg.Bucket, Prefix: aws.String(objects.DefaultAppPrefix + "/" + prefix)})
	// The blob may carry two markers: the purge's, then the removal of the blobs it returned.
	if err != nil || len(versions.Versions) != 2 || len(versions.DeleteMarkers) < 2 {
		t.Fatalf("want 2 versions behind markers for the lifecycle: %d, %d, %v", len(versions.Versions), len(versions.DeleteMarkers), err)
	}

	sm := auth.NewSessionManager(m.st, m.cfg.Security)
	rec := httptest.NewRecorder()
	if _, _, err := sm.IssueSession(ctx, rec, httptest.NewRequest(http.MethodPost, "/", nil), &store.User{ID: "staff", Username: "staff", Role: "admin", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/drive/erasure-status?org="+org, nil)
	req.AddCookie(rec.Result().Cookies()[0])
	res := httptest.NewRecorder()
	m.srv.ServeHTTP(res, req)
	var status struct {
		Done  bool      `json:"done"`
		Due   time.Time `json:"storage_erasure_due_at"`
		Basis string    `json:"storage_erasure_due_basis"`
	}
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &status) != nil || !status.Done || status.Basis != "conditional_lifecycle_estimate" {
		t.Fatalf("status: %d %s", res.Code, res.Body)
	}
	if want := fenced.Add(objects.NoncurrentRetention); status.Due.Before(want.Add(-time.Second)) || status.Due.After(want.Add(time.Minute)) {
		t.Fatalf("storage due %s, want about %s", status.Due, want)
	}
}
