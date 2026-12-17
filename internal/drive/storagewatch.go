package drive

import (
	"context"
	"database/sql"
	"errors"
	"expvar"
	"fmt"
	"log"
	"strings"
	"time"
)

// ObjectStorage is how org purges and member erasures reach object storage (on hosted, the
// bucket behind api.Server). Keys are relative to the app prefix:
// cells/<home_region>/orgs/<org>/<kind>/<name>.
type ObjectStorage interface {
	// HideOrg hides every current object under org's prefix, then reports whether a fresh
	// listing finds none current.
	HideOrg(ctx context.Context, org string) (empty bool, err error)
	// OrgEmpty reports whether no current object remains under org's prefix.
	OrgEmpty(ctx context.Context, org string) (bool, error)
	// HideKey hides one key and reports whether it was current, after confirming it no
	// longer is.
	HideKey(ctx context.Context, key string) (wasCurrent bool, err error)
}

// SetObjectStorage sets how org purges and member erasures reach object storage, and how long
// what they hide stays in storage after (the bucket's noncurrent-version lifecycle).
func (s *Store) SetObjectStorage(o ObjectStorage, retention time.Duration) {
	s.storage, s.retention = o, retention
}

// The storage dates (storage_erasure_due) are lifecycle estimates conditional on two things
// KyDrive cannot observe: the bucket's noncurrent-version rule, and the provider not
// committing a write after the client gave up on it. A cancelled or failed S3 publish is
// therefore recorded (drive_unresolved_writes), reconciled before any date in its org, and
// rechecked until the lifecycle would have expired it. A current object found where none
// should be is re-hidden, reopens the dates it affects and raises an alert.

// unresolvedSettle is how long after a failed publish its key is first checked.
const unresolvedSettle = 5 * time.Minute

// storageReappeared counts objects found current under a purged org's prefix after its
// date, or under a reconciled unresolved key: each is an alert.
var storageReappeared = expvar.NewInt("kydrive_storage_reappeared")

// StorageReappeared is how many objects reappeared after their hide (an alert counter).
func StorageReappeared() int64 { return storageReappeared.Value() }

// RecordUnresolvedWrite records that a publish of key failed or timed out, so the service may
// still commit it. Keys outside an org prefix are ignored.
func (s *Store) RecordUnresolvedWrite(ctx context.Context, key string) error {
	org := keyOrg(key)
	if org == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO drive_unresolved_writes(key,org,at,hidden) VALUES(?,?,?,0)
ON CONFLICT(key) DO UPDATE SET at=excluded.at,hidden=0`, key, org, s.now().UnixMilli())
	return err
}

// keyOrg is the org of a key cells/<region>/orgs/<org>/..., or "".
func keyOrg(key string) string {
	parts := strings.SplitN(key, "/", 5)
	if len(parts) < 5 || parts[0] != "cells" || parts[2] != "orgs" || parts[3] == "" {
		return ""
	}
	return parts[3]
}

// ReconcileWrites hides each unresolved publish once it has settled, and rechecks it on every
// pass until the bucket lifecycle would have expired it. A key found current is hidden again,
// reopens the storage dates of its org it may affect, and raises an alert.
func (s *Store) ReconcileWrites(ctx context.Context) error {
	if s.storage == nil {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key,org,at,hidden FROM drive_unresolved_writes ORDER BY at,key`)
	if err != nil {
		return err
	}
	type write struct {
		key, org   string
		at, hidden int64
	}
	var todo []write
	for rows.Next() {
		var w write
		if err := rows.Scan(&w.key, &w.org, &w.at, &w.hidden); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := s.now()
	var errs []error
	for _, w := range todo {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		at := time.UnixMilli(w.at)
		if w.hidden == 0 && now.Before(at.Add(unresolvedSettle)) {
			continue
		}
		if w.hidden != 0 && !now.Before(at.Add(s.retention)) {
			if _, err := s.db.ExecContext(ctx, `DELETE FROM drive_unresolved_writes WHERE key=? AND at=?`, w.key, w.at); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		was, err := s.storage.HideKey(ctx, w.key)
		if err != nil {
			errs = append(errs, fmt.Errorf("unresolved write %s: %w", w.key, err))
			continue
		}
		if was {
			errs = append(errs, s.reappeared(ctx, w.org, "unresolved write", at.Add(-WriteFence())))
		}
		if w.hidden == 0 {
			if _, err := s.db.ExecContext(ctx, `UPDATE drive_unresolved_writes SET hidden=? WHERE key=? AND at=?`, now.UnixMilli(), w.key, w.at); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// recheckDatedOrgs lists the prefix of each purged org dated less than the bucket lifecycle
// ago. One that is not empty raises an alert and is reopened: the next pass hides it again and
// dates it anew.
func (s *Store) recheckDatedOrgs(ctx context.Context) error {
	orgs, err := column(ctx, s.db, `SELECT id FROM drive_orgs WHERE status='deleted' AND purged=1 AND seeded=0
AND storage_erasure_due IS NOT NULL AND storage_erasure_due>? AND home_region<>'' AND (`+cellServing("drive_orgs")+`) ORDER BY id`, s.now().Unix())
	if err != nil {
		return err
	}
	var errs []error
	for _, org := range orgs {
		if ctx.Err() != nil {
			break
		}
		empty, err := s.storage.OrgEmpty(ctx, org)
		if err != nil {
			errs = append(errs, fmt.Errorf("org %s object storage: %w", org, err))
		} else if !empty {
			errs = append(errs, s.reappeared(ctx, org, "purged org prefix", time.Time{}))
		}
	}
	return errors.Join(errs...)
}

// reappeared raises the alert for a current object found in org after its hide (a log line,
// the counter and a platform event), and reopens org's storage dates: a purged org's, and
// those of its member erasures since since (all when zero), which are dated again once their
// checks pass.
func (s *Store) reappeared(ctx context.Context, org, where string, since time.Time) error {
	storageReappeared.Add(1)
	log.Printf("ALERT storage: a current object reappeared (%s) in org %s; reopening its storage dates", where, org)
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET storage_erasure_due=NULL WHERE id=? AND purged=1`, org); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_erasures SET storage_erasure_due=NULL WHERE org_id=? AND erased_at>=?`, org, since.UnixMilli()); err != nil {
			return err
		}
		return platformEvent(ctx, tx, "platform.storage_reappeared", "org:"+org)
	})
}
