package objects

import (
	"context"
	"errors"
	"fmt"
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

// Versioned is nil only when the bucket keeps every version.
func (b *Bucket) Versioned(ctx context.Context) error {
	out, err := b.c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(b.bucket)})
	if err != nil {
		return wrap("versioning", b.bucket, err)
	}
	if out.Status != types.BucketVersioningStatusEnabled {
		return ErrNotVersioned
	}
	return nil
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

// RestorePin makes the pinned version current again by copying it over the name: a new
// version with the pinned bytes, recording the pinned version in its metadata. A copy needs
// only GetObjectVersion and PutObject; the hosted app key may not remove a delete marker,
// which is a version delete. A rerun finds the copy current and writes nothing. It refuses
// when the pinned version is gone or another object holds the name, and then writes nothing.
func (b *Bucket) RestorePin(ctx context.Context, prefix string, p Pin) error {
	if err := b.CheckPin(ctx, prefix, p); err != nil {
		return err
	}
	key, _ := b.pinKey(prefix, p)
	h, err := b.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key)})
	switch err = wrap("restore pin", key, err); {
	case err == nil:
		if aws.ToString(h.VersionId) == p.Version || h.Metadata[restoredFrom] == p.Version {
			return nil
		}
		return fmt.Errorf("s3 restore pin %s: %w", key, fs.ErrExist)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return b.copyVersion(ctx, key, p, key)
}

// DrillPin proves a restore of the pinned version works without touching the name it pins: it
// copies the version, as RestorePin does, to scratch+p.Name, a name nothing uses, checks the
// copy and hides it again. The copy's bytes stay until the bucket lifecycle expires them.
func (b *Bucket) DrillPin(ctx context.Context, prefix, scratch string, p Pin) error {
	key, err := b.pinKey(prefix, p)
	if err != nil || scratch == "" || !strings.HasSuffix(scratch, "/") || scratch == prefix {
		return fs.ErrInvalid
	}
	dst := b.app + scratch + p.Name
	if err := b.copyVersion(ctx, key, p, dst); err != nil {
		return err
	}
	h, err := b.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(dst)})
	if err == nil && (aws.ToInt64(h.ContentLength) != p.Size || h.Metadata[restoredFrom] != p.Version) {
		err = errors.New("copy differs from the pinned version")
	}
	_, hideErr := b.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(dst)})
	return errors.Join(wrap("drill restore", dst, err), wrap("drill hide", dst, hideErr))
}

// copyVersion copies src's version p.Version to dst, in parts above copyLimit, aborting an
// unfinished multipart copy on any failure.
func (b *Bucket) copyVersion(ctx context.Context, src string, p Pin, dst string) (err error) {
	source := copySource(b.bucket, src, p.Version)
	meta := map[string]string{restoredFrom: p.Version}
	if p.Size <= copyLimit {
		_, err := b.c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), CopySource: aws.String(source),
			Metadata: meta, MetadataDirective: types.MetadataDirectiveReplace})
		return wrap("restore pin", dst, err)
	}
	up, err := b.c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), Metadata: meta})
	if err != nil {
		return wrap("restore pin", dst, err)
	}
	defer func() {
		if err != nil {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, _ = b.c.AbortMultipartUpload(actx, &s3.AbortMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), UploadId: up.UploadId})
		}
	}()
	part := max(partSize, (p.Size+9999)/10000)
	var parts []types.CompletedPart
	for n, off := int32(1), int64(0); off < p.Size; n, off = n+1, off+part {
		end := min(off+part, p.Size) - 1
		out, err := b.c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), UploadId: up.UploadId,
			PartNumber: aws.Int32(n), CopySource: aws.String(source), CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", off, end))})
		if err != nil {
			return wrap("restore pin", dst, err)
		}
		parts = append(parts, types.CompletedPart{ETag: out.CopyPartResult.ETag, PartNumber: aws.Int32(n)})
	}
	_, err = b.c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(b.bucket), Key: aws.String(dst), UploadId: up.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}})
	return wrap("restore pin", dst, err)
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
