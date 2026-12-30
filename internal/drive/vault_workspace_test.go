package drive_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// boundFixture is a single-tenant store with a shared workspace "Team": wmgr manages it,
// wed edits, wrd reads (each through a group); wout has no access.
type boundFixture struct {
	ctx context.Context
	d   *drive.Store
	db  *sql.DB
	ws  string
}

func newBoundFixture(t *testing.T) *boundFixture {
	t.Helper()
	ctx, cfg := context.Background(), testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, u := range []struct{ id, role string }{{"wadmin", "admin"}, {"wmgr", "user"}, {"wed", "user"}, {"wrd", "user"}, {"wout", "user"}} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: u.id, Username: u.id, Role: u.role, Status: "active", SSOProvider: "scim"}); err != nil {
			t.Fatal(err)
		}
	}
	f := &boundFixture{ctx: ctx, d: st.Drive(), db: testdb.Open(t, cfg)}
	w, err := f.d.CreateWorkspace(ctx, "wadmin", "Team", 1<<30)
	noErr(t, "workspace", err)
	f.ws = w.ID
	for _, g := range []struct{ id, user, role string }{{"g-mgr", "wmgr", "manager"}, {"g-ed", "wed", "editor"}, {"g-rd", "wrd", "reader"}} {
		noErr(t, "group", st.Groups().ReplaceGroup(ctx, &store.Group{ID: g.id, DisplayName: g.id, Members: []string{g.user}}, true))
		noErr(t, "grant", f.d.Grant(ctx, "wadmin", f.ws, g.id, g.role))
	}
	return f
}

// bound plants a vault with members bound to workspace.
func (f *boundFixture) bound(t *testing.T, workspace string, members ...[2]string) string {
	t.Helper()
	id := plantVault(t, f.db, drive.DefaultOrg, workspace, members...)
	if _, err := f.db.Exec(`INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,?,?)`, workspace, drive.DefaultOrg, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestBoundMembershipRules: in a bound vault a record is signed by a workspace manager, and
// add, role and rekey never give anyone without workspace access a place or anyone a vault
// role above their workspace role; remove and rotate stay open. An unbound vault is unlimited.
func TestBoundMembershipRules(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	id := f.bound(t, f.ws, [2]string{"wmgr", vault.Manager})
	unbound := plantVault(t, f.db, drive.DefaultOrg, f.ws, [2]string{"wmgr", vault.Manager})
	rec := func(vaultID, signer, change, target, role string) vault.Record {
		r := vault.Record{Org: drive.DefaultOrg, Vault: vaultID, Signer: signer, Change: change, Target: target}
		r.State.Members = []vault.Member{{User: "wmgr", Role: vault.Manager}}
		if target != "" && change != "remove" {
			r.State.Members = append(r.State.Members, vault.Member{User: target, Role: role})
			slices.SortFunc(r.State.Members, func(a, b vault.Member) int { return strings.Compare(a.User, b.User) })
		}
		return r
	}
	for _, c := range []struct {
		r  vault.Record
		ok bool
	}{
		{rec(id, "wmgr", "add", "wrd", vault.Reader), true},
		{rec(id, "wmgr", "add", "wrd", vault.Editor), false},
		{rec(id, "wmgr", "add", "wed", vault.Editor), true},
		{rec(id, "wmgr", "add", "wed", vault.Manager), false},
		{rec(id, "wmgr", "add", "wout", vault.Reader), false},
		{rec(id, "wmgr", "role", "wed", vault.Manager), false},
		{rec(id, "wmgr", "role", "wrd", vault.Reader), true},
		{rec(id, "wmgr", "rekey", "wout", vault.Reader), false},
		{rec(id, "wmgr", "rekey", "wrd", vault.Editor), false},
		{rec(id, "wmgr", "rekey", "wed", vault.Editor), true},
		{rec(id, "wmgr", "remove", "wout", ""), true},
		{rec(id, "wmgr", "rotate", "", ""), true},
		{rec(id, "wed", "remove", "wout", ""), false}, // signed by a workspace editor
		{rec(id, "wout", "rotate", "", ""), false},
		{rec(unbound, "wout", "add", "wout", vault.Manager), true},
	} {
		err := drive.BoundMembership(f.ctx, f.d, drive.DefaultOrg, c.r)
		if c.ok && err != nil || !c.ok && !errors.Is(err, vault.ErrDenied) {
			t.Errorf("%s by %s of %s as %q: %v", c.r.Change, c.r.Signer, c.r.Target, c.r.State.Members, err)
		}
	}
}

// TestBoundWorkspaceTakesOnlyCiphertext: the drive store refuses plaintext into a bound
// workspace on every path that adds or moves bytes or names a folder, and still charges the
// vault's ciphertext.
func TestBoundWorkspaceTakesOnlyCiphertext(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	mine, err := f.d.EnsurePersonalWorkspace(f.ctx, "wmgr")
	noErr(t, "My files", err)
	v := drive.Version{Blob: uuid.NewString(), Digest: strings.Repeat("a", 64), Size: 3}
	file, err := f.d.Publish(f.ctx, "wmgr", drive.File{Workspace: mine, Name: "a.txt"}, v, 0)
	noErr(t, "publish to My files", err)
	id := f.bound(t, f.ws, [2]string{"wmgr", vault.Manager})
	if got, err := f.d.WorkspaceVault(f.ctx, f.ws); err != nil || got != id {
		t.Fatalf("bound vault %q, %v", got, err)
	}
	_, err = f.d.Publish(f.ctx, "wmgr", drive.File{Workspace: f.ws, Name: "b.txt"}, drive.Version{Blob: uuid.NewString(), Digest: strings.Repeat("b", 64)}, 0)
	wantEncrypted(t, "empty file", err)
	_, err = f.d.StartUpload(f.ctx, "wmgr", drive.UploadSession{Workspace: f.ws, Name: "c.bin", Size: 10}, 1<<20)
	wantEncrypted(t, "upload session", err)
	_, err = f.d.CopyFile(f.ctx, "wmgr", file.ID, drive.Location{Workspace: f.ws, Name: "a.txt"})
	wantEncrypted(t, "copy", err)
	_, err = f.d.MoveFile(f.ctx, "wmgr", file.ID, 1, drive.Location{Workspace: f.ws, Name: "a.txt"})
	wantEncrypted(t, "move", err)
	_, err = f.d.AddFolder(f.ctx, "wmgr", f.ws, "", "Secret plans")
	wantEncrypted(t, "folder", err)
	// A folder from before binding (binding now refuses one) keeps its name: no rename or move.
	old := uuid.NewString()
	if _, err := f.db.Exec(`INSERT INTO drive_folders(id,workspace,parent,name,name_hmac) VALUES(?,?,'','Old',?)`, old, f.ws, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	_, err = f.d.MoveFolder(f.ctx, "wmgr", old, "", "Secret plans")
	wantEncrypted(t, "folder rename", err)
	noErr(t, "ciphertext", drive.VaultFits(f.ctx, f.d, drive.DefaultOrg, id, 1))
	if _, err := f.d.Publish(f.ctx, "wmgr", drive.File{Workspace: mine, Name: "d.txt"}, drive.Version{Blob: uuid.NewString(), Digest: strings.Repeat("d", 64)}, 0); err != nil {
		t.Fatalf("an unbound workspace refused plaintext: %v", err)
	}
}

// TestBindingEndsReadableUploads: a workspace that becomes encrypted takes its open upload sessions
// with it, with the bytes the server can read. A session an older server left open takes no more,
// and its owner can still cancel it.
func TestBindingEndsReadableUploads(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	staging := t.TempDir()
	open := func(user, name string) string {
		u, err := f.d.StartUpload(f.ctx, user, drive.UploadSession{Workspace: f.ws, Name: name, Size: 6}, 1<<20)
		noErr(t, "start", err)
		_, err = appendChunk(f.d, staging, user, u.ID, 0, "abc")
		noErr(t, "append", err)
		return u.ID
	}
	sent, full := open("wed", "sent.txt"), open("wmgr", "full.txt")
	_, err := appendChunk(f.d, staging, "wmgr", full, 3, "def")
	noErr(t, "append", err)
	mine, err := f.d.EnsurePersonalWorkspace(f.ctx, "wed")
	noErr(t, "My files", err)
	other, err := f.d.StartUpload(f.ctx, "wed", drive.UploadSession{Workspace: mine, Name: "other.txt", Size: 6}, 1<<20)
	noErr(t, "start", err)
	_, err = appendChunk(f.d, staging, "wed", other.ID, 0, "abc")
	noErr(t, "append", err)

	id := plantVault(t, f.db, drive.DefaultOrg, f.ws, [2]string{"wmgr", vault.Manager})
	noErr(t, "bind", f.d.BindVaultWorkspace(f.ctx, objects.DirTree(staging), "wmgr", id, f.ws))
	if _, err := appendChunk(f.d, staging, "wed", sent, 3, "def"); !errors.Is(err, drive.ErrDenied) {
		t.Errorf("append after the binding: %v, want ErrDenied", err)
	}
	if _, err := f.d.CompleteUpload(f.ctx, objects.DirTree(staging), objects.Dir(t.TempDir()), "wmgr", full); !errors.Is(err, drive.ErrDenied) {
		t.Errorf("completion after the binding: %v, want ErrDenied", err)
	}
	left, err := os.ReadDir(staging)
	noErr(t, "staging", err)
	if len(left) != 1 || left[0].Name() != other.ID {
		t.Errorf("staging holds %v, want only the other workspace's upload", left)
	}
	_, err = appendChunk(f.d, staging, "wed", other.ID, 3, "def")
	noErr(t, "another workspace's upload", err)

	// As an older server left it: bound, with an open session.
	old, err := f.d.StartUpload(f.ctx, "wed", drive.UploadSession{Workspace: mine, Name: "old.txt", Size: 6}, 1<<20)
	noErr(t, "start", err)
	if _, err := f.db.Exec(`UPDATE drive_upload_sessions SET workspace=?,received=6 WHERE id=?`, f.ws, old.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.d.CompleteUpload(f.ctx, objects.DirTree(staging), objects.Dir(t.TempDir()), "wed", old.ID)
	wantEncrypted(t, "completion of an old session", err)
	if _, err := f.db.Exec(`UPDATE drive_upload_sessions SET received=0 WHERE id=?`, old.ID); err != nil {
		t.Fatal(err)
	}
	_, err = appendChunk(f.d, staging, "wed", old.ID, 0, "abc")
	wantEncrypted(t, "append to an old session", err)
	if n := count(t, f.d, `SELECT COUNT(*) FROM drive_upload_segments WHERE session=?`, old.ID); n != 0 {
		t.Errorf("%d pieces kept of an old session", n)
	}
}

// TestBindingRacesReadableUploads: whichever of a binding and an upload's step comes first, no
// session and no readable byte is left in the encrypted workspace.
func TestBindingRacesReadableUploads(t *testing.T) {
	t.Parallel()
	for i := range 8 {
		f := newBoundFixture(t)
		staging, blobs := t.TempDir(), t.TempDir()
		u, err := f.d.StartUpload(f.ctx, "wed", drive.UploadSession{Workspace: f.ws, Name: "a.txt", Size: 6}, 1<<20)
		noErr(t, "start", err)
		if i%2 == 1 {
			_, err = appendChunk(f.d, staging, "wed", u.ID, 0, "abcdef")
			noErr(t, "append", err)
		}
		id := plantVault(t, f.db, drive.DefaultOrg, f.ws, [2]string{"wmgr", vault.Manager})
		var bind error
		var wg sync.WaitGroup
		wg.Go(func() { bind = f.d.BindVaultWorkspace(f.ctx, objects.DirTree(staging), "wmgr", id, f.ws) })
		wg.Go(func() { // refused or not: only what is left counts
			_, _ = f.d.StartUpload(f.ctx, "wed", drive.UploadSession{Workspace: f.ws, Name: "b.txt", Size: 6}, 1<<20)
		})
		wg.Go(func() {
			if i%2 == 0 {
				_, _ = appendChunk(f.d, staging, "wed", u.ID, 0, "abc")
				return
			}
			_, _ = f.d.CompleteUpload(f.ctx, objects.DirTree(staging), objects.Dir(blobs), "wed", u.ID)
		})
		wg.Wait()
		files := count(t, f.d, `SELECT COUNT(*) FROM drive_files WHERE workspace=?`, f.ws)
		if files > 0 { // the upload was saved first: the workspace is not empty and stays as it was
			if !errors.Is(bind, vault.ErrConflict) {
				t.Errorf("binding a workspace with a file: %v", bind)
			}
			continue
		}
		noErr(t, "bind", bind)
		if n := count(t, f.d, `SELECT COUNT(*) FROM drive_upload_sessions WHERE workspace=?`, f.ws); n != 0 {
			t.Errorf("round %d: %d sessions left", i, n)
		}
		for _, dir := range []string{staging, blobs} {
			if err := filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
				if err == nil && !e.IsDir() {
					t.Errorf("round %d: %s left", i, path)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func wantEncrypted(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, drive.ErrEncrypted) {
		t.Fatalf("%s: %v, want ErrEncrypted", what, err)
	}
}

// TestBoundWorkspaceDeletion: a bound workspace holds its vault's files, so deleting it asks for
// its name and is recoverable; its purge takes the vault with its blobs.
func TestBoundWorkspaceDeletion(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	id := f.bound(t, f.ws, [2]string{"wmgr", vault.Manager})
	vaultBlob := uuid.NewString()
	if _, err := f.db.Exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES(?,?,?,1,?,'d',4,'{}')`, drive.DefaultOrg, id, uuid.NewString(), vaultBlob); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.DeleteWorkspace(f.ctx, "wadmin", f.ws, ""); !errors.Is(err, drive.ErrConflict) {
		t.Fatalf("an unconfirmed delete of a bound workspace: %v", err)
	}
	recoverable, err := f.d.DeleteWorkspace(f.ctx, "wadmin", f.ws, "Team")
	if err != nil || !recoverable {
		t.Fatalf("delete: %v recoverable=%v", err, recoverable)
	}
	blobs, err := f.d.PurgeDeletedWorkspaces(f.ctx, time.Now().Add(48*time.Hour), 1)
	noErr(t, "purge", err)
	if !slices.Contains(blobs, drive.OrgBlob{Org: drive.DefaultOrg, ID: vaultBlob}) {
		t.Fatalf("blobs %v miss the vault's", blobs)
	}
	var n int
	if err := f.db.QueryRow(`SELECT (SELECT COUNT(*) FROM drive_vaults WHERE id=?)+(SELECT COUNT(*) FROM drive_workspace_vaults WHERE vault_id=?)+(SELECT COUNT(*) FROM drive_workspaces WHERE id=?)`, id, id, f.ws).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows of the purged workspace and its vault are left (%v)", n, err)
	}
}

// TestWorkspaceMembersKeepsThePaused: a manager's browser removes whoever the list leaves out and
// rotates the key, so an entitled member the app is turned off for stays on it, with their role
// in the vault. One who lost the workspace or whose access ended does not, nor one not yet in it.
func TestWorkspaceMembersKeepsThePaused(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	id := f.bound(t, f.ws, [2]string{"wed", vault.Reader}, [2]string{"wmgr", vault.Manager}, [2]string{"wout", vault.Editor})
	list := func() string {
		t.Helper()
		_, members, _, _, err := f.d.VaultWorkspaceMembers(f.ctx, "wmgr", id)
		noErr(t, "members", err)
		out := ""
		for _, m := range members {
			out += m.User + "=" + m.Role + " "
		}
		return out
	}
	status := func(to string) {
		t.Helper()
		if _, err := f.db.Exec(`UPDATE users SET status=? WHERE id IN ('wed','wrd','wout')`, to); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ status, want string }{
		{"active", "wed=editor wmgr=manager wrd=reader "},
		{drive.UserPaused, "wed=reader wmgr=manager "},
		{"inactive", "wmgr=manager "},
	} {
		if status(c.status); list() != c.want {
			t.Fatalf("%s: %q, want %q", c.status, list(), c.want)
		}
	}
}

// TestRecordsNeedTheWorkspace: the vault still lists someone who left the workspace's group until a
// manager's browser takes them out, and a key made meanwhile (they were paused, say) is wrapped for
// them. They get none of its records.
func TestRecordsNeedTheWorkspace(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	id := f.bound(t, f.ws, [2]string{"wed", vault.Editor}, [2]string{"wmgr", vault.Manager})
	reads := func(user string, want error) {
		t.Helper()
		if h, err := f.d.VaultRecords(f.ctx, user, id, 0); !errors.Is(err, want) || want != nil && len(h.Records) != 0 {
			t.Fatalf("%s: %d records, %v, want %v", user, len(h.Records), err, want)
		}
	}
	reads("wed", nil)
	for _, q := range []string{`UPDATE users SET status='paused' WHERE id='wed'`, `DELETE FROM group_members WHERE user_id='wed'`, `UPDATE users SET status='active' WHERE id='wed'`} {
		if _, err := f.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	reads("wed", vault.ErrDenied)
	reads("wmgr", nil)
	if _, err := f.db.Exec(`INSERT INTO group_members(group_id,user_id) VALUES('g-ed','wed')`); err != nil {
		t.Fatal(err)
	}
	reads("wed", nil)
}

// TestWorkspaceMembersNamesTheErased: a member without an account is gone, and one whose
// erasure is recorded, not a disabled one.
func TestWorkspaceMembersNamesTheErased(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	id := f.bound(t, f.ws, [2]string{"wed", vault.Reader}, [2]string{"wmgr", vault.Manager}, [2]string{"wout", vault.Editor}, [2]string{"wrd", vault.Reader})
	for _, q := range []string{`DELETE FROM users WHERE id='wout'`, `UPDATE users SET status='inactive' WHERE id='wed'`} {
		if _, err := f.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range [][]string{{"wout"}, {"wout", "wrd"}} {
		if _, _, gone, _, err := f.d.VaultWorkspaceMembers(f.ctx, "wmgr", id); err != nil || !slices.Equal(gone, want) {
			t.Fatalf("gone: %v %v, want %v", gone, err, want)
		}
		for _, q := range []string{`UPDATE users SET sso_provider='kysignon',sso_subject='sub-wrd' WHERE id='wrd'`, `INSERT INTO drive_erasures(subject,org_id,revision) SELECT sso_subject,org_id,1 FROM users WHERE id='wrd' ON CONFLICT DO NOTHING`} {
			if _, err := f.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestBindingGoesWithItsVault: a vault deleted (its last member erased) frees its workspace.
func TestBindingGoesWithItsVault(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	id := f.bound(t, f.ws, [2]string{"wmgr", vault.Manager})
	if _, err := f.db.Exec(`DELETE FROM drive_vaults WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if got, err := f.d.WorkspaceVault(f.ctx, f.ws); err != nil || got != "" {
		t.Fatalf("binding outlived its vault: %q %v", got, err)
	}
}

// TestMyFilesTakesOnlyItsOwnersVault: My files is bound only to a vault its owner made, with their key of now or
// an earlier one of their recovery records. A shared workspace takes any manager's vault, as before.
func TestMyFilesTakesOnlyItsOwnersVault(t *testing.T) {
	t.Parallel()
	f := newBoundFixture(t)
	now, earlier := vault.Key{Recipient: "now", Signing: []byte("now")}, strings.Repeat("e", 64)
	body, err := json.Marshal(now)
	noErr(t, "key", err)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.db.Exec(q, args...); err != nil {
			t.Fatal(q, err)
		}
	}
	keys := func() {
		exec(`INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES(?,'wmgr',?)`, drive.DefaultOrg, string(body))
		exec(`INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,key_fingerprint) VALUES(?,'wmgr',1,'{}',?)`, drive.DefaultOrg, earlier)
	}
	// made is a vault whose first record signer signed, naming fingerprint for them, with wmgr as a manager.
	made := func(signer, fingerprint string) string {
		t.Helper()
		members := [][2]string{{signer, vault.Manager}}
		if signer != "wmgr" {
			members = append(members, [2]string{"wmgr", vault.Manager})
		}
		id := plantVault(t, f.db, drive.DefaultOrg, f.ws, members...)
		var data []byte
		if err := f.db.QueryRow(`SELECT body FROM drive_vault_records WHERE vault_id=?`, id).Scan(&data); err != nil {
			t.Fatal(err)
		}
		var r vault.Record
		noErr(t, "record", json.Unmarshal(data, &r))
		r.State.Members[0].Fingerprint = fingerprint
		data, err := json.Marshal(r)
		noErr(t, "record", err)
		exec(`UPDATE drive_vault_records SET body=? WHERE vault_id=?`, string(data), id)
		return id
	}
	mine, err := f.d.EnsurePersonalWorkspace(f.ctx, "wmgr")
	noErr(t, "My files", err)
	bind := func(id, workspace string) error {
		return f.d.BindVaultWorkspace(f.ctx, objects.DirTree(t.TempDir()), "wmgr", id, workspace)
	}
	refused := func(what, id string, want error) {
		t.Helper()
		if err := bind(id, mine); !errors.Is(err, want) {
			t.Errorf("%s: %v, want %v", what, err, want)
		}
		if got, err := f.d.WorkspaceVault(f.ctx, mine); err != nil || got != "" {
			t.Fatalf("%s: My files has vault %q, %v", what, got, err)
		}
	}
	refused("an owner without a key", made("wmgr", now.Fingerprint()), vault.ErrDenied)
	keys()
	refused("somebody else's vault", made("wed", now.Fingerprint()), vault.ErrDenied)
	refused("a key the owner never had", made("wmgr", strings.Repeat("f", 64)), vault.ErrDenied)
	refused("no key named", made("wmgr", ""), vault.ErrDenied)
	folder := uuid.NewString()
	exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,kind) VALUES(?,?,?,1,'h',?)`, drive.DefaultOrg, folder, "log-"+folder, string(vault.People))
	exec(`INSERT INTO drive_vault_records(org_id,vault_id,sequence,body,kind) SELECT org_id,?,1,body,? FROM drive_vault_records WHERE vault_id=?`, folder, string(vault.People), made("wmgr", now.Fingerprint()))
	refused("a people folder", folder, vault.ErrConflict)

	// The key was replaced between making the vault and binding it.
	noErr(t, "earlier key", bind(made("wmgr", earlier), mine))
	exec(`DELETE FROM drive_workspace_vaults WHERE workspace=?`, mine)
	noErr(t, "current key", bind(made("wmgr", now.Fingerprint()), mine))
	noErr(t, "a shared workspace with another manager's vault", bind(made("wed", "x"), f.ws))
}

// TestEraseDropsTheVaultBoundToMyFiles: erasing an account takes the vault bound to its My
// files, as it takes the files, even while another member keeps an account.
func TestEraseDropsTheVaultBoundToMyFiles(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	mine := o.str(t, `SELECT workspace FROM drive_personal_workspaces WHERE owner='a1'`)
	id := plantVault(t, o.db, "org-a", mine, [2]string{"a1", vault.Manager}, [2]string{"a2", vault.Reader})
	o.exec(t, `INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,'org-a',?)`, mine, id)
	kept := plantVault(t, o.db, "org-a", mine, [2]string{"a1", vault.Manager}, [2]string{"a2", vault.Reader})
	_, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, id) != 0 {
		t.Fatal("the vault bound to the erased member's My files survived")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, kept) != 1 {
		t.Fatal("an unbound shared vault went with its founder")
	}
}
