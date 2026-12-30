package qmark_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// The limit follows the context, not the connection: one connection serves both kinds of work in turn.
func TestStatementLimitFollowsTheContext(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	db, err := qmark.Open(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	limited := qmark.WithStatementLimit(t.Context(), 100*time.Millisecond)
	const slow = `SELECT pg_sleep(0.4)`
	ways := map[string]func(context.Context) error{
		"a statement": func(ctx context.Context) error { _, err := db.ExecContext(ctx, slow); return err },
		"a query":     func(ctx context.Context) error { return db.QueryRowContext(ctx, slow).Scan(new(any)) },
		"a prepared statement": func(ctx context.Context) error {
			st, err := db.PrepareContext(ctx, slow)
			if err != nil {
				return err
			}
			defer st.Close()
			_, err = st.ExecContext(ctx)
			return err
		},
		"a transaction": func(ctx context.Context) error {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = tx.ExecContext(ctx, slow)
			return err
		},
	}
	for name, run := range ways {
		for range 2 {
			if err := run(limited); !qmark.TimedOut(err) || qmark.Interrupted(err) != "" {
				t.Fatalf("%s with a limit: %v", name, err)
			}
			if err := run(t.Context()); err != nil {
				t.Fatalf("%s without one, after it: %v", name, err)
			}
			if err := run(qmark.WithStatementLimit(limited, 0)); err != nil {
				t.Fatalf("%s with the limit lifted: %v", name, err)
			}
		}
	}
}

// A prepared statement outlives the context it was prepared under: each run takes its own limit.
func TestStatementLimitOfAPreparedStatement(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	db, err := qmark.Open(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	limited := qmark.WithStatementLimit(t.Context(), 100*time.Millisecond)
	for name, prepared := range map[string]context.Context{"with a limit": limited, "without one": t.Context()} {
		st, err := db.PrepareContext(prepared, `SELECT pg_sleep(0.4)`)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := st.QueryRowContext(limited).Scan(new(any)); !qmark.TimedOut(err) {
				t.Errorf("prepared %s, run with it: %v", name, err)
			}
			if _, err := st.ExecContext(limited); !qmark.TimedOut(err) {
				t.Errorf("prepared %s, run with it: %v", name, err)
			}
			if _, err := st.ExecContext(t.Context()); err != nil {
				t.Errorf("prepared %s, run without it: %v", name, err)
			}
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// PostgreSQL names a statement whose caller went away as one that took too long: that is no fault.
func TestACallerThatLeftIsNoTimeout(t *testing.T) {
	gone, leave := context.WithCancel(t.Context())
	leave()
	timeout := errors.New("ERROR: canceling statement due to user request (SQLSTATE 57014)")
	if !qmark.TimedOut(timeout) || qmark.TimedOut(fmt.Errorf("%w: %w", gone.Err(), timeout)) {
		t.Fatal("the caller's leaving is not told from a timeout")
	}
	if !testdb.Postgres() {
		return
	}
	db, err := qmark.Open(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(qmark.WithStatementLimit(t.Context(), time.Minute))
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := db.ExecContext(ctx, `SELECT pg_sleep(5)`); err == nil || qmark.TimedOut(err) {
		t.Fatalf("a caller that left: %v", err)
	}
}

// The server closes a connection that idles too long; the next statement on it never ran.
func TestStatementOnAConnectionClosedForIdling(t *testing.T) {
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only")
	}
	db, err := qmark.Open(testdb.Config(t).DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE idled(n int)`); err != nil {
		t.Fatal(err)
	}
	ways := map[string]func() error{
		"a statement": func() error {
			_, err := db.ExecContext(t.Context(), `INSERT INTO idled VALUES(1)`)
			return err
		},
		"a query": func() error { return db.QueryRowContext(t.Context(), `SELECT 1`).Scan(new(int)) },
		"a transaction": func() error {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO idled VALUES(1)`); err != nil {
				return err
			}
			return tx.Commit()
		},
	}
	for name, run := range ways {
		if _, err := db.ExecContext(t.Context(), `SET idle_session_timeout=50`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond) // under the second after which pgx looks first
		if err := run(); !qmark.ClosedIdle(err) || qmark.Interrupted(err) != "" || qmark.TimedOut(err) {
			t.Errorf("%s: %v", name, err)
		}
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM idled`).Scan(&n); err != nil || n != 0 {
			t.Fatalf("after %s: %d rows, %v", name, n, err)
		}
	}
}
