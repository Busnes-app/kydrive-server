package objects

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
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
			w, err := st.Create(ctx, "object")
			if err != nil {
				t.Fatal(err)
			}
			w.Write([]byte(body))
			if err := w.Publish(); err != nil {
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

// pinned publishes "blob" under prefix and pins it, as a backup does.
// pinnedDeleted is pinned, then deletes the blob, as a blob deleted after a backup.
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
		w, err := hosted.Store(prefix+kind).Create(ctx, "object")
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("sealed"))
		if err := w.Publish(); err != nil {
			t.Fatal(err)
		}
	}
	if empty, err := hosted.PrefixEmpty(ctx, prefix); err != nil || empty {
		t.Fatal("PrefixEmpty before hiding:", empty, err)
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
	if empty, err := hosted.PrefixEmpty(ctx, prefix); err != nil || !empty {
		t.Fatal("PrefixEmpty after hiding:", empty, err)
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
// A write that takes the name while a restore runs is never lost, with no conditional write:
// one landing under the restore's copy is put back on top; one landing after it stays. Either
// way the restore reports fs.ErrExist.
// A drill reads the pinned version back whole and writes nothing, deleted blob or not; a
// multipart object (no MD5 ETag) reads back too. A wrong size fails it.
// A multipart restore copy that fails is aborted at once (the hosted key may abort), not left
// to the bucket lifecycle.
// The hosted key may not read the versioning setting; Versioned probes instead, and a bucket
// that keeps no versions fails the probe. (A never-versioned bucket: SeaweedFS never removes
// the null delete marker a probe leaves under suspended versioning.)
// A publish the service has not finished by PublishLimit is cancelled, so it can never land
// later (drive.WriteFence relies on it).
func TestS3PublishHasADeadline(t *testing.T) {
	root, hosted, proxy := hostedPair(t)
	old := PublishLimit
	PublishLimit = 500 * time.Millisecond
	t.Cleanup(func() { PublishLimit = old })
	proxy.Before(func(r *http.Request) {
		if r.Method == http.MethodPut {
			select { // a stalled upload: hold it until the client gives up, or 5 s
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	})
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	w, err := hosted.Store(prefix).Create(context.Background(), "blob")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("stalled"))
	start := time.Now()
	if err := w.Publish(); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("a stalled publish ran past its deadline: %v after %s", err, time.Since(start))
	}
	time.Sleep(time.Second)
	if _, err := readForTest(t, root.Store(prefix), "blob"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a cancelled publish landed:", err)
	}
}

// fakeJournal is a WriteJournal in memory whose Begin and End can be made to fail.
type fakeJournal struct {
	mu                sync.Mutex
	pending           map[string]time.Time
	beginErr, endErr  error
	begins, endsCalls int
}

func (j *fakeJournal) Begin(_ context.Context, key string, deadline time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.begins++
	if j.beginErr != nil {
		return j.beginErr
	}
	j.pending[key] = deadline
	return nil
}

func (j *fakeJournal) End(_ context.Context, key string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.endsCalls++
	if j.endErr != nil {
		return j.endErr
	}
	delete(j.pending, key)
	return nil
}

// The write journal fails closed: a publish whose record cannot be written sends nothing; a
// confirmed publish clears its record; one stored whose record cannot be cleared counts as
// failed; and one whose request times out stays recorded even when the service commits it
// after the client gave up, as it does here.
func TestS3JournalFailsClosed(t *testing.T) {
	root, hosted, proxy := hostedPair(t)
	old := PublishLimit
	t.Cleanup(func() { PublishLimit = old })
	j := &fakeJournal{pending: map[string]time.Time{}}
	hosted.SetJournal(j)
	ctx := context.Background()
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	var puts atomic.Int32
	var lateCommit atomic.Bool
	proxy.Before(func(r *http.Request) {
		if r.Method != http.MethodPut {
			return
		}
		puts.Add(1)
		if lateCommit.Load() {
			select { // the client gives up (or 2 s pass, well past its deadline); the service commits anyway
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			w, err := root.Store(prefix).Create(context.Background(), "late")
			if err == nil {
				w.Write([]byte("late"))
				w.Publish()
			}
		}
	})
	publish := func(name string) error {
		w, err := hosted.Store(prefix).Create(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(name))
		return w.Publish()
	}

	j.beginErr = errors.New("database unavailable")
	if err := publish("refused"); err == nil || puts.Load() != 0 {
		t.Fatalf("an unjournalled publish was sent: %v, %d PUTs", err, puts.Load())
	}
	j.beginErr = nil
	if err := publish("ok"); err != nil || len(j.pending) != 0 {
		t.Fatalf("a confirmed publish: %v, pending %v", err, j.pending)
	}
	j.endErr = errors.New("database unavailable")
	if err := publish("unconfirmed"); err == nil || j.pending[prefix+"unconfirmed"].IsZero() {
		t.Fatalf("a stored publish with its record kept counted as done: %v, pending %v", err, j.pending)
	}
	j.endErr = nil
	PublishLimit = 500 * time.Millisecond
	lateCommit.Store(true)
	start := time.Now()
	if err := publish("late"); err == nil {
		t.Fatal("a timed-out publish succeeded")
	}
	deadline := j.pending[prefix+"late"]
	if deadline.IsZero() || deadline.Before(start) || deadline.After(start.Add(time.Second)) {
		t.Fatalf("the timed-out publish is not recorded with its deadline: %v", j.pending)
	}
	time.Sleep(3 * time.Second)
	if _, err := readForTest(t, root.Store(prefix), "late"); err != nil {
		t.Fatal("the late commit did not land, so this test proves nothing:", err)
	}
}

// HideKey hides one current key under the hosted policy, reporting it was current, and
// confirms it is not; a key not current is reported so and left alone.
func TestS3HideKeyUnderHostedPolicy(t *testing.T) {
	root, hosted, proxy := hostedPair(t)
	ctx := context.Background()
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	w, err := hosted.Store(prefix).Create(ctx, "late")
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("late"))
	if err := w.Publish(); err != nil {
		t.Fatal(err)
	}
	if was, err := hosted.HideKey(ctx, prefix+"late"); err != nil || !was {
		t.Fatal("hide a current key:", was, err)
	}
	if _, err := readForTest(t, root.Store(prefix), "late"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("still current after HideKey:", err)
	}
	if was, err := hosted.HideKey(ctx, prefix+"late"); err != nil || was {
		t.Fatal("hide a key no longer current:", was, err)
	}
	if proxy.Denied() != 0 {
		t.Fatal("HideKey made a request the hosted policy denies")
	}
}

// publishForTest writes body under name in st.
func publishForTest(t *testing.T, st Store, name, body string) {
	t.Helper()
	w, err := st.Create(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte(body))
	if err := w.Publish(); err != nil {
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

	// A probe never stays current: not after a failed hide (the next probe hides it), and not
	// when the service stores a PUT whose client gave up.
	probes := func() int {
		t.Helper()
		n := 0
		if err := root.list(ctx, root.app+versioningProbes, false, func(string, time.Time) error { n++; return nil }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	proxy.Refuse(func(r *http.Request) bool { // every attempt, retries included
		return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, versioningProbes)
	})
	if err := hosted.Versioned(ctx); err == nil || probes() != 1 {
		t.Fatalf("a failed hide: %v, %d current probes", err, probes())
	}
	proxy.Refuse(nil)
	proxy.After(func(r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, versioningProbes) {
			select { // stored, but the client gives up first
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}
	})
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := hosted.Versioned(short); err == nil || probes() != 0 {
		t.Fatalf("a probe whose PUT timed out: %v, %d current probes", err, probes())
	}
	proxy.After(nil)
	if err := hosted.Versioned(ctx); err != nil || probes() != 0 {
		t.Fatalf("after a clean probe: %v, %d current probes", err, probes())
	}
	if proxy.Denied()+plainProxy.Denied() != 0 {
		t.Fatal("the probe made a request the hosted policy denies")
	}
}

// A PinStore reads the pinned version, even of a deleted blob, and writes nothing.
func TestS3PinStoreReadsThePinnedVersion(t *testing.T) {
	_, hosted, proxy := hostedPair(t)
	ctx := context.Background()
	prefix := "cells/e2e-1/orgs/" + uuid.NewString() + "/blobs/"
	pin := pinnedDeleted(t, hosted, prefix)
	st := hosted.PinStore(prefix, map[string]string{pin.Name: pin.Version})
	if got, err := readForTest(t, st, pin.Name); err != nil || got != "pinned bytes" {
		t.Fatalf("pinned read %q %v", got, err)
	}
	if _, err := st.Open(ctx, "other"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("an unlisted name opened:", err)
	}
	if _, err := st.Create(ctx, "blob"); !errors.Is(err, fs.ErrPermission) {
		t.Fatal("a pin store accepted a write:", err)
	}
	if err := st.Remove(ctx, pin.Name); !errors.Is(err, fs.ErrPermission) || proxy.Denied() != 0 {
		t.Fatal("a pin store accepted a removal:", err)
	}
}
