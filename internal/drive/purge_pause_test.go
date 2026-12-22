package drive_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/google/uuid"
)

// polled makes the last successful org poll as old as ago, by database time.
func (o *orgs) polled(t *testing.T, ago time.Duration) {
	t.Helper()
	o.exec(t, `UPDATE server_settings SET value=CAST(unixepoch()+? AS TEXT) WHERE key=?`, int64((drive.OrgsMaxAge-ago)/time.Second), drive.OrgsFreshUntil)
}

// poll is a successful org poll that reports these orgs.
func (o *orgs) poll(t *testing.T, list ...suitedir.Org) {
	t.Helper()
	_, err := o.d.ApplyOrgs(o.ctx, list, 1)
	noErr(t, "org poll", err)
}

// expiring leaves in org-a, for each worker that deletes for good, one thing it is due to
// delete, and deletes org-b in KyIdentity. It returns a run of every one of them and what is
// left of their work.
func expiring(t *testing.T) (o *orgs, workers func(), left func() []string) {
	t.Helper()
	o, _, _, _, _ = eraseFixture(t)
	ctx, d := o.ctx, o.d
	trashed, err := d.Publish(ctx, "a2", drive.File{Workspace: o.teamA.ID, Name: "old.txt"}, o.blob(t, o.teamA.ID, "old"), 0)
	noErr(t, "file", err)
	noErr(t, "trash", d.SetTrash(ctx, "a2", trashed.ID, trashed.Revision, true))
	folder, err := d.AddFolder(ctx, "a2", o.teamA.ID, "", "binned")
	noErr(t, "folder", err)
	noErr(t, "trash the folder", d.SetFolderTrash(ctx, "a2", folder.ID, true))
	_, err = d.Publish(ctx, "a2", drive.File{ID: o.fileA.ID, Workspace: o.teamA.ID, Name: o.fileA.Name}, o.blob(t, o.teamA.ID, "plan v2"), o.fileA.Revision)
	noErr(t, "second version", err)
	gone, vault, vaultFile := uuid.NewString(), uuid.NewString(), uuid.NewString()
	past := time.Now().Add(-48 * time.Hour)
	o.exec(t, `UPDATE drive_workspaces SET keep_versions=1 WHERE id=?`, o.teamA.ID)
	o.exec(t, `INSERT INTO drive_workspaces(id,name,quota,org_id,deleted_at) VALUES(?,'Gone',1048576,'org-a',?)`, gone, past.UTC().Format(time.RFC3339Nano))
	o.exec(t, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES('org-a',?,'pause-log',1,'h',?)`, vault, o.teamA.ID)
	o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES('org-a',?,?,'trashed',?,'{}')`, vault, vaultFile, past.Unix())
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	workers = func() {
		t.Helper()
		later := time.Now().Add(365 * 24 * time.Hour)
		_, err := d.ApplyRetention(ctx, later, 1)
		noErr(t, "retention", err)
		_, err = d.ApplyVaultRetention(ctx, later, 1)
		noErr(t, "vault retention", err)
		_, err = d.PurgeDeletedWorkspaces(ctx, later, 1)
		noErr(t, "deleted workspaces", err)
		_, err = d.PurgeOrgs(ctx)
		noErr(t, "org purge", err)
		_, err = d.EraseMembers(ctx)
		noErr(t, "erasure", err)
	}
	left = func() (kept []string) {
		t.Helper()
		for _, q := range [][2]string{
			{"file", `SELECT COUNT(*) FROM drive_files WHERE id='` + trashed.ID + `'`},
			{"folder", `SELECT COUNT(*) FROM drive_folders WHERE id='` + folder.ID + `'`},
			{"version", `SELECT COUNT(*) FROM drive_versions WHERE file_id='` + o.fileA.ID + `' AND revision=1`},
			{"workspace", `SELECT COUNT(*) FROM drive_workspaces WHERE id='` + gone + `'`},
			{"vault file", `SELECT COUNT(*) FROM drive_vault_file_states WHERE file_id='` + vaultFile + `' AND state='trashed'`},
			{"org", `SELECT COUNT(*) FROM drive_files WHERE id='` + o.fileB.ID + `'`},
			{"member", `SELECT COUNT(*) FROM users WHERE id='a1'`},
		} {
			if o.count(t, q[1]) > 0 {
				kept = append(kept, q[0])
			}
		}
		return kept
	}
	return o, workers, left
}

const everything = "file folder version workspace vault file org member"

// Serving outlasts a KyIdentity outage of a day; deleting for good does not. Past an hour
// without a poll nothing is purged or erased, while reads and uploads go on. The next poll
// starts it again, except in an org that poll reports suspended.
func TestNothingIsPurgedInAnOutage(t *testing.T) {
	t.Parallel()
	active := suitedir.Org{ID: "org-a", Status: suitedir.OrgActive, Enabled: true, Revision: 2}
	suspended := active
	suspended.Status = suitedir.OrgSuspended
	disabled := active
	disabled.Enabled = false
	for _, c := range []struct {
		name string
		org  suitedir.Org
		left string
	}{
		{"active", active, ""},
		{"suspended", suspended, "file folder version workspace vault file member"},
		{"disabled", disabled, "file folder version workspace vault file member"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, workers, left := expiring(t)
			for _, ago := range []time.Duration{61 * time.Minute, 2 * time.Hour, 23 * time.Hour, 25 * time.Hour} {
				o.polled(t, ago)
				workers()
				if got := strings.Join(left(), " "); got != everything {
					t.Fatalf("%s after the last poll: %q left, want %q", ago, got, everything)
				}
				if ago > drive.OrgsMaxAge {
					continue
				}
				if _, err := o.d.File(o.ctx, "a2", o.fileA.ID, 0); err != nil {
					t.Fatalf("%s after the last poll: read: %v", ago, err)
				}
				noErr(t, "upload in the outage", o.put("a2", o.teamA.ID, 10))
			}
			o.poll(t, c.org)
			workers()
			if got := strings.Join(left(), " "); got != c.left {
				t.Fatalf("after the next poll: %q left, want %q", got, c.left)
			}
		})
	}
}

// A poll within the hour is recent enough, so one missed poll delays nothing.
func TestPurgesRunWithinTheHour(t *testing.T) {
	t.Parallel()
	o, workers, left := expiring(t)
	o.polled(t, 59*time.Minute)
	workers()
	if got := left(); len(got) > 0 {
		t.Fatalf("%q left", got)
	}
}

// The database clock set back leaves the last poll's time further ahead than any poll writes.
// How old it is cannot be told, so it counts as stale (a hold, not a refusal) and purges
// nothing, until the next poll writes it again.
func TestOrgPollFromAClockSetBackIsStale(t *testing.T) {
	t.Parallel()
	o, workers, left := expiring(t)
	o.polled(t, -4*time.Minute) // a small step counts
	if _, err := o.d.File(o.ctx, "a2", o.fileA.ID, 0); err != nil {
		t.Fatalf("4 minutes ahead: %v", err)
	}
	for _, ahead := range []time.Duration{6 * time.Minute, 30 * 24 * time.Hour} {
		o.polled(t, -ahead)
		if _, err := o.d.File(o.ctx, "a2", o.fileA.ID, 0); !errors.Is(err, drive.ErrHeld) {
			t.Fatalf("%s ahead: %v, want ErrHeld", ahead, err)
		}
		workers()
		if got := strings.Join(left(), " "); got != everything {
			t.Fatalf("%s ahead: %q left, want %q", ahead, got, everything)
		}
	}
	o.poll(t)
	if _, err := o.d.File(o.ctx, "a2", o.fileA.ID, 0); err != nil {
		t.Fatalf("after the next poll: %v", err)
	}
	workers()
	if got := left(); len(got) > 0 {
		t.Fatalf("after the next poll %q left", got)
	}
}
