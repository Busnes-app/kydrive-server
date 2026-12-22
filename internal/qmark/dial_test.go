package qmark_test

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// A connection the pool opens for waiting callers must not hang on a server that accepts and
// never answers: database/sql dials those in one background goroutine with no deadline of its
// own, so ConnectTimeout is all that frees the slot. Callers get an answer soon after it, and
// the pool recovers once the server answers again.
func TestPoolDialIsBounded(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	link, dsn := testdb.Through(t, testdb.Config(t).DSN)
	db, err := qmark.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	held, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := held.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		err   error
		after time.Duration
	}
	answers := make(chan answer, 2)
	start := time.Now()
	for range 2 { // two callers wait for the only connection, with ample patience of their own
		go func() {
			qctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			var one int
			err := db.QueryRowContext(qctx, `SELECT 1`).Scan(&one)
			answers <- answer{err, time.Since(start)}
		}()
	}
	for db.Stats().WaitCount < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	// The held connection dies while new dials are accepted and never answered: the pool's
	// opener dials its replacement into the void.
	link.Hold.Store(true)
	if err := held.Raw(func(dc any) error { return dc.(driver.Conn).Close() }); err != nil {
		t.Fatal(err)
	}
	_ = held.Close()
	time.Sleep(time.Second)
	link.Hold.Store(false)
	ok := 0
	for range 2 {
		a := <-answers
		if a.after > qmark.ConnectTimeout+3*time.Second {
			t.Fatalf("a caller waited %v for a connection: %v", a.after, a.err)
		}
		if a.err == nil {
			ok++
		}
	}
	if ok == 0 {
		t.Fatal("no caller got a connection once the server answered again")
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal("the pool did not recover:", err)
	}
}

// A DSN's own connect_timeout wins.
func TestDSNConnectTimeoutWins(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	link, dsn := testdb.Through(t, testdb.Config(t).DSN)
	link.Hold.Store(true)
	db, err := qmark.Open(dsn + "&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	start := time.Now()
	if err := db.PingContext(context.Background()); err == nil {
		t.Fatal("a held dial connected")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("connect_timeout=1 dialed for %v", took)
	}
}
