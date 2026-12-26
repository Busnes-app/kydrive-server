package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	_ "modernc.org/sqlite"
)

// Open initializes and returns the configured database store backend. key is the
// deployment key (Security.EncryptionKey); the SQLite drive store refuses to open without it.
func Open(ctx context.Context, cfg config.DatabaseConfig, key []byte) (Store, error) {
	return open(ctx, cfg, key, "")
}

// OpenAlone is Open for a command that works on a restored database: it keeps the mark of a fence
// (drive.ForgetFenceMark), and on PostgreSQL it returns ErrFenceSessions, before it changes the schema,
// while anybody but the sessions named app is connected.
func OpenAlone(ctx context.Context, cfg config.DatabaseConfig, key []byte, app string) (Store, error) {
	return open(ctx, cfg, key, app)
}

func open(ctx context.Context, cfg config.DatabaseConfig, key []byte, alone string) (Store, error) {
	driver := strings.ToLower(cfg.Driver)
	switch driver {
	case "sqlite", "sqlite3", "":
		return openSQLite(ctx, cfg, key, alone)
	case "postgres", "postgresql", "pgx":
		return openPostgres(ctx, cfg, key, alone)
	default:
		return nil, fmt.Errorf("unsupported database driver: %q (supported: sqlite, postgres)", cfg.Driver)
	}
}

func openSQLite(ctx context.Context, cfg config.DatabaseConfig, key []byte, alone string) (Store, error) {
	dsn := cfg.DSN
	filePath := dsn
	if idx := strings.Index(dsn, "?"); idx != -1 {
		filePath = dsn[:idx]
	}

	dir := filepath.Dir(filePath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create sqlite directory %s: %w", dir, err)
		}
	}

	delim := "?"
	if strings.Contains(dsn, "?") {
		delim = "&"
	}
	dsn += delim + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=synchronous(FULL)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("failed to ping sqlite database: %w", err), db.Close())
	}

	if _, err := db.ExecContext(ctx, "PRAGMA synchronous=FULL"); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if alone == "" {
		if err := drive.ForgetFenceMark(ctx, db); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	return newSQLStore(ctx, db, "sqlite", key, drive.Tenancy{Mode: cmp.Or(cfg.Tenancy, drive.TenancySingle), StaffOrg: cfg.StaffOrg, Cells: cfg.Cells, PeopleFolders: cfg.PeopleFolders})
}

// startLock is the PostgreSQL advisory lock a starting process holds while it opens the schema.
const startLock = 0x6b7964737472

// lockStart waits for startLock and takes it for conn's session. The wait runs READ COMMITTED:
// even a single waiting statement is otherwise a serializable transaction (qmark's default), and
// PostgreSQL keeps the predicate locks of all that finish meanwhile until it ends. With that
// table full, other writers fail on each attempt. A session lock outlives the commit.
func lockStart(ctx context.Context, conn *sql.Conn) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_lock(?)`, startLock); err != nil {
		return err
	}
	return tx.Commit()
}

func openPostgres(ctx context.Context, cfg config.DatabaseConfig, key []byte, alone string) (Store, error) {
	maxOpen, maxIdle, maxLifetime := cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetime
	db, err := qmark.Open(cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("failed to open postgres database: %w", err)
	}

	if maxOpen <= 0 {
		maxOpen = 25
	}
	if maxIdle <= 0 {
		maxIdle = 5
	}
	if maxLifetime <= 0 {
		maxLifetime = 15 * time.Minute
	}

	// One connection more than one: the start lock below holds one while the store opens.
	// Replica locks hold sessions of their own pool (locks, below), never this one; in multi
	// mode they come out of KY_DB_MAX_OPEN_CONNS, so a replica never opens more than that.
	const minOpen = 2
	requests := max(maxOpen, minOpen)
	if cfg.Tenancy == drive.TenancyMulti {
		if maxOpen < minOpen+replicaLockSessions {
			return nil, errors.Join(fmt.Errorf("KY_DB_MAX_OPEN_CONNS is %d; multi-tenant mode needs at least %d: %d for requests and %d for replica locks", maxOpen, minOpen+replicaLockSessions, minOpen, replicaLockSessions), db.Close())
		}
		requests = maxOpen - replicaLockSessions
	}
	db.SetMaxOpenConns(requests)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(maxLifetime)

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("failed to ping postgres database: %w", err), db.Close())
	}
	// One process at a time migrates and opens the schema: another start waits here, on its
	// own connection, then finds everything done.
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	defer conn.Close()
	if err = lockStart(ctx, conn); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(?)`, startLock)
	if alone != "" {
		if err := onlySessions(ctx, conn, alone); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	} else if err := drive.ForgetFenceMark(ctx, db); err != nil {
		return nil, errors.Join(err, db.Close())
	}

	st, err := newSQLStore(ctx, db, "postgres", key, drive.Tenancy{Mode: cmp.Or(cfg.Tenancy, drive.TenancySingle), StaffOrg: cfg.StaffOrg, Cells: cfg.Cells, PeopleFolders: cfg.PeopleFolders})
	if err != nil {
		return nil, err
	}
	if st.drive.Multi() {
		// The elected replica holds its locks for as long as it leads. On a pool of their own
		// they never take a connection requests wait for, and requests never take theirs: one
		// session per lock name (replicaLockNames), within KY_DB_MAX_OPEN_CONNS.
		if st.locks, err = qmark.Open(cfg.DSN); err != nil {
			return nil, errors.Join(fmt.Errorf("failed to open postgres lock pool: %w", err), db.Close())
		}
		st.locks.SetMaxOpenConns(replicaLockSessions)
		st.locks.SetMaxIdleConns(0) // WithReplicaLock discards every session it used
	}
	return st, nil
}
