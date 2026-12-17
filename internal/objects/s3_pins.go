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
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Pin names one version of an object, so a backup can hold it after the object is deleted.
type Pin struct {
	Name    string
	Version string
	Size    int64
}

// ErrNotVersioned refuses pins on a bucket whose deletes would destroy what they name.
var ErrNotVersioned = errors.New("s3 bucket versioning is not enabled")

// Versioned is nil only when the bucket keeps a deleted object's version. The hosted app key
// may not read the bucket's versioning setting (s3:GetBucketVersioning), so it probes: it
// writes an object under the app prefix, deletes it, and requires the written version to
// remain behind a delete marker. The probe's version stays until the bucket lifecycle
// expires it.
func (b *Bucket) Versioned(ctx context.Context) error {
	key := b.app + "versioning-probe/" + rand.Text()
	put, err := b.c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), Body: strings.NewReader("probe")})
	if err != nil {
		return wrap("versioning probe", key, err)
	}
	// Hide the probe even if ctx ends: a current probe would never expire.
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err = b.c.DeleteObject(hctx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key)}); err != nil {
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

// restoredFrom is the user metadata a restored copy carries: the version it copies.
const restoredFrom = "kydrive-restored-from"

// copyLimit is the largest object one CopyObject may copy (S3's limit is 5 GiB); a larger one
// is copied in parts.
var copyLimit int64 = 5 << 30

// cleanupTimeout bounds work that must run after the caller's context ends: hiding the
// versioning probe and aborting an unfinished multipart copy.
const cleanupTimeout = 30 * time.Second

// RestorePin makes the pinned version current again by copying it over the name: a new
// version with the pinned bytes, recording the pinned version in its metadata. A copy needs
// only GetObjectVersion and PutObject; the hosted app key may not remove a delete marker,
// which is a version delete. A rerun finds the copy current and writes nothing. It refuses,
// writing nothing, when the pinned version is gone or another object is current under the
// name (fs.ErrExist).
//
// It never relies on a conditional write (Hetzner does not support them on versioned
// buckets). Instead it lists the name's versions before and after the copy. A version that
// appeared meanwhile and is not a copy of this pin is another writer's: if the restore's copy
// landed on top of it, that version is copied back on top, and the restore returns
// fs.ErrExist. Newer data is never lost; between the two copies, readers can briefly see the
// pinned bytes instead.
func (b *Bucket) RestorePin(ctx context.Context, prefix string, p Pin) error {
	if err := b.CheckPin(ctx, prefix, p); err != nil {
		return err
	}
	key, _ := b.pinKey(prefix, p)
	before, err := b.versionsOf(ctx, key)
	if err != nil {
		return err
	}
	if cur, ok := before.current(); ok {
		if cur == p.Version {
			return nil
		}
		if meta, _, err := b.versionMeta(ctx, key, cur); err != nil || meta[restoredFrom] != p.Version {
			return errors.Join(fmt.Errorf("s3 restore pin %s: %w", key, fs.ErrExist), err)
		}
		return nil
	}
	ours, err := b.copyVersion(ctx, key, p.Version, p.Size, key, map[string]string{restoredFrom: p.Version})
	if err != nil {
		return err
	}
	after, err := b.versionsOf(ctx, key)
	if err != nil {
		return err
	}
	var newest *types.ObjectVersion // the newest other writer's version that appeared meanwhile
	for id, v := range after.versions {
		if _, old := before.versions[id]; old || id == ours {
			continue
		}
		meta, _, err := b.versionMeta(ctx, key, id)
		if err != nil {
			return err
		}
		if meta[restoredFrom] == p.Version {
			continue // another restore's copy of the same pin
		}
		if newest == nil || aws.ToTime(v.LastModified).After(aws.ToTime(newest.LastModified)) {
			newest = &v
		}
	}
	if newest == nil {
		return nil
	}
	if cur, _ := after.current(); cur == ours {
		id := aws.ToString(newest.VersionId)
		meta, size, err := b.versionMeta(ctx, key, id)
		if err == nil {
			_, err = b.copyVersion(context.WithoutCancel(ctx), key, id, size, key, meta)
		}
		if err != nil {
			return fmt.Errorf("s3 restore pin %s: a newer write is behind the restored copy: %w", key, err)
		}
	}
	return fmt.Errorf("s3 restore pin %s: written meanwhile: %w", key, fs.ErrExist)
}

// versions is one name's versions, delete markers excluded, and which entry is current.
type versions struct {
	versions map[string]types.ObjectVersion
	latest   string // the current version's ID; "" when a delete marker or nothing is current
}

func (v versions) current() (string, bool) { return v.latest, v.latest != "" }

// versionsOf lists every version of exactly key.
func (b *Bucket) versionsOf(ctx context.Context, key string) (versions, error) {
	out := versions{versions: map[string]types.ObjectVersion{}}
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(key)}
	for {
		page, err := b.c.ListObjectVersions(ctx, in)
		if err != nil {
			return out, wrap("list versions", key, err)
		}
		for _, v := range page.Versions {
			if aws.ToString(v.Key) == key {
				out.versions[aws.ToString(v.VersionId)] = v
				if aws.ToBool(v.IsLatest) {
					out.latest = aws.ToString(v.VersionId)
				}
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			return out, nil
		}
		in.KeyMarker, in.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
}

// versionMeta is one version's user metadata and size.
func (b *Bucket) versionMeta(ctx context.Context, key, version string) (map[string]string, int64, error) {
	h, err := b.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), VersionId: aws.String(version)})
	if err != nil {
		return nil, 0, wrap("restore pin", key, err)
	}
	return h.Metadata, aws.ToInt64(h.ContentLength), nil
}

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

// copyVersion copies src's version to dst with meta as its metadata, in parts above
// copyLimit, aborting an unfinished multipart copy on any failure (on its own bounded
// context, so cancellation still aborts). It returns the new version's ID.
func (b *Bucket) copyVersion(ctx context.Context, src, version string, size int64, dst string, meta map[string]string) (_ string, err error) {
	source := copySource(b.bucket, src, version)
	if size <= copyLimit {
		out, err := b.c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), CopySource: aws.String(source),
			Metadata: meta, MetadataDirective: types.MetadataDirectiveReplace})
		if err != nil {
			return "", wrap("restore pin", dst, err)
		}
		return aws.ToString(out.VersionId), nil
	}
	up, err := b.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), Metadata: meta})
	if err != nil {
		return "", wrap("restore pin", dst, err)
	}
	defer func() {
		if err != nil {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			_, _ = b.c.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), UploadId: up.UploadId})
		}
	}()
	part := max(partSize, (size+9999)/10000)
	var parts []types.CompletedPart
	for n, off := int32(1), int64(0); off < size; n, off = n+1, off+part {
		end := min(off+part, size) - 1
		out, err := b.c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), UploadId: up.UploadId,
			PartNumber: aws.Int32(n), CopySource: aws.String(source), CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", off, end))})
		if err != nil {
			return "", wrap("restore pin", dst, err)
		}
		parts = append(parts, types.CompletedPart{ETag: out.CopyPartResult.ETag, PartNumber: aws.Int32(n)})
	}
	done, err := b.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), UploadId: up.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		return "", wrap("restore pin", dst, err)
	}
	return aws.ToString(done.VersionId), nil
}

// copySource is the x-amz-copy-source of one version: bucket and key, each path segment
// escaped, and the version.
func copySource(bucket, key, version string) string {
	segments := strings.Split(bucket+"/"+key, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return strings.Join(segments, "/") + "?versionId=" + url.QueryEscape(version)
}
