package objects

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Pin names one version of an object, so a backup can hold it after the object is deleted.
type Pin struct {
	Name    string
	Version string
	Size    int64
}

// versioningProbes is where Versioned writes its probes, under the app prefix.
const versioningProbes = "versioning-probe/"

// ErrNotVersioned refuses pins on a bucket whose deletes would destroy what they name.
var ErrNotVersioned = errors.New("s3 bucket versioning is not enabled")

// Versioned is nil only when the bucket keeps a deleted object's version. The hosted app key
// may not read the bucket's versioning setting (s3:GetBucketVersioning), so it probes: it
// writes an object under the app prefix, deletes it, and requires the written version to
// remain behind a delete marker. The probe's version (5 constant bytes) stays until the
// bucket lifecycle expires it. A current probe would never expire, so the probe is hidden even
// when its PUT's outcome is unknown or ctx ends, and each probe first hides any probe an
// earlier one could not.
func (b *Bucket) Versioned(ctx context.Context) error {
	if err := b.HidePrefix(ctx, versioningProbes); err != nil {
		return err
	}
	key := b.app + versioningProbes + rand.Text()
	hide := func() error {
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_, err := b.c.DeleteObject(hctx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key)})
		return err
	}
	put, err := b.c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), Body: strings.NewReader("probe")})
	if err != nil {
		_ = hide() // the service may have stored it anyway; a failure here is hidden by the next probe
		return wrap("versioning probe", key, err)
	}
	if err = hide(); err != nil {
		return wrap("versioning probe", key, err)
	}
	out, err := b.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(key)})
	if err != nil {
		return wrap("versioning probe", key, err)
	}
	for _, v := range out.Versions {
		if aws.ToString(v.Key) == key && v.VersionId != nil && aws.ToString(v.VersionId) != "null" &&
			(put.VersionId == nil || aws.ToString(v.VersionId) == aws.ToString(put.VersionId)) {
			return nil
		}
	}
	return ErrNotVersioned
}

// Pins calls fn for the current version of each object directly under prefix. A deleted
// object (a delete marker on top) has no pin.
func (b *Bucket) Pins(ctx context.Context, prefix string, fn func(Pin) error) error {
	full := b.app + prefix
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(full), Delimiter: aws.String("/")}
	for {
		page, err := b.c.ListObjectVersions(ctx, in)
		if err != nil {
			return wrap("list versions", full, err)
		}
		for _, v := range page.Versions {
			if aws.ToBool(v.IsLatest) {
				if err := fn(Pin{strings.TrimPrefix(aws.ToString(v.Key), full), aws.ToString(v.VersionId), aws.ToInt64(v.Size)}); err != nil {
					return err
				}
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		in.KeyMarker, in.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
}

func (b *Bucket) pinKey(prefix string, p Pin) (string, error) {
	if _, err := dir("").path(p.Name); err != nil || p.Version == "" {
		return "", fs.ErrInvalid
	}
	return b.app + prefix + p.Name, nil
}

// CheckPin reads nothing but the pinned version's size, and changes nothing.
func (b *Bucket) CheckPin(ctx context.Context, prefix string, p Pin) error {
	key, err := b.pinKey(prefix, p)
	if err != nil {
		return err
	}
	h, err := b.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), VersionId: aws.String(p.Version)})
	if err != nil {
		return wrap("check pin", key, err)
	}
	if aws.ToInt64(h.ContentLength) != p.Size {
		return fmt.Errorf("s3 check pin %s: size differs", key)
	}
	return nil
}

// cleanupTimeout bounds work that must run after the caller's context ends: hiding the
// versioning probe.
const cleanupTimeout = 30 * time.Second

// ReadPin proves the pinned version can be restored without writing anything: it reads the
// whole version (GetObjectVersion), checks its length, and checks its MD5 against the ETag
// when the ETag is one (a single-part upload). A drill uses it; only bulk-restore writes.
func (b *Bucket) ReadPin(ctx context.Context, prefix string, p Pin) error {
	key, err := b.pinKey(prefix, p)
	if err != nil {
		return err
	}
	out, err := b.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), VersionId: aws.String(p.Version)})
	if err != nil {
		return wrap("read pin", key, err)
	}
	defer out.Body.Close()
	sum := md5.New()
	n, err := io.Copy(sum, out.Body)
	if err != nil {
		return wrap("read pin", key, err)
	}
	if n != p.Size {
		return fmt.Errorf("s3 read pin %s: read %d bytes, pinned %d", key, n, p.Size)
	}
	if etag := strings.Trim(aws.ToString(out.ETag), `"`); len(etag) == 32 && !strings.Contains(etag, "-") && etag != hex.EncodeToString(sum.Sum(nil)) {
		return fmt.Errorf("s3 read pin %s: content differs from its ETag", key)
	}
	return nil
}

// PinStore is a read-only Store of pinned versions under prefix: Open(name) reads the version
// versions names for it, and fails with fs.ErrNotExist for a name it does not list. Create,
// Remove and List fail. A restore reads a pinned blob through it, as drive.OpenBlob reads a
// current one.
func (b *Bucket) PinStore(prefix string, versions map[string]string) Store {
	return pinStore{s3Store{b: b, prefix: b.app + prefix}, versions}
}

type pinStore struct {
	st       s3Store
	versions map[string]string
}

func (p pinStore) Create(context.Context, string) (Draft, error)             { return nil, fs.ErrPermission }
func (p pinStore) Remove(context.Context, ...string) error                   { return fs.ErrPermission }
func (p pinStore) List(context.Context, func(string, time.Time) error) error { return fs.ErrPermission }
func (p pinStore) Open(ctx context.Context, name string) (Object, error) {
	version, ok := p.versions[name]
	if !ok || version == "" {
		return nil, fs.ErrNotExist
	}
	key, err := p.st.key(name)
	if err != nil {
		return nil, err
	}
	rctx, cancel := context.WithCancel(ctx)
	o := &s3Object{st: p.st, key: key, version: version, ctx: rctx, cancel: cancel}
	if err := o.first(); err != nil {
		cancel()
		return nil, wrap("open pin", key, err)
	}
	return o, nil
}
