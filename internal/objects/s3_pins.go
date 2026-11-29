package objects

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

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

// RestorePin makes the pinned version current again by removing the delete markers above it.
// It refuses when the version is gone or another version was written under the name, and
// then removes nothing.
func (b *Bucket) RestorePin(ctx context.Context, prefix string, p Pin) error {
	if err := b.CheckPin(ctx, prefix, p); err != nil {
		return err
	}
	key, _ := b.pinKey(prefix, p)
	out, err := b.c.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(b.bucket), Prefix: aws.String(key)})
	if err != nil {
		return wrap("list versions", key, err)
	}
	if aws.ToBool(out.IsTruncated) {
		return fmt.Errorf("s3 restore pin %s: too many versions", key)
	}
	for _, v := range out.Versions {
		if aws.ToString(v.Key) == key && aws.ToString(v.VersionId) != p.Version {
			return fmt.Errorf("s3 restore pin %s: %w", key, fs.ErrExist)
		}
	}
	for _, m := range out.DeleteMarkers {
		if aws.ToString(m.Key) != key {
			continue
		}
		if _, err := b.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(key), VersionId: m.VersionId}); err != nil {
			return wrap("restore pin", key, err)
		}
	}
	return nil
}
