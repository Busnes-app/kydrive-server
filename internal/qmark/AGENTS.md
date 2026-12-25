# qmark

## Purpose
Opens PostgreSQL through pgx so SQL written with SQLite's `?` placeholders runs unchanged.

## Ownership
Owns the rewriting connector. Imports only pgx.

## Local Contracts
- `Open(dsn)` returns a `*sql.DB` whose every query has `?` and `?NNN` renumbered to `$n` before pgx sees it, with SQLite's rule for a bare `?` after a numbered one. Literals, quoted identifiers, comments and dollar-quoted bodies are left alone. Never mix `$n` and `?` in one query.
- A Go `bool` bound to an integer parameter is 1 or 0, as on SQLite; the shared schema keeps SQLite's INTEGER flag columns. A PostgreSQL `boolean` result still scans only into `bool`.
- `OpenReadOnly(dsn)` is `Open` for a command that only looks: every connection the handle makes, one after a lost one too, refuses to write (`TestReadOnlySessions`).
- `Is(db)` reports a handle from `Open`; the drive store reads its dialect from it.
- `Checkouts(db)` counts the units of work a handle from `Open` has started: each `BeginTx` and each statement outside a transaction, which is each time a caller takes a pool connection (statements on a pinned `db.Conn` count one each). One atomic add per statement; tests and measurements read it.
- Every connection attempt gives up after `ConnectTimeout` (5 s) unless the DSN or `PGCONNECT_TIMEOUT` sets a positive `connect_timeout`: `database/sql` dials for waiting callers in one background goroutine, so one dial a router accepts and never answers would otherwise hold every waiting slot until TCP gives up (`TestPoolDialIsBounded`, `TestDSNConnectTimeoutWins`).
- Every connection sets `default_transaction_isolation=serializable` with a `SET` after it connects, within `ConnectTimeout`, so main-store and drive writes keep the one-writer guarantee between them. Never send it, or any other setting, as a startup parameter: PgBouncer doesn't pass it on (`TestSessionsAreSerializable`). A pooler must be in session mode. Lower it per transaction only where a lock already gives that guarantee, or for a wait.
- A serializable transaction that stays open, even a single waiting statement and even in another database of the same server, makes PostgreSQL keep the records of every one finished after it began. Their table holds about ten times `max_connections`; once it is full, other writers can fail with 40001 on every attempt until the old one ends. So wait for session locks, and run anything long, READ COMMITTED (`lockStart` in `internal/store`, `lockRefreshPG` in `internal/drive`).
- `WithStatementLimit(ctx, d)` limits each statement run under `ctx`, 0 lifts it, and without one KyDrive sets none. The limit is the session's: the connection sets or resets it before a unit of work only when it differs from the one before (one more round trip), so jobs and requests share a pool (`TestStatementLimitFollowsTheContext`). PostgreSQL never applies it to a `COMMIT`, also not to one that waits for a standby. `TimedOut(err)` tells its error; `Retry` doesn't repeat it.
- `SQLState(err)` is a PostgreSQL error's code, or "" — safe in an error users see, as it carries no message text. An error that should be retried must keep `(SQLSTATE 40001)` or `(SQLSTATE 40P01)` in its text for `Retry` to see it.
- `LogText(err)` is an error for a log line or an audit row: a PostgreSQL error by its code alone, since its text can quote a value, also when it was flattened into another error's text; any other error as it is. Every `log.Print*` in `internal/` and `cmd/server` prints its errors through it, and so does every audit row (`LogAudit`, `auditBackup`, `AuditDetails` and what is put into `details`; `AuditDetails` also cleans the texts the recovery library made) (`TestLogLinesNameErrors` reads the source and finds a variable named `err` or `…Err`, or a call of `.Error()`); `log.Fatal*`, a failed start or operator command, is exempt.
- `Retry(ctx, f)` reruns `f`, one whole transaction, on a serialization failure or deadlock (up to `MaxAttempts` (250), random pause, cancellation-aware). Every drive and main-store transaction runs through it; `f` must only touch the database and reset, at its start, every outside variable it writes (`TestRerunClosuresResetWhatTheyWrite` in `internal/drive`). Once the attempts are used up it logs `[DATABASE] category=transaction_retries_exhausted sqlstate=… attempts=…` (fixed text for alerts, nothing from the error; `TestExhaustedRetriesAreLogged`) and returns the error, and `Interrupted(err)` gives its SQLSTATE ("" for any other error): nothing was kept, and the same work can succeed later. `RetryN` is the same with fewer runs, for a transaction too long to repeat that often (`migrate-postgres`). `RetryUntil` is for work nobody waits for: it pauses longer each time, up to a second, and goes on until a given time, so it outlasts a long transaction elsewhere (`TestRetryUntilOutlastsALongRefusal`).
- The connection reruns, through `Retry`, a statement it runs by `Exec` outside a transaction when that statement fails the same way: PostgreSQL rolled it back whole. It tracks whether it is inside a transaction (`BeginTx`, then the transaction's `Commit` or `Rollback`); inside one, the failure is returned, so the transaction's own `Retry` reruns it whole. `Query` is never rerun: its error can arrive while rows are read (`TestStatementsOutsideTransactionsRerun`).

## Verification
- `go test ./internal/qmark` (rebind cases; the rerun test needs `KY_TEST_POSTGRES_DSN`); the whole suite on PostgreSQL (CI's `postgres` job) covers the connector.

## Child DOX Index
None.
