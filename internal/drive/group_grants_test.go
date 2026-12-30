package drive_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// On a hosted server, membership of a group grants nothing, in any of the places that ask: what is in
// group_members there was left by something that no longer runs.
func TestHostedGroupsGrantNothing(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	mine, err := o.d.EnsurePersonalWorkspace(o.ctx, "a1")
	noErr(t, "My files", err)
	f, err := o.d.AddFolder(o.ctx, "a1", mine, "", "Project")
	noErr(t, "folder", err)
	_, err = o.d.Share(o.ctx, "a1", "folder", f.ID, "group", o.groupA, "editor")
	noErr(t, "share", err)
	in, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: mine, Parent: f.ID, Name: "plan.txt"}, blob(t, o.root, "plan"), 0)
	noErr(t, "file", err)
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a1','org-a',1)`)
	v := plantVault(t, o.db, "org-a", o.teamA.ID, [2]string{"a2", "manager"})
	o.exec(t, `INSERT INTO drive_workspace_vaults(org_id,workspace,vault_id) VALUES('org-a',?,?)`, o.teamA.ID, v)

	// a2's own My files, encrypted and granted to the group: a2 has access without the group, and a paused
	// colleague in the encrypted folder is listed only through it.
	own, err := o.d.EnsurePersonalWorkspace(o.ctx, "a2")
	noErr(t, "My files", err)
	o.exec(t, `UPDATE users SET status=? WHERE id='a-gone'`, drive.UserPaused)
	o.exec(t, `INSERT INTO group_members(group_id,user_id) VALUES(?,'a-gone') ON CONFLICT DO NOTHING`, o.groupA)
	o.exec(t, `INSERT INTO drive_grants(workspace,group_id,role) VALUES(?,?,'editor')`, own, o.groupA)
	alone := plantVault(t, o.db, "org-a", own, [2]string{"a-gone", "editor"}, [2]string{"a2", "manager"})
	o.exec(t, `INSERT INTO drive_workspace_vaults(org_id,workspace,vault_id) VALUES('org-a',?,?)`, own, alone)
	members := func() (names string) {
		t.Helper()
		_, people, _, _, err := o.d.VaultWorkspaceMembers(o.ctx, "a2", alone)
		noErr(t, "members", err)
		for _, m := range people {
			names += m.User + " " + m.Role + ","
		}
		return names
	}

	reach := func() (got []string) {
		t.Helper()
		if _, err := o.d.File(o.ctx, "a2", o.fileA.ID, 1); err == nil {
			got = append(got, "workspace")
		}
		if _, err := o.d.File(o.ctx, "a2", in.ID, 1); err == nil {
			got = append(got, "shared folder")
		}
		items, err := o.d.SharedWithMe(o.ctx, "a2")
		noErr(t, "shared with me", err)
		if len(items) > 0 {
			got = append(got, "shared with me")
		}
		if _, people, _, _, err := o.d.VaultWorkspaceMembers(o.ctx, "a2", v); err == nil && len(people) > 0 {
			got = append(got, "encrypted folder")
		}
		return got
	}
	if got := strings.Join(reach(), ", "); got != "workspace, shared folder, shared with me, encrypted folder" {
		t.Fatalf("with groups a2 reaches %s", got)
	}
	if got := members(); !strings.Contains(got, "a-gone editor,") || !strings.Contains(got, "a2 manager,") {
		t.Fatalf("with groups the members are %s", got)
	}
	// A server's own query has no switch: the row that lets tests use groups changes nothing in it.
	if o.count(t, `SELECT COUNT(*) FROM group_members`) == 0 || o.count(t, `SELECT COUNT(*) FROM `+drive.GrantingMembers()+` m`) != 0 {
		t.Fatal("a hosted server counts memberships")
	}
	o.exec(t, `DELETE FROM server_settings WHERE key='test_groups'`)
	if got := reach(); got != nil {
		t.Fatalf("without them a2 reaches %q", got)
	}
	if got := members(); got != "a2 manager," {
		t.Fatalf("without them the members are %s", got)
	}
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`)+o.count(t, `SELECT COUNT(*) FROM drive_files WHERE id=?`, in.ID) != 0 {
		t.Fatal("a file went to somebody for being in a group")
	}
}

// groupMembersElsewhere are the declarations that may name group_members besides groupMembers, none of which
// grants anything through it.
var groupMembersElsewhere = map[string]string{
	"drive.ForgetGroups":                  "deletes them after a restore",
	"drive.Store.reconcileSuiteFeedGroup": "keeps them as KyIdentity says",
	"drive.Store.reconcileSuiteGroup":     "leaves the paused in it",
	"drive.setSuiteMembers":               "keeps them as KyIdentity says",
	"store.groupStore.ReplaceGroup":       "SCIM, which a hosted server refuses",
	"store.groupStore.AddGroupMember":     "SCIM",
	"store.groupStore.RemoveGroupMember":  "SCIM",
	"store.groupStore.getMembers":         "SCIM lists them",
	"store.groupStore.GetUserGroups":      "a list no route uses",
	"store.migrationTables":               "the copy to PostgreSQL",
	"drive.tenancySchema":                 "triggers keep both sides in one org",
	"drive.restoredTables":                "a count for the restore report",
	"migrations.registry":                 "creates the table",
	"drive.orgRows":                       "an org purge deletes them",
	"drive.Store.erase":                   "an erasure deletes them",
}

// Whoever is granted something through a group is so by groupMembers. A new query that names group_members
// uses it, or is listed above with what it does instead.
func TestGroupsGrantInOnePlace(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	fset := token.NewFileSet()
	const root = "../.."
	var files []string
	noErr(t, "files", filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name := d.Name(); d.IsDir() && path != root && (strings.HasPrefix(name, ".") || name == "web" || name == "node_modules" || name == "testdata") {
			return filepath.SkipDir
		}
		if strings.HasSuffix(path, ".go") {
			files = append(files, path)
		}
		return nil
	}))
	for _, dir := range []string{"cmd/server/", "internal/drive/", "internal/store/migrations/"} {
		if !slices.ContainsFunc(files, func(f string) bool { return strings.HasPrefix(filepath.ToSlash(f), root+"/"+dir) }) {
			t.Errorf("no file of %s was read", dir)
		}
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, 0)
		noErr(t, file, err)
		for _, d := range f.Decls {
			ast.Inspect(d, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || !strings.Contains(lit.Value, "group_members") {
					return true
				}
				name := f.Name.Name + "." + declName(d)
				seen[name] = true
				if name != "drive.grantingMembers" && groupMembersElsewhere[name] == "" {
					t.Errorf("%s: %s reads group_members itself; use groupMembers", fset.Position(lit.Pos()), name)
				}
				return true
			})
		}
	}
	for name := range groupMembersElsewhere {
		if !seen[name] {
			t.Errorf("%s no longer names group_members; remove the entry", name)
		}
	}
	if !seen["drive.grantingMembers"] {
		t.Error("groupMembers is gone")
	}
}
