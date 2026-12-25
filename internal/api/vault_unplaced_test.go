package api_test

import (
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// An encrypted file whose upload finished but that no member placed is deleted after 30 days, and
// its ID takes no place and no version again. The days start anew while its organization is stopped,
// its workspace is deleted or a restore is being checked. A placed file, one placed in time, one
// with an open upload and one from before the marks stay.
func TestUnplacedFilesAreCleanedUp(t *testing.T) {
	t.Parallel()
	v := newHostedUploadVault(t)
	db := testdb.Open(t, v.cfg.Database)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	upload := func(file string) string {
		t.Helper()
		v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte(file)))
		return file
	}
	lost, first, placed, open, before := upload(uuid.NewString()), uuid.NewString(), upload(uuid.NewString()), upload(uuid.NewString()), upload(uuid.NewString())
	v.create(vault.FileItem, first, "", "first", 204)
	upload(first)
	exec(`DELETE FROM drive_vault_unplaced WHERE file_id=?`, before) // as from an older release
	next := v.seal([]byte("next"))
	session := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, open, 2, vault.Digest(next), int64(len(next))), 201)

	at, day := time.Now(), 24*time.Hour
	sweep := func(want int) {
		t.Helper()
		blobs, err := v.st.Drive().PurgeUnplaced(t.Context(), at)
		if err != nil || len(blobs) != want {
			t.Fatalf("cleaned up %v, %v; want %d", blobs, err, want)
		}
	}
	at = at.Add(29 * day)
	sweep(0)
	for _, stop := range [][2]string{
		{`UPDATE drive_orgs SET status='suspended'`, `UPDATE drive_orgs SET status='active'`},
		{`UPDATE drive_orgs SET enabled=0`, `UPDATE drive_orgs SET enabled=1`},
		{`UPDATE drive_vaults SET restored=1`, `UPDATE drive_vaults SET restored=0`},
		{`UPDATE drive_vaults SET feed_restored=1`, `UPDATE drive_vaults SET feed_restored=0`},
		{`UPDATE drive_workspaces SET deleted_at='2026-01-01'`, `UPDATE drive_workspaces SET deleted_at=''`},
	} {
		exec(stop[0])
		at = at.Add(5 * day)
		sweep(0)
		exec(stop[1])
		at = at.Add(29 * day)
		sweep(0)
	}
	v.create(vault.FileItem, placed, "", "placed", 204)
	at = at.Add(2 * day)
	// The browser that uploaded it asks for its version before it says that the file is gone.
	version := "/api/vaults/" + v.head.Vault + "/files/" + lost + "/versions/1"
	v.call(v.mgrA, "GET", version, nil, 200)
	sweep(1)
	sweep(0)
	v.call(v.mgrA, "GET", version, nil, 404)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, lost); n != 0 {
		t.Fatal("the lost file stays")
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 4 {
		t.Fatalf("%d versions left, want 4", n)
	}
	// Placing it now would show a file with no content; uploading it anew would hide the loss.
	v.create(vault.FileItem, lost, "", "lost", 409)
	again := v.seal([]byte("again"))
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, lost, 1, vault.Digest(again), int64(len(again))), 409)
	// The open upload was the only thing that kept its file.
	exec(`DELETE FROM drive_vault_uploads WHERE id=?`, session.ID)
	sweep(1)
	v.create(vault.FileItem, before, "", "before", 204)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_unplaced WHERE purged=0`); n != 0 {
		t.Fatalf("%d marks left", n)
	}
}

// The backup may be older than the moment a file was placed, so a restore gives each its days anew,
// also when the database is restored more than 30 days later.
func TestUnplacedFilesKeepTheirDaysAfterARestore(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("lost")))
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vault_unplaced SET since=since-31*86400`); err != nil {
		t.Fatal(err)
	}
	if err := v.st.(*store.SQLStore).ResetAfterRestore(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Even once every folder was checked at once.
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vaults SET restored=0,feed_restored=0`); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct{ days, want int }{{29, 0}, {31, 1}} {
		blobs, err := v.st.Drive().PurgeUnplaced(t.Context(), time.Now().AddDate(0, 0, s.days))
		if err != nil || len(blobs) != s.want {
			t.Fatalf("%d days after the restore: %v, %v; want %d", s.days, blobs, err, s.want)
		}
	}
}
