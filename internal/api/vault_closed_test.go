package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// closedVault is an uploadVault with one version of one file, an open editor and what each way of
// reading it answers.
type closedVault struct {
	*uploadVault
	doc                       vaultDocFixture
	room, blob, view, editing string // the last two are leases of the editor's
}

func newClosedVault(t *testing.T, v *uploadVault) *closedVault {
	t.Helper()
	c := &closedVault{uploadVault: v, room: "0b000000000000000000000000000000", blob: strings.Repeat("ab", 24)}
	v.cfg.Vault.Gateway = testGatewayPublic() // the editor
	file := uuid.NewString()
	v.create(vault.FileItem, file, "", "f", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("one")))
	c.doc = vaultDocFixture{srv: v.srv, owner: v.mgrA, key: v.mgrKey, identity: v.gen, cp: v.cp,
		doc: vault.Document{Org: v.org, Vault: v.head.Vault, File: file, Generation: 1, Head: v.cp.Head, Signer: "usr_upmgr"}}
	b, w, err := c.doc.bind(1, []string{c.room}, []vault.EditorGrant{
		{User: "usr_upmgr", Role: vault.Manager, Wrapped: v.wrap(v.mgrAge, "edit capability")},
		{User: "usr_upzed", Role: vault.Editor, Wrapped: v.wrap(v.edAge, "edit capability")},
	}, c.blob)
	if err != nil || w.Code != 204 {
		t.Fatalf("bind: %v %v", w, err)
	}
	c.doc.binding = b.ID()
	var code, code2 int
	if c.view, code = c.doc.lease(v.ed, false); code == 200 {
		c.editing, code2 = c.doc.lease(v.ed, true)
	}
	if code != 200 || code2 != 200 {
		t.Fatalf("leases: %d %d", code, code2)
	}
	return c
}

// reads is the status of each way to the content, by d or with the editor's leases.
func (c *closedVault) reads(d *signer) map[string]int {
	c.t.Helper()
	at, out := "/api/vaults/"+c.head.Vault, map[string]int{}
	get := func(name, method, path string, body []byte) {
		out[name] = serve(c.srv, d.request(method, path, body)).Code
	}
	get("version", "GET", c.doc.path()+"/versions/1", nil)
	get("latest", "GET", c.doc.path()+"/versions/latest", nil)
	get("tree", "GET", at+"/tree", nil)
	get("deletions", "GET", at+"/deletions", nil)
	get("editor", "GET", c.doc.path()+"/editor", nil)
	get("check", "POST", at+"/check", vaultJSON(map[string]any{"checkpoint": c.cp, "edit": false}))
	_, out["session"] = c.doc.lease(d, false)
	out["relay read"] = vaultRelayFixtureCheck(c.srv, c.view, c.room, false)
	out["relay write"] = vaultRelayFixtureCheck(c.srv, c.editing, c.room, true)
	r := httptest.NewRequest("GET", "/api/vault-relay/checkpoint", nil)
	r.Header.Set("Authorization", "Bearer "+c.view)
	r.Header.Set("KyDrive-Checkpoint-Blob", c.blob)
	out["checkpoint read"] = serve(c.srv, r).Code // none was written, so 404 is past the check
	return out
}

func (c *closedVault) expect(when string, d *signer, closed bool) {
	c.t.Helper()
	for name, code := range c.reads(d) {
		want := http.StatusOK
		switch {
		case closed && (name == "relay read" || name == "relay write" || name == "checkpoint read"):
			want = http.StatusForbidden
		case closed:
			want = http.StatusConflict
		case name == "check" || name == "relay read" || name == "relay write":
			want = http.StatusNoContent
		case name == "checkpoint read":
			want = http.StatusNotFound
		}
		if code != want {
			c.t.Errorf("%s: %s answered %d, want %d", when, name, code, want)
		}
	}
	if c.t.Failed() {
		c.t.FailNow()
	}
}

// repair is what a device needs to open the folder again, readable all along: the names and versions
// (feed) for a manager alone while the folder is closed. members is whether its list of members is
// still to be confirmed.
func (c *closedVault) repair(when string, members, closed bool) {
	c.t.Helper()
	at := "/api/vaults/" + c.head.Vault
	for _, d := range []*signer{c.mgrA, c.ed} {
		var log drive.VaultHistory
		if err := json.Unmarshal(c.call(d, "GET", at+"/records", nil, 200).Body.Bytes(), &log); err != nil || len(log.Records) != 2 || log.Restored != members {
			c.t.Fatalf("%s: %d records, restored=%v, %v", when, len(log.Records), log.Restored, err)
		}
		c.call(d, "GET", at+"/feed/receipts?epoch=0&after=0", nil, 200)
		c.call(d, "GET", at+"/notices", nil, 200)
		if closed && d != c.mgrA {
			c.call(d, "GET", at+"/feed", nil, 409)
			continue
		}
		var page struct{ Entries []json.RawMessage }
		if err := json.Unmarshal(c.call(d, "GET", at+"/feed", nil, 200).Body.Bytes(), &page); err != nil || len(page.Entries) != 2 {
			c.t.Fatalf("%s: the feed has %d entries, %v", when, len(page.Entries), err)
		}
	}
}

// After a restore of a hosted server nobody reads an encrypted folder, by any way, until a manager's
// device has shown that its members and its files are the ones the witness saw. An editor that was open
// is cut off too.
func TestRestoredFolderIsClosedOnAHostedServer(t *testing.T) {
	t.Parallel()
	c := newClosedVault(t, newHostedUploadVault(t))
	c.expect("before the restore", c.ed, false)
	c.repair("before the restore", false, false)
	mark := strconv.FormatInt(time.Now().Add(-time.Second).UnixMilli(), 10)
	for _, only := range []string{"restored", "feed_restored"} {
		execSQL(t, c.uploadVault, `UPDATE drive_vaults SET `+only+`=`+mark)
		for _, d := range []*signer{c.ed, c.mgrA} {
			c.expect(only+" alone", d, true)
		}
		c.repair(only+" alone", only == "restored", true)
		execSQL(t, c.uploadVault, `UPDATE drive_vaults SET `+only+`=0`)
	}
	execSQL(t, c.uploadVault, `UPDATE drive_vaults SET restored=`+mark+`,feed_restored=`+mark)
	c.expect("restored", c.ed, true)

	at := "/api/vaults/" + c.head.Vault
	fresh, err := c.witness.Current(t.Context(), c.receipts[0].Log)
	if err != nil {
		t.Fatal(err)
	}
	c.cp, c.doc.cp = fresh, fresh
	c.call(c.mgrA, "POST", at+"/replay", vaultJSON(vault.Replay{Checkpoint: fresh}), 200)
	c.expect("the members confirmed", c.ed, true)
	files := c.forwardFeed(c.mgrA, 0)
	c.call(c.ed, "POST", at+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": files}), 403)
	c.call(c.mgrA, "POST", at+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": files}), 204)
	c.expect("the files confirmed", c.ed, false)
	c.expect("the files confirmed", c.mgrA, false)
	c.repair("the files confirmed", false, false)
}

// The list of members of a restored folder can name somebody who was taken out of the workspace since:
// they get nothing of it, not even what repairs it.
func TestRestoredFolderGivesItsRecordsOnlyToTheWorkspace(t *testing.T) {
	t.Parallel()
	v, ws := newHostedUploadVault(t), uuid.NewString()
	execSQL(t, v, testGroups,
		`INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES('`+ws+`','Team',1048576,'`+v.org+`')`,
		`INSERT INTO groups(id,display_name,external_id,created_at,updated_at,org_id) VALUES('m','m','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'`+v.org+`'),('e','e','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'`+v.org+`')`,
		`INSERT INTO group_members VALUES('m','usr_upmgr'),('e','usr_upzed')`,
		`INSERT INTO drive_grants VALUES('`+ws+`','m','manager'),('`+ws+`','e','editor')`)
	v.call(v.mgrA, "PUT", "/api/vaults/"+v.head.Vault+"/workspace", vaultJSON(map[string]string{"workspace": ws}), 204)
	path, feed := "/api/vaults/"+v.head.Vault+"/records", "/api/vaults/"+v.head.Vault+"/feed"
	execSQL(t, v, `UPDATE drive_vaults SET restored=1,feed_restored=1`)
	v.call(v.mgrA, "GET", feed, nil, 200)
	v.call(v.ed, "GET", path, nil, 200)
	execSQL(t, v, `DELETE FROM drive_grants WHERE group_id='e'`)
	v.call(v.ed, "GET", path, nil, 403)
	v.call(v.ed, "GET", feed, nil, 403)
	v.call(v.mgrA, "GET", path, nil, 200)
	// The folder's manager was made a reader of the workspace meanwhile, then taken out of it.
	execSQL(t, v, `UPDATE drive_grants SET role='reader' WHERE group_id='m'`)
	v.call(v.mgrA, "GET", feed, nil, 409)
	execSQL(t, v, `DELETE FROM drive_grants`)
	v.call(v.mgrA, "GET", feed, nil, 403)
	v.call(v.mgrA, "GET", path, nil, 403)
}

// On a self-hosted server a restored folder stays readable, and says so.
func TestRestoredFolderIsReadableOnASelfHostedServer(t *testing.T) {
	t.Parallel()
	c := newClosedVault(t, newUploadVault(t))
	execSQL(t, c.uploadVault, `UPDATE drive_vaults SET restored=1,feed_restored=1`)
	c.call(c.ed, "GET", c.doc.path()+"/versions/1", nil, 200)
	c.call(c.ed, "GET", "/api/vaults/"+c.head.Vault+"/tree", nil, 200)
	c.repair("restored", true, false)
}
