package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/google/uuid"
)

// Compare the response before following redirects or decoding the body. A location,
// filename or resumable offset in a header would reveal a resource even on refusal.
func sameOrgResponse(t *testing.T, foreign, missing *httptest.ResponseRecorder) {
	t.Helper()
	if foreign.Code != missing.Code || !bytes.Equal(foreign.Body.Bytes(), missing.Body.Bytes()) {
		t.Fatalf("foreign: %d %q; missing: %d %q", foreign.Code, foreign.Body.Bytes(), missing.Code, missing.Body.Bytes())
	}
	for _, h := range []string{"Location", "Content-Type", "Content-Disposition", "Content-Length", "Content-Range", "ETag", "Last-Modified", "Upload-Offset", "DAV", "Lock-Token"} {
		if foreign.Header().Get(h) != missing.Header().Get(h) {
			t.Fatalf("foreign and missing responses differ in %s", h)
		}
	}
}

func requireStatus(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("got %d %s, want %d", w.Code, w.Body.String(), status)
	}
}

// Exercise valid, typed IDs in bodies, queries and compound paths. Keep A's
// authorized source or destination fixed when the other operand belongs to B.
func TestCrossOrgDriveRequests(t *testing.T) {
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	a, b := m.ids["org-a"], m.ids["org-b"]
	aw := "/api/drive/workspaces/" + a["workspace"]
	af := "/api/drive/files/" + a["file"]
	ctx, d := t.Context(), m.st.Drive()
	if err := m.st.Settings().SetSetting(ctx, "drive_guest_links", "on"); err != nil {
		t.Fatal(err)
	}

	// Retain an actual older revision. Purge and restore would both be valid for B.
	upload := "/api/drive/workspaces/" + b["workspace"] + "/uploads"
	requireStatus(t, send(t, m.srv, "POST", upload+"?name=plan.txt&file="+b["file"]+"&revision=1", "revised plan", m.session["b1"], ""), 201)

	trash, err := d.AddFolder(ctx, "b1", b["workspace"], "", "Old plans")
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := d.CopyFile(ctx, "b1", b["file"], drive.Location{Workspace: b["workspace"], Parent: trash.ID, Name: "discard.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.SetFolderTrash(ctx, "b1", trash.ID, true); err != nil {
		t.Fatal(err)
	}

	before := m.orgBState(t)
	type request struct{ method, path, body, foreign string }
	cases := []request{
		{"POST", "/api/drive/workspaces/ID/folders", `{"name":"new"}`, b["workspace"]},
		{"POST", aw + "/folders", `{"name":"new","parent":"ID"}`, b["folder"]},
		{"POST", aw + "/documents", `{"name":"new","kind":"whiteboard","parent":"ID"}`, b["folder"]},
		{"POST", "/api/drive/workspaces/ID/documents", `{"name":"new","kind":"whiteboard"}`, b["workspace"]},
		{"POST", "/api/drive/workspaces/ID/uploads?name=new.txt&revision=0", "contents", b["workspace"]},
		{"POST", aw + "/uploads?name=new.txt&parent=ID&revision=0", "contents", b["folder"]},
		{"POST", aw + "/uploads?name=plan.txt&file=ID&revision=2", "contents", b["file"]},
		{"POST", "/api/drive/workspaces/ID/upload-sessions", `{"name":"new.txt","size":4}`, b["workspace"]},
		{"POST", aw + "/upload-sessions", `{"name":"new.txt","size":4,"parent":"ID"}`, b["folder"]},
		{"POST", aw + "/upload-sessions", `{"file":"ID","size":4,"revision":2}`, b["file"]},
		{"GET", "/api/drive/workspaces/ID/files?trash=true", "", b["workspace"]},
		{"GET", "/api/drive/workspaces/ID/folders?trash=true", "", b["workspace"]},
		{"GET", "/api/drive/files/ID/versions", "", b["file"]},
		{"DELETE", "/api/drive/files/ID/versions/1", "", b["file"]},
		{"POST", "/api/drive/files/ID/restore", `{"revision":1,"expected":2}`, b["file"]},
		{"PUT", "/api/drive/files/ID/trash", `{"revision":2,"trashed":true}`, b["file"]},
		{"PUT", "/api/drive/folders/ID/trash", `{"trashed":true}`, b["folder"]},
		{"PUT", "/api/drive/folders/ID/trash", `{"trashed":false}`, trash.ID},
		{"DELETE", "/api/drive/folders/ID", "", trash.ID},
		{"DELETE", "/api/drive/files/ID", "", deleted.ID},
		{"PUT", af + "/location", `{"workspace":"ID","revision":1,"name":"moved.txt"}`, b["workspace"]},
		{"POST", af + "/copy", `{"workspace":"ID","name":"copy.txt"}`, b["workspace"]},
		{"PUT", "/api/drive/folders/" + a["folder"] + "/location", `{"parent":"ID","name":"moved"}`, b["folder"]},
		{"PUT", aw + "/grants/ID", `{"role":"reader"}`, b["group"]},
		{"PUT", "/api/drive/workspaces/ID/grants/" + a["group"], `{"role":"editor"}`, b["workspace"]},
		{"PUT", "/api/drive/workspaces/ID/sharing", `{"editors_share":true}`, b["workspace"]},
		{"PUT", af + "/shares", `{"principal_kind":"user","principal_id":"ID","role":"reader"}`, "b2"},
		{"PUT", af + "/shares", `{"principal_kind":"group","principal_id":"ID","role":"reader"}`, b["group"]},
	}
	for _, kind := range []string{"file", "folder"} {
		path := "/api/drive/" + kind + "s/ID/"
		cases = append(cases,
			request{"GET", path + "shares", "", b[kind]},
			request{"PUT", path + "shares", `{"principal_kind":"user","principal_id":"a2","role":"editor"}`, b[kind]},
			request{"GET", path + "guest-links", "", b[kind]},
			request{"POST", path + "guest-links", `{"days":1}`, b[kind]},
		)
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			call := func(id string) *httptest.ResponseRecorder {
				return send(t, m.srv, tc.method, strings.ReplaceAll(tc.path, "ID", id), strings.ReplaceAll(tc.body, "ID", id), m.session["a1"], "")
			}
			foreign, missing := call(tc.foreign), call(uuid.NewString())
			sameOrgResponse(t, foreign, missing)
			switch missing.Code {
			case 400, 403, 404:
			default:
				t.Fatalf("expected refusal, got %d %s", missing.Code, missing.Body.String())
			}
		})
	}
	if m.orgBState(t) != before {
		t.Fatal("org B's drive state changed")
	}
}

func compareMissing(t *testing.T, foreignID string, want int, call func(string) *httptest.ResponseRecorder) {
	t.Helper()
	foreign, missing := call(foreignID), call(uuid.NewString())
	sameOrgResponse(t, foreign, missing)
	requireStatus(t, missing, want)
}

func TestCrossOrgResumableUpload(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	path := "/api/drive/workspaces/" + m.ids["org-b"]["workspace"] + "/upload-sessions"
	start := send(t, m.srv, "POST", path, `{"name":"report.txt","size":6}`, m.session["b1"], "")
	requireStatus(t, start, 201)
	var session drive.UploadSession
	if err := json.Unmarshal(start.Body.Bytes(), &session); err != nil || session.ID == "" {
		t.Fatalf("start upload: %s (%v)", start.Body, err)
	}
	const base = "/api/drive/upload-sessions/"
	requireStatus(t, putChunk(t, m.srv, m.session["b1"], session.ID, "bytes 0-2/6", "one"), 204)
	before := m.orgBState(t)
	compareMissing(t, session.ID, 403, func(id string) *httptest.ResponseRecorder {
		return m.call("a1", "", "GET", base+id)
	})
	compareMissing(t, session.ID, 403, func(id string) *httptest.ResponseRecorder {
		return putChunk(t, m.srv, m.session["a1"], id, "bytes 3-5/6", "bad")
	})
	if m.orgBState(t) != before {
		t.Fatal("foreign append changed staged upload")
	}
	requireStatus(t, putChunk(t, m.srv, m.session["b1"], session.ID, "bytes 3-5/6", "two"), 204)
	before = m.orgBState(t)
	compareMissing(t, session.ID, 403, func(id string) *httptest.ResponseRecorder {
		return m.call("a1", "", "POST", base+id+"/complete")
	})
	compareMissing(t, session.ID, 403, func(id string) *httptest.ResponseRecorder {
		return m.call("a1", "", "DELETE", base+id)
	})
	if m.orgBState(t) != before {
		t.Fatal("foreign completion or cancellation changed org B")
	}
	completed := m.call("b1", "", "POST", base+session.ID+"/complete")
	requireStatus(t, completed, 201)
	var f drive.File
	if err := json.Unmarshal(completed.Body.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	got := m.call("b1", "", "GET", "/api/drive/files/"+f.ID+"/download")
	requireStatus(t, got, 200)
	if got.Body.String() != "onetwo" {
		t.Fatal("staged bytes changed")
	}
}

func TestCrossOrgGroupMembership(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	before := m.orgBState(t)
	for _, method := range []string{"GET", "PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			body := ""
			if method == "PATCH" {
				body = `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"add","path":"members","value":[{"value":"a1"}]}]}`
			}
			compareMissing(t, m.ids["org-b"]["group"], 404, func(id string) *httptest.ResponseRecorder {
				return m.callBody("a1", "", method, "/scim/v2/Groups/"+id, body)
			})
		})
	}
	ws, err := m.st.Drive().Workspaces(t.Context(), "a1", false)
	if err != nil {
		t.Fatal(err)
	}
	has := func(id string) bool {
		return slices.ContainsFunc(ws, func(w drive.Workspace) bool { return w.ID == id })
	}
	if !has(m.ids["org-a"]["workspace"]) || has(m.ids["org-b"]["workspace"]) {
		t.Fatal("group grants returned the wrong workspaces")
	}
	if m.orgBState(t) != before {
		t.Fatal("group membership changed")
	}
}

// A hosted drive lists no group folder, one that already exists included, and changes nothing
// about it.
func TestHostedListsNoGroupFolders(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	group := m.ids["org-a"]["workspace"]
	mine, err := m.st.Drive().EnsurePersonalWorkspace(t.Context(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	w := m.call("a1", "", "GET", "/api/drive/workspaces")
	requireStatus(t, w, 200)
	var list []drive.Workspace
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].ID != mine {
		t.Fatalf("a member's list: %s, %v, want only %s", w.Body, err, mine)
	}
	if n := m.count(t, `SELECT COUNT(*) FROM drive_workspaces w JOIN drive_grants g ON g.workspace=w.id WHERE w.id=? AND w.deleted_at=''`, group); n == 0 {
		t.Fatal("the group folder or its members' access is gone")
	}
}

func TestCrossOrgAdminRequests(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	b := m.ids["org-b"]
	before := m.orgBState(t)
	for route, class := range adminClass {
		t.Run(route, func(t *testing.T) {
			method, path, ok := strings.Cut(route, " ")
			if !ok {
				method, path = "POST", route
			}
			resource := b["workspace"]
			body := "{}"
			if strings.HasSuffix(path, "/handover") {
				resource, body = b["personal"], `{"user":"a2"}`
			} else if strings.HasSuffix(path, "/restore") {
				resource = b["deleted"]
			}
			// Public-link staff hooks validate the notice first; give them one so the org check runs.
			if strings.HasPrefix(path, "/api/staff/public-") && method == "POST" {
				body = `{"account":"b1","notice":"N1"}`
				if strings.HasSuffix(path, "/restore") {
					body = `{"notice":"N1"}`
				}
			}
			call := func(user, org, id string) *httptest.ResponseRecorder {
				if route == "POST /api/staff/vault-releases" { // names its workspace in the body
					body = fmt.Sprintf(`{"vault":%q,"user":"b1","confirmed_by":"b2","reason":"ticket","until":%q,"administrators":"told"}`,
						id, time.Now().Add(time.Hour).Format(time.RFC3339))
				}
				return m.callBody(user, org, method, pathParam.ReplaceAllString(path, id), body)
			}
			memberStatus := 403
			if class == "singleTenantAdmin" {
				memberStatus = 404
			}
			// A customer cannot select B even by naming it explicitly.
			foreign := call("a1", "org-b", resource)
			sameOrgResponse(t, foreign, call("a1", "org-b", uuid.NewString()))
			sameOrgResponse(t, foreign, call("a1", "missing-org", resource))
			requireStatus(t, foreign, memberStatus)
			if class != "orgAdmin" {
				return
			}
			noOrg := call("staff", "", resource)
			sameOrgResponse(t, noOrg, call("staff", "", uuid.NewString()))
			sameOrgResponse(t, noOrg, call("staff", "missing-org", resource))
			requireStatus(t, noOrg, 400)
			if !strings.Contains(noOrg.Body.String(), `"org_required"`) {
				t.Fatal("missing org selection error")
			}
			if method == "POST" {
				want := 404
				if strings.HasSuffix(path, "/handover") {
					want = 400
				}
				compareMissing(t, resource, want, func(id string) *httptest.ResponseRecorder { return call("staff", "org-a", id) })
			}
		})
	}
	if m.orgBState(t) != before {
		t.Fatal("administration changed org B")
	}
}
