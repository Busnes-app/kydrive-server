package drive_test

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
	"github.com/jackc/pgx/v5/pgconn"
)

// The database's answer to the commit of an upload is lost. If the file was saved, its content is
// there and the client is told so; if not, it can be sent again; and if that cannot be told, the
// content stays and the client is told just that.
func TestUploadWhoseCommitAnswerIsLost(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("SQLite commits in this process")
	}
	t.Parallel()
	const version, link = "INSERT INTO drive_versions", "UPDATE drive_public_links SET blob"
	for name, up := range map[string]struct {
		after string
		again bool // the last step may be sent again after it was saved
		// prepare returns the upload's last step, which may run again, and what the server then
		// serves, "" for nothing.
		prepare func(t *testing.T, o *orgs, body string) (finish func(d *drive.Store) error, served func() string)
	}{
		"session": {version, true, func(t *testing.T, o *orgs, body string) (func(*drive.Store) error, func() string) {
			staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
			u, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "new.bin", Size: int64(len(body))}, 10)
			noErr(t, "start", err)
			_, err = o.d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, u.Size, strings.NewReader(body))
			noErr(t, "append", err)
			return func(d *drive.Store) error {
				f, err := d.CompleteUpload(o.ctx, staging, objects.Dir(o.root), "a1", u.ID)
				if err == nil && (f.Revision != 1 || f.Size != int64(len(body)) || f.Blob == "") {
					t.Errorf("answered %+v", f)
				}
				return err
			}, func() string { return o.served(t, "new.bin") }
		}},
		"direct": {version, false, func(t *testing.T, o *orgs, body string) (func(*drive.Store) error, func() string) {
			return func(d *drive.Store) error {
				_, err := d.Publish(o.ctx, "a1", drive.File{Workspace: o.teamA.ID, Name: "new.bin"}, o.blob(t, o.teamA.ID, body), 0)
				return err
			}, func() string { return o.served(t, "new.bin") }
		}},
		"guest": {version, false, func(t *testing.T, o *orgs, body string) (func(*drive.Store) error, func() string) {
			in, err := o.d.AddFolder(o.ctx, "a1", o.teamA.ID, "", "Inbox")
			noErr(t, "folder", err)
			_, token, err := o.d.CreateGuestLink(o.ctx, "a1", "folder", in.ID, inDays(1), "", true, week)
			noErr(t, "guest link", err)
			return func(d *drive.Store) error {
				_, err := d.GuestUpload(o.ctx, token, "", "new.bin", o.blob(t, o.teamA.ID, body))
				return err
			}, func() string { return o.served(t, "new.bin") }
		}},
		"public link": {link, true, func(t *testing.T, o *orgs, body string) (func(*drive.Store) error, func() string) {
			e := newPublicEnv(t, o.d)
			noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, "org-a", time.Now().Add(-8*24*time.Hour).Unix()))
			l, err := o.d.CreatePublicLink(o.ctx, "a1", int64(len(body)), 7, 100, 1<<20)
			noErr(t, "create", err)
			_, err = o.d.AppendPublicLink(o.ctx, e.staging, "a1", l.ID, 0, l.Size, strings.NewReader(body))
			noErr(t, "append", err)
			return func(d *drive.Store) error {
					_, err := d.CompletePublicLink(o.ctx, e.staging, e.blobs, "a1", l.ID)
					return err
				}, func() string {
					got, err := e.download(l.ID)
					if err != nil && !errors.Is(err, drive.ErrNotFound) {
						t.Errorf("saved, but not to be read: %v", err)
					}
					return got
				}
		}},
	} {
		for outcome, cut := range map[string]testdb.Cut{
			"saved":      {},
			"not saved":  {Unsent: true},
			"can't tell": {Down: true},
		} {
			t.Run(name+", "+outcome, func(t *testing.T) {
				t.Parallel()
				o := multiTenant(t)
				finish, served := up.prepare(t, o, "data")
				saved := func() int {
					return o.count(t, `SELECT (SELECT COUNT(*) FROM drive_versions)+(SELECT COUNT(*) FROM drive_public_links WHERE blob<>'')`)
				}
				before := saved()
				link, dsn := testdb.Through(t, o.cfg.DSN)
				cfg := o.cfg
				cfg.DSN = dsn
				d, err := drive.OpenMulti(o.ctx, testdb.Open(t, cfg), testdb.Key)
				noErr(t, "open", err)
				if cut.Down {
					drive.SetSettleFor(d, 300*time.Millisecond)
				}
				cut.After = up.after
				link.Cut.Store(&cut)
				err = finish(d)
				if link.Cut.Load() != nil {
					t.Fatalf("no answer was lost: %v", err)
				}
				switch {
				case cut.Down:
					if !errors.Is(err, drive.ErrUnclear) || served() != "data" {
						t.Fatalf("%v, served %q", err, served())
					}
				case cut.Unsent:
					if err == nil || errors.Is(err, drive.ErrUnclear) || served() != "" {
						t.Fatalf("%v, served %q", err, served())
					}
					if err := finish(d); err != nil || served() != "data" {
						t.Fatalf("sent again: %v, served %q", err, served())
					}
				case err != nil || served() != "data":
					t.Fatalf("%v, served %q", err, served())
				}
				if !up.again {
					return
				}
				if err := finish(o.d); err != nil || served() != "data" {
					t.Fatalf("sent again after it was saved: %v, served %q", err, served())
				}
				if n := saved(); n != before+1 {
					t.Fatalf("saved %d times", n-before)
				}
			})
		}
	}
}

// served is the content of a1's team file name, "" if there is none.
func (o *orgs) served(t *testing.T, name string) string {
	t.Helper()
	files, err := o.d.Files(o.ctx, "a1", o.teamA.ID, false)
	noErr(t, "files", err)
	for _, f := range files {
		if f.Name != name {
			continue
		}
		r, err := drive.OpenBlob(objects.Dir(o.root), f.Blob, o.keys(t, o.d, o.teamA.ID), true, f.Size)
		if err != nil {
			t.Errorf("listed, but not to be read: %v", err)
			return ""
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		noErr(t, "read", err)
		return string(b)
	}
	return ""
}

// The answer to one chunk's commit is lost: the chunk stays, so the upload can go on.
func TestChunkWhoseCommitAnswerIsLost(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("SQLite commits in this process")
	}
	t.Parallel()
	o := multiTenant(t)
	link, dsn := testdb.Through(t, o.cfg.DSN)
	cfg := o.cfg
	cfg.DSN = dsn
	d, err := drive.OpenMulti(o.ctx, testdb.Open(t, cfg), testdb.Key)
	noErr(t, "open", err)
	staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
	u, err := d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "new.bin", Size: 4}, 10)
	noErr(t, "start", err)
	link.Cut.Store(&testdb.Cut{After: "INSERT INTO drive_upload_segments"})
	if _, err = d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, 2, strings.NewReader("da")); !errors.Is(err, drive.ErrUnclear) {
		t.Fatal(err)
	}
	if u, err = d.Upload(o.ctx, "a1", u.ID); err != nil || u.Received != 2 {
		t.Fatalf("%+v %v", u, err)
	}
	_, err = d.AppendUpload(o.ctx, staging, "a1", u.ID, 2, 2, strings.NewReader("ta"))
	noErr(t, "append", err)
	_, err = d.CompleteUpload(o.ctx, staging, objects.Dir(o.root), "a1", u.ID)
	noErr(t, "complete", err)
	if got := o.served(t, "new.bin"); got != "data" {
		t.Fatalf("served %q", got)
	}
}

// A completed upload can be completed again for a day after it was saved: the answer is the same,
// nothing is saved twice, and its session is gone for everything else.
func TestCompletionSentAgain(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
	versions := func() int { return o.count(t, `SELECT COUNT(*) FROM drive_versions`) }
	var old drive.File
	for _, c := range []struct{ name, body string }{{"new file", "one"}, {"new version", "three"}, {"empty file", ""}} {
		u := drive.UploadSession{Workspace: o.teamA.ID, Name: c.name, Size: int64(len(c.body)), Mtime: "2026-01-02T03:04:05Z"}
		if c.name == "new version" {
			u.File, u.Expected = old.ID, 1
		}
		u, err := o.d.StartUpload(o.ctx, "a1", u, 10)
		noErr(t, c.name, err)
		if u.Size > 0 {
			_, err = o.d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, u.Size, strings.NewReader(c.body))
			noErr(t, c.name, err)
		}
		complete := func(user string) (drive.File, error) {
			return o.d.CompleteUpload(o.ctx, staging, objects.Dir(o.root), user, u.ID)
		}
		// The person's and the org's use: the reserved bytes become the saved ones, once.
		used := func() int { return o.count(t, `SELECT SUM(bytes) FROM drive_org_usage_buckets WHERE org_id='org-a'`) }
		reserved := used()
		first, err := complete("a1")
		noErr(t, c.name, err)
		before := versions()
		// The place it was saved in may have changed meanwhile.
		_, err = o.d.MoveFile(o.ctx, "a1", first.ID, first.Revision, drive.Location{Workspace: o.teamA.ID, Name: c.name + " moved"})
		noErr(t, "move", err)
		if again, err := complete("a1"); err != nil || again != first {
			t.Errorf("%s: %+v %v, want %+v", c.name, again, err, first)
		}
		if n := versions(); n != before {
			t.Errorf("%s: %d versions, want %d", c.name, n, before)
		}
		if n := used(); n != reserved {
			t.Errorf("%s: %d bytes used, want %d", c.name, n, reserved)
		}
		if _, err := complete("a2"); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s: someone else: %v", c.name, err)
		}
		if _, err := o.d.Upload(o.ctx, "a1", u.ID); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s: read: %v", c.name, err)
		}
		if _, err := o.d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, 1, strings.NewReader("x")); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s: append: %v", c.name, err)
		}
		if err := o.d.CancelUpload(o.ctx, staging, "a1", u.ID); !errors.Is(err, drive.ErrDenied) {
			t.Errorf("%s: cancel: %v", c.name, err)
		}
		if c.name == "new file" {
			old = first
			_, err := o.db.Exec(`UPDATE drive_grants SET role='reader'`)
			noErr(t, "demote", err)
			if _, err := complete("a1"); !errors.Is(err, drive.ErrDenied) {
				t.Errorf("without edit access: %v", err)
			}
			_, err = o.db.Exec(`UPDATE drive_grants SET role='manager'`)
			noErr(t, "promote", err)
		}
		if c.name == "empty file" {
			noErr(t, "a day later", drive.ExecSQL(o.ctx, o.d, `UPDATE drive_upload_receipts SET saved=saved-86400`))
			if _, err := complete("a1"); !errors.Is(err, drive.ErrDenied) {
				t.Errorf("a day later: %v", err)
			}
		}
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_upload_sessions`); n != 0 {
		t.Errorf("%d sessions left", n)
	}
	if _, err := o.d.ExpireUploads(o.ctx, staging); err != nil || o.count(t, `SELECT COUNT(*) FROM drive_upload_receipts`) != 0 {
		t.Errorf("old receipts left: %v", err)
	}
}

// A completion that began before its session ended and saved after it can still be sent again,
// also after the hourly sweep.
func TestCompletionAtTheLastMomentIsAnsweredAgain(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
	u, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: o.teamA.ID, Name: "late", Size: 4}, 10)
	noErr(t, "start", err)
	_, err = o.d.AppendUpload(o.ctx, staging, "a1", u.ID, 0, 4, strings.NewReader("late"))
	noErr(t, "append", err)
	now := make(chan struct{})
	close(now)
	first, err := o.d.CompleteUpload(o.ctx, staging, completionStartStore{objects.Dir(o.root), func() {
		noErr(t, "too late", drive.ExecSQL(o.ctx, o.d, `UPDATE drive_upload_sessions SET expires=1`))
	}, now}, "a1", u.ID)
	noErr(t, "complete", err)
	_, err = o.d.ExpireUploads(o.ctx, staging)
	noErr(t, "sweep", err)
	if again, err := o.d.CompleteUpload(o.ctx, staging, objects.Dir(o.root), "a1", u.ID); err != nil || again != first {
		t.Fatalf("%+v %v, want %+v", again, err, first)
	}
}

// A ticket's last bytes sent again, after an answer that was lost, answer with the saved file for
// as long as a ticket lives, and never start another upload.
func TestTicketSentAgain(t *testing.T) {
	t.Parallel()
	e := newPeerEnv(t)
	token, _, err := e.d.IssueTicket(e.peer, "worker", "again.txt", 3, 10)
	noErr(t, "issue", err)
	live, err := e.d.Ticket(e.ctx, token)
	noErr(t, "ticket", err)
	_, first, err := e.put(live, 0, "abc")
	noErr(t, "put", err)
	saved := func() int { return e.count(t, `SELECT COUNT(*) FROM drive_versions`) }
	events := func() int { return e.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='kypost.file_saved'`) }
	before, told := saved(), events()
	tk, err := e.d.Ticket(e.ctx, token)
	noErr(t, "spent ticket", err)
	if !tk.Spent || tk.ID != live.ID || tk.Owner != "worker" || tk.Size != 3 || tk.Session == "" {
		t.Fatalf("%+v", tk)
	}
	body := strings.NewReader("abc")
	if n, again, _, err := e.d.TicketUpload(e.peer, objects.DirTree(e.staging), objects.Dir(e.blobs), tk, 0, 3, body); err != nil || n != 3 || again == nil || *again != *first || body.Len() != 0 {
		t.Fatalf("%d %+v %v, %d bytes unread, want %+v", n, again, err, body.Len(), first)
	}
	if saved() != before || events() != told || e.count(t, `SELECT COUNT(*) FROM drive_upload_sessions`) != 0 {
		t.Fatalf("%d versions, want %d; %d events, want %d", saved(), before, events(), told)
	}
	// A request that read the ticket before the first one spent it.
	early := tk
	early.Spent = false
	if _, again, saves, err := e.d.TicketUpload(e.peer, objects.DirTree(e.staging), objects.Dir(e.blobs), early, 0, 3, strings.NewReader("abc")); err != nil || again == nil || again.ID != first.ID || saves || events() != told {
		t.Errorf("at the same time: %+v, the first %v, %v, %d events, want %d", again, saves, err, events(), told)
	}
	rotated := drive.WithPeer(e.ctx, drive.Peer{SwitchDefault: true, Live: func() bool { return true }, Pairing: "pairing-2"})
	if _, f, _, err := e.d.TicketUpload(rotated, objects.DirTree(e.staging), objects.Dir(e.blobs), tk, 0, 3, strings.NewReader("abc")); !errors.Is(err, drive.ErrPeerGone) || f != nil {
		t.Errorf("another pairing: %+v %v", f, err)
	}
	// A spent ticket takes no live one's place.
	for range 8 {
		e.ticket(t, "worker", "next.txt", 1)
	}
	noErr(t, "later", drive.ExecSQL(e.ctx, e.d, `UPDATE drive_upload_receipts SET saved=saved-?`, int64(drive.TicketLife/time.Second)))
	if _, err := e.d.Ticket(e.ctx, token); !errors.Is(err, drive.ErrNotFound) {
		t.Errorf("after its life: %v", err)
	}
	noErr(t, "purge", drive.ExecSQL(e.ctx, e.d, `DELETE FROM drive_versions WHERE file_id=?`, first.ID))
	if _, f, err := e.put(tk, 0, "abc"); !errors.Is(err, drive.ErrDenied) || f != nil || saved() != before-1 {
		t.Errorf("its file is gone: %+v %v", f, err)
	}
}

// A repeated request answers only for a file the caller may still add or change where it is now.
// A refusal saves nothing.
func TestCompletionSentAgainAfterTheFileLeft(t *testing.T) {
	t.Parallel()
	e := newPeerEnv(t)
	ctx := e.ctx
	var tk drive.Ticket
	move := func(f drive.File, to drive.Location) drive.File {
		t.Helper()
		f, err := e.d.MoveFile(ctx, "worker", f.ID, f.Revision, to)
		noErr(t, "move", err)
		return f
	}
	for _, spent := range []bool{true, false} {
		read := e.ticket(t, "worker", "sent.txt", 3)
		tk = read()
		_, f, err := e.put(tk, 0, "abc")
		noErr(t, "put", err)
		tk = read()
		tk.Spent = spent
		before := e.count(t, `SELECT COUNT(*) FROM drive_versions`)
		again := func(what string, answered bool) {
			t.Helper()
			_, got, err := e.put(tk, 0, "abc")
			if answered && (err != nil || got == nil || *got != *f) || !answered && (!errors.Is(err, drive.ErrDenied) || got != nil) {
				t.Errorf("%s, spent %v: %+v %v, want answered %v", what, spent, got, err, answered)
			}
			if n := e.count(t, `SELECT COUNT(*) FROM drive_versions`); n != before {
				t.Errorf("%s: %d versions, want %d", what, n, before)
			}
		}
		at := move(*f, drive.Location{Workspace: e.home, Parent: e.attachments, Name: fmt.Sprint("renamed ", spent)})
		again("renamed in the folder", true)
		at = move(at, drive.Location{Workspace: e.home, Name: at.Name})
		again("moved out of the folder", false)
		at = move(at, drive.Location{Workspace: e.home, Parent: e.attachments, Name: at.Name})
		again("moved back", true)
		noErr(t, "trash", drive.ExecSQL(ctx, e.d, `UPDATE drive_files SET trashed=true WHERE id=?`, at.ID))
		again("trashed", false)
	}

	// A person who may not change it where it is now.
	staging := objects.DirTree(e.staging)
	u, err := e.d.StartUpload(ctx, "worker", drive.UploadSession{Workspace: e.shared, Name: "team.bin", Size: 0}, 10)
	noErr(t, "start", err)
	complete := func() (drive.File, error) {
		return e.d.CompleteUpload(ctx, staging, objects.Dir(e.blobs), "worker", u.ID)
	}
	f, err := complete()
	noErr(t, "complete", err)
	other, err := e.d.CreateWorkspace(ctx, "admin", "Other", 100)
	noErr(t, "workspace", err)
	noErr(t, "elsewhere", drive.ExecSQL(ctx, e.d, `UPDATE drive_files SET workspace=? WHERE id=?`, other.ID, f.ID))
	if got, err := complete(); !errors.Is(err, drive.ErrDenied) || got.ID != "" {
		t.Errorf("in a workspace of others: %+v %v", got, err)
	}
	noErr(t, "back", drive.ExecSQL(ctx, e.d, `UPDATE drive_files SET workspace=?,trashed=true WHERE id=?`, e.shared, f.ID))
	if got, err := complete(); err != nil || got != f {
		t.Errorf("in the trash of a workspace the person edits: %+v %v", got, err)
	}
}

// A client that goes away while its file is saved leaves a spent ticket, not a live one.
func TestTicketSpentWithoutItsClient(t *testing.T) {
	t.Parallel()
	e := newPeerEnv(t)
	read := e.ticket(t, "worker", "gone.txt", 3)
	ctx, leave := context.WithCancel(e.peer)
	defer leave()
	now := make(chan struct{})
	close(now)
	_, f, first, err := e.d.TicketUpload(ctx, objects.DirTree(e.staging), completionStartStore{objects.Dir(e.blobs), leave, now}, read(), 0, 3, strings.NewReader("abc"))
	if err != nil || f == nil || !first || ctx.Err() == nil {
		t.Fatalf("%+v, the first %v, %v", f, first, err)
	}
	if !read().Spent {
		t.Error("the ticket is still live")
	}
	if n := e.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='kypost.file_saved' AND resource LIKE ?`, f.ID+"%"); n != 1 {
		t.Errorf("%d events", n)
	}
}

// The answer to the commit that spends a ticket is lost. Spent or not, the client has its file,
// and the same request again gets it too and saves nothing.
func TestTicketWhoseSpendingAnswerIsLost(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("SQLite commits in this process")
	}
	t.Parallel()
	for name, cut := range map[string]testdb.Cut{"spent": {}, "not spent": {Unsent: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := migrated.Single(t)
			st, err := store.Open(t.Context(), cfg, testdb.Key)
			noErr(t, "open", err)
			t.Cleanup(func() { _ = st.Close() })
			noErr(t, "user", st.Users().CreateUser(t.Context(), &store.User{ID: "worker", Username: "worker", Email: "worker@local.test", Role: "user", Status: "active", SSOProvider: "scim"}))
			e := &peerEnv{d: st.Drive(), staging: t.TempDir(), blobs: t.TempDir(), ctx: t.Context(), peer: drive.WithPeer(t.Context(), livePeer)}
			read := e.ticket(t, "worker", "lost.txt", 3)
			link, dsn := testdb.Through(t, cfg.DSN)
			cfg.DSN = dsn
			d, err := drive.Open(e.ctx, testdb.Open(t, cfg), testdb.Key, drive.Tenancy{Mode: drive.TenancySingle})
			noErr(t, "open", err)
			cut.After = "DELETE FROM drive_peer_tickets"
			link.Cut.Store(&cut)
			_, f, first, err := d.TicketUpload(e.peer, objects.DirTree(e.staging), objects.Dir(e.blobs), read(), 0, 3, strings.NewReader("abc"))
			if err != nil || f == nil || !first || link.Cut.Load() != nil {
				t.Fatalf("%+v, the first %v, %v", f, first, err)
			}
			if tk := read(); tk.Spent == cut.Unsent {
				t.Fatalf("%+v", tk)
			}
			_, again, err := e.put(read(), 0, "abc")
			if err != nil || again == nil || *again != *f || !read().Spent {
				t.Errorf("sent again: %+v %v, want %+v", again, err, f)
			}
			if n := e.count(t, `SELECT COUNT(*) FROM drive_versions`); n != 1 {
				t.Errorf("%d versions", n)
			}
		})
	}
}

// Replicas of the release before run on the same database during an update. Their queries, as in
// 15b2294e, find nothing of a completed upload: it takes no place, can't be cancelled, and does
// not stop its workspace from being deleted.
func TestOlderReplicasDoNotSeeReceipts(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	staging := objects.DirTree(filepath.Join(t.TempDir(), "staging"))
	w := drive.Workspace{ID: "old"}
	noErr(t, "workspace", drive.ExecSQL(o.ctx, o.d, `INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES('old','Old',1048576,'org-a')`))
	noErr(t, "grant", drive.ExecSQL(o.ctx, o.d, `INSERT INTO drive_grants VALUES('old',?,'manager')`, o.groupA))
	for i := range 8 {
		u, err := o.d.StartUpload(o.ctx, "a1", drive.UploadSession{Workspace: w.ID, Name: fmt.Sprint(i), Size: 0}, 10)
		noErr(t, "start", err)
		f, err := o.d.CompleteUpload(o.ctx, staging, objects.Dir(o.root), "a1", u.ID)
		noErr(t, "complete", err)
		noErr(t, "purge", drive.ExecSQL(o.ctx, o.d, `DELETE FROM drive_versions WHERE file_id=?`, f.ID))
		noErr(t, "purge", drive.ExecSQL(o.ctx, o.d, `DELETE FROM drive_files WHERE id=?`, f.ID))
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_upload_receipts`); n != 8 {
		t.Fatalf("%d receipts", n)
	}
	for what, q := range map[string]string{
		"the limit of open uploads": `SELECT COUNT(*) FROM drive_upload_sessions WHERE owner='a1' AND expires>0`,
		"a workspace's deletion":    `SELECT COUNT(*) FROM drive_upload_sessions WHERE workspace='` + w.ID + `' AND (expires>0 OR completing>0)`,
		"cancelling and expiry":     `SELECT COUNT(*) FROM drive_upload_sessions`,
	} {
		if n := o.count(t, q); n != 0 {
			t.Errorf("%s sees %d", what, n)
		}
	}
	for _, q := range []string{
		`DELETE FROM drive_grants WHERE workspace=?`, `DELETE FROM drive_changes WHERE workspace=?`,
		`DELETE FROM drive_change_floor WHERE workspace=?`, `DELETE FROM drive_workspaces WHERE id=?`,
	} {
		noErr(t, q, drive.ExecSQL(o.ctx, o.d, q, w.ID))
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_upload_receipts`); n != 0 {
		t.Errorf("%d receipts outlive their workspace", n)
	}
}

// A link completed right before its upload would have ended can be completed again for a day.
func TestLinkCompletedAtTheLastMomentIsAnsweredAgain(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	e := newPublicEnv(t, o.d)
	noErr(t, "payment", o.d.RecordFirstPayment(o.ctx, "org-a", time.Now().Add(-8*24*time.Hour).Unix()))
	l, err := o.d.CreatePublicLink(o.ctx, "a1", 4, 7, 100, 1<<20)
	noErr(t, "create", err)
	_, err = o.d.AppendPublicLink(o.ctx, e.staging, "a1", l.ID, 0, l.Size, strings.NewReader("data"))
	noErr(t, "append", err)
	now := make(chan struct{})
	close(now)
	complete := func() error {
		_, err := o.d.CompletePublicLink(o.ctx, e.staging, completionStartStore{e.blobs, func() {
			noErr(t, "too late", drive.ExecSQL(o.ctx, o.d, `UPDATE drive_public_links SET upload_expires=1`))
		}, now}, "a1", l.ID)
		return err
	}
	noErr(t, "complete", complete())
	noErr(t, "again", complete())
}

// Only an error that proves a rollback lets stored bytes go.
func TestCommitErrorsThatProveARollback(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	sqlState := func(c string) error { return fmt.Errorf("commit: %w", &pgconn.PgError{Code: c}) }
	for name, c := range map[string]struct {
		err      error
		pg, lite bool // unclear on PostgreSQL, on SQLite
	}{
		"constraint":         {sqlState("23505"), false, true},
		"conflict":           {sqlState("40001"), false, true},
		"deadlock":           {sqlState("40P01"), false, true},
		"completion unknown": {sqlState("40003"), true, true},
		"shutdown":           {sqlState("57P01"), true, true},
		"pooler lost it":     {sqlState("08P01"), true, true},
		"connection":         {io.ErrUnexpectedEOF, true, true},
		"too late":           {context.DeadlineExceeded, true, false},
	} {
		want := c.lite
		if testdb.Postgres() {
			want = c.pg
		}
		err := drive.CommitErr(o.d, c.err)
		if errors.Is(err, drive.ErrUnclear) != want || !errors.Is(err, c.err) {
			t.Errorf("%s: %v, want unclear %v", name, err, want)
		}
		dir := t.TempDir()
		noErr(t, "write", os.WriteFile(filepath.Join(dir, "blob"), nil, 0o600))
		drive.DiscardUnsaved(o.ctx, objects.Dir(dir), "blob", err)
		if _, serr := os.Stat(filepath.Join(dir, "blob")); (serr == nil) != want {
			t.Errorf("%s: %v, want kept %v", name, serr, want)
		}
	}
	if err := drive.CommitErr(o.d, nil); err != nil {
		t.Error(err)
	}
}

// mayRemove are the functions that remove stored bytes, and why those bytes may go. A new one that
// removes them because a transaction failed must use DiscardUnsaved instead; any other goes here
// with its reason.
var mayRemove = map[string]string{
	"drive.DiscardUnsaved":       "the transaction was surely rolled back",
	"drive.sweepOrphans":         "older than the grace, and the database names it nowhere",
	"drive.RemoveBlobs":          "callers: after the commit that dropped the last reference",
	"drive.RemoveOrgBlobs":       "as RemoveBlobs",
	"api.purged":                 "returns before this on an error",
	"api.applyVaultOp":           "returns before this on an error",
	"api.RunRetention":           "each blob comes from a purge that committed",
	"api.purgeLifecycle":         "each blob comes from a purge that committed",
	"drive.HideErasureBlobs":     "recorded by the erasure's commit",
	"drive.hideErasureStaging":   "recorded by the erasure's commit",
	"drive.hidden":               "recorded by the erasure's commit",
	"drive.ReconcileWrites":      "a publish that failed, so no transaction named it",
	"api.HideKey":                "for ReconcileWrites",
	"api.HideOrg":                "the org's purge committed",
	"drive.CompleteUpload":       "staged bytes, after the file is saved",
	"drive.CompletePublicLink":   "staged bytes, after the link is saved",
	"drive.CompleteVaultUpload":  "staged bytes, after the version is saved",
	"drive.BindVaultWorkspace":   "staged bytes, after the commit that dropped their sessions",
	"drive.dropIn":               "staged bytes, after the commit that dropped their session",
	"drive.expireIn":             "staged bytes, after the commit that dropped their session",
	"drive.ExpireUploads":        "staged bytes an hour old without a session",
	"drive.WriteVaultCheckpoint": "only once the database confirms that the checkpoint is not saved",
	"drive.stage":                "a draft",
	"drive.stageUpgrade":         "a draft",
	"drive.upgradeBlob":          "a draft",
	"drive.sealCopy":             "a copy no transaction named yet",
	"drive.swapBlob":             "a copy the commit did not use",
	"drive.retireBlobs":          "no version names it",
}

func TestRemovalsOfStoredBytes(t *testing.T) {
	t.Parallel()
	names := []string{"Remove", "RemoveAll", "RemoveBlobs", "RemoveOrgBlobs", "HideKey", "HidePrefix", "PurgePrefix"}
	found := map[string]bool{}
	for _, dir := range []string{".", "../api"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		noErr(t, "glob", err)
		for _, path := range files {
			if strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "lru.go" { // a list, not a store
				continue
			}
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			noErr(t, "parse", err)
			for _, decl := range file.Decls {
				name := "a variable"
				if f, ok := decl.(*ast.FuncDecl); ok {
					name = f.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					var called string
					switch f := call.Fun.(type) {
					case *ast.Ident:
						called = f.Name
					case *ast.SelectorExpr:
						called = f.Sel.Name
					}
					if slices.Contains(names, called) {
						found[file.Name.Name+"."+name] = true
					}
					return true
				})
			}
		}
	}
	for f := range found {
		if mayRemove[f] == "" {
			t.Errorf("%s removes stored bytes: use DiscardUnsaved, or say in mayRemove why they may go", f)
		}
	}
	for f := range mayRemove {
		if !found[f] {
			t.Errorf("%s removes nothing any more", f)
		}
	}
}
