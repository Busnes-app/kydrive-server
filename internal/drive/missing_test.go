package drive_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

func TestFindMissing(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	others := o.count(t, `SELECT COUNT(*) FROM drive_versions`)
	f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: "file"}, o.blob(t, o.teamA.ID, "one"), 0)
	noErr(t, "publish", err)
	f, err = o.d.Publish(o.ctx, "a1", f, o.blob(t, o.teamA.ID, "two"), 1)
	noErr(t, "publish", err)
	// More rows than two pages, and one of each other kind.
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := o.db.Exec(q, args...)
		noErr(t, "fixture", err)
	}
	for i := range 450 {
		exec(`INSERT INTO drive_versions(file_id,revision,blob,digest,size,created) VALUES(?,?,?,'d',1,'2026-01-01T00:00:00Z')`, f.ID, i+10, fmt.Sprintf("old-%d", i))
	}
	e := newPublicEnv(t, o.d)
	noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, "org-a", 1))
	l, err := o.d.CreatePublicLink(o.ctx, "a1", 4, 7, 100, 1<<20)
	noErr(t, "create link", err)
	_, err = o.d.AppendPublicLink(o.ctx, e.staging, "a1", l.ID, 0, 4, strings.NewReader("data"))
	noErr(t, "append link", err)
	open, err := o.d.CreatePublicLink(o.ctx, "a1", 4, 7, 100, 1<<20) // still uploading: names nothing
	noErr(t, "create link", err)
	_, err = o.d.CompletePublicLink(o.ctx, e.staging, e.blobs, "a1", l.ID)
	noErr(t, "complete link", err)
	exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a','vault','log',1,'h')`)
	for r := 1; r <= 2; r++ {
		exec(`INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a','vault','secret',?,?,'d',1,'{}')`, r, fmt.Sprintf("vault-%d", r))
	}
	exec(`INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES('org-a','vault','secret','h','bind','b')`)
	exec(`INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_digest,checkpoint_size) VALUES('editor','bind','check','d',1),('unfinished','bind','staged',NULL,1)`)

	find := func(has func(drive.Stored) (bool, error)) (checked int, missing []string, failed int, err error) {
		checked, err = drive.FindMissing(o.ctx, o.db, testdb.Postgres(), 0,
			func(_ context.Context, s drive.Stored) (bool, error) { return has(s) },
			func(s drive.Stored) {
				if s.Org != "org-a" {
					t.Errorf("org %q", s.Org)
				}
				missing = append(missing, fmt.Sprintf("%s %s %d %v", s.Kind, s.ID, s.Revision, s.Current))
			},
			func(drive.Stored, error) { failed++ })
		return
	}
	rows := others + 2 + 450 + 2 + 1 + 1
	seen := map[string]bool{}
	checked, missing, failed, err := find(func(s drive.Stored) (bool, error) {
		if seen[s.Blob] || s.Blob == "" || s.ID == open.ID || s.Blob == "staged" {
			t.Errorf("asked for %+v", s)
		}
		seen[s.Blob] = true
		return true, nil
	})
	if checked != rows || len(missing) != 0 || failed != 0 || err != nil {
		t.Fatalf("%d %v %d %v", checked, missing, failed, err)
	}
	checked, missing, failed, err = find(func(s drive.Stored) (bool, error) {
		if s.Kind == "file" && s.Revision == 300 {
			return false, errors.New("no answer")
		}
		return s.Kind == "file" && (s.ID != f.ID || s.Revision > 2), nil
	})
	want := []string{"file " + f.ID + " 1 false", "file " + f.ID + " 2 true", "vault secret 1 false", "vault secret 2 true", "checkpoint secret 0 true", "link " + l.ID + " 0 true"}
	if checked != rows-1 || !slices.Equal(missing, want) || failed != 1 || err != nil {
		t.Fatalf("%d %v %d %v, want %v", checked, missing, failed, err, want)
	}
	// Removed on purpose between the two questions.
	_, missing, _, err = find(func(s drive.Stored) (bool, error) {
		if s.Blob != "old-0" {
			return true, nil
		}
		exec(`DELETE FROM drive_versions WHERE blob='old-0'`)
		return false, nil
	})
	if len(missing) != 0 || err != nil {
		t.Fatalf("%v %v", missing, err)
	}
	if _, _, failed, err := find(func(drive.Stored) (bool, error) { return false, errors.New("no answer") }); err == nil || failed != 20 {
		t.Fatalf("%d %v", failed, err)
	}
}

// flakyRows is a database whose drive_versions query fails once, with a conflict, after the first
// of its three rows.
type flakyRows struct{ failed bool }

func (d *flakyRows) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *flakyRows) Driver() driver.Driver                        { return nil }
func (d *flakyRows) Prepare(string) (driver.Stmt, error)          { return nil, driver.ErrSkip }
func (d *flakyRows) Close() error                                 { return nil }
func (d *flakyRows) Commit() error                                { return nil }
func (d *flakyRows) Rollback() error                              { return nil }
func (d *flakyRows) Begin() (driver.Tx, error)                    { return d, nil }
func (d *flakyRows) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return d, nil
}
func (d *flakyRows) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	r := &versionRows{db: d}
	if strings.Contains(q, "FROM drive_versions v") {
		for _, id := range []string{"a", "b", "c"} {
			if id > args[0].Value.(string) {
				r.ids = append(r.ids, id)
			}
		}
	}
	return r, nil
}

type versionRows struct {
	db   *flakyRows
	ids  []string
	read int
}

func (r *versionRows) Columns() []string { return make([]string, 9) }
func (r *versionRows) Close() error      { return nil }
func (r *versionRows) Next(to []driver.Value) error {
	if r.read == 1 && !r.db.failed {
		r.db.failed = true
		return errors.New("conflict with recovery (SQLSTATE 40001)")
	}
	if r.read == len(r.ids) {
		return io.EOF
	}
	id := r.ids[r.read]
	r.read++
	copy(to, []driver.Value{id, int64(1), "", "", id, int64(1), true, id, ""})
	return nil
}

// A page that is read again after a conflict is the same page.
func TestFindMissingReadsAPageAgain(t *testing.T) {
	t.Parallel()
	source := &flakyRows{}
	db := sql.OpenDB(source)
	defer db.Close()
	var asked []string
	checked, err := drive.FindMissing(t.Context(), db, false, 0,
		func(_ context.Context, s drive.Stored) (bool, error) { asked = append(asked, s.ID); return true, nil },
		func(drive.Stored) {}, func(drive.Stored, error) {})
	if err != nil || !source.failed || checked != 3 || !slices.Equal(asked, []string{"a", "b", "c"}) {
		t.Fatalf("%d, asked for %q, %v", checked, asked, err)
	}
}
