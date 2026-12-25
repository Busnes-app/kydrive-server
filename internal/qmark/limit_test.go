package qmark_test

import (
	"context"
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
