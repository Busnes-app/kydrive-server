package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

func TestShareRoutes(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	loginAs(t, srv, st, "shareadmin", "admin")
	owner := loginAs(t, srv, st, "owner", "user")
	guest := loginAs(t, srv, st, "guest", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "owners", DisplayName: "Owners", Members: []string{"usr_owner"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_shareadmin", "Projects", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_shareadmin", w.ID, "owners", "manager"); err != nil {
		t.Fatal(err)
	}
	folder, err := st.Drive().AddFolder(ctx, "usr_owner", w.ID, "", "Proposal")
	if err != nil {
		t.Fatal(err)
	}
	out := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/uploads?name=draft.txt&parent="+folder.ID+"&revision=0", "draft text", owner, "")
	var file struct{ ID string }
	if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &file) != nil {
		t.Fatalf("upload %d %s", out.Code, out.Body.String())
	}
	expect := func(got int, want int, what string) {
		t.Helper()
		if got != want {
			t.Fatalf("%s: %d, want %d", what, got, want)
		}
	}

	// The owner finds the guest by name and shares the folder.
	people := send(t, srv, "GET", "/api/drive/people?q=gue", "", owner, "")
	if people.Code != 200 || !strings.Contains(people.Body.String(), `"id":"usr_guest"`) || strings.Contains(people.Body.String(), "@") {
		t.Fatalf("people %d %s", people.Code, people.Body.String())
	}
	expect(send(t, srv, "GET", "/api/drive/folders/"+folder.ID+"/children", "", guest, "").Code, 403, "children before sharing")
	share := send(t, srv, "PUT", "/api/drive/folders/"+folder.ID+"/shares", `{"principal_kind":"user","principal_id":"usr_guest","role":"reader"}`, owner, "")
	var sh struct{ ID string }
	if share.Code != 200 || json.Unmarshal(share.Body.Bytes(), &sh) != nil {
		t.Fatalf("share %d %s", share.Code, share.Body.String())
	}
	mine := send(t, srv, "GET", "/api/drive/shared-with-me", "", guest, "")
	if mine.Code != 200 || !strings.Contains(mine.Body.String(), `"name":"Proposal"`) || !strings.Contains(mine.Body.String(), `"role":"reader"`) {
		t.Fatalf("shared with me %d %s", mine.Code, mine.Body.String())
	}
	children := send(t, srv, "GET", "/api/drive/folders/"+folder.ID+"/children", "", guest, "")
	if children.Code != 200 || !strings.Contains(children.Body.String(), `"name":"draft.txt"`) {
		t.Fatalf("children %d %s", children.Code, children.Body.String())
	}
	if got := send(t, srv, "GET", "/api/drive/files/"+file.ID+"/download", "", guest, ""); got.Code != 200 || got.Body.String() != "draft text" {
		t.Fatalf("download %d", got.Code)
	}
	expect(send(t, srv, "GET", "/api/drive/workspaces/"+w.ID+"/files", "", guest, "").Code, 403, "whole workspace")
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/uploads?name=x.txt&parent="+folder.ID+"&revision=0", "x", guest, "").Code, 403, "reader upload")
	expect(send(t, srv, "GET", "/api/drive/folders/"+folder.ID+"/shares", "", guest, "").Code, 403, "share holder lists shares")
	expect(send(t, srv, "PUT", "/api/drive/workspaces/"+w.ID+"/sharing", `{"editors_share":true}`, guest, "").Code, 403, "outsider changes sharing")
	expect(send(t, srv, "PUT", "/api/drive/workspaces/"+w.ID+"/sharing", `{"editors_share":true}`, owner, "").Code, 200, "manager changes sharing")

	// Editor rights let the guest upload into the shared folder only.
	if got := send(t, srv, "PUT", "/api/drive/folders/"+folder.ID+"/shares", `{"principal_kind":"user","principal_id":"usr_guest","role":"editor"}`, owner, ""); got.Code != 200 {
		t.Fatalf("upgrade %d %s", got.Code, got.Body.String())
	}
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/uploads?name=notes.txt&parent="+folder.ID+"&revision=0", "n", guest, "").Code, 201, "editor upload into share")
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/uploads?name=root.txt&revision=0", "n", guest, "").Code, 403, "editor upload outside share")
	// Every action Shared with me offers an editor inside a shared folder (Q1) is item-authorized.
	sub := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/folders", `{"parent":"`+folder.ID+`","name":"Drafts"}`, guest, "")
	var subFolder struct{ ID string }
	if sub.Code != 201 || json.Unmarshal(sub.Body.Bytes(), &subFolder) != nil {
		t.Fatalf("editor new folder %d %s", sub.Code, sub.Body.String())
	}
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/documents", `{"parent":"`+folder.ID+`","name":"Plan","kind":"whiteboard"}`, guest, "").Code, 201, "editor new document")
	expect(send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", `{"parent":"`+folder.ID+`","name":"big.bin","size":1}`, guest, "").Code, 201, "editor resumable upload")
	expect(send(t, srv, "PUT", "/api/drive/folders/"+subFolder.ID+"/location", `{"parent":"`+folder.ID+`","name":"Old drafts"}`, guest, "").Code, 200, "editor renames a folder")
	expect(send(t, srv, "PUT", "/api/drive/files/"+file.ID+"/location", `{"revision":1,"workspace":"`+w.ID+`","parent":"`+folder.ID+`","name":"draft v1.txt"}`, guest, "").Code, 200, "editor renames a file")
	expect(send(t, srv, "PUT", "/api/drive/folders/"+subFolder.ID+"/trash", `{"trashed":true}`, guest, "").Code, 200, "editor trashes a folder")
	expect(send(t, srv, "PUT", "/api/drive/folders/"+folder.ID+"/location", `{"parent":"","name":"Renamed share"}`, guest, "").Code, 403, "editor renames the shared folder itself")

	expect(send(t, srv, "DELETE", "/api/drive/shares/"+sh.ID, "", guest, "").Code, 403, "share holder removes share")
	expect(send(t, srv, "DELETE", "/api/drive/shares/"+sh.ID, "", owner, "").Code, 204, "owner removes share")
	expect(send(t, srv, "GET", "/api/drive/folders/"+folder.ID+"/children", "", guest, "").Code, 403, "children after unsharing")
}

// Somebody a single file is shared with has no list it is in. The file's own answer says all that the
// owner's list does, for an app to check what it downloaded (digest).
func TestSharedFileAnswersAsTheListDoes(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	owner, guest := loginAs(t, srv, st, "owner", "user"), loginAs(t, srv, st, "guest", "user")
	read := func(path string, as *http.Cookie, out any) {
		t.Helper()
		if got := send(t, srv, "GET", path, "", as, ""); got.Code != 200 || json.Unmarshal(got.Body.Bytes(), out) != nil {
			t.Fatalf("%s: %d %s", path, got.Code, got.Body)
		}
	}
	mine, err := st.Drive().EnsurePersonalWorkspace(t.Context(), "usr_owner")
	if err != nil {
		t.Fatal(err)
	}
	files := "/api/drive/workspaces/" + mine
	if got := send(t, srv, "POST", files+"/uploads?name=draft.txt&revision=0&mtime=2020-01-02T03:04:05Z", "draft text", owner, ""); got.Code != 201 {
		t.Fatalf("upload %d %s", got.Code, got.Body)
	}
	var list []map[string]any
	read(files+"/files", owner, &list)
	if len(list) != 1 || list[0]["digest"] == "" || list[0]["modified"] == list[0]["mtime"] {
		t.Fatalf("list %v", list)
	}
	path := "/api/drive/files/" + list[0]["id"].(string)
	if got := send(t, srv, "PUT", path+"/shares", `{"principal_kind":"user","principal_id":"usr_guest","role":"reader"}`, owner, ""); got.Code != 200 {
		t.Fatalf("share %d %s", got.Code, got.Body)
	}
	var file map[string]any
	read(path, guest, &file)
	delete(list[0], "trashed") // a trashed file has no answer here
	for k, want := range list[0] {
		if got, ok := file[k]; !ok || got != want {
			t.Errorf("%s: %v, the list says %v", k, got, want)
		}
	}
}
