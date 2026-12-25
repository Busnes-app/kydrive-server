package drive_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

	var mu sync.Mutex
	size := func(has bool, s drive.Stored) (int64, error) {
		if !has {
			return 0, fs.ErrNotExist
		}
		if s.Home != "" {
			return drive.OrgSealedSize(s.Org, s.Size), nil
		}
		return drive.SealedSize(s.Size), nil
	}
	find := func(has func(drive.Stored) (bool, error)) (checked int, missing []string, failed int, err error) {
		checked, err = drive.FindMissing(o.ctx, o.db, testdb.Postgres(), 0, 8,
			func(_ context.Context, s drive.Stored) (int64, error) {
				mu.Lock()
				defer mu.Unlock()
				ok, err := has(s)
				if err != nil {
					return 0, err
				}
				return size(ok, s)
			},
			func(s drive.Stored, disk int64) {
				if s.Org != "org-a" || disk != drive.NotStored {
					t.Errorf("org %q, size %d", s.Org, disk)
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

// Content that was cut short, or belongs to another file, is not there either.
func TestFindMissingComparesSizes(t *testing.T) {
	t.Parallel()
	const chunk = 64 << 10
	for _, tt := range []struct {
		name string
		s    drive.Stored
		disk int64
		ok   bool
	}{
		{"whole", drive.Stored{Org: "o", Home: "eu", Size: chunk + 1, Sealed: true}, drive.OrgSealedSize("o", chunk+1), true},
		{"one byte short", drive.Stored{Org: "o", Home: "eu", Size: chunk + 1, Sealed: true}, drive.OrgSealedSize("o", chunk+1) - 1, false},
		{"one byte more", drive.Stored{Org: "o", Home: "eu", Size: chunk + 1, Sealed: true}, drive.OrgSealedSize("o", chunk+1) + 1, false},
		{"nothing", drive.Stored{Org: "o", Home: "eu", Sealed: true}, 0, false},
		{"empty file", drive.Stored{Org: "o", Home: "eu", Sealed: true}, drive.OrgSealedSize("o", 0), true},
		{"another org's format", drive.Stored{Org: "o", Home: "eu", Size: 9, Sealed: true}, drive.SealedSize(9), false},
		{"not sealed on hosted", drive.Stored{Org: "o", Home: "eu", Size: 9}, 9, false},
		{"single-tenant", drive.Stored{Org: "local", Size: 9, Sealed: true}, drive.SealedSize(9), true},
		{"single-tenant, plain where sealed", drive.Stored{Org: "local", Size: 9, Sealed: true}, 9, false},
		{"single-tenant, before sealing", drive.Stored{Org: "local", Size: 9}, 9, true},
		{"single-tenant, sealed since", drive.Stored{Org: "local", Size: 9}, drive.SealedSize(9), true},
		{"single-tenant, before sealing, short", drive.Stored{Org: "local", Size: 9}, 8, false},
	} {
		if got := tt.s.SizeOK(tt.disk); got != tt.ok {
			t.Errorf("%s: %v", tt.name, got)
		}
	}

	o := multiTenant(t)
	f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: "file"}, o.blob(t, o.teamA.ID, "one"), 0)
	noErr(t, "publish", err)
	var got []string
	_, err = drive.FindMissing(o.ctx, o.db, testdb.Postgres(), 0, 4,
		func(_ context.Context, s drive.Stored) (int64, error) {
			if s.Size != 3 && s.ID == f.ID {
				t.Errorf("size %d", s.Size)
			}
			if s.ID == f.ID {
				return 17, nil
			}
			return 0, fs.ErrNotExist
		},
		func(s drive.Stored, disk int64) {
			if s.ID == f.ID {
				got = append(got, fmt.Sprint(s.Revision, disk))
			}
		}, func(s drive.Stored, err error) { t.Error(s, err) })
	if err != nil || !slices.Equal(got, []string{"1 17"}) {
		t.Fatalf("%v %v", got, err)
	}
}

// It asks side by side, never for more than it may, and stops when the storage does not answer.
func TestFindMissingAsksSideBySide(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	f, err := o.d.Publish(o.ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: "file"}, o.blob(t, o.teamA.ID, "one"), 0)
	noErr(t, "publish", err)
	for i := range 120 {
		_, err := o.db.Exec(`INSERT INTO drive_versions(file_id,revision,blob,digest,size,created) VALUES(?,?,?,'d',1,'2026-01-01T00:00:00Z')`, f.ID, i+10, fmt.Sprintf("old-%d", i))
		noErr(t, "fixture", err)
	}
	const atOnce = 5
	var now, most atomic.Int64
	full := make(chan struct{}) // closed once atOnce are asked
	var once sync.Once
	_, err = drive.FindMissing(o.ctx, o.db, testdb.Postgres(), 0, atOnce, func(ctx context.Context, s drive.Stored) (int64, error) {
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		if n == atOnce {
			once.Do(func() { close(full) })
		}
		select {
		case <-full:
		case <-time.After(20 * time.Second):
			return 0, errors.New("asked alone")
		}
		return 0, fs.ErrNotExist
	}, func(drive.Stored, int64) {}, func(s drive.Stored, err error) { t.Error(s.ID, err) })
	if err != nil || most.Load() != atOnce {
		t.Fatalf("%d at once, %v", most.Load(), err)
	}
	ctx, stop := context.WithCancel(o.ctx)
	defer stop()
	asked := 0
	_, err = drive.FindMissing(ctx, o.db, testdb.Postgres(), 0, 1, func(context.Context, drive.Stored) (int64, error) {
		if asked++; asked == 7 {
			stop()
		}
		return 0, fs.ErrNotExist
	}, func(drive.Stored, int64) {}, func(drive.Stored, error) {})
	if !errors.Is(err, context.Canceled) || asked != 7 {
		t.Fatalf("asked %d, %v", asked, err)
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

func (r *versionRows) Columns() []string { return make([]string, 11) }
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
	copy(to, []driver.Value{id, int64(1), "", "", id, int64(1), true, id, "", int64(1), int64(1)})
	return nil
}

// A page that is read again after a conflict is the same page.
func TestFindMissingReadsAPageAgain(t *testing.T) {
	t.Parallel()
	source := &flakyRows{}
	db := sql.OpenDB(source)
	defer db.Close()
	var asked []string
	checked, err := drive.FindMissing(t.Context(), db, false, 0, 1,
		func(_ context.Context, s drive.Stored) (int64, error) {
			asked = append(asked, s.ID)
			return drive.SealedSize(1), nil
		},
		func(drive.Stored, int64) {}, func(drive.Stored, error) {})
	if err != nil || !source.failed || checked != 3 || !slices.Equal(asked, []string{"a", "b", "c"}) {
		t.Fatalf("%d, asked for %q, %v", checked, asked, err)
	}
}
