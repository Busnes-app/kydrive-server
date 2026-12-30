package drive

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/google/uuid"
)

// Lifecycle purges (multi-tenant only, tenancy design "Lifecycle"): an org KyIdentity reports
// deleted, and a member's Delete everything. Both run on the elected worker, are idempotent
// and resume after a crash: each step deletes what is left, and the record that the purge is
// done commits with its last step. Blobs are returned for removal after commit.

// purgeWorkspace deletes one workspace with everything in it and every access to it, and
// returns the blobs it left unreferenced.
func purgeWorkspace(ctx context.Context, tx *sql.Tx, workspace string) ([]string, string, error) {
	blobs, counts, err := purgeItems(ctx, tx, workspace)
	if err != nil {
		return nil, "", err
	}
	if _, err := run(ctx, tx, workspace, []step{
		{"", `DELETE FROM drive_suite_groups WHERE workspace=?`},
		{"", `DELETE FROM drive_personal_workspaces WHERE workspace=?`},
	}); err != nil {
		return nil, "", err
	}
	rest, err := removeWorkspace(ctx, tx, workspace)
	return blobs, counts + rest, err
}

// platformEvent writes a drive_events row with no org: an org being purged accepts none.
func platformEvent(ctx context.Context, tx *sql.Tx, action, resource string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,NULL)`, uuid.NewString(), "system", action, resource, now())
	return err
}

// orgRows deletes, in order, every row an org still holds once its workspaces are gone. ? is
// the org. users last: sessions and MFA challenges cascade from it.
var orgRows = []step{
	{"", retireRooms + ` WHERE b.org_id=? ON CONFLICT DO NOTHING`},
	{"vaults", `DELETE FROM drive_vaults WHERE org_id=?`},
	{"", `DELETE FROM drive_vault_user_keys WHERE org_id=?`},
	// The lifetime vault charges: kept across vault deletion (vault_meter.go), but a purged org
	// is never served or reused, and its rows name members.
	{"", `DELETE FROM drive_vault_usage WHERE org_id=?`},
	{"", `DELETE FROM drive_suite_feed WHERE org_id=?`},
	{"", `DELETE FROM drive_search_queue WHERE org_id=?`},
	{"", `DELETE FROM drive_search_index WHERE org_id=?`},
	{"", `DELETE FROM drive_public_link_segments WHERE session IN (SELECT id FROM drive_public_links WHERE org_id=?)`},
	{"public_links", `DELETE FROM drive_public_links WHERE org_id=?`},
	{"", `DELETE FROM drive_public_link_usage WHERE org_id=?`},
	{"", `DELETE FROM drive_public_strikes WHERE org_id=?`},
	{"", `DELETE FROM drive_view_copies WHERE org_id=?`},
	{"", `DELETE FROM drive_editor_saves WHERE org_id=?`},
	{"", `DELETE FROM drive_editor_documents WHERE org_id=?`},
	{"", `DELETE FROM drive_peer_tickets WHERE org_id=?`},
	{"", `DELETE FROM drive_peer_picks WHERE org_id=?`},
	{"", `DELETE FROM drive_peer_folders WHERE org_id=?`},
	{"", `DELETE FROM drive_peer_settings WHERE org_id=?`},
	{"", `DELETE FROM drive_peer_guest WHERE org_id=?`},
	{"app_passwords", `DELETE FROM drive_app_passwords WHERE org_id=?`},
	{"devices", `DELETE FROM drive_devices WHERE org_id=?`},
	{"", `DELETE FROM drive_device_codes WHERE org_id=?`},
	{"", `DELETE FROM drive_service_tokens WHERE org_id=?`},
	{"", `DELETE FROM drive_changes WHERE org_id=?`},
	{"", `DELETE FROM drive_change_floor WHERE org_id=?`},
	{"events", `DELETE FROM drive_events WHERE org_id=?`},
	{"audit", `DELETE FROM audit_records WHERE org_id=?`},
	{"", `DELETE FROM group_members WHERE group_id IN (SELECT id FROM groups WHERE org_id=?)`},
	{"groups", `DELETE FROM groups WHERE org_id=?`},
	{"users", `DELETE FROM users WHERE org_id=?`},
	// An erased member's blobs still to hide: the org prefix is hidden whole instead.
	{"", `DELETE FROM drive_erasure_blobs WHERE subject IN (SELECT subject FROM drive_erasures WHERE org_id=?)`},
	{"", `DELETE FROM drive_org_usage_buckets WHERE org_id=?`},
}

// leftBatch is how many rows one statement of the purge pass's leftover cleanup deletes.
const leftBatch = 500

// completionsStale is how long past its lease, or its last poll, a drive_completions row
// stays before the purge pass deletes it. Every cell's replicas write these rows on their own
// clocks; admission expires them on time (tryAdmit), and this pass only tidies session IDs a
// quiet cell left, so a margin far beyond any clock error keeps it off live rows.
const completionsStale = time.Hour

// purgedLeftovers deletes, leftBatch rows a statement, what an org purge no longer leaves but
// an earlier release did, or an older replica still does during a rolling deploy: the vault
// charges of orgs already purged. It also deletes completion leases and waiters an hour past
// their expiry (completionsStale), which otherwise wait for the next completion in their cell. With nothing left it is one scan of
// drive_orgs, probing drive_vault_usage's primary key for each purged org. Each statement runs
// READ COMMITTED: the rows it deletes never change again, so it needs no SERIALIZABLE read of
// drive_orgs that a concurrent org poll could conflict with.
func (s *Store) purgedLeftovers(ctx context.Context) error {
	for ctx.Err() == nil {
		var n int64
		err := s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
			n = 0
			res, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_usage WHERE (org_id,pool,user_id) IN (SELECT u.org_id,u.pool,u.user_id FROM drive_orgs o JOIN drive_vault_usage u ON u.org_id=o.id WHERE o.purged=1 LIMIT `+strconv.Itoa(leftBatch)+`)`)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		if err != nil {
			return err
		}
		if n < leftBatch {
			break
		}
	}
	// Rows of every cell that tryAdmit would long since have deleted: a lease completionsStale
	// past its deadline, a waiter completionsStale past its last poll.
	stale := s.nowTime().Add(-completionsStale).UnixMilli()
	return s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM drive_completions WHERE (lease>0 AND lease<=?) OR (lease=0 AND seen<=?)`, stale, stale)
		return err
	})
}

// PurgeOrgs purges every org recorded deleted and not yet purged: each workspace in its own
// transaction, then hides its objects in object storage, then every other row, the org key and
// purged=1 (with purged_at) in one. The tombstone row stays, so the ID is never reused. Object
// storage never holds the rest back: every pass, in a served cell, hides a purged org's prefix
// again until a hide that began after its write fence (purged_at plus WriteFence) confirms no
// current object remains; only then is storage_erasure_due set. It returns the blobs left
// unreferenced. No org's purge begins or goes on unless the orgs were read within OrgsPurgeAge.
func (s *Store) PurgeOrgs(ctx context.Context) (blobs []OrgBlob, err error) {
	if !s.Multi() {
		return nil, nil
	}
	if fenced, err := s.restoreFenced(ctx, s.db); err != nil || fenced {
		return nil, err // a bulk restore holds the fence: purge after it (restorefence.go)
	}
	var errs []error // one org's failure never holds up the next; the next pass retries it
	if err := s.purgedLeftovers(ctx); err != nil {
		errs = append(errs, fmt.Errorf("leftovers: %w", err))
	}
	orgs, err := column(ctx, s.db, `SELECT id FROM drive_orgs WHERE status='deleted' AND purged=0 AND seeded=0 AND `+orgsRead(OrgsPurgeAge)+` ORDER BY id`)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	until := time.Now().Add(patience)
	for _, org := range orgs {
		if ctx.Err() != nil {
			break
		}
		b, err := s.purgeOrg(ctx, org, until)
		blobs = append(blobs, inOrg(org, b)...)
		if errors.Is(err, errRestoring) {
			return blobs, errors.Join(errs...)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("org %s: %w", org, err))
		}
	}
	if s.storage == nil || ctx.Err() != nil {
		return blobs, errors.Join(errs...)
	}
	type purged struct {
		org string
		at  int64 // purged_at, Unix ms; 0 for an org purged before it was recorded
	}
	var pending []purged
	rows, err := s.db.QueryContext(ctx, `SELECT id,COALESCE(purged_at,0) FROM drive_orgs WHERE status='deleted' AND purged=1 AND seeded=0
AND storage_erasure_due IS NULL AND home_region<>'' AND (`+cellServing("drive_orgs")+`) ORDER BY id`)
	if err != nil {
		return blobs, errors.Join(append(errs, err)...)
	}
	for rows.Next() {
		var p purged
		if err := rows.Scan(&p.org, &p.at); err != nil {
			rows.Close()
			return blobs, errors.Join(append(errs, err)...)
		}
		pending = append(pending, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return blobs, errors.Join(append(errs, err)...)
	}
	for _, p := range pending {
		if ctx.Err() != nil {
			break
		}
		if slices.Contains(orgs, p.org) {
			continue // just hidden by purgeOrg; the next pass hides it again
		}
		// Read before the hide: only a hide that starts after the fence can confirm the prefix.
		fenced := !s.now().Before(time.UnixMilli(p.at).Add(WriteFence()))
		empty, err := s.storage.HideOrg(ctx, p.org)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("org %s object storage: %w", p.org, err))
		case !fenced:
			// Hidden again; a request from before the purge may still publish until the fence.
		case !empty:
			errs = append(errs, fmt.Errorf("org %s object storage: objects still current after the hide", p.org))
		default:
			// A publish in this org whose outcome is unknown waits for ReconcileWrites first.
			if _, err := s.db.ExecContext(ctx, `UPDATE drive_orgs SET storage_erasure_due=? WHERE id=? AND storage_erasure_due IS NULL
AND NOT EXISTS(SELECT 1 FROM drive_unresolved_writes w WHERE w.org=? AND w.hidden=0)`, s.now().Add(s.retention).Unix(), p.org, p.org); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return blobs, errors.Join(append(errs, s.recheckDatedOrgs(ctx))...)
}

// HideErasureBlobs removes, from st, every blob a member erasure left
// (drive_erasure_blobs), within the erasure's org, on every pass. Once WriteFence has passed
// since the erasure (no request that could write the member's data can still publish), it also
// confirms that no current object remains under each name, and only then forgets the name. A
// blob that fails stays recorded for the next pass, and so do all of them until the erasure's last
// transaction has set the fence.
//
// It does the same for each upload staging subtree the erasure recorded
// (drive_erasure_staging: the member's file, vault and public-link sessions) in staging: it
// removes the subtree every pass, and after the fence confirms it holds no object before
// forgetting it.
//
// An erasure is dated (now plus the bucket lifecycle) only when every blob and staging name is
// forgotten, no publish in its org from before its fence is still unresolved
// (ReconcileWrites), and an orphan sweep has covered every blob written before the fence ended
// (RecordOrphanSweep): an upload in flight at the erasure may have published a blob under a
// new name that its failed commit could not remove.
func (s *Store) HideErasureBlobs(ctx context.Context, st objects.Store, staging objects.Tree) error {
	now := s.now()
	rows, err := s.db.QueryContext(ctx, `SELECT x.subject,e.org_id,x.blob,COALESCE(e.erased_at,CASE WHEN EXISTS(SELECT 1 FROM users u WHERE u.sso_provider='kysignon' AND u.sso_subject=e.subject AND u.org_id=e.org_id) THEN CAST(?1 AS BIGINT) ELSE 0 END)
FROM drive_erasure_blobs x JOIN drive_erasures e ON e.subject=x.subject ORDER BY x.subject,x.blob`, now.UnixMilli())
	if err != nil {
		return err
	}
	type pending struct {
		subject, org, blob string
		erased             int64
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.subject, &p.org, &p.blob, &p.erased); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, p := range todo {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		org := objects.Scope(st, p.org)
		if now.Before(time.UnixMilli(p.erased).Add(WriteFence())) {
			if err := org.Remove(ctx, p.blob); err != nil { // hide early; confirm after the fence
				errs = append(errs, fmt.Errorf("erasure blob %s: %w", p.blob, err))
			}
			continue
		}
		if err := hidden(ctx, org, p.blob); err != nil {
			errs = append(errs, fmt.Errorf("erasure blob %s: %w", p.blob, err))
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM drive_erasure_blobs WHERE subject=? AND blob=?`, p.subject, p.blob); err != nil {
			errs = append(errs, err)
		}
	}
	errs = append(errs, s.hideErasureStaging(ctx, staging, now))
	return errors.Join(append(errs, s.dateErasures(ctx))...)
}

// hideErasureStaging removes each recorded staging subtree of an erasure, and after the
// erasure's write fence forgets it once a listing finds it empty. Appends are fenced
// (fenceWrite), and the erasure deleted their sessions, so none can recreate a key after that.
func (s *Store) hideErasureStaging(ctx context.Context, staging objects.Tree, now time.Time) error {
	rows, err := s.db.QueryContext(ctx, `SELECT g.subject,e.org_id,g.session,COALESCE(e.erased_at,0) FROM drive_erasure_staging g JOIN drive_erasures e ON e.subject=g.subject ORDER BY g.subject,g.session`)
	if err != nil {
		return err
	}
	type pending struct {
		subject, org, session string
		erased                int64
	}
	var todo []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.subject, &p.org, &p.session, &p.erased); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var errs []error
	for _, p := range todo {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		tree := objects.ScopeTree(staging, p.org)
		if err := tree.RemoveAll(ctx, p.session); err != nil {
			errs = append(errs, fmt.Errorf("erasure staging %s: %w", p.session, err))
			continue
		}
		if now.Before(time.UnixMilli(p.erased).Add(WriteFence())) {
			continue // hidden early; confirmed after the fence
		}
		left := 0
		if err := tree.Sub(p.session).List(ctx, func(string, time.Time) error { left++; return nil }); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("erasure staging %s: %w", p.session, err))
			continue
		}
		if left > 0 {
			errs = append(errs, fmt.Errorf("erasure staging %s: %d objects still current after removal", p.session, left))
			continue
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM drive_erasure_staging WHERE subject=? AND session=?`, p.subject, p.session); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// orphanSweepSetting is the instant (Unix ms) before which every unreferenced blob is hidden.
const orphanSweepSetting = "blob_orphans_hidden_before"

// RecordOrphanSweep records a successful orphan sweep of every org's blobs that started at
// started with grace: every unreferenced blob written before started-grace is now hidden. It
// dates the erasures that sweep completes.
func (s *Store) RecordOrphanSweep(ctx context.Context, started time.Time, grace time.Duration) error {
	before := strconv.FormatInt(started.Add(-grace).UnixMilli(), 10)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at
WHERE CAST(server_settings.value AS BIGINT)<CAST(excluded.value AS BIGINT)`, orphanSweepSetting, before, now()); err != nil {
		return err
	}
	return s.dateErasures(ctx)
}

// dateErasures dates each erasure with no blob or staging subtree left to confirm and no
// unresolved publish in its org from before its fence ended, whose write fence an orphan sweep
// has covered.
func (s *Store) dateErasures(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE drive_erasures SET storage_erasure_due=?1 WHERE storage_erasure_due IS NULL AND erased_at IS NOT NULL
AND erased_at+?2<=COALESCE((SELECT CAST(value AS BIGINT) FROM server_settings WHERE key=?3),0)
AND NOT EXISTS(SELECT 1 FROM drive_erasure_blobs x WHERE x.subject=drive_erasures.subject)
AND NOT EXISTS(SELECT 1 FROM drive_erasure_staging g WHERE g.subject=drive_erasures.subject)
AND NOT EXISTS(SELECT 1 FROM drive_unresolved_writes w WHERE w.org=drive_erasures.org_id AND w.hidden=0 AND w.at<=drive_erasures.erased_at+?2)`,
		s.now().Add(s.retention).Unix(), WriteFence().Milliseconds(), orphanSweepSetting)
	return err
}

// hidden removes name from st and confirms no current object remains under it.
func hidden(ctx context.Context, st objects.Store, name string) error {
	if err := st.Remove(ctx, name); err != nil {
		return err
	}
	o, err := st.Open(ctx, name)
	if err == nil {
		o.Close()
		return errors.New("still current after removal")
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// errRestoring stops an org purge that a bulk restore of the cell began during; a later pass goes on.
var errRestoring = errors.New("drive: a bulk restore holds the fence")

func (s *Store) purgeOrg(ctx context.Context, org string, until time.Time) (blobs []string, err error) {
	deleted := `SELECT 1 FROM drive_orgs WHERE id=? AND status='deleted' AND purged=0 AND seeded=0 AND ` + orgsRead(OrgsPurgeAge)
	unfenced := func(run func(*sql.Tx) error) error {
		return s.patientTransaction(ctx, until, func(tx *sql.Tx) error {
			if fenced, err := s.restoreFenced(ctx, tx); err != nil || fenced {
				return cmp.Or(err, errRestoring)
			}
			return run(tx)
		})
	}
	// What each device is told from now on, before anything goes: if this fails, nothing does.
	if err := unfenced(func(tx *sql.Tx) error {
		if err := s.endOlderGoneOrgs(ctx, tx); err != nil {
			return err
		}
		return s.recordEndedDevices(ctx, tx, `d.org_id=? AND EXISTS(`+deleted+`)`, org, org)
	}); err != nil {
		return nil, fmt.Errorf("record its devices: %w", err)
	}
	workspaces, err := column(ctx, s.db, `SELECT id FROM drive_workspaces WHERE org_id=? ORDER BY id`, org)
	if err != nil {
		return nil, err
	}
	for _, w := range workspaces {
		for more := true; more; { // nobody can reach them any more
			var b []string
			var n int64
			if err := unfenced(func(tx *sql.Tx) error {
				b, n = nil, 0
				var one int
				err := tx.QueryRowContext(ctx, deleted+` AND EXISTS(SELECT 1 FROM drive_workspaces WHERE id=? AND org_id=?)`, org, w, org).Scan(&one)
				if errors.Is(err, sql.ErrNoRows) {
					return nil
				}
				if err == nil {
					b, n, err = purgeBatch(ctx, tx, w)
				}
				return err
			}); err != nil {
				return blobs, err
			}
			blobs, more = append(blobs, b...), n == eraseBatch
			s.pauseAt("org purge")
		}
		var b []string
		err := unfenced(func(tx *sql.Tx) error {
			b = nil
			var one int
			if err := tx.QueryRowContext(ctx, deleted+` AND EXISTS(SELECT 1 FROM drive_workspaces WHERE id=? AND org_id=?)`, org, w, org).Scan(&one); err != nil {
				return err // sql.ErrNoRows: purged or gone meanwhile
			}
			var err error
			b, _, err = purgeWorkspace(ctx, tx, w)
			return err
		})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return blobs, err
		}
		blobs = append(blobs, b...)
	}
	// The first hide. A storage failure is reported, and retried by later passes, but never
	// holds back the rows and the key: destroying the key makes every object left unreadable
	// at once. The storage date waits for a hide after the write fence (PurgeOrgs), since a
	// request from before the purge may still publish under the prefix until then.
	// Not once the org's state is too old to go by: the steps before may have taken long.
	var due any // NULL: not yet confirmed gone from object storage
	var storageErr error
	if err := unfenced(func(tx *sql.Tx) error {
		var one int
		return tx.QueryRowContext(ctx, deleted, org).Scan(&one)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = nil // purged by another server, or a later pass goes on
		}
		return blobs, err
	}
	if s.storage == nil {
		due = s.now().Unix()
	} else if _, err := s.storage.HideOrg(ctx, org); err != nil {
		storageErr = fmt.Errorf("object storage: %w", err)
	}
	var vaultBlobs []string
	err = unfenced(func(tx *sql.Tx) error {
		vaultBlobs = nil
		var one int
		if err := tx.QueryRowContext(ctx, deleted, org).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		// No workspace can appear meanwhile: <table>_org_exists refuses rows in a deleted org.
		var err error
		if vaultBlobs, err = column(ctx, tx, `SELECT blob FROM drive_vault_versions WHERE org_id=?1 UNION ALL
SELECT x.checkpoint_object FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id)
WHERE b.org_id=?1 AND x.checkpoint_digest IS NOT NULL UNION ALL
SELECT blob FROM drive_public_links WHERE org_id=?1 AND blob<>'' AND released=0`, org); err != nil {
			return err
		}
		// Again before the devices and users go. No device can be linked meanwhile either.
		if err := s.recordEndedDevices(ctx, tx, `d.org_id=?`, org); err != nil {
			return err
		}
		counts := ""
		for _, st := range orgRows {
			c, err := run(ctx, tx, org, []step{st})
			if err != nil {
				return err
			}
			counts += c
		}
		// Destroying the key makes whatever the steps above missed unreadable (D14).
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_org_keys WHERE org_id=?`, org); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET purged=1,grant_ceiling=NULL,grant_expires=0,report_inflight=0,storage_erasure_due=?,purged_at=? WHERE id=?`, due, s.now().UnixMilli(), org); err != nil {
			return err
		}
		return platformEvent(ctx, tx, "platform.org_purged", fmt.Sprintf("org:%s workspaces=%d%s", org, len(workspaces), counts))
	})
	s.orgKeys.evict(org)
	if err != nil {
		return blobs, errors.Join(err, storageErr)
	}
	return append(blobs, vaultBlobs...), storageErr
}

// ErasureStatus is how far an org purge or a member erasure has gone. Done means its rows
// are gone (for an org, its key too). StorageDue is when its objects leave object storage: an
// estimate from the bucket lifecycle, not a deletion receipt; nil while not yet known. Held is the restore
// whose hold on the clean-up of files (held_files.go) keeps the date back, or "".
type ErasureStatus struct {
	Done       bool
	StorageDue *time.Time
	Held       string
}

func erasureStatus(done bool, due sql.NullInt64) ErasureStatus {
	st := ErasureStatus{Done: done}
	if done && due.Valid {
		t := time.Unix(due.Int64, 0).UTC()
		st.StorageDue = &t
	}
	return st
}

// OrgPurgeStatus reports a deleted org's purge; ErrNotFound for an org never recorded
// deleted.
func (s *Store) OrgPurgeStatus(ctx context.Context, org string) (ErasureStatus, error) {
	var purged int
	var due sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT purged,storage_erasure_due FROM drive_orgs WHERE id=? AND status='deleted' AND seeded=0`, org).Scan(&purged, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return ErasureStatus{}, ErrNotFound
	}
	if err != nil {
		return ErasureStatus{}, err
	}
	st := erasureStatus(purged == 1, due)
	if st.Done && st.StorageDue == nil { // only a publish of unclear outcome is held (ReconcileWrites)
		var unclear bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_unresolved_writes WHERE org=? AND hidden=0)`, org).Scan(&unclear); err != nil || !unclear {
			return st, err
		}
		st.Held, _, err = FilesHeld(ctx, s.db)
	}
	return st, err
}

// MemberErasureStatus reports a recorded Delete everything by its KyIdentity subject; it is
// done once the account is gone. ErrNotFound for a subject never recorded erased.
func (s *Store) MemberErasureStatus(ctx context.Context, subject string) (ErasureStatus, error) {
	var left int
	var due sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM users u WHERE u.sso_provider='kysignon' AND u.sso_subject=e.subject AND u.org_id=e.org_id),
e.storage_erasure_due FROM drive_erasures e WHERE e.subject=?`, subject).Scan(&left, &due)
	if errors.Is(err, sql.ErrNoRows) {
		return ErasureStatus{}, ErrNotFound
	}
	if err != nil {
		return ErasureStatus{}, err
	}
	st := erasureStatus(left == 0, due)
	if st.Done && st.StorageDue == nil {
		st.Held, _, err = FilesHeld(ctx, s.db)
	}
	return st, err
}

// erasable is true while org row $O can carry out an erasure: it is active or suspended, with KyDrive on
// or off, as nobody would be left to ask for it again, and its status was read lately and is not held. One
// due for deletion waits: it goes as a whole, or comes back.
func erasable(o string) string {
	return o + `.status IN ('active','suspended') AND NOT ` + orgHeld(o) + ` AND ` + orgsRead(OrgsPurgeAge)
}

// EraseMembers carries out every recorded Delete everything (drive_erasures) whose account is
// still here and whose org can take it (erasable), one member per transaction. Each
// topmost shared item of the member's My files moves, with its subtree and its person and group
// shares, into a "Handover from" folder in the My files of its
// successor: the other active member its share records name with the strongest role, then
// the earliest account. Guest links on moved items are revoked. Everything else of the
// member's goes: My files, credentials, devices, links they made, their shares, their
// memberships and their account. Only their public vault keys stay, while a vault of the others
// names them (DropGoneKeys). It returns the blobs left unreferenced.
func (s *Store) EraseMembers(ctx context.Context) (blobs []OrgBlob, err error) {
	if !s.Multi() {
		return nil, nil
	}
	if fenced, err := s.restoreFenced(ctx, s.db); err != nil || fenced {
		return nil, err // a bulk restore holds the fence: erase after it (restorefence.go)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT e.subject,u.id,e.org_id FROM drive_erasures e JOIN users u ON u.sso_provider='kysignon' AND u.sso_subject=e.subject AND u.org_id=e.org_id
JOIN drive_orgs o ON o.id=e.org_id WHERE `+erasable("o")+` AND NOT `+waitsForHeir("u")+` ORDER BY e.revision`, s.heirsUnreadSince())
	if err != nil {
		return nil, err
	}
	var todo [][3]string
	for rows.Next() {
		var p [3]string
		if err := rows.Scan(&p[0], &p[1], &p[2]); err != nil {
			rows.Close()
			return nil, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// One member's failure never holds up the next: it is recorded, the rest go on, and the
	// next pass (every org poll) tries it again from the start, since erase is idempotent.
	var errs []error
	until := time.Now().Add(patience)
	for _, p := range todo {
		if ctx.Err() != nil {
			break
		}
		b, err := s.eraseMember(ctx, until, erasure{subject: p[0], user: p[1]})
		blobs = append(blobs, inOrg(p[2], b)...)
		if err != nil {
			errs = append(errs, fmt.Errorf("erase %s: %w", p[1], err))
		}
	}
	return blobs, errors.Join(errs...)
}

// erasure is a member's, as each of its transactions finds it. mine is their My files, if any.
type erasure struct{ subject, user, org, mine string }

// eraseBatch is how many files one transaction of an erasure or an org purge deletes at most. While
// one runs, PostgreSQL has to remember every other transaction that ends; with too many of those it
// refuses people's writes (docs/DEPLOYMENT.md, "Long transactions").
const eraseBatch = 1000

// errMoreShared stops a step that deletes: something of the member's can be handed on (again).
var errMoreShared = errors.New("drive: an item is left to hand on")

// errErasureOver ends a run: the member is erased, or their erasure waits.
var errErasureOver = errors.New("drive: nothing more to erase for now")

// eraseMember erases one member in transactions that each leave a state the next run goes on from:
// every shared item is handed on, whole, in one of its own; then what is left in their My files goes,
// eraseBatch files at a time; the last one deletes the rest with the account. Nobody can see what is
// still there: the account was closed when the erasure was recorded. Each transaction looks again at who
// shares what with whom. The blobs are those of the transactions that committed.
func (s *Store) eraseMember(ctx context.Context, until time.Time, e erasure) (blobs []string, err error) {
	defer func() {
		if errors.Is(err, errErasureOver) {
			err = nil
		}
	}()
	for round := 1; ; round++ {
		shared, err := s.toHandOn(ctx, s.db, e.user)
		if err != nil {
			return blobs, err
		}
		for _, item := range shared {
			err := s.patientTransaction(ctx, until, func(tx *sql.Tx) error {
				now, err := s.erasing(ctx, tx, e)
				if err != nil || now.mine == "" {
					return err
				}
				return s.handOn(ctx, tx, now, item)
			})
			if err != nil {
				return blobs, err
			}
			s.pauseAt("erase")
		}
		for more := true; more; {
			var b []string
			var n int64
			err = s.patientTransaction(ctx, until, func(tx *sql.Tx) error {
				b, n = nil, 0
				now, err := s.erasing(ctx, tx, e)
				if err != nil || now.mine == "" {
					return err
				}
				if err := s.chargeAnew(ctx, tx, now.org); err != nil {
					return err
				}
				if left, err := s.toHandOn(ctx, tx, now.user); err != nil || len(left) > 0 {
					return cmp.Or(err, errMoreShared)
				}
				if b, n, err = purgeBatch(ctx, tx, now.mine); err != nil || n == 0 {
					return err
				}
				if err := s.erasedBlobs(ctx, tx, now, b); err != nil {
					return err
				}
				return event(WithOrg(ctx, now.org), tx, "system", "member.files_erased", fmt.Sprintf("%s files=%d", now.user, n))
			})
			if err != nil {
				break
			}
			blobs, more = append(blobs, b...), n == eraseBatch
			s.pauseAt("erase")
		}
		var b []string
		if err == nil {
			err = s.patientTransaction(ctx, until, func(tx *sql.Tx) error {
				var err error
				b, err = s.erase(ctx, tx, e)
				return err
			})
		}
		if !errors.Is(err, errMoreShared) {
			if err == nil {
				blobs = append(blobs, b...)
			}
			return blobs, err
		}
		if ctx.Err() != nil || round == 5 { // the next pass goes on
			return blobs, cmp.Or(ctx.Err(), err)
		}
	}
}

// erasing reads e as it is now, in the transaction that goes on with it. It is errErasureOver when the
// member is erased, their org stopped or the database was restored meanwhile. A session claimed for completion
// holds the erasure back until its claim ends: the completion owns those bytes.
func (s *Store) erasing(ctx context.Context, tx *sql.Tx, e erasure) (erasure, error) {
	e.org, e.mine = "", ""
	if fenced, err := s.restoreFenced(ctx, tx); err != nil || fenced {
		return e, cmp.Or(err, errErasureOver) // a bulk restore began since the run did
	}
	err := tx.QueryRowContext(ctx, `SELECT u.org_id FROM users u
WHERE u.id=? AND u.sso_subject=? AND EXISTS(SELECT 1 FROM drive_erasures e WHERE e.subject=u.sso_subject AND e.org_id=u.org_id)
AND EXISTS(SELECT 1 FROM drive_orgs o WHERE o.id=u.org_id AND `+erasable("o")+`) AND NOT `+waitsForHeir("u"), e.user, e.subject, s.heirsUnreadSince()).Scan(&e.org)
	if errors.Is(err, sql.ErrNoRows) {
		return e, errErasureOver
	}
	if err != nil {
		return e, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT workspace FROM drive_personal_workspaces WHERE owner=?`, e.user).Scan(&e.mine); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	if waits, err := s.waitsForFolder(ctx, tx, e.org, e.user, e.mine); err != nil || waits {
		return e, cmp.Or(err, errErasureOver)
	}
	claimedSince := time.Now().Unix() - int64(completionClaim/time.Second)
	var claimed int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_upload_sessions WHERE (owner=?1 OR workspace=?3) AND completing>=?4
AND workspace IN (SELECT id FROM drive_workspaces WHERE org_id=?2))+(SELECT COUNT(*) FROM drive_vault_uploads WHERE owner=?1 AND org_id=?2 AND completing>=?4)`,
		e.user, e.org, e.mine, claimedSince).Scan(&claimed); err != nil {
		return e, err
	}
	if claimed > 0 {
		return e, fmt.Errorf("%w: an upload of the member is completing", ErrConflict)
	}
	return e, nil
}

// chargeAnew has org's storage reported. A transaction that deletes files calls it first: it takes the
// locks a save takes, in a save's order, so neither they nor two servers deadlock.
func (s *Store) chargeAnew(ctx context.Context, tx *sql.Tx, org string) error {
	if s.pg {
		if err := lockOrgQuota(ctx, tx, org); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET report_due=1 WHERE id=?`, org)
	return err
}

// erasedBlobs records what HideErasureBlobs removes and confirms, so that the erasure is dated only
// once each is gone.
func (s *Store) erasedBlobs(ctx context.Context, tx *sql.Tx, e erasure, blobs []string) error {
	for b := range slices.Chunk(blobs, 500) {
		args := make([]any, 0, 2*len(b))
		for _, id := range b {
			args = append(args, e.subject, id)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_erasure_blobs(subject,blob) VALUES(?,?)`+strings.Repeat(`,(?,?)`, len(b)-1)+` ON CONFLICT DO NOTHING`, args...); err != nil {
			return err
		}
	}
	return nil
}

// erase is an erasure's last transaction.
func (s *Store) erase(ctx context.Context, tx *sql.Tx, e erasure) (blobs []string, err error) {
	if e, err = s.erasing(ctx, tx, e); err != nil {
		return nil, err
	}
	if err := s.chargeAnew(ctx, tx, e.org); err != nil {
		return nil, err
	}
	subject, user, org, mine := e.subject, e.user, e.org, e.mine
	if left, err := s.toHandOn(ctx, tx, user); err != nil || len(left) > 0 {
		return nil, cmp.Or(err, errMoreShared)
	}
	// The member's upload staging (file sessions anywhere in the org, their My files' sessions,
	// vault uploads and public-link uploads) is hidden after commit and confirmed before the
	// erasure is dated (hideErasureStaging).
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_erasure_staging(subject,session) SELECT CAST(?4 AS TEXT),x.id FROM (
SELECT id FROM drive_upload_sessions WHERE (owner=?1 OR workspace=?3) AND workspace IN (SELECT id FROM drive_workspaces WHERE org_id=?2)
UNION SELECT id FROM drive_vault_uploads WHERE owner=?1 AND org_id=?2
UNION SELECT id FROM drive_public_links WHERE owner=?1 AND org_id=?2) x WHERE 1=1 ON CONFLICT DO NOTHING`, user, org, mine, subject); err != nil {
		return nil, err
	}
	// F9: vaults outlive their founder; a vault they alone were in goes.
	vaultBlobs, err := leaveVaults(ctx, tx, org, user, mine)
	if err != nil {
		return nil, err
	}
	linkBlobs, err := column(ctx, tx, `SELECT blob FROM drive_public_links WHERE owner=? AND org_id=? AND blob<>'' AND released=0`, user, org)
	if err != nil {
		return nil, err
	}
	vaultBlobs = append(vaultBlobs, linkBlobs...)
	purged := ""
	if mine != "" {
		if blobs, purged, err = purgeWorkspace(ctx, tx, mine); err != nil {
			return nil, err
		}
	}
	if err := s.recordEndedDevices(ctx, tx, `d.user_id=? AND d.org_id=?`, user, org); err != nil {
		return nil, err
	}
	counts := ""
	for _, st := range []step{
		{"", `DELETE FROM drive_view_copies WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_public_link_segments WHERE session IN (SELECT id FROM drive_public_links WHERE owner=?1 AND org_id=?2)`},
		{"public_links", `DELETE FROM drive_public_links WHERE owner=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_public_link_usage WHERE owner=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_public_strikes WHERE account=?1 AND org_id=?2`},
		// Their sessions in shared workspaces (My files' go with it in purgeWorkspace).
		{"", `DELETE FROM drive_upload_segments WHERE session IN (SELECT id FROM drive_upload_sessions WHERE owner=?1 AND workspace IN (SELECT id FROM drive_workspaces WHERE org_id=?2))`},
		{"", `DELETE FROM drive_upload_sessions WHERE owner=?1 AND workspace IN (SELECT id FROM drive_workspaces WHERE org_id=?2)`},
		{"", `DELETE FROM drive_upload_receipts WHERE owner=?1 AND workspace IN (SELECT id FROM drive_workspaces WHERE org_id=?2)`},
		{"", `DELETE FROM drive_vault_uploads WHERE owner=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_vault_releases WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_vault_usage WHERE user_id=?1 AND org_id=?2`},                                          // their share of the allowance; the org's own row keeps the sum
		{"", `UPDATE drive_vault_recovery SET recovery_copy=NULL,keyring_envelope='' WHERE user_id=?1 AND org_id=?2`}, // dropUnnamedKey below takes the public rest
		{"", `DELETE FROM drive_link_users WHERE user_id=?1`},
		{"", `DELETE FROM drive_link_users WHERE link IN (SELECT id FROM drive_links WHERE created_by=?1)`},
		{"links", `DELETE FROM drive_links WHERE created_by=?1`},
		{"shares", `DELETE FROM drive_shares WHERE principal_kind='user' AND principal_id=?1`},
		{"", `DELETE FROM drive_app_passwords WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_devices WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_device_codes WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_service_tokens WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_peer_tickets WHERE owner=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_peer_picks WHERE owner=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_peer_folders WHERE owner=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_peer_settings WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM drive_peer_guest WHERE user_id=?1 AND org_id=?2`},
		{"", `DELETE FROM group_members WHERE user_id=?1`},
		{"", `DELETE FROM users WHERE id=?1 AND org_id=?2`},
	} {
		args := []any{user}
		if strings.Contains(st.query, "?2") {
			args = append(args, org)
		}
		res, err := tx.ExecContext(ctx, st.query, args...)
		if err != nil {
			return nil, err
		}
		if st.label != "" {
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			counts += fmt.Sprintf(" %s=%d", st.label, n)
		}
	}
	if err := dropUnnamedKey(ctx, tx, org, user); err != nil {
		return nil, err
	}
	var named bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_vault_user_keys WHERE org_id=? AND user_id=?)`, org, user).Scan(&named); err != nil {
		return nil, err
	}
	if named {
		counts += " vault_key=kept"
	}
	blobs = append(blobs, vaultBlobs...)
	// HideErasureBlobs removes these after commit, and dates the erasure once each is gone.
	if _, err := tx.ExecContext(ctx, `UPDATE drive_erasures SET erased_at=?,storage_erasure_due=NULL WHERE subject=? AND org_id=?`, s.now().UnixMilli(), subject, org); err != nil {
		return nil, err
	}
	if err := s.erasedBlobs(ctx, tx, e, blobs); err != nil {
		return nil, err
	}
	return blobs, event(WithOrg(ctx, org), tx, "system", "member.erased", user+purged+counts)
}

// keepsFiles is the principal test of who can take over what an erased member shared: user u has an
// account that is not disabled. Whether their org is served now doesn't matter (erasable).
const keepsFiles = `u.status IN ('active','` + UserPaused + `')`

// heirShares are the share records of ?1's My files that name somebody who can keep the item,
// with their rank. Records are read whether or not they work now: a deactivated owner's shares still
// count, and an heir the app is turned off for is still an heir; links do not (organisation links are
// removed, guest links name nobody). Of somebody still unread nobody knows whether they are (heirWait
// is over).
var heirShares = `(SELECT x.resource_id,u.id AS heir,CASE x.role WHEN 'manager' THEN 3 WHEN 'editor' THEN 2 ELSE 1 END AS strength,u.created_at AS since FROM (
SELECT s.resource_id,s.principal_id AS uid,s.role FROM drive_shares s WHERE s.principal_kind='user' AND s.workspace=(SELECT workspace FROM drive_personal_workspaces WHERE owner=?1)
UNION ALL SELECT s.resource_id,m.user_id,s.role FROM drive_shares s JOIN ` + groupMembers + ` m ON m.group_id=s.principal_id WHERE s.principal_kind='group' AND s.workspace=(SELECT workspace FROM drive_personal_workspaces WHERE owner=?1)) x
JOIN users o ON o.id=?1 JOIN users u ON u.id=x.uid AND u.org_id=o.org_id
WHERE u.id<>?1 AND ` + keepsFiles + ` AND NOT ` + unread("u.id") + `)`

// toHandOn are the items in user's My files that somebody can keep.
func (s *Store) toHandOn(ctx context.Context, q RowsQueryer, user string) ([]string, error) {
	return column(ctx, q, `SELECT DISTINCT h.resource_id FROM `+heirShares+` h WHERE EXISTS(SELECT 1 FROM drive_personal_workspaces p WHERE p.owner=?1
AND (p.workspace=(SELECT workspace FROM drive_folders WHERE id=h.resource_id) OR p.workspace=(SELECT workspace FROM drive_files WHERE id=h.resource_id))) ORDER BY h.resource_id`, user)
}

// handOn moves item, or the topmost folder around it that somebody can keep, whole, to the active member
// its share records name with the strongest role, then the earliest account. It does nothing when item is
// gone from the member's My files, or nobody can keep it any more. A share record can outlive its item.
func (s *Store) handOn(ctx context.Context, tx *sql.Tx, e erasure, item string) error {
	// Only an item that is handed on takes what is in it along. One shared with nobody who could keep
	// it goes, but not with what is shared inside it.
	var root, heir string
	err := tx.QueryRowContext(ctx, `WITH RECURSIVE up(id,n) AS (
SELECT CAST(?2 AS TEXT),0
UNION ALL SELECT COALESCE((SELECT parent FROM drive_folders WHERE id=up.id),(SELECT parent FROM drive_files WHERE id=up.id)),n+1 FROM up WHERE up.id<>'' AND n<10000)
SELECT up.id,h.heir FROM up JOIN `+heirShares+` h ON h.resource_id=up.id
WHERE EXISTS(SELECT 1 FROM drive_folders WHERE id=up.id AND workspace=?3) OR EXISTS(SELECT 1 FROM drive_files WHERE id=up.id AND workspace=?3)
ORDER BY up.n DESC,h.strength DESC,h.since,h.heir LIMIT 1`, e.user, item, e.mine).Scan(&root, &heir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	kind := "file"
	var folders int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_folders WHERE id=?`, root).Scan(&folders); err != nil {
		return err
	}
	if folders > 0 {
		kind = "folder"
	}
	target, err := ensurePersonalIf(ctx, tx, heir, keepsFiles)
	if err != nil {
		return err
	}
	keys, err := s.namesOf(ctx, tx, workspaceOrg("?"), target)
	if err != nil {
		return err
	}
	folder, err := s.handoverFolder(ctx, tx, keys, e.subject, target)
	if err != nil {
		return err
	}
	taken, err := column(ctx, tx, `SELECT name_hmac FROM drive_files WHERE workspace=?1 AND parent=?2 AND trashed=false
UNION SELECT name_hmac FROM drive_folders WHERE workspace=?1 AND parent=?2 AND trashed=false`, target, folder)
	if err != nil {
		return err
	}
	name, mac, err := freeName(ctx, tx, keys, taken, kind, root)
	if err != nil {
		return err
	}
	if err := s.moveSubtree(ctx, tx, e.mine, target, folder, root, kind, heir, name, mac); err != nil {
		return err
	}
	if err := change(ctx, tx, target, "folder", folder); err != nil {
		return err
	}
	return event(WithOrg(ctx, e.org), tx, "system", "member.item_handed_on", e.user+" "+kind+":"+root)
}

// subtreeFolders, with {root} and {ws}, selects the folder {root} (if it is one) in {ws} and
// every folder beneath it, through the parent links; subtreeFiles is the condition on
// drive_files for every file in that subtree, or {root} itself. No statement's size depends on
// the tree's (PostgreSQL binds at most 65,535 parameters).
const (
	subtreeFolders = `WITH RECURSIVE sub(id) AS (SELECT id FROM drive_folders WHERE id={root} AND workspace={ws} UNION SELECT d.id FROM drive_folders d JOIN sub ON d.parent=sub.id WHERE d.workspace={ws}) SELECT id FROM sub`
	subtreeFiles   = `workspace={ws} AND (id={root} OR parent IN (` + subtreeFolders + `))`
	rootName       = `name=CASE WHEN id={root} THEN {name} ELSE name END,name_hmac=CASE WHEN id={root} THEN {mac} ELSE name_hmac END`
	subtreeItems   = `SELECT id FROM drive_files WHERE ` + subtreeFiles + ` UNION SELECT id FROM (` + subtreeFolders + `) folders`
)

// named numbers each {name} in q in order of first use (?1, ?2, …, the same number for a
// repeat) and returns q with the values in that order, so every statement binds exactly the
// parameters it uses.
func named(q string, values map[string]any) (string, []any) {
	var args []any
	index := map[string]int{}
	var b strings.Builder
	for {
		i := strings.IndexByte(q, '{')
		if i < 0 {
			b.WriteString(q)
			return b.String(), args
		}
		j := strings.IndexByte(q[i:], '}') + i
		name := q[i+1 : j]
		n, ok := index[name]
		if !ok {
			args = append(args, values[name])
			n = len(args)
			index[name] = n
		}
		fmt.Fprintf(&b, "%s?%d", q[:i], n)
		q = q[j+1:]
	}
}

// moveSubtree moves root (of kind) and its subtree from workspace into folder of target, root under the
// stored name and its mac, with
// the subtree's shares and link rows, now owned by heir; guest links are revoked, as on any
// move. Every moved item gets a change row in target, so a
// synced client sees the whole tree; the source gets one for root.
func (s *Store) moveSubtree(ctx context.Context, tx *sql.Tx, workspace, target, folder, root, kind, heir, name, mac string) error {
	values := map[string]any{"name": name, "mac": mac, "root": root, "ws": workspace, "target": target, "folder": folder, "heir": heir, "now": time.Now().Unix()}
	// Folders move last: the other statements find the subtree through them in workspace.
	for _, q := range []string{
		`UPDATE drive_links SET revoked=1 WHERE scope='guest' AND workspace={ws} AND resource_id IN (` + subtreeItems + `)`,
		`UPDATE drive_links SET workspace={target},created_by={heir} WHERE workspace={ws} AND resource_id IN (` + subtreeItems + `)`,
		`UPDATE drive_shares SET workspace={target},created_by={heir} WHERE workspace={ws} AND resource_id IN (` + subtreeItems + `)`,
		`UPDATE drive_files SET workspace={target},parent=CASE WHEN id={root} THEN {folder} ELSE parent END,` + rootName + ` WHERE ` + subtreeFiles,
		`UPDATE drive_folders SET workspace={target},parent=CASE WHEN id={root} THEN {folder} ELSE parent END,` + rootName + ` WHERE workspace={ws} AND id IN (` + subtreeFolders + `)`,
	} {
		q, args := named(q, values)
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	if err := change(ctx, tx, workspace, kind, root); err != nil {
		return err
	}
	// Now in target, the same subtree.
	values["ws"] = target
	for _, q := range []string{
		`INSERT INTO drive_changes(workspace,kind,item,created,org_id) SELECT CAST({ws} AS TEXT),'folder',id,CAST({now} AS BIGINT),` + workspaceOrg("{ws}") + ` FROM (` + subtreeFolders + `) folders`,
		`INSERT INTO drive_changes(workspace,kind,item,created,org_id) SELECT CAST({ws} AS TEXT),'file',id,CAST({now} AS BIGINT),` + workspaceOrg("{ws}") + ` FROM drive_files WHERE ` + subtreeFiles,
	} {
		q, args := named(q, values)
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	return nil
}
