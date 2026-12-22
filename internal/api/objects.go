package api

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
)

func (s *Server) openObjects() {
	if !s.config.ObjectStorage.Configured() {
		return
	}
	if !s.multi() {
		s.storageErr = errors.New("S3 object storage requires multi tenancy")
		return
	}
	s.bucket, s.storageErr = objects.NewBucket(s.config.ObjectStorage.S3(), filepath.Join(s.config.Database.DataDir, "object-spool"))
	if s.storageErr == nil {
		d := s.store.Drive()
		d.SetObjectStorage(orgStorage{s}, objects.NoncurrentRetention)
		s.bucket.SetJournal(writeJournal{d})
	}
}
func (s *Server) StorageConfigurationError() error { return s.storageErr }
func (s *Server) orgPrefix(ctx context.Context, org string) (string, error) {
	return s.store.Drive().ObjectPrefix(ctx, org)
}
func (s *Server) orgStore(ctx context.Context, org, kind string) (objects.Store, error) {
	prefix, err := s.orgPrefix(ctx, org)
	if err != nil {
		return nil, err
	}
	return s.prefixStore(prefix, kind), nil
}
func (s *Server) prefixStore(prefix, kind string) objects.Store {
	if kind == "blobs" {
		return s.bucket.BlobStore(prefix+"blobs/", s.config.ObjectStorage.HedgeDelay)
	}
	return s.bucket.Store(prefix + kind + "/")
}

// storagePrefixes is every storage org's prefix, read in pages (drive.StoragePrefixes); the
// first org without one fails the whole sweep, as a per-org lookup would.
func (s *Server) storagePrefixes(ctx context.Context) ([]string, error) {
	orgs, err := s.store.Drive().StoragePrefixes(ctx)
	if err != nil {
		return nil, err
	}
	prefixes := make([]string, 0, len(orgs))
	for _, o := range orgs {
		if o.Err != nil {
			return nil, o.Err
		}
		prefixes = append(prefixes, o.Prefix)
	}
	return prefixes, nil
}

func (s *Server) hostedStore(kind string) objects.Store {
	selectOrg := func(org string) (objects.Store, error) {
		return s.orgStore(context.Background(), org, kind)
	}
	return objects.ScopedStore{Select: selectOrg, All: func(ctx context.Context) ([]objects.Store, error) {
		prefixes, err := s.storagePrefixes(ctx)
		if err != nil {
			return nil, err
		}
		stores := make([]objects.Store, 0, len(prefixes))
		for _, prefix := range prefixes {
			stores = append(stores, s.prefixStore(prefix, kind))
		}
		return stores, nil
	}}
}
func (s *Server) hostedTree(kind string) objects.Tree {
	selectOrg := func(org string) (objects.Tree, error) {
		prefix, err := s.orgPrefix(context.Background(), org)
		if err != nil {
			return nil, err
		}
		return s.bucket.Tree(prefix + kind + "/"), nil
	}
	return objects.ScopedTree{Select: selectOrg, All: func(ctx context.Context) ([]objects.Tree, error) {
		prefixes, err := s.storagePrefixes(ctx)
		if err != nil {
			return nil, err
		}
		trees := make([]objects.Tree, 0, len(prefixes))
		for _, prefix := range prefixes {
			trees = append(trees, s.bucket.Tree(prefix+kind+"/"))
		}
		return trees, nil
	}}
}

// writeJournal records every S3 publish in drive_unresolved_writes before it is sent, and
// clears it once confirmed (objects.WriteJournal). A database error refuses or fails the
// publish: an unrecorded write is never sent, and a recorded one is never referenced.
type writeJournal struct{ d *drive.Store }

func (j writeJournal) Begin(ctx context.Context, key string, deadline time.Time) error {
	return j.d.RecordPendingWrite(ctx, key, deadline)
}

func (j writeJournal) End(ctx context.Context, key string) error {
	return j.d.ClearPendingWrite(ctx, key)
}

// orgStorage is drive.ObjectStorage over the bucket. It hides objects under delete markers
// only: the app key may not delete versions on hosted (ky-kubernetes docs/HOSTED-BACKUPS.md),
// so the bucket lifecycle removes them within objects.NoncurrentRetention, and an org key,
// destroyed in its purge, makes them unreadable.
type orgStorage struct{ s *Server }

func (o orgStorage) HideOrg(ctx context.Context, org string) (bool, error) {
	prefix, err := o.s.orgPrefix(ctx, org)
	if err != nil {
		return false, err
	}
	if err := o.s.bucket.HidePrefix(ctx, prefix); err != nil {
		return false, err
	}
	return o.s.bucket.PrefixEmpty(ctx, prefix)
}

func (o orgStorage) OrgEmpty(ctx context.Context, org string) (bool, error) {
	prefix, err := o.s.orgPrefix(ctx, org)
	if err != nil {
		return false, err
	}
	return o.s.bucket.PrefixEmpty(ctx, prefix)
}

func (o orgStorage) HideKey(ctx context.Context, key string) (bool, error) {
	return o.s.bucket.HideKey(ctx, key)
}
