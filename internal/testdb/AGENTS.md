# TestDB

## Purpose
Supplies isolated test databases for both supported backends.

## Ownership
Owns test-only database provisioning and teardown. Never imported by production code.

## Local Contracts
- `Config(t)` starts empty. Use it for fresh startup, migration and custom-key tests.
- `migrated.Single(t)` and package-scope `migrated.New(tenancy)` fixtures copy a fully migrated SQLite database into each test's temp directory. Open the copy with `testdb.Key`, the fixed fixture deployment key.
- With `KY_TEST_POSTGRES_DSN` set, all fixtures return a fresh PostgreSQL schema, dropped on cleanup and migrated by the caller.
- `Open(t, cfg)` opens that database directly for tests that read or write rows (SQLite with foreign keys on, PostgreSQL through `qmark`), closed on cleanup.
- `Through(t, dsn)` reroutes a PostgreSQL URL through a `Link`, a TCP forwarder that, while `Hold` is set, accepts new connections and never answers them (a saturated router), for connect-timeout tests.
- `Postgres()` reports the PostgreSQL run. `SQLiteOnly(t, why)` skips a test on it; `why` names what only SQLite has (an older schema to upgrade, `EXPLAIN QUERY PLAN`, backups until R3).
- Test files must obtain database config here, never by hardcoding a driver, so CI can switch backends.

## Verification
- `go test ./...` (SQLite)
- `KY_TEST_POSTGRES_DSN=... go test -count=1 ./...` (PostgreSQL; CI's `postgres` job)
- That server needs `max_locks_per_transaction=1024`, `max_pred_locks_per_transaction=1024` and `max_pred_locks_per_relation=32` (the default's 32), as CI's sets them: the tests share both lock tables, and with the defaults a parallel run can end in `out of shared memory` (SQLSTATE 53200).

## Child DOX Index
- `migrated/` — SQLite fixture templates. Keep it separate so migration tests can import `testdb` without importing their own package.
