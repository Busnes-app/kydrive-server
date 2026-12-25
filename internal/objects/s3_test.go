package objects_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
)

// s3Config is the test bucket from KY_TEST_S3_* (CI starts a local S3-compatible server), or a
// skip.
func s3Config(t *testing.T) objects.S3Config {
	t.Helper()
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("needs KY_TEST_S3_ENDPOINT, KY_TEST_S3_BUCKET, KY_TEST_S3_ACCESS_KEY and KY_TEST_S3_SECRET_KEY")
	}
	cfg := objects.S3Config{
		Endpoint: endpoint, Region: "us-east-1", Bucket: os.Getenv("KY_TEST_S3_BUCKET"),
		AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY"), PathStyle: true, Prefix: objects.DefaultAppPrefix,
	}
	b, err := objects.NewBucket(cfg, t.TempDir())
	if err == nil {
		err = objects.CreateBucketForTest(context.Background(), b)
	}
	if err != nil {
		t.Fatal("test bucket:", err)
	}
	return cfg
}

// prefix is a key prefix no other test run uses.
func prefix(t *testing.T) string {
	b := make([]byte, 8)
	rand.Read(b)
	return "test-" + hex.EncodeToString(b) + "/"
}

func TestS3(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := prefix(t)
	contract(t, b.Store(p+"store/"))
	treeContract(t, b.Tree(p+"tree/"))
}

// An object larger than one read-ahead window reads back whole, and from any offset.
func TestS3ReadsAcrossWindows(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, ctx := b.Store(prefix(t)), context.Background()
	body := make([]byte, 9<<20+123)
	rand.Read(body)
	w, err := st.Create(ctx, "big")
	if err != nil {
		t.Fatal(err)
	}
	w.Write(body)
	if err := w.Publish(); err != nil {
		t.Fatal(err)
	}
	o, err := st.Open(ctx, "big")
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if o.Size() != int64(len(body)) {
		t.Fatalf("size %d", o.Size())
	}
	got, err := io.ReadAll(io.NewSectionReader(o, 0, o.Size()))
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("whole read differs (%v)", err)
	}
	for _, off := range []int64{0, 1, 4<<20 - 1, 4 << 20, 8<<20 + 5, int64(len(body)) - 10} {
		p := make([]byte, 64<<10)
		n, err := o.ReadAt(p, off)
		want := body[off:min(off+int64(len(p)), int64(len(body)))]
		if !bytes.Equal(p[:n], want) || (n < len(p) && !errors.Is(err, io.EOF)) || (n == len(p) && err != nil) {
			t.Fatalf("ReadAt(%d): %d bytes, %v", off, n, err)
		}
	}
	st.Remove(ctx, "big")
}

// Open reads the first window without a HEAD, so the version it pins is the one that window
// came from: a replacement fails the next window instead of mixing versions. An empty object
// has no first byte and still opens.
func TestS3PinsTheVersionOpenRead(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, ctx := b.Store(prefix(t)), context.Background()
	put := func(name string, body []byte) {
		w, err := st.Create(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(body)
		if err := w.Publish(); err != nil {
			t.Fatal(err)
		}
	}
	put("empty", nil)
	o, err := st.Open(ctx, "empty")
	if err != nil || o.Size() != 0 {
		t.Fatalf("empty object: %v", err)
	}
	if n, err := o.ReadAt(make([]byte, 1), 0); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read of an empty object: %d, %v", n, err)
	}
	o.Close()

	old := make([]byte, 6<<20)
	rand.Read(old)
	put("v", old)
	o, err = st.Open(ctx, "v")
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	if o.Size() != int64(len(old)) {
		t.Fatalf("size %d", o.Size())
	}
	put("v", bytes.Repeat([]byte{'x'}, len(old)))
	p := make([]byte, 16)
	if _, err := o.ReadAt(p, 1); err != nil || !bytes.Equal(p, old[1:17]) {
		t.Fatalf("first window: %v", err)
	}
	if _, err := o.ReadAt(p, 5<<20); err == nil {
		t.Fatal("read the replacement's bytes through the old version's handle")
	}
	st.Remove(ctx, "empty", "v")
}

// A request the service refuses names the operation and key, never the secret.
func TestS3ErrorsNeverCarryTheSecret(t *testing.T) {
	cfg := s3Config(t)
	cfg.SecretKey = "never-in-an-error-" + strings.Repeat("x", 24)
	b, err := objects.NewBucket(cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, ctx := b.Store(prefix(t)), context.Background()
	var errs []error
	_, err = st.Open(ctx, "anything")
	errs = append(errs, err)
	w, _ := st.Create(ctx, "anything")
	io.WriteString(w, "x")
	errs = append(errs, w.Publish(), st.Remove(ctx, "anything"), st.List(ctx, func(string, time.Time) error { return nil }))
	for _, err := range errs {
		if err == nil {
			t.Fatal("a wrong secret was accepted")
		}
		if errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a refused request reads as missing: %v", err)
		}
		if strings.Contains(err.Error(), cfg.SecretKey) || strings.Contains(err.Error(), "Signature=") {
			t.Fatalf("error carries the secret or a signature: %v", err)
		}
	}
}

// NewBucket refuses an endpoint that would send credentials in the clear, and a partial config,
// before any request.
func TestNewBucketRefusesUnsafeConfig(t *testing.T) {
	ok := objects.S3Config{Endpoint: "https://s3.example.test", Region: "r", Bucket: "b", AccessKey: "a", SecretKey: "s", Prefix: "kydrive"}
	if _, err := objects.NewBucket(ok, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	local := ok
	local.Endpoint = "http://127.0.0.1:9000"
	if _, err := objects.NewBucket(local, t.TempDir()); err != nil {
		t.Fatal("http on loopback:", err)
	}
	for name, edit := range map[string]func(*objects.S3Config){
		"http off loopback": func(c *objects.S3Config) { c.Endpoint = "http://s3.example.test" },
		"a path":            func(c *objects.S3Config) { c.Endpoint = "https://s3.example.test/bucket" },
		"credentials in it": func(c *objects.S3Config) { c.Endpoint = "https://a:b@s3.example.test" },
		"no scheme":         func(c *objects.S3Config) { c.Endpoint = "s3.example.test" },
		"no bucket":         func(c *objects.S3Config) { c.Bucket = "" },
		"no secret":         func(c *objects.S3Config) { c.SecretKey = "" },
		"no region":         func(c *objects.S3Config) { c.Region = "" },
	} {
		c := ok
		edit(&c)
		if _, err := objects.NewBucket(c, t.TempDir()); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "b@") || strings.Contains(err.Error(), c.SecretKey+"x") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Publish uploads under Create's context: once that is cancelled, the PUT stops and nothing is
// published.
func TestS3PublishHonoursCancellation(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := b.Store(prefix(t))
	ctx, cancel := context.WithCancel(context.Background())
	w, err := st.Create(ctx, "cancelled")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, "never published")
	cancel()
	if err := w.Publish(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Publish after cancel: %v", err)
	}
	if _, err := st.Open(context.Background(), "cancelled"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a cancelled object was published: %v", err)
	}
}

// Reads run under Open's context: once it is cancelled, or the object is closed, a read fails
// instead of reaching the service.
func TestS3ReadsHonourCancellation(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := b.Store(prefix(t))
	w, err := st.Create(context.Background(), "o")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, "body")
	if err := w.Publish(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	o, err := st.Open(ctx, "o")
	if err != nil {
		t.Fatal(err)
	}
	// One read first, so the bytes are cached: cancellation must refuse those too.
	if _, err := o.ReadAt(make([]byte, 4), 0); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := o.ReadAt(make([]byte, 4), 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after cancel: %v", err)
	}
	o, err = st.Open(context.Background(), "o")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.ReadAt(make([]byte, 4), 0); err != nil {
		t.Fatal(err)
	}
	o.Close()
	if _, err := o.ReadAt(make([]byte, 4), 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("read after Close: %v", err)
	}
}

// A draft larger than one part is uploaded in parts and reads back whole. A multipart upload
// that fails partway, here cancelled after its first part, publishes nothing and leaves no
// parts stored.
func TestS3PublishesInParts(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := prefix(t)
	st := b.Store(p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	objects.SetPartSizeForTest(t, 5<<20, func(n int32) {
		if n == 1 {
			cancel()
		}
	})
	data := make([]byte, 11<<20+123) // three parts, the last short
	rand.Read(data)
	put := func(ctx context.Context, name string) error {
		w, err := st.Create(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Discard()
		if _, err := w.Write(data); err != nil {
			return err
		}
		return w.Publish()
	}
	if err := put(ctx, "cut"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled multipart upload: %v", err)
	}
	if _, err := st.Open(context.Background(), "cut"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a cut upload was published: %v", err)
	}
	if n, err := objects.PendingUploadsForTest(context.Background(), b, p); err != nil || n != 0 {
		t.Fatalf("a cut upload left %d pending: %v", n, err)
	}
	if err := put(context.Background(), "whole"); err != nil {
		t.Fatal(err)
	}
	o, err := st.Open(context.Background(), "whole")
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	got := make([]byte, len(data))
	if n, err := o.ReadAt(got, 0); (err != nil && err != io.EOF) || n != len(data) || o.Size() != int64(len(data)) || !bytes.Equal(got, data) {
		t.Fatalf("read back %d of %d bytes (size %d): %v", n, len(data), o.Size(), err)
	}
}

func TestS3RemovesNestedOrgNamespace(t *testing.T) {
	b, err := objects.NewBucket(s3Config(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, p := context.Background(), prefix(t)
	for _, kind := range []string{"blobs/", "search/", "staging/session/"} {
		st := b.Store(p + "orgs/org-a/" + kind)
		draft, err := st.Create(ctx, "object")
		if err != nil {
			t.Fatal(err)
		}
		draft.Write([]byte("sealed"))
		if err := draft.Publish(); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Tree(p+"orgs/").RemoveAll(ctx, "org-a"); err != nil {
		t.Fatal(err)
	}
	count := 0
	if err := b.Tree(p+"orgs/").List(ctx, func(string, time.Time) error { count++; return nil }); err != nil || count != 0 {
		t.Fatal("nested org objects survived", count, err)
	}
}
