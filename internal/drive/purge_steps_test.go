package drive_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/google/uuid"
)

// fill puts n files into folder parent of workspace ws, each with two versions and in every third a
// folder of its own.
func (o *orgs) fill(t *testing.T, ws, parent, p string, n int, trashed bool) {
	t.Helper()
	o.exec(t, `WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM k WHERE i<?) INSERT INTO drive_folders(id,workspace,parent,name,name_hmac,trashed,trashed_at,trash_batch)
SELECT ?||'d-'||i,?,?,'n',?||'d-'||i,?,'2020-01-01T00:00:00Z','b' FROM k`, n, p, ws, parent, p, trashed)
	o.exec(t, `WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM k WHERE i<?) INSERT INTO drive_files(id,workspace,parent,name,revision,name_hmac,trashed,trashed_at,trash_batch)
SELECT ?||'f-'||i,?,CASE WHEN i%3=0 THEN ?||'d-'||i ELSE ? END,'n',2,?||'f-'||i,?,'2020-01-01T00:00:00Z','b' FROM k`, n, p, ws, p, parent, p, trashed)
	for r := range 2 {
		o.exec(t, `INSERT INTO drive_versions(file_id,revision,blob,digest,size,created) SELECT id,?,?||id,'d',10,'2020-01-01' FROM drive_files WHERE id LIKE ?`, r+1, fmt.Sprintf("v%d-", r+1), p+"f-%")
	}
}

// What deletes, trashes or hands on files asks the database as often for 30 files as for 3: a round
// trip for each file, inside one transaction, is what holds other people's writes up.
func TestPurgesDoNotAskPerFile(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "the statements are the same, and only its driver can be wrapped")
	statements := func(n int) map[string]int64 {
		got := map[string]int64{}
		on := func(name string, prepare func(o *orgs, mine, shared string), work func(o *orgs, d *drive.Store, shared string) error) {
			o, folder, _, _, _ := eraseFixture(t)
			mine := folder.Workspace
			prepare(o, mine, folder.ID)
			c := counted{o.db.Driver(), o.cfg.DSN + "?_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)", new(atomic.Int64)}
			db := sql.OpenDB(connector{c})
			defer db.Close()
			db.SetMaxOpenConns(1)
			d, err := drive.OpenMulti(o.ctx, db, testdb.Key)
			noErr(t, name, err)
			c.n.Store(0)
			noErr(t, name, work(o, d, folder.ID))
			got[name] = c.n.Load()
		}
		inFolder := func(o *orgs, mine, shared string) { o.fill(t, mine, shared, "x-", n, false) }
		inTrash := func(o *orgs, mine, shared string) {
			inFolder(o, mine, shared)
			noErr(t, "trash", o.d.SetFolderTrash(o.ctx, "a1", shared, true))
		}
		unshared := func(o *orgs, mine, _ string) { o.fill(t, mine, "", "x-", n, false) }
		on("folder to the trash", inFolder, func(o *orgs, d *drive.Store, f string) error { return d.SetFolderTrash(o.ctx, "a1", f, true) })
		on("folder back", inTrash, func(o *orgs, d *drive.Store, f string) error { return d.SetFolderTrash(o.ctx, "a1", f, false) })
		on("folder deleted for good", inTrash, func(o *orgs, d *drive.Store, f string) error {
			blobs, err := d.PurgeFolder(o.ctx, "a1", f)
			if len(blobs) != 2*n+1 {
				t.Errorf("%d files: %d blobs", n, len(blobs))
			}
			return err
		})
		on("erasure, all handed on", inFolder, func(o *orgs, d *drive.Store, _ string) error { _, err := d.EraseMembers(o.ctx); return err })
		on("erasure, nothing shared", unshared, func(o *orgs, d *drive.Store, _ string) error { _, err := d.EraseMembers(o.ctx); return err })
		on("org purge", func(o *orgs, mine, shared string) {
			unshared(o, mine, shared)
			o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-a'`)
		}, func(o *orgs, d *drive.Store, _ string) error { _, err := d.PurgeOrgs(o.ctx); return err })
		on("deleted workspace", func(o *orgs, _, _ string) {
			o.fill(t, o.teamA.ID, "", "x-", n, false)
			o.exec(t, `DELETE FROM drive_suite_groups`)
			o.exec(t, `UPDATE drive_workspaces SET deleted_at='2020-01-01T00:00:00Z' WHERE id=?`, o.teamA.ID)
		}, func(o *orgs, d *drive.Store, _ string) error {
			blobs, err := d.PurgeDeletedWorkspaces(o.ctx, time.Now(), 1)
			if len(blobs) < 2*n {
				t.Errorf("%d files: %d blobs of the workspace", n, len(blobs))
			}
			return err
		})
		vault := func(o *orgs, mine, _ string) {
			v := plantVault(t, o.db, "org-a", mine, [2]string{"a1", "manager"})
			o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,kind,parent,state,at,statement) VALUES('org-a',?,'top','folder','','trashed',1,'{}')`, v)
			for i := range n {
				f := fmt.Sprintf("vf-%d", i)
				o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,kind,parent,state,at,statement) VALUES('org-a',?,?,'file','top','live',1,'{}')`, v, f)
				o.exec(t, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,?,1,?,'d',4,'{}')`, v, f, uuid.NewString())
			}
		}
		on("encrypted folder", vault, func(o *orgs, d *drive.Store, _ string) error {
			blobs, err := d.ApplyVaultRetention(o.ctx, time.Now(), 1)
			if len(blobs) != n || o.count(t, `SELECT COUNT(*) FROM drive_vault_file_states WHERE state='purged'`) != n+1 {
				t.Errorf("%d files: %d blobs of the encrypted folder", n, len(blobs))
			}
			return err
		})
		on("erasure with an encrypted folder", vault, func(o *orgs, d *drive.Store, _ string) error { _, err := d.EraseMembers(o.ctx); return err })
		return got
	}
	few, many := statements(3), statements(30)
	for name, n := range few {
		if n == 0 || many[name] != n {
			t.Errorf("%s: %d statements for 3 files, %d for 30", name, n, many[name])
		}
	}
}

// eraseBatchFiles fills a1's My files with more unshared files than one transaction deletes.
const eraseBatchFiles = drive.EraseBatch + 100

// left describes what an erasure of a1 has done: where each item is, and each blob that must go.
func (o *orgs) left(t *testing.T) string {
	t.Helper()
	return strings.Join(strs(t, o.db, `WITH people AS (SELECT workspace,owner FROM drive_personal_workspaces WHERE owner IN ('a0','a1','a2')) SELECT 'file '||f.id||' '||p.owner||' '||f.trashed FROM drive_files f JOIN people p ON p.workspace=f.workspace
UNION ALL SELECT 'folder '||f.id||' '||p.owner||' '||f.parent FROM drive_folders f JOIN people p ON p.workspace=f.workspace
UNION ALL SELECT 'blob '||blob FROM drive_erasure_blobs UNION ALL SELECT 'staging '||session FROM drive_erasure_staging
UNION ALL SELECT 'user '||id FROM users WHERE org_id='org-a' UNION ALL SELECT 'share '||resource_id||' '||principal_id||' '||created_by FROM drive_shares
UNION ALL SELECT 'change '||p.owner||' '||c.item||' '||COUNT(*) FROM drive_changes c JOIN people p ON p.workspace=c.workspace WHERE c.item NOT IN (SELECT id FROM drive_folders WHERE parent='') GROUP BY p.owner,c.item
UNION ALL SELECT 'vault '||id||' '||COALESCE(workspace,'') FROM drive_vaults ORDER BY 1`), "\n")
}

// charged fails unless org-a is charged exactly for what it holds.
func (o *orgs) charged(t *testing.T, when string) {
	t.Helper()
	got, want := o.num(t, incrementalOrgBytes, "org-a"), o.num(t, bruteForceOrgBytes, "org-a")
	if got != want {
		t.Fatalf("%s: charged %d bytes for %d", when, got, want)
	}
}

// An erasure that stops after any of its transactions leaves whole items, a right charge and every
// blob it freed on record, and the next run ends where an undisturbed one does.
func TestErasureGoesOnAfterAnyStep(t *testing.T) {
	t.Parallel()
	setup := func() (*orgs, func(string) string) {
		o, shared, inside, private, toGone := eraseFixture(t)
		loose, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: shared.Workspace, Name: "plan.txt"}, blob(t, o.root, "loose"), 0)
		noErr(t, "loose", err)
		_, err = o.d.Share(o.ctx, "a1", "file", loose.ID, "user", "a2", "editor")
		noErr(t, "share", err)
		second, err := o.d.AddFolder(o.ctx, "a1", shared.Workspace, "", "For a0")
		noErr(t, "folder", err)
		_, err = o.d.Share(o.ctx, "a1", "folder", second.ID, "user", "a0", "editor")
		noErr(t, "share", err)
		o.fill(t, shared.Workspace, shared.ID, "s-", 6, false)
		o.fill(t, shared.Workspace, "", "p-", eraseBatchFiles, false)
		// IDs differ from one fixture to the next; handover folders are found by their place.
		names := []string{shared.ID, "SHARED", inside.ID, "INSIDE", private.ID, "PRIVATE", toGone.ID, "TOGONE", loose.ID, "LOOSE", second.ID, "SECOND", o.fileA.ID, "TEAM"}
		for _, f := range []drive.File{inside, private, toGone, loose, o.fileA} {
			names = append(names, o.str(t, `SELECT blob FROM drive_versions WHERE file_id=?`, f.ID), "BLOB")
		}
		return o, func(s string) string {
			for i, id := range strs(t, o.db, `SELECT f.id FROM drive_folders f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE p.owner IN ('a0','a2') AND f.parent='' ORDER BY p.owner,f.id`) {
				names = append(names, id, fmt.Sprintf("HANDOVER%d", i))
			}
			lines := strings.Split(strings.NewReplacer(names...).Replace(s), "\n")
			slices.Sort(lines)
			return strings.Join(lines, "\n")
		}
	}
	o, plain := setup()
	steps := 0
	o.d.SetPauseHook(func(string) { steps++ })
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	want := plain(o.left(t))
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 || steps != 6 || strings.Count(want, "blob ") != 2*eraseBatchFiles+2 {
		t.Fatalf("%d steps, %d blobs", steps, strings.Count(want, "blob "))
	}
	for stop := 1; stop <= steps; stop++ {
		o, plain := setup()
		ctx, cancel := context.WithCancel(o.ctx)
		n := 0
		o.d.SetPauseHook(func(string) {
			if n++; n == stop {
				cancel()
			}
		})
		blobs, err := o.d.EraseMembers(ctx)
		if err == nil || o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 1 {
			t.Fatalf("not stopped after %d: %v", stop, err)
		}
		when := fmt.Sprintf("stopped after %d", stop)
		o.charged(t, when)
		// Every item is whole: with its folder, in one place.
		if n := o.count(t, `SELECT COUNT(*) FROM drive_files f JOIN drive_folders d ON d.id=f.parent WHERE d.workspace<>f.workspace`) +
			o.count(t, `SELECT COUNT(*) FROM drive_folders f JOIN drive_folders d ON d.id=f.parent WHERE d.workspace<>f.workspace`); n != 0 {
			t.Fatalf("%s: %d items are torn from their folder", when, n)
		}
		if n := o.count(t, `SELECT COUNT(*) FROM drive_erasure_blobs`); n != len(blobs) || o.count(t, `SELECT COUNT(*) FROM drive_versions v JOIN drive_erasure_blobs b ON b.blob=v.blob`) != 0 {
			t.Fatalf("%s: %d blobs on record, %d returned", when, n, len(blobs))
		}
		cancel()
		o.d.SetPauseHook(nil)
		if stop == steps { // hidden already, and still on record: the write fence starts with the last transaction
			noErr(t, "hide", o.d.HideErasureBlobs(o.ctx, objects.Dir(o.root), objects.DirTree(t.TempDir())))
			if n := o.count(t, `SELECT COUNT(*) FROM drive_erasure_blobs`); n != len(blobs) {
				t.Fatalf("%s: %d of %d blobs on record after the pass", when, n, len(blobs))
			}
		}
		_, err = o.d.EraseMembers(o.ctx)
		noErr(t, "go on", err)
		o.charged(t, when+", gone on")
		if got := plain(o.left(t)); got != want {
			t.Fatalf("%s, it ends elsewhere:\n%s", when, diffLines(want, got))
		}
	}
}

func diffLines(a, b string) string {
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	var out []string
	for _, l := range x {
		if !slices.Contains(y, l) {
			out = append(out, "- "+l)
		}
	}
	for _, l := range y {
		if !slices.Contains(x, l) {
			out = append(out, "+ "+l)
		}
	}
	return strings.Join(out[:min(len(out), 20)], "\n")
}

// Between two transactions of an erasure people go on working. The next one looks again.
func TestErasureLooksAgainAtEachStep(t *testing.T) {
	t.Parallel()
	type env struct {
		o                       *orgs
		shared                  drive.Folder
		first, second, unshared drive.File
	}
	owner := func(e env, table, id string) string {
		t.Helper()
		var who string
		err := e.o.db.QueryRow(`SELECT p.owner FROM `+table+` x JOIN drive_personal_workspaces p ON p.workspace=x.workspace WHERE x.id=?`, id).Scan(&who)
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		noErr(t, "owner", err)
		return who
	}
	handover := func(e env, id string) (folder string) {
		t.Helper()
		return e.o.str(t, `SELECT parent FROM drive_files WHERE id=?`, id)
	}
	// handedOnAlone: the next item is the heir's, in a folder that nobody else has any way into.
	handedOnAlone := func(e env) {
		if owner(e, "drive_files", e.second.ID) != "a2" {
			t.Error("the next item was not handed on")
		}
		if n := e.o.count(t, `SELECT (SELECT COUNT(*) FROM drive_shares WHERE resource_id=?1)+(SELECT COUNT(*) FROM drive_links WHERE resource_id=?1)+(SELECT COUNT(*) FROM drive_peer_folders WHERE folder=?1)`, handover(e, e.second.ID)); n != 0 {
			t.Error("the next item went where others can see it")
		}
	}
	for _, c := range []struct {
		name  string
		after func(e env)
		check func(e env)
	}{
		{"nothing", func(env) {}, func(e env) {
			if owner(e, "drive_files", e.second.ID) != "a2" || owner(e, "drive_files", e.unshared.ID) != "" || handover(e, e.first.ID) != handover(e, e.second.ID) {
				t.Error("not handed on into one folder, or an unshared file is left")
			}
		}},
		{"an item is shared", func(e env) {
			e.o.exec(t, `INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('late',?,'file',?,'user','a0','reader','a2','now')`, e.shared.Workspace, e.unshared.ID)
		}, func(e env) {
			if got := owner(e, "drive_files", e.unshared.ID); got != "a0" {
				t.Errorf("it is %q's", got)
			}
		}},
		{"a share is taken back", func(e env) { e.o.exec(t, `DELETE FROM drive_shares WHERE resource_id=?`, e.second.ID) }, func(e env) {
			if got := owner(e, "drive_files", e.second.ID); got != "" {
				t.Errorf("it is %q's", got)
			}
		}},
		{"an item is trashed", func(e env) { noErr(t, "trash", e.o.d.SetTrash(e.o.ctx, "a1", e.second.ID, 1, true)) }, func(e env) {
			if e.o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=? AND trashed=true`, e.second.ID) != 1 || owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("it did not go on in the trash")
			}
		}},
		{"an item is moved into another", func(e env) {
			_, err := e.o.d.MoveFile(e.o.ctx, "a1", e.second.ID, 1, drive.Location{Workspace: e.shared.Workspace, Parent: e.shared.ID, Name: "moved.txt"})
			noErr(t, "move", err)
		}, func(e env) {
			if handover(e, e.second.ID) != e.shared.ID || owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("it did not go on with its folder")
			}
		}},
		{"the heir is disabled", func(e env) { e.o.exec(t, `UPDATE users SET status='inactive' WHERE id='a2'`) }, func(e env) {
			if a, b := owner(e, "drive_files", e.first.ID), owner(e, "drive_folders", e.shared.ID); a != "a2" || b != "a0" {
				t.Errorf("the first is %q's, the folder %q's", a, b)
			}
		}},
		{"the heir is erased", func(e env) {
			e.o.exec(t, `UPDATE users SET status='inactive',sso_provider='kysignon',sso_subject='sub-a2' WHERE id='a2'`)
			e.o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a2','org-a',2)`)
		}, func(e env) {
			_, err := e.o.d.EraseMembers(e.o.ctx)
			noErr(t, "erase the heir", err)
			if a, b := owner(e, "drive_files", e.first.ID), owner(e, "drive_folders", e.shared.ID); a != "a0" || b != "a0" || e.o.count(t, `SELECT COUNT(*) FROM users WHERE id='a2'`) != 0 {
				t.Errorf("the first is %q's, the folder %q's", a, b)
			}
		}},
		{"the heir throws the folder away", func(e env) {
			noErr(t, "trash", e.o.d.SetFolderTrash(e.o.ctx, "a2", handover(e, e.first.ID), true))
		}, func(e env) {
			if handover(e, e.first.ID) == handover(e, e.second.ID) || e.o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND trashed=false`, handover(e, e.second.ID)) != 1 {
				t.Error("the rest went into the trash too")
			}
		}},
		{"the heir shares the folder", func(e env) {
			_, err := e.o.d.Share(e.o.ctx, "a2", "folder", handover(e, e.first.ID), "user", "a0", "reader")
			noErr(t, "share", err)
		}, func(e env) {
			if handover(e, e.first.ID) == handover(e, e.second.ID) || owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("the next item went where others can see it")
			}
			if n := e.o.count(t, `SELECT (SELECT COUNT(*) FROM drive_shares WHERE resource_id=?1)+(SELECT COUNT(*) FROM drive_folders WHERE id=?1 AND parent<>'')`, handover(e, e.second.ID)); n != 0 {
				t.Error("its own folder is not the heir's alone")
			}
		}},
		{"the heir makes a link to the folder", func(e env) {
			_, _, err := e.o.d.CreateGuestLink(e.o.ctx, "a2", "folder", handover(e, e.first.ID), time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
			noErr(t, "link", err)
		}, func(e env) {
			if handover(e, e.first.ID) == handover(e, e.second.ID) || owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("the next item went where others can see it")
			}
			if n := e.o.count(t, `SELECT (SELECT COUNT(*) FROM drive_shares WHERE resource_id=?1)+(SELECT COUNT(*) FROM drive_folders WHERE id=?1 AND parent<>'')`, handover(e, e.second.ID)); n != 0 {
				t.Error("its own folder is not the heir's alone")
			}
		}},
		{"the heir moves the folder into a shared one", func(e env) {
			ws := e.o.str(t, `SELECT workspace FROM drive_personal_workspaces WHERE owner='a2'`)
			open, err := e.o.d.AddFolder(e.o.ctx, "a2", ws, "", "For everybody")
			noErr(t, "folder", err)
			_, err = e.o.d.Share(e.o.ctx, "a2", "folder", open.ID, "user", "a0", "reader")
			noErr(t, "share", err)
			_, err = e.o.d.MoveFolder(e.o.ctx, "a2", handover(e, e.first.ID), open.ID, "Handover")
			noErr(t, "move", err)
		}, func(e env) {
			if handover(e, e.first.ID) == handover(e, e.second.ID) || owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("the next item went where others can see it")
			}
			if n := e.o.count(t, `SELECT (SELECT COUNT(*) FROM drive_shares WHERE resource_id=?1)+(SELECT COUNT(*) FROM drive_folders WHERE id=?1 AND parent<>'')`, handover(e, e.second.ID)); n != 0 {
				t.Error("its own folder is not the heir's alone")
			}
		}},
		{"the heir's connected app is given the folder", func(e env) {
			e.o.exec(t, `INSERT INTO drive_peer_folders(owner,folder,org_id) VALUES('a2',?,'org-a')`, handover(e, e.first.ID))
		}, func(e env) {
			if handover(e, e.first.ID) == handover(e, e.second.ID) || owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("the next item went where others can see it")
			}
			if n := e.o.count(t, `SELECT (SELECT COUNT(*) FROM drive_shares WHERE resource_id=?1)+(SELECT COUNT(*) FROM drive_folders WHERE id=?1 AND parent<>'')`, handover(e, e.second.ID)); n != 0 {
				t.Error("its own folder is not the heir's alone")
			}
		}},
		{"the heir shares the folder and deletes it for good", func(e env) {
			id := handover(e, e.first.ID)
			_, err := e.o.d.Share(e.o.ctx, "a2", "folder", id, "user", "a0", "reader")
			noErr(t, "share", err)
			noErr(t, "trash", e.o.d.SetFolderTrash(e.o.ctx, "a2", id, true))
			_, err = e.o.d.PurgeFolder(e.o.ctx, "a2", id)
			noErr(t, "delete for good", err)
		}, handedOnAlone},
		{"the heir makes a link to the folder and deletes it for good", func(e env) {
			id := handover(e, e.first.ID)
			_, _, err := e.o.d.CreateGuestLink(e.o.ctx, "a2", "folder", id, time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
			noErr(t, "link", err)
			noErr(t, "trash", e.o.d.SetFolderTrash(e.o.ctx, "a2", id, true))
			_, err = e.o.d.PurgeFolder(e.o.ctx, "a2", id)
			noErr(t, "delete for good", err)
		}, handedOnAlone},
		{"the heir gives a connected app the folder and deletes it for good", func(e env) {
			id := handover(e, e.first.ID)
			e.o.exec(t, `INSERT INTO drive_peer_folders(owner,folder,org_id) VALUES('a2',?,'org-a')`, id)
			noErr(t, "trash", e.o.d.SetFolderTrash(e.o.ctx, "a2", id, true))
			_, err := e.o.d.PurgeFolder(e.o.ctx, "a2", id)
			noErr(t, "delete for good", err)
		}, handedOnAlone},
		{"an item goes and its share stays", func(e env) {
			e.o.exec(t, `DELETE FROM drive_versions WHERE file_id=?`, e.second.ID)
			e.o.exec(t, `DELETE FROM drive_files WHERE id=?`, e.second.ID)
		}, func(e env) {
			if owner(e, "drive_folders", e.shared.ID) != "a2" {
				t.Error("the rest was not handed on")
			}
		}},
		{"the folder around an item goes and its share stays", func(e env) {
			e.o.exec(t, `UPDATE drive_files SET parent='gone' WHERE id=?`, e.second.ID)
			e.o.exec(t, `INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('stays',?,'folder','gone','user','a2','editor','a1','now')`, e.shared.Workspace)
		}, func(e env) {
			if owner(e, "drive_files", e.second.ID) != "a2" {
				t.Error("the item was not handed on")
			}
		}},
		{"the organization is due for deletion", func(e env) { e.o.exec(t, `UPDATE drive_orgs SET status='deletion_scheduled' WHERE id='org-a'`) }, func(e env) {
			if owner(e, "drive_files", e.second.ID) != "a1" || owner(e, "drive_files", e.unshared.ID) != "a1" || e.o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 1 {
				t.Error("it went on")
			}
			e.o.exec(t, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`)
			_, err := e.o.d.EraseMembers(e.o.ctx)
			noErr(t, "go on", err)
			if owner(e, "drive_files", e.second.ID) != "a2" || owner(e, "drive_files", e.unshared.ID) != "" || handover(e, e.first.ID) != handover(e, e.second.ID) {
				t.Error("it did not end as it would have")
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o, shared, inside, private, _ := eraseFixture(t)
			e := env{o: o, shared: shared, unshared: private}
			for i, f := range []*drive.File{&e.first, &e.second} {
				// Items go on in the order of their IDs: these two first and last.
				for n := 0; f.ID == "" || i == 0 && f.ID > min(shared.ID, inside.ID) || i == 1 && f.ID < max(shared.ID, inside.ID); n++ {
					var err error
					*f, err = o.d.Publish(o.ctx, "a1", drive.File{Workspace: shared.Workspace, Name: fmt.Sprintf("%d-%d.txt", i, n)}, blob(t, o.root, "x"), 0)
					noErr(t, "publish", err)
				}
				for who, role := range map[string]string{"a2": "editor", "a0": "reader"} {
					_, err := o.d.Share(o.ctx, "a1", "file", f.ID, "user", who, role)
					noErr(t, "share", err)
				}
			}
			n := 0
			o.d.SetPauseHook(func(string) {
				if n++; n == 1 {
					if owner(e, "drive_files", e.first.ID) != "a2" || owner(e, "drive_files", e.second.ID) != "a1" {
						t.Fatal("the first step is another")
					}
					c.after(e)
				}
			})
			_, err := o.d.EraseMembers(o.ctx)
			noErr(t, "erase", err)
			o.d.SetPauseHook(nil)
			if c.name == "the organization is due for deletion" && n != 1 {
				t.Errorf("%d steps, it tried the others too", n)
			}
			if c.name != "the organization is due for deletion" && o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
				t.Fatal("not erased")
			}
			c.check(e)
			o.charged(t, c.name)
		})
	}
}

// Two servers that erase the same person at the same time do it once, into one folder.
func TestTwoServersEraseTheSamePerson(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only: with SQLite there is one server")
	}
	o, shared, _, _, _ := eraseFixture(t)
	for i := range 6 {
		f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: shared.Workspace, Name: fmt.Sprintf("%d.txt", i)}, blob(t, o.root, "x"), 0)
		noErr(t, "publish", err)
		_, err = o.d.Share(o.ctx, "a1", "file", f.ID, "user", "a2", "editor")
		noErr(t, "share", err)
	}
	o.fill(t, shared.Workspace, "", "p-", eraseBatchFiles, false)
	other, err := drive.OpenMulti(o.ctx, testdb.Open(t, o.cfg), testdb.Key)
	noErr(t, "second server", err)
	done := make(chan error, 2)
	for _, d := range []*drive.Store{o.d, other} {
		go func() { _, err := d.EraseMembers(o.ctx); done <- err }()
	}
	noErr(t, "one server", <-done)
	noErr(t, "the other", <-done)
	if n := o.count(t, `SELECT COUNT(*) FROM drive_folders f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE p.owner='a2' AND f.parent=''`); n != 1 {
		t.Errorf("%d folders for the heir", n)
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM users WHERE id='a1'`:                                         0,
		`SELECT COUNT(*) FROM drive_events WHERE action='member.item_handed_on'`:           7,
		`SELECT COUNT(*) FROM drive_events WHERE action='member.erased'`:                   1,
		`SELECT COUNT(*) FROM drive_erasure_blobs`:                                         2*eraseBatchFiles + 2,
		`SELECT COUNT(*) FROM drive_events WHERE resource LIKE '%handed\_on=%' ESCAPE '\'`: 0,
	} {
		if n := o.count(t, q); n != want {
			t.Errorf("%s: %d, want %d", q, n, want)
		}
	}
	o.charged(t, "erased")
}

// A step that deletes files waits for the organization's quota lock before it changes anything a save
// may wait for. In another order the two could wait for each other.
func TestErasureLocksAsASaveDoes(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	o, _, _, _, _ := eraseFixture(t)
	save, err := o.db.BeginTx(o.ctx, nil)
	noErr(t, "begin", err)
	defer save.Rollback()
	_, err = save.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||'org-a',0))`)
	noErr(t, "lock", err)
	done := make(chan error, 1)
	go func() { _, err := o.d.EraseMembers(o.ctx); done <- err }()
	for until := time.Now().Add(20 * time.Second); o.count(t, `SELECT COUNT(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND classid=(hashtextextended('kydrive quota org '||'org-a',0)>>32 & 4294967295)::oid`) == 0; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("it did not wait: %v", err)
		default:
		}
		if time.Now().After(until) {
			t.Fatal("it does not come to the lock")
		}
	}
	for _, table := range []string{"drive_orgs", "drive_org_usage_buckets"} {
		_, err := save.Exec(`SELECT 1 FROM ` + table + ` FOR UPDATE NOWAIT`)
		noErr(t, table+" while it waits", err)
	}
	save.Rollback()
	noErr(t, "erase", <-done)
}

// onRead calls before when the first byte is read.
type onRead struct {
	io.Reader
	before func()
}

func (r *onRead) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.Reader.Read(p)
}

// The writes of an encrypted folder take the org's quota lock first too: while they wait for it, they
// hold no row that an erasure, which has the lock, comes to later.
func TestEncryptedWritesLockAsAnErasureDoes(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	run := func(what, org string, o *orgs, tables []string, write func(lock func()) error) {
		t.Helper()
		erase, err := o.db.BeginTx(o.ctx, nil)
		noErr(t, "begin", err)
		defer erase.Rollback()
		done := make(chan error, 1)
		locked := make(chan struct{})
		go func() {
			done <- write(func() {
				_, err := erase.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive quota org '||?,0))`, org)
				noErr(t, "lock", err)
				close(locked)
			})
		}()
		<-locked
		for until := time.Now().Add(20 * time.Second); o.count(t, `SELECT COUNT(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND classid=(hashtextextended('kydrive quota org '||?,0)>>32 & 4294967295)::oid`, org) == 0; time.Sleep(20 * time.Millisecond) {
			select {
			case err := <-done:
				t.Fatalf("%s did not wait: %v", what, err)
			default:
			}
			if time.Now().After(until) {
				t.Fatalf("%s does not come to the lock", what)
			}
		}
		for _, table := range tables {
			_, err := erase.Exec(`SELECT 1 FROM ` + table + ` FOR UPDATE NOWAIT`)
			noErr(t, table+" while "+what+" waits", err)
		}
		erase.Rollback()
		noErr(t, what, <-done)
	}
	rows := []string{"drive_vaults", "drive_vault_rooms", "drive_vault_editor_blobs", "drive_orgs", "drive_org_usage_buckets"}

	o := poolOrgs(t)
	room, editorBlob := strings.Repeat("c3", 16), strings.Repeat("a1", 24)
	g, used := historyFixture(t, o, []string{room}, []string{editorBlob})
	grant(t, o.db, g.Org, used+100)
	run("history", g.Org, o, rows, func(lock func()) error {
		lock()
		return o.d.ReserveVaultHistory(o.ctx, g, room, 4, time.Now)
	})
	run("a checkpoint", g.Org, o, rows, func(lock func()) error {
		lock()
		return o.d.WriteVaultCheckpoint(o.ctx, objects.Dir(t.TempDir()), g, editorBlob, 4, strings.NewReader("blob"), time.Now)
	})

	m := multiTenant(t)
	org, user := setupMultiOrgForVaults(t, m.ctx, m.d, m.db, 100, 1<<30)
	vaults, witness := setupTestVaults(t, m.ctx, m.d, org, user, 1)
	rev, body := signTestVaultRevision(t, vaults[0], org, user, uuid.NewString(), 1, []byte("saved"))
	run("a save", org, m, rows, func(lock func()) error {
		return m.d.WriteVaultVersion(m.ctx, objects.Dir(m.root), user, rev, drive.VaultIntent{}, vaults[0].cp, witness, &onRead{bytes.NewReader(body), lock}, time.Now)
	})
}

// A purge of an organization deletes at most eraseBatch files at a time, and goes on where it stopped.
func TestOrgPurgeGoesOnAfterAnyStep(t *testing.T) {
	t.Parallel()
	const files = 2*drive.EraseBatch + 100
	o := poolOrgs(t)
	o.fill(t, o.teamA.ID, "", "x-", files, false)
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-a'`)
	gone := map[string]bool{}
	left := o.count(t, `SELECT COUNT(*) FROM drive_files WHERE workspace=?`, o.teamA.ID)
	for run := 1; ; run++ {
		ctx, cancel := context.WithCancel(o.ctx)
		steps := 0
		o.d.SetPauseHook(func(string) {
			steps++
			now := o.count(t, `SELECT COUNT(*) FROM drive_files WHERE workspace=?`, o.teamA.ID)
			if left-now > drive.EraseBatch {
				t.Errorf("one step deleted %d files", left-now)
			}
			if left != now {
				left = now
				cancel()
			}
		})
		blobs, err := o.d.PurgeOrgs(ctx)
		cancel()
		o.d.SetPauseHook(nil)
		for _, b := range blobs {
			if gone[b.ID] {
				t.Fatalf("%s given up twice", b.ID)
			}
			gone[b.ID] = true
		}
		if o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-a' AND purged=1`) == 1 {
			noErr(t, "purge", err)
			if run < 4 {
				t.Errorf("purged in %d runs", run)
			}
			break
		}
		if err == nil || run == 10 {
			t.Fatalf("run %d of %d steps: %v", run, steps, err)
		}
	}
	if len(gone) < 2*files || left != 0 {
		t.Fatalf("%d blobs given up, %d files left", len(gone), left)
	}
}

// While one organization trashes, restores, deletes and hands on, it reads no other organization's
// folders and files: under SERIALIZABLE whatever is read there could end one of its saves.
func TestPurgesReadOneWorkspace(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	o, shared, _, _, _ := eraseFixture(t)
	// What anybody read stays on record while this transaction, which began before, goes on.
	tx, err := o.db.BeginTx(o.ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	noErr(t, "begin", err)
	defer tx.Rollback()
	var n int
	noErr(t, "snapshot", tx.QueryRow(`SELECT COUNT(*) FROM drive_blob_retire`).Scan(&n))
	o.fill(t, o.teamB.ID, "", "other-", 3000, false)
	o.fill(t, o.teamB.ID, "", "gone-", 3000, true)
	o.exec(t, `INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created)
SELECT 'other-share-'||i,?,'folder','other-folder-'||i,'user','b2','reader','b1','now' FROM generate_series(1,3000) i`, o.teamB.ID)
	cfg := o.cfg
	cfg.DSN += "&enable_seqscan=off" // tables this small are read whole otherwise
	d, err := drive.OpenMulti(o.ctx, testdb.Open(t, cfg), testdb.Key)
	noErr(t, "open", err)
	var head int64
	for _, c := range []struct {
		name string
		run  func() error
	}{
		{"trash", func() error { return d.SetFolderTrash(o.ctx, "a1", shared.ID, true) }},
		{"restore", func() error { return d.SetFolderTrash(o.ctx, "a1", shared.ID, false) }},
		{"trash since", func() error { return d.SetFolderTrashSince(o.ctx, "a1", shared.ID, true, head) }},
		{"purge", func() error { _, err := d.PurgeFolder(o.ctx, "a1", shared.ID); return err }},
		{"erasure", func() error { _, err := d.EraseMembers(o.ctx); return err }},
	} {
		if c.name == "trash since" { // a change since then, elsewhere in the workspace
			head = o.num(t, `SELECT MAX(seq) FROM drive_changes WHERE workspace=?`, shared.Workspace)
			_, err := o.d.AddFolder(o.ctx, "a1", shared.Workspace, "", "Elsewhere")
			noErr(t, "folder", err)
		}
		before := strings.Join(strs(t, o.db, `SELECT DISTINCT virtualtransaction FROM pg_locks WHERE mode='SIReadLock'`), ",")
		noErr(t, c.name, c.run())
		much := strs(t, o.db, `SELECT c.relname||' '||l.locktype||' '||COUNT(DISTINCT (l.page,l.tuple)) FROM pg_locks l JOIN pg_class c ON c.oid=l.relation JOIN pg_namespace n ON n.oid=c.relnamespace
LEFT JOIN pg_index i ON i.indexrelid=c.oid JOIN pg_class o ON o.oid=COALESCE(i.indrelid,c.oid)
WHERE l.mode='SIReadLock' AND n.nspname=current_schema() AND o.relname IN ('drive_folders','drive_files','drive_shares')
AND l.virtualtransaction<>ALL(string_to_array('`+before+`',',')) GROUP BY c.relname,l.locktype HAVING l.locktype='relation' OR COUNT(DISTINCT (l.page,l.tuple))>12 ORDER BY 1`)
		if len(much) > 0 {
			t.Errorf("%s reads others' too: %v", c.name, much)
		}
	}
}

// What is shared after the last files are gone is still handed on.
func TestErasureLooksAgainAtTheEnd(t *testing.T) {
	t.Parallel()
	o, shared, _, private, _ := eraseFixture(t)
	empty, err := o.d.AddFolder(o.ctx, "a1", shared.Workspace, "", "Empty")
	noErr(t, "folder", err)
	done := false
	o.d.SetPauseHook(func(string) {
		if !done && o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=?`, private.ID) == 0 {
			done = true
			o.exec(t, `INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('late',?,'folder',?,'user','a0','reader','a2','now')`, shared.Workspace, empty.ID)
		}
	})
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if !done || o.count(t, `SELECT COUNT(*) FROM drive_folders f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE f.id=? AND p.owner='a0'`, empty.ID) != 1 ||
		o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("the folder was not handed on, or the account is still here")
	}
}

// A folder in the trash with something live in it is not deleted, nor anything in it.
func TestPurgeFolderKeepsLiveItems(t *testing.T) {
	t.Parallel()
	o, shared, inside, _, _ := eraseFixture(t)
	noErr(t, "trash", o.d.SetFolderTrash(o.ctx, "a1", shared.ID, true))
	o.exec(t, `UPDATE drive_files SET trashed=false WHERE id=?`, inside.ID)
	if _, err := o.d.PurgeFolder(o.ctx, "a1", shared.ID); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("purged: %v", err)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_versions WHERE file_id=?`, inside.ID) != 1 {
		t.Fatal("the live file lost its version")
	}
	// Nor with a live folder in it, though that one is empty.
	sub, err := o.d.AddFolder(o.ctx, "a1", shared.Workspace, "", "Sub")
	noErr(t, "folder", err)
	o.exec(t, `UPDATE drive_files SET trashed=true WHERE id=?`, inside.ID)
	o.exec(t, `UPDATE drive_folders SET parent=? WHERE id=?`, shared.ID, sub.ID)
	if _, err := o.d.PurgeFolder(o.ctx, "a1", shared.ID); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("purged with a live folder: %v", err)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id IN (?,?)`, shared.ID, sub.ID) != 2 {
		t.Fatal("a folder is gone")
	}
}

// A purged encrypted folder takes everything under it along, at any depth, and nothing beside it.
func TestEncryptedFolderPurgeTakesItsSubtree(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	v := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", "manager"})
	for _, it := range [][4]string{{"top", "folder", "", "trashed"}, {"sub", "folder", "top", "live"}, {"deep", "file", "sub", "live"}, {"beside", "file", "", "live"}} {
		o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,kind,parent,state,at,statement) VALUES('org-a',?,?,?,?,?,1,'{}')`, v, it[0], it[1], it[2], it[3])
	}
	for _, f := range []string{"deep", "beside"} {
		o.exec(t, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,?,1,?,'d',4,'{}')`, v, f, "blob-"+f)
		o.exec(t, `INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES('org-a',?,?,'h',?,'{}')`, v, f, "bind-"+f)
		o.exec(t, `INSERT INTO drive_vault_rooms(room,binding_id) VALUES(?,?)`, "room-"+f, "bind-"+f)
		o.exec(t, `INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_digest,checkpoint_size) VALUES(?,?,?,'d',1)`, "editor-"+f, "bind-"+f, "check-"+f)
		o.exec(t, `INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires) VALUES(?,'org-a',?,?,2,'a1','dev','{}',4,4102444800)`, "up-"+f, v, f)
	}
	blobs, err := o.d.ApplyVaultRetention(o.ctx, time.Now(), 1)
	noErr(t, "retention", err)
	var gone []string
	for _, b := range blobs {
		gone = append(gone, b.ID)
	}
	slices.Sort(gone)
	if !slices.Equal(gone, []string{"blob-deep", "check-deep"}) {
		t.Errorf("blobs to remove: %q", gone)
	}
	for q, want := range map[string]string{
		`SELECT file_id||' '||state FROM drive_vault_file_states ORDER BY 1`: "beside live,deep purged,sub purged,top purged",
		`SELECT blob FROM drive_vault_versions`:                              "blob-beside",
		`SELECT binding_id FROM drive_vault_bindings`:                        "bind-beside",
		`SELECT room FROM drive_vault_retired_rooms`:                         "room-deep",
		`SELECT id FROM drive_vault_uploads`:                                 "up-beside",
	} {
		if got := strings.Join(strs(t, o.db, q), ","); got != want {
			t.Errorf("%s: %q, want %q", q, got, want)
		}
	}
}

// A folder comes back with what went into the trash with it, and not with what was there before.
func TestFolderRestoreLeavesEarlierTrash(t *testing.T) {
	t.Parallel()
	o, shared, _, _, _ := eraseFixture(t)
	sub, err := o.d.AddFolder(o.ctx, "a1", shared.Workspace, shared.ID, "Sub")
	noErr(t, "folder", err)
	f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: shared.Workspace, Parent: sub.ID, Name: "in.txt"}, blob(t, o.root, "in"), 0)
	noErr(t, "file", err)
	noErr(t, "trash the inner one", o.d.SetFolderTrash(o.ctx, "a1", sub.ID, true))
	noErr(t, "trash", o.d.SetFolderTrash(o.ctx, "a1", shared.ID, true))
	noErr(t, "restore", o.d.SetFolderTrash(o.ctx, "a1", shared.ID, false))
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND trashed=false`, shared.ID) != 1 ||
		o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND trashed=true`, sub.ID)+o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=? AND trashed=true`, f.ID) != 2 {
		t.Fatal("the folder is not back, or what was in the trash before is")
	}
}

// An upload that is just completing owns its bytes: no step of the erasure runs before it is through.
func TestErasureWaitsForACompletingUpload(t *testing.T) {
	t.Parallel()
	o, shared, _, _, _ := eraseFixture(t)
	up, err := o.d.StartUpload(o.ctx, "a2", drive.UploadSession{Workspace: shared.Workspace, Parent: shared.ID, Name: "new.bin", Size: 4}, 1<<20)
	noErr(t, "start", err)
	o.exec(t, `UPDATE drive_upload_sessions SET completing=? WHERE id=?`, time.Now().Unix(), up.ID)
	if _, err := o.d.EraseMembers(o.ctx); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("erased meanwhile: %v", err)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND workspace=?`, shared.ID, shared.Workspace) != 1 {
		t.Fatal("the folder was handed on under the upload")
	}
	o.exec(t, `UPDATE drive_upload_sessions SET completing=0 WHERE id=?`, up.ID)
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("not erased")
	}
}

// The same for an encrypted upload, wherever its folder is.
func TestErasureWaitsForACompletingEncryptedUpload(t *testing.T) {
	t.Parallel()
	o, shared, _, _, _ := eraseFixture(t)
	v := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", "manager"}, [2]string{"a2", "manager"})
	o.exec(t, `INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires,completing) VALUES('up','org-a',?,'f',1,'a1','dev','{}',4,4102444800,?)`, v, time.Now().Unix())
	if _, err := o.d.EraseMembers(o.ctx); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("erased meanwhile: %v", err)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND workspace=?`, shared.ID, shared.Workspace) != 1 {
		t.Fatal("the folder was handed on under the upload")
	}
	o.exec(t, `UPDATE drive_vault_uploads SET completing=0`)
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT (SELECT COUNT(*) FROM users WHERE id='a1')+(SELECT COUNT(*) FROM drive_vault_uploads)`) != 0 {
		t.Fatal("not erased")
	}
}

// An erasure that has no file to delete still has the org's storage reported: what the person had in
// an encrypted folder goes too.
func TestErasureWithoutFilesIsReported(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
	v := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a1", "manager"})
	o.exec(t, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,'f',1,'b','d',4,'{}')`, v)
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a1','org-a',1)`)
	o.exec(t, `UPDATE drive_orgs SET report_due=0 WHERE id='org-a'`)
	if o.count(t, `SELECT COUNT(*) FROM drive_personal_workspaces WHERE owner='a1'`) != 0 {
		t.Fatal("a1 has My files")
	}
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT (SELECT COUNT(*) FROM users WHERE id='a1')+(SELECT COUNT(*) FROM drive_vault_versions)`) != 0 {
		t.Fatal("not erased")
	}
	if o.count(t, `SELECT report_due FROM drive_orgs WHERE id='org-a'`) != 1 {
		t.Fatal("no storage report is due")
	}
	o.charged(t, "erased")
}

// Once the organizations' state is too old to go by, a purge that is under way hides nothing in the
// object storage and ends.
func TestOrgPurgeHidesNothingOnAnOldState(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	o.fill(t, o.teamA.ID, "", "x-", 3, false)
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-a'`)
	var hidden []string
	o.d.SetObjectStorage(fakeStorage{hide: func(_ context.Context, org string) (bool, error) {
		hidden = append(hidden, org)
		return true, nil
	}}, 0)
	o.d.SetPauseHook(func(string) { o.polled(t, 48*time.Hour) })
	_, err := o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	if len(hidden) != 0 || o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-a' AND purged=1`) != 0 {
		t.Fatalf("hid %v, or purged", hidden)
	}
	o.d.SetPauseHook(nil)
	o.polled(t, 0)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge again", err)
	if len(hidden) == 0 || o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-a' AND purged=1`) != 1 {
		t.Fatalf("hid %v, or not purged", hidden)
	}
}

// Blobs that another file still names stay; one that only deleted files share goes once.
func TestPurgeKeepsSharedBlobs(t *testing.T) {
	t.Parallel()
	o, shared, inside, private, _ := eraseFixture(t)
	copies := func(src drive.File, ws, parent, name string) {
		t.Helper()
		_, err := o.d.CopyFile(o.ctx, "a1", src.ID, drive.Location{Workspace: ws, Parent: parent, Name: name})
		noErr(t, "copy", err)
	}
	mine := shared.Workspace
	copies(private, mine, shared.ID, "a")
	copies(inside, mine, shared.ID, "b")
	plan, diary := o.str(t, `SELECT blob FROM drive_versions WHERE file_id=?`, inside.ID), o.str(t, `SELECT blob FROM drive_versions WHERE file_id=?`, private.ID)
	noErr(t, "trash", o.d.SetFolderTrash(o.ctx, "a1", shared.ID, true))
	blobs, err := o.d.PurgeFolder(o.ctx, "a1", shared.ID)
	noErr(t, "purge", err)
	if !slices.Equal(blobs, []string{plan}) || o.count(t, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, diary) != 1 {
		t.Fatalf("blobs %v, want only %s", blobs, plan)
	}
	copies(private, mine, "", "kept by the team")
	o.exec(t, `UPDATE drive_files SET workspace=? WHERE name_hmac=(SELECT name_hmac FROM drive_files WHERE id=?) OR id IN (SELECT file_id FROM drive_versions WHERE blob=? AND file_id<>?)`, o.teamA.ID, "none", diary, private.ID)
	got, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if slices.Contains(got, drive.OrgBlob{Org: "org-a", ID: diary}) || o.count(t, `SELECT COUNT(*) FROM drive_versions WHERE blob=?`, diary) != 1 {
		t.Fatal("a blob that another workspace's file names was given up")
	}
}
