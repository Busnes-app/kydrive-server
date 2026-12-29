package drive_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
)

// stagingFiles counts the objects under session in a directory staging tree.
func stagingFiles(t *testing.T, root, session string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(filepath.Join(root, session), func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			n++
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// slowReader hands out its bytes only after wait, as a client still streaming a chunk.
type slowReader struct {
	r    io.Reader
	wait time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	if s.wait > 0 {
		time.Sleep(s.wait)
		s.wait = 0
	}
	return s.r.Read(p)
}

// failingTree fails every removal, as a storage outage does.
type failingTree struct{ objects.Tree }

func (failingTree) RemoveAll(context.Context, string) error {
	return errors.New("s3 remove: InternalError")
}

// deadlineTree records the deadline of the context each segment draft is created with.
type deadlineTree struct {
	objects.Tree
	st *deadlineStore
}

func (t deadlineTree) Sub(name string) objects.Store {
	t.st.Store = t.Tree.Sub(name)
	return t.st
}

// An upload segment is fenced like a blob: an append whose request passes MaxWriteAge while
// its chunk is still streaming is refused and leaves no object, and its publish runs under a
// context that ends by the request's start + MaxWriteAge + PublishLimit, client gone or not.
// A purge pass after the fence then finds nothing current and dates the org.
func TestUploadSegmentsAreFenced(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	root := t.TempDir()
	staging := objects.DirTree(root)
	u, err := o.d.StartUpload(o.ctx, "b1", drive.UploadSession{Workspace: o.teamB.ID, Name: "big.bin", Size: 8}, 1<<20)
	noErr(t, "start", err)

	// Spooling held across MaxWriteAge.
	start := time.Now().Add(-drive.MaxWriteAge + 300*time.Millisecond)
	held := &slowReader{strings.NewReader("abcd"), 600 * time.Millisecond}
	if _, err := o.d.AppendUpload(o.d.FenceWrites(o.ctx, start), staging, "b1", u.ID, 0, 4, held); !errors.Is(err, drive.ErrWriteTooLate) {
		t.Fatal("an append past MaxWriteAge published:", err)
	}
	if n := stagingFiles(t, root, u.ID); n != 0 {
		t.Fatalf("a refused append left %d objects", n)
	}

	// Publishing: bounded by the fence even when the client has gone away.
	fresh := time.Now()
	gone, cancel := context.WithCancel(o.d.FenceWrites(o.ctx, fresh))
	rec := &deadlineStore{}
	if _, err := o.d.AppendUpload(gone, deadlineTree{staging, rec}, "b1", u.ID, 0, 4, &slowReader{strings.NewReader("abcd"), 0}); err != nil {
		t.Fatal("a fresh append:", err)
	}
	cancel()
	if limit := fresh.Add(drive.MaxWriteAge + objects.PublishLimit); !rec.has || rec.deadline.After(limit) {
		t.Fatalf("segment publish deadline %v (set %t), want by %v", rec.deadline, rec.has, limit)
	}

	// A purge, then a pass after its fence: the prefix check sees the staging tree.
	clock := time.Now()
	o.d.SetClock(func() time.Time { return clock })
	o.d.SetObjectStorage(fakeStorage{hide: func(context.Context, string) (bool, error) {
		if err := staging.RemoveAll(o.ctx, u.ID); err != nil {
			return false, err
		}
		return stagingFiles(t, root, u.ID) == 0, nil
	}}, 35*24*time.Hour)
	o.exec(t, `UPDATE drive_orgs SET status='deleted',home_region='e2e-1' WHERE id='org-b'`)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	clock = clock.Add(drive.WriteFence())
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "pass after the fence", err)
	if st, err := o.d.OrgPurgeStatus(o.ctx, "org-b"); err != nil || st.StorageDue == nil {
		t.Fatalf("not dated after the fence: %+v %v", st, err)
	}
}

// A member erasure records every staging subtree of the member (a file upload in a shared
// workspace, one in their My files and a vault upload) and removes the sessions. It is not
// dated while a staging subtree is unconfirmed: not before the fence, not after a failed
// removal; once each is removed and found empty after the fence, it is.
func TestErasureHidesTheMembersStaging(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	root := t.TempDir()
	staging := objects.DirTree(root)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "a1")
	noErr(t, "My files", err)
	var sessions []string
	for _, ws := range []string{o.teamA.ID, mine} {
		u, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: ws, Name: "part.bin", Size: 8}, 1<<20)
		noErr(t, "start", err)
		_, err = o.d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, 4, strings.NewReader("abcd"))
		noErr(t, "append", err)
		sessions = append(sessions, u.ID)
	}
	o.exec(t, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a','vault-1','vault-1',1,'hash')`)
	o.exec(t, `INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,received,expires) VALUES('vault-up','org-a','vault-1','f1',1,'a1','d1','{}',10,4,?)`, time.Now().Add(time.Hour).Unix())
	o.exec(t, `INSERT INTO drive_vault_upload_segments(session,start,path,size) VALUES('vault-up',0,'seg',4)`)
	noErr(t, "vault segment", os.MkdirAll(filepath.Join(root, "vault-up"), 0700))
	noErr(t, "vault segment", os.WriteFile(filepath.Join(root, "vault-up", "seg"), []byte("seal"), 0600))
	sessions = append(sessions, "vault-up")

	// One finished in the shared workspace leaves a receipt that names the member.
	done, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "done.bin"}, 1<<20)
	noErr(t, "start", err)
	_, err = o.d.CompleteUpload(o.ctx, staging, objects.Dir(o.root), "a1", done.ID)
	noErr(t, "complete", err)

	clock := time.Unix(1_800_000_000, 0)
	o.d.SetClock(func() time.Time { return clock })
	o.d.SetObjectStorage(fakeStorage{}, 35*24*time.Hour)
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if n := o.count(t, `SELECT COUNT(*) FROM drive_upload_receipts WHERE owner='a1'`); n != 0 {
		t.Errorf("%d of the member's receipts survived the erasure", n)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_erasure_staging WHERE subject='sub-a1'`); n != 3 {
		t.Fatalf("%d staging subtrees recorded, want 3", n)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_upload_sessions WHERE owner='a1'`)+o.count(t, `SELECT COUNT(*) FROM drive_vault_uploads WHERE owner='a1'`) != 0 {
		t.Fatal("the member's upload sessions survived the erasure")
	}
	due := func() *time.Time {
		t.Helper()
		st, err := o.d.MemberErasureStatus(o.ctx, "sub-a1")
		noErr(t, "status", err)
		return st.StorageDue
	}
	blobs := objects.Dir(o.root)
	fence := clock.Add(drive.WriteFence())

	clock = clock.Add(time.Hour)
	if err := o.d.HideErasureBlobs(o.ctx, blobs, failingTree{staging}); err == nil {
		t.Fatal("a failed staging removal was not reported")
	}
	noErr(t, "hide before the fence", o.d.HideErasureBlobs(o.ctx, blobs, staging))
	for _, id := range sessions {
		if n := stagingFiles(t, root, id); n != 0 {
			t.Fatalf("staging %s not removed before the fence: %d left", id, n)
		}
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_erasure_staging`) != 3 {
		t.Fatal("staging forgotten before the fence")
	}

	clock = fence
	if err := o.d.HideErasureBlobs(o.ctx, blobs, failingTree{staging}); err == nil || o.count(t, `SELECT COUNT(*) FROM drive_erasure_staging`) != 3 {
		t.Fatal("a failed removal after the fence forgot the staging:", err)
	}
	noErr(t, "covering sweep", o.d.RecordOrphanSweep(o.ctx, fence.Add(2*time.Hour), time.Hour))
	if due() != nil {
		t.Fatal("dated while staging is unconfirmed")
	}
	noErr(t, "hide after the fence", o.d.HideErasureBlobs(o.ctx, blobs, staging))
	if o.count(t, `SELECT COUNT(*) FROM drive_erasure_staging`) != 0 || due() == nil {
		t.Fatalf("staging confirmed empty but not dated: %v", due())
	}
}

// A publish whose outcome is unknown holds back the dates in its org until it is hidden, and
// is rechecked after: one that turns current is hidden again, raises the alert and withdraws
// the dates it may affect, which are then given again. A dated purged org whose prefix is
// found not empty is reopened the same way.
func TestUnresolvedWritesHoldAndReopenDates(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	clock := time.Unix(1_800_000_000, 0)
	o.d.SetClock(func() time.Time { return clock })
	current, empty := false, true
	var hidden []string
	o.d.SetObjectStorage(fakeStorage{
		empty: func(context.Context, string) (bool, error) { return empty, nil },
		key: func(_ context.Context, key string) (bool, error) {
			hidden = append(hidden, key)
			was := current
			current = false
			return was, nil
		},
	}, 35*24*time.Hour)
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	erased := clock
	// A publish begun before the erasure (recorded before it was sent), whose process then
	// stopped before it could clear the record: a crash, or a timeout the provider may still
	// commit. Its deadline is within the erasure's fence.
	key := "cells/e2e-1/orgs/org-a/blobs/late"
	deadline := erased.Add(time.Hour)
	noErr(t, "record", o.d.RecordPendingWrite(o.ctx, key, deadline))
	noErr(t, "outside an org", o.d.RecordPendingWrite(o.ctx, "versioning-probe/x", deadline))
	if o.count(t, `SELECT COUNT(*) FROM drive_unresolved_writes`) != 1 {
		t.Fatal("want only the org key recorded")
	}
	// A publish in flight (its deadline not passed) is never hidden under it, and one that
	// completes clears its own record.
	noErr(t, "in flight", o.d.RecordPendingWrite(o.ctx, "cells/e2e-1/orgs/org-a/blobs/live", erased.Add(2*time.Hour)))
	clock = erased.Add(30 * time.Minute) // neither deadline has passed
	noErr(t, "reconcile in flight", o.d.ReconcileWrites(o.ctx))
	for _, k := range hidden {
		if strings.HasSuffix(k, "/live") {
			t.Fatal("a publish still in flight was hidden")
		}
	}
	noErr(t, "complete", o.d.ClearPendingWrite(o.ctx, "cells/e2e-1/orgs/org-a/blobs/live"))
	hidden = nil
	due := func() *time.Time {
		t.Helper()
		st, err := o.d.MemberErasureStatus(o.ctx, "sub-a1")
		noErr(t, "status", err)
		return st.StorageDue
	}
	blobs, staging := objects.Dir(o.root), objects.DirTree(t.TempDir())
	clock = erased.Add(drive.WriteFence())
	noErr(t, "hide", o.d.HideErasureBlobs(o.ctx, blobs, staging))
	noErr(t, "sweep", o.d.RecordOrphanSweep(o.ctx, clock.Add(time.Hour), time.Hour))
	if due() != nil {
		t.Fatal("dated while a publish in its org is unresolved")
	}
	// The same row out of a backup may be a file that was saved: it waits for the operator, and says so.
	o.exec(t, `INSERT INTO server_settings(key,value,updated_at) VALUES('file_clean_up_held','20261225-01',CURRENT_TIMESTAMP)`)
	noErr(t, "reconcile, held", o.d.ReconcileWrites(o.ctx))
	if len(hidden) != 0 || o.count(t, `SELECT COUNT(*) FROM drive_unresolved_writes WHERE hidden=0`) != 1 {
		t.Fatalf("held since a restore, yet hidden: %v", hidden)
	}
	if st, err := o.d.MemberErasureStatus(o.ctx, "sub-a1"); err != nil || !st.Done || st.Held != "20261225-01" {
		t.Fatalf("the status of a held erasure: %+v, %v", st, err)
	}
	o.exec(t, `DELETE FROM server_settings WHERE key='file_clean_up_held'`)
	noErr(t, "reconcile", o.d.ReconcileWrites(o.ctx))
	noErr(t, "date", o.d.RecordOrphanSweep(o.ctx, clock.Add(time.Hour), time.Hour))
	first := due()
	if first == nil || len(hidden) != 1 || hidden[0] != key {
		t.Fatalf("after the reconcile: due %v, hidden %v", first, hidden)
	}
	// A publish that returns after its key was reconciled cannot clear it: it counts as failed.
	if err := o.d.ClearPendingWrite(o.ctx, key); !errors.Is(err, drive.ErrConflict) {
		t.Fatal("cleared a reconciled write:", err)
	}

	// The provider commits it after all.
	alerts := drive.StorageReappeared()
	current = true
	clock = clock.Add(time.Hour)
	noErr(t, "recheck", o.d.ReconcileWrites(o.ctx))
	if due() != nil || drive.StorageReappeared() != alerts+1 || o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='platform.storage_reappeared'`) != 1 {
		t.Fatalf("a reappeared key did not reopen and alert: due %v", due())
	}
	noErr(t, "date again", o.d.RecordOrphanSweep(o.ctx, clock, time.Hour))
	if again := due(); again == nil || !again.After(*first) {
		t.Fatalf("not dated again after the re-hide: %v", again)
	}
	clock = clock.Add(36 * 24 * time.Hour)
	noErr(t, "expire", o.d.ReconcileWrites(o.ctx))
	if o.count(t, `SELECT COUNT(*) FROM drive_unresolved_writes`) != 0 {
		t.Fatal("a record outlived the lifecycle")
	}

	// A dated purged org whose prefix turns out not empty.
	o.exec(t, `UPDATE drive_orgs SET status='deleted',home_region='e2e-1' WHERE id='org-b'`)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	clock = clock.Add(drive.WriteFence())
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "date the org", err)
	orgDue := func() *time.Time {
		st, err := o.d.OrgPurgeStatus(o.ctx, "org-b")
		noErr(t, "org status", err)
		return st.StorageDue
	}
	if orgDue() == nil {
		t.Fatal("org not dated")
	}
	empty = false
	clock = clock.Add(6 * time.Hour)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "recheck", err)
	if orgDue() != nil || drive.StorageReappeared() != alerts+2 {
		t.Fatal("a non-empty dated prefix was not reopened and alerted")
	}
	empty = true
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "re-date", err)
	if orgDue() == nil {
		t.Fatal("org not dated again after the re-hide")
	}
}
