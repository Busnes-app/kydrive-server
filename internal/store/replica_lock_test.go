package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

func replicaLockStores(t *testing.T) (store.Store, store.Store, *sql.DB) {
	t.Helper()
	if !testdb.Postgres() {
		t.Skip("session locks require PostgreSQL")
	}
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg = "multi", "00000000-0000-0000-0000-000000000099"
	cfg.MaxOpenConns = 4
	cfg.DSN += "&application_name=kydrive_replica_lock_test"
	open := func() store.Store {
		st, err := store.Open(t.Context(), cfg, testdb.Key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st
	}
	return open(), open(), testdb.Open(t, cfg)
}

type replicaLockResult struct {
	won bool
	err error
}

func lockResult(t *testing.T, result <-chan replicaLockResult) replicaLockResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("lock callback did not stop")
		return replicaLockResult{}
	}
}

func TestReplicaLockSingleModeUnchanged(t *testing.T) {
	t.Parallel()
	st := newTestStore(t)
	called := false
	won, err := st.WithReplicaLock(t.Context(), "scheduled-worker", func(context.Context) error { called = true; return nil })
	if won || err == nil || !strings.Contains(err.Error(), "multi-tenant PostgreSQL") || called {
		t.Fatalf("single mode: won=%v called=%v err=%v", won, called, err)
	}
}

func TestReplicaLockExcludesOtherPoolsAndWaitsForWork(t *testing.T) {
	t.Parallel()
	a, b, _ := replicaLockStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered, canceled, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	defer release()
	result := make(chan replicaLockResult, 1)
	go func() {
		won, err := a.WithReplicaLock(ctx, "scheduled-worker", func(owned context.Context) error {
			if err := a.Ping(owned); err != nil {
				return err
			} // callback queries use a different connection
			close(entered)
			<-owned.Done()
			close(canceled)
			<-finish
			return owned.Err()
		})
		result <- replicaLockResult{won, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("owner did not start")
	}
	called := false
	if won, err := b.WithReplicaLock(ctx, "scheduled-worker", func(context.Context) error { called = true; return nil }); won || err != nil || called {
		t.Fatal("contender ran", won, called, err)
	}
	// Scheduled ownership and backup serialization are distinct locks.
	if won, err := b.WithReplicaLock(ctx, "backup-run", b.Ping); !won || err != nil {
		t.Fatal("different name blocked", won, err)
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(10 * time.Second):
		t.Fatal("owner was not canceled")
	}
	if won, err := b.WithReplicaLock(t.Context(), "scheduled-worker", func(context.Context) error { return nil }); won || err != nil {
		t.Fatal("released before work finished", won, err)
	}
	release()
	if got := lockResult(t, result); !got.won || !errors.Is(got.err, context.Canceled) {
		t.Fatal(got)
	}
	if won, err := b.WithReplicaLock(t.Context(), "scheduled-worker", b.Ping); !won || err != nil {
		t.Fatal("ownership did not transfer", won, err)
	}
}

func TestReplicaLockReleasesOnErrorAndPanic(t *testing.T) {
	t.Parallel()
	a, b, _ := replicaLockStores(t)
	wanted := errors.New("work failed")
	calls := 0
	if won, err := a.WithReplicaLock(t.Context(), "backup-run", func(context.Context) error { calls++; return wanted }); !won || !errors.Is(err, wanted) || calls != 1 {
		t.Fatal("callback replayed or error lost", won, err, calls)
	}
	if won, err := b.WithReplicaLock(t.Context(), "backup-run", b.Ping); !won || err != nil {
		t.Fatal("failed owner left lock in its pool", won, err)
	}
	func() {
		defer func() {
			if got := recover(); got != "work panic" {
				t.Fatalf("panic changed: %v", got)
			}
		}()
		_, _ = a.WithReplicaLock(t.Context(), "backup-run", func(context.Context) error { panic("work panic") })
	}()
	if won, err := b.WithReplicaLock(t.Context(), "backup-run", b.Ping); !won || err != nil {
		t.Fatal("panic left lock in pool", won, err)
	}
}

func TestReplicaLockCancelsAfterBackendLoss(t *testing.T) {
	t.Parallel()
	a, b, db := replicaLockStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	entered := make(chan struct{})
	result := make(chan replicaLockResult, 1)
	go func() {
		won, err := a.WithReplicaLock(ctx, "scheduled-worker", func(owned context.Context) error {
			close(entered)
			<-owned.Done()
			return owned.Err()
		})
		result <- replicaLockResult{won, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("owner did not start")
	}
	var pid int
	// pg_locks exposes the actual owning session, distinct from the ordinary query pool.
	if err := db.QueryRowContext(ctx, `SELECT l.pid FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.application_name='kydrive_replica_lock_test' AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND l.locktype='advisory' AND l.classid=3 AND l.objsubid=2 AND l.granted AND l.objid::bigint=(hashtext(current_schema() || ':scheduled-worker')::bigint+4294967296)%4294967296`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var killed bool
	if err := db.QueryRowContext(ctx, `SELECT pg_terminate_backend(?)`, pid).Scan(&killed); err != nil || !killed {
		t.Fatal("could not end lock session", killed, err)
	}
	if got := lockResult(t, result); !got.won || !errors.Is(got.err, context.Canceled) {
		t.Fatal("lost ownership did not cancel work", got)
	}
	if won, err := b.WithReplicaLock(t.Context(), "scheduled-worker", b.Ping); !won || err != nil {
		t.Fatal("standby did not acquire after loss", won, err)
	}
}

// Both locks held take nothing from the request pool, even at the smallest setting.
func TestReplicaLocksLeaveAQueryConnection(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("session locks require PostgreSQL")
	}
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg = "multi", "00000000-0000-0000-0000-000000000099"
	cfg.MaxOpenConns = 4 // the least multi mode accepts
	st, err := store.Open(t.Context(), cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	won, err := st.WithReplicaLock(ctx, "scheduled-worker", func(ctx context.Context) error {
		won, err := st.WithReplicaLock(ctx, "backup-run", func(ctx context.Context) error {
			if n := store.RequestPoolInUse(st); n != 0 {
				return fmt.Errorf("the locks hold %d request-pool connections", n)
			}
			return st.Ping(ctx)
		})
		if !won && err == nil {
			err = errors.New("backup-run not acquired")
		}
		return err
	})
	if !won || err != nil {
		t.Fatal("query starved under both locks:", won, err)
	}
}

// Multi mode takes the lock sessions out of KY_DB_MAX_OPEN_CONNS and refuses a setting that
// leaves requests fewer than two connections.
func TestReplicaLockSessionsComeOutOfTheLimit(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("session locks require PostgreSQL")
	}
	for _, c := range []struct{ max, requests, locks int }{{2, 0, 0}, {3, 0, 0}, {4, 2, 2}, {10, 8, 2}} {
		cfg := testdb.Config(t)
		cfg.Tenancy, cfg.StaffOrg = "multi", "00000000-0000-0000-0000-000000000099"
		cfg.MaxOpenConns = c.max
		st, err := store.Open(t.Context(), cfg, testdb.Key)
		if c.requests == 0 {
			if err == nil || !strings.Contains(err.Error(), "needs at least 4") {
				st.Close()
				t.Fatalf("KY_DB_MAX_OPEN_CONNS=%d: %v", c.max, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(c.max, err)
		}
		if requests, locks := store.PoolLimits(st); requests != c.requests || locks != c.locks {
			t.Errorf("KY_DB_MAX_OPEN_CONNS=%d: %d request and %d lock connections, want %d and %d", c.max, requests, locks, c.requests, c.locks)
		}
		st.Close()
	}
	// Single mode has no lock pool and keeps the whole setting.
	cfg := testdb.Config(t)
	cfg.MaxOpenConns = 3
	st, err := store.Open(t.Context(), cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if requests, locks := store.PoolLimits(st); requests != 3 || locks != 0 {
		t.Errorf("single mode: %d request and %d lock connections", requests, locks)
	}
}

// A lock name the pool is not sized for fails at once, and a second caller of a held name in
// the same process is a contender at once: neither waits for a lock session.
func TestReplicaLockNamesNeverWaitForASession(t *testing.T) {
	t.Parallel()
	a, _, _ := replicaLockStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	won, err := a.WithReplicaLock(ctx, "scheduled-worker", func(ctx context.Context) error {
		return errors.Join(func() error {
			won, err := a.WithReplicaLock(ctx, "backup-run", func(ctx context.Context) error {
				start := time.Now()
				called := false
				if won, err := a.WithReplicaLock(ctx, "third", func(context.Context) error { called = true; return nil }); won || called || err == nil || !strings.Contains(err.Error(), "replicaLockNames") {
					return fmt.Errorf("an unknown lock name: won=%v called=%v err=%v", won, called, err)
				}
				if won, err := a.WithReplicaLock(ctx, "backup-run", func(context.Context) error { called = true; return nil }); won || called || err != nil {
					return fmt.Errorf("a held name taken again: won=%v called=%v err=%v", won, called, err)
				}
				if waited := time.Since(start); waited > time.Second {
					return fmt.Errorf("refusals waited %v", waited)
				}
				return nil
			})
			if !won && err == nil {
				err = errors.New("backup-run not acquired")
			}
			return err
		}())
	})
	if !won || err != nil {
		t.Fatal(won, err)
	}
}

// Under request load at the smallest setting, the replica holds at most KY_DB_MAX_OPEN_CONNS
// sessions; both locks are still taken and held (their probes keep passing), and every
// request still completes while they are held.
func TestReplicaLockSessionsStayWithinTheLimitUnderLoad(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("session locks require PostgreSQL")
	}
	cfg := testdb.Config(t)
	observer := testdb.Open(t, cfg)
	cfg.Tenancy, cfg.StaffOrg = "multi", "00000000-0000-0000-0000-000000000099"
	cfg.MaxOpenConns = 4
	app := fmt.Sprintf("kydrive_budget_%d", time.Now().UnixNano())
	cfg.DSN += "&application_name=" + app
	st, err := store.Open(t.Context(), cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	peak, sampled := 0, make(chan struct{})
	sampling, stopSampling := context.WithCancel(ctx)
	go func() {
		defer close(sampled)
		for sampling.Err() == nil {
			var n int
			if observer.QueryRowContext(sampling, `SELECT COUNT(*) FROM pg_stat_activity WHERE application_name=?`, app).Scan(&n) == nil {
				peak = max(peak, n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// Twelve callers keep the request pool's two connections busy throughout.
	var load sync.WaitGroup
	loadErr := make(chan error, 12)
	stopLoad := time.Now().Add(2 * time.Second)
	for range 12 {
		load.Add(1)
		go func() {
			defer load.Done()
			for time.Now().Before(stopLoad) {
				if err := store.Sleep(ctx, st, 50*time.Millisecond); err != nil {
					loadErr <- err
					return
				}
			}
		}()
	}
	time.Sleep(200 * time.Millisecond) // the pool is saturated before the locks are tried

	start := time.Now()
	won, err := st.WithReplicaLock(ctx, "scheduled-worker", func(held context.Context) error {
		won, err := st.WithReplicaLock(held, "backup-run", func(held context.Context) error {
			if waited := time.Since(start); waited > time.Second {
				return fmt.Errorf("the locks waited %v behind requests", waited)
			}
			select { // several probes run while requests hold every request connection
			case <-held.Done():
				return fmt.Errorf("a held lock was lost under request load: %w", held.Err())
			case <-time.After(1500 * time.Millisecond):
			}
			return nil
		})
		if !won && err == nil {
			err = errors.New("backup-run not acquired")
		}
		return err
	})
	if !won || err != nil {
		t.Fatal(won, err)
	}
	finished := make(chan struct{})
	go func() { load.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("requests starved while the locks were held")
	}
	close(loadErr)
	for err := range loadErr {
		t.Fatal("request:", err)
	}
	stopSampling()
	<-sampled
	if peak > cfg.MaxOpenConns || peak < cfg.MaxOpenConns {
		t.Fatalf("the replica held %d sessions at peak; want exactly KY_DB_MAX_OPEN_CONNS (%d) with requests and both locks busy", peak, cfg.MaxOpenConns)
	}
}

// A lock session whose dial the database never answers fails closed within the connect
// timeout: the work does not run, and the next try after the database answers takes the lock.
func TestReplicaLockFailsClosedWhenItsDialHangs(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("session locks require PostgreSQL")
	}
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg = "multi", "00000000-0000-0000-0000-000000000099"
	cfg.MaxOpenConns = 4
	link, dsn := testdb.Through(t, cfg.DSN)
	cfg.DSN = dsn
	st, err := store.Open(t.Context(), cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Lock sessions are never idle, so the next one dials. 20 s bounds this test only.
	link.Hold.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := time.Now()
	called := false
	won, err := st.WithReplicaLock(ctx, "scheduled-worker", func(context.Context) error { called = true; return nil })
	if won || called || err == nil {
		t.Fatalf("a lock without a session: won=%v called=%v err=%v", won, called, err)
	}
	if took := time.Since(start); took > qmark.ConnectTimeout+3*time.Second {
		t.Fatalf("the lock waited %v for its session", took)
	}
	link.Hold.Store(false)
	if won, err := st.WithReplicaLock(t.Context(), "scheduled-worker", st.Ping); !won || err != nil {
		t.Fatal("the lock after the database answered again:", won, err)
	}
}
