package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"
)

// replicaLockNames are the replica locks, one lock-pool session each (replicaLockSessions). A
// new lock name must be added here, which sizes the pool and the KY_DB_MAX_OPEN_CONNS minimum.
var replicaLockNames = map[string]bool{"scheduled-worker": true, "backup-run": true}

// replicaLockSessions is the lock pool's size, taken out of KY_DB_MAX_OPEN_CONNS in multi mode.
var replicaLockSessions = len(replicaLockNames)

// ErrNotReplicated is WithReplicaLock's refusal outside multi-tenant PostgreSQL.
var ErrNotReplicated = errors.New("replica locks require multi-tenant PostgreSQL")

// OnOneReplica runs work under the named replica lock in multi-tenant PostgreSQL, where a
// contender gets (false, nil), and directly with ctx everywhere else.
func OnOneReplica(ctx context.Context, st Store, name string, work func(context.Context) error) (bool, error) {
	won, err := st.WithReplicaLock(ctx, name, work)
	if errors.Is(err, ErrNotReplicated) {
		return true, work(ctx)
	}
	return won, err
}

// WithReplicaLock reserves one PostgreSQL session for the whole callback, from the lock pool,
// not the request pool. A contender returns (false, nil) without running work. Callbacks use
// the ordinary pool, honor cancellation and tolerate interrupted external effects.
// Direct connections or session pooling are required; transaction pooling is unsafe.
func (s *SQLStore) WithReplicaLock(ctx context.Context, name string, work func(context.Context) error) (bool, error) {
	if s.driver != "postgres" || !s.drive.Multi() {
		return false, ErrNotReplicated
	}
	if s.locks == nil { // never run unlocked: OnOneReplica would run work on every replica
		return false, errors.New("replica locks: the store was opened without a lock pool")
	}
	if !replicaLockNames[name] { // its session would wait behind the others' instead of trying
		return false, fmt.Errorf("replica lock %q is not in replicaLockNames, which sizes the lock pool", name)
	}
	// One session per name in this process, so the pool always has one free for each name: a
	// second caller here is a contender, as one on another replica is.
	s.lockMu.Lock()
	if s.lockBusy[name] {
		s.lockMu.Unlock()
		return false, nil
	}
	if s.lockBusy == nil {
		s.lockBusy = map[string]bool{}
	}
	s.lockBusy[name] = true
	s.lockMu.Unlock()
	defer func() {
		s.lockMu.Lock()
		delete(s.lockBusy, name)
		s.lockMu.Unlock()
	}()
	conn, err := s.locks.Conn(ctx)
	if err != nil {
		return false, err
	}
	// Discard the physical session even after acquisition errors or cancellation: a lock
	// must never reach the pool. The server frees a closed session's lock only once its
	// backend exits, so a held lock is also unlocked first, for the next owner to find free.
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })
	var won bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(3, hashtext(current_schema() || ':' || $1))`, name).Scan(&won); err != nil || !won {
		return false, err
	}
	defer func() {
		unlock, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		_, _ = conn.ExecContext(unlock, `SELECT pg_advisory_unlock_all()`) // a lost session needs none
	}()
	owned, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-owned.Done():
				return
			case <-tick.C:
				probe, stop := context.WithTimeout(owned, time.Second)
				err := conn.PingContext(probe)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	// Work must return before voluntary release; cleanup also runs if it panics.
	defer func() { cancel(); <-done }()
	return true, work(owned)
}
