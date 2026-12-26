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
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// admitted is one Admit call run in the background, reporting when its lease came.
type admitted struct {
	done func()
	err  error
	at   time.Time
}

// sessionKey carries a waiter's session to the test's Admission.WaitFor hook.
type sessionKey struct{}

func admitAsync(d *drive.Store, org, session string) chan admitted {
	out := make(chan admitted, 1)
	go func() {
		ctx := context.WithValue(context.Background(), sessionKey{}, session)
		_, done, err := drive.Admit(ctx, d, org, session, 1)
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

// stepped is an Admission.WaitFor hook that lets the test decide when each waiter polls again.
// A free slot goes only to a live waiter (one that polled within waiterLive), so a test that
// left the order to the poll timers fails whenever a slow runner holds one waiter's poll back
// that long: another takes the slot and the expected one waits for a lease that never ends.
// With stepped, every waiter that asks has just been told to, and the test sets the order.
type stepped struct {
	mu     sync.Mutex
	parked map[string]chan chan struct{}
	held   map[string]chan struct{}
}

func newStepped() *stepped {
	return &stepped{parked: map[string]chan chan struct{}{}, held: map[string]chan struct{}{}}
}

func (s *stepped) slot(session string) chan chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.parked[session] == nil {
		s.parked[session] = make(chan chan struct{}, 1)
	}
	return s.parked[session]
}

// wait parks the waiter after a poll that left it waiting, until poll lets it ask again.
func (s *stepped) wait(ctx context.Context, _, _ time.Duration) error {
	session, _ := ctx.Value(sessionKey{}).(string)
	wake := make(chan struct{})
	s.slot(session) <- wake
	select {
	case <-wake:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waits checks that session polled and is still waiting, and holds it there.
func (s *stepped) waits(t *testing.T, session string, c chan admitted) {
	t.Helper()
	select {
	case wake := <-s.slot(session):
		s.mu.Lock()
		s.held[session] = wake
		s.mu.Unlock()
	case a := <-c:
		t.Fatalf("%s admitted while it should wait: %v", session, a.err)
	case <-time.After(15 * time.Second):
		t.Fatalf("%s never polled", session)
	}
}

// poll lets a held session ask once more.
func (s *stepped) poll(t *testing.T, session string) {
	t.Helper()
	s.mu.Lock()
	wake := s.held[session]
	delete(s.held, session)
	s.mu.Unlock()
	if wake == nil {
		t.Fatalf("%s is not held", session)
	}
	close(wake)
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
	polls := newStepped()
	d.SetAdmission(drive.Admission{Cell: 2, Org: 2, Queue: 16, Wait: time.Minute, WaitFor: polls.wait})
	a1, a2 := lease(t, admitAsync(d, "org-a", "a1")), lease(t, admitAsync(d, "org-a", "a2"))
	a3 := admitAsync(d, "org-a", "a3")
	polls.waits(t, "a3", a3)
	b1 := admitAsync(d, "org-b", "b1")
	polls.waits(t, "b1", b1)
	a1.done()
	// a3 asks first, but the slot is b1's: org-b holds no lease, org-a holds a2.
	polls.poll(t, "a3")
	polls.waits(t, "a3", a3)
	polls.poll(t, "b1")
	lease(t, b1).done()
	a2.done()
	polls.poll(t, "a3")
	lease(t, a3).done()
}

// With several slots free, each goes to whichever of the first waiters asks, not to the oldest alone:
// a2 takes one while a1 is still between two polls. a3 is behind both and leaves a1's for it.
func TestCompletionAdmissionGivesEveryFreeSlot(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	polls := newStepped()
	d.SetAdmission(drive.Admission{Cell: 4, Org: 2, Queue: 16, Wait: time.Minute, WaitFor: polls.wait})
	h1, h2 := lease(t, admitAsync(d, "org-a", "h1")), lease(t, admitAsync(d, "org-a", "h2"))
	a1 := admitAsync(d, "org-a", "a1")
	polls.waits(t, "a1", a1)
	a2 := admitAsync(d, "org-a", "a2")
	polls.waits(t, "a2", a2)
	a3 := admitAsync(d, "org-a", "a3")
	polls.waits(t, "a3", a3)
	h1.done()
	polls.poll(t, "a2") // one slot is free, and it is a1's
	polls.waits(t, "a2", a2)
	h2.done()
	polls.poll(t, "a3")
	polls.waits(t, "a3", a3)
	polls.poll(t, "a2")
	second := lease(t, a2)
	polls.poll(t, "a3") // the slot that is left is a1's
	polls.waits(t, "a3", a3)
	polls.poll(t, "a1")
	lease(t, a1).done()
	polls.poll(t, "a3")
	lease(t, a3).done()
	second.done()
}

// Free slots are shared between orgs one by one: with two free, each org gets one, though org-a has
// waited longer with both of its uploads.
func TestCompletionAdmissionSharesFreeSlotsAcrossOrgs(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	polls := newStepped()
	d.SetAdmission(drive.Admission{Cell: 2, Org: 2, Queue: 16, Wait: time.Minute, WaitFor: polls.wait})
	h1, h2 := lease(t, admitAsync(d, "org-h", "h1")), lease(t, admitAsync(d, "org-h", "h2"))
	a1 := admitAsync(d, "org-a", "a1")
	polls.waits(t, "a1", a1)
	a2 := admitAsync(d, "org-a", "a2")
	polls.waits(t, "a2", a2)
	b1 := admitAsync(d, "org-b", "b1")
	polls.waits(t, "b1", b1)
	h1.done()
	h2.done()
	polls.poll(t, "a2")
	polls.waits(t, "a2", a2)
	polls.poll(t, "a1")
	first := lease(t, a1)
	polls.poll(t, "a2")
	polls.waits(t, "a2", a2)
	polls.poll(t, "b1")
	lease(t, b1).done()
	polls.poll(t, "a2")
	lease(t, a2).done()
	first.done()
}

// One org has 30 uploads waiting, another comes with one: the next free slot is the newcomer's, no
// matter who asks first, and all servers together never hand out more than the caps.
func TestManyWaitingUploadsLeaveAnotherOrgItsTurn(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	d := o.d
	d2, err := drive.OpenMulti(o.ctx, o.db, testdb.Key) // another server
	if err != nil {
		t.Fatal(err)
	}
	polls := newStepped()
	limits := drive.Admission{Cell: 4, Org: 4, Queue: 64, Wait: time.Minute, WaitFor: polls.wait}
	d.SetAdmission(limits)
	d2.SetAdmission(limits)
	leases := func(org string) (n int) {
		t.Helper()
		if err := o.db.QueryRow(`SELECT COUNT(*) FROM drive_completions WHERE lease>0 AND (?='' OR org=?)`, org, org).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var running []admitted
	for i := range 4 {
		running = append(running, lease(t, admitAsync([]*drive.Store{d, d2}[i%2], "org-a", fmt.Sprintf("r%d", i))))
	}
	many := map[string]chan admitted{}
	for i := range 30 {
		id := fmt.Sprintf("a%02d", i)
		many[id] = admitAsync([]*drive.Store{d, d2}[i%2], "org-a", id)
		polls.waits(t, id, many[id])
	}
	b := admitAsync(d2, "org-b", "b")
	polls.waits(t, "b", b)
	running[0].done()
	for i := range 5 { // org-a's oldest ask first
		id := fmt.Sprintf("a%02d", i)
		polls.poll(t, id)
		polls.waits(t, id, many[id])
	}
	polls.poll(t, "b")
	other := lease(t, b)
	if n := leases(""); n != 4 {
		t.Fatalf("%d slots given out, cap 4", n)
	}
	// Three free: they go to org-a's oldest three, and to nobody else, all asking at once.
	for _, r := range running[1:] {
		r.done()
	}
	for id := range many {
		polls.poll(t, id)
	}
	for _, id := range []string{"a00", "a01", "a02"} {
		defer lease(t, many[id]).done()
		delete(many, id)
	}
	for id, c := range many {
		polls.waits(t, id, c)
	}
	if n := leases("org-a"); n != 3 {
		t.Fatalf("org-a has %d slots, want 3", n)
	}
	other.done()
}

// A waiting upload that has gone away without a word keeps the slot from the others only for as long
// as it might be between two polls.
func TestAGoneUploadBlocksNoSlot(t *testing.T) {
	t.Parallel()
	st, _, _ := fixture(t)
	d := st.Drive()
	polls := newStepped()
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 16, Wait: time.Minute, WaitFor: polls.wait})
	running := lease(t, admitAsync(d, "org-a", "running"))
	gone := admitAsync(d, "org-a", "gone")
	polls.waits(t, "gone", gone)
	next := admitAsync(d, "org-a", "next")
	polls.waits(t, "next", next)
	running.done()
	time.Sleep(drive.WaiterLive + 50*time.Millisecond)
	polls.poll(t, "next")
	lease(t, next).done()
	polls.poll(t, "gone") // it was there after all, and still gets its slot
	lease(t, gone).done()
}

// A waiter asks again about when its turn comes, and half as often each time nothing moved, up to
// twice a second. It asks soon again once the queue moves.
func TestNextPoll(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	for _, c := range []struct {
		poll         time.Duration
		last, behind int
		want         time.Duration
	}{
		{0, 0, 1, 40 * ms},
		{0, 0, 5, 80 * ms},
		{0, 0, 32, 350 * ms},
		{0, 0, 1000, 500 * ms},
		{40 * ms, 1, 1, 80 * ms},
		{320 * ms, 1, 1, 500 * ms},
		{500 * ms, 9, 9, 500 * ms},
		{500 * ms, 9, 5, 80 * ms},
		{40 * ms, 1, 2, 80 * ms}, // another org came before it
	} {
		if got := drive.NextPoll(c.poll, c.last, c.behind, 4); got != c.want {
			t.Errorf("nextPoll(%v, %d, %d) = %v, want %v", c.poll, c.last, c.behind, got, c.want)
		}
	}
}

// Many short completions of one org, as when 20 people save small files at once, keep its slots in
// use: a free one must not wait half a second for its turn. Before, about 4 to 8 a second got through.
func TestShortCompletionsDoNotStall(t *testing.T) {
	st, _, _ := fixture(t)
	d := st.Drive()
	const people, each = 20, 5
	began := time.Now()
	var wg sync.WaitGroup
	for p := range people {
		wg.Go(func() {
			for i := range each {
				_, done, err := drive.Admit(context.Background(), d, "org-a", fmt.Sprintf("s-%d-%d", p, i), 1)
				if err != nil {
					t.Error(err)
					return
				}
				time.Sleep(15 * time.Millisecond) // the work
				done()
			}
		})
	}
	wg.Wait()
	took := time.Since(began)
	t.Logf("%d completions in %v: %.0f a second", people*each, took, people*each/took.Seconds())
	if took > 8*time.Second {
		t.Fatalf("%d short completions took %v", people*each, took)
	}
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
	polls := newStepped()
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: time.Minute, WaitFor: polls.wait})
	b := admitAsync(d, "org-b", "b1")
	polls.waits(t, "b1", b)
	a := admitAsync(d, "org-a", "a1")
	polls.waits(t, "a1", a)
	c.done()
	// b1 asks first, but a1 queued before it.
	polls.poll(t, "b1")
	polls.waits(t, "b1", b)
	polls.poll(t, "a1")
	first := lease(t, a)
	polls.poll(t, "b1")
	polls.waits(t, "b1", b)
	first.done()
	polls.poll(t, "b1")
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

func (s completionStartStore) Create(ctx context.Context, name string) (objects.Draft, error) {
	s.started()
	select {
	case <-s.release:
		return s.Store.Create(ctx, name)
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

func (s slowCompletionStore) Create(ctx context.Context, name string) (objects.Draft, error) {
	d, err := s.Store.Create(ctx, name)
	if err != nil {
		return nil, err
	}
	return slowCompletionDraft{d, ctx}, nil
}

func (d slowCompletionDraft) Publish() error {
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

// Pre-admission lookup mapping preserves every domain refusal (including KyPost peer refusals
// and joined deadline errors) and maps to ErrBusy only when the lookup itself failed from a
// deadline or cancellation.
func TestAdmissionLookupErrPreservesDomainRefusals(t *testing.T) {
	t.Parallel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	live := t.Context()

	refusals := []struct {
		name string
		err  error
	}{
		{"ErrDenied", drive.ErrDenied},
		{"ErrSharingOff", drive.ErrSharingOff},
		{"ErrNotFound", drive.ErrNotFound},
		{"ErrPassword", drive.ErrPassword},
		{"ErrGone", drive.ErrGone},
		{"ErrInvalid", drive.ErrInvalid},
		{"ErrEncrypted", drive.ErrEncrypted},
		{"ErrConflict", drive.ErrConflict},
		{"ErrQuota", drive.ErrQuota},
		{"ErrTooLarge", drive.ErrTooLarge},
		{"ErrPoolRefreshing", drive.ErrPoolRefreshing},
		{"ErrPeerOff", drive.ErrPeerOff},
		{"ErrPeerGone", drive.ErrPeerGone},
		{"vault.ErrDenied", vault.ErrDenied},
		{"vault.ErrInvalid", vault.ErrInvalid},
		{"vault.ErrConflict", vault.ErrConflict},
		{"vault.ErrMissing", vault.ErrMissing},
		{"vault.ErrRestored", vault.ErrRestored},
	}
	for _, tc := range refusals {
		for _, sample := range []struct {
			label string
			err   error
		}{
			{"bare", tc.err},
			{"joined-deadline-after", errors.Join(tc.err, context.DeadlineExceeded)},
			{"joined-deadline-before", errors.Join(context.DeadlineExceeded, tc.err)},
			{"joined-cancel", errors.Join(tc.err, context.Canceled)},
		} {
			got := drive.AdmissionLookupErr(expired, sample.err)
			if !errors.Is(got, tc.err) || errors.Is(got, drive.ErrBusy) {
				t.Errorf("%s (%s): got %v, want %v (not ErrBusy)", tc.name, sample.label, got, tc.err)
			}
		}
	}

	// Non-domain, non-timeout errors must not become ErrBusy merely because lookup expired.
	other := errors.New("unexpected store failure")
	if got := drive.AdmissionLookupErr(expired, other); !errors.Is(got, other) || errors.Is(got, drive.ErrBusy) {
		t.Errorf("non-timeout error on expired lookup = %v, want %v", got, other)
	}
	if got := drive.AdmissionLookupErr(expired, drive.ErrNoOrgKey); !errors.Is(got, drive.ErrNoOrgKey) || errors.Is(got, drive.ErrBusy) {
		t.Errorf("ErrNoOrgKey on expired lookup = %v, want ErrNoOrgKey", got)
	}
	if got := drive.AdmissionLookupErr(live, context.Canceled); !errors.Is(got, context.Canceled) || errors.Is(got, drive.ErrBusy) {
		t.Errorf("context.Canceled on live lookup = %v, want context.Canceled", got)
	}

	// Pure deadline or cancellation from an expired lookup maps to ErrBusy.
	for _, sample := range []struct {
		label string
		ctx   context.Context
		err   error
	}{
		{"deadline-expired", expired, context.DeadlineExceeded},
		{"wrapped-deadline", expired, fmt.Errorf("query: %w", context.DeadlineExceeded)},
		{"canceled-expired", expired, context.Canceled},
		{"wrapped-canceled-expired", expired, fmt.Errorf("query: %w", context.Canceled)},
	} {
		if got := drive.AdmissionLookupErr(sample.ctx, sample.err); !errors.Is(got, drive.ErrBusy) {
			t.Errorf("%s: got %v, want ErrBusy", sample.label, got)
		}
	}
}

// A KyPost unpair or switch-off refusal during CompleteUpload's pre-admission lookup must stay
// ErrPeerGone/ErrPeerOff even when the lookup deadline expires concurrently, so TicketUpload
// drops the refused ticket and staged session immediately.
func TestTicketUploadPeerRefusalNearLookupExpiryDropsTicket(t *testing.T) {
	t.Parallel()
	st, _, blobs := fixture(t)
	d, staging := st.Drive(), objects.DirTree(t.TempDir())
	basePeer := drive.Peer{SwitchDefault: true, Live: func() bool { return true }, Pairing: "pair-1"}
	ctx := drive.WithPeer(t.Context(), basePeer)

	token, tk, err := d.IssueTicket(ctx, "worker", "mail.txt", 4, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	// Stage the first half so the ticket has a bound upload session on disk.
	if _, _, _, err := d.TicketUpload(ctx, staging, objects.Dir(blobs), tk, 0, 2, strings.NewReader("ab")); err != nil {
		t.Fatalf("first chunk: %v", err)
	}
	tk, err = d.Ticket(t.Context(), token)
	if err != nil || tk.Session == "" {
		t.Fatalf("reload ticket: %+v %v", tk, err)
	}

	// On the final chunk, Live succeeds during AppendUpload (call 1), then waits past
	// Admission.Wait before returning false during CompleteUpload's pre-admission lookup (call 2).
	const wait = 150 * time.Millisecond
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: wait})
	var calls atomic.Int32
	racePeer := drive.Peer{
		SwitchDefault: true,
		Pairing:       "pair-1",
		Live: func() bool {
			if calls.Add(1) == 1 {
				return true
			}
			time.Sleep(wait + 80*time.Millisecond)
			return false
		},
	}
	_, _, _, err = d.TicketUpload(drive.WithPeer(t.Context(), racePeer), staging, objects.Dir(blobs), tk, 2, 2, strings.NewReader("cd"))
	if !errors.Is(err, drive.ErrPeerGone) {
		t.Fatalf("TicketUpload peer unpair near lookup expiry = %v, want ErrPeerGone", err)
	}
	if _, err := d.Ticket(t.Context(), token); !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("refused ticket still present: %v", err)
	}
	if n, err := drive.QueryInt(t.Context(), d, `SELECT COUNT(*) FROM drive_upload_sessions WHERE id=?`, tk.Session); err != nil || n != 0 {
		t.Fatalf("refused upload session count = %d (err %v), want 0", n, err)
	}

	// Switch turned off before completion also returns ErrPeerOff and drops ticket + session.
	d.SetAdmission(drive.DefaultAdmission)
	token2, tk2, err := d.IssueTicket(ctx, "worker", "mail2.txt", 4, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := d.TicketUpload(ctx, staging, objects.Dir(blobs), tk2, 0, 2, strings.NewReader("ab")); err != nil {
		t.Fatalf("first chunk 2: %v", err)
	}
	tk2, err = d.Ticket(t.Context(), token2)
	if err != nil || tk2.Session == "" {
		t.Fatalf("reload ticket 2: %+v %v", tk2, err)
	}
	if err := d.SetPeerSetting(t.Context(), "worker", false); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = d.TicketUpload(ctx, staging, objects.Dir(blobs), tk2, 2, 2, strings.NewReader("cd"))
	if !errors.Is(err, drive.ErrPeerOff) {
		t.Fatalf("TicketUpload switch off = %v, want ErrPeerOff", err)
	}
	if _, err := d.Ticket(t.Context(), token2); !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("switch-off ticket still present: %v", err)
	}
	if n, err := drive.QueryInt(t.Context(), d, `SELECT COUNT(*) FROM drive_upload_sessions WHERE id=?`, tk2.Session); err != nil || n != 0 {
		t.Fatalf("switch-off upload session count = %d (err %v), want 0", n, err)
	}
}

// A feed fence refusal racing a deadline stays the 409 it is, not ErrBusy.
func TestFeedFenceIsADomainRefusal(t *testing.T) {
	t.Parallel()
	joined := errors.Join(vault.ErrFeedRestored, context.DeadlineExceeded)
	if !drive.HasDomainRefusal(joined) {
		t.Fatal("ErrFeedRestored is not a domain refusal")
	}
}
