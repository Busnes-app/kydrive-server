package drive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/google/uuid"
)

// MaxWriteAge is how long after its request began a multi-tenant blob may still be published.
// A request older than that (an upload streaming for hours) gets ErrWriteTooLate instead, and
// its publish must end by MaxWriteAge plus objects.PublishLimit after its start, so every blob
// it writes lands by then. Every multi-tenant blob write runs in a request
// (api.Server.ServeHTTP stamps its start). Single-tenant installs are not fenced: org purge and
// member erasure are multi-tenant only, so a single request there may upload for as long as
// it needs. They keep blobs in local files only: object storage needs KYDRIVE_TENANCY=multi
// (config.hostedStorage).
const MaxWriteAge = 2 * time.Hour

// WriteFence is how long after a moment every blob a multi-tenant request that began before it
// could write has landed: MaxWriteAge, objects.PublishLimit, and five minutes for a write the
// service was still committing when its client gave up.
func WriteFence() time.Duration { return MaxWriteAge + objects.PublishLimit + 5*time.Minute }

// ErrWriteTooLate refuses a blob write whose request began more than MaxWriteAge ago.
var ErrWriteTooLate = errors.New("drive: the request is too old to write a blob; retry it")

type requestStartKey struct{}

// FenceWrites records, on a multi-tenant store, when the request ctx serves began: blob writes
// in it are then fenced by MaxWriteAge and WriteFence. A single-tenant store returns ctx as is.
func (s *Store) FenceWrites(ctx context.Context, start time.Time) context.Context {
	if !s.Multi() {
		return ctx
	}
	return context.WithValue(ctx, requestStartKey{}, start)
}

// WriteBlob seals r under k, bound to a new blob ID, into a draft in st and publishes it only
// after a durable flush. Digest and Size describe the plaintext.
func WriteBlob(st objects.Store, k Keys, r io.Reader, limit int64) (Version, error) {
	return writeBlob(context.Background(), st, k, r, limit)
}

// WriteBlobContext is WriteBlob with cancellation propagated to object publication.
func WriteBlobContext(ctx context.Context, st objects.Store, k Keys, r io.Reader, limit int64) (Version, error) {
	return writeBlob(ctx, st, k, r, limit)
}

func writeBlob(ctx context.Context, st objects.Store, k Keys, r io.Reader, limit int64) (Version, error) {
	id := uuid.NewString()
	v, err := writeObject(ctx, st, k, id, blobBinding(id), r, limit)
	if err != nil {
		return v, err
	}
	v.Blob, v.Sealed = id, true
	return v, nil
}

// fenceWrite bounds an object write in a fenced (multi-tenant) request: the returned context
// ends at the request's start + MaxWriteAge + objects.PublishLimit, which caps the size-scaled
// publish deadline, and inTime, run right before Publish, refuses once the request is older
// than MaxWriteAge. Every object write in a request goes through it (blobs and upload
// segments), so no request from before a purge or an erasure publishes after WriteFence.
func fenceWrite(ctx context.Context) (_ context.Context, cancel context.CancelFunc, inTime func() error) {
	start, fenced := ctx.Value(requestStartKey{}).(time.Time)
	if !fenced {
		return ctx, func() {}, func() error { return nil }
	}
	ctx, cancel = context.WithDeadline(ctx, start.Add(MaxWriteAge+objects.PublishLimit))
	return ctx, cancel, func() error {
		if time.Since(start) > MaxWriteAge {
			return ErrWriteTooLate
		}
		return nil
	}
}

// writeObject seals r under k and bind as st's object name.
func writeObject(ctx context.Context, st objects.Store, k Keys, name, bind string, r io.Reader, limit int64) (Version, error) {
	var v Version
	if limit < 1 {
		return v, ErrInvalid
	}
	st = objects.Scope(st, k.org)
	ctx, cancel, inTime := fenceWrite(ctx)
	defer cancel()
	w, err := st.Create(ctx, name)
	if err != nil {
		return v, err
	}
	defer w.Discard()
	h := sha256.New()
	n, err := seal(w, k, bind, io.TeeReader(io.LimitReader(r, limit+1), h))
	if err != nil {
		return v, err
	}
	if n > limit {
		return v, ErrTooLarge
	}
	if err := ctx.Err(); err != nil {
		return v, err
	}
	if err := inTime(); err != nil {
		return v, err
	}
	if err = w.Publish(); err != nil {
		return v, err
	}
	return Version{Digest: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

// stage seals r under key and bind into a synced, closed staging file in root and returns its
// path; the caller renames or removes it. Only the single-tenant format upgrade, which replaces
// a file in place, still uses it.
func stage(root string, key []byte, bind string, r io.Reader, limit int64) (string, Version, error) {
	var v Version
	if limit < 1 {
		return "", v, ErrInvalid
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", v, err
	}
	f, err := os.CreateTemp(root, ".upload-*")
	if err != nil {
		return "", v, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	n, err := seal(f, Deployment(key), bind, io.TeeReader(io.LimitReader(r, limit+1), h))
	if err != nil {
		return "", v, err
	}
	if n > limit {
		return "", v, ErrTooLarge
	}
	if err = f.Sync(); err != nil {
		return "", v, err
	}
	if err = f.Close(); err != nil {
		return "", v, err
	}
	ok = true
	return f.Name(), Version{Digest: hex.EncodeToString(h.Sum(nil)), Size: n}, nil
}

func SyncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func BlobPath(root, id string) (string, error) {
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		return "", ErrInvalid
	}
	return filepath.Join(root, id), nil
}

// RemoveBlobs deletes blobs whose last reference was purged. A missing blob is already gone.
// It runs to the end whatever the request does, since the rows are already gone.
func RemoveBlobs(st objects.Store, ids []string) error {
	var errs []error
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, err := BlobPath("", id); err != nil {
			errs = append(errs, err)
			continue
		}
		valid = append(valid, id)
	}
	if len(ids) > 0 {
		errs = append(errs, st.Remove(context.Background(), valid...))
	}
	return errors.Join(errs...)
}

// OrgBlob is a blob left unreferenced in its org's namespace.
type OrgBlob struct{ Org, ID string }

func inOrg(org string, ids []string) []OrgBlob {
	out := make([]OrgBlob, 0, len(ids))
	for _, id := range ids {
		out = append(out, OrgBlob{org, id})
	}
	return out
}

// RemoveOrgBlobs is RemoveBlobs within each blob's own org (objects.Scope), so a removal never
// fans out across every org on the install (F12).
func RemoveOrgBlobs(st objects.Store, blobs []OrgBlob) error {
	byOrg := map[string][]string{}
	var orgs []string
	for _, b := range blobs {
		if _, ok := byOrg[b.Org]; !ok {
			orgs = append(orgs, b.Org)
		}
		byOrg[b.Org] = append(byOrg[b.Org], b.ID)
	}
	var errs []error
	for _, org := range orgs {
		errs = append(errs, RemoveBlobs(objects.Scope(st, org), byOrg[org]))
	}
	return errors.Join(errs...)
}

// OrphanGrace is the age SweepOrphans leaves every blob alone for: the longest a blob can wait
// for its commit, or for the answer to one that was lost, and a quarter of an hour, as a write that
// landed at the end of WriteFence still has its commit before it. S3 dates a multipart object from its
// start, so a long upload is already old when it lands, but only multi-tenant installs use S3, and
// there MaxWriteAge bounds it. A single-tenant blob is a local file, dated by its last write.
func OrphanGrace() time.Duration { return WriteFence() + 15*time.Minute }

// SweepOrphans removes staging files left by a crash and blobs no version names. Only files
// older than grace are touched, so an upload between its rename and its commit is safe; only
// names WriteBlob creates are considered. It is ErrFilesHeld after a restore, until ReleaseFiles.
func (s *Store) SweepOrphans(ctx context.Context, st objects.Store, grace time.Duration) (int, error) {
	if restore, held, err := FilesHeld(ctx, s.db); err != nil {
		return 0, err
	} else if held {
		return 0, fmt.Errorf("%w (%s)", ErrFilesHeld, restore)
	}
	removed := 0
	err := objects.Each(ctx, st, func(st objects.Store) error {
		n, err := s.sweepOrphans(ctx, st, grace)
		removed += n
		return err
	})
	return removed, err
}

const orphanCheckBatch = 500

// NamedBlobs is which of names, at most orphanCheckBatch of them, a row of the database names as stored
// bytes, a checkpoint that is still being saved included.
func NamedBlobs(ctx context.Context, q RowsQueryer, names []string) (map[string]bool, error) {
	var ph strings.Builder
	args := make([]any, len(names))
	for i, name := range names {
		if i > 0 {
			ph.WriteByte(',')
		}
		ph.WriteByte('?')
		ph.WriteString(strconv.Itoa(i + 1))
		args[i] = name
	}
	in := ph.String()
	rows, err := q.QueryContext(ctx, `SELECT blob FROM drive_versions WHERE blob IN (`+in+`)
UNION SELECT blob FROM drive_vault_versions WHERE blob IN (`+in+`)
UNION SELECT checkpoint_object FROM drive_vault_editor_blobs WHERE checkpoint_object IN (`+in+`) AND `+liveCheckpointCharge+`
UNION SELECT blob FROM drive_public_links WHERE blob IN (`+in+`) AND released=0`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	named := make(map[string]bool, len(names))
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			return nil, err
		}
		named[blob] = true
	}
	return named, rows.Err()
}

// sweepOrphans sweeps one namespace, removing each orphan where it was listed.
func (s *Store) sweepOrphans(ctx context.Context, st objects.Store, grace time.Duration) (int, error) {
	cutoff := time.Now().Add(-grace)
	var drafts, orphans, batch []string
	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		referenced, err := NamedBlobs(ctx, s.db, batch)
		if err != nil {
			return err
		}
		for _, name := range batch {
			if !referenced[name] {
				orphans = append(orphans, name)
			}
		}
		batch = batch[:0]
		return nil
	}
	err := st.List(ctx, func(name string, modified time.Time) error {
		if modified.After(cutoff) {
			return nil
		}
		if strings.HasPrefix(name, ".upload-") {
			drafts = append(drafts, name)
			return nil
		}
		if _, err := BlobPath("", name); err != nil {
			return nil
		}
		batch = append(batch, name)
		if len(batch) >= orphanCheckBatch {
			return flushBatch()
		}
		return nil
	})
	if err == nil {
		err = flushBatch()
	}
	if err != nil {
		return 0, err
	}
	removed := 0
	var errs []error
	if l, ok := st.(objects.Local); ok {
		for _, name := range drafts {
			if err := os.Remove(filepath.Join(l.Root(), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			removed++
		}
	}
	for _, name := range orphans {
		if err := st.Remove(ctx, name); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
