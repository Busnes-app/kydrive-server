package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

// A linked computer drops its copy of a workspace that a successful list leaves out, and of a
// workspace or file KyDrive answers 403, 404 (or, for the feed, 410) for. So a database error
// while reading what it syncs must never look like either: each read, the reads of a file or
// folder by its ID included, answers exactly what it answered before, or a 5xx. Each table
// those reads use is made unreadable in turn after sign-in (renamed away from a second
// connection, so the device's own credential still checks).
func TestStoreErrorsNeverLookLikeLostAccess(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	ctx := context.Background()
	loginAs(t, srv, st, "lostadmin", "admin")
	user := loginAs(t, srv, st, "lostuser", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "lostgroup", DisplayName: "Sync", Members: []string{"usr_lostuser"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_lostadmin", "Team", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_lostadmin", w.ID, "lostgroup", "editor"); err != nil {
		t.Fatal(err)
	}
	d := linkSigned(t, srv, user, strings.ToLower(strings.TrimRight(cfg.Server.AppURL, "/")))
	out := serve(srv, d.request("POST", "/api/drive/workspaces/"+w.ID+"/folders", []byte(`{"name":"Synced","parent":""}`)))
	var folder struct{ ID string }
	if out.Code != http.StatusCreated || json.Unmarshal(out.Body.Bytes(), &folder) != nil || folder.ID == "" {
		t.Fatal("folder", out.Code, out.Body.String())
	}
	out = serve(srv, d.request("POST", "/api/drive/workspaces/"+w.ID+"/uploads?name=notes.txt&revision=0&parent="+folder.ID, []byte("synced bytes")))
	var file struct{ ID string }
	if out.Code != http.StatusCreated || json.Unmarshal(out.Body.Bytes(), &file) != nil || file.ID == "" {
		t.Fatal("upload", out.Code, out.Body.String())
	}
	reads := []string{
		"/api/drive/workspaces",
		"/api/drive/workspaces/" + w.ID + "/changes?after=0&limit=1000",
		"/api/drive/workspaces/" + w.ID + "/snapshot?after=&limit=1000",
		"/api/drive/workspaces/" + w.ID + "/files",
		"/api/drive/workspaces/" + w.ID + "/folders",
		"/api/drive/files/" + file.ID,
		"/api/drive/files/" + file.ID + "/download",
		"/api/drive/files/" + file.ID + "/versions",
		"/api/drive/folders/" + folder.ID + "/children",
	}
	read := func(path string) *httptest.ResponseRecorder { return serve(srv, d.request("GET", path, nil)) }
	before := map[string]*httptest.ResponseRecorder{}
	for _, path := range reads {
		if before[path] = read(path); before[path].Code != http.StatusOK {
			t.Fatal(path, before[path].Code, before[path].Body.String())
		}
	}

	// Every table these reads use and the device's sign-in does not.
	for _, table := range []string{"drive_workspaces", "drive_grants", "group_members", "drive_files", "drive_folders", "drive_versions", "drive_changes", "drive_change_floor", "drive_shares", "drive_personal_workspaces"} {
		rawDB(t, cfg, `ALTER TABLE `+table+` RENAME TO `+table+`_unreadable`)
		for _, path := range reads {
			got, was := read(path), before[path]
			if got.Code >= 500 || got.Code == was.Code && got.Body.String() == was.Body.String() {
				continue
			}
			t.Errorf("%s unreadable: GET %s answered %d %s, before %d", table, path, got.Code, strings.TrimSpace(got.Body.String()), was.Code)
		}
		rawDB(t, cfg, `ALTER TABLE `+table+`_unreadable RENAME TO `+table)
	}
	for _, path := range reads {
		if got := read(path); got.Code != http.StatusOK || got.Body.String() != before[path].Body.String() {
			t.Fatal("after the tables came back:", path, got.Code, got.Body.String())
		}
	}
}
