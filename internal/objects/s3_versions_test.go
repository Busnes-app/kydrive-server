package objects

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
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
// hosted, through a proxy that enforces the hosted app key's policy (s3test.HostedPolicy).
func hostedPair(t *testing.T) (root, hosted *Bucket, proxy *s3test.Proxy) {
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
		for _, prefix := range []string{"cells/", "versioning-probe/"} {
			if err := root.PurgePrefix(ctx, prefix); err != nil {
				t.Error(err)
			}
		}
		if _, err := root.c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
			t.Error(err)
		}
	})
	if _, err := root.c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(cfg.Bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	proxy = s3test.HostedPolicy(t, cfg.Endpoint, cfg.Bucket, cfg.Prefix)
	cfg.Endpoint = proxy.URL
	if hosted, err = NewBucket(cfg, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	return root, hosted, proxy
}

// publishForTest writes body under name in st.
func publishForTest(t *testing.T, st Store, name, body string) {
	t.Helper()
	w, err := st.Create(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte(body))
	if err := w.Publish(name); err != nil {
		t.Fatal(err)
	}
}

// pinned publishes "blob" under prefix and pins it, as a backup does.
func pinned(t *testing.T, hosted *Bucket, prefix string) Pin {
	t.Helper()
	publishForTest(t, hosted.Store(prefix), "blob", "pinned bytes")
	var pin Pin
	if err := hosted.Pins(context.Background(), prefix, func(p Pin) error { pin = p; return nil }); err != nil || pin.Version == "" {
		t.Fatal("pin:", pin, err)
	}
	return pin
}

// pinnedDeleted is pinned, then deletes the blob, as a blob deleted after a backup.
func pinnedDeleted(t *testing.T, hosted *Bucket, prefix string) Pin {
	t.Helper()
	pin := pinned(t, hosted, prefix)
	if err := hosted.Store(prefix).Remove(context.Background(), "blob"); err != nil {
		t.Fatal(err)
	}
	return pin
}

func eachCopyPath(t *testing.T, fn func(t *testing.T)) {
	for _, multipart := range []bool{false, true} {
		t.Run(map[bool]string{false: "copy", true: "multipart"}[multipart], func(t *testing.T) {
			if multipart {
				old := copyLimit
				copyLimit = 0
				t.Cleanup(func() { copyLimit = old })
			}
			fn(t)
		})
	}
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
	root, hosted, proxy := hostedPair(t)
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
	if err := hosted.PurgePrefix(ctx, prefix); err == nil || proxy.Denied() == 0 {
		t.Fatal("the proxy let a version delete through:", err)
	}
	before := proxy.Denied()
	if err := hosted.HidePrefix(ctx, prefix); err != nil {
		t.Fatal("hide under the hosted policy:", err)
	}
	if proxy.Denied() != before {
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

// Under the hosted policy, a blob deleted after its pin comes back by copy, once. Above the
// single-copy limit the copy goes in parts. An object current under the name is never
// overwritten.
func TestS3RestorePinUnderHostedPolicy(t *testing.T) {
	eachCopyPath(t, func(t *testing.T) {
		root, hosted, proxy := hostedPair(t)
		ctx := context.Background()
		prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
		st := hosted.Store(prefix)
		pin := pinnedDeleted(t, hosted, prefix)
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
		publishForTest(t, st, "blob", "newer")
		if err := hosted.RestorePin(ctx, prefix, pin); !errors.Is(err, fs.ErrExist) {
			t.Fatal("restore over a newer object:", err)
		}
		if got, _ := readForTest(t, st, "blob"); got != "newer" {
			t.Fatal("a restore overwrote a newer object")
		}
		if proxy.Denied() != 0 {
			t.Fatal("restore made a request the hosted policy denies")
		}
	})
}

// A write that takes the name while a restore runs is never lost, with no conditional write:
// one landing under the restore's copy is put back on top; one landing after it stays. Either
// way the restore reports fs.ErrExist.
func TestS3RestorePinNeverReplacesAConcurrentWrite(t *testing.T) {
	for _, when := range []string{"before the copy", "after the copy"} {
		t.Run(when, func(t *testing.T) {
			eachCopyPath(t, func(t *testing.T) {
				root, hosted, proxy := hostedPair(t)
				ctx := context.Background()
				prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
				pin := pinnedDeleted(t, hosted, prefix)
				var raced atomic.Bool
				write := func() {
					if raced.CompareAndSwap(false, true) {
						publishForTest(t, root.Store(prefix), "blob", "newer upload")
					}
				}
				if when == "before the copy" {
					// Just before the restore's first copy request goes upstream.
					proxy.Before(func(r *http.Request) {
						if r.Header.Get("X-Amz-Copy-Source") != "" {
							write()
						}
					})
				} else {
					// Once the copy has committed (CopyObject, or the multipart completion),
					// before the restore hears so.
					proxy.After(func(r *http.Request) {
						q := r.URL.Query()
						if r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "" && !q.Has("uploadId") || r.Method == http.MethodPost && q.Has("uploadId") {
							write()
						}
					})
				}
				if err := hosted.RestorePin(ctx, prefix, pin); !errors.Is(err, fs.ErrExist) || !raced.Load() {
					t.Fatalf("restore across a concurrent write: %v (raced %t)", err, raced.Load())
				}
				if got, err := readForTest(t, hosted.Store(prefix), "blob"); err != nil || got != "newer upload" {
					t.Fatalf("the concurrent write was replaced: %q %v", got, err)
				}
				if proxy.Denied() != 0 {
					t.Fatal("restore made a request the hosted policy denies")
				}
			})
		})
	}
}

// A drill reads the pinned version back whole and writes nothing, deleted blob or not; a
// multipart object (no MD5 ETag) reads back too. A wrong size fails it.
func TestS3ReadPinWritesNothing(t *testing.T) {
	_, hosted, proxy := hostedPair(t)
	ctx := context.Background()
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	pin := pinnedDeleted(t, hosted, prefix)
	old := partSize
	partSize = 5 << 20
	t.Cleanup(func() { partSize = old })
	publishForTest(t, hosted.Store(prefix), "big", strings.Repeat("x", 6<<20)) // multipart: ETag "…-2"
	var big Pin
	if err := hosted.Pins(ctx, prefix, func(p Pin) error {
		if p.Name == "big" {
			big = p
		}
		return nil
	}); err != nil || big.Version == "" {
		t.Fatal("pin:", err)
	}
	var writes atomic.Int32
	proxy.Before(func(r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writes.Add(1)
		}
	})
	for _, p := range []Pin{pin, big} {
		if err := hosted.ReadPin(ctx, prefix, p); err != nil {
			t.Fatal("drill read:", p.Name, err)
		}
	}
	short := pin
	short.Size--
	if err := hosted.ReadPin(ctx, prefix, short); err == nil {
		t.Fatal("a wrong size passed")
	}
	if writes.Load() != 0 || proxy.Denied() != 0 {
		t.Fatalf("a drill wrote %d times, denied %d", writes.Load(), proxy.Denied())
	}
}

// A multipart restore copy that fails is aborted at once (the hosted key may abort), not left
// to the bucket lifecycle.
func TestS3FailedMultipartRestoreAborts(t *testing.T) {
	old := copyLimit
	copyLimit = 0
	t.Cleanup(func() { copyLimit = old })
	root, hosted, proxy := hostedPair(t)
	ctx := context.Background()
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	pin := pinnedDeleted(t, hosted, prefix)
	proxy.Refuse(func(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Query().Has("uploadId") })
	if err := hosted.RestorePin(ctx, prefix, pin); err == nil {
		t.Fatal("a failed completion reported success")
	}
	if n, err := PendingUploadsForTest(ctx, root, root.app+prefix); err != nil || n != 0 {
		t.Fatalf("%d unfinished uploads left: %v", n, err)
	}
	if proxy.Denied() != 0 {
		t.Fatal("the abort was denied")
	}
}

// The hosted key may not read the versioning setting; Versioned probes instead, and a bucket
// that keeps no versions fails the probe. (A never-versioned bucket: SeaweedFS never removes
// the null delete marker a probe leaves under suspended versioning.)
func TestS3VersionedProbesUnderHostedPolicy(t *testing.T) {
	root, hosted, proxy := hostedPair(t)
	ctx := context.Background()
	if err := hosted.Versioned(ctx); err != nil {
		t.Fatal("versioned bucket:", err)
	}
	cfg := S3Config{Endpoint: os.Getenv("KY_TEST_S3_ENDPOINT"), Bucket: "drive-unversioned-" + uuid.NewString(), Region: "us-east-1", AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), PathStyle: true, Prefix: DefaultAppPrefix}
	if _, err := root.c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := root.c.DeleteBucket(context.Background(), &s3.DeleteBucketInput{Bucket: aws.String(cfg.Bucket)}); err != nil {
			t.Error(err)
		}
	})
	plainProxy := s3test.HostedPolicy(t, cfg.Endpoint, cfg.Bucket, cfg.Prefix)
	cfg.Endpoint = plainProxy.URL
	plain, err := NewBucket(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.Versioned(ctx); !errors.Is(err, ErrNotVersioned) {
		t.Fatal("unversioned bucket:", err)
	}
	if proxy.Denied()+plainProxy.Denied() != 0 {
		t.Fatal("the probe made a request the hosted policy denies")
	}
}
