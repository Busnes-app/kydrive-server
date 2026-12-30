package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

const peopleFolders = "/api/drive/people-folders"

// folderName is a name for the folder of record, signed by the manager; the server never reads it.
func (v *uploadVault) folderName(record vault.Record, name string) vault.FolderName {
	v.t.Helper()
	log := record.Link().Hash()
	if len(v.receipts) > 0 && record.Sequence > 1 {
		log = v.receipts[0].Log
	}
	n, err := vault.FolderName{Document: vault.Document{Org: record.Org, Vault: record.Vault, File: record.Vault, Generation: record.State.Generation,
		Head: vault.Head{Log: log, Sequence: record.Sequence, Hash: record.Link().Hash()}, Signer: "usr_upmgr"}, Name: []byte(name)}.Sign(v.mgrKey)
	if err != nil {
		v.t.Fatal(err)
	}
	return n
}

// folders is what d's owner sees in the list.
func (v *uploadVault) folders(d *signer) []drive.PeopleFolder {
	v.t.Helper()
	var out struct{ Folders []drive.PeopleFolder }
	if err := json.Unmarshal(v.call(d, "GET", peopleFolders, nil, 200).Body.Bytes(), &out); err != nil {
		v.t.Fatal(err)
	}
	return out.Folders
}

// states is each member's role and state.
func (v *uploadVault) states(d *signer) string {
	v.t.Helper()
	var out struct{ Members []drive.PeopleMember }
	if err := json.Unmarshal(v.call(d, "GET", peopleFolders+"/"+v.head.Vault+"/members", nil, 200).Body.Bytes(), &out); err != nil {
		v.t.Fatal(err)
	}
	var s []string
	for _, m := range out.Members {
		s = append(s, m.User+"="+m.Role+"/"+m.State)
	}
	return strings.Join(s, " ")
}

// coded sends a request that must be refused with 409 and this code.
func (v *uploadVault) coded(code string, d *signer, method, path string, body []byte, headers ...string) {
	v.t.Helper()
	var out struct{ Code string }
	if err := json.Unmarshal(v.call(d, method, path, body, 409, headers...).Body.Bytes(), &out); err != nil || out.Code != code {
		v.t.Fatalf("%s %s: code %q, want %q", method, path, out.Code, code)
	}
}

// erasureAsked records that KyIdentity's list asks for user's erasure, which EraseMembers has yet to do.
func (v *uploadVault) erasureAsked(user string) {
	v.t.Helper()
	execSQL(v.t, v, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-`+user+`' WHERE id='`+user+`'`,
		`INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-`+user+`','`+v.org+`',1)`,
		`INSERT INTO server_settings(key,value,updated_at) VALUES('`+drive.OrgsFreshUntil+`',CAST(unixepoch()+86400 AS TEXT),CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`)
}

// erased erases user as KyIdentity's list asks.
func (v *uploadVault) erased(user string) []drive.OrgBlob {
	v.t.Helper()
	v.erasureAsked(user)
	blobs, err := v.st.Drive().EraseMembers(v.t.Context())
	if err != nil {
		v.t.Fatal(err)
	}
	if v.count(`SELECT COUNT(*) FROM users WHERE id='`+user+`'`) != 0 {
		v.t.Fatal(user + " is still here")
	}
	return blobs
}

// want compares some of what reads answered.
func (c *closedVault) want(when string, d *signer, want map[string]int) {
	c.t.Helper()
	got := c.reads(d)
	for name := range want {
		if got[name] != want[name] {
			c.t.Errorf("%s: %s answered %d, want %d", when, name, got[name], want[name])
		}
	}
	if c.t.Failed() {
		c.t.FailNow()
	}
}

var (
	files200 = map[string]int{"version": 200, "latest": 200, "tree": 200} // after a key change, when an open editor starts anew
	readable = map[string]int{"version": 200, "latest": 200, "tree": 200, "deletions": 200, "editor": 200, "check": 204, "session": 200}
	hidden   = map[string]int{"version": 404, "latest": 404, "tree": 404, "deletions": 404, "editor": 404, "check": 404, "session": 404, "relay read": 403, "relay write": 403, "checkpoint read": 403}
)

func newPeopleVault(t *testing.T) *closedVault {
	t.Helper()
	return newClosedVault(t, newHostedVault(t, vault.People))
}

// Whoever leaves gets nothing more, also in an editor that was open, and from then on nobody writes
// until a manager has made a new key without them. Everybody else goes on reading.
func TestLeavingAPeopleFolder(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	id := c.head.Vault
	at, folder := "/api/vaults/"+id, peopleFolders+"/"+id
	c.expect("before", c.ed, false)
	if f := c.folders(c.ed); len(f) != 1 || f[0].ID != id || f[0].Role != vault.Editor || f[0].Members != 2 || f[0].Managers != 1 || f[0].Due {
		t.Fatalf("the list: %+v", f)
	}
	mgrEdit, code := c.doc.lease(c.mgrA, true)
	if code != 200 {
		t.Fatal("the manager's editor", code)
	}
	other, body := uuid.NewString(), c.seal([]byte("two"))
	c.create(vault.FileItem, other, "", "g", 204)
	revision := c.revision("usr_upmgr", c.mgrKey, other, 1, vault.Digest(body), int64(len(body)))
	running := c.open(c.mgrA, revision, 201)
	c.chunk(c.mgrA, running.ID, 0, body, running.Size, 204)

	c.coded("last_manager", c.mgrA, "POST", folder+"/leave", nil)
	c.call(c.ed, "DELETE", folder, nil, 403)
	for range 2 { // again changes nothing
		if got := c.call(c.ed, "POST", folder+"/leave", nil, 200).Body.String(); !strings.Contains(got, `"deleted":false`) {
			t.Fatal(got)
		}
	}
	c.want("who left", c.ed, hidden)
	for _, path := range []string{at + "/records", at + "/feed", folder + "/members", "/api/vault-witness/" + c.receipts[0].Log} {
		c.call(c.ed, "GET", path, nil, 404)
	}
	c.call(c.ed, "PUT", c.turnPath(uuid.NewString()), nil, 404)
	c.coded("key_change", c.mgrA, "PUT", c.turnPath(uuid.NewString()), nil)
	c.call(c.ed, "DELETE", folder, nil, 404)
	if f := c.folders(c.ed); len(f) != 0 {
		t.Fatalf("still listed: %+v", f)
	}
	c.want("who stays", c.mgrA, readable)
	if f := c.folders(c.mgrA); len(f) != 1 || !f[0].Due || f[0].Members != 1 {
		t.Fatalf("the manager's list: %+v", f)
	}
	if got := c.states(c.mgrA); got != "usr_upmgr=manager/active usr_upzed=editor/left" {
		t.Fatal(got)
	}
	if got := vaultRelayFixtureCheck(c.srv, mgrEdit, c.room, false); got != 204 {
		t.Fatalf("reading in an open editor: %d", got)
	}
	if got := vaultRelayFixtureCheck(c.srv, mgrEdit, c.room, true); got != 409 {
		t.Fatalf("writing in an open editor: %d", got)
	}
	c.call(c.mgrA, "POST", "/api/vault-uploads/"+running.ID+"/complete", nil, 404, "KyDrive-Vault-Revision", header(revision), "KyDrive-Vault-Checkpoint", header(c.cp))
	c.coded("key_change", c.mgrA, "POST", at+"/files/"+other+"/uploads", vaultJSON(map[string]any{"number": revision.Number, "size": revision.Size, "digest": revision.Digest}))
	c.coded("key_change", c.mgrA, "POST", c.doc.path()+"/editor/session", vaultJSON(map[string]any{"checkpoint": c.cp, "edit": true}))
	c.coded("key_change", c.mgrA, "PUT", folder+"/name", vaultJSON(c.folderName(c.head, "Other")))

	// No new key is wrapped for who left.
	next := mustAge(t)
	rotate := c.head
	rotate.Sequence, rotate.Previous, rotate.Change, rotate.Target, rotate.Signature = 3, c.head.Link().Hash(), "rotate", "", nil
	rotate.State = vault.State{Generation: 2, Recipient: next.Recipient().String(), Previous: c.wrap(next, c.gen.String()), NameIndex: c.wrap(next, "index2"), Members: slices.Clone(rotate.State.Members)}
	for i := range rotate.State.Members {
		rotate.State.Members[i].Wrap = c.wrap(c.mgrAge, next.String())
	}
	signed, err := vault.People.Sign(rotate, c.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	c.call(c.mgrA, "POST", at+"/records", vaultJSON(signed), 409)

	stale := c.folderName(c.head, "Old")
	c.remove()
	c.call(c.mgrA, "PUT", folder+"/name", vaultJSON(stale), 409)
	for what, change := range map[string]func(*vault.FolderName){"another signer's": func(n *vault.FolderName) { n.Signer = "usr_upzed" }, "an item's": func(n *vault.FolderName) { n.File = other }} {
		name := c.folderName(c.head, "Other")
		change(&name)
		name, err := name.Sign(c.mgrKey)
		if err != nil {
			t.Fatal(err)
		}
		if code := serve(c.srv, c.mgrA.request("PUT", folder+"/name", vaultJSON(name))).Code; code != 400 {
			t.Errorf("%s name: %d", what, code)
		}
	}
	if f := c.folders(c.mgrA); len(f) != 1 || f[0].Due || f[0].Members != 1 {
		t.Fatalf("after the key change: %+v", f)
	}
	c.put(c.mgrA, "usr_upmgr", c.mgrKey, other, 1, c.seal([]byte("two again")))
	c.call(c.mgrA, "PUT", folder+"/name", vaultJSON(c.folderName(c.head, "Other")), 204)
	c.want("who left, after the key change", c.ed, hidden)
}

// What was sealed for the old key and is still on its way ends with a new key, also if nobody left.
func TestANewKeyEndsUploads(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	body := v.seal([]byte("one"))
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body))), 201)
	v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
	v.remove()
	v.complete(v.mgrA, u.ID, 404)
}

// Whoever a manager took out writes nothing more: not what was under way, not a new version of a file
// that was theirs, and no change to any item, whichever list of members they sign for.
func TestRemovedMemberWritesNothing(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	at := "/api/vaults/" + v.head.Vault
	file, folder := uuid.NewString(), uuid.NewString()
	v.place(file)
	v.put(v.ed, "usr_upzed", v.edKey, file, 1, v.seal([]byte("theirs")))
	v.create(vault.FolderItem, folder, "", "f", 204)
	body := v.seal([]byte("late"))
	draftOf := func(item string, number int64) vault.Revision {
		return v.revision("usr_upzed", v.edKey, item, number, vault.Digest(body), int64(len(body)))
	}
	// One upload has all its parts, one only some.
	added, replaced := v.open(v.ed, draftOf(uuid.NewString(), 1), 201), v.open(v.ed, draftOf(file, 2), 201)
	v.chunk(v.ed, added.ID, 0, body, added.Size, 204)
	v.chunk(v.ed, replaced.ID, 0, body[:8], replaced.Size, 204)
	changes := func() map[string]vault.Deletion {
		op := func(d vault.Deletion, item string) vault.Deletion { return v.op("usr_upzed", v.edKey, d, item) }
		return map[string]vault.Deletion{
			"new folder": op(vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()),
			"rename":     op(vault.Deletion{Action: vault.Move, Kind: vault.FileItem}, file),
			"move":       op(vault.Deletion{Action: vault.Move, Kind: vault.FileItem, Parent: folder}, file),
			"trash":      op(vault.Deletion{Action: vault.Trash, Kind: vault.FileItem}, file),
			"purge":      op(vault.Deletion{Action: vault.Purge, Kind: vault.FileItem}, file),
		}
	}
	before, old := changes(), v.cp
	stored := func() [4]int {
		return [4]int{v.count(`SELECT COUNT(*) FROM drive_vault_versions`), v.count(`SELECT COUNT(*) FROM drive_vault_feed`),
			v.count(`SELECT COUNT(*) FROM drive_vault_file_states`), v.count(`SELECT COUNT(*) FROM drive_vault_uploads`)}
	}
	v.remove()
	was := stored()
	for when, signed := range map[string]map[string]vault.Deletion{"signed before": before, "signed after": changes()} {
		for what, d := range signed {
			for list, cp := range map[string]vault.Checkpoint{"the old list": old, "the new list": v.cp} {
				paths := map[string]any{"/items/" + d.File: map[string]any{"op": d, "checkpoint": cp}}
				if d.Action == vault.Trash || d.Action == vault.Purge {
					paths["/files/"+d.File+"/deletions"] = map[string]any{"deletion": d, "checkpoint": cp}
				}
				for path, in := range paths {
					if w := serve(v.srv, v.ed.request("POST", at+path, vaultJSON(in))); w.Code != 404 {
						t.Errorf("%s, %s, %s, %s: %d %s", what, when, list, path, w.Code, w.Body)
					}
				}
			}
		}
	}
	for what, r := range map[string]vault.Revision{"a new file": draftOf(uuid.NewString(), 1), "a new version": draftOf(file, 2)} {
		if w := serve(v.srv, v.ed.request("POST", at+"/files/"+r.File+"/uploads", draft(r))); w.Code != 404 {
			t.Errorf("%s: %d %s", what, w.Code, w.Body)
		}
	}
	v.chunk(v.ed, replaced.ID, 8, body[8:], replaced.Size, 404)
	for _, u := range []drive.VaultUpload{added, replaced} {
		for _, cp := range []vault.Checkpoint{old, v.cp} {
			v.call(v.ed, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, 404, "KyDrive-Vault-Revision", header(v.signed(u.ID)), "KyDrive-Vault-Checkpoint", header(cp))
		}
	}
	if now := stored(); now != was {
		t.Errorf("stored %v, was %v", now, was)
	}
}

// Two managers cannot both leave: the second one is the last.
func TestTheLastManagerStays(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	folder := peopleFolders + "/" + v.head.Vault
	ids := map[string]*age.HybridIdentity{"usr_upmgr": v.mgrAge, "usr_upzed": v.edAge}
	raise := func(user, role string) vault.Record {
		r, _ := v.reroling(user, role, ids)
		return r
	}
	v.commit(raise("usr_upzed", vault.Manager))
	// Nobody lowers their own role, or takes themself out, past the rule about the last manager.
	own, err := vault.People.Sign(raise("usr_upmgr", vault.Reader), v.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/records", vaultJSON(own), 403)
	for _, status := range []string{"inactive", drive.UserPaused} { // cannot manage it today
		execSQL(t, v, `UPDATE users SET status='`+status+`' WHERE id='usr_upzed'`)
		v.coded("last_manager", v.mgrA, "POST", folder+"/leave", nil)
	}
	execSQL(t, v, `UPDATE users SET status='active' WHERE id='usr_upzed'`)
	if f := v.folders(v.mgrA); len(f) != 1 || f[0].Managers != 2 {
		t.Fatalf("%+v", f)
	}
	v.call(v.mgrA, "POST", folder+"/leave", nil, 200)
	late, err := vault.People.Sign(raise("usr_upzed", vault.Editor), v.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/records", vaultJSON(late), 404)
	if f := v.folders(v.ed); len(f) != 1 || f[0].Managers != 1 {
		t.Fatalf("%+v", f)
	}
	// Alone in it, the last manager leaves and the folder goes.
	if got := v.call(v.ed, "POST", folder+"/leave", nil, 200).Body.String(); !strings.Contains(got, `"deleted":true`) {
		t.Fatal(got)
	}
}

// Of the last two people who leave at the same time, one is the last and takes the folder with them.
func TestTheLastTwoLeaveAtOnce(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	type left struct {
		deleted bool
		err     error
	}
	got := make(chan left, 2)
	go func() {
		deleted, err := v.st.Drive().LeavePeopleFolder(t.Context(), "usr_upzed", v.head.Vault)
		got <- left{deleted, err}
	}()
	// The manager tries until somebody else can manage it or nobody else is left.
	go func() {
		for {
			deleted, err := v.st.Drive().LeavePeopleFolder(t.Context(), "usr_upmgr", v.head.Vault)
			if !errors.Is(err, drive.ErrLastManager) {
				got <- left{deleted, err}
				return
			}
		}
	}()
	a, b := <-got, <-got
	if a.err != nil || b.err != nil || a.deleted == b.deleted {
		t.Fatalf("%+v %+v", a, b)
	}
}

// The folder outlives the erasure of its only manager, for reading. With the last person who can open
// it, it goes too: at once when they are erased, after the trash age when they leave.
func TestPeopleFolderAfterAnErasure(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	id := c.head.Vault
	folder := peopleFolders + "/" + id
	body := c.seal([]byte("two"))
	running := c.open(c.ed, c.revision("usr_upzed", c.edKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body))), 201)
	c.erased("usr_upmgr")
	c.complete(c.ed, running.ID, 404)
	c.want("without a manager", c.ed, readable)
	c.want("without a manager", c.ed, map[string]int{"relay read": 204, "relay write": 409})
	if f := c.folders(c.ed); len(f) != 1 || !f[0].Due || f[0].Members != 1 || f[0].Managers != 0 {
		t.Fatalf("%+v", f)
	}
	if got := c.states(c.ed); got != "usr_upmgr=manager/gone usr_upzed=editor/active" {
		t.Fatal(got)
	}
	if got := c.call(c.ed, "POST", folder+"/leave", nil, 200).Body.String(); !strings.Contains(got, `"deleted":true`) {
		t.Fatal(got)
	}
	c.want("deleted", c.ed, hidden)
	d := c.st.Drive()
	purge := func(at time.Time, days, want int) {
		t.Helper()
		blobs, err := d.PurgePeopleFolders(t.Context(), at, days)
		if err != nil || len(blobs) != want {
			t.Fatalf("purged %d blobs, want %d: %v", len(blobs), want, err)
		}
	}
	purge(time.Now().Add(29*24*time.Hour), 30, 0)
	purge(time.Now().Add(31*24*time.Hour), 0, 0) // no trash age: kept
	execSQL(t, c.uploadVault, `UPDATE drive_orgs SET status='suspended',seeded=0 WHERE id='`+c.org+`'`)
	purge(time.Now().Add(31*24*time.Hour), 30, 0)
	execSQL(t, c.uploadVault, `UPDATE drive_orgs SET status='active',seeded=1 WHERE id='`+c.org+`'`)
	purge(time.Now().Add(31*24*time.Hour), 30, 1)
	if n := c.count(`SELECT COUNT(*) FROM drive_vaults`) + c.count(`SELECT COUNT(*) FROM drive_people_members`); n != 0 {
		t.Fatalf("%d rows are left", n)
	}

	// An erasure that was only recorded counts from then on: nobody writes, and nobody else has a place.
	c = newPeopleVault(t)
	c.erasureAsked("usr_upmgr")
	c.want("erasure recorded", c.ed, map[string]int{"version": 200, "relay read": 204, "relay write": 409})
	if f, got := c.folders(c.ed), c.states(c.ed); len(f) != 1 || !f[0].Due || f[0].Members != 1 || f[0].Managers != 0 || got != "usr_upmgr=manager/gone usr_upzed=editor/active" {
		t.Fatalf("%+v %s", f, got)
	}
	if got := c.call(c.ed, "POST", peopleFolders+"/"+c.head.Vault+"/leave", nil, 200).Body.String(); !strings.Contains(got, `"deleted":true`) {
		t.Fatal(got)
	}

	// The manager is erased after the only other person left: nobody could open it any more.
	c = newPeopleVault(t)
	c.call(c.ed, "POST", peopleFolders+"/"+c.head.Vault+"/leave", nil, 200)
	if blobs := c.erased("usr_upmgr"); len(blobs) == 0 || c.count(`SELECT COUNT(*) FROM drive_vaults`) != 0 {
		t.Fatalf("a folder nobody can open is still here (%d blobs)", len(blobs))
	}
}

// A key that a restore lost comes back from the browser of any member once its owner is gone.
func TestGivenKeysOfTheGone(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	keys, key := "/api/vaults/"+c.head.Vault+"/keys", "/api/vault-keys/usr_upmgr"
	body := c.call(c.ed, "GET", key, nil, 200).Body.Bytes()
	give := []byte(`{"keys":[{"user":"usr_upmgr","key":` + string(body) + `}]}`)
	lose := `DELETE FROM drive_vault_user_keys WHERE user_id='usr_upmgr'`
	execSQL(t, c.uploadVault, lose)
	c.call(c.ed, "POST", keys, give, 204)
	c.call(c.ed, "GET", key, nil, 404) // their own browser enrolls it again
	c.erasureAsked("usr_upmgr")
	c.call(c.ed, "POST", keys, []byte(`{"keys":[]}`), 400)
	c.call(c.ed, "POST", keys, []byte(`{"keys":7}`), 400)
	c.call(c.ed, "POST", keys, give, 204)
	if got := c.call(c.ed, "GET", key, nil, 200).Body.Bytes(); !bytes.Equal(got, body) {
		t.Fatalf("%s, want %s", got, body)
	}
}

// The same on a server with one organization, for an account an administrator deleted.
func TestGivenKeysOfADeletedAccount(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	keys, key := "/api/vaults/"+v.head.Vault+"/keys", "/api/vault-keys/usr_upmgr"
	body := v.call(v.ed, "GET", key, nil, 200).Body.Bytes()
	give := []byte(`{"keys":[{"user":"usr_upmgr","key":` + string(body) + `}]}`)
	execSQL(t, v, `DELETE FROM drive_vault_user_keys WHERE user_id='usr_upmgr'`)
	v.call(v.ed, "POST", keys, give, 204)
	v.call(v.ed, "GET", key, nil, 404)
	if err := v.st.Users().DeleteUser(t.Context(), "usr_upmgr"); err != nil {
		t.Fatal(err)
	}
	v.call(v.ed, "POST", keys, give, 204)
	v.call(v.ed, "GET", key, nil, 200)
}

// A manager deletes the folder and takes it back; meanwhile it opens for nobody.
// The 30 days in which an uploaded file can be placed don't count while nobody can: the folder is
// deleted, or waits for a new key.
func TestUnplacedFileWaitsWithItsPeopleFolder(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	c.put(c.mgrA, "usr_upmgr", c.mgrKey, uuid.NewString(), 1, c.seal([]byte("lost")))
	at, day := time.Now(), 24*time.Hour
	for _, stop := range [][2]string{
		{`UPDATE drive_people_folders SET deleted_at=1`, `UPDATE drive_people_folders SET deleted_at=0`},
		{`UPDATE drive_people_members SET left_at=1 WHERE user_id='usr_upzed'`, `UPDATE drive_people_members SET left_at=0`},
	} {
		execSQL(t, c.uploadVault, stop[0])
		at = at.Add(29 * day)
		if blobs, err := c.st.Drive().PurgeUnplaced(t.Context(), at); err != nil || len(blobs) != 0 {
			t.Fatal(blobs, err)
		}
		execSQL(t, c.uploadVault, stop[1])
	}
	for _, days := range []int{29, 2} {
		at = at.Add(time.Duration(days) * day)
		if blobs, err := c.st.Drive().PurgeUnplaced(t.Context(), at); err != nil || len(blobs) != map[int]int{29: 0, 2: 1}[days] {
			t.Fatal(days, blobs, err)
		}
	}
}

func TestDeletingAPeopleFolder(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	folder := peopleFolders + "/" + c.head.Vault
	c.call(c.ed, "DELETE", folder, nil, 403)
	c.call(c.ed, "POST", folder+"/restore", nil, 403)
	name := vaultJSON(c.folderName(c.head, "Other"))
	c.call(c.ed, "PUT", folder+"/name", name, 403)
	preflight := httptest.NewRequest("OPTIONS", folder, nil)
	preflight.Header.Set("Origin", c.mgrA.origin)
	if got := serve(c.srv, preflight).Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "DELETE") {
		t.Fatalf("a page may send %s", got)
	}
	for range 2 {
		c.call(c.mgrA, "DELETE", folder, nil, 204)
	}
	c.call(c.ed, "PUT", folder+"/name", name, 404) // not even that it is there
	c.call(c.ed, "DELETE", folder, nil, 404)
	c.call(c.ed, "POST", folder+"/restore", nil, 404)
	c.want("deleted, the editor", c.ed, hidden)
	c.want("deleted, the manager", c.mgrA, hidden)
	c.call(c.mgrA, "GET", "/api/vaults/"+c.head.Vault+"/records", nil, 404)
	if e, m := c.folders(c.ed), c.folders(c.mgrA); len(e) != 0 || len(m) != 1 || m[0].Deleted == 0 {
		t.Fatalf("the lists: %+v %+v", e, m)
	}
	// Its trash waits with it.
	execSQL(t, c.uploadVault, `UPDATE drive_vault_file_states SET state='trashed',at=1`)
	if _, err := c.st.Drive().ApplyVaultRetention(t.Context(), time.Now(), 1); err != nil || c.count(`SELECT COUNT(*) FROM drive_vault_file_states WHERE state='purged'`) != 0 {
		t.Fatal("a deleted folder lost its trash", err)
	}
	execSQL(t, c.uploadVault, `UPDATE drive_vault_file_states SET state='live'`)
	c.call(c.ed, "POST", folder+"/leave", nil, 404)
	c.call(c.mgrA, "POST", folder+"/restore", nil, 204)
	c.expect("taken back", c.ed, false)
}

// After a restore a member who is no manager opens the folder for reading, once the witness has shown
// that no change to its members and its files is missing. Writing stays closed.
func TestRestoredPeopleFolderOpensForReading(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	at := "/api/vaults/" + c.head.Vault
	before := c.forwardFeed(c.mgrA, 0)
	c.erased("usr_upmgr")
	restore := func() {
		mark := strconv.FormatInt(time.Now().UnixMilli()-1, 10)
		execSQL(t, c.uploadVault, `UPDATE drive_vaults SET restored=`+mark+`,feed_restored=`+mark)
		time.Sleep(2 * time.Millisecond)
	}
	restore()
	c.expect("restored", c.ed, true)
	c.call(c.ed, "GET", at+"/feed", nil, 409) // the list may name somebody removed since
	confirm := func(cp vault.Checkpoint, want int) {
		t.Helper()
		c.call(c.ed, "POST", at+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": cp}), want)
	}
	files := c.forwardFeed(c.ed, 0)
	confirm(files, 409) // the members come first
	fresh, err := c.witness.Current(t.Context(), c.receipts[0].Log)
	if err != nil {
		t.Fatal(err)
	}
	c.cp, c.doc.cp = fresh, fresh
	c.call(c.ed, "POST", at+"/replay", vaultJSON(vault.Replay{Checkpoint: fresh}), 200)
	c.expect("the members confirmed", c.ed, true)
	c.call(c.ed, "GET", at+"/feed", nil, 200) // what there is to confirm
	confirm(before, 409)                      // from before the restore
	other := files.Head
	other.Sequence++
	confirm(signCheckpoint(t, c.uploadVault, other, 0), 409)                           // the witness saw more
	confirm(signCheckpoint(t, c.uploadVault, files.Head, time.Now().UnixMilli()), 409) // a witness that lost something
	confirm(files, 204)
	confirm(files, 204) // each member's page confirms at each opening, and it is one event
	if n := c.count(`SELECT COUNT(*) FROM drive_events WHERE action='vault.feed_confirmed_reading'`); n != 1 {
		t.Errorf("%d events for one confirmation", n)
	}
	open := maps.Clone(readable)
	open["relay read"], open["relay write"], open["checkpoint read"] = 204, 409, 404
	c.want("opened for reading", c.ed, open)
	c.call(c.ed, "GET", at+"/feed", nil, 200)
	op := c.op("usr_upzed", c.edKey, vault.Deletion{Action: vault.Trash, Kind: vault.FileItem}, c.doc.doc.File)
	c.coded("key_change", c.ed, "POST", at+"/files/"+op.File+"/deletions", vaultJSON(map[string]any{"deletion": op, "checkpoint": c.cp}))
	restore()
	c.expect("restored again", c.ed, true)
}

// Any member opens it for everybody, but only for reading, and only until the next restore. It is open
// for writing again once a manager has said that the list of people is right, for exactly that list.
func TestReadingOnlyUntilAManagerConfirmsThePeople(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	at := "/api/vaults/" + c.head.Vault
	restore := func() {
		execSQL(t, c.uploadVault, `UPDATE drive_vaults SET feed_restored=`+strconv.FormatInt(time.Now().UnixMilli()-1, 10))
		time.Sleep(2 * time.Millisecond)
		c.expect("restored", c.ed, true)
		c.expect("restored", c.mgrA, true)
	}
	confirm := func(d *signer, members string, want int) {
		t.Helper()
		in := map[string]any{"checkpoint": c.forwardFeed(d, 0)}
		if members != "" {
			in["members"] = members
		}
		c.call(d, "POST", at+"/feed/confirm", vaultJSON(in), want)
	}
	list := func() string { l := c.head.Link(); return l.Hash() }
	reading := maps.Clone(readable)
	reading["relay read"], reading["relay write"], reading["checkpoint read"] = 204, 403, 404
	for _, by := range []*signer{c.ed, c.mgrA} {
		restore()
		confirm(by, "", 204)
		c.want("for an editor", c.ed, reading)
		c.want("for a manager", c.mgrA, reading)
	}
	other, body := uuid.NewString(), c.seal([]byte("two"))
	write := func(want int) {
		t.Helper()
		c.open(c.mgrA, c.revision("usr_upmgr", c.mgrKey, other, 1, vault.Digest(body), int64(len(body))), want)
	}
	write(409)
	confirm(c.ed, list(), 403)
	confirm(c.mgrA, vault.Digest([]byte("another list")), 409)
	seen := list()
	c.remove() // somebody else looks at the list and takes a person out
	confirm(c.mgrA, seen, 409)
	c.want("still", c.mgrA, files200)
	write(409)
	confirm(c.mgrA, list(), 204)
	c.want("confirmed", c.mgrA, files200)
	c.put(c.mgrA, "usr_upmgr", c.mgrKey, other, 1, body)
	c.want("who was taken out", c.ed, hidden)
}

// Accepting that files were lost says nothing about the people: writing still waits for the list.
func TestRestartedPeopleFolderWaitsForTheList(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	at := "/api/vaults/" + c.head.Vault
	restart := func() {
		t.Helper()
		from, epoch := c.feedHead(c.mgrA)
		lost := from
		lost.Sequence++
		lost.Hash = vault.Digest([]byte("lost"))
		r, err := vault.FeedRestart{Document: vault.Document{Org: c.head.Org, Vault: c.head.Vault, File: c.head.Vault,
			Generation: c.head.State.Generation, Head: c.cp.Head, Signer: "usr_upmgr"}, From: from, Lost: lost, Epoch: epoch + 1, Notice: vault.NoNotice}.Sign(c.mgrKey)
		if err != nil {
			t.Fatal(err)
		}
		c.call(c.mgrA, "POST", at+"/feed/restart", vaultJSON(map[string]any{"restart": r, "checkpoint": c.cp, "feed_checkpoint": signCheckpoint(t, c.uploadVault, lost, 0)}), 204)
	}
	write := func(want int) {
		t.Helper()
		body := c.seal([]byte("two"))
		c.open(c.mgrA, c.revision("usr_upmgr", c.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body))), want)
	}
	execSQL(t, c.uploadVault, `UPDATE drive_vaults SET feed_restored=`+strconv.FormatInt(time.Now().UnixMilli()-1, 10))
	time.Sleep(2 * time.Millisecond)
	restart()
	c.want("the loss accepted", c.ed, readable)
	write(409)
	list := c.head.Link()
	c.call(c.mgrA, "POST", at+"/feed/confirm", vaultJSON(map[string]any{"members": list.Hash(), "checkpoint": c.forwardFeed(c.mgrA, 1)}), 204)
	write(201)
	restart() // newer changes discarded, with no restore: there is nothing to look through
	write(201)
}

// Without a manager it stays readable after a restore, and nobody opens it for writing.
func TestRestoredPeopleFolderWithoutAManager(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	at := "/api/vaults/" + c.head.Vault
	c.erased("usr_upmgr")
	execSQL(t, c.uploadVault, `UPDATE drive_vaults SET feed_restored=`+strconv.FormatInt(time.Now().UnixMilli()-1, 10))
	time.Sleep(2 * time.Millisecond)
	list, files := c.head.Link(), c.forwardFeed(c.ed, 0)
	c.call(c.ed, "POST", at+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": files, "members": list.Hash()}), 403)
	c.expect("restored", c.ed, true)
	c.call(c.ed, "POST", at+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": files}), 204)
	c.want("for reading", c.ed, readable)
	if n := c.count(`SELECT COUNT(*) FROM drive_vaults WHERE feed_restored<>0 AND feed_read=feed_restored`); n != 1 {
		t.Fatal("open for writing")
	}
}

// Somebody who left before the restore still comes out with a new key, before or after the list is confirmed.
func TestRestoredPeopleFolderWithAKeyChangeDue(t *testing.T) {
	for _, first := range []string{"confirmed", "taken out"} {
		t.Run(first+" first", func(t *testing.T) {
			t.Parallel()
			c := newPeopleVault(t)
			c.call(c.ed, "POST", peopleFolders+"/"+c.head.Vault+"/leave", nil, 200)
			execSQL(t, c.uploadVault, `UPDATE drive_vaults SET feed_restored=`+strconv.FormatInt(time.Now().UnixMilli()-1, 10))
			time.Sleep(2 * time.Millisecond)
			c.expect("restored", c.mgrA, true)
			confirm := func(members string) {
				c.call(c.mgrA, "POST", "/api/vaults/"+c.head.Vault+"/feed/confirm", vaultJSON(map[string]any{"members": members, "checkpoint": c.forwardFeed(c.mgrA, 0)}), 204)
				c.want("opened", c.mgrA, files200)
			}
			if first == "taken out" {
				c.remove()
			}
			confirm("")
			list := c.head.Link()
			confirm(list.Hash())
			if first == "confirmed" {
				c.remove()
			}
			c.put(c.mgrA, "usr_upmgr", c.mgrKey, c.doc.doc.File, 2, c.seal([]byte("two")))
		})
	}
}

// A member gives back member changes that the restore lost, also those of a people folder, and the
// folder's own rows follow. A change signed for a workspace is refused.
func TestLostPeopleRecordsComeBack(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	first := v.receipts[0].Link
	execSQL(t, v, `DELETE FROM drive_vault_records WHERE sequence=2`, `DELETE FROM drive_people_members WHERE user_id='usr_upzed'`,
		`UPDATE drive_vaults SET sequence=1,hash='`+first.Hash()+`',restored=1,feed_restored=1`)
	at := "/api/vaults/" + v.head.Vault + "/replay"
	keys := []drive.VaultKey{{Recipient: v.mgrAge.Recipient().String(), Signing: v.mgrKey.Public().Bytes()}}
	wrong, err := vault.Workspace.Sign(v.head, v.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	send := func(r vault.Record, want int) {
		t.Helper()
		var in vault.Replay
		in.Checkpoint, in.Records = v.cp, []vault.Record{r}
		in.Keys = append(in.Keys, vault.Key(keys[0]))
		v.call(v.ed, "POST", at, vaultJSON(in), want)
	}
	send(wrong, 400)
	send(v.head, 200)
	if got := v.states(v.mgrA); got != "usr_upmgr=manager/active usr_upzed=editor/active" {
		t.Fatal(got)
	}
}

// Somebody left, was signed out and came back, all after the backup but the leaving. With the lost
// records back they are in the folder again.
func TestWhoCameBackStaysAfterAReplay(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	folder, second := peopleFolders+"/"+v.head.Vault, v.receipts[1].Link
	v.call(v.ed, "POST", folder+"/leave", nil, 200)
	v.remove()
	removed := v.head
	v.commit(v.adding("usr_upzed", v.edPrint, vault.Editor, v.edAge))
	if got := v.states(v.ed); got != "usr_upmgr=manager/active usr_upzed=editor/active" {
		t.Fatal(got)
	}
	execSQL(t, v, `DELETE FROM drive_vault_records WHERE sequence>2`, `UPDATE drive_people_members SET left_at=5 WHERE user_id='usr_upzed'`,
		`UPDATE drive_vaults SET sequence=2,hash='`+second.Hash()+`',restored=1,feed_restored=1`)
	at := "/api/vaults/" + v.head.Vault + "/replay"
	v.call(v.ed, "POST", at, vaultJSON(vault.Replay{Checkpoint: v.cp, Records: []vault.Record{removed, v.head}, Keys: []vault.Key{}}), 404) // as far as this database knows
	for _, r := range []vault.Record{removed, v.head} {                                                                                     // in two requests
		v.call(v.mgrA, "POST", at, vaultJSON(vault.Replay{Checkpoint: v.cp, Records: []vault.Record{r}, Keys: []vault.Key{}}), 200)
	}
	if got := v.states(v.ed); got != "usr_upmgr=manager/active usr_upzed=editor/active" {
		t.Fatal(got)
	}
}

// A people folder is made whole or not at all, and it is a people folder for good: in every list and
// route of workspaces it is not there, and no record or binding of the other kind gets into it.
func TestMakingAPeopleFolder(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	d, db := v.st.Drive(), testdb.Open(t, v.cfg.Database)
	at := "/api/vaults/" + v.head.Vault
	if _, err := d.EnsurePersonalWorkspace(t.Context(), "usr_upmgr"); err != nil {
		t.Fatal(err)
	}
	list, err := d.Workspaces(t.Context(), "usr_upmgr", false)
	if err != nil || slices.ContainsFunc(list, func(w drive.Workspace) bool { return w.Kind != "personal" }) {
		t.Fatalf("workspaces: %+v %v", list, err)
	}
	v.call(v.mgrA, "GET", at+"/workspace-members", nil, 404)
	v.call(v.mgrA, "PUT", at+"/workspace", vaultJSON(map[string]string{"workspace": list[0].ID}), 409)

	old := v.head
	old.Sequence, old.Previous, old.Change, old.Target, old.Signature = 3, v.head.Link().Hash(), "add", "usr_x", nil
	old, err = vault.Workspace.Sign(old, v.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	v.call(v.mgrA, "POST", at+"/records", vaultJSON(old), 400)
	// What a replica of an older release would write: it knows no kind.
	for what, q := range map[string]string{
		"a record":     `INSERT INTO drive_vault_records(org_id,vault_id,sequence,body) VALUES('` + v.org + `','` + v.head.Vault + `',3,'{}')`,
		"a binding":    `INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES('` + list[0].ID + `','` + v.org + `','` + v.head.Vault + `')`,
		"another kind": `UPDATE drive_vaults SET kind='workspace'`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err == nil {
			t.Errorf("the database took %s", what)
		}
	}

	mk := func(srv *api.Server, d *signer, record vault.Record, name vault.FolderName) int {
		return serve(srv, d.request("POST", peopleFolders, vaultJSON(map[string]any{"record": record, "name": name}))).Code
	}
	found := func(kind vault.Kind) vault.Record {
		r, err := kind.Sign(vault.Record{Org: v.org, Vault: uuid.NewString(), Sequence: 1, Change: "create", Signer: "usr_upmgr",
			State: vault.State{Generation: 1, Recipient: mustAge(t).Recipient().String(), NameIndex: []byte("i"),
				Members: []vault.Member{{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: []byte("w")}}}}, v.mgrKey)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	vaults := func() int { return v.count(`SELECT COUNT(*) FROM drive_vaults`) }
	r, before := found(vault.People), vaults()
	name := v.folderName(r, "Trip")
	forged := name
	forged.Name = []byte("Other")
	for what, bad := range map[string]vault.FolderName{"no name": {}, "a changed name": forged, "another folder's name": v.folderName(v.head, "Trip")} {
		if code := mk(v.srv, v.mgrA, r, bad); code < 400 || vaults() != before {
			t.Errorf("%s: %d, %d vaults", what, code, vaults()-before)
		}
	}
	if w := found(vault.Workspace); mk(v.srv, v.mgrA, w, v.folderName(w, "Trip")) != 400 {
		t.Error("made a people folder from a workspace's record")
	}
	v.call(v.mgrA, "POST", "/api/vaults/"+r.Vault+"/records", vaultJSON(r), 400) // without its name
	for range 2 {                                                                // the answer may have been lost
		if code := mk(v.srv, v.mgrA, r, name); code != 200 || vaults() != before+1 {
			t.Fatalf("made: %d, %d vaults", code, vaults()-before)
		}
	}

	// Switched off, nobody makes one or gets in; the folders that exist go on.
	off := *v.cfg
	off.Database.PeopleFolders = false
	st, err := store.Open(t.Context(), off.Database, off.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	drive.AdmitOlderProgramsForTest(st.Drive(), true) // as the fixture's own store
	srv := api.NewServer(&off, st)
	t.Cleanup(srv.Close)
	r = found(vault.People)
	if code := mk(srv, v.mgrA, r, v.folderName(r, "Trip")); code != 403 {
		t.Errorf("switched off: %d", code)
	}
	if code := serve(srv, v.ed.request("GET", at+"/tree", nil)).Code; code != 200 {
		t.Errorf("switched off, an existing folder: %d", code)
	}
	if _, err := st.Drive().CommitVaultRecord(t.Context(), "usr_upmgr", mustAdd(t, v)); !errors.Is(err, vault.ErrDenied) {
		t.Errorf("switched off, somebody new: %v", err)
	}
	if n, err := d.CommitVaultRecord(t.Context(), "usr_upmgr", mustAdd(t, v)); !errors.Is(err, vault.ErrMissing) {
		t.Errorf("somebody unknown: %v %v", n, err)
	}

	// Self-hosted servers have none, whatever the switch says.
	_, sst, scfg := setupTestServer(t)
	_ = sst.Close()
	scfg.Database.PeopleFolders = true
	if sst, err = store.Open(t.Context(), scfg.Database, scfg.Security.EncryptionKey); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sst.Close() })
	s := newUploadVaultOn(t, sst, scfg)
	single := found(vault.People)
	single.Org, single.Signature = s.org, nil
	if single, err = vault.People.Sign(single, s.mgrKey); err != nil {
		t.Fatal(err)
	}
	if code := mk(s.srv, s.mgrA, single, s.folderName(single, "Trip")); code != http.StatusForbidden {
		t.Errorf("self-hosted: %d", code)
	}
}

// Whoever makes a folder sees the first colleagues without typing, each with the address to tell two
// people of one name apart. A server without people folders gives out neither.
func TestPeopleToChooseFrom(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	execSQL(t, v, `UPDATE users SET email='mgr@acme.example' WHERE id='usr_upmgr'`, `UPDATE users SET email='' WHERE id='usr_upzed'`)
	name := func(user string) (s string) {
		if err := testdb.Open(t, v.cfg.Database).QueryRowContext(t.Context(), `SELECT username FROM users WHERE id='`+user+`'`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	addresses := func(st store.Store, user, q string) map[string]string {
		t.Helper()
		people, err := st.Drive().People(t.Context(), user, q)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, p := range people {
			out[p.ID] = p.Address
		}
		return out
	}
	if got := addresses(v.st, "usr_upzed", ""); got["usr_upmgr"] != "mgr@acme.example" || got["usr_upzed"] != "" {
		t.Errorf("without typing: %v", got)
	}
	if got := addresses(v.st, "usr_upmgr", ""); got["usr_upzed"] != name("usr_upzed") {
		t.Errorf("without a mail address: %v", got)
	}
	// Found by the address the list shows, whatever its case, and by nobody of another organization.
	loginAs(t, v.srv, v.st, "upgone", "user")
	execSQL(t, v, `INSERT INTO drive_orgs(id,status) VALUES('org_far','active')`,
		`INSERT INTO users(id,username,email,display_name,password_hash,role,status,sso_provider,recovery_codes_hash,created_at,updated_at,org_id) VALUES('usr_upfar','upfar','far@acme.example','','','user','active','local','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'org_far')`, `UPDATE users SET email='gone@acme.example',status='inactive' WHERE id='usr_upgone'`)
	for _, q := range []string{"MGR@acme.example", "@acme"} {
		if got := addresses(v.st, "usr_upzed", q); len(got) != 1 || got["usr_upmgr"] != "mgr@acme.example" {
			t.Errorf("by address %q: %v", q, got)
		}
	}
	if _, err := v.st.Drive().People(t.Context(), "usr_upmgr", "a"); !errors.Is(err, drive.ErrInvalid) {
		t.Errorf("one letter: %v", err)
	}
	var out struct{ Members []drive.PeopleMember }
	if err := json.Unmarshal(v.call(v.ed, "GET", peopleFolders+"/"+v.head.Vault+"/members", nil, 200).Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, m := range out.Members {
		if want := map[string]string{"usr_upmgr": "mgr@acme.example", "usr_upzed": name("usr_upzed")}[m.User]; m.Address != want {
			t.Errorf("%s in the folder: %q, want %q", m.User, m.Address, want)
		}
	}
	off := *v.cfg
	off.Database.PeopleFolders = false
	st, err := store.Open(t.Context(), off.Database, off.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.Drive().People(t.Context(), "usr_upzed", ""); !errors.Is(err, drive.ErrInvalid) {
		t.Errorf("switched off, without typing: %v", err)
	}
	if got := addresses(st, "usr_upzed", "mgr@acme"); len(got) != 0 {
		t.Errorf("switched off, by address: %v", got)
	}
	if got := addresses(st, "usr_upzed", name("usr_upmgr")); len(got) != 1 || got["usr_upmgr"] != "" {
		t.Errorf("switched off: %v", got)
	}
}

// mustAdd is a manager's record that adds an account nobody knows.
func mustAdd(t *testing.T, v *uploadVault) vault.Record {
	t.Helper()
	r, err := vault.People.Sign(v.adding("usr_x", v.edPrint, vault.Reader, v.edAge), v.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// restoredCopy marks the folder as a restore does.
func (c *closedVault) restoredCopy() {
	c.t.Helper()
	mark := strconv.FormatInt(time.Now().UnixMilli()-1, 10)
	execSQL(c.t, c.uploadVault, `UPDATE drive_vaults SET restored=`+mark+`,feed_restored=`+mark+`,feed_read=0`)
	time.Sleep(2 * time.Millisecond)
}

// membersConfirmed has d show that no change to the members is lost.
func (c *closedVault) membersConfirmed(d *signer) {
	c.t.Helper()
	fresh, err := c.witness.Current(c.t.Context(), c.receipts[0].Log)
	if err != nil {
		c.t.Fatal(err)
	}
	c.cp, c.doc.cp = fresh, fresh
	c.call(d, "POST", "/api/vaults/"+c.head.Vault+"/replay", vaultJSON(vault.Replay{Checkpoint: fresh}), 200)
}

// Nobody leaves a restored folder before its list of members is back: who looks like the last one there
// may not be, and leaving would delete it for people who were added since.
func TestNobodyLeavesBeforeTheMembersAreBack(t *testing.T) {
	t.Parallel()
	for _, last := range []bool{false, true} {
		c := newPeopleVault(t)
		leave := peopleFolders + "/" + c.head.Vault + "/leave"
		if last {
			c.erased("usr_upmgr")
		}
		c.restoredCopy()
		c.call(c.ed, "POST", leave, nil, 409)
		if n := c.count(`SELECT COUNT(*) FROM drive_people_folders WHERE deleted_at<>0`) + c.count(`SELECT COUNT(*) FROM drive_people_members WHERE left_at<>0`); n != 0 {
			t.Fatalf("last=%v: left all the same", last)
		}
		c.membersConfirmed(c.ed)
		if got := c.call(c.ed, "POST", leave, nil, 200).Body.String(); !strings.Contains(got, `"deleted":`+strconv.FormatBool(last)) {
			t.Fatalf("last=%v: %s", last, got)
		}
	}
}

// A folder that the backup has as deleted can be taken back, which opens the way to its history. Until
// then it has all its time again.
func TestDeletedPeopleFolderAfterARestore(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	folder := peopleFolders + "/" + c.head.Vault
	c.restoredCopy()
	c.call(c.mgrA, "DELETE", folder, nil, 409)
	now := time.Now()
	execSQL(t, c.uploadVault, `UPDATE drive_people_folders SET deleted_at=`+strconv.FormatInt(now.Add(-40*24*time.Hour).Unix(), 10))
	for _, only := range []string{"restored", "feed_restored"} {
		execSQL(t, c.uploadVault, `UPDATE drive_vaults SET `+only+`=0`)
		if blobs, err := c.st.Drive().PurgePeopleFolders(t.Context(), now, 30); err != nil || len(blobs) != 0 || c.count(`SELECT COUNT(*) FROM drive_vaults`) != 1 {
			t.Fatalf("purged right after the restore: %v %v", blobs, err)
		}
		c.restoredCopy()
	}
	c.call(c.ed, "POST", folder+"/restore", nil, 404)
	c.call(c.mgrA, "POST", folder+"/restore", nil, 204)
	c.expect("taken back", c.ed, true)
	c.membersConfirmed(c.mgrA)
	list := c.head.Link()
	c.call(c.mgrA, "POST", "/api/vaults/"+c.head.Vault+"/feed/confirm", vaultJSON(map[string]any{"members": list.Hash(), "checkpoint": c.forwardFeed(c.mgrA, 0)}), 204)
	c.want("confirmed", c.ed, readable)

	c.call(c.mgrA, "DELETE", folder, nil, 204)
	c.restoredCopy()
	if blobs, err := c.st.Drive().PurgePeopleFolders(t.Context(), now.Add(31*24*time.Hour), 30); err != nil || len(blobs) == 0 {
		t.Fatalf("not purged after its time: %v %v", blobs, err)
	}
}

// Every way to write waits until the restored files, and in a people folder the list of people, are
// confirmed: also those that add nothing to the files' own history.
func TestNoWriteBeforeARestoreIsConfirmed(t *testing.T) {
	for kind, start := range map[string]func(*testing.T) *uploadVault{
		"people":                 func(t *testing.T) *uploadVault { return newHostedVault(t, vault.People) },
		"workspace":              func(t *testing.T) *uploadVault { return newHostedVault(t, vault.Workspace) },
		"self-hosted, workspace": newUploadVault,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			c := newClosedVault(t, start(t))
			second := c.doc
			second.doc.File = uuid.NewString()
			c.create(vault.FileItem, second.doc.File, "", "second", 204)
			c.put(c.mgrA, "usr_upmgr", c.mgrKey, second.doc.File, 1, c.seal([]byte("two")))
			at := "/api/vaults/" + c.head.Vault
			check := func(edit bool) int {
				return serve(c.srv, c.ed.request("POST", at+"/check", vaultJSON(map[string]any{"checkpoint": c.cp, "edit": edit}))).Code
			}
			writes := map[string]func() int{
				"a turn":                func() int { return serve(c.srv, c.ed.request("PUT", c.turnPath(uuid.NewString()), nil)).Code },
				"a check for writing":   func() int { return check(true) },
				"an editor that writes": func() int { _, code := c.doc.lease(c.ed, true); return code },
				"an editor's binding": func() int {
					_, w, err := second.bind(1, []string{"0c000000000000000000000000000000"}, []vault.EditorGrant{
						{User: "usr_upmgr", Role: vault.Manager, Wrapped: c.wrap(c.mgrAge, "edit capability")},
						{User: "usr_upzed", Role: vault.Editor, Wrapped: c.wrap(c.edAge, "edit capability")},
					}, strings.Repeat("cd", 24))
					if err != nil {
						t.Fatal(err)
					}
					return w.Code
				},
			}
			if c.kind == vault.People {
				writes["a new name"] = func() int {
					return serve(c.srv, c.mgrA.request("PUT", peopleFolders+"/"+c.head.Vault+"/name", vaultJSON(c.folderName(c.head, "Other")))).Code
				}
			}
			mark := strconv.FormatInt(time.Now().UnixMilli()-1, 10)
			execSQL(t, c.uploadVault, `UPDATE drive_vaults SET feed_restored=`+mark+`,feed_read=`+mark) // open for reading
			if got := check(false); got != 204 {
				t.Fatalf("reading: %d", got)
			}
			for what, write := range writes {
				if got := write(); got != 409 {
					t.Errorf("%s before: %d", what, got)
				}
			}
			execSQL(t, c.uploadVault, `UPDATE drive_vaults SET feed_restored=0`)
			for what, write := range writes {
				if got := write(); got/100 != 2 {
					t.Errorf("%s after: %d", what, got)
				}
			}
		})
	}
}

// Two managers who leave at the same moment, with others still there: one goes, the other is the last.
func TestTwoManagersLeaveAtOnce(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	loginAs(t, v.srv, v.st, "upthird", "user")
	execSQL(t, v, `UPDATE drive_people_members SET role='manager'`,
		`INSERT INTO drive_people_members(org_id,vault_id,user_id,role) VALUES('`+v.org+`','`+v.head.Vault+`','usr_upthird','reader')`)
	for range 5 {
		got := make(chan error, 2)
		for _, user := range []string{"usr_upmgr", "usr_upzed"} {
			go func() {
				_, err := v.st.Drive().LeavePeopleFolder(t.Context(), user, v.head.Vault)
				got <- err
			}()
		}
		a, b := <-got, <-got
		if a == nil {
			a = b
			b = nil
		}
		if b != nil || !errors.Is(a, drive.ErrLastManager) {
			t.Fatalf("%v %v", a, b)
		}
		execSQL(t, v, `UPDATE drive_people_members SET left_at=0`)
	}
}

// Leaving and deleting wait for a save that is under way, and a save for them (PostgreSQL; SQLite has
// one writer at a time).
func TestLeavingWaitsForASave(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite has one writer at a time")
	}
	c := newPeopleVault(t)
	d, db := c.st.Drive(), testdb.Open(t, c.cfg.Database)
	for _, step := range []struct { // in this order: nobody leaves a deleted folder
		what   string
		change func() error
	}{
		{"leaving", func() error { _, err := d.LeavePeopleFolder(t.Context(), "usr_upzed", c.head.Vault); return err }},
		{"deleting", func() error { return d.SetPeopleFolderDeleted(t.Context(), "usr_upmgr", c.head.Vault, true) }},
	} {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var one int
		if err := tx.QueryRowContext(t.Context(), `SELECT 1 FROM drive_vaults WHERE id=? FOR UPDATE`, c.head.Vault).Scan(&one); err != nil { // as a save does
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- step.change() }()
		select {
		case err := <-done:
			t.Fatalf("%s beside a save: %v", step.what, err)
		case <-time.After(300 * time.Millisecond):
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
	}
}

// A people folder is charged to the org's storage alone: no member's My files shows it, whoever
// founded it, and no erasure moves it to somebody else's.
func TestPeopleFolderCountsInNobodysFiles(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	d := c.st.Drive()
	for _, user := range []string{"usr_upmgr", "usr_upzed"} {
		if _, err := d.EnsurePersonalWorkspace(t.Context(), user); err != nil {
			t.Fatal(err)
		}
	}
	nobody := func(when string, users ...string) {
		t.Helper()
		for _, user := range users {
			list, err := d.Workspaces(t.Context(), user, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(list) == 0 {
				t.Errorf("%s: %s has no workspace", when, user)
			}
			for _, w := range list {
				if w.Used != 0 {
					t.Errorf("%s: %d bytes in a workspace of %s", when, w.Used, user)
				}
			}
		}
		if n := c.count(`SELECT COUNT(*) FROM drive_vaults WHERE workspace IS NOT NULL`); n != 0 {
			t.Errorf("%s: charged to a workspace", when)
		}
		if n := c.count(`SELECT COALESCE(SUM(bytes),0) FROM drive_org_usage_buckets`); n == 0 {
			t.Errorf("%s: not charged to the org", when)
		}
	}
	nobody("new", "usr_upmgr", "usr_upzed")
	execSQL(t, c.uploadVault, `UPDATE drive_people_members SET role='manager'`)
	c.call(c.mgrA, "POST", peopleFolders+"/"+c.head.Vault+"/leave", nil, 200)
	nobody("the founder left", "usr_upmgr", "usr_upzed")
	c.erased("usr_upmgr")
	nobody("the founder is erased", "usr_upzed")
}

// The purge of one folder that fails holds up no other, and what it frees is reported.
func TestPurgingPeopleFoldersGoesOn(t *testing.T) {
	t.Parallel()
	v := newHostedVault(t, vault.People)
	first := v.head.Vault
	r, err := vault.People.Sign(vault.Record{Org: v.org, Vault: uuid.NewString(), Sequence: 1, Change: "create", Signer: "usr_upmgr",
		State: vault.State{Generation: 1, Recipient: mustAge(t).Recipient().String(), NameIndex: []byte("i"),
			Members: []vault.Member{{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: []byte("w")}}}}, v.mgrKey)
	if err != nil {
		t.Fatal(err)
	}
	v.call(v.mgrA, "POST", peopleFolders, vaultJSON(map[string]any{"record": r, "name": v.folderName(r, "Trip")}), 200)
	execSQL(t, v, `UPDATE drive_people_folders SET deleted_at=CASE vault_id WHEN '`+first+`' THEN 1 ELSE 2 END`, `UPDATE drive_orgs SET report_due=0`,
		`CREATE TABLE holds_folder(org_id TEXT, vault_id TEXT, FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id))`,
		`INSERT INTO holds_folder(org_id,vault_id) VALUES('`+v.org+`','`+first+`')`)
	if _, err := v.st.Drive().PurgePeopleFolders(t.Context(), time.Now(), 30); err == nil || !strings.Contains(err.Error(), first) {
		t.Fatalf("the failure: %v", err)
	}
	if a, b := v.count(`SELECT COUNT(*) FROM drive_vaults WHERE id=?`, first), v.count(`SELECT COUNT(*) FROM drive_vaults WHERE id=?`, r.Vault); a != 1 || b != 0 {
		t.Fatalf("left: %d and %d", a, b)
	}
	if v.count(`SELECT COUNT(*) FROM drive_orgs WHERE id=? AND report_due=1`, v.org) != 1 {
		t.Fatal("the storage is not reported")
	}
}

// Somebody who may only export confirms nothing: that is a write, though any member may do it.
func TestExportOnlyMemberConfirmsNoRestore(t *testing.T) {
	t.Parallel()
	c := newPeopleVault(t)
	c.restoredCopy()
	execSQL(t, c.uploadVault, `UPDATE drive_vaults SET restored=0`)
	files := c.forwardFeed(c.ed, 0)
	execSQL(t, c.uploadVault, `UPDATE drive_orgs SET status='suspended',enabled=1,revision=5,export_allowed=5 WHERE id='`+c.org+`'`)
	ctx, d := drive.WithExportReads(drive.WithExport(t.Context())), c.st.Drive()
	if f, err := d.PeopleFolders(ctx, "usr_upzed"); err != nil || len(f) != 1 {
		t.Fatalf("a read: %v %v", f, err)
	}
	confirm := func(ctx context.Context) error {
		return d.ConfirmVaultFeed(ctx, "usr_upzed", c.head.Vault, "", files, c.cfg.Vault.Witness, time.Now)
	}
	if err := confirm(ctx); err == nil || c.count(`SELECT COUNT(*) FROM drive_vaults WHERE feed_read<>0`) != 0 {
		t.Fatalf("confirmed: %v", err)
	}
	execSQL(t, c.uploadVault, `UPDATE drive_orgs SET status='active'`)
	if err := confirm(t.Context()); err != nil {
		t.Fatal(err)
	}
}
