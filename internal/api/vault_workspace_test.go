package api_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// workspaceVault is an uploadVault (manager usr_upmgr, editor usr_upzed) beside a shared
// workspace "Team" whose roles come from two groups, as a directory sets them.
type workspaceVault struct {
	*uploadVault
	admin *http.Cookie
	ws    string
}

func newWorkspaceVault(t *testing.T, mgrRole, edRole string) *workspaceVault {
	t.Helper()
	v := &workspaceVault{uploadVault: newUploadVault(t)}
	v.admin = loginAs(t, v.srv, v.st, "wvadmin", "admin")
	w, err := v.st.Drive().CreateWorkspace(t.Context(), "usr_wvadmin", "Team", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	v.ws = w.ID
	v.group("team-managers", "usr_upmgr", mgrRole)
	v.group("team-editors", "usr_upzed", edRole)
	return v
}

// group puts user alone in group and grants it role on the workspace ("" takes the grant away).
func (v *workspaceVault) group(id, user, role string) {
	v.t.Helper()
	if err := v.st.Groups().ReplaceGroup(v.t.Context(), &store.Group{ID: id, DisplayName: id, Members: []string{user}}, true); err != nil && !strings.Contains(err.Error(), "exists") {
		if err := v.st.Groups().ReplaceGroup(v.t.Context(), &store.Group{ID: id, DisplayName: id, Members: []string{user}}, false); err != nil {
			v.t.Fatal(err)
		}
	}
	if err := v.st.Drive().Grant(v.t.Context(), "usr_wvadmin", v.ws, id, role); err != nil {
		v.t.Fatal(err)
	}
}

func (v *workspaceVault) bind(d *signer, id, ws string, want int) {
	v.t.Helper()
	v.call(d, "PUT", "/api/vaults/"+id+"/workspace", vaultJSON(map[string]string{"workspace": ws}), want)
}

// try signs record as the manager and commits it, expecting want; a commit advances the witness.
func (v *uploadVault) try(record vault.Record, want int) {
	v.t.Helper()
	signed, err := vault.Workspace.Sign(record, v.mgrKey)
	if err != nil {
		v.t.Fatal(err)
	}
	out := v.call(v.mgrA, "POST", "/api/vaults/"+signed.Vault+"/records", vaultJSON(signed), want)
	if want != 200 {
		return
	}
	var receipt vault.Receipt
	if err := json.Unmarshal(out.Body.Bytes(), &receipt); err != nil {
		v.t.Fatal(err)
	}
	v.head, v.receipts = signed, append(v.receipts, receipt)
	if v.cp, err = v.witness.Advance(v.t.Context(), receipt.Log, v.receipts); err != nil {
		v.t.Fatal(err)
	}
}

// adding is an add record for user (key print, age identity to) at role.
func (v *uploadVault) adding(user, print, role string, to *age.HybridIdentity) vault.Record {
	r := v.head
	r.Sequence, r.Previous, r.Change, r.Target, r.Signature = v.head.Sequence+1, v.head.Link().Hash(), "add", user, nil
	r.State.Members = append(slices.Clone(r.State.Members), vault.Member{User: user, Fingerprint: print, Role: role, Wrap: v.wrap(to, v.gen.String())})
	slices.SortFunc(r.State.Members, func(a, b vault.Member) int { return strings.Compare(a.User, b.User) })
	return r
}

// reroling is a role record giving target role, rotating the key as every role change does.
func (v *uploadVault) reroling(target, role string, ids map[string]*age.HybridIdentity) (vault.Record, *age.HybridIdentity) {
	next := mustAge(v.t)
	r := v.head
	r.Sequence, r.Previous, r.Change, r.Target, r.Signature = v.head.Sequence+1, v.head.Link().Hash(), "role", target, nil
	r.State = vault.State{Generation: v.head.State.Generation + 1, Recipient: next.Recipient().String(),
		Previous: v.wrap(next, v.gen.String()), NameIndex: v.wrap(next, uuid.NewString())}
	for _, m := range v.head.State.Members {
		if m.User == target {
			m.Role = role
		}
		m.Wrap = v.wrap(ids[m.User], next.String())
		r.State.Members = append(r.State.Members, m)
	}
	return r, next
}

// newVault creates a second vault founded by the manager, without touching v's head.
func (v *uploadVault) newVault() string {
	v.t.Helper()
	gen := mustAge(v.t)
	r, err := vault.Workspace.Sign(vault.Record{Org: drive.DefaultOrg, Vault: uuid.NewString(), Sequence: 1, Change: "create", Signer: "usr_upmgr",
		State: vault.State{Generation: 1, Recipient: gen.Recipient().String(), NameIndex: v.wrap(gen, "index"),
			Members: []vault.Member{{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: v.wrap(v.mgrAge, gen.String())}}}}, v.mgrKey)
	if err != nil {
		v.t.Fatal(err)
	}
	v.call(v.mgrA, "POST", "/api/vaults/"+r.Vault+"/records", vaultJSON(r), 200)
	return r.Vault
}

// TestBindVaultWorkspaceConditions: a vault binds only to a workspace of its org that the
// caller manages, with no file in any state and no vault; the vault must be fresh and the
// caller its manager. Binding moves the quota and is audited; the workspace JSON names it.
func TestBindVaultWorkspaceConditions(t *testing.T) {
	t.Parallel()
	v := newWorkspaceVault(t, "editor", "editor")
	id := v.head.Vault
	v.group("team-editors", "usr_upzed", "manager")
	v.bind(v.ed, id, v.ws, 403) // a vault editor who manages the workspace
	v.group("team-editors", "usr_upzed", "editor")
	v.bind(v.mgrA, id, v.ws, 403)               // a workspace editor
	v.bind(v.mgrA, id, uuid.NewString(), 404)   // no such workspace
	v.bind(v.mgrA, uuid.NewString(), v.ws, 404) // no such vault
	v.call(v.mgrA, "PUT", "/api/vaults/"+id+"/workspace", []byte(`{"workspace":"x"}`), 400)
	v.group("team-managers", "usr_upmgr", "manager")

	// A trashed file is still a file.
	ctx := t.Context()
	f, err := v.st.Drive().Publish(ctx, "usr_upmgr", drive.File{Workspace: v.ws, Name: "old.txt"}, drive.Version{Blob: uuid.NewString(), Digest: strings.Repeat("a", 64), Size: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.st.Drive().SetTrash(ctx, "usr_upmgr", f.ID, 1, true); err != nil {
		t.Fatal(err)
	}
	v.bind(v.mgrA, id, v.ws, 409)
	// A folder's name is plaintext too: a workspace with only a folder is not empty.
	foldered, err := v.st.Drive().CreateWorkspace(ctx, "usr_wvadmin", "Foldered", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	v.ws = foldered.ID
	v.group("foldered-managers", "usr_upmgr", "manager")
	if _, err := v.st.Drive().AddFolder(ctx, "usr_upmgr", foldered.ID, "", "Plans"); err != nil {
		t.Fatal(err)
	}
	v.bind(v.mgrA, id, foldered.ID, 409)
	empty, err := v.st.Drive().CreateWorkspace(ctx, "usr_wvadmin", "Empty", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	v.ws = empty.ID
	v.group("empty-managers", "usr_upmgr", "manager")

	// A vault with an open upload or a version is not fresh.
	file := uuid.NewString()
	v.place(file)
	body := v.seal([]byte("first"))
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body))), 201)
	v.bind(v.mgrA, id, v.ws, 409)
	v.call(v.mgrA, "DELETE", "/api/vault-uploads/"+u.ID, nil, 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, body)
	v.bind(v.mgrA, id, v.ws, 409)

	fresh := v.newVault()
	v.bind(v.mgrA, fresh, v.ws, 204)
	v.bind(v.mgrA, fresh, v.ws, 409) // for good: no rebinding, even to the same workspace
	other, err := v.st.Drive().CreateWorkspace(ctx, "usr_wvadmin", "Other", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	v.ws = other.ID
	v.group("other-managers", "usr_upmgr", "manager")
	v.bind(v.mgrA, fresh, other.ID, 409)        // one workspace per vault
	v.bind(v.mgrA, v.newVault(), empty.ID, 409) // one vault per workspace

	if got := v.count(`SELECT COUNT(*) FROM drive_vaults WHERE id=? AND workspace=?`, fresh, empty.ID); got != 1 {
		t.Fatal("the vault's quota did not move to its workspace")
	}
	if got := v.count(`SELECT COUNT(*) FROM drive_events WHERE action='vault.bind_workspace' AND user_id='usr_upmgr' AND resource=?`, fresh+" workspace="+empty.ID); got != 1 {
		t.Fatalf("binding audited %d times", got)
	}
	var listed []drive.Workspace
	out := v.call(v.mgrA, "GET", "/api/drive/workspaces", nil, 200)
	if json.Unmarshal(out.Body.Bytes(), &listed) != nil {
		t.Fatal(out.Body)
	}
	for _, w := range listed {
		if want := map[string]string{empty.ID: fresh}[w.ID]; w.Vault != want {
			t.Errorf("workspace %s lists vault %q, want %q", w.Name, w.Vault, want)
		}
	}
	if strings.Contains(out.Body.String(), `"vault":""`) {
		t.Error("an unbound workspace carries an empty vault")
	}
}

// TestBindVaultWorkspaceInAnotherOrgIsRefused: a workspace of another org is unknown.
func TestBindVaultWorkspaceInAnotherOrgIsRefused(t *testing.T) {
	t.Parallel()
	v := newWorkspaceVault(t, "manager", "editor")
	db := testdbOpen(v.uploadVault)
	org := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, org); err != nil {
		t.Fatal(err)
	}
	theirs := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES(?,'Theirs',1073741824,?)`, theirs, org); err != nil {
		t.Fatal(err)
	}
	v.bind(v.mgrA, v.head.Vault, theirs, 404)
	v.bind(v.mgrA, v.head.Vault, v.ws, 204) // its own org's managed workspace binds
}

// TestBoundVaultMembershipCeiling: in a bound vault nobody joins without workspace access,
// no record gives a vault role above the workspace role, and only a workspace manager signs.
func TestBoundVaultMembershipCeiling(t *testing.T) {
	t.Parallel()
	w := newWorkspaceVault(t, "manager", "reader")
	outAge := mustAge(t)
	ok := drive.VaultKey{Recipient: outAge.Recipient().String(), Signing: mustHybrid(t).Public().Bytes()}
	w.remove() // the fixture added usr_upzed as editor; bind with the manager alone
	w.bind(w.mgrA, w.head.Vault, w.ws, 204)
	ids := map[string]*age.HybridIdentity{"usr_upmgr": w.mgrAge, "usr_upzed": w.edAge}
	w.try(w.adding("usr_upzed", w.edPrint, vault.Editor, w.edAge), 403) // reader in the workspace
	w.try(w.adding("usr_upzed", w.edPrint, vault.Manager, w.edAge), 403)
	w.try(w.adding("usr_upzed", w.edPrint, vault.Reader, w.edAge), 200)
	r, _ := w.reroling("usr_upzed", vault.Editor, ids)
	w.try(r, 403)
	w.group("team-editors", "usr_upzed", "editor")
	r, next := w.reroling("usr_upzed", vault.Editor, ids)
	w.try(r, 200)
	w.gen = next
	r, _ = w.reroling("usr_upzed", vault.Manager, ids)
	w.try(r, 403)
	// Someone with no workspace access at all, even with an enrolled key.
	out := linkSigned(t, w.srv, loginAs(t, w.srv, w.st, "upout", "user"), api.DeviceOriginForTest(w.srv))
	w.call(out, "PUT", "/api/vault-keys", vaultJSON(ok), 204)
	w.try(w.adding("usr_upout", ok.Fingerprint(), vault.Reader, outAge), 403)
	// A vault manager demoted to workspace editor signs no membership record.
	w.group("team-managers", "usr_upmgr", "editor")
	r, _ = w.reroling("usr_upzed", vault.Reader, ids)
	w.try(r, 403)
	w.group("team-managers", "usr_upmgr", "manager")
	r, next = w.reroling("usr_upzed", vault.Reader, ids)
	w.try(r, 200)
	w.gen = next
}

// TestBoundVaultRefusesMembersWithoutAccess: a member who loses the workspace is refused every
// ciphertext, tree and editor route at once while the records stay readable; a member whose
// workspace role drops below editor reads but no longer writes.
func TestBoundVaultRefusesMembersWithoutAccess(t *testing.T) {
	t.Parallel()
	w := newWorkspaceVault(t, "manager", "editor")
	w.remove()
	w.bind(w.mgrA, w.head.Vault, w.ws, 204)
	w.try(w.adding("usr_upzed", w.edPrint, vault.Editor, w.edAge), 200)
	id := w.head.Vault
	file := uuid.NewString()
	w.place(file)
	first := w.seal([]byte("one"))
	w.put(w.mgrA, "usr_upmgr", w.mgrKey, file, 1, first)
	// The workspace listing counts the vault's ciphertext, as its quota does.
	var listed []drive.Workspace
	if out := w.call(w.mgrA, "GET", "/api/drive/workspaces", nil, 200); json.Unmarshal(out.Body.Bytes(), &listed) != nil {
		t.Fatal(out.Body)
	}
	if i := slices.IndexFunc(listed, func(x drive.Workspace) bool { return x.ID == w.ws }); i < 0 || listed[i].Used < int64(len(first)) {
		t.Fatalf("the bound workspace lists %+v, want at least %d bytes used", listed, len(first))
	}
	ed := func(method, path string, want int, headers ...string) {
		t.Helper()
		w.call(w.ed, method, "/api/vaults/"+id+path, nil, want, headers...)
	}
	check := vaultJSON(map[string]any{"checkpoint": w.cp, "edit": true})
	reads := func(want int) {
		t.Helper()
		ed("GET", "/feed", want)
		ed("GET", "/tree", want)
		ed("GET", "/deletions", want)
		ed("GET", "/files/"+file+"/versions/1", want)
		ed("GET", "/workspace-members", want)
	}
	reads(200)
	ed("GET", "/records", 200)
	body := w.seal([]byte("two"))
	rev := w.revision("usr_upzed", w.edKey, file, 2, vault.Digest(body), int64(len(body)))
	u := w.open(w.ed, rev, 201)
	w.call(w.ed, "DELETE", "/api/vault-uploads/"+u.ID, nil, 204)
	// An editor session the member opened before losing access; room writes need the gateway key.
	w.cfg.Vault.Gateway = testGatewayPublic()
	w.srv = api.NewServer(w.cfg, w.st)
	doc := vaultDocFixture{srv: w.srv, owner: w.mgrA, key: w.mgrKey, identity: w.gen, cp: w.cp,
		doc: vault.Document{Org: drive.DefaultOrg, Vault: id, File: file, Generation: w.head.State.Generation, Head: w.cp.Head, Signer: "usr_upmgr"}}
	room, blob := strings.Repeat("0b", 16), strings.Repeat("0c", 24)
	if _, out, err := doc.bind(1, []string{room}, []vault.EditorGrant{
		{User: "usr_upmgr", Role: vault.Manager, Wrapped: w.wrap(w.mgrAge, "capability")},
		{User: "usr_upzed", Role: vault.Editor, Wrapped: w.wrap(w.edAge, "capability")},
	}, blob); err != nil || out.Code != 204 {
		t.Fatalf("editor binding: %v %v", out, err)
	}
	lease, code := doc.lease(w.ed, false)
	if code != 200 || vaultRelayFixtureCheck(w.srv, lease, room, false) != 204 {
		t.Fatalf("editor lease %d", code)
	}
	edit, code := doc.lease(w.ed, true)
	write := func() int {
		r := httptest.NewRequest("POST", "/api/vault-relay/check", bytes.NewReader(vaultJSON(map[string]any{"room": room, "edit": true, "bytes": 1})))
		r.Header.Set("Authorization", "Bearer "+edit)
		out := serve(w.srv, r)
		if out.Code != 204 {
			t.Logf("relay write: %d %s", out.Code, out.Body)
		}
		return out.Code
	}
	if code != 200 || write() != 204 {
		t.Fatalf("edit lease %d", code)
	}

	// Workspace editor to reader: reads stay, writes go, even through a grant still unexpired.
	w.group("team-editors", "usr_upzed", "reader")
	reads(200)
	if code := write(); code != 403 {
		t.Errorf("an edit grant outlived the demotion to reader: %d", code)
	}
	// The checkpoint write behind PUT /api/vault-relay/checkpoint, with the same grant (a
	// recorder cannot take the handler's read deadline).
	var grant drive.VaultRelayGrant
	payload, _, _ := strings.Cut(edit, ".")
	if raw, err := base64.RawURLEncoding.DecodeString(payload); err != nil || json.Unmarshal(raw, &grant) != nil || !grant.Edit {
		t.Fatalf("edit grant %q: %v", payload, err)
	}
	if err := w.st.Drive().WriteVaultCheckpoint(t.Context(), objects.Dir(t.TempDir()), grant, blob, 10,
		strings.NewReader("checkpoint"), time.Now); !errors.Is(err, vault.ErrDenied) {
		t.Errorf("an edit grant wrote a checkpoint after the demotion to reader: %v", err)
	}
	if code := vaultRelayFixtureCheck(w.srv, edit, room, false); code != 204 {
		t.Errorf("a demoted reader lost reads through their grant: %d", code)
	}
	w.open(w.ed, rev, 403)
	w.post(w.ed, w.op("usr_upzed", w.edKey, vault.Deletion{Action: vault.Create, Kind: vault.FileItem}, uuid.NewString()), 403)

	// No workspace access: nothing, though the vault still lists them.
	w.group("team-editors", "usr_upzed", "")
	reads(403)
	w.open(w.ed, rev, 403)
	w.call(w.ed, "POST", "/api/vaults/"+id+"/check", check, 403)
	if code := vaultRelayFixtureCheck(w.srv, lease, room, false); code != 403 {
		t.Errorf("an editor session outlived workspace access: %d", code)
	}
	if _, code := doc.lease(w.ed, false); code != 403 {
		t.Errorf("an editor session opened without workspace access: %d", code)
	}
	ed("GET", "/files/"+file+"/editor", 403)
	ed("GET", "/records", 403)
	// The manager removes them, rotating the key.
	w.remove()
	ed("GET", "/records", 404)

	// The workspace deleted (recoverably): even its manager is refused until it is restored.
	if out := send(t, w.srv, "DELETE", "/api/drive/workspaces/"+w.ws, `{"confirm":"nope"}`, w.admin, ""); out.Code != 409 {
		t.Fatalf("a bound workspace was not treated as holding items: %d %s", out.Code, out.Body)
	}
	if _, err := w.st.Drive().DeleteWorkspace(t.Context(), "usr_wvadmin", w.ws, "Team"); err != nil {
		t.Fatal(err)
	}
	w.call(w.mgrA, "GET", "/api/vaults/"+id+"/feed", nil, 403)
	if err := w.st.Drive().RestoreWorkspace(t.Context(), "usr_wvadmin", w.ws); err != nil {
		t.Fatal(err)
	}
	w.call(w.mgrA, "GET", "/api/vaults/"+id+"/feed", nil, 200)
}

// TestVaultWorkspaceMembers: the entitled accounts of the bound workspace, groups expanded,
// with workspace roles; an unbound vault has none (404), a non-member gets nothing.
func TestVaultWorkspaceMembers(t *testing.T) {
	t.Parallel()
	w := newWorkspaceVault(t, "manager", "editor")
	id := w.head.Vault
	w.call(w.mgrA, "GET", "/api/vaults/"+id+"/workspace-members", nil, 404)
	loginAs(t, w.srv, w.st, "upthird", "user")
	loginAs(t, w.srv, w.st, "upgone", "user")
	if err := w.st.Groups().ReplaceGroup(t.Context(), &store.Group{ID: "team-readers", DisplayName: "Readers", Members: []string{"usr_upthird", "usr_upzed", "usr_upgone"}}, true); err != nil {
		t.Fatal(err)
	}
	if err := w.st.Drive().Grant(t.Context(), "usr_wvadmin", w.ws, "team-readers", "reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := testdbOpen(w.uploadVault).Exec(`UPDATE users SET status='disabled' WHERE id='usr_upgone'`); err != nil {
		t.Fatal(err)
	}
	w.bind(w.mgrA, id, w.ws, 204)
	var got struct {
		Workspace string                  `json:"workspace"`
		Members   []drive.WorkspaceMember `json:"members"`
		Replayed  []int64                 `json:"replayed"`
	}
	if err := json.Unmarshal(w.call(w.ed, "GET", "/api/vaults/"+id+"/workspace-members", nil, 200).Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := []drive.WorkspaceMember{{User: "usr_upmgr", Name: "upmgr", Role: "manager"}, {User: "usr_upthird", Name: "upthird", Role: "reader"}, {User: "usr_upzed", Name: "upzed", Role: "editor"}}
	if got.Workspace != w.ws || !slices.Equal(got.Members, want) || got.Replayed == nil || len(got.Replayed) > 0 {
		t.Fatalf("members %+v, want %+v in %s", got, want, w.ws)
	}
	third := linkSigned(t, w.srv, loginAsExisting(t, w.srv, w.st, "upthird"), api.DeviceOriginForTest(w.srv))
	w.call(third, "GET", "/api/vaults/"+id+"/workspace-members", nil, 404) // not a vault member
}

// TestErasedMemberComesOutFirst: from the moment an account's erasure is recorded, its member is named in
// gone, no new vault key is taken that is wrapped for them, and their recovery copy is deleted.
func TestErasedMemberComesOutFirst(t *testing.T) {
	t.Parallel()
	w := newWorkspaceVault(t, "manager", "editor")
	id := w.head.Vault
	w.bind(w.mgrA, id, w.ws, 204)
	gone := func() []string {
		t.Helper()
		var got struct{ Gone []string }
		if err := json.Unmarshal(w.call(w.mgrA, "GET", "/api/vaults/"+id+"/workspace-members", nil, 200).Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got.Gone
	}
	if g := gone(); g == nil || len(g) != 0 {
		t.Fatalf("gone before: %v", g)
	}
	db := testdbOpen(w.uploadVault)
	for _, q := range []string{
		`UPDATE users SET sso_provider='kysignon',sso_subject='sub-zed' WHERE id='usr_upzed'`,
		`INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,recovery_copy,keyring_envelope) SELECT org_id,id,1,'{}','copy','envelope' FROM users WHERE id IN ('usr_upzed','usr_upmgr')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.st.Users().EraseDirectoryUser(t.Context(), "sub-zed", w.org, 1); err != nil {
		t.Fatal(err)
	}
	if g := gone(); !slices.Equal(g, []string{"usr_upzed"}) {
		t.Fatalf("gone: %v", g)
	}
	if n := w.count(`SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='usr_upzed' AND recovery_copy IS NULL AND keyring_envelope=''`); n != 1 {
		t.Fatal("the erased account's recovery copy is still here")
	}
	if n := w.count(`SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='usr_upmgr' AND recovery_copy IS NOT NULL AND keyring_envelope<>''`); n != 1 {
		t.Fatal("somebody else's recovery copy went")
	}
	rotate, _ := w.reroling("usr_upzed", vault.Editor, map[string]*age.HybridIdentity{"usr_upmgr": w.mgrAge, "usr_upzed": w.edAge})
	rotate.Change, rotate.Target = "rotate", ""
	w.try(rotate, 409)
	w.remove()
	if g := gone(); len(g) != 0 {
		t.Fatalf("gone after: %v", g)
	}
}

// TestDeletedMemberComesOutFirst: the same on a self-hosted server, where a deleted account has no row
// left. Another member's new role waits until they are out; their removal is taken.
func TestDeletedMemberComesOutFirst(t *testing.T) {
	t.Parallel()
	w := newWorkspaceVault(t, "manager", "editor")
	if w.cfg.Database.Tenancy == "multi" {
		t.Fatal("not a self-hosted server")
	}
	thirdAge := mustAge(t)
	key := drive.VaultKey{Recipient: thirdAge.Recipient().String(), Signing: mustHybrid(t).Public().Bytes()}
	w.call(linkSigned(t, w.srv, loginAs(t, w.srv, w.st, "upthird", "user"), api.DeviceOriginForTest(w.srv)), "PUT", "/api/vault-keys", vaultJSON(key), 204)
	w.group("team-third", "usr_upthird", "editor")
	w.bind(w.mgrA, w.head.Vault, w.ws, 204)
	w.try(w.adding("usr_upthird", key.Fingerprint(), vault.Reader, thirdAge), 200)
	if err := w.st.Users().DeleteUser(t.Context(), "usr_upzed"); err != nil {
		t.Fatal(err)
	}
	var got struct{ Gone []string }
	if err := json.Unmarshal(w.call(w.mgrA, "GET", "/api/vaults/"+w.head.Vault+"/workspace-members", nil, 200).Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Gone, []string{"usr_upzed"}) {
		t.Fatalf("gone: %v", got.Gone)
	}
	ids := map[string]*age.HybridIdentity{"usr_upmgr": w.mgrAge, "usr_upzed": w.edAge, "usr_upthird": thirdAge}
	r, _ := w.reroling("usr_upthird", vault.Editor, ids)
	w.try(r, 409)
	r, next := w.reroling("usr_upzed", vault.Editor, ids)
	r.Change = "remove"
	r.State.Members = slices.DeleteFunc(r.State.Members, func(m vault.Member) bool { return m.User == "usr_upzed" })
	w.try(r, 200)
	w.gen = next
	r, _ = w.reroling("usr_upthird", vault.Editor, ids)
	w.try(r, 200)
}

// TestBoundWorkspaceRefusesPlaintext: every plaintext way into a bound workspace answers 409
// "This workspace is end-to-end encrypted" with the code workspace_encrypted; the vault's ciphertext still goes in.
func TestBoundWorkspaceRefusesPlaintext(t *testing.T) {
	t.Parallel()
	w := newWorkspaceVault(t, "manager", "editor")
	w.bind(w.mgrA, w.head.Vault, w.ws, 204)
	mgr := loginAsExisting(t, w.srv, w.st, "upmgr")
	personal := send(t, w.srv, "POST", "/api/drive/personal-workspace", `{}`, mgr, "")
	var mine struct{ ID, Vault string }
	if personal.Code != 200 || json.Unmarshal(personal.Body.Bytes(), &mine) != nil || mine.Vault != "" {
		t.Fatalf("personal workspace: %d %s", personal.Code, personal.Body)
	}
	up := send(t, w.srv, "POST", "/api/drive/workspaces/"+mine.ID+"/uploads?name=a.txt&revision=0", "plain", mgr, "")
	var file struct{ ID string }
	if up.Code != 201 || json.Unmarshal(up.Body.Bytes(), &file) != nil {
		t.Fatalf("upload to My files: %d %s", up.Code, up.Body)
	}
	base := "/api/drive/workspaces/" + w.ws
	loc, _ := json.Marshal(map[string]any{"revision": 1, "workspace": w.ws, "parent": "", "name": "a.txt"})
	to, _ := json.Marshal(map[string]any{"workspace": w.ws, "parent": "", "name": "a.txt"})
	for _, c := range []struct{ method, path, body string }{
		{"POST", base + "/uploads?name=b.txt&revision=0", "plain"},
		{"POST", base + "/upload-sessions", `{"name":"big.bin","size":5}`},
		{"POST", base + "/upload-sessions", `{"name":"empty.bin","size":0}`},
		{"POST", base + "/documents", `{"name":"Board","kind":"whiteboard"}`},
		{"POST", base + "/folders", `{"parent":"","name":"Secret plans"}`},
		{"POST", "/api/drive/files/" + file.ID + "/copy", string(to)},
		{"PUT", "/api/drive/files/" + file.ID + "/location", string(loc)},
	} {
		out := send(t, w.srv, c.method, c.path, c.body, mgr, "")
		if out.Code != 409 || strings.TrimSpace(out.Body.String()) != `{"code":"workspace_encrypted","error":"This workspace is end-to-end encrypted"}` {
			t.Errorf("%s %s: %d %s", c.method, c.path, out.Code, out.Body)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM drive_files WHERE workspace=?`, w.ws) + w.count(`SELECT COUNT(*) FROM drive_folders WHERE workspace=?`, w.ws); n != 0 {
		t.Fatalf("%d plaintext files or folders reached the bound workspace", n)
	}
	file2 := uuid.NewString()
	w.place(file2)
	w.put(w.mgrA, "usr_upmgr", w.mgrKey, file2, 1, w.seal([]byte("ciphertext still fits")))
}

// testdbOpen is the fixture's database.
func testdbOpen(v *uploadVault) *sql.DB { return testdb.Open(v.t, v.cfg.Database) }

// loginAsExisting issues a session cookie for an existing account without running Argon2id login.
func loginAsExisting(t *testing.T, srv *api.Server, st store.Store, username string) *http.Cookie {
	t.Helper()
	user, err := st.Users().GetUserByUsername(t.Context(), username)
	if err != nil {
		t.Fatalf("lookup %s: %v", username, err)
	}
	cookie, err := api.IssueSessionForTest(srv, t.Context(), user)
	if err != nil {
		t.Fatalf("issue session %s: %v", username, err)
	}
	return cookie
}

// vaultWebServer has both vault keys and a witness relay, with the app's own origin as the
// vault browser origin.
func vaultWebServer(t *testing.T, witness string) (*api.Server, store.Store, *config.Config) {
	t.Helper()
	_, st, cfg := setupTestServer(t)
	cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), WitnessURL: witness}
	return api.NewServer(cfg, st), st, cfg
}

// linkBrowser links a vault-browser device through the PKCE approval from origin.
func linkBrowser(t *testing.T, srv *api.Server, user *http.Cookie, origin string) *signer {
	t.Helper()
	stepUpFor(t, srv, user, "approve")
	return linkBrowserStepped(t, srv, user, origin)
}

// linkBrowserStepped is linkBrowser after a step-up the caller made.
func linkBrowserStepped(t *testing.T, srv *api.Server, user *http.Cookie, origin string) *signer {
	t.Helper()
	digest := sha256.Sum256([]byte(linkVerifier))
	data, _ := json.Marshal(map[string]string{"redirect": origin + "/", "state": "s", "name": "Browser", "platform": "vault-browser",
		"challenge": base64.RawURLEncoding.EncodeToString(digest[:])})
	out := send(t, srv, "POST", "/api/devices/approve", string(data), user, "")
	var approval struct{ Redirect string }
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &approval) != nil {
		t.Fatalf("approval: %d %s", out.Code, out.Body)
	}
	callback, _ := url.Parse(approval.Redirect)
	if !strings.HasPrefix(approval.Redirect, origin+"/?") {
		t.Fatalf("approval redirect %q", approval.Redirect)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	spki, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	form := url.Values{"code": {callback.Query().Get("code")}, "verifier": {linkVerifier}, "publicKey": {base64.StdEncoding.EncodeToString(spki)}}
	r := httptest.NewRequest("POST", "/api/vault-browser/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", origin)
	out = serve(srv, r)
	var got struct{ Token string }
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil {
		t.Fatalf("browser token: %d %s", out.Code, out.Body)
	}
	return &signer{key: key, token: got.Token, origin: api.DeviceOriginForTest(srv), now: time.Now}
}

// TestAppOriginIsTheVaultBrowser: with both vault keys and no staging origin, the app's own
// origin links a vault-browser device, which signs vault and recovery requests from that
// origin only; a native device is refused from it, and cookie routes keep their CSRF check.
func TestAppOriginIsTheVaultBrowser(t *testing.T) {
	t.Parallel()
	srv, st, cfg := vaultWebServer(t, "")
	app := api.DeviceOriginForTest(srv)
	user := loginAs(t, srv, st, "webvault", "user")
	data, _ := json.Marshal(map[string]string{"redirect": evilOrigin + "/", "state": "s", "platform": "vault-browser", "challenge": strings.Repeat("A", 43)})
	if out := sendApprove(t, srv, string(data), user); out.Code != 400 {
		t.Fatalf("a foreign callback was approved: %d", out.Code)
	}
	browser := linkBrowser(t, srv, user, app)
	native := linkSigned(t, srv, user, app)
	const keys = "/api/vault-keys/usr_webvault"
	for _, c := range []struct {
		who     *signer
		path    string
		headers []string
		code    int
	}{
		{browser, keys, []string{"Origin", app}, 404},
		{browser, keys, []string{"Sec-Fetch-Site", "same-origin"}, 404}, // a same-origin GET sends no Origin
		{browser, keys, nil, 401},
		{browser, keys, []string{"Origin", evilOrigin}, 401},
		{browser, keys, []string{"Origin", evilOrigin, "Sec-Fetch-Site", "same-origin"}, 401},
		{browser, keys, []string{"Sec-Fetch-Site", "cross-site"}, 401},
		{browser, "/api/drive/workspaces", []string{"Origin", app}, 401},
		{browser, "/api/vault-recovery", []string{"Origin", app}, 404},
		{browser, "/api/vault-recovery", []string{"Origin", evilOrigin}, 401},
		{browser, "/api/vault-recovery/usr_webvault/records?key=" + strings.Repeat("a", 64), []string{"Origin", "null"}, 401},
		{native, keys, []string{"Origin", app}, 401},
		{native, "/api/vault-recovery", []string{"Origin", app}, 401},
		{native, "/api/vault-recovery", nil, 404},
	} {
		if out := serve(srv, c.who.request("GET", c.path, nil, c.headers...)); out.Code != c.code {
			t.Errorf("%s %v: %d, want %d", c.path, c.headers, out.Code, c.code)
		}
	}
	// Same origin never bypasses CSRF on a cookie route; the vault branch is for signed devices.
	for _, path := range []string{"/api/devices/approve", "/api/drive/personal-workspace", "/api/vault/config"} {
		r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		r.Header.Set("Origin", app)
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(user)
		if out := serve(srv, r); out.Code != 403 || !strings.Contains(out.Body.String(), "CSRF") {
			t.Errorf("POST %s from the app without a CSRF token: %d %s", path, out.Code, out.Body)
		}
	}
	r := httptest.NewRequest("POST", "/api/vault-recovery", strings.NewReader("{}"))
	r.Header.Set("Origin", app)
	r.AddCookie(user)
	if out := serve(srv, r); out.Code != 401 {
		t.Errorf("a session cookie reached recovery: %d", out.Code)
	}
	_ = cfg
}

// TestVaultWebConfig: the signed-in app learns whether the web vault is on, the witness key and
// its origin; the Steward is always off.
func TestVaultWebConfig(t *testing.T) {
	t.Parallel()
	get := func(srv *api.Server, user *http.Cookie) map[string]any {
		t.Helper()
		out := send(t, srv, "GET", "/api/vault/config", "", user, "")
		var got map[string]any
		if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &got) != nil {
			t.Fatalf("config: %d %s", out.Code, out.Body)
		}
		return got
	}
	srv, st, cfg := setupTestServer(t)
	if out := send(t, srv, "GET", "/api/vault/config", "", nil, ""); out.Code != 401 {
		t.Fatalf("anonymous config: %d", out.Code)
	}
	user := loginAs(t, srv, st, "cfgweb", "user")
	app := api.DeviceOriginForTest(srv)
	if got := get(srv, user); got["enabled"] != false || got["steward"] != false || got["origin"] != app || got["witness_key"] != "" {
		t.Fatalf("no vault keys: %v", got)
	}
	witness := vaultSigningKey(t)
	cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: witness.Public()}
	srv = api.NewServer(cfg, st)
	if got := get(srv, user); got["enabled"] != false {
		t.Fatalf("no witness URL: %v", got)
	}
	cfg.Vault.WitnessURL = "https://witness.example.test"
	srv = api.NewServer(cfg, st)
	cfg.Database.PeopleFolders = true // no such folders on a self-hosted server
	srv = api.NewServer(cfg, st)
	if got := get(srv, user); got["enabled"] != true || got["witness_key"] != base64.StdEncoding.EncodeToString(witness.Public().Bytes()) || got["steward"] != false || got["people_folders"] != false {
		t.Fatalf("web vault: %v", got)
	}
	if got := get(srv, user); got["seen_witness_key"] != "" || got["identity_origin"] != "" || got["deployment"] != "" || len(got["notice_keys"].([]any)) != 0 {
		t.Fatalf("no record and no restore trust: %v", got)
	}
	// The rollback-protection trust: the seen-heads witness key, KyIdentity's origin and the
	// restore notice trust.
	seen, restore := vaultSigningKey(t), vaultSigningKey(t)
	cfg.Vault.SeenWitness, cfg.Vault.SeenWitnessURL = seen.Public(), "https://seen.example.test"
	cfg.Vault.Deployment, cfg.Vault.RestoreKeys = "deployment-1", []*hybridsig.PublicKey{restore.Public()}
	cfg.SSO.KySignOnIssuer = "https://ID.example.test:443/"
	srv = api.NewServer(cfg, st)
	if got := get(srv, user); got["seen_witness_key"] != base64.StdEncoding.EncodeToString(seen.Public().Bytes()) || got["identity_origin"] != "https://id.example.test" ||
		got["deployment"] != "deployment-1" || fmt.Sprint(got["notice_keys"]) != fmt.Sprint([]any{base64.StdEncoding.EncodeToString(restore.Public().Bytes())}) {
		t.Fatalf("rollback trust: %v", got)
	}
	// The record needs no seen-heads witness: KyIdentity's origin comes with KySignOn alone.
	cfg.Vault.SeenWitness, cfg.Vault.SeenWitnessURL = nil, ""
	srv = api.NewServer(cfg, st)
	if got := get(srv, user); got["seen_witness_key"] != "" || got["identity_origin"] != "https://id.example.test" {
		t.Fatalf("record without a seen-heads witness: %v", got)
	}
	cfg.SSO.Enabled = false
	srv = api.NewServer(cfg, st)
	if got := get(srv, user); got["identity_origin"] != "" {
		t.Fatalf("record without KySignOn: %v", got)
	}
	cfg.SSO.Enabled = true
	cfg.Vault.BrowserOrigin = "https://editor.example.test"
	srv = api.NewServer(cfg, st)
	if got := get(srv, user); got["enabled"] != false {
		t.Fatalf("staging origin: the app origin is not the vault origin, yet %v", got)
	}
}

// A linked device reads the trust values that a browser gets.
func TestVaultAccountNamesTheTrustValues(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public()}
	srv := api.NewServer(cfg, st)
	user := loginAs(t, srv, st, "trust", "user")
	d := linkSigned(t, srv, user, api.DeviceOriginForTest(srv))
	names := []string{"witness_key", "seen_witness_key", "deployment", "notice_keys", "identity_origin"}
	same := func(srv *api.Server, set bool) {
		t.Helper()
		var browser, device map[string]any
		for out, w := range map[*map[string]any]*httptest.ResponseRecorder{
			&browser: send(t, srv, "GET", "/api/vault/config", "", user, ""),
			&device:  serve(srv, d.request("GET", "/api/vault/account", nil)),
		} {
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), out) != nil {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
		}
		if len(device) != len(names)+2 || device["user_id"] == "" || device["org_id"] != drive.DefaultOrg {
			t.Errorf("account: %v", device)
		}
		for _, name := range names {
			got, ok := device[name]
			if !ok || !reflect.DeepEqual(got, browser[name]) {
				t.Errorf("%s: %v, a browser gets %v", name, got, browser[name])
			}
			if full := got != "" && fmt.Sprint(got) != "[]"; name != "witness_key" && full != set {
				t.Errorf("%s: %v", name, got)
			}
		}
	}
	same(srv, false)
	cfg.Vault.SeenWitness, cfg.Vault.SeenWitnessURL = vaultSigningKey(t).Public(), "https://seen.example.test"
	cfg.Vault.WitnessURL, cfg.Vault.Deployment = "https://witness.example.test", "deployment-1"
	cfg.Vault.RestoreKeys = []*hybridsig.PublicKey{vaultSigningKey(t).Public(), vaultSigningKey(t).Public()}
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer = true, "https://id.example.test"
	same(api.NewServer(cfg, st), true)
}

// TestVaultSeenWitnessRelay: the seen-heads witness has its own relay, to its own host, only
// for signed devices, and only when it is configured.
func TestVaultSeenWitnessRelay(t *testing.T) {
	hits := map[string]string{}
	var mu sync.Mutex
	host := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits[name] = r.Method + " " + r.URL.Path
			mu.Unlock()
			io.WriteString(w, name)
		}))
	}
	feed, seen := host("feed"), host("seen")
	defer feed.Close()
	defer seen.Close()
	_, st, cfg := setupTestServer(t)
	cfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), WitnessURL: feed.URL}
	srv := api.NewServer(cfg, st)
	user := loginAs(t, srv, st, "seenrelay", "user")
	d := linkSigned(t, srv, user, api.DeviceOriginForTest(srv))
	signing, recipient := mustHybrid(t), mustAge(t)
	key := drive.VaultKey{Recipient: recipient.Recipient().String(), Signing: signing.Public().Bytes()}
	if out := serve(srv, d.request("PUT", "/api/vault-keys", vaultJSON(key))); out.Code != 204 {
		t.Fatalf("enroll: %d %s", out.Code, out.Body)
	}
	log := vaultclient.SeenLog(st.Drive().LocalOrg(), "usr_seenrelay", key.Fingerprint(), 0)
	if out := serve(srv, d.request("GET", "/api/vault-seen-witness/"+log, nil)); out.Code != 404 {
		t.Fatalf("a seen-heads relay without a seen-heads witness: %d", out.Code)
	}
	cfg.Vault.SeenWitness, cfg.Vault.SeenWitnessURL = vaultSigningKey(t).Public(), seen.URL
	srv = api.NewServer(cfg, st)
	if out := serve(srv, d.request("POST", "/api/vault-seen-witness/"+log, []byte(`[]`), "Content-Type", "application/json")); out.Code != 200 || out.Body.String() != "seen" {
		t.Fatalf("seen-heads relay: %d %s", out.Code, out.Body)
	}
	r := httptest.NewRequest("GET", "/api/vault-seen-witness/"+log, nil)
	r.AddCookie(user)
	if out := serve(srv, r); out.Code != 401 {
		t.Errorf("a session cookie reached the seen-heads witness: %d", out.Code)
	}
	if out := serve(srv, d.request("GET", "/api/vault-seen-witness/"+strings.ToUpper(log), nil)); out.Code/100 == 2 {
		t.Errorf("an invalid log reached the seen-heads witness: %d", out.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if hits["seen"] != "POST /v1/logs/"+log || hits["feed"] != "" {
		t.Fatalf("relayed %v", hits)
	}
}

// TestVaultWitnessRelay: only signed vault devices reach the witness, by a strict log ID, with
// the body and Content-Type alone, bounded both ways, no redirects and a timeout.
func TestVaultWitnessRelay(t *testing.T) {
	var mu sync.Mutex
	var seen []*http.Request
	var bodies []string
	reply, status, redirected, mode := `{"checkpoint":1}`, 200, false, ""
	witness := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen, bodies = append(seen, r), append(bodies, string(data))
		mu.Unlock()
		switch {
		case r.URL.Path == "/elsewhere":
			redirected = true
		case mode == "redirect":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
			return
		case mode == "slow":
			time.Sleep(300 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "witness=1")
		w.Header().Set("X-Witness", "1")
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	defer witness.Close()
	v := newUploadVault(t)
	v.cfg.Vault.WitnessURL = witness.URL
	srv := api.NewServer(v.cfg, v.st)
	user := loginAsExisting(t, srv, v.st, "upmgr")
	app := api.DeviceOriginForTest(srv)
	browser := linkBrowser(t, srv, user, app)
	native := v.mgrA
	log := v.receipts[0].Log
	call := func(d *signer, method, l string, body []byte, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		if d == nil {
			r := httptest.NewRequest(method, "/api/vault-witness/"+l, strings.NewReader(string(body)))
			r.AddCookie(user)
			return serve(srv, r)
		}
		return serve(srv, d.request(method, "/api/vault-witness/"+l, body, append(headers, "KyDrive-Vault", v.head.Vault)...))
	}

	out := call(browser, "GET", log, nil, "Origin", app, "Cookie", "ky_session=x")
	if out.Code != 200 || out.Body.String() != reply || out.Header().Get("Content-Type") != "application/json" ||
		out.Header().Get("Set-Cookie") != "" || out.Header().Get("X-Witness") != "" {
		t.Fatalf("relayed read: %d %q %v", out.Code, out.Body, out.Header())
	}
	out = call(native, "POST", log, []byte(`[{"r":1}]`), "Content-Type", "application/json", "X-Extra", "1")
	if out.Code != 200 {
		t.Fatalf("relayed advance: %d %s", out.Code, out.Body)
	}
	mu.Lock()
	for i, r := range seen {
		if r.URL.Path != "/v1/logs/"+log || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" ||
			r.Header.Get("Origin") != "" || r.Header.Get("KyDrive-Signature") != "" || r.Header.Get("X-Extra") != "" {
			t.Errorf("witness request %d: %s %v", i, r.URL.Path, r.Header)
		}
	}
	if len(seen) != 2 || seen[1].Method != "POST" || seen[1].Header.Get("Content-Type") != "application/json" || bodies[1] != `[{"r":1}]` {
		t.Fatalf("witness saw %d requests, last %v %q", len(seen), seen[len(seen)-1].Header, bodies[len(bodies)-1])
	}
	seen = nil
	mu.Unlock()

	status = 409
	if out := call(native, "GET", log, nil); out.Code != 409 || out.Body.String() != reply {
		t.Fatalf("witness refusal not relayed: %d", out.Code)
	}
	status = 200
	for _, bad := range []string{strings.ToUpper(log), log[:63], log + "a", "..", strings.Repeat("g", 64), "%2e%2e%2f" + log[:55]} {
		if out := call(native, "GET", bad, nil); out.Code/100 == 2 {
			t.Errorf("log %q: %d", bad, out.Code)
		}
	}
	for _, refused := range []*httptest.ResponseRecorder{
		call(nil, "GET", log, nil),
		call(browser, "GET", log, nil, "Origin", evilOrigin),
		call(native, "GET", log, nil, "Origin", app),
	} {
		if refused.Code != 401 {
			t.Errorf("an unsigned or foreign caller reached the witness: %d", refused.Code)
		}
	}
	if out := call(native, "POST", log, []byte(strings.Repeat("x", 1<<20+1))); out.Code != 413 {
		t.Errorf("an oversized advance: %d", out.Code)
	}
	reply = strings.Repeat("y", 1<<20+1)
	if out := call(native, "GET", log, nil); out.Code != 502 {
		t.Errorf("an oversized witness answer: %d", out.Code)
	}
	reply = `{}`
	mode = "redirect"
	if out := call(native, "GET", log, nil); out.Code != 502 || redirected {
		t.Errorf("a redirect was followed: %d %v", out.Code, redirected)
	}
	defer api.SetWitnessTimeoutForTest(100 * time.Millisecond)()
	mode = "slow"
	if out := call(native, "GET", log, nil); out.Code != 502 {
		t.Errorf("a slow witness: %d", out.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, r := range seen {
		if !validLogPath(r.URL.Path) {
			t.Errorf("an invalid log reached the witness: %s", r.URL.Path)
		}
	}

	// Without a witness URL there is no relay.
	srv2, st2, _ := vaultWebServer(t, "")
	d := linkSigned(t, srv2, loginAs(t, srv2, st2, "norelay", "user"), api.DeviceOriginForTest(srv2))
	if out := serve(srv2, d.request("GET", "/api/vault-witness/"+log, nil)); out.Code != 404 {
		t.Errorf("relay without a witness: %d", out.Code)
	}
}

// TestWitnessRelaysServeOnlyTheCallersLogs: one witness holds every organization's logs, so each relay
// passes on only those of a folder the caller belongs to, or of their own record. Nothing else reaches it.
func TestWitnessRelaysServeOnlyTheCallersLogs(t *testing.T) {
	var asked atomic.Int32
	witness := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1) }))
	defer witness.Close()
	v := newWorkspaceVault(t, "manager", "editor")
	v.cfg.Vault.WitnessURL = witness.URL
	v.cfg.Vault.SeenWitness, v.cfg.Vault.SeenWitnessURL = vaultSigningKey(t).Public(), witness.URL
	v.srv = api.NewServer(v.cfg, v.st)
	stranger := linkSigned(t, v.srv, loginAs(t, v.srv, v.st, "upother", "user"), api.DeviceOriginForTest(v.srv))
	ask := func(what string, d *signer, path string, want int, headers ...string) {
		t.Helper()
		for method, body := range map[string][]byte{"GET": nil, "POST": []byte(`[]`)} {
			before := asked.Load()
			out := serve(v.srv, d.request(method, path, body, headers...))
			if reached := asked.Load() != before; out.Code != want || reached != (want == 200) {
				t.Errorf("%s, %s: %d, want %d; reached the witness: %v", method, what, out.Code, want, reached)
			}
		}
	}
	members, at := v.receipts[0].Log, "/api/vault-witness/"
	mine := []string{"KyDrive-Vault", v.head.Vault}
	for who, d := range map[string]*signer{"manager": v.mgrA, "editor": v.ed} {
		ask(who+", the members", d, at+members, 200, mine...)
		ask(who+", the first epoch", d, at+vault.FeedLog(members, 0), 200, mine...)
		ask(who+", the epoch after the last", d, at+vault.FeedLog(members, vault.MaxFeedEpochs), 200, mine...)
		ask(who+", no epoch", d, at+vault.FeedLog(members, vault.MaxFeedEpochs+1), 404, mine...)
		ask(who+", another log", d, at+strings.Repeat("ab", 32), 404, mine...)
		ask(who+", another folder", d, at+members, 404, "KyDrive-Vault", uuid.NewString())
		ask(who+", an old page", d, at+members, 400)
	}
	ask("no member, the members", stranger, at+members, 404, mine...)
	ask("no member, the feed", stranger, at+vault.FeedLog(members, 0), 404, mine...)

	// Without access to the workspace a member still reads the members, and nothing of the files.
	v.bind(v.mgrA, v.head.Vault, v.ws, 204)
	ask("in the workspace, the feed", v.ed, at+vault.FeedLog(members, 0), 200, mine...)
	v.group("team-editors", "usr_upzed", "")
	ask("no access any more, the members", v.ed, at+members, 200, mine...)
	ask("no access any more, the feed", v.ed, at+vault.FeedLog(members, 0), 403, mine...)
	v.remove()
	ask("removed, the members", v.ed, at+members, 404, mine...)
	ask("removed, the feed", v.ed, at+vault.FeedLog(members, 0), 404, mine...)

	own := func(user, print string, index int64) string {
		return "/api/vault-seen-witness/" + vaultclient.SeenLog(v.org, user, print, index)
	}
	for _, index := range []int64{0, 7, 4095} {
		ask(fmt.Sprintf("their own record, log %d", index), v.ed, own("usr_upzed", v.edPrint, index), 200)
	}
	// The page checks what came before a new account key against the record under the earlier one.
	if _, err := testdb.Open(t, v.cfg.Database).ExecContext(t.Context(), `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,key_fingerprint) VALUES(?,?,1,'{}','earlier')`, v.org, "usr_upzed"); err != nil {
		t.Fatal(err)
	}
	ask("their record under an earlier key", v.ed, own("usr_upzed", "earlier", 3), 200)
	ask("another person's earlier record", v.mgrA, own("usr_upzed", "earlier", 3), 404)
	ask("no log of it", v.ed, own("usr_upzed", v.edPrint, 4096), 404)
	ask("another person's record", v.ed, own("usr_upmgr", v.mgrPrint, 0), 404)
	ask("no key yet", stranger, own("usr_upother", v.edPrint, 0), 404)
}

func validLogPath(p string) bool {
	l, ok := strings.CutPrefix(p, "/v1/logs/")
	return ok && len(l) == 64 && strings.Trim(l, "0123456789abcdef") == ""
}
