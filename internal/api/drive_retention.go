package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

const trashDaysSetting = "drive_trash_days"

// trashDays is the global trash purge age in days: unset is 90, 0 is off.
func (s *Server) trashDays(ctx context.Context) (int, error) {
	v, err := s.store.Settings().GetSetting(ctx, trashDaysSetting)
	if errors.Is(err, store.ErrNotFound) {
		return 90, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(v)
}

func (s *Server) driveTrashRetention(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		var in struct {
			TrashDays *int `json:"trash_days"`
		}
		if decodeDrive(r, &in) != nil || in.TrashDays == nil || *in.TrashDays < 0 || *in.TrashDays > 3650 {
			s.writeError(w, 400, "trash_days must be 0 to 3650")
			return
		}
		if err := s.store.Settings().SetSetting(r.Context(), trashDaysSetting, strconv.Itoa(*in.TrashDays)); err != nil {
			s.driveError(w, err)
			return
		}
		if err := s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: s.driveUser(r).ID, Action: "admin.trash_retention", Resource: "drive", Details: fmt.Sprintf("trash_days=%d", *in.TrashDays)}); err != nil {
			log.Printf("trash retention audit not recorded: %s", qmark.LogText(err))
		}
	}
	days, err := s.trashDays(r.Context())
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]int{"trash_days": days})
}

// changeRetention is how long change rows are kept; an older cursor gets 410 and re-enumerates.
const changeRetention = 90 * 24 * time.Hour

// RunSpoolSweep removes what a crash left in this server's own spool, now and then hourly: every server
// has one, so each runs it, elected or not.
func (s *Server) RunSpoolSweep(ctx context.Context) {
	if s.bucket == nil {
		return
	}
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		if n, err := s.bucket.SweepSpool(time.Now().Add(-drive.WriteFence())); err != nil {
			log.Printf("upload spool sweep: %s", qmark.LogText(err))
		} else if n > 0 {
			log.Printf("upload spool sweep: removed %d files", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// RunRetention applies retention, releases spent public links, sweeps orphaned blobs, expires
// upload sessions and prunes the change log and, when a period is set, the audit records now and then hourly. Blobs are
// removed after their metadata commits; a failed removal leaves an unreferenced file, never a
// dangling version.
func (s *Server) RunRetention(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		days, err := s.trashDays(ctx)
		if err != nil {
			log.Printf("retention: trash purge off, unreadable %s: %s", trashDaysSetting, qmark.LogText(err))
			days = 0
		}
		blobs, err := s.store.Drive().ApplyRetention(ctx, time.Now(), days)
		if err != nil && ctx.Err() == nil {
			log.Printf("retention: %s", qmark.LogText(err))
		}
		if err = drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("retention blob cleanup: %s", qmark.LogText(err))
		}
		blobs, err = s.store.Drive().ApplyVaultRetention(ctx, time.Now(), days)
		if err != nil && ctx.Err() == nil {
			log.Printf("vault retention: %s", qmark.LogText(err))
		}
		if err = drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("vault retention blob cleanup: %s", qmark.LogText(err))
		}
		blobs, err = s.store.Drive().PurgeUnplaced(ctx, time.Now())
		if err != nil && ctx.Err() == nil {
			log.Printf("unplaced file cleanup: %s", qmark.LogText(err))
		}
		if err = drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("unplaced file blob cleanup: %s", qmark.LogText(err))
		}
		// Deleted workspaces wait the drive-wide trash age too; 0 keeps them until restored.
		blobs, err = s.store.Drive().PurgeDeletedWorkspaces(ctx, time.Now(), days)
		if err != nil && ctx.Err() == nil {
			log.Printf("workspace purge: %s", qmark.LogText(err))
		}
		if err = drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("workspace purge blob cleanup: %s", qmark.LogText(err))
		}
		blobs, err = s.store.Drive().PurgePeopleFolders(ctx, time.Now(), days)
		if err != nil && ctx.Err() == nil {
			log.Printf("people folder purge: %s", qmark.LogText(err))
		}
		if err = drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("people folder purge blob cleanup: %s", qmark.LogText(err))
		}
		if err := s.store.Drive().DropGoneKeys(ctx); err != nil && ctx.Err() == nil {
			log.Printf("public vault keys of erased accounts: %s", qmark.LogText(err))
		}
		blobs, err = s.store.Drive().SweepPublicLinks(ctx, s.stagingRoot())
		if err != nil && ctx.Err() == nil {
			log.Printf("public link sweep: %s", qmark.LogText(err))
		}
		if err = drive.RemoveOrgBlobs(s.blobRoot(), blobs); err != nil {
			log.Printf("public link blob cleanup: %s", qmark.LogText(err))
		}
		s.sweepOrphans(ctx)
		// KyPost viewing copies are removed (D10): an upgraded install's leftover copies go.
		if n, err := s.store.Drive().SweepOrphans(ctx, s.viewRoot(), time.Hour); errors.Is(err, drive.ErrFilesHeld) {
			// sweepOrphans said so
		} else if err != nil && ctx.Err() == nil {
			log.Printf("viewing copy sweep: %s", qmark.LogText(err))
		} else if n > 0 {
			log.Printf("viewing copy sweep: removed %d files", n)
		}
		if n, err := s.store.Drive().ExpireUploads(ctx, s.stagingRoot()); err != nil && ctx.Err() == nil {
			log.Printf("upload expiry: %s", qmark.LogText(err))
		} else if n > 0 {
			log.Printf("upload expiry: removed %d sessions", n)
		}
		if err := s.store.Drive().ExpireTickets(ctx); err != nil && ctx.Err() == nil {
			log.Printf("kypost ticket expiry: %s", qmark.LogText(err))
		}
		if err := s.store.Drive().PruneChanges(ctx, time.Now().Add(-changeRetention)); err != nil && ctx.Err() == nil {
			log.Printf("change log prune: %s", qmark.LogText(err))
		}
		if err := s.store.Drive().PruneDevices(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("device prune: %s", qmark.LogText(err))
		}
		if err := s.store.Drive().PruneVaultIntents(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("vault intent prune: %s", qmark.LogText(err))
		}
		if err := s.store.Drive().SweepVaultReleases(ctx); err != nil && ctx.Err() == nil {
			log.Printf("vault release sweep: %s", qmark.LogText(err))
		}
		if keep := s.config.Drive.AuditRetention; keep > 0 {
			if n, err := s.store.Drive().PruneAudit(ctx, time.Now().Add(-keep)); err != nil && ctx.Err() == nil {
				log.Printf("audit prune: %s", qmark.LogText(err))
			} else if n > 0 {
				log.Printf("audit prune: removed %d records", n)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// blobUpgradeRate caps the KYB1 to KYB2 rewrite, in sealed bytes per second.
const blobUpgradeRate = 32 << 20

// RunBlobSealing encrypts blobs written before sealing existed and rewrites KYB1 blobs as
// KYB2, now and then hourly. Each pass first finishes swaps an earlier run committed but did
// not clean up.
func (s *Server) RunBlobSealing(ctx context.Context) {
	local, ok := s.blobRoot().(objects.Local)
	if !ok || s.multi() {
		return
	}
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		n, err := s.store.Drive().SealLegacyBlobs(ctx, local.Root(), s.config.Security.EncryptionKey)
		if err != nil && ctx.Err() == nil {
			log.Printf("blob sealing: %s", qmark.LogText(err))
		}
		if n > 0 {
			log.Printf("blob sealing: sealed %d legacy blobs", n)
		}
		if _, err = s.store.Drive().UpgradeBlobs(ctx, local.Root(), s.config.Security.EncryptionKey, blobUpgradeRate); err != nil && ctx.Err() == nil {
			log.Printf("blob format: %s", qmark.LogText(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// sweepOrphans removes what no row names, or says once a pass that a restore holds it back.
func (s *Server) sweepOrphans(ctx context.Context) {
	started := time.Now()
	n, err := s.store.Drive().SweepOrphans(ctx, s.blobRoot(), drive.OrphanGrace())
	switch {
	case errors.Is(err, drive.ErrFilesHeld):
		log.Printf("ALERT restore: the clean-up of files that the database does not name is %s. Run missing-files, then release-file-clean-up (docs/RESTORE.md, step 7)", qmark.LogText(err))
	case err != nil:
		if ctx.Err() == nil {
			log.Printf("orphan sweep: %s", qmark.LogText(err))
		}
	default:
		if n > 0 {
			log.Printf("orphan sweep: removed %d files", n)
		}
		// Member erasures wait for this: it hides what an in-flight upload left (drive.WriteFence).
		if err := s.store.Drive().RecordOrphanSweep(ctx, started, drive.OrphanGrace()); err != nil && ctx.Err() == nil {
			log.Printf("orphan sweep record: %s", qmark.LogText(err))
		}
	}
}
