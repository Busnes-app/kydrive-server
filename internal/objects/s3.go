package objects

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// partSize is the multipart part size. A draft larger than one part is uploaded in parts: S3
// refuses a single PUT over 5 GiB, and an upload over 10,000 parts.
var partSize int64 = 64 << 20

// partDone runs after each uploaded part (tests only).
var partDone = func(int32) {}

// PublishLimit is the floor of one S3 Publish's deadline, hedged and multipart uploads
// included (PublishTimeout): past its deadline the upload is cancelled, so no write of that
// draft can land later. A multi-tenant write's context also ends PublishLimit after its
// request may last publish, which keeps every hosted write inside drive.WriteFence.
var PublishLimit = 30 * time.Minute

// PublishRate is the slowest sustained upload rate, in bytes per second, a Publish is given
// time for beyond PublishLimit.
const PublishRate = 4 << 20

// PublishTimeout is the deadline of a Publish of size bytes: PublishLimit plus the size at
// PublishRate. KYDRIVE_MAX_FILE_SIZE's 10 GiB default gets about 73 minutes; S3's 5 TiB
// object limit about 15 days. A context with an earlier deadline ends it sooner.
func PublishTimeout(size int64) time.Duration {
	return PublishLimit + time.Duration(max(size, 0)/PublishRate)*time.Second
}

// S3Config names a bucket on an S3-compatible service. The secret is never logged or put in an
// error.
type S3Config struct {
	Endpoint  string // https://host[:port]; http only for a loopback host
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	PathStyle bool   // the bucket in the path, not the host name (MinIO and most self-hosted services)
	Prefix    string // the app's first key segment (KYDRIVE_S3_PREFIX); every key is under it
}

// DefaultAppPrefix is KyDrive's first object-key segment (KYDRIVE_S3_PREFIX).
const DefaultAppPrefix = "kydrive"

// appPrefix is one key segment, so no app's prefix can sit inside another app's keys.
var appPrefix = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidAppPrefix reports whether app is a per-app key prefix: one nonempty segment, no slash
// and no "..". Apps sharing a bucket keep every key, list and purge under "<app>/".
func ValidAppPrefix(app string) bool {
	return appPrefix.MatchString(app) && !strings.Contains(app, "..")
}

// Bucket is one S3-compatible bucket. Its Stores and Trees share one client, each under its own
// key prefix, and every key, list and purge is under the app prefix ("<app>/").
type Bucket struct {
	c       *s3.Client
	bucket  string
	app     string // ends in "/"
	spool   string
	journal WriteJournal
}

// WriteJournal durably records each S3 publish before any request of it is sent, and clears
// it only once the service has confirmed it. Cancelling a request does not prove the service
// discarded it, so a publish that failed, timed out or never returned (a crash) stays
// recorded, for its key to be reconciled.
type WriteJournal interface {
	// Begin records key (relative to the app prefix) before its first request. deadline is
	// when the publish's last request ends. An error refuses the publish: nothing is sent.
	Begin(ctx context.Context, key string, deadline time.Time) error
	// End clears key after the service confirmed it. An error fails the publish, so its
	// caller never references a key that stays recorded.
	End(ctx context.Context, key string) error
}

// SetJournal journals every later Publish through j (single, hedged or multipart).
func (b *Bucket) SetJournal(j WriteJournal) { b.journal = j }

// NewBucket opens cfg's bucket. Drafts are written to files in spool, a private local
// directory, and uploaded on Publish (in parts when larger than partSize).
func NewBucket(cfg S3Config, spool string) (*Bucket, error) {
	if err := ValidateS3(cfg); err != nil {
		return nil, err
	}
	creds := aws.Credentials{AccessKeyID: cfg.AccessKey, SecretAccessKey: cfg.SecretKey, Source: "kydrive"}
	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(cfg.Endpoint),
		Region:       cfg.Region,
		UsePathStyle: cfg.PathStyle,
		Credentials:  aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil }),
		// Send PUT bodies at once: waiting for 100 Continue costs a round trip on every body
		// over 2 MB, and a refusal then only wastes bytes already bounded by the part size.
		ContinueHeaderThresholdBytes: -1,
		// Over HTTPS the library would add a checksum behind every body, which not every service takes.
		// The signature covers a body's SHA-256 over HTTP, TLS its bytes over HTTPS.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	if err := os.MkdirAll(spool, 0700); err != nil {
		return nil, err
	}
	return &Bucket{c: c, bucket: cfg.Bucket, app: cfg.Prefix + "/", spool: spool}, nil
}

// SweepSpool removes the drafts a crash left in the spool: those last written before cutoff.
func (b *Bucket) SweepSpool(cutoff time.Time) (int, error) {
	files, err := filepath.Glob(filepath.Join(b.spool, ".upload-*"))
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	for _, f := range files {
		info, err := os.Lstat(f)
		if err == nil && !info.ModTime().Before(cutoff) {
			continue
		}
		if err == nil {
			err = os.Remove(f)
		}
		if err == nil {
			removed++
		} else if !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

func loopback(host string) bool {
	addr, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && addr.IsLoopback()
}

// Store is the Store of the objects whose keys start with prefix, which ends in "/".
func (b *Bucket) Store(prefix string) Store { return s3Store{b: b, prefix: b.app + prefix} }

// BlobStore is a Store for sealed blobs published under fresh, immutable names.
// A positive delay allows hedging single PUTs; callers must not reuse names for different bytes.
func (b *Bucket) BlobStore(prefix string, delay time.Duration) Store {
	return s3Store{b: b, prefix: b.app + prefix, hedgeDelay: delay}
}

// Tree is the Tree whose Subs are the "directories" under prefix.
func (b *Bucket) Tree(prefix string) Tree { return s3Tree{b, b.app + prefix} }

type s3Store struct {
	b          *Bucket
	prefix     string
	hedgeDelay time.Duration
}

func (st s3Store) key(name string) (string, error) {
	if _, err := dir("").path(name); err != nil {
		return "", err
	}
	return st.prefix + name, nil
}

func (st s3Store) Create(ctx context.Context, name string) (Draft, error) {
	key, err := st.key(name)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(st.b.spool, ".upload-*")
	if err != nil {
		return nil, err
	}
	return &s3Draft{f: f, st: st, key: key, ctx: ctx}, nil
}

// s3Draft spools at most one part: what no longer fits is sent as a multipart upload while the
// draft is still being written. It keeps Create's context, so cancelling it stops the upload.
type s3Draft struct {
	f   *os.File
	n   int64 // bytes in f
	st  s3Store
	key string
	ctx context.Context
	err error // the first failed Write

	cancel context.CancelFunc

	upload *string // the multipart upload, once one part was not enough
	parts  []types.CompletedPart

	journalled bool // the journal holds key
	asked      bool // a request that can make the object appear was sent
	done       bool
}

// room is how large the next part may get. S3 allows 10,000 parts, so past 62 GiB they grow.
func (w *s3Draft) room() int64 { return partSize * int64(1+len(w.parts)/1000) }

func (w *s3Draft) Write(p []byte) (wrote int, err error) {
	defer func() { w.err = err }() // bytes are missing from here on
	if w.err != nil {
		return 0, w.err
	}
	for len(p) > 0 {
		if w.n >= w.room() {
			if err := w.sendPart(); err != nil {
				return wrote, wrap("put", w.key, err)
			}
		}
		n, err := w.f.Write(p[:min(int64(len(p)), w.room()-w.n)])
		wrote, w.n, p = wrote+n, w.n+int64(n), p[n:]
		if err != nil {
			return wrote, err
		}
	}
	return wrote, nil
}

// begin journals key until ctx ends, before the first request of it.
func (w *s3Draft) begin(ctx context.Context) error {
	if w.st.b.journal == nil {
		return nil
	}
	deadline, _ := ctx.Deadline()
	if err := w.st.b.journal.Begin(ctx, w.rel(), deadline); err != nil {
		return fmt.Errorf("not sent, the write could not be journalled: %w", err)
	}
	w.journalled = true
	return nil
}

// end clears key from the journal, even after cancellation.
func (w *s3Draft) end() error {
	if !w.journalled {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), 30*time.Second)
	defer cancel()
	err := w.st.b.journal.End(ctx, w.rel())
	w.journalled = err != nil
	return err
}

func (w *s3Draft) rel() string { return strings.TrimPrefix(w.key, w.st.b.app) }

// sendPart uploads the spooled bytes as the next part; the one after it overwrites them.
func (w *s3Draft) sendPart() error {
	b := w.st.b
	if w.upload == nil {
		if _, ok := w.ctx.Deadline(); !ok { // every request sets one (drive.FenceWrites)
			w.ctx, w.cancel = context.WithTimeout(w.ctx, 24*time.Hour)
		}
		if err := w.begin(w.ctx); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(w.ctx, PublishTimeout(w.n))
	defer cancel()
	if w.upload == nil {
		up, err := b.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(w.key)})
		if err != nil {
			return err
		}
		w.upload = up.UploadId
	}
	n := int32(len(w.parts) + 1)
	p, err := b.c.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(b.bucket), Key: aws.String(w.key), UploadId: w.upload, PartNumber: aws.Int32(n),
		Body: io.NewSectionReader(w.f, 0, w.n), ContentLength: aws.Int64(w.n),
	})
	if err != nil {
		return err
	}
	w.parts = append(w.parts, types.CompletedPart{ETag: p.ETag, PartNumber: aws.Int32(n)})
	if _, err := w.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	w.n = 0
	partDone(n)
	return nil
}

// complete sends the last part and joins them all into the object.
func (w *s3Draft) complete() error {
	if err := w.sendPart(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(w.ctx, PublishLimit)
	defer cancel()
	w.asked = true
	_, err := w.st.b.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(w.st.b.bucket), Key: aws.String(w.key), UploadId: w.upload,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: w.parts},
	})
	if err == nil {
		w.upload = nil
	}
	return err
}

func (w *s3Draft) Publish() (err error) {
	defer w.Discard()
	if w.err != nil {
		return w.err
	}
	started, multipart := time.Now(), w.upload != nil
	defer func() {
		if elapsed := time.Since(started); elapsed >= time.Second {
			log.Printf("S3 publish: multipart=%t elapsed=%s ok=%t", multipart, elapsed, err == nil)
		}
		if err != nil && w.journalled && w.asked {
			log.Printf("S3 publish of %s failed; it stays journalled for reconciliation: %s", w.rel(), qmark.LogText(err))
		}
	}()
	if multipart {
		err = w.complete()
	} else {
		ctx, cancel := context.WithTimeout(w.ctx, PublishTimeout(w.n))
		defer cancel()
		w.ctx = ctx
		if err = w.begin(ctx); err == nil {
			w.asked = true
			err = w.putSingle()
		}
	}
	if err != nil {
		return wrap("put", w.key, err)
	}
	if err := w.end(); err != nil {
		return fmt.Errorf("s3 put %s: stored, but its journal entry could not be cleared, so it counts as failed: %w", w.key, err)
	}
	return nil
}

// Discard drops the spool file and aborts an upload that was not completed, even after
// cancellation, so no parts are left stored. Parts alone never become an object, so without a
// request to join them the journal has nothing to reconcile.
func (w *s3Draft) Discard() error {
	if w.done {
		return nil
	}
	w.done = true
	if w.cancel != nil {
		defer w.cancel()
	}
	if w.upload != nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), 30*time.Second)
		defer cancel()
		if _, err := w.st.b.c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(w.st.b.bucket), Key: aws.String(w.key), UploadId: w.upload}); err != nil {
			log.Printf("S3 upload of %s could not be aborted; the bucket's lifecycle rule removes its parts: %s", w.rel(), qmark.LogText(err))
		}
	}
	if !w.asked {
		if err := w.end(); err != nil {
			log.Printf("S3 upload of %s was dropped; it stays journalled for reconciliation: %s", w.rel(), qmark.LogText(err))
		}
	}
	w.f.Close()
	if err := os.Remove(w.f.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (st s3Store) Open(ctx context.Context, name string) (Object, error) {
	key, err := st.key(name)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithCancel(ctx)
	o := &s3Object{st: st, key: key, ctx: rctx, cancel: cancel}
	if err := o.first(); err != nil {
		cancel()
		return nil, wrap("open", key, err)
	}
	return o, nil
}

// readAhead is how much one ranged GET fetches: sealed blobs are read in 64 KiB chunks.
const readAhead = 4 << 20

// s3Object reads one version of an object (its ETag), a window at a time, under Open's
// context; Close cancels a read still in flight. It keeps the last two windows, so the
// sealed reader's check of the final chunk does not evict the start it streams next.
type s3Object struct {
	st      s3Store
	key     string
	version string // a pinned version (PinStore); "" reads the current one
	etag    string
	size    int64
	ctx     context.Context
	cancel  context.CancelFunc

	mu        sync.Mutex
	off, poff int64
	buf, prev []byte
}

func (o *s3Object) Size() int64  { return o.size }
func (o *s3Object) Close() error { o.cancel(); return nil }

func (o *s3Object) versionID() *string {
	if o.version == "" {
		return nil
	}
	return aws.String(o.version)
}

// first fetches the first window. Its response carries the size and the ETag later windows
// are pinned to, so no HEAD precedes it.
func (o *s3Object) first() error {
	out, err := o.st.b.c.GetObject(o.ctx, &s3.GetObjectInput{
		Bucket: aws.String(o.st.b.bucket), Key: aws.String(o.key), Range: aws.String(fmt.Sprintf("bytes=0-%d", readAhead-1)), VersionId: o.versionID(),
	})
	var ae smithy.APIError
	if errors.As(err, &ae) && ae.ErrorCode() == "InvalidRange" {
		// Only an empty object has no byte 0.
		h, err := o.st.b.c.HeadObject(o.ctx, &s3.HeadObjectInput{Bucket: aws.String(o.st.b.bucket), Key: aws.String(o.key), VersionId: o.versionID()})
		if err != nil {
			return err
		}
		o.etag, o.size = aws.ToString(h.ETag), aws.ToInt64(h.ContentLength)
		return nil
	}
	if err != nil {
		return err
	}
	defer out.Body.Close()
	o.etag, o.size = aws.ToString(out.ETag), aws.ToInt64(out.ContentLength) // a whole-object reply
	if r := aws.ToString(out.ContentRange); r != "" {
		if o.size, err = strconv.ParseInt(r[strings.LastIndexByte(r, '/')+1:], 10, 64); err != nil {
			return fmt.Errorf("content range %q", r)
		}
	}
	if o.etag == "" {
		return errors.New("no ETag")
	}
	return o.keep(0, out.Body, min(o.size, readAhead))
}

// keep reads n bytes at off from r as the current window. The current one is kept as the
// previous only after a jump; a stream reading on holds one window.
func (o *s3Object) keep(off int64, r io.Reader, n int64) error {
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	o.poff, o.prev = o.off, o.buf
	if off == o.off+int64(len(o.buf)) {
		o.prev = nil
	}
	o.off, o.buf = off, buf
	return nil
}

func (o *s3Object) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	// Cached bytes too: a cancelled or closed object reads nothing.
	if err := o.ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for n < len(p) && off < o.size {
		buf, at := o.buf, o.off
		if off < at || off >= at+int64(len(buf)) {
			if buf, at = o.prev, o.poff; off < at || off >= at+int64(len(buf)) {
				if err := o.fill(off, int64(len(p)-n)); err != nil {
					return n, err
				}
				buf, at = o.buf, o.off
			}
		}
		c := copy(p[n:], buf[off-at:])
		n += c
		off += int64(c)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (o *s3Object) fill(off, want int64) error {
	end := min(off+max(want, readAhead), o.size) - 1
	out, err := o.st.b.c.GetObject(o.ctx, &s3.GetObjectInput{
		Bucket: aws.String(o.st.b.bucket), Key: aws.String(o.key),
		Range: aws.String(fmt.Sprintf("bytes=%d-%d", off, end)), IfMatch: aws.String(o.etag), VersionId: o.versionID(),
	})
	if err != nil {
		return wrap("read", o.key, err)
	}
	defer out.Body.Close()
	return wrap("read", o.key, o.keep(off, out.Body, end-off+1))
}

func (st s3Store) Remove(ctx context.Context, names ...string) error {
	var errs []error
	for _, name := range names {
		key, err := st.key(name)
		if err == nil {
			_, err = st.b.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(st.b.bucket), Key: aws.String(key)})
			err = wrap("remove", key, err)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (st s3Store) List(ctx context.Context, fn func(string, time.Time) error) error {
	return st.b.list(ctx, st.prefix, true, func(key string, modified time.Time) error {
		return fn(strings.TrimPrefix(key, st.prefix), modified)
	})
}

// list calls fn for each key under prefix: directly under it when flat, else every one.
func (b *Bucket) list(ctx context.Context, prefix string, flat bool, fn func(string, time.Time) error) error {
	in := &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), Prefix: aws.String(prefix)}
	if flat {
		in.Delimiter = aws.String("/")
	}
	return b.eachObject(ctx, in, func(o types.Object) error { return fn(aws.ToString(o.Key), aws.ToTime(o.LastModified)) })
}

func (b *Bucket) eachObject(ctx context.Context, in *s3.ListObjectsV2Input, fn func(types.Object) error) error {
	pages := s3.NewListObjectsV2Paginator(b.c, in)
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return wrap("list", aws.ToString(in.Prefix), err)
		}
		for _, o := range page.Contents {
			if err := fn(o); err != nil {
				return err
			}
		}
	}
	return nil
}

// Sizes calls fn for each current object under prefix, with its key; both are relative to the app
// prefix.
func (b *Bucket) Sizes(ctx context.Context, prefix string, fn func(key string, size int64, modified time.Time) error) error {
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		return fs.ErrInvalid
	}
	return b.eachObject(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), Prefix: aws.String(b.app + prefix)}, func(o types.Object) error {
		return fn(strings.TrimPrefix(aws.ToString(o.Key), b.app), aws.ToInt64(o.Size), aws.ToTime(o.LastModified))
	})
}

type s3Tree struct {
	b      *Bucket
	prefix string
}

func (t s3Tree) Sub(name string) Store {
	if _, err := dir("").path(name); err != nil {
		return badName{}
	}
	return s3Store{b: t.b, prefix: t.prefix + name + "/"}
}

// List reports each Sub with its newest object's time: S3 has no directories to date.
func (t s3Tree) List(ctx context.Context, fn func(string, time.Time) error) error {
	newest := map[string]time.Time{}
	err := t.b.list(ctx, t.prefix, false, func(key string, modified time.Time) error {
		name, _, ok := strings.Cut(strings.TrimPrefix(key, t.prefix), "/")
		if ok && modified.After(newest[name]) {
			newest[name] = modified
		}
		return nil
	})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(newest))
	for name := range newest {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := fn(name, newest[name]); err != nil {
			return err
		}
	}
	return nil
}

func (t s3Tree) RemoveAll(ctx context.Context, name string) error {
	if _, err := dir("").path(name); err != nil {
		return err
	}
	sub := t.Sub(name).(s3Store)
	// A subtree can contain nested namespaces (an org's staging, caches and search).
	// Delete the exact listed keys; Store.Remove deliberately accepts one name only.
	return t.b.list(ctx, sub.prefix, false, func(key string, _ time.Time) error {
		_, err := t.b.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(t.b.bucket), Key: aws.String(key)})
		return wrap("remove", key, err)
	})
}

// wrap names what failed by operation and key, maps a missing object to fs.ErrNotExist, and
// keeps the service's error code, never a request with its signature.
func wrap(op, key string, err error) error {
	if err == nil {
		return nil
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NotFound", "NoSuchKey", "NoSuchVersion":
			return fmt.Errorf("s3 %s %s: %w", op, key, fs.ErrNotExist)
		}
		return fmt.Errorf("s3 %s %s: %s", op, key, ae.ErrorCode())
	}
	return fmt.Errorf("s3 %s %s: %w", op, key, err)
}

// ValidateS3 checks configuration without creating spool files or contacting S3.
func ValidateS3(cfg S3Config) error {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.User != nil {
		return errors.New("S3 endpoint must be a bare https://host[:port] URL")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return errors.New("S3 endpoint must use https (http only on a loopback host)")
	}
	if !ValidAppPrefix(cfg.Prefix) {
		return errors.New("S3 key prefix must be one segment: lowercase letters, digits, '.', '_' or '-', no slash and no '..'")
	}
	if cfg.Region == "" || cfg.Bucket == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return errors.New("S3 needs a region, a bucket, an access key ID and a secret key")
	}
	if strings.ContainsAny(cfg.Bucket+cfg.Region+cfg.AccessKey, "/\\\r\n") {
		return errors.New("S3 bucket, region and access key must not contain separators")
	}
	return nil
}

// NoncurrentRetention is how long the hosted bucket keeps an object version after a delete
// marker hides it: ky-kubernetes cell/backup/lifecycle.xml expires noncurrent versions after
// 32 days. It is the latest a hidden object's bytes leave storage, not a deletion receipt.
const NoncurrentRetention = 32 * 24 * time.Hour

// HidePrefix deletes every current object under an org prefix, inside the app prefix, with
// plain deletes: each leaves a delete marker, and only the bucket lifecycle removes the
// versions it hides (NoncurrentRetention). The hosted app key may write markers but never
// delete a version, so this is how the server erases an org's objects.
func (b *Bucket) HidePrefix(ctx context.Context, prefix string) error {
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		return fs.ErrInvalid
	}
	prefix = b.app + prefix
	pages := s3.NewListObjectsV2Paginator(b.c, &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return wrap("list", prefix, err)
		}
		if len(page.Contents) == 0 {
			continue
		}
		hide := make([]types.ObjectIdentifier, 0, len(page.Contents))
		for _, o := range page.Contents {
			hide = append(hide, types.ObjectIdentifier{Key: o.Key}) // no VersionId: a marker
		}
		result, err := b.c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(b.bucket), Delete: &types.Delete{Objects: hide, Quiet: aws.Bool(true)}})
		if err != nil {
			return wrap("hide", prefix, err)
		}
		if len(result.Errors) > 0 {
			return fmt.Errorf("s3 hide %s: %s", prefix, aws.ToString(result.Errors[0].Code))
		}
	}
	return nil
}

// Has reports whether key (relative to the app prefix) is a current object, with one HEAD.
func (b *Bucket) Has(ctx context.Context, key string) (bool, error) {
	_, err := b.Size(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Size is the size of the current object key (relative to the app prefix), with one HEAD; a
// missing one is fs.ErrNotExist.
func (b *Bucket) Size(ctx context.Context, key string) (int64, error) {
	full := b.app + key
	out, err := b.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full)})
	if err != nil {
		return 0, wrap("head", full, err)
	}
	return aws.ToInt64(out.ContentLength), nil
}

// HideKey hides one key (relative to the app prefix) with a plain delete, and reports whether
// it was current; it confirms the key is no longer current after.
func (b *Bucket) HideKey(ctx context.Context, key string) (wasCurrent bool, err error) {
	full := b.app + key
	if wasCurrent, err = b.Has(ctx, key); err != nil || !wasCurrent {
		return false, err
	}
	if _, err := b.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full)}); err != nil {
		return true, wrap("hide", full, err)
	}
	if still, err := b.Has(ctx, key); err != nil || still {
		return true, cmp.Or(err, fmt.Errorf("s3 hide %s: still current", full))
	}
	return true, nil
}

// PrefixEmpty reports whether no current object remains under a prefix, inside the app
// prefix. Hidden versions and delete markers do not count.
func (b *Bucket) PrefixEmpty(ctx context.Context, prefix string) (bool, error) {
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		return false, fs.ErrInvalid
	}
	prefix = b.app + prefix
	page, err := b.c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1)})
	if err != nil {
		return false, wrap("list", prefix, err)
	}
	return len(page.Contents) == 0, nil
}

// PurgePrefix erases every version and delete marker under a prefix, inside the app prefix.
// It needs s3:DeleteObjectVersion, which the hosted app key is denied, so the server never
// calls it: it is for test cleanup and for a key that holds version rights.
// Start each page from the beginning: deleting versions can invalidate a provider's cursor.
func (b *Bucket) PurgePrefix(ctx context.Context, prefix string) error {
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		return fs.ErrInvalid
	}
	prefix = b.app + prefix
	var last string // the first entry of the previous page: the same again means no progress
	for {
		page, err := b.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1000)})
		if err != nil {
			return wrap("list versions", prefix, err)
		}
		var remove []types.ObjectIdentifier
		for _, v := range page.Versions {
			remove = append(remove, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		for _, v := range page.DeleteMarkers {
			remove = append(remove, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
		}
		if len(remove) == 0 {
			return nil
		}
		first := aws.ToString(remove[0].Key) + "?" + aws.ToString(remove[0].VersionId)
		if first == last {
			return fmt.Errorf("s3 purge versions %s: %s survives deletion", prefix, first)
		}
		last = first
		result, err := b.c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(b.bucket), Delete: &types.Delete{Objects: remove, Quiet: aws.Bool(true)}})
		if err != nil {
			return wrap("purge versions", prefix, err)
		}
		if len(result.Errors) > 0 {
			return fmt.Errorf("s3 purge versions %s: %s", prefix, aws.ToString(result.Errors[0].Code))
		}
	}
}
