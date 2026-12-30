package drive_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// orgColumns are table's columns that name an org or one of its people.
func orgColumns(t *testing.T, db *sql.DB, table string) (org, people []string) {
	t.Helper()
	for _, name := range columns(t, db, table) {
		switch name {
		case "org_id", "org":
			org = append(org, name)
		case "user_id", "owner", "created_by", "deleted_by", "revoked_by", "removed_by":
			people = append(people, name)
		}
	}
	return org, people
}

// orgLeft is every row org-b still holds: in every table but those KeptAfterOrgPurge, each
// row naming the org or one of its members (b1, b2), and each derived table's rows through
// its parent.
func (o *orgs) orgLeft(t *testing.T, org string) map[string]int {
	t.Helper()
	left := map[string]int{}
	for _, table := range tables(t, o.db) {
		if drive.KeptAfterOrgPurge[table] != "" {
			continue
		}
		cols, people := orgColumns(t, o.db, table)
		for _, c := range cols {
			if n := o.count(t, `SELECT COUNT(*) FROM `+table+` WHERE `+c+`=?`, org); n > 0 {
				left[table] += n
			}
		}
		for _, c := range people {
			if n := o.count(t, `SELECT COUNT(*) FROM `+table+` WHERE `+c+` IN ('b1','b2')`); n > 0 {
				left[table+"."+c] += n
			}
		}
	}
	ws := `(SELECT id FROM drive_workspaces WHERE org_id='` + org + `')`
	files := `(SELECT f.id FROM drive_files f WHERE f.workspace IN ` + ws + `)`
	for table, q := range map[string]string{
		"group_members":             `SELECT COUNT(*) FROM group_members WHERE user_id IN ('b1','b2') OR group_id='group-b'`,
		"sessions":                  `SELECT COUNT(*) FROM sessions WHERE user_id IN ('b1','b2')`,
		"session_ends":              `SELECT COUNT(*) FROM session_ends WHERE user_id IN ('b1','b2')`,
		"drive_personal_workspaces": `SELECT COUNT(*) FROM drive_personal_workspaces WHERE owner IN ('b1','b2')`,
		"drive_files":               `SELECT COUNT(*) FROM drive_files WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
		"drive_folders":             `SELECT COUNT(*) FROM drive_folders WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
		"drive_versions":            `SELECT COUNT(*) FROM drive_versions WHERE file_id NOT IN (SELECT id FROM drive_files) OR file_id IN ` + files,
		"drive_shares":              `SELECT COUNT(*) FROM drive_shares WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
		"drive_links":               `SELECT COUNT(*) FROM drive_links WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
		"drive_grants":              `SELECT COUNT(*) FROM drive_grants WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
		"drive_link_users":          `SELECT COUNT(*) FROM drive_link_users WHERE link NOT IN (SELECT id FROM drive_links)`,
		"drive_editor_sessions":     `SELECT COUNT(*) FROM drive_editor_sessions WHERE file_id NOT IN (SELECT id FROM drive_files)`,
		"drive_upload_sessions":     `SELECT COUNT(*) FROM drive_upload_sessions WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
		"drive_suite_groups":        `SELECT COUNT(*) FROM drive_suite_groups WHERE workspace NOT IN (SELECT id FROM drive_workspaces)`,
	} {
		if n := o.count(t, q); n > 0 {
			left[table] = n
		}
	}
	return left
}

// Every table with an org column is either emptied of the org by its purge (orgRows, its
// key, its workspaces), goes with a row the purge deletes (a foreign key to that table ON
// DELETE CASCADE: SET NULL would leave the row), or is listed in KeptAfterOrgPurge with why.
// A new org table has to choose.
func TestEveryOrgTableIsPurgedOrKept(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	purged := drive.OrgPurgeTables()
	present := map[string]bool{}
	for _, table := range tables(t, o.db) {
		present[table] = true
		if cols, _ := orgColumns(t, o.db, table); len(cols) == 0 || purged[table] {
			continue
		}
		if why := drive.KeptAfterOrgPurge[table]; why != "" {
			continue
		}
		withParent := false
		for parent := range purged {
			withParent = withParent || cascades(t, o.db, table, parent)
		}
		if !withParent {
			t.Errorf("%s holds org rows that an org purge neither deletes (orgRows) nor keeps (KeptAfterOrgPurge)", table)
		}
	}
	for table := range drive.KeptAfterOrgPurge {
		if purged[table] || !present[table] {
			t.Errorf("KeptAfterOrgPurge lists %s, which the purge deletes or which does not exist", table)
		}
	}
}

// A deleted org's purge removes every row it held and returns its blobs; the tombstone and a
// platform event stay, the other org is untouched, and a rerun changes nothing.
func TestOrgPurgeLeavesNothing(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	o.exec(t, `INSERT INTO sessions(token_hash,user_id,expires_at,created_at) VALUES('sess-b','b1',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	o.exec(t, `INSERT INTO session_ends(token_hash,user_id,created_at,reason,ended_at) VALUES('ended-b','b1',CURRENT_TIMESTAMP,'expired',CURRENT_TIMESTAMP)`)
	// Lifetime vault charges in both orgs: the org's and a member's share.
	for _, org := range []string{"org-a", "org-b"} {
		o.exec(t, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'hash')`, org, "vault-"+org, "vault-"+org)
		noErr(t, "charge", drive.ChargeVault(o.ctx, o.d, org, "vault-"+org, org[len(org)-1:]+"1", "transition", 2, 10))
	}
	blobB := o.str(t, `SELECT blob FROM drive_versions WHERE file_id=?`, o.fileB.ID)
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	blobs, err := o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	if !slices.Contains(blobs, drive.OrgBlob{Org: "org-b", ID: blobB}) {
		t.Fatalf("blobs %v miss %s", blobs, blobB)
	}
	if left := o.orgLeft(t, "org-b"); len(left) > 0 {
		t.Fatalf("org-b left %v", left)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-b' AND status='deleted' AND purged=1`) != 1 ||
		o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='platform.org_purged' AND org_id IS NULL`) != 1 {
		t.Fatal("no tombstone or platform event")
	}
	if _, err := o.d.File(o.ctx, "a1", o.fileA.ID, 0); err != nil {
		t.Fatalf("org-a lost a file: %v", err)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_vault_usage WHERE org_id='org-a'`); n != 2 {
		t.Fatalf("org-a has %d vault usage rows, want 2 (org and member)", n)
	}
	blobs, err = o.d.PurgeOrgs(o.ctx)
	if err != nil || len(blobs) > 0 || o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='platform.org_purged'`) != 1 {
		t.Fatalf("a rerun purged again: %v %v", blobs, err)
	}
}

// Rows the removed Euro-Office left (D10) never hold a purge back: one pass removes them.
func TestOrgPurgeRemovesLeftoverEditorRows(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	o.exec(t, `INSERT INTO drive_editor_sessions(id,file_id,revision,user_id,token_hash,expires,revoked,drop_done) VALUES('ed-b',?,1,'b1','h',0,true,false)`, o.fileB.ID)
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	_, err := o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	if left := o.orgLeft(t, "org-b"); len(left) > 0 || o.count(t, `SELECT purged FROM drive_orgs WHERE id='org-b'`) != 1 || o.count(t, `SELECT COUNT(*) FROM drive_editor_sessions`) != 0 {
		t.Fatalf("org-b left %v", left)
	}
}

// A writer racing the purge (another replica, on PostgreSQL) leaves nothing behind: writes
// before the deletion are purged, writes after it are refused.
func TestOrgPurgeRacesAWriter(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	d2 := o.d
	if testdb.Postgres() {
		var err error
		d2, err = drive.OpenMulti(o.ctx, testdb.Open(t, o.cfg), testdb.Key)
		noErr(t, "second replica", err)
	}
	var stop atomic.Bool
	var wrote atomic.Int64
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; !stop.Load(); i++ {
			if _, err := d2.Publish(o.ctx, "b1", drive.File{Workspace: o.teamB.ID, Name: "race-" + time.Now().Format("150405.000000000") + ".txt"}, blob(t, o.root, "racing"), 0); err == nil {
				wrote.Add(1)
			}
		}
	})
	for wrote.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	_, err := o.d.PurgeOrgs(o.ctx)
	stop.Store(true)
	wg.Wait()
	noErr(t, "purge", err)
	_, err = o.d.PurgeOrgs(o.ctx)
	noErr(t, "second purge", err)
	if left := o.orgLeft(t, "org-b"); len(left) > 0 || o.count(t, `SELECT purged FROM drive_orgs WHERE id='org-b'`) != 1 {
		t.Fatalf("org-b left %v after %d racing writes", left, wrote.Load())
	}
}

// eraseFixture makes a1 a KyIdentity member with a My files holding a folder shared with
// group-a as editor and with the older a0 as reader (a file inside), a file shared only with an inactive colleague and a private file,
// and records their erasure.
func eraseFixture(t *testing.T) (o *orgs, shared drive.Folder, inside, private, toGone drive.File) {
	o = poolOrgs(t)
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "a1")
	noErr(t, "My files", err)
	shared, err = o.d.AddFolder(o.ctx, "a1", mine, "", "Project")
	noErr(t, "folder", err)
	inside, err = o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Parent: shared.ID, Name: "plan.txt"}, blob(t, o.root, "plan"), 0)
	noErr(t, "inside", err)
	private, err = o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Name: "diary.txt"}, blob(t, o.root, "diary"), 0)
	noErr(t, "private", err)
	toGone, err = o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Name: "old.txt"}, blob(t, o.root, "old"), 0)
	noErr(t, "to gone", err)
	_, err = o.d.Share(o.ctx, "a1", "folder", shared.ID, "group", o.groupA, "editor")
	noErr(t, "group share", err)
	_, err = o.d.Share(o.ctx, "a1", "file", inside.ID, "user", "a2", "reader")
	noErr(t, "nested share", err)
	o.exec(t, `INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('to-gone',?,'file',?,'user','a-gone','manager','a1','now')`, mine, toGone.ID)
	// a0, the longest-standing member, may only read the folder: a2, its editor, keeps it.
	o.exec(t, `INSERT INTO users(id,username,email,display_name,role,status,sso_provider,created_at,updated_at,org_id) VALUES('a0','a0','a0@local.test','Person a0','user','active','scim','2000-01-01 00:00:00',CURRENT_TIMESTAMP,'org-a')`)
	_, err = o.d.Share(o.ctx, "a1", "folder", shared.ID, "user", "a0", "reader")
	noErr(t, "reader share", err)
	_, _, err = o.d.CreateGuestLink(o.ctx, "a1", "file", inside.ID, time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
	noErr(t, "guest link", err)
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a1','org-a',1)`)
	return o, shared, inside, private, toGone
}

// An heir the app is turned off for keeps what was shared with them: their access did not end.
func TestEraseHandsOnToAPausedHeir(t *testing.T) {
	t.Parallel()
	o, _, _, _, toGone := eraseFixture(t)
	o.exec(t, `UPDATE users SET status=? WHERE id='a-gone'`, drive.UserPaused)
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_files f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE f.id=? AND p.owner='a-gone'`, toGone.ID) != 1 {
		t.Fatal("a file shared with a paused colleague went with its owner")
	}
}

// Delete everything: a topmost shared item goes, with its subtree and shares, to its
// strongest-role active member; the rest goes, and so does the account. Not while the org is
// not active.
func TestEraseHandsSharedItemsOn(t *testing.T) {
	t.Parallel()
	paused := `UPDATE users SET status='paused' WHERE org_id='org-a' AND status='active'`
	for name, stop := range map[string][]string{
		"served":      nil,
		"suspended":   {`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`},
		"KyDrive off": {`UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`, paused},
		"both":        {`UPDATE drive_orgs SET status='suspended',enabled=0 WHERE id='org-a'`, paused},
	} {
		t.Run(name, func(t *testing.T) { eraseHandsSharedItemsOn(t, stop) })
	}
}

// eraseHandsSharedItemsOn erases a1 after stop, and looks once the org is served again.
func eraseHandsSharedItemsOn(t *testing.T, stop []string) {
	t.Parallel()
	o, shared, inside, private, toGone := eraseFixture(t)
	privateBlob := o.str(t, `SELECT blob FROM drive_versions WHERE file_id=?`, private.ID)
	deep, err := o.d.AddFolder(o.ctx, "a1", shared.Workspace, shared.ID, "Deep")
	noErr(t, "nested folder", err)
	deepFile, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: shared.Workspace, Parent: deep.ID, Name: "deep.txt"}, blob(t, o.root, "deep"), 0)
	noErr(t, "nested file", err)
	for why, q := range map[string][2]string{
		"due for deletion": {`UPDATE drive_orgs SET status='deletion_scheduled' WHERE id='org-a'`, `UPDATE drive_orgs SET status='active' WHERE id='org-a'`},
		"held":             {`INSERT INTO server_settings(key,value,updated_at) VALUES('org_unread:org-a','x',CURRENT_TIMESTAMP)`, `DELETE FROM server_settings WHERE key='org_unread:org-a'`},
		"not read lately":  {`UPDATE server_settings SET value='1' WHERE key='orgs_fresh_until'`, `UPDATE server_settings SET value=CAST(unixepoch()+86400 AS TEXT) WHERE key='orgs_fresh_until'`},
	} {
		o.exec(t, q[0])
		_, err = o.d.EraseMembers(o.ctx)
		noErr(t, why, err)
		if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 1 {
			t.Fatalf("erased while the org was %s", why)
		}
		o.exec(t, q[1])
	}
	for _, q := range stop {
		o.exec(t, q)
	}
	blobs, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("the erasure waits for the org")
	}
	o.exec(t, `UPDATE drive_orgs SET status='active',enabled=1 WHERE id='org-a'`)
	o.exec(t, `UPDATE users SET status='active' WHERE status='paused'`)
	if !slices.Contains(blobs, drive.OrgBlob{Org: "org-a", ID: privateBlob}) {
		t.Fatalf("blobs %v miss the private file's", blobs)
	}
	heirs, err := o.d.EnsurePersonalWorkspace(o.ctx, "a2")
	noErr(t, "a2 My files", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_folders f JOIN drive_folders h ON h.id=f.parent WHERE f.id=? AND f.workspace=? AND h.parent=''`, shared.ID, heirs) != 1 ||
		o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=? AND parent=? AND workspace=?`, inside.ID, shared.ID, heirs) != 1 {
		t.Fatal("the shared folder did not move under a handover folder in a2's My files")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND parent=? AND workspace=?`, deep.ID, shared.ID, heirs)+
		o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=? AND parent=? AND workspace=?`, deepFile.ID, deep.ID, heirs) != 2 {
		t.Fatal("a nested folder or its file did not move with the shared folder")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_changes WHERE workspace=? AND item IN (?,?)`, heirs, shared.ID, inside.ID) != 2 {
		t.Fatal("the successor's change feed misses the moved items")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_shares WHERE workspace=? AND created_by='a2' AND resource_id IN (?,?)`, heirs, shared.ID, inside.ID) != 3 {
		t.Fatal("shares did not move with the items")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_links WHERE resource_id=? AND scope='guest' AND revoked=0`, inside.ID) != 0 {
		t.Fatal("a guest link survived the handover")
	}
	if _, err := o.d.File(o.ctx, "a2", inside.ID, 0); err != nil {
		t.Fatalf("a2 cannot read the handed-on file: %v", err)
	}
	for _, f := range []string{private.ID, toGone.ID} {
		if o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=?`, f) != 0 {
			t.Fatal("an unshared file, or one shared only with an inactive member, survived")
		}
	}
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`)+o.count(t, `SELECT COUNT(*) FROM drive_personal_workspaces WHERE owner='a1'`)+
		o.count(t, `SELECT COUNT(*) FROM group_members WHERE user_id='a1'`) != 0 {
		t.Fatal("the account, its My files or its membership survived")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='member.erased' AND org_id='org-a'`) != 1 {
		t.Fatal("no erasure event in the org's log")
	}
	if _, err := o.d.File(o.ctx, "a2", o.fileA.ID, 0); err != nil {
		t.Fatalf("a shared workspace's file went: %v", err)
	}
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "rerun", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='member.erased'`) != 1 {
		t.Fatal("a rerun erased again")
	}
}

// handedOn are the names in user's My files, by path, that erasures handed to them.
func (o *orgs) handedOn(t *testing.T, user string) (folders []string, items map[string][]string) {
	t.Helper()
	ws, err := o.d.EnsurePersonalWorkspace(o.ctx, user)
	noErr(t, "My files", err)
	all, err := o.d.Folders(o.ctx, user, ws, false)
	noErr(t, "folders", err)
	files, err := o.d.Files(o.ctx, user, ws, false)
	noErr(t, "files", err)
	items = map[string][]string{}
	for _, f := range all {
		if f.Parent == "" && strings.HasPrefix(f.Name, "Handover from a removed account ") {
			folders = append(folders, f.Name)
			for _, in := range all {
				if in.Parent == f.ID {
					items[f.Name] = append(items[f.Name], in.Name)
				}
			}
			for _, in := range files {
				if in.Parent == f.ID {
					items[f.Name] = append(items[f.Name], in.Name)
				}
			}
		}
	}
	return folders, items
}

// However many people one successor inherits from on one day, each gets a folder of their own, and
// nobody's erasure waits for a free name.
func TestEraseManyOnOneDay(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	const people = 101
	for i := range people {
		id := fmt.Sprintf("left-%03d", i)
		o.exec(t, `INSERT INTO users(id,username,email,display_name,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES(?,?,?,?,'user','active','kysignon',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'org-a')`, id, id, id+"@local.test", "Person "+id, "sub-"+id)
		mine, err := o.d.EnsurePersonalWorkspace(o.ctx, id)
		noErr(t, "My files", err)
		f, err := o.d.AddFolder(o.ctx, id, mine, "", fmt.Sprintf("Plans %03d", i))
		noErr(t, "folder", err)
		_, err = o.d.Share(o.ctx, id, "folder", f.ID, "user", "a2", "editor")
		noErr(t, "share", err)
		o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES(?,'org-a',?)`, "sub-"+id, i+1)
	}
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if n := o.count(t, `SELECT COUNT(*) FROM users WHERE id LIKE 'left-%'`); n != 0 {
		t.Fatalf("%d of %d accounts are still here", n, people)
	}
	folders, items := o.handedOn(t, "a2")
	var plans []string
	for _, in := range items {
		plans = append(plans, in...)
	}
	slices.Sort(plans)
	if len(folders) != people || len(items) != people || len(slices.Compact(plans)) != people {
		t.Fatalf("%d folders, %d with items, %d items; want %d of each", len(folders), len(items), len(plans), people)
	}
	for _, name := range folders {
		if strings.Contains(name, "left") || !drive.ValidName(name) {
			t.Fatalf("a handover folder is called %q", name)
		}
	}
}

// Items of one name from different folders are handed on together, the later ones numbered.
func TestEraseHandsOnItemsOfOneName(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "a1")
	noErr(t, "My files", err)
	long := strings.Repeat("ä", 125) + ".docx" // 255 bytes: a number has to fit as well
	trashed := 0
	for i := range 4 {
		in, err := o.d.AddFolder(o.ctx, "a1", mine, "", fmt.Sprintf("Year %d", i))
		noErr(t, "folder", err)
		share := func(kind, id string) {
			t.Helper()
			_, err := o.d.Share(o.ctx, "a1", kind, id, "user", "a2", "editor")
			noErr(t, "share", err)
		}
		if i < 2 {
			f, err := o.d.AddFolder(o.ctx, "a1", mine, in.ID, "Reports")
			noErr(t, "Reports", err)
			share("folder", f.ID)
		} else { // a file and a folder may not share a name either
			f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Parent: in.ID, Name: "Reports"}, blob(t, o.root, "r"), 0)
			noErr(t, "Reports", err)
			share("file", f.ID)
		}
		f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Parent: in.ID, Name: long}, blob(t, o.root, "long"), 0)
		noErr(t, "long name", err)
		share("file", f.ID)
		if i == 3 { // one in the trash takes no name
			noErr(t, "trash", o.d.SetTrash(o.ctx, "a1", f.ID, 1, true))
			trashed++
		}
	}
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("the account is still here")
	}
	folders, items := o.handedOn(t, "a2")
	if len(folders) != 1 {
		t.Fatalf("handover folders: %q", folders)
	}
	got := items[folders[0]]
	slices.Sort(got)
	cut := func(n int) string { return strings.Repeat("ä", 123) + fmt.Sprintf(" (%d).docx", n) }
	want := []string{"Project", "Reports", "Reports (2)", "Reports (3)", "Reports (4)", long, cut(2), cut(3)}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("handed on %q\nwant %q", got, want)
	}
}

// With no other active member to keep it, a shared item is deleted with the rest.
func TestEraseWithNoSuccessorDeletesAll(t *testing.T) {
	t.Parallel()
	o, shared, inside, _, _ := eraseFixture(t)
	o.exec(t, `UPDATE users SET status='inactive' WHERE id IN ('a0','a2')`)
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=?`, shared.ID)+o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=?`, inside.ID) != 0 {
		t.Fatal("a shared item nobody active can keep survived")
	}
}

// A folder that nobody can keep goes, but not with what is shared inside it with somebody who can.
func TestEraseHandsOnFromAFolderNobodyKeeps(t *testing.T) {
	t.Parallel()
	o, shared, inside, _, _ := eraseFixture(t)
	o.exec(t, `DELETE FROM drive_shares WHERE resource_id=?`, shared.ID)
	o.exec(t, `INSERT INTO drive_shares(id,workspace,resource_kind,resource_id,principal_kind,principal_id,role,created_by,created) VALUES('gone-folder',?,'folder',?,'user','a-gone','manager','a1','now')`, shared.Workspace, shared.ID)
	beside, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: shared.Workspace, Parent: shared.ID, Name: "notes.txt"}, blob(t, o.root, "notes"), 0)
	noErr(t, "beside", err)
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_files f JOIN drive_personal_workspaces p ON p.workspace=f.workspace WHERE f.id=? AND p.owner='a2'`, inside.ID) != 1 {
		t.Fatal("a file shared with an active colleague went with its folder")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_folders WHERE id=?`, shared.ID)+o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=?`, beside.ID) != 0 {
		t.Fatal("what nobody active can keep survived")
	}
}

func (o *orgs) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := o.db.Exec(q, args...); err != nil {
		t.Fatal(q, err)
	}
}

func (o *orgs) str(t *testing.T, q string, args ...any) string {
	t.Helper()
	var s sql.NullString
	if err := o.db.QueryRow(q, args...).Scan(&s); err != nil {
		t.Fatal(q, err)
	}
	return s.String
}

// A shared folder with more items than PostgreSQL binds parameters (65,535) is handed on whole:
// no statement grows with the tree.
func TestEraseHandsOnAHugeFolder(t *testing.T) {
	t.Parallel()
	o, shared, _, _, _ := eraseFixture(t)
	const n = 70000
	mine := o.str(t, `SELECT workspace FROM drive_folders WHERE id=?`, shared.ID)
	o.exec(t, `WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM k WHERE i<?)
INSERT INTO drive_files(id,workspace,parent,name,revision,name_hmac) SELECT 'bulk-'||i,?,?,'n',1,'h-'||i FROM k`, n, mine, shared.ID)
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	heirs, err := o.d.EnsurePersonalWorkspace(o.ctx, "a2")
	noErr(t, "a2 My files", err)
	if got := o.count(t, `SELECT COUNT(*) FROM drive_files WHERE workspace=? AND id LIKE 'bulk-%'`, heirs); got != n {
		t.Fatalf("%d of %d files handed on", got, n)
	}
	if got := o.count(t, `SELECT COUNT(*) FROM drive_changes WHERE workspace=? AND item LIKE 'bulk-%'`, heirs); got != n {
		t.Fatalf("%d of %d change rows in the successor's feed", got, n)
	}
}

// While PostgreSQL refuses a step, as it can until a long transaction elsewhere ends, erasures and
// purges try it ever more rarely, so they are not through their runs before it ends.
func TestErasuresAndPurgesWaitOutARefusal(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite has one writer")
	}
	o, _, _, _, _ := eraseFixture(t)
	for _, c := range []struct{ step, on string }{
		{"erase", "DELETE ON users"}, {"workspace", "DELETE ON drive_workspaces"}, {"org", "UPDATE OF purged ON drive_orgs"},
	} {
		o.exec(t, `CREATE SEQUENCE runs_`+c.step)
		o.exec(t, `CREATE TABLE ends_`+c.step+`(at TIMESTAMPTZ)`)
		o.exec(t, `CREATE FUNCTION refuse_`+c.step+`() RETURNS trigger LANGUAGE plpgsql AS $t$BEGIN PERFORM nextval('runs_`+c.step+`');
IF clock_timestamp()<(SELECT at FROM ends_`+c.step+`) THEN RAISE EXCEPTION 'x' USING ERRCODE='40001'; END IF; RETURN COALESCE(NEW,OLD); END$t$`)
		o.exec(t, `CREATE TRIGGER refuse_`+c.step+` BEFORE `+c.on+` FOR EACH ROW EXECUTE FUNCTION refuse_`+c.step+`()`)
	}
	refused := func(step string, work func() error) {
		o.exec(t, `ALTER SEQUENCE runs_`+step+` RESTART`)
		o.exec(t, `INSERT INTO ends_`+step+` VALUES(clock_timestamp()+interval '2 s')`)
		noErr(t, step, work())
		// About 20; at the pace of a request it would be 100 and more.
		if n := o.count(t, `SELECT last_value FROM runs_`+step); n < 5 || n > 45 {
			t.Errorf("%s: tried %d times in two seconds", step, n)
		}
		o.exec(t, `DELETE FROM ends_`+step)
	}
	erase := func() error { _, err := o.d.EraseMembers(o.ctx); return err }
	purge := func() error { _, err := o.d.PurgeOrgs(o.ctx); return err }
	refused("erase", erase)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("a1 is still here")
	}
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-a'`)
	refused("workspace", purge)
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-b'`)
	refused("org", purge)
	if o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id IN ('org-a','org-b') AND purged=1`) != 2 {
		t.Fatal("not purged")
	}
}

// One member whose erasure fails does not hold up the next: the error is returned, the next
// erasure is done, and a later pass finishes the first.
func TestFailingErasureDoesNotBlockTheNext(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-b1' WHERE id='b1'`)
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-b1','org-b',2)`)
	if testdb.Postgres() {
		o.exec(t, `CREATE FUNCTION keep_a1() RETURNS trigger LANGUAGE plpgsql AS $t$BEGIN IF OLD.id='a1' THEN RAISE EXCEPTION 'boom'; END IF; RETURN OLD; END$t$`)
		o.exec(t, `CREATE TRIGGER keep_a1 BEFORE DELETE ON users FOR EACH ROW EXECUTE FUNCTION keep_a1()`)
	} else {
		o.exec(t, `CREATE TRIGGER keep_a1 BEFORE DELETE ON users WHEN OLD.id='a1' BEGIN SELECT RAISE(ABORT,'boom'); END`)
	}
	_, err := o.d.EraseMembers(o.ctx)
	if err == nil || !strings.Contains(err.Error(), "a1") {
		t.Fatalf("the failure was not reported: %v", err)
	}
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='b1'`) != 0 || o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 1 {
		t.Fatal("b1 waited behind a1's failure, or a1's failed erasure half-committed")
	}
	o.exec(t, `DROP TRIGGER keep_a1`+map[bool]string{true: ` ON users`}[testdb.Postgres()])
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "retry", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("the next pass did not finish a1")
	}
}

// One org whose purge fails does not hold up the next.
func TestFailingOrgPurgeDoesNotBlockTheNext(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	if testdb.Postgres() {
		o.exec(t, `CREATE FUNCTION keep_a() RETURNS trigger LANGUAGE plpgsql AS $t$BEGIN IF NEW.id='org-a' THEN RAISE EXCEPTION 'boom'; END IF; RETURN NEW; END$t$`)
		o.exec(t, `CREATE TRIGGER keep_a BEFORE UPDATE OF purged ON drive_orgs FOR EACH ROW EXECUTE FUNCTION keep_a()`)
	} else {
		o.exec(t, `CREATE TRIGGER keep_a BEFORE UPDATE OF purged ON drive_orgs WHEN NEW.id='org-a' BEGIN SELECT RAISE(ABORT,'boom'); END`)
	}
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id IN ('org-a','org-b')`)
	_, err := o.d.PurgeOrgs(o.ctx)
	if err == nil || !strings.Contains(err.Error(), "org-a") {
		t.Fatalf("the failure was not reported: %v", err)
	}
	if o.count(t, `SELECT purged FROM drive_orgs WHERE id='org-b'`) != 1 || o.count(t, `SELECT purged FROM drive_orgs WHERE id='org-a'`) != 0 {
		t.Fatal("org-b waited behind org-a's failure")
	}
}

// Object storage never holds an org purge back: when removing the org's objects fails (as
// version deletes do under the hosted bucket policy), the rows, the users and the org key go
// and the org is purged, with no storage estimate claimed. A later pass removes the objects
// and records when the bucket lifecycle takes them out of storage.
func TestOrgPurgeCompletesWhenObjectStorageFails(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	clock := time.Unix(1_800_000_000, 0)
	o.d.SetClock(func() time.Time { return clock })
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	o.d.SetObjectStorage(fakeStorage{hide: func(_ context.Context, org string) (bool, error) {
		if org != "org-b" {
			t.Errorf("purged objects of %s", org)
		}
		calls.Add(1)
		if fail.Load() {
			return false, errors.New("s3 hide: AccessDenied")
		}
		return true, nil
	}}, 35*24*time.Hour)
	o.exec(t, `UPDATE drive_orgs SET status='deleted',home_region='e2e-1' WHERE id='org-b'`)
	if _, err := o.d.OrgPurgeStatus(o.ctx, "org-a"); !errors.Is(err, drive.ErrNotFound) {
		t.Fatal("status of an org not deleted:", err)
	}
	if st, err := o.d.OrgPurgeStatus(o.ctx, "org-b"); err != nil || st.Done || st.StorageDue != nil {
		t.Fatalf("before the purge: %+v %v", st, err)
	}

	_, err := o.d.PurgeOrgs(o.ctx)
	if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("the storage failure was not reported: %v", err)
	}
	if left := o.orgLeft(t, "org-b"); len(left) > 0 {
		t.Fatalf("org-b left %v", left)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_org_keys WHERE org_id='org-b'`) != 0 ||
		o.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-b' AND purged=1 AND storage_erasure_due IS NULL`) != 1 ||
		o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='platform.org_purged'`) != 1 {
		t.Fatal("a storage failure held back the key, the purge or its event")
	}
	if st, err := o.d.OrgPurgeStatus(o.ctx, "org-b"); err != nil || !st.Done || st.StorageDue != nil {
		t.Fatalf("status claims storage it has not removed: %+v %v", st, err)
	}

	fail.Store(false)
	if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
		t.Fatal("retry:", err)
	}
	if st, err := o.d.OrgPurgeStatus(o.ctx, "org-b"); err != nil || st.StorageDue != nil {
		t.Fatalf("dated before the write fence: %+v %v", st, err)
	}
	clock = clock.Add(drive.WriteFence())
	if _, err := o.d.PurgeOrgs(o.ctx); err != nil {
		t.Fatal("after the fence:", err)
	}
	want := clock.Add(35 * 24 * time.Hour)
	if st, err := o.d.OrgPurgeStatus(o.ctx, "org-b"); err != nil || !st.Done || st.StorageDue == nil || !st.StorageDue.Equal(want) {
		t.Fatalf("after the objects were hidden: %+v %v, want due %s", st, err, want)
	}
	n := calls.Load()
	if _, err := o.d.PurgeOrgs(o.ctx); err != nil || calls.Load() != n {
		t.Fatalf("a finished org was purged again: %v, %d calls", err, calls.Load()-n)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='platform.org_purged'`) != 1 {
		t.Fatal("the retry purged rows again")
	}
}

// An upload in flight at an org purge may publish under the org's prefix after the first
// hide. The purge leaves no storage date: every pass hides the prefix again, and only a hide
// that begins after the write fence (no request from before the purge can still publish) and
// finds the prefix empty dates it. Later passes change nothing.
func TestOrgStorageDateWaitsForAHideAfterTheFence(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	clock := time.Unix(1_800_000_000, 0)
	o.d.SetClock(func() time.Time { return clock })
	var mu sync.Mutex
	current := map[string]bool{"blob-1": true, "blob-2": true} // org-b's current objects
	var land []string                                          // publishes that land right after the next hide
	var hides int
	o.d.SetObjectStorage(fakeStorage{hide: func(_ context.Context, org string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		hides++
		clear(current)
		for _, name := range land {
			current[name] = true
		}
		land = nil
		return len(current) == 0, nil
	}}, 35*24*time.Hour)
	due := func() *time.Time {
		t.Helper()
		st, err := o.d.OrgPurgeStatus(o.ctx, "org-b")
		if err != nil || !st.Done {
			t.Fatalf("purge status %+v %v", st, err)
		}
		return st.StorageDue
	}
	landing := func(name string) { mu.Lock(); land = append(land, name); mu.Unlock() }

	o.exec(t, `UPDATE drive_orgs SET status='deleted',home_region='e2e-1' WHERE id='org-b'`)
	purged := clock
	landing("in-flight-1") // crosses the first hide
	_, err := o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	if due() != nil || !current["in-flight-1"] {
		t.Fatalf("after the first hide: due %v, current %v", due(), current)
	}
	// Before the fence a pass hides again but dates nothing, even when the prefix is empty:
	// another request from before the purge may still publish.
	clock = purged.Add(time.Hour)
	noErr(t, "pass before the fence", func() error { _, err := o.d.PurgeOrgs(o.ctx); return err }())
	if due() != nil || len(current) != 0 {
		t.Fatalf("before the fence: due %v, current %v", due(), current)
	}
	landing("in-flight-2")
	clock = purged.Add(drive.WriteFence() - time.Second)
	noErr(t, "pass just before the fence", func() error { _, err := o.d.PurgeOrgs(o.ctx); return err }())
	if due() != nil {
		t.Fatal("dated before the fence")
	}
	// After the fence a hide that still leaves an object current dates nothing.
	clock = purged.Add(drive.WriteFence())
	landing("stuck")
	if _, err := o.d.PurgeOrgs(o.ctx); err == nil || !strings.Contains(err.Error(), "still current") || due() != nil {
		t.Fatal("dated while an object stayed current:", err)
	}
	clock = clock.Add(time.Minute)
	noErr(t, "pass after the fence", func() error { _, err := o.d.PurgeOrgs(o.ctx); return err }())
	want := clock.Add(35 * 24 * time.Hour)
	if d := due(); d == nil || !d.Equal(want) || len(current) != 0 {
		t.Fatalf("after a confirming hide: due %v, want %s; current %v", d, want, current)
	}
	n := hides
	clock = clock.Add(time.Hour)
	noErr(t, "later pass", func() error { _, err := o.d.PurgeOrgs(o.ctx); return err }())
	if hides != n || !due().Equal(want) {
		t.Fatalf("a dated org was hidden again (%d) or redated (%v)", hides-n, due())
	}
}

// refusingStore fails every removal, as a storage outage does.
type refusingStore struct{ objects.Store }

func (refusingStore) Remove(context.Context, ...string) error {
	return errors.New("s3 remove: InternalError")
}

// A member erasure has no storage date until each of its blobs is removed and confirmed no
// longer current after the write fence, and an orphan sweep has covered the fence: not at
// commit, not before the fence (a write can follow the read-back), not after a failed removal,
// not while a late write keeps a blob current. Then it is dated, and later passes change
// nothing. With KY_TEST_S3_*
// set it also runs on a versioned bucket behind the hosted policy, where the late write
// re-creates a blob right after its delete.
func TestErasureStorageDateWaitsForTheHide(t *testing.T) {
	t.Parallel()
	backends := map[string]func(t *testing.T, o *orgs) erasureBackend{
		"files": func(t *testing.T, o *orgs) erasureBackend {
			var on atomic.Bool
			return erasureBackend{lateStore{objects.Dir(o.root), &on, o.root}, on.Store}
		},
	}
	if os.Getenv("KY_TEST_S3_ENDPOINT") != "" {
		backends["s3"] = s3ErasureBackend
	}
	for name, mk := range backends {
		t.Run(name, func(t *testing.T) {
			o, _, _, _, _ := eraseFixture(t)
			clock := time.Unix(1_800_000_000, 0)
			o.d.SetClock(func() time.Time { return clock })
			o.d.SetObjectStorage(fakeStorage{}, 35*24*time.Hour)
			b := mk(t, o)
			_, err := o.d.EraseMembers(o.ctx)
			noErr(t, "erase", err)
			blobs := strs(t, o.db, `SELECT blob FROM drive_erasure_blobs WHERE subject='sub-a1'`)
			due := func() *time.Time {
				t.Helper()
				st, err := o.d.MemberErasureStatus(o.ctx, "sub-a1")
				if err != nil || !st.Done {
					t.Fatalf("erasure status %+v %v", st, err)
				}
				return st.StorageDue
			}
			pending := func() int { return o.count(t, `SELECT COUNT(*) FROM drive_erasure_blobs WHERE subject='sub-a1'`) }
			if due() != nil || len(blobs) == 0 {
				t.Fatalf("at commit: due %v, %d blobs recorded", due(), pending())
			}
			erased := clock
			fence := erased.Add(drive.WriteFence())
			// Before the write fence a pass hides the blobs but confirms none, even though each
			// is gone: a request from before the erasure may still write one, right after a
			// read-back would have found it missing. After the fence no such write can land.
			clock = erased.Add(time.Hour)
			noErr(t, "hide before the fence", o.d.HideErasureBlobs(o.ctx, b.st, objects.DirTree(t.TempDir())))
			for _, blob := range blobs {
				if _, err := b.st.Open(o.ctx, blob); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("blob %s not hidden before the fence: %v", blob, err)
				}
			}
			if due() != nil || pending() != len(blobs) {
				t.Fatalf("before the fence: due %v, %d of %d blobs left", due(), pending(), len(blobs))
			}
			// After the fence: a failed removal, or a blob still current, keeps the records.
			clock = fence
			if err := o.d.HideErasureBlobs(o.ctx, refusingStore{b.st}, objects.DirTree(t.TempDir())); err == nil || due() != nil || pending() != len(blobs) {
				t.Fatal("a failed removal ended the records:", err)
			}
			b.late(true)
			if err := o.d.HideErasureBlobs(o.ctx, b.st, objects.DirTree(t.TempDir())); err == nil || !strings.Contains(err.Error(), "still current") || due() != nil {
				t.Fatal("dated while a late write kept a blob current:", err)
			}
			b.late(false)
			// Every name confirmed: still no date until an orphan sweep covers the fence, for a
			// blob an in-flight upload published under a name nobody recorded.
			noErr(t, "hide", o.d.HideErasureBlobs(o.ctx, b.st, objects.DirTree(t.TempDir())))
			if due() != nil || pending() != 0 {
				t.Fatalf("after the hide: due %v, %d blobs left", due(), pending())
			}
			noErr(t, "sweep short of the fence", o.d.RecordOrphanSweep(o.ctx, fence, time.Hour))
			if due() != nil {
				t.Fatal("dated by a sweep that does not cover the fence")
			}
			clock = fence.Add(90 * time.Minute)
			noErr(t, "covering sweep", o.d.RecordOrphanSweep(o.ctx, fence.Add(time.Hour), time.Hour))
			if want := clock.Add(35 * 24 * time.Hour); due() == nil || !due().Equal(want) {
				t.Fatalf("after a covering sweep: due %v, want %s", due(), want)
			}
			for _, blob := range blobs {
				if _, err := b.st.Open(o.ctx, blob); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("blob %s still current: %v", blob, err)
				}
			}
			first := *due()
			clock = clock.Add(time.Hour)
			noErr(t, "again", o.d.HideErasureBlobs(o.ctx, b.st, objects.DirTree(t.TempDir())))
			noErr(t, "sweep again", o.d.RecordOrphanSweep(o.ctx, clock, time.Hour))
			if !due().Equal(first) {
				t.Fatal("a later pass moved the date")
			}
		})
	}
}

// erasureBackend is a blob store and a switch: while on, each removed blob is written again
// at once.
type erasureBackend struct {
	st   objects.Store
	late func(on bool)
}

// lateStore is a directory store in which, while on, a removed blob is written again at once.
type lateStore struct {
	objects.Store
	on   *atomic.Bool
	root string
}

func (s lateStore) Remove(ctx context.Context, names ...string) error {
	if !s.on.Load() {
		return s.Store.Remove(ctx, names...)
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(s.root, n), []byte("late"), 0600); err != nil {
			return err
		}
	}
	return nil
}

// The write fence holds on a multi-tenant store only: there a blob write in a request older
// than MaxWriteAge is refused before any object is published, and every write's context ends
// by MaxWriteAge plus objects.PublishLimit after its request began, so no request from before
// a purge or an erasure can write after WriteFence. A single-tenant store has no org purge or
// member erasure, so its requests upload for as long as they need, with no deadline added.
func TestBlobWriteFenceIsMultiTenantOnly(t *testing.T) {
	t.Parallel()
	single, _, _ := managerFixture(t)
	for name, d := range map[string]*drive.Store{"multi": poolOrgs(t).d, "single": single} {
		t.Run(name, func(t *testing.T) {
			multi := name == "multi"
			root := t.TempDir()
			start := time.Now().Add(-drive.MaxWriteAge - time.Minute)
			stale := d.FenceWrites(context.Background(), start)
			_, err := drive.WriteBlobContext(stale, objects.Dir(root), drive.Deployment(testKey), strings.NewReader("late"), 1024)
			if multi != errors.Is(err, drive.ErrWriteTooLate) || !multi && err != nil {
				t.Fatalf("a request started %s ago: %v", drive.MaxWriteAge+time.Minute, err)
			}
			if left, _ := os.ReadDir(root); multi && len(left) != 0 {
				t.Fatalf("a refused write left %d files", len(left))
			}
			fresh := time.Now()
			st := &deadlineStore{Store: objects.Dir(root)}
			if _, err := drive.WriteBlobContext(d.FenceWrites(context.Background(), fresh), st, drive.Deployment(testKey), strings.NewReader("now"), 1024); err != nil {
				t.Fatal("a fresh request was refused:", err)
			}
			limit := fresh.Add(drive.MaxWriteAge + objects.PublishLimit)
			if multi && (!st.has || st.deadline.After(limit)) || !multi && st.has {
				t.Fatalf("write deadline %v (set %t), want by %v only when multi-tenant", st.deadline, st.has, limit)
			}
		})
	}
}

// deadlineStore records the deadline of the context a draft is created with.
type deadlineStore struct {
	objects.Store
	deadline time.Time
	has      bool
}

func (s *deadlineStore) Create(ctx context.Context, name string) (objects.Draft, error) {
	s.deadline, s.has = ctx.Deadline()
	return s.Store.Create(ctx, name)
}

// fakeStorage is drive.ObjectStorage over functions; a nil one reports an empty prefix and a
// key that was not current.
type fakeStorage struct {
	hide  func(ctx context.Context, org string) (bool, error)
	empty func(ctx context.Context, org string) (bool, error)
	key   func(ctx context.Context, key string) (bool, error)
}

func (f fakeStorage) HideOrg(ctx context.Context, org string) (bool, error) {
	if f.hide == nil {
		return true, nil
	}
	return f.hide(ctx, org)
}

func (f fakeStorage) OrgEmpty(ctx context.Context, org string) (bool, error) {
	if f.empty == nil {
		return true, nil
	}
	return f.empty(ctx, org)
}

func (f fakeStorage) HideKey(ctx context.Context, key string) (bool, error) {
	if f.key == nil {
		return false, nil
	}
	return f.key(ctx, key)
}

// Every purge pass deletes the vault charges an org purge left behind (one from an earlier
// release, or an older replica's during a rolling deploy) a batch at a time, and only a purged
// org's; and the completion leases and waiters a quiet cell left, only once an hour stale, so
// a worker whose clock runs minutes ahead never deletes another cell's live row.
func TestPurgePassDropsLeftovers(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	o.exec(t, `INSERT INTO drive_orgs(id,status) VALUES('org-c','active')`)
	for _, org := range []string{"org-a", "org-b", "org-c"} {
		o.exec(t, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'hash')`, org, "vault-"+org, "vault-"+org)
		noErr(t, "charge", drive.ChargeVault(o.ctx, o.d, org, "vault-"+org, org[len(org)-1:]+"1", "transition", 2, 10))
	}
	// As an older replica leaves it: org-b purged, its charges still there, more than one batch.
	o.exec(t, `UPDATE drive_orgs SET status='deleted',purged=1 WHERE id='org-b'`)
	var rows []string
	for i := range 2*drive.LeftBatch + 3 {
		rows = append(rows, fmt.Sprintf("('org-b','','member-%04d',1,1)", i))
	}
	o.exec(t, `INSERT INTO drive_vault_usage(org_id,pool,user_id,items,bytes) VALUES `+strings.Join(rows, ","))
	// org-c is deleted and waiting for its purge, which deletes its charges itself.
	o.exec(t, `UPDATE drive_orgs SET status='deleted' WHERE id='org-c'`)
	now := time.Now()
	ms, hour := now.UnixMilli(), time.Hour.Milliseconds()
	o.exec(t, `INSERT INTO drive_completions(session,cell,org,queued,seen,lease) VALUES
('lease-stale','quiet','org-a',1,?,?),('lease-expired','quiet','org-a',1,?,?),('lease-live','quiet','org-a',1,?,?),
('waiter-stale','quiet','org-a',1,?,0),('waiter-gone','quiet','org-a',1,?,0),('waiter-live','quiet','org-a',1,?,0)`,
		ms-2*hour, ms-hour-60_000, ms, ms-1, ms, ms+60_000, ms-hour-60_000, ms-2*60_000, ms)
	o.d.SetClock(func() time.Time { return now.Add(5 * time.Minute) }) // this worker runs ahead
	_, err := o.d.PurgeOrgs(o.ctx)
	noErr(t, "purge", err)
	usage := func(org string) int { return o.count(t, `SELECT COUNT(*) FROM drive_vault_usage WHERE org_id=?`, org) }
	if a, b, c := usage("org-a"), usage("org-b"), usage("org-c"); a != 2 || b != 0 || c != 0 {
		t.Fatalf("vault usage rows: org-a %d (want 2), purged org-b %d (want 0), purged now org-c %d (want 0)", a, b, c)
	}
	if left := strings.Join(strs(t, o.db, `SELECT session FROM drive_completions ORDER BY session`), ","); left != "lease-expired,lease-live,waiter-gone,waiter-live" {
		t.Fatalf("completions left: %s", left)
	}
	_, err = o.d.PurgeOrgs(o.ctx) // nothing left: a rerun changes nothing
	noErr(t, "rerun", err)
	if usage("org-a") != 2 {
		t.Fatal("a rerun deleted a live org's charges")
	}
}
