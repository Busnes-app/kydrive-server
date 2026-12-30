package api_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

type vaultFeedPage struct {
	Entries []vault.FeedEntry `json:"entries"`
	Tree    vault.TreeHead    `json:"tree"`
	Next    int64             `json:"next"`
	More    bool              `json:"more"`
}

type vaultTreePage struct {
	Items []vault.TreeItem `json:"items"`
	Tree  vault.TreeHead   `json:"tree"`
	Feed  int64            `json:"feed"`
	Next  string           `json:"next"`
}

func (v *uploadVault) feed(d *signer) vaultFeedPage {
	v.t.Helper()
	var page vaultFeedPage
	if err := json.Unmarshal(v.call(d, "GET", "/api/vaults/"+v.head.Vault+"/feed", nil, 200).Body.Bytes(), &page); err != nil {
		v.t.Fatal(err)
	}
	return page
}

func (v *uploadVault) snapshot(d *signer) vaultTreePage {
	v.t.Helper()
	var page vaultTreePage
	if err := json.Unmarshal(v.call(d, "GET", "/api/vaults/"+v.head.Vault+"/tree", nil, 200).Body.Bytes(), &page); err != nil {
		v.t.Fatal(err)
	}
	return page
}

// create places an item as the manager, with a name tag the test chooses.
func (v *uploadVault) create(kind, item, parent, tag string, want int) {
	v.t.Helper()
	v.post(v.mgrA, v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: kind, Parent: parent,
		Name: []byte("sealed"), Tag: vault.Digest([]byte(tag))}, item), want)
}

func (v *uploadVault) move(item, parent, tag string, want int) {
	v.t.Helper()
	v.post(v.mgrA, v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Move, Kind: v.kindOf(item), Parent: parent,
		Name: []byte("sealed"), Tag: vault.Digest([]byte(tag))}, item), want)
}

func (v *uploadVault) kindOf(item string) string {
	if v.count(`SELECT COUNT(*) FROM drive_vault_file_states WHERE file_id=? AND kind='folder'`, item) == 1 {
		return vault.FolderItem
	}
	return vault.FileItem
}

func (v *uploadVault) state(kind, item, action string, want int) {
	v.t.Helper()
	v.post(v.mgrA, v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: action, Kind: kind}, item), want)
}

// demote makes the editor a reader.
func (v *uploadVault) demote() {
	v.t.Helper()
	v.setRole(vault.Reader)
}

// setRole gives the editor a role, rotating the key as every role change does.
func (v *uploadVault) setRole(role string) {
	v.t.Helper()
	next := mustAge(v.t)
	r := v.head
	r.Sequence, r.Previous, r.Change, r.Target, r.Signature = v.head.Sequence+1, v.head.Link().Hash(), "role", "usr_upzed", nil
	r.State = vault.State{Generation: v.head.State.Generation + 1, Recipient: next.Recipient().String(),
		Previous: v.wrap(next, v.gen.String()), NameIndex: v.wrap(next, "index3"),
		Members: []vault.Member{
			{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: v.wrap(v.mgrAge, next.String())},
			{User: "usr_upzed", Fingerprint: v.edPrint, Role: role, Wrap: v.wrap(v.edAge, next.String())},
		}}
	v.commit(r)
	v.gen = next
}

// TestVaultTreeRules: folders nest, live names are unique per folder, a folder never moves
// into its own subtree, and a folder's trash covers its subtree until restored or purged.
func TestVaultTreeRules(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	a, b, f, g := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	v.create(vault.FolderItem, a, "", "a", 204)
	v.create(vault.FolderItem, b, a, "b", 204)
	v.create(vault.FileItem, f, b, "f", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 1, v.seal([]byte("inside")))
	v.create(vault.FileItem, g, "", "a", 409)               // a live name at the root
	v.create(vault.FileItem, g, uuid.NewString(), "g", 404) // no such folder
	v.create(vault.FolderItem, f, "", "f2", 409)            // an existing item
	v.create(vault.FileItem, g, f, "g", 404)                // a file is no folder
	v.move(a, b, "a", 409)                                  // into its own subtree
	v.move(f, "", "a", 409)                                 // onto a live name
	v.move(f, "", "f", 204)
	v.move(f, b, "f", 204)

	// Trash of a covers b and f: no version, statement or new item inside it.
	v.state(vault.FolderItem, a, vault.Trash, 204)
	late := v.seal([]byte("late"))
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, f, 2, vault.Digest(late), int64(len(late))), 409)
	v.state(vault.FileItem, f, vault.Trash, 409)
	v.move(f, "", "f", 409)
	v.create(vault.FileItem, g, b, "g", 409)
	v.create(vault.FolderItem, g, "", "a", 204) // a trashed name is free
	v.state(vault.FolderItem, a, vault.Restore, 409)
	v.state(vault.FolderItem, g, vault.Trash, 204)
	v.state(vault.FolderItem, a, vault.Restore, 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, late)

	// Purging a trashed folder purges its subtree and frees its quota and blobs.
	v.state(vault.FolderItem, a, vault.Trash, 204)
	blobs := blobFiles(t, v.cfg.Database.DataDir)
	v.state(vault.FolderItem, a, vault.Purge, 204)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 0 || blobFiles(t, v.cfg.Database.DataDir) != blobs-2 {
		t.Fatalf("folder purge kept %d versions", n)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_file_states WHERE state='purged'`); n != 3 {
		t.Fatalf("%d items purged, want 3", n)
	}
	v.state(vault.FolderItem, a, vault.Restore, 404)
	snap := v.snapshot(v.ed)
	if len(snap.Items) != 1 || snap.Items[0].ID != g || snap.Items[0].State != "trashed" || snap.Tree != v.tree {
		t.Fatalf("snapshot %+v", snap)
	}
	if err := snap.Items[0].Placement.Verify(v.mgrKey.Public()); err != nil {
		t.Fatal(err)
	}

	// The trash age purges a trashed folder's subtree.
	c, h := uuid.NewString(), uuid.NewString()
	v.create(vault.FolderItem, c, "", "c", 204)
	v.create(vault.FileItem, h, c, "h", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, h, 1, v.seal([]byte("aged")))
	v.state(vault.FolderItem, c, vault.Trash, 204)
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vault_file_states SET at=at-31*86400 WHERE file_id=?`, c); err != nil {
		t.Fatal(err)
	}
	purged, err := v.st.Drive().ApplyVaultRetention(t.Context(), time.Now(), 30)
	if err != nil || len(purged) != 1 || v.count(`SELECT COUNT(*) FROM drive_vault_file_states WHERE file_id=? AND state='purged'`, h) != 1 {
		t.Fatalf("retention purged %v, %v", purged, err)
	}
	var gone struct{ Items []string }
	w := v.call(v.ed, "GET", "/api/vaults/"+v.head.Vault+"/purged", nil, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &gone); err != nil || len(gone.Items) != 5 || !slices.Contains(gone.Items, c) || !slices.Contains(gone.Items, h) || slices.Contains(gone.Items, g) {
		t.Fatalf("purged items %v, %v", gone.Items, err)
	}

	// The feed holds every accepted statement and version, in commit order.
	page := v.feed(v.ed)
	ops, versions := 0, 0
	for i, e := range page.Entries {
		if e.Seq != int64(i+1) {
			t.Fatalf("entry %d has seq %d", i, e.Seq)
		}
		if e.Op != nil {
			ops++
		} else {
			versions++
		}
	}
	if int64(ops) != v.tree.Sequence || versions != 3 || page.Tree != v.tree || page.More {
		t.Fatalf("feed %d ops, %d versions, tree %+v", ops, versions, page.Tree)
	}
}

// TestVaultTreeRefusals: the server refuses a forged or altered statement, a statement that
// does not extend the tree head (a replay or a fork), a cross-vault statement, a non-member
// and a demoted member.
func TestVaultTreeRefusals(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	f := uuid.NewString()
	created := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FileItem}, f)
	v.post(v.mgrA, created, 204)

	// Forged: the editor signs a rename naming the manager; a renamed statement after signing.
	rename := vault.Deletion{Action: vault.Move, Kind: vault.FileItem, Name: []byte("sealed"), Tag: vault.Digest([]byte("x"))}
	v.post(v.mgrA, v.op("usr_upmgr", v.edKey, rename, f), 400)
	altered := v.op("usr_upmgr", v.mgrKey, rename, f)
	altered.Name = []byte("other name")
	v.post(v.mgrA, altered, 400)

	// Two statements built on one head: one wins, the other must be rebuilt.
	one, two := v.op("usr_upmgr", v.mgrKey, rename, f), v.op("usr_upzed", v.edKey, rename, f)
	v.post(v.mgrA, one, 204)
	v.post(v.ed, two, 409)
	// Replays: the head statement again changes nothing; an older one is refused.
	v.post(v.mgrA, one, 204)
	if page := v.feed(v.mgrA); len(page.Entries) != 2 || page.Tree != v.tree {
		t.Fatalf("a retried statement changed the feed: %+v", page)
	}
	v.post(v.mgrA, created, 409)
	// A fresh statement reusing a nonce.
	reuse := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Trash, Kind: vault.FileItem}, f)
	reuse.Nonce = one.Nonce
	reuse, _ = reuse.Sign(v.mgrKey)
	v.post(v.mgrA, reuse, 409)
	// S1's unchained statement.
	unchained, _ := (vault.Deletion{Document: reuse.Document, Action: vault.Trash, Nonce: vault.Digest([]byte("s1"))}).Sign(v.mgrKey)
	v.apply(v.mgrA, unchained, 400)

	// Cross-vault: a statement for another vault, at this vault's path or its own.
	other := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Trash, Kind: vault.FileItem}, f)
	other.Vault = uuid.NewString()
	other, _ = other.Sign(v.mgrKey)
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/items/"+f, vaultJSON(map[string]any{"op": other, "checkpoint": v.cp}), 400)
	v.call(v.mgrA, "POST", "/api/vaults/"+other.Vault+"/items/"+f, vaultJSON(map[string]any{"op": other, "checkpoint": v.cp}), 404)

	// A non-member reads and writes nothing.
	out := linkSigned(t, v.srv, loginAs(t, v.srv, v.st, "upout", "user"), api.DeviceOriginForTest(v.srv))
	v.call(out, "GET", "/api/vaults/"+v.head.Vault+"/feed", nil, 404)
	v.call(out, "GET", "/api/vaults/"+v.head.Vault+"/tree", nil, 404)
	v.post(out, v.op("usr_upout", v.mgrKey, vault.Deletion{Action: vault.Trash, Kind: vault.FileItem}, f), 404)

	// A demoted member's statement is refused; they still read the feed.
	v.post(v.ed, v.op("usr_upzed", v.edKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)
	v.demote()
	v.post(v.ed, v.op("usr_upzed", v.edKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 403)
	v.feed(v.ed)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_feed WHERE kind='op'`); int64(n) != v.tree.Sequence {
		t.Fatalf("%d statements in the feed, tree at %d", n, v.tree.Sequence)
	}
}

// TestVaultRoutesCarryNoPlaintextDigest: the server never learns a vault file's plaintext, so
// no vault route can return its SHA-256 (whole-drive E2E decisions, section 4). Every route a
// member reads is checked for the plaintext digest in hex and base64.
func TestVaultRoutesCarryNoPlaintextDigest(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	plain := []byte("a file whose equality must not leak")
	sum := sha256.Sum256(plain)
	leaks := []string{hex.EncodeToString(sum[:]), strings.ToUpper(hex.EncodeToString(sum[:])),
		base64.StdEncoding.EncodeToString(sum[:]), base64.RawURLEncoding.EncodeToString(sum[:])}
	file := uuid.NewString()
	v.place(file)
	body := v.seal(plain)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, body)
	r := v.revision("usr_upmgr", v.mgrKey, file, 2, vault.Digest(body), int64(len(body)))
	v.call(v.mgrA, "PUT", "/api/vaults/"+r.Vault+"/files/"+file+"/versions/2", body, 204,
		"KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Content-SHA256", r.Digest)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 1), 204)
	id := v.head.Vault
	cipher := false
	for _, path := range []string{
		"/api/vaults/" + id + "/feed", "/api/vaults/" + id + "/tree", "/api/vaults/" + id + "/deletions",
		"/api/vaults/" + id + "/records", "/api/vaults/" + id + "/files/" + file + "/versions/latest",
		"/api/vaults/" + id + "/files/" + file + "/versions/2",
	} {
		w := v.call(v.mgrB, "GET", path, nil, 200)
		var all strings.Builder
		all.WriteString(w.Body.String())
		for name, values := range w.Header() {
			all.WriteString(name + ":" + strings.Join(values, ",") + "\n")
			for _, value := range values {
				if decoded, err := base64.RawURLEncoding.DecodeString(value); err == nil {
					all.Write(decoded)
				}
			}
		}
		for _, leak := range leaks {
			if strings.Contains(all.String(), leak) {
				t.Fatalf("%s returns the plaintext digest", path)
			}
		}
		cipher = cipher || strings.Contains(all.String(), vault.Digest(body))
	}
	if !cipher {
		t.Fatal("no route returned the ciphertext digest, so the scan proves nothing")
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE digest=?`, leaks[0]); n != 0 {
		t.Fatal("the version catalogue stores the plaintext digest")
	}
}

// TestVaultS1RowsArePlaceable: a file S1 trashed or restored before schema 38 has an unplaced
// row. A member's create places it, live, like any unplaced file; a file S1 purged stays purged.
func TestVaultS1RowsArePlaceable(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	trashed, restored, purged := uuid.NewString(), uuid.NewString(), uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, trashed, 1, v.seal([]byte("s1 trashed")))
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, restored, 1, v.seal([]byte("s1 restored")))
	db := testdb.Open(t, v.cfg.Database)
	for file, state := range map[string]string{trashed: "trashed", restored: "live", purged: "purged"} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES(?,?,?,?,0,'{}')`,
			drive.DefaultOrg, v.head.Vault, file, state); err != nil {
			t.Fatal(err)
		}
	}
	v.create(vault.FileItem, trashed, "", "t", 204)
	v.create(vault.FileItem, restored, "", "r", 204)
	v.create(vault.FileItem, purged, "", "p", 409)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_file_states WHERE kind='file' AND state='live'`); n != 2 {
		t.Fatalf("%d S1 files placed live, want 2", n)
	}
	v.state(vault.FileItem, trashed, vault.Trash, 204)
}

// TestVaultMoveDepthLimit: no create or move makes a path of more than 256 folders, counting a
// placed folder itself and the folder levels under it; a file still fits at the deepest folder.
func TestVaultMoveDepthLimit(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	db := testdb.Open(t, v.cfg.Database)
	parent := ""
	for range 256 {
		id := uuid.NewString()
		if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement,kind,parent,tag,placement)
VALUES(?,?,?,'live',0,'{}','folder',?,?,'{}')`, drive.DefaultOrg, v.head.Vault, id, parent, vault.Digest([]byte(id))); err != nil {
			t.Fatal(err)
		}
		parent = id
	}
	folder, file := uuid.NewString(), uuid.NewString()
	v.create(vault.FolderItem, folder, "", "x", 204)
	v.create(vault.FileItem, file, folder, "y", 204)
	v.move(folder, parent, "x", 409)
	v.move(file, parent, "y", 204)
	v.create(vault.FolderItem, uuid.NewString(), parent, "z", 409) // a 257th folder
	v.create(vault.FileItem, uuid.NewString(), parent, "w", 204)
}

// TestVaultMoveDepthCountsPurged: purged folders still count toward the path limit. The trash
// age purges without a statement, so members' trees cannot tell a purged folder from a trashed
// one, and the server must count both to agree with them.
func TestVaultMoveDepthCountsPurged(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	db := testdb.Open(t, v.cfg.Database)
	insert := func(id, parent, state string) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement,kind,parent,tag,placement)
VALUES(?,?,?,?,0,'{}','folder',?,?,'{}')`, drive.DefaultOrg, v.head.Vault, id, state, parent, vault.Digest([]byte(id))); err != nil {
			t.Fatal(err)
		}
	}
	parent := ""
	for range 255 {
		id := uuid.NewString()
		insert(id, parent, "live")
		parent = id
	}
	folder := uuid.NewString()
	v.create(vault.FolderItem, folder, "", "x", 204)
	insert(uuid.NewString(), folder, "purged")
	v.move(folder, parent, "x", 409)
}

// TestVaultFeedPacked: a long page goes out packed to who asks for it, with the same content, and
// an account that asks for very many gets them as they are.
func TestVaultFeedPacked(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	path := "/api/vaults/" + v.head.Vault + "/feed"
	page := func(query, accept string) (*httptest.ResponseRecorder, []byte) {
		t.Helper()
		rec := v.call(v.ed, "GET", path+query, nil, 200, "Accept-Encoding", accept)
		if got := rec.Header().Values("Vary"); !slices.Contains(got, "Accept-Encoding") || !slices.Contains(got, "Origin") {
			t.Errorf("Vary %q", got)
		}
		if rec.Header().Get("Content-Encoding") == "" {
			return rec, rec.Body.Bytes()
		}
		z, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(z)
		if err != nil {
			t.Fatal(err)
		}
		return rec, data
	}
	if _, body := page("", "gzip"); !bytes.Contains(body, []byte(`"entries":[],`)) {
		t.Fatalf("an empty feed: %s", body)
	}
	for i := range 16 {
		v.create(vault.FolderItem, uuid.NewString(), "", fmt.Sprint(i), 204)
	}
	plain, want := page("", "")
	packed, got := page("", "gzip, br")
	small, _ := page("?after=1", "gzip")
	if plain.Header().Get("Content-Encoding") != "" || packed.Header().Get("Content-Encoding") != "gzip" || small.Header().Get("Content-Encoding") != "" || !bytes.Equal(got, want) {
		t.Fatalf("encodings %q, %q, %q; same content %v", plain.Header().Get("Content-Encoding"), packed.Header().Get("Content-Encoding"), small.Header().Get("Content-Encoding"), bytes.Equal(got, want))
	}
	if packed.Header().Get("Content-Type") != "application/json" || packed.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers %v", packed.Header())
	}
	var out struct {
		Entries []vault.FeedEntry `json:"entries"`
		Tree    vault.TreeHead    `json:"tree"`
		Next    int64             `json:"next"`
		More    *bool             `json:"more"`
		Feed    *bool             `json:"restored"`
		Members *bool             `json:"membership_restored"`
	}
	d := json.NewDecoder(bytes.NewReader(got))
	d.DisallowUnknownFields()
	if err := d.Decode(&out); err != nil || len(out.Entries) != 16 || out.Tree.Sequence != 16 || out.Next != 16 || out.More == nil || out.Feed == nil || out.Members == nil {
		t.Fatalf("page %+v, %v", out, err)
	}
	for range 200 {
		if rec, _ := page("", "gzip"); rec.Header().Get("Content-Encoding") == "" {
			if other := v.call(v.mgrA, "GET", path, nil, 200, "Accept-Encoding", "gzip"); other.Header().Get("Content-Encoding") != "gzip" {
				t.Error("one account used up another's packed pages")
			}
			return
		}
	}
	t.Error("an account's packed pages have no end")
}
