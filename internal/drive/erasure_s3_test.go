package drive_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/objects/s3test"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

// s3ErasureBackend puts every blob in o.root into a fresh versioned bucket and returns a
// store of them reached through the hosted policy. While late is on, every delete of a blob
// is followed at once by a write of it, before the deleter hears back.
func s3ErasureBackend(t *testing.T, o *orgs) erasureBackend {
	t.Helper()
	ctx := context.Background()
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	cfg := objects.S3Config{Endpoint: endpoint, Bucket: "drive-erase-" + uuid.NewString(), Region: "us-east-1", PathStyle: true,
		Prefix: objects.DefaultAppPrefix, AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY")}
	admin := s3.New(s3.Options{BaseEndpoint: &endpoint, Region: cfg.Region, UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: cfg.AccessKey, SecretAccessKey: cfg.SecretKey}, nil
		})})
	if _, err := admin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &cfg.Bucket}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: &cfg.Bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	root, err := objects.NewBucket(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.PurgePrefix(context.Background(), "cells/"); err != nil {
			t.Error(err)
		}
		if _, err := admin.DeleteBucket(context.Background(), &s3.DeleteBucketInput{Bucket: &cfg.Bucket}); err != nil {
			t.Error(err)
		}
	})
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	put := func(st objects.Store, name string) {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(o.root, name))
		if err != nil {
			t.Fatal(err)
		}
		w, err := st.Create(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(body)
		if err := w.Publish(); err != nil {
			t.Fatal(err)
		}
	}
	files, err := os.ReadDir(o.root)
	if err != nil || len(files) == 0 {
		t.Fatal("no blobs to copy:", err)
	}
	for _, f := range files {
		put(root.Store(prefix), f.Name())
	}
	proxy := s3test.HostedPolicy(t, endpoint, cfg.Bucket, cfg.Prefix)
	cfg.Endpoint = proxy.URL
	hosted, err := objects.NewBucket(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var late atomic.Bool
	proxy.After(func(r *http.Request) {
		if late.Load() && r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/blobs/") {
			put(root.Store(prefix), r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		}
	})
	t.Cleanup(func() {
		if proxy.Denied() != 0 {
			t.Error("the erasure made a request the hosted policy denies")
		}
	})
	return erasureBackend{hosted.Store(prefix), late.Store}
}
