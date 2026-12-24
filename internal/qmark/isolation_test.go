package qmark_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// Every session is serializable, and by a SET: PostgreSQL names "client" as the source of what came
// with the connection's start, which PgBouncer doesn't pass on.
func TestSessionsAreSerializable(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	db, err := qmark.Open(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for range 3 { // one connection each
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		var level, source string
		if err := c.QueryRowContext(ctx, `SELECT current_setting('transaction_isolation'),source FROM pg_settings WHERE name='default_transaction_isolation'`).Scan(&level, &source); err != nil || level != "serializable" || source != "session" {
			t.Fatalf("%q from %q: %v", level, source, err)
		}
		tx, err := c.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRow(`SHOW transaction_isolation`).Scan(&level); err != nil || level != "serializable" {
			t.Fatalf("a transaction: %q %v", level, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	// One after the other, too: behind a pool (scripts/test-pgbouncer.sh) one gets the session of
	// another before it, reset. Which one it gets is up to the pool.
	tries, reused, seen := 3, false, map[int]bool{}
	if os.Getenv("KY_TEST_POOLED") != "" {
		tries = 100
	}
	for i := 0; i < tries && !reused; i++ {
		one, err := qmark.Open(testdb.Config(t).DSN)
		if err != nil {
			t.Fatal(err)
		}
		var level string
		var pid int
		err = one.QueryRowContext(ctx, `SELECT current_setting('transaction_isolation'),pg_backend_pid()`).Scan(&level, &pid)
		one.Close()
		if err != nil || level != "serializable" {
			t.Fatalf("connection %d in a row: %q %v", i, level, err)
		}
		reused, seen[pid] = seen[pid], true
	}
	if tries > 3 && !reused {
		t.Fatalf("the pool gave no session out twice in %d connections", tries)
	}
	// Nothing else goes with the start of a connection that a pooler might not pass on.
	var others int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pg_settings WHERE source='client' AND name NOT IN ('application_name','client_encoding','search_path')`).Scan(&others); err != nil || others != 0 {
		t.Fatalf("%d startup parameters: %v", others, err)
	}
}

// A read-only handle writes on no connection, one that replaces a lost one included.
func TestReadOnlySessions(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	db, err := qmark.OpenReadOnly(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var pids [2]int
	for i := range pids {
		if err := db.QueryRow(`SELECT pg_backend_pid()`).Scan(&pids[i]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE written(x INTEGER)`); qmark.SQLState(err) != "25006" {
			t.Fatalf("connection %d: %v, want a refusal to write", i, err)
		}
		_, _ = db.Exec(`SELECT pg_terminate_backend(pg_backend_pid())`)
	}
	if pids[0] == pids[1] {
		t.Fatal("the connection was not replaced")
	}
}

// A server that takes the connection and then goes silent holds nobody for longer than the dial may take.
func TestSettingTheSessionIsBounded(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	u, err := url.Parse(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	server, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		go func() { _, _ = io.Copy(client, server) }()
		b, silent := make([]byte, 64<<10), false
		for {
			n, err := client.Read(b)
			if err != nil {
				return
			}
			if silent = silent || bytes.Contains(b[:n], []byte("SET ")); !silent {
				_, _ = server.Write(b[:n])
			}
		}
	}()
	u.Host = ln.Addr().String()
	q := u.Query()
	q.Set("connect_timeout", "1")
	u.RawQuery = q.Encode()
	db, err := qmark.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Now()
	if err := db.Ping(); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("after %s: %v", time.Since(start), err)
	}
}
