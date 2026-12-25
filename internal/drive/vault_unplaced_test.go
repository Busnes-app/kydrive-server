package drive_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// plantUnplaced stores a file's first version in vault, unplaced since the day at, and returns its blob.
func (o *orgs) plantUnplaced(t *testing.T, id, file string, at time.Time) string {
	t.Helper()
	blob := uuid.NewString()
	o.exec(t, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,?,1,?,'d',4,'{}')`, id, file, blob)
	o.exec(t, `INSERT INTO drive_vault_unplaced(org_id,vault_id,file_id,since) VALUES('org-a',?,?,?)`, id, file, at.Unix())
	return blob
}

// A file is asked about once more in the transaction that deletes it: whatever keeps it may have
// happened since the list was read.
func TestUnplacedFileIsAskedAboutAgain(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	now := time.Now()
	id := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", vault.Manager})
	blob := o.plantUnplaced(t, id, "file", now.Add(-31*24*time.Hour))
	purge := func(what string, want ...string) {
		t.Helper()
		got, err := drive.PurgeListedUnplaced(o.ctx, o.d, now, "org-a", id, "file")
		noErr(t, what, err)
		if !slices.Equal(got, want) {
			t.Fatalf("%s: deleted %v, want %v", what, got, want)
		}
	}
	for _, s := range []struct{ what, stop, start string }{
		{"the workspace went to the trash", `UPDATE drive_workspaces SET deleted_at='2026-01-01' WHERE id=?`, `UPDATE drive_workspaces SET deleted_at='' WHERE id=?`},
		{"the members are to be checked after a restore", `UPDATE drive_vaults SET restored=1 WHERE workspace=?`, `UPDATE drive_vaults SET restored=0 WHERE workspace=?`},
		{"the files are to be checked after a restore", `UPDATE drive_vaults SET feed_restored=1 WHERE workspace=?`, `UPDATE drive_vaults SET feed_restored=0 WHERE workspace=?`},
	} {
		o.exec(t, s.stop, o.teamA.ID)
		purge(s.what)
		o.exec(t, s.start, o.teamA.ID)
	}
	// The place counts, also beside a mark that should have gone with it.
	o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement,kind,parent) VALUES('org-a',?,'file','live',0,'{}','file','')`, id)
	purge("it was placed")
	o.exec(t, `DELETE FROM drive_vault_file_states WHERE file_id='file'`)
	o.exec(t, `UPDATE drive_orgs SET report_due=0`)
	purge("nothing keeps it", blob)
	if o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-a' AND report_due=1`) != 1 {
		t.Error("the freed space is not reported")
	}
	purge("it is gone")
}

// Not parallel: it sets the page for every test. However many wait, and whichever fails, the others go.
func TestPurgeUnplacedGoesOn(t *testing.T) {
	drive.SetUnplacedPage(t, 2)
	o := multiTenant(t)
	now := time.Now()
	id := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", vault.Manager})
	held := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", vault.Manager})
	var want []string
	for i := range 7 {
		if blob := o.plantUnplaced(t, id, fmt.Sprint("file-", i), now.Add(-31*24*time.Hour)); i != 1 {
			want = append(want, blob)
		}
		o.plantUnplaced(t, held, fmt.Sprint("file-", i), now.Add(-31*24*time.Hour))
	}
	o.exec(t, `UPDATE drive_vaults SET restored=1 WHERE id=?`, held)
	if testdb.Postgres() {
		o.exec(t, `ALTER TABLE drive_vault_unplaced ADD CONSTRAINT stuck CHECK (file_id<>'file-1' OR purged=0)`)
	} else {
		o.exec(t, `CREATE TRIGGER stuck BEFORE UPDATE ON drive_vault_unplaced WHEN NEW.file_id='file-1' AND NEW.purged>0 BEGIN SELECT RAISE(ABORT,'stuck'); END`)
	}
	blobs, err := o.d.PurgeUnplaced(o.ctx, now)
	if err == nil || !strings.Contains(err.Error(), "file-1") {
		t.Fatalf("the file that fails is not reported: %v", err)
	}
	var got []string
	for _, b := range blobs {
		got = append(got, b.ID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("deleted %v, want %v", got, want)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_vault_unplaced WHERE vault_id=? AND since=?`, held, now.Unix()); n != 7 {
		t.Fatalf("%d of 7 files in the folder being checked have their days anew", n)
	}
}

// VaultPurged gives every purged item, page by page.
func TestVaultPurgedPages(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	id := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", vault.Manager})
	const all = drive.PurgedPage + 3
	var rows []string
	for i := range all {
		rows = append(rows, fmt.Sprintf(`('org-a','%s','item-%05d','purged',0,'{}','file','')`, id, i))
	}
	o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement,kind,parent) VALUES`+strings.Join(rows, ","))
	var got []string
	for more, pages := true, 0; more; pages++ {
		after := ""
		if len(got) > 0 {
			after = got[len(got)-1]
		}
		page, next, err := o.d.VaultPurged(drive.WithOrg(o.ctx, "org-a"), "a1", id, after)
		noErr(t, "purged", err)
		if pages > 1 || next != (pages == 0) {
			t.Fatalf("page %d: %d items, more %v", pages, len(page), next)
		}
		got, more = append(got, page...), next
	}
	if len(got) != all || !slices.IsSorted(got) || len(slices.Compact(got)) != all {
		t.Fatalf("%d items, want %d", len(got), all)
	}
}
