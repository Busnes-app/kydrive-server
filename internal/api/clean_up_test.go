package api_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// slowStorage is drive.ObjectStorage that answers nothing until it is open or the caller gives up.
type slowStorage struct {
	open  chan struct{}
	asked atomic.Int32
}

func (s *slowStorage) wait(ctx context.Context) (bool, error) {
	s.asked.Add(1)
	select {
	case <-s.open:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}
func (s *slowStorage) HideOrg(ctx context.Context, _ string) (bool, error)  { return s.wait(ctx) }
func (s *slowStorage) OrgEmpty(ctx context.Context, _ string) (bool, error) { return s.wait(ctx) }
func (s *slowStorage) HideKey(context.Context, string) (bool, error) {
	return false, errors.New("unused")
}

// The org polls go on, and /readyz stays well, while the storage answers nothing about a thousand
// deleted orgs. The clean-up that hangs is told in the log, stops with the worker, and is
// completed by the next one.
func TestPollsDoNotWaitForTheCleanUp(t *testing.T) { // not parallel: newFakeKySignOn, the log
	m, f := multiSSO(t)
	d := m.st.Drive()
	var polls atomic.Int32
	f.orgFeed = func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		_, _ = w.Write([]byte(`{"orgs":[]}`))
	}
	const orgs = 1000
	due := time.Now().Add(24 * time.Hour).Unix()
	for i := range orgs {
		m.exec(t, `INSERT INTO drive_orgs(id,status,home_region,purged,purged_at,storage_erasure_due) VALUES(?,'deleted','e2e-1',1,1,?)`, fmt.Sprintf("gone-%04d", i), due)
	}
	// This one's storage was not confirmed empty yet.
	m.exec(t, `INSERT INTO drive_orgs(id,status,home_region,purged,purged_at) VALUES('unfinished','deleted','e2e-1',1,1)`)
	unfinished := func() bool {
		return m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='unfinished' AND storage_erasure_due IS NULL`) == 1
	}
	until := func(what string, done func() bool) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("timed out: ", what)
			}
		}
	}
	run := func() (stop func()) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); api.RunSuiteOrgsForTest(m.srv, ctx, 20*time.Millisecond) }()
		return func() {
			t.Helper()
			cancel()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the worker did not stop")
			}
		}
	}
	var out syncBuffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	var ahead atomic.Int64 // how far the server's clock is ahead
	api.SetClockForTest(m.srv, func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) })

	stuck := &slowStorage{open: make(chan struct{})}
	d.SetObjectStorage(stuck, 32*24*time.Hour)
	stop := run()
	until("the clean-up began", func() bool { return stuck.asked.Load() > 0 })
	m.exec(t, `DELETE FROM server_settings WHERE key=?`, drive.OrgsFreshUntil)
	n := polls.Load()
	until("polls beside the clean-up", func() bool { return polls.Load() >= n+3 })
	if code, body := probe(t, m.srv, "GET", "/readyz"); code != 200 || body != `{"status":"ready"}` {
		t.Fatalf("/readyz: %d %s", code, body)
	}
	if got := stuck.asked.Load(); got != 1 || !unfinished() {
		t.Fatalf("%d requests at once, unfinished %v", got, unfinished())
	}
	const alert = "ALERT clean-up: "
	if strings.Contains(out.String(), alert) {
		t.Fatalf("an alert at once: %s", out.String())
	}
	ahead.Store(int64(61 * time.Minute))
	until("the alert", func() bool { return strings.Contains(out.String(), alert) })
	n = polls.Load()
	until("more polls", func() bool { return polls.Load() >= n+3 })
	if got := strings.Count(out.String(), alert); got != 1 {
		t.Fatalf("%d alerts within an hour", got)
	}
	stop()
	if !unfinished() {
		t.Fatal("dated though the storage never answered")
	}

	// The next worker completes it, and asks once about each of the others.
	well := &slowStorage{open: make(chan struct{})}
	close(well.open)
	d.SetObjectStorage(well, 32*24*time.Hour)
	stop = run()
	until("the unfinished clean-up", func() bool { return !unfinished() && well.asked.Load() >= orgs+2 })
	n = polls.Load()
	until("more polls", func() bool { return polls.Load() >= n+3 })
	stop()
	if got := well.asked.Load(); got != orgs+2 { // the unfinished one: its hide, then one look
		t.Fatalf("%d storage requests, want %d", got, orgs+2)
	}
}
