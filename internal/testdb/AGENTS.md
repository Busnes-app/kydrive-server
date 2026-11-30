# TestDB

## Purpose
Supplies isolated test databases for both supported backends.

## Ownership
Owns test-only database provisioning and teardown. Never imported by production code.

## Local Contracts
- `Config(t)` starts empty. Use it for fresh startup, migration and custom-key tests.
- `Migrated(t)` and package-scope `NewTemplate(tenancy)` fixtures copy a fully migrated SQLite database into each test's temp directory. Open the copy with `Key`, the fixed fixture deployment key.
- With `KY_TEST_POSTGRES_DSN` set, all fixtures return a fresh PostgreSQL schema, dropped on cleanup and migrated by the caller.
- `Open(t, cfg)` opens that database directly for tests that read or write rows (SQLite with foreign keys on, PostgreSQL through `qmark`), closed on cleanup.
- `Postgres()` reports the PostgreSQL run. `SQLiteOnly(t, why)` skips a test on it; `why` names what only SQLite has (an older schema to upgrade, `EXPLAIN QUERY PLAN`, backups until R3).
- Test files must obtain database config here, never by hardcoding a driver, so CI can switch backends.

## Verification
- `go test ./...` (SQLite)
- `KY_TEST_POSTGRES_DSN=... go test -count=1 ./...` (PostgreSQL; CI's `postgres` job)

## Child DOX Index
None.
