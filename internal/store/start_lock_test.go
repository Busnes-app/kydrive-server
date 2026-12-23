package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// A server start or a migration that waits for the start lock keeps no serializable transaction
// open: PostgreSQL holds the predicate locks of every transaction finished meanwhile until the
// older one ends, and with that table full, other writers fail on each of their attempts.
func TestWaitingForTheStartLockKeepsNoTransactionOpen(t *testing.T) {
	needPostgres(t)
	ctx := context.Background()
	path, _ := source(t)
	for name, start := range map[string]func(dsn string) error{
		"a server": func(dsn string) error {
			cfg := testdb.Config(t)
			cfg.DSN = dsn
			st, err := store.Open(ctx, cfg, testdb.Key)
			if err != nil {
				return err
			}
			return st.Close()
		},
		"migrate-postgres": func(dsn string) error {
			_, err := store.MigrateToPostgres(ctx, path, dsn, testdb.Key, true)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := testdb.Open(t, testdb.Config(t))
			if _, err := db.Exec(`CREATE TABLE probe(id INT)`); err != nil {
				t.Fatal(err)
			}
			held, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Close() // ends the session's lock with the pool
			var pid int
			if err := held.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if _, err := held.ExecContext(ctx, `SELECT pg_advisory_lock(?)`, store.StartLock); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- start(testdb.Config(t).DSN) }()
			unlock := func() {
				if _, err := held.ExecContext(ctx, `SELECT pg_advisory_unlock(?)`, store.StartLock); err != nil {
					t.Error(err)
				}
				if err := <-done; err != nil {
					t.Errorf("the start after its wait: %v", err)
				}
			}
			defer unlock()
			until(t, "nothing waits for the start lock", func() (ok bool, err error) {
				return ok, db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(&ok)
			})
			if err := qmark.Retry(ctx, func() error {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if _, err := tx.Exec(`INSERT INTO probe SELECT COUNT(*) FROM probe`); err != nil {
					return err
				}
				return tx.Commit()
			}); err != nil {
				t.Fatal(err)
			}
			// The package tests share the server, and any of their transactions still open keeps
			// them too, so this waits long enough for those to end. The start waits all along.
			until(t, "the finished transaction's predicate locks are kept", func() (ok bool, err error) {
				return ok, db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM pg_locks WHERE mode='SIReadLock' AND relation='probe'::regclass)`).Scan(&ok)
			})
		})
	}
}

// until waits up to two minutes for ok, and fails t with what when it never holds.
func until(t *testing.T, what string, ok func() (bool, error)) {
	t.Helper()
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
		switch done, err := ok(); {
		case err != nil:
			t.Fatal(err)
		case done:
			return
		case time.Now().After(end):
			t.Fatal(what)
		}
	}
}

// The copy holds every target table alone, so it needs no serializable transaction, which would
// keep other writers' records for as long as the copy runs and could itself be ended by them.
func TestMigrateToPostgresCopiesReadCommitted(t *testing.T) {
	needPostgres(t)
	ctx := context.Background()
	path, _ := source(t)
	target := testdb.Config(t)
	pg := testdb.Open(t, target)
	if _, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, true); err != nil {
		t.Fatal("create the schema:", err)
	}
	for _, q := range []string{
		`CREATE FUNCTION note() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN RAISE EXCEPTION 'isolation: %', current_setting('transaction_isolation'); END$$`,
		`CREATE TRIGGER note BEFORE INSERT ON users FOR EACH ROW EXECUTE FUNCTION note()`,
	} {
		if _, err := pg.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	_, err := store.MigrateToPostgres(ctx, path, target.DSN, testdb.Key, false)
	if err == nil || !strings.Contains(err.Error(), "isolation: read committed") {
		t.Fatalf("the copy ran as %v, want read committed", err)
	}
}

// What the holder of the start lock runs is READ COMMITTED too: it can wait for tables that
// servers still running have locked.
func TestStartWritesReadCommitted(t *testing.T) {
	needPostgres(t)
	ctx := context.Background()
	cfg := testdb.Config(t)
	cfg.Tenancy, cfg.StaffOrg, cfg.MaxOpenConns = drive.TenancyMulti, "6f1c1f5e-1f0a-4c55-9d0e-3a4b5c6d7e8f", 20
	open := func() error {
		st, err := store.Open(ctx, cfg, testdb.Key)
		if err != nil {
			return err
		}
		return st.Close()
	}
	if err := open(); err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg)
	// A row trigger runs for INSERT ... ON CONFLICT DO NOTHING even when the row exists.
	for _, q := range []string{
		`CREATE FUNCTION note() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF current_setting('transaction_isolation')<>'read committed' THEN RAISE EXCEPTION '% written %', TG_TABLE_NAME, current_setting('transaction_isolation'); END IF; RETURN NEW; END$$`,
		`CREATE TRIGGER note BEFORE INSERT ON server_settings FOR EACH ROW EXECUTE FUNCTION note()`,
		`CREATE TRIGGER note BEFORE INSERT ON drive_orgs FOR EACH ROW EXECUTE FUNCTION note()`,
		`CREATE TRIGGER note BEFORE INSERT ON drive_org_keys FOR EACH ROW EXECUTE FUNCTION note()`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	if err := open(); err != nil {
		t.Error(err)
	}
}
