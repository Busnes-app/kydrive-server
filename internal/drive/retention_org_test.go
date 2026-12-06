package drive_test

import (
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/google/uuid"
)

// F10: retention, vault retention and the deleted-workspace purge pause for an org that is
// not active and enabled (tenancy D11): its trash, old versions, deleted workspaces and
// trashed vault files survive every worker until the org is active again.
func TestRetentionPausesForInactiveOrg(t *testing.T) {
	t.Parallel()
	for _, change := range []string{`status='suspended'`, `status='deletion_scheduled'`, `enabled=0`} {
		t.Run(change, func(t *testing.T) {
			o := multiTenant(t)
			ctx, d := o.ctx, o.d
			// A trashed file, a trashed folder and an old version in org A's team workspace.
			trashed, err := d.Publish(ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: "old.txt"}, o.blob(t, o.teamA.ID, "old"), 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.SetTrash(ctx, "a1", trashed.ID, trashed.Revision, true); err != nil {
				t.Fatal(err)
			}
			folder, err := d.AddFolder(ctx, "a1", o.teamA.ID, "", "binned")
			if err != nil {
				t.Fatal(err)
			}
			if err := d.SetFolderTrash(ctx, "a1", folder.ID, true); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Publish(ctx, "a1", drive.File{ID: o.fileA.ID, Workspace: o.teamA.ID, Name: o.fileA.Name}, o.blob(t, o.teamA.ID, "plan v2"), o.fileA.Revision); err != nil {
				t.Fatal(err)
			}
			gone, vaultID, vaultFile := uuid.NewString(), uuid.NewString(), uuid.NewString()
			past := time.Now().Add(-48 * time.Hour)
			o.exec(t, `UPDATE drive_workspaces SET keep_versions=1 WHERE id=?`, o.teamA.ID)
			o.exec(t, `INSERT INTO drive_workspaces(id,name,quota,org_id,deleted_at) VALUES(?,'Gone',1048576,'org-a',?)`, gone, past.UTC().Format(time.RFC3339Nano))
			o.exec(t, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES('org-a',?,'retention-log',1,'h',?)`, vaultID, o.teamA.ID)
			o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES('org-a',?,?,'trashed',?,'{}')`, vaultID, vaultFile, past.Unix())

			left := func() (n int) {
				t.Helper()
				for _, q := range []string{
					`SELECT COUNT(*) FROM drive_files WHERE id='` + trashed.ID + `'`,
					`SELECT COUNT(*) FROM drive_folders WHERE id='` + folder.ID + `'`,
					`SELECT COUNT(*) FROM drive_versions WHERE file_id='` + o.fileA.ID + `' AND revision=1`,
					`SELECT COUNT(*) FROM drive_workspaces WHERE id='` + gone + `'`,
					`SELECT COUNT(*) FROM drive_vault_file_states WHERE file_id='` + vaultFile + `' AND state='trashed'`,
				} {
					var c int
					if err := o.db.QueryRow(q).Scan(&c); err != nil {
						t.Fatal(q, err)
					}
					n += c
				}
				return n
			}
			workers := func() {
				t.Helper()
				later := time.Now().Add(365 * 24 * time.Hour)
				if _, err := d.ApplyRetention(ctx, later, 1); err != nil {
					t.Fatal(err)
				}
				if _, err := d.ApplyVaultRetention(ctx, later, 1); err != nil {
					t.Fatal(err)
				}
				if _, err := d.PurgeDeletedWorkspaces(ctx, later, 1); err != nil {
					t.Fatal(err)
				}
			}
			o.exec(t, `UPDATE drive_orgs SET `+change+` WHERE id='org-a'`)
			workers()
			if n := left(); n != 5 {
				t.Fatalf("%s: workers removed %d of 5 items", change, 5-n)
			}
			o.exec(t, `UPDATE drive_orgs SET status='active',enabled=1 WHERE id='org-a'`)
			workers()
			if n := left(); n != 0 {
				t.Fatalf("active again: %d of 5 items survive", n)
			}
		})
	}
}
