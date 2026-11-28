package objects

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

func TestValidAppPrefix(t *testing.T) {
	for _, ok := range []string{"kydrive", "kynotes", "ky-drive.2"} {
		if !ValidAppPrefix(ok) {
			t.Error("refused", ok)
		}
	}
	cfg := S3Config{Endpoint: "https://s3.example.test", Region: "r", Bucket: "b", AccessKey: "a", SecretKey: "s"}
	for _, bad := range []string{"", "/kydrive", "kydrive/", "ky/drive", "..", "ky..drive", "KyDrive", ".kydrive"} {
		if ValidAppPrefix(bad) {
			t.Error("accepted", bad)
		}
		cfg.Prefix = bad
		if _, err := NewBucket(cfg, t.TempDir()); err == nil {
			t.Error("NewBucket accepted", bad)
		}
	}
}

// Two apps keep the same org and cell in one bucket. Purging the org in KyDrive must leave
// the other app's objects, and a pre-prefix app's unprefixed keys, untouched.
func TestS3PurgeLeavesAnotherAppsObjectsInASharedBucket(t *testing.T) {
	if os.Getenv("KY_TEST_S3_ENDPOINT") == "" {
		t.Skip("requires KY_TEST_S3_*")
	}
	ctx := context.Background()
	cfg := S3Config{Endpoint: os.Getenv("KY_TEST_S3_ENDPOINT"), Bucket: "drive-shared-" + uuid.NewString(), Region: "us-east-1", AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), PathStyle: true}
	open := func(app string) *Bucket {
		c := cfg
		c.Prefix = app
		b, err := NewBucket(c, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	drive, notes := open("kydrive"), open("kynotes")
	if _, err := drive.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		t.Fatal(err)
	}
	org := "cells/e2e-1/orgs/" + uuid.NewString() + "/"
	legacy := org + "blobs/object"
	t.Cleanup(func() {
		_ = drive.PurgePrefix(ctx, org)
		_ = notes.PurgePrefix(ctx, org)
		_, _ = drive.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(legacy)})
		_, _ = drive.c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(cfg.Bucket)})
	})
	for _, b := range []*Bucket{drive, notes} {
		w, err := b.Store(org + "blobs/").Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("body"))
		if err := w.Publish("object"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := drive.c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(legacy), Body: strings.NewReader("legacy")}); err != nil {
		t.Fatal(err)
	}
	if err := drive.PurgePrefix(ctx, org); err != nil {
		t.Fatal(err)
	}
	keys := func(prefix string) int {
		page, err := drive.c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(cfg.Bucket), Prefix: aws.String(prefix)})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Contents)
	}
	if n := keys("kydrive/" + org); n != 0 {
		t.Fatalf("purge kept %d of KyDrive's own objects", n)
	}
	if keys("kynotes/"+org) != 1 {
		t.Fatal("KyDrive's purge deleted another app's object")
	}
	if keys(legacy) != 1 {
		t.Fatal("KyDrive's purge deleted an unprefixed key")
	}
}
