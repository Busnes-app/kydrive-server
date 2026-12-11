package drive_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// admitted is one Admit call run in the background, reporting when its lease came.
type admitted struct {
	done func()
	err  error
	at   time.Time
}

func admitAsync(d *drive.Store, org, session string) chan admitted {
	out := make(chan admitted, 1)
	go func() {
		_, done, err := drive.Admit(context.Background(), d, org, session, 1)
		out <- admitted{done, err, time.Now()}
	}()
	return out
}

func lease(t *testing.T, c chan admitted) admitted {
	t.Helper()
	select {
	case a := <-c:
		if a.err != nil {
			t.Fatal(a.err)
		}
		return a
	case <-time.After(15 * time.Second):
		t.Fatal("no lease")
	}
	return admitted{}
}

func waiting(t *testing.T, c chan admitted) {
	t.Helper()
	select {
	case a := <-c:
		t.Fatalf("admitted while the cell or org was full: %v", a.err)
	case <-time.After(1500 * time.Millisecond):
	}
}

// A freed slot goes to the waiting org holding fewer leases, ahead of an older waiter of the
// org that already holds one: a noisy org's queue cannot starve a quiet one (DB-H3).
func TestCompletionAdmissionIsFairAcrossOrgs(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	d.SetAdmission(drive.Admission{Cell: 2, Org: 2, Queue: 16, Wait: time.Minute})
	a1, a2 := lease(t, admitAsync(d, "org-a", "a1")), lease(t, admitAsync(d, "org-a", "a2"))
	a3 := admitAsync(d, "org-a", "a3")
	waiting(t, a3)
	b1 := admitAsync(d, "org-b", "b1")
	waiting(t, b1)
	a1.done()
	lease(t, b1).done()
	a2.done()
	lease(t, a3).done()
}

// One org holds at most Org leases even while the cell has room.
func TestCompletionAdmissionCapsAnOrg(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	d.SetAdmission(drive.Admission{Cell: 4, Org: 1, Queue: 16, Wait: time.Minute})
	a1 := lease(t, admitAsync(d, "org-a", "a1"))
	a2 := admitAsync(d, "org-a", "a2")
	b1 := lease(t, admitAsync(d, "org-b", "b1"))
	waiting(t, a2)
	a1.done()
	lease(t, a2).done()
	b1.done()
}

// A request that waited in vain gets ErrBusy and keeps its place: its retry is admitted before
// a later waiter. Past the per-org queue, a request is refused at once.
func TestCompletionAdmissionBusyKeepsItsPlace(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: time.Second})
	c := lease(t, admitAsync(d, "org-c", "c1"))
	if _, _, err := drive.Admit(context.Background(), d, "org-a", "a1", 1); !errors.Is(err, drive.ErrBusy) {
		t.Fatalf("waiting past Wait: %v, want ErrBusy", err)
	}
	if _, _, err := drive.Admit(context.Background(), d, "org-a", "a2", 1); !errors.Is(err, drive.ErrBusy) {
		t.Fatalf("past the org's queue: %v, want ErrBusy", err)
	}
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: time.Minute})
	b := admitAsync(d, "org-b", "b1")
	a := admitAsync(d, "org-a", "a1")
	waiting(t, a)
	c.done()
	first := lease(t, a)
	waiting(t, b)
	first.done()
	lease(t, b).done()
}

// An attempt blocked in the database (here, on the cell's lock) still ends at Wait with ErrBusy.
func TestCompletionAdmissionWaitBoundsTheDatabase(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only: the per-cell advisory lock")
	}
	o := multiTenant(t)
	o.d.SetAdmission(drive.Admission{Cell: 2, Org: 1, Queue: 16, Wait: time.Second})
	conn, err := o.db.Conn(o.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(o.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('kydrive completions '||'',0))`); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if _, _, err := drive.Admit(context.Background(), o.d, "org-a", "blocked", 1); !errors.Is(err, drive.ErrBusy) {
		t.Fatalf("blocked admission: %v, want ErrBusy", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("blocked admission took %v, wait is 1s", took)
	}
}

// A completion past its wall-time budget stops, and its session stays to be completed again.
func TestCompletionPastItsBudgetIsResumable(t *testing.T) {
	st, w, blobs := fixture(t)
	d, staging := st.Drive(), t.TempDir()
	u := startUpload(t, d, "worker", drive.UploadSession{Workspace: w.ID, Name: "slow.bin", Size: 10})
	if _, err := appendChunk(d, staging, "worker", u.ID, 0, "0123456789"); err != nil {
		t.Fatal(err)
	}
	restore := drive.SetCompletionBudget(time.Nanosecond)
	_, err := d.CompleteUpload(context.Background(), objects.DirTree(staging), objects.Dir(blobs), "worker", u.ID)
	restore()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("completion past its budget: %v", err)
	}
	f, err := d.CompleteUpload(context.Background(), objects.DirTree(staging), objects.Dir(blobs), "worker", u.ID)
	if err != nil || readFile(t, blobs, f) != "0123456789" {
		t.Fatalf("retry: %+v %v", f, err)
	}
}

// A noisy org completing many uploads at once holds at most its cap, and a second org's reads,
// small writes and own completion go on meanwhile. Run with -race at small sizes;
// KYDRIVE_LOAD_MIB=<size> runs it at that size with the default limits, or an org cap of
// KYDRIVE_LOAD_ORG, and logs the timings.
func TestNoisyOrgCompletionsLeaveAnotherOrgServed(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	d, ctx, staging, blobs := o.d, o.ctx, objects.DirTree(t.TempDir()), objects.Dir(o.root)
	size, uploads, limits := int64(256<<10), 6, drive.Admission{Cell: 2, Org: 1, Queue: 16, Wait: time.Minute}
	mib, _ := strconv.Atoi(os.Getenv("KYDRIVE_LOAD_MIB"))
	if mib > 0 {
		size, uploads, limits = int64(mib)<<20, 8, drive.DefaultAdmission
		if org, _ := strconv.Atoi(os.Getenv("KYDRIVE_LOAD_ORG")); org > 0 {
			limits.Org = org
		}
	}
	d.SetAdmission(limits)
	if _, err := o.db.Exec(`UPDATE drive_workspaces SET quota=? WHERE id IN (?,?)`, int64(1)<<40, o.teamA.ID, o.teamB.ID); err != nil {
		t.Fatal(err)
	}
	chunk := strings.Repeat("k", 1<<20)
	stage := func(user, workspace, name string, size int64) string {
		t.Helper()
		u, err := d.StartUpload(ctx, user, drive.UploadSession{Workspace: workspace, Name: name, Size: size}, 1<<40)
		if err != nil {
			t.Fatal(err)
		}
		for start := int64(0); start < size; start += int64(len(chunk)) {
			n := min(int64(len(chunk)), size-start)
			if _, err := d.AppendUpload(ctx, staging, user, u.ID, start, n, strings.NewReader(chunk[:n])); err != nil {
				t.Fatal(err)
			}
		}
		return u.ID
	}
	var noisy []string
	for i := range uploads {
		user := []string{"a1", "a2"}[i%2]
		noisy = append(noisy, user+" "+stage(user, o.teamA.ID, fmt.Sprintf("big-%d.bin", i), size))
	}
	quiet := stage("b1", o.teamB.ID, "small.bin", 64<<10)

	var wg sync.WaitGroup
	var mu sync.Mutex
	var lastNoisy time.Time
	maxNoisy := 0
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() { // sample org A's leases
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			var n int
			if o.db.QueryRow(`SELECT COUNT(*) FROM drive_completions WHERE org='org-a' AND lease>0`).Scan(&n) == nil {
				mu.Lock()
				maxNoisy = max(maxNoisy, n)
				mu.Unlock()
			}
		}
	}()
	ready, release := make(chan struct{}), make(chan struct{})
	releaseNoisy := sync.OnceFunc(func() { close(release) })
	if mib > 0 {
		releaseNoisy() // Don't hold real I/O in the measured run.
	}
	defer func() {
		releaseNoisy()
		wg.Wait()
		close(stop)
		<-sampled
	}()
	noisyBlobs := completionStartStore{Store: blobs, started: sync.OnceFunc(func() { close(ready) }), release: release}
	start := time.Now()
	for _, s := range noisy {
		wg.Go(func() {
			user, id, _ := strings.Cut(s, " ")
			if _, err := d.CompleteUpload(ctx, staging, noisyBlobs, user, id); err != nil {
				t.Error(err)
			}
			mu.Lock()
			lastNoisy = time.Now()
			mu.Unlock()
		})
	}
	select {
	case <-ready: // At least one org A completion has taken its lease.
	case <-time.After(15 * time.Second):
		t.Fatal("no noisy completion started")
	}
	var ops []time.Duration
	quietStart := time.Now()
	if _, err := d.CompleteUpload(ctx, staging, blobs, "b1", quiet); err != nil {
		t.Fatal(err)
	}
	quietDone := time.Now()
	for i := range 40 {
		began := time.Now()
		if _, err := d.Workspaces(ctx, "b1", false); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Publish(ctx, "b1", drive.File{Workspace: o.teamB.ID, Name: fmt.Sprintf("note-%d.txt", i)}, o.blob(t, o.teamB.ID, "note"), 0); err != nil {
			t.Fatal(err)
		}
		ops = append(ops, time.Since(began))
	}
	releaseNoisy()
	wg.Wait()
	mu.Lock()
	peak := maxNoisy
	mu.Unlock()
	slices.Sort(ops)
	if peak > limits.Org {
		t.Fatalf("org A held %d leases at once, cap %d", peak, limits.Org)
	}
	if mib == 0 && !quietDone.Before(lastNoisy) {
		t.Fatalf("org B's completion waited for all of org A's (B done %v, A done %v)", quietDone.Sub(start), lastNoisy.Sub(start))
	}
	t.Logf("org A: %d x %d KiB in %v (max %d leases); org B completion %v; org B read+write p50 %v p99 %v max %v",
		uploads, size>>10, lastNoisy.Sub(start), peak, quietDone.Sub(quietStart), ops[len(ops)/2], ops[len(ops)*99/100], ops[len(ops)-1])
}

// Create runs only after lease acquisition. Hold the noisy fixture's lease until B is done.
type completionStartStore struct {
	objects.Store
	started func()
	release <-chan struct{}
}

func (s completionStartStore) Create(ctx context.Context) (objects.Draft, error) {
	s.started()
	select {
	case <-s.release:
		return s.Store.Create(ctx)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A draft's Publish can perform network I/O using the context from Create.
type slowCompletionStore struct{ objects.Store }

type slowCompletionDraft struct {
	objects.Draft
	ctx context.Context
}

func (s slowCompletionStore) Create(ctx context.Context) (objects.Draft, error) {
	d, err := s.Store.Create(ctx)
	if err != nil {
		return nil, err
	}
	return slowCompletionDraft{d, ctx}, nil
}

func (d slowCompletionDraft) Publish(string) error {
	if _, ok := d.ctx.Deadline(); !ok {
		return errors.New("blob publication has no deadline")
	}
	<-d.ctx.Done()
	return d.ctx.Err()
}

func TestCompletionDeadlineReachesBlobPublication(t *testing.T) {
	st, w, root := fixture(t)
	d, staging, blobs := st.Drive(), t.TempDir(), objects.Dir(root)
	u := startUpload(t, d, "worker", drive.UploadSession{Workspace: w.ID, Name: "slow-publish.bin", Size: 4})
	if _, err := appendChunk(d, staging, "worker", u.ID, 0, "data"); err != nil {
		t.Fatal(err)
	}
	restore := drive.SetCompletionBudget(3 * time.Second)
	_, err := d.CompleteUpload(t.Context(), objects.DirTree(staging), slowCompletionStore{blobs}, "worker", u.ID)
	restore()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blob publication returned %v", err)
	}
	f, err := d.CompleteUpload(t.Context(), objects.DirTree(staging), blobs, "worker", u.ID)
	if err != nil || readFile(t, root, f) != "data" {
		t.Fatalf("retry: %+v %v", f, err)
	}
}

// Pre-admission lookups bounded by Admission.Wait report ErrBusy when they expire, matching admit.
func TestCompletionLookupTimeoutReturnsBusy(t *testing.T) {
	t.Parallel()
	st, w, blobs := fixture(t)
	d, staging := st.Drive(), t.TempDir()
	u := startUpload(t, d, "worker", drive.UploadSession{Workspace: w.ID, Name: "lookup.bin", Size: 4})
	if _, err := appendChunk(d, staging, "worker", u.ID, 0, "data"); err != nil {
		t.Fatal(err)
	}
	link, err := d.CreatePublicLink(t.Context(), "worker", 4, 7, 1, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.AppendPublicLink(t.Context(), objects.DirTree(staging), "worker", link.ID, 0, 4, strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: 0})
	if _, err := d.CompleteUpload(t.Context(), objects.DirTree(staging), objects.Dir(blobs), "worker", u.ID); !errors.Is(err, drive.ErrBusy) {
		t.Fatalf("file completion lookup timeout = %v, want ErrBusy", err)
	}
	if _, err := d.CompletePublicLink(t.Context(), objects.DirTree(staging), objects.Dir(blobs), "worker", link.ID); !errors.Is(err, drive.ErrBusy) {
		t.Fatalf("public link completion lookup timeout = %v, want ErrBusy", err)
	}
	d.SetAdmission(drive.DefaultAdmission)
	if f, err := d.CompleteUpload(t.Context(), objects.DirTree(staging), objects.Dir(blobs), "worker", u.ID); err != nil || readFile(t, blobs, f) != "data" {
		t.Fatalf("file retry: %+v %v", f, err)
	}
	if got, err := d.CompletePublicLink(t.Context(), objects.DirTree(staging), objects.Dir(blobs), "worker", link.ID); err != nil || got.Status != "active" {
		t.Fatalf("public link retry: %+v %v", got, err)
	}
}
