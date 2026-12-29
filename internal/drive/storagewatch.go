package drive

import (
	"context"
	"database/sql"
	"errors"
	"expvar"
	"fmt"
	"log"
	"slices"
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
// committing a write after the client gave up on it. Every S3 publish is therefore recorded
// before it is sent (drive_unresolved_writes, at = its deadline) and cleared only after the
// service confirmed it, so one that failed, timed out or was cut short by a crash stays
// recorded; a database that cannot take the record refuses the publish. Each record holds the
// dates in its org until it is reconciled, and is rechecked until the lifecycle would have
// expired it. A current object found where none should be is re-hidden, reopens the dates it
// affects and raises an alert.

// unresolvedSettle is how long after a publish's deadline its key is first checked.
const unresolvedSettle = 5 * time.Minute

// storageReappeared counts objects found current under a purged org's prefix after its
// date, or under a reconciled unresolved key: each is an alert.
var storageReappeared = expvar.NewInt("kydrive_storage_reappeared")

// StorageReappeared is how many objects reappeared after their hide (an alert counter).
func StorageReappeared() int64 { return storageReappeared.Value() }

// readCommittedExec runs one single-row write at READ COMMITTED on PostgreSQL so high-volume
// pending-write journal rows keyed by UUID never take SERIALIZABLE SIREAD predicate locks or
// enter 250-attempt retry loops against ReconcileWrites or PurgeOrgs.
func (s *Store) readCommittedExec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if !s.pg {
		return s.db.ExecContext(ctx, q, args...)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, nil
}

// RecordPendingWrite records, before any request of it is sent, an S3 publish of key whose
// last request ends by deadline (objects.WriteJournal.Begin). Until ClearPendingWrite it is
// unresolved: a failure, a timeout or a crash leaves it recorded, and the dates in its org
// wait for ReconcileWrites. Keys outside an org prefix are not recorded.
func (s *Store) RecordPendingWrite(ctx context.Context, key string, deadline time.Time) error {
	org := keyOrg(key)
	if org == "" {
		return nil
	}
	_, err := s.readCommittedExec(ctx, `INSERT INTO drive_unresolved_writes(key,org,at,hidden) VALUES(?,?,?,0)
ON CONFLICT(key) DO UPDATE SET at=excluded.at,hidden=0`, key, org, deadline.UnixMilli())
	return err
}

// ClearPendingWrite clears key once the service confirmed its publish
// (objects.WriteJournal.End). It fails if ReconcileWrites has already hidden the key, so the
// publish counts as failed and nothing references a hidden key.
func (s *Store) ClearPendingWrite(ctx context.Context, key string) error {
	if keyOrg(key) == "" {
		return nil
	}
	n, err := rowsAffected(s.readCommittedExec(ctx, `DELETE FROM drive_unresolved_writes WHERE key=? AND hidden=0`, key))
	if err == nil && n != 1 {
		err = fmt.Errorf("%w: the write of %s was already reconciled", ErrConflict, key)
	}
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
// reopens the storage dates of its org it may affect, and raises an alert. It waits while a restore holds
// the clean-up of files.
func (s *Store) ReconcileWrites(ctx context.Context) error {
	if s.storage == nil {
		return nil
	}
	// A bulk restore's copies are recorded here while it holds the fence: hidden only if it
	// lapses (restorefence.go).
	if fenced, err := s.restoreFenced(ctx, s.db); err != nil || fenced {
		return err
	}
	// After a restore a write that was unclear at the backup may be a saved file (held_files.go).
	if _, held, err := FilesHeld(ctx, s.db); err != nil || held {
		return err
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
		// at is the publish's deadline: past it no request of it is in flight here.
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

const (
	// orgRecheck is how often the prefix of a purged org already confirmed empty is looked at again.
	orgRecheck = 6 * time.Hour
	// orgRecheckBudget ends a pass's rechecks, and also each single one, so slow storage holds up
	// nothing else for long; the next pass goes on with the rest.
	orgRecheckBudget = time.Minute
)

// datedOrg is a purged org and its storage date. A new date, whichever replica set it, is looked at
// anew.
type datedOrg struct {
	id  string
	due int64
}

// recheckDatedOrgs looks again at the prefix of each purged org that was confirmed empty, every
// orgRecheck until one look after its storage date finds it empty. That date came from a hide after the
// org's write fence, so only what nobody expects is found here: a write the provider committed
// late, or an object put back. One that is not empty raises an alert and is reopened: the next pass
// hides it again and dates it anew. A failed look is repeated on the next pass, behind those that
// wait longer. The schedule is only in memory: a restart, or another elected replica, looks at
// every org anew, long past dates included.
func (s *Store) recheckDatedOrgs(ctx context.Context) error {
	s.recheckMu.Lock()
	defer s.recheckMu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT id,storage_erasure_due FROM drive_orgs WHERE status='deleted' AND purged=1 AND seeded=0
AND storage_erasure_due IS NOT NULL AND home_region<>'' AND (`+cellServing("drive_orgs")+`) ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var orgs []datedOrg
	for rows.Next() {
		var org datedOrg
		if err := rows.Scan(&org.id, &org.due); err != nil {
			return err
		}
		orgs = append(orgs, org)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	next := make(map[datedOrg]time.Time, len(orgs)) // drops the orgs and dates no longer there
	for _, org := range orgs {
		if at, ok := s.recheckAt[org]; ok {
			next[org] = at
		}
	}
	s.recheckAt = next
	slices.SortStableFunc(orgs, func(a, b datedOrg) int { return next[a].Compare(next[b]) })
	until := s.now().Add(orgRecheckBudget)
	var errs []error
	for _, org := range orgs {
		now := s.now()
		if ctx.Err() != nil || next[org].After(now) || now.After(until) {
			break
		}
		lookCtx, cancel := context.WithTimeout(ctx, orgRecheckBudget)
		empty, err := s.storage.OrgEmpty(lookCtx, org.id)
		cancel()
		switch {
		case err != nil:
			next[org] = s.now()
			errs = append(errs, fmt.Errorf("org %s object storage: %w", org.id, err))
		case !empty:
			delete(next, org)
			errs = append(errs, s.reappeared(ctx, org.id, "purged org prefix", time.Time{}))
		case now.Unix() > org.due:
			next[org] = now.AddDate(1000, 0, 0) // done
		default:
			next[org] = s.now().Add(orgRecheck)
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
