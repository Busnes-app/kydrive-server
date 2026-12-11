package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// The keyring binding is claimed once, in time, by exactly one of any racing claims; a delivered
// claim opens an approve window that is spent once and ends on time.
func TestKeyringBindingClaimAndApproveWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	db := testdb.Open(t, cfg)
	if _, err := db.Exec(`INSERT INTO users(id,username,sso_provider,sso_subject,created_at,updated_at) VALUES('u1','u1','kysignon','u1',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sessions := st.Sessions()
	session := func(hash string) {
		t.Helper()
		if err := sessions.CreateSession(ctx, &store.Session{TokenHash: hash, UserID: "u1", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, "", false); err != nil {
			t.Fatal(err)
		}
	}
	session("s1")
	if err := sessions.SetKeyringBinding(ctx, "gone", "{}", true, now.Add(time.Minute)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("binding on a missing session: %v", err)
	}
	if _, err := sessions.ClaimKeyringBinding(ctx, "s1", now); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("claim before any binding: %v", err)
	}
	if err := sessions.SetKeyringBinding(ctx, "s1", `{"a":1}`, true, now.Add(60*time.Second)); err != nil {
		t.Fatal(err)
	}

	var wins, losses int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := sessions.ClaimKeyringBinding(ctx, "s1", now.Add(time.Second))
			mu.Lock()
			defer mu.Unlock()
			if err == nil && got == `{"a":1}` {
				wins++
			} else if errors.Is(err, store.ErrNotFound) {
				losses++
			} else {
				t.Errorf("claim: %q %v", got, err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 || losses != 7 {
		t.Fatalf("%d claims won and %d lost, want exactly one winner", wins, losses)
	}

	if until, _ := sessions.SpendKeyringApprove(ctx, "s1", now.Add(time.Second+store.KeyringApproveWindow)); until != 0 {
		t.Fatal("the approve window outlived sixty seconds")
	}
	until, err := sessions.SpendKeyringApprove(ctx, "s1", now.Add(2*time.Second))
	if err != nil || until == 0 {
		t.Fatalf("first spend: %v %v", until, err)
	}
	if again, _ := sessions.SpendKeyringApprove(ctx, "s1", now.Add(2*time.Second)); again != 0 {
		t.Fatal("the approve window was spent twice")
	}
	// A failed approval gives its window back, with the same end, once; an elapsed one stays gone.
	if err := sessions.RefundKeyringApprove(ctx, "s1", until, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if back, _ := sessions.SpendKeyringApprove(ctx, "s1", now.Add(3*time.Second)); back != until {
		t.Fatalf("refunded window ends %d, want %d", back, until)
	}
	if err := sessions.RefundKeyringApprove(ctx, "s1", until, now.Add(time.Second+store.KeyringApproveWindow)); err != nil {
		t.Fatal(err)
	}
	if late, _ := sessions.SpendKeyringApprove(ctx, "s1", now.Add(time.Second+store.KeyringApproveWindow)); late != 0 {
		t.Fatal("a refund reopened an elapsed window")
	}

	// An undelivered binding opens no window; a binding past its time cannot be claimed.
	session("s2")
	if err := sessions.SetKeyringBinding(ctx, "s2", `{"b":1}`, false, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.ClaimKeyringBinding(ctx, "s2", now); err != nil {
		t.Fatal(err)
	}
	if until, _ := sessions.SpendKeyringApprove(ctx, "s2", now); until != 0 {
		t.Fatal("an undelivered claim opened the approve window")
	}
	session("s3")
	if err := sessions.SetKeyringBinding(ctx, "s3", `{"c":1}`, true, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.ClaimKeyringBinding(ctx, "s3", now.Add(time.Minute)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a binding past its time was claimed: %v", err)
	}
	// A new binding closes a window left by an earlier one.
	if err := sessions.SetKeyringBinding(ctx, "s1", `{"d":1}`, false, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if until, _ := sessions.SpendKeyringApprove(ctx, "s1", now); until != 0 {
		t.Fatal("a new binding left the old window open")
	}
}

// A step-up for one action is spent by exactly one of any racing requests, and only for that
// action; the general step-up is a separate slot that a bound one neither opens nor erases.
func TestStepUpIsBoundAndSpentOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	db := testdb.Open(t, cfg)
	if _, err := db.Exec(`INSERT INTO users(id,username,sso_provider,sso_subject,created_at,updated_at) VALUES('u1','u1','kysignon','u1',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	cutoff := now.Add(-5 * time.Minute)
	sessions := st.Sessions()
	if err := sessions.CreateSession(ctx, &store.Session{TokenHash: "s1", UserID: "u1", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}, "", false); err != nil {
		t.Fatal(err)
	}
	if err := sessions.StepUp(ctx, "gone", now, "approve"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("step-up on a missing session: %v", err)
	}
	if ok, _ := sessions.SpendStepUp(ctx, "s1", "approve", cutoff); ok {
		t.Fatal("spent a step-up that was never made")
	}
	if err := sessions.StepUp(ctx, "s1", now, ""); err != nil {
		t.Fatal(err)
	}
	if ok, _ := sessions.SpendStepUp(ctx, "s1", "", cutoff); ok {
		t.Fatal("spent the general step-up as a bound one")
	}
	if err := sessions.StepUp(ctx, "s1", now, "wipe:d1"); err != nil {
		t.Fatal(err)
	}
	got, err := sessions.GetSession(ctx, "s1")
	if err != nil || got.StepUpAt.IsZero() || got.StepUpAction != "wipe:d1" || got.BoundStepUpAt.IsZero() {
		t.Fatalf("session after both step-ups: %+v %v", got, err)
	}
	if ok, _ := sessions.SpendStepUp(ctx, "s1", "wipe:d2", cutoff); ok {
		t.Fatal("spent a step-up for another action")
	}
	// Freshness is enforced atomically in the conditional UPDATE: a spend just past the
	// five-minute window is refused even when action matches.
	if ok, err := sessions.SpendStepUp(ctx, "s1", "wipe:d1", now.Add(time.Millisecond)); err != nil || ok {
		t.Fatalf("spent a step-up 1ms past the freshness cutoff: ok=%v err=%v", ok, err)
	}
	if ok, err := sessions.SpendStepUp(ctx, "s1", "wipe:d1", now.Add(time.Second)); err != nil || ok {
		t.Fatalf("spent a step-up 1s past the freshness cutoff: ok=%v err=%v", ok, err)
	}
	// Whole-second timestamps (as OIDC auth_time produces) also reject a spend just past the window.
	whole := time.Unix(now.Unix(), 0).UTC()
	if err := sessions.StepUp(ctx, "s1", whole, "wipe:d1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := sessions.SpendStepUp(ctx, "s1", "wipe:d1", whole.Add(time.Millisecond)); err != nil || ok {
		t.Fatalf("spent a whole-second step-up 1ms past the cutoff: ok=%v err=%v", ok, err)
	}
	// Exact boundary (bound_step_up_at == since) is still accepted once by racing callers.
	var wins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := sessions.SpendStepUp(ctx, "s1", "wipe:d1", whole); err == nil && ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d racing spends won, want 1", wins)
	}
	if got, _ = sessions.GetSession(ctx, "s1"); got.StepUpAction != "" || !got.BoundStepUpAt.IsZero() || got.StepUpAt.IsZero() {
		t.Fatalf("after the spend the general step-up must stay and the bound one go: %+v", got)
	}
}
