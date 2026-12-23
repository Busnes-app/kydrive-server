package drive_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/google/uuid"
)

// StoragePrefixes reads the orgs a sweep covers 500 at a time and answers exactly what
// ObjectPrefix answers for each: tombstones and unusable rows included, unserved cells left out.
func TestStoragePrefixesMatchObjectPrefix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg, cfg.Cells = "multi", uuid.NewString(), []string{"e2e-1", "e2e-2"}
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := st.Drive()
	if err := d.ConfigureCells(ctx); err != nil {
		t.Fatal(err)
	}
	raw := testdb.Open(t, cfg)
	insert := func(id, home, status string) {
		t.Helper()
		if _, err := raw.Exec(`INSERT INTO drive_orgs(id,status,revision,enabled,home_region) VALUES(?,?,1,1,?)`, id, status, home); err != nil {
			t.Fatal(err)
		}
	}
	var want []string
	for i := range 1101 { // three pages
		id := uuid.NewString()
		insert(id, []string{"e2e-1", "e2e-2"}[i%2], []string{"active", "deleted"}[min(i%7, 1)])
		want = append(want, id)
	}
	insert("Not-A-UUID", "e2e-1", "active") // listed, refused as ObjectPrefix refuses it
	want = append(want, "Not-A-UUID")
	insert(uuid.NewString(), "e2e-9", "active") // a cell this deployment does not serve
	insert(uuid.NewString(), "", "active")      // no storage
	slices.Sort(want)

	got, err := d.StoragePrefixes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var orgs []string
	for _, p := range got {
		orgs = append(orgs, p.Org)
		prefix, err := d.ObjectPrefix(ctx, p.Org)
		if prefix != p.Prefix || fmt.Sprint(err) != fmt.Sprint(p.Err) {
			t.Errorf("%s: StoragePrefixes %q %v, ObjectPrefix %q %v", p.Org, p.Prefix, p.Err, prefix, err)
		}
	}
	if !slices.Equal(orgs, want) {
		t.Fatalf("listed %d orgs, want %d in ID order", len(orgs), len(want))
	}
}
