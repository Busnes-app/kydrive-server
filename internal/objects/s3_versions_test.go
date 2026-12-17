package objects

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects/s3test"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

func TestS3PurgeErasesVersionsAndDeleteMarkers(t *testing.T) {
	if os.Getenv("KY_TEST_S3_ENDPOINT") == "" {
		t.Skip("requires KY_TEST_S3_*")
	}
	ctx := context.Background()
	cfg := S3Config{Endpoint: os.Getenv("KY_TEST_S3_ENDPOINT"), Bucket: "drive-versions-" + uuid.NewString(), Region: "us-east-1", AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), PathStyle: true, Prefix: DefaultAppPrefix}
	b, err := NewBucket(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		t.Fatal(err)
	}
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/"
	t.Cleanup(func() {
		if err := b.PurgePrefix(ctx, prefix); err != nil {
			t.Error(err)
		}
		if _, err := b.c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
			t.Error(err)
		}
	})
	if _, err := b.c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(cfg.Bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"search/", "blobs/", "staging/session/"} {
		st := b.Store(prefix + kind)
		for _, body := range []string{"first", "second"} {
			w, err := st.Create(ctx)
			if err != nil {
				t.Fatal(err)
			}
			w.Write([]byte(body))
			if err := w.Publish("object"); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Remove(ctx, "object"); err != nil {
			t.Fatal(err)
		}
	}
	before, err := b.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(cfg.Bucket), Prefix: aws.String(b.app + prefix)})
	if err != nil || len(before.Versions) < 6 || len(before.DeleteMarkers) < 3 {
		t.Fatal("fixture lacks versioned objects and markers", err)
	}
	if err := b.PurgePrefix(ctx, prefix); err != nil {
		t.Fatal(err)
	}
	after, err := b.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(cfg.Bucket), Prefix: aws.String(b.app + prefix)})
	if err != nil || len(after.Versions) != 0 || len(after.DeleteMarkers) != 0 {
		t.Fatal("versions survived org erasure", err)
	}
	if err := b.PurgePrefix(ctx, strings.TrimSuffix(prefix, "/")); err == nil {
		t.Fatal("accepted non-directory prefix")
	}
}

// hostedPair is a fresh versioned bucket reached two ways: root, with every right, and
// hosted, through a proxy that enforces the hosted app key's policy (no version deletes).
func hostedPair(t *testing.T) (root, hosted *Bucket, denied *s3test.Denied) {
	t.Helper()
	if os.Getenv("KY_TEST_S3_ENDPOINT") == "" {
		t.Skip("requires KY_TEST_S3_*")
	}
	ctx := context.Background()
	cfg := S3Config{Endpoint: os.Getenv("KY_TEST_S3_ENDPOINT"), Bucket: "drive-hosted-" + uuid.NewString(), Region: "us-east-1", AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), PathStyle: true, Prefix: DefaultAppPrefix}
	root, err := NewBucket(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.PurgePrefix(ctx, "cells/"); err != nil {
			t.Error(err)
		}
		if _, err := root.c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
			t.Error(err)
		}
	})
	if _, err := root.c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(cfg.Bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	cfg.Endpoint, denied = s3test.DenyVersionDeletes(t, cfg.Endpoint)
	if hosted, err = NewBucket(cfg, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return root, hosted, denied
}

func (b *Bucket) versionsForTest(t *testing.T, prefix string) (versions, markers int) {
	t.Helper()
	out, err := b.c.ListObjectVersions(context.Background(), &s3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(b.app + prefix)})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Versions), len(out.DeleteMarkers)
}

func readForTest(t *testing.T, st Store, name string) (string, error) {
	t.Helper()
	o, err := st.Open(context.Background(), name)
	if err != nil {
		return "", err
	}
	defer o.Close()
	body := make([]byte, o.Size())
	_, err = o.ReadAt(body, 0)
	return string(body), err
}

// Under the hosted policy an org's objects are hidden with markers, never erased by version:
// the versions stay for the bucket lifecycle, and no request names a version to delete.
func TestS3HidePrefixUnderHostedPolicy(t *testing.T) {
	root, hosted, denied := hostedPair(t)
	ctx := context.Background()
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/"
	for _, kind := range []string{"blobs/", "search/", "staging/session/"} {
		w, err := hosted.Store(prefix + kind).Create(ctx)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("sealed"))
		if err := w.Publish("object"); err != nil {
			t.Fatal(err)
		}
	}
	if err := hosted.PurgePrefix(ctx, prefix); err == nil || denied.Count() == 0 {
		t.Fatal("the proxy let a version delete through:", err)
	}
	before := denied.Count()
	if err := hosted.HidePrefix(ctx, prefix); err != nil {
		t.Fatal("hide under the hosted policy:", err)
	}
	if denied.Count() != before {
		t.Fatal("hiding asked for a version delete")
	}
	var current int
	if err := root.list(ctx, root.app+prefix, false, func(string, time.Time) error { current++; return nil }); err != nil || current != 0 {
		t.Fatal("objects still current after hiding:", current, err)
	}
	if v, m := root.versionsForTest(t, prefix); v != 3 || m != 3 {
		t.Fatalf("want 3 versions behind 3 markers for the lifecycle, have %d and %d", v, m)
	}
	if err := hosted.HidePrefix(ctx, prefix); err != nil {
		t.Fatal("hiding again:", err)
	}
	if err := hosted.HidePrefix(ctx, strings.TrimSuffix(prefix, "/")); err == nil {
		t.Fatal("accepted non-directory prefix")
	}
}

// Under the hosted policy, a blob deleted after its pin comes back by copy, once; a drill
// restores a copy to a scratch name and hides it, leaving the blob as it was. Above the
// single-copy limit the copy goes in parts.
func TestS3RestorePinUnderHostedPolicy(t *testing.T) {
	for _, multipart := range []bool{false, true} {
		t.Run(map[bool]string{false: "copy", true: "multipart"}[multipart], func(t *testing.T) {
			if multipart {
				old := copyLimit
				copyLimit = 0
				t.Cleanup(func() { copyLimit = old })
			}
			root, hosted, denied := hostedPair(t)
			ctx := context.Background()
			org := "cells/e2e-1/orgs/" + uuid.NewString() + "/"
			prefix, scratch := org+"blobs/", org+"restore-drill/"
			st := hosted.Store(prefix)
			w, err := st.Create(ctx)
			if err != nil {
				t.Fatal(err)
			}
			w.Write([]byte("pinned bytes"))
			if err := w.Publish("blob"); err != nil {
				t.Fatal(err)
			}
			var pin Pin
			if err := hosted.Pins(ctx, prefix, func(p Pin) error { pin = p; return nil }); err != nil || pin.Version == "" {
				t.Fatal("pin:", pin, err)
			}
			if err := st.Remove(ctx, "blob"); err != nil {
				t.Fatal(err)
			}

			if err := hosted.DrillPin(ctx, prefix, scratch, pin); err != nil {
				t.Fatal("drill:", err)
			}
			if _, err := readForTest(t, st, "blob"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("a drill restored the blob itself:", err)
			}
			if _, err := readForTest(t, hosted.Store(scratch), "blob"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("a drill left its copy current:", err)
			}

			if err := hosted.RestorePin(ctx, prefix, pin); err != nil {
				t.Fatal("restore under the hosted policy:", err)
			}
			if got, err := readForTest(t, st, "blob"); err != nil || got != "pinned bytes" {
				t.Fatalf("restored %q, %v", got, err)
			}
			versions, _ := root.versionsForTest(t, prefix)
			if err := hosted.RestorePin(ctx, prefix, pin); err != nil {
				t.Fatal("restore rerun:", err)
			}
			if again, _ := root.versionsForTest(t, prefix); again != versions {
				t.Fatal("a rerun copied again")
			}
			// Another object under the name is never overwritten.
			w, _ = st.Create(ctx)
			w.Write([]byte("newer"))
			if err := w.Publish("blob"); err != nil {
				t.Fatal(err)
			}
			if err := hosted.RestorePin(ctx, prefix, pin); !errors.Is(err, fs.ErrExist) {
				t.Fatal("restore over a newer object:", err)
			}
			if denied.Count() != 0 {
				t.Fatal("restore or drill asked for a version delete")
			}
		})
	}
}
