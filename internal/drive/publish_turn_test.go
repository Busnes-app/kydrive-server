package drive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// One org publishes one at a time in a process; a waiter can give up, and a release lets the
// next one in.
func TestOrgTurnQueuesOneOrg(t *testing.T) {
	t.Parallel()
	release, err := drive.OrgTurnForTest(t.Context(), "org-a")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := drive.OrgTurnForTest(ctx, "org-a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second publication in the org did not wait: %v", err)
	}
	got := make(chan error, 1)
	go func() {
		r, err := drive.OrgTurnForTest(t.Context(), "org-a")
		if err == nil {
			r()
		}
		got <- err
	}()
	release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("release did not admit the next publication")
	}
}
