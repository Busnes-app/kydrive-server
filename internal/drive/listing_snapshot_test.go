package drive_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
)

// What a listing promises: access removed before its transaction starts is always refused; a
// listing already past its authorization may finish, from the snapshot it authorized against.
func TestListingHonoursAccessRemovedBeforeItStarts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := migrated.Single(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	other := testdb.Open(t, cfg) // another writer, outside the store's pool
	for _, u := range []*store.User{{ID: "admin", Username: "admin", Role: "admin", Status: "active", SSOProvider: "local"}, {ID: "worker", Username: "worker", Role: "user", Status: "active", SSOProvider: "scim"}} {
		if err := st.Users().CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "team", DisplayName: "Team", ExternalID: "external-team", Members: []string{"worker"}}, true); err != nil {
		t.Fatal(err)
	}
	d := st.Drive()
	w, err := d.CreateWorkspace(ctx, "admin", "Organization", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Grant(ctx, "admin", w.ID, "team", "editor"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Publish(ctx, "worker", drive.File{Workspace: w.ID, Name: "plan.txt"}, blob(t, t.TempDir(), "x"), 0); err != nil {
		t.Fatal(err)
	}
	revoke := func() {
		if _, err := other.Exec(`DELETE FROM group_members WHERE user_id='worker'`); err != nil {
			t.Error(err)
		}
	}

	// Removed while the listing runs, after its authorization: it may finish.
	files, err := drive.FilesPausing(ctx, d, "worker", w.ID, revoke)
	if err != nil || len(files) != 1 {
		t.Fatalf("a listing already authorized: %v, %d files", err, len(files))
	}
	// Removed before the listing starts: refused.
	if _, err := d.Files(ctx, "worker", w.ID, false); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("a listing after the removal: %v", err)
	}
	if _, err := d.Folders(ctx, "worker", w.ID, false); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("folders after the removal: %v", err)
	}
	if ws, err := d.Workspaces(ctx, "worker", false); err != nil || len(ws) != 0 {
		t.Fatalf("workspaces after the removal: %v %v", ws, err)
	}
}
