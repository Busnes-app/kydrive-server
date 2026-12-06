package drive_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/google/uuid"
)

// removals records every removal as "<org>/<name>".
type removals struct {
	got  []string
	fail bool // every tree removal fails
}

type countingStore struct {
	objects.Store
	org string
	r   *removals
}

func (c countingStore) Remove(ctx context.Context, names ...string) error {
	for _, n := range names {
		c.r.got = append(c.r.got, c.org+"/"+n)
	}
	return c.Store.Remove(ctx, names...)
}

type countingTree struct {
	objects.Tree
	org string
	r   *removals
}

func (c countingTree) RemoveAll(ctx context.Context, name string) error {
	c.r.got = append(c.r.got, c.org+"/"+name)
	if c.r.fail {
		return errors.New("removal refused")
	}
	return c.Tree.RemoveAll(ctx, name)
}

// twoOrgs is a scoped store and tree over orgs org-a and org-b, as the hosted backend selects them.
func twoOrgs(t *testing.T) (objects.ScopedStore, objects.ScopedTree, map[string]string, *removals) {
	root, r := t.TempDir(), &removals{}
	dirs := map[string]string{"org-a": filepath.Join(root, "a"), "org-b": filepath.Join(root, "b")}
	st := objects.ScopedStore{
		Select: func(org string) (objects.Store, error) { return countingStore{objects.Dir(dirs[org]), org, r}, nil },
		All: func(context.Context) ([]objects.Store, error) {
			return []objects.Store{countingStore{objects.Dir(dirs["org-a"]), "org-a", r}, countingStore{objects.Dir(dirs["org-b"]), "org-b", r}}, nil
		},
	}
	tree := objects.ScopedTree{
		Select: func(org string) (objects.Tree, error) { return countingTree{objects.DirTree(dirs[org]), org, r}, nil },
		All: func(context.Context) ([]objects.Tree, error) {
			return []objects.Tree{countingTree{objects.DirTree(dirs["org-a"]), "org-a", r}, countingTree{objects.DirTree(dirs["org-b"]), "org-b", r}}, nil
		},
	}
	return st, tree, dirs, r
}

func aged(t *testing.T, path string, dir bool) {
	t.Helper()
	var err error
	if dir {
		err = os.MkdirAll(path, 0o700)
	} else if err = os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		err = os.WriteFile(path, []byte("x"), 0o600)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err == nil {
		err = os.Chtimes(path, old, old)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func sameRemovals(t *testing.T, what string, r *removals, want ...string) {
	t.Helper()
	slices.Sort(r.got)
	slices.Sort(want)
	if !slices.Equal(r.got, want) {
		t.Fatalf("%s removed %v, want only %v", what, r.got, want)
	}
}

// F12: each removal happens in its own org's namespace, never fanned out across every org.
func TestRemovalsStayInTheirOrg(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, tree, dirs, r := twoOrgs(t)
	x, y := uuid.NewString(), uuid.NewString()
	if err := drive.RemoveOrgBlobs(st, []drive.OrgBlob{{Org: "org-a", ID: x}, {Org: "org-b", ID: y}, {Org: "org-a", ID: y}}); err != nil {
		t.Fatal(err)
	}
	sameRemovals(t, "RemoveOrgBlobs", r, "org-a/"+x, "org-b/"+y, "org-a/"+y)

	// The orphan sweep removes an orphan in the namespace it listed it in.
	d, _, _ := fixture(t)
	r.got = nil
	aged(t, filepath.Join(dirs["org-a"], x), false)
	aged(t, filepath.Join(dirs["org-b"], y), false)
	if n, err := d.Drive().SweepOrphans(ctx, st, time.Hour); err != nil || n != 2 {
		t.Fatalf("swept %d, %v", n, err)
	}
	sameRemovals(t, "SweepOrphans", r, "org-a/"+x, "org-b/"+y)

	// So does upload expiry for staging residue.
	r.got = nil
	aged(t, filepath.Join(dirs["org-a"], x), true)
	if _, err := d.Drive().ExpireUploads(ctx, tree); err != nil {
		t.Fatal(err)
	}
	sameRemovals(t, "ExpireUploads", r, "org-a/"+x)
	// A failed residue removal is reported, not lost.
	r.fail = true
	aged(t, filepath.Join(dirs["org-b"], y), true)
	if _, err := d.Drive().ExpireUploads(ctx, tree); err == nil {
		t.Fatal("ExpireUploads hid a failed residue removal")
	}
	r.fail = false

	// A cancelled upload's staging goes in its session's org only.
	o := poolOrgs(t)
	u := startUpload(t, o.d, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "big.bin", Size: 5})
	r.got = nil
	if err := o.d.CancelUpload(ctx, tree, "a1", u.ID); err != nil {
		t.Fatal(err)
	}
	sameRemovals(t, "CancelUpload", r, "org-a/"+u.ID)
}
