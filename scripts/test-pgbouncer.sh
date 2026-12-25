#!/usr/bin/env bash
# The PostgreSQL tests that a connection pool can break, through a real PgBouncer set up as in front of
# a hosted server: fence-restored-database, the sessions' settings, and everything where two
# things happen at once. Usage: scripts/test-pgbouncer.sh. Needs Go and Docker; the container is removed.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export CGO_ENABLED=0 GOOS=linux GOARCH
GOARCH=$(docker version -f '{{.Server.Arch}}')
for p in cmd/server internal/qmark internal/store internal/drive; do
  go test -c -o "$work/$(basename "$p").test" "./$p"
done
chmod 755 "$work" # the container's postgres user reads it
cat > "$work/pgbouncer.ini" <<'INI'
[databases]
* = host=127.0.0.1 port=5432 user=postgres
[pgbouncer]
listen_addr = 127.0.0.1
listen_port = 6432
unix_socket_dir =
auth_type = any
pool_mode = session
server_reset_query = DISCARD ALL
server_idle_timeout = 60
server_lifetime = 300
default_pool_size = 200
max_client_conn = 1000
ignore_startup_parameters = extra_float_digits,options,idle_in_transaction_session_timeout,statement_timeout,lock_timeout
; search_path is how each test gets a schema of its own; a server sends none.
track_extra_parameters = IntervalStyle,default_transaction_isolation,search_path
log_connections = 0
log_disconnections = 0
INI
cat > "$work/run.sh" <<'RUN'
set -eu
cd /tmp
initdb -A trust -D d >/dev/null
pg_ctl -D d -w -l l -o "-c max_connections=300 -c max_pred_locks_per_transaction=256 -c max_locks_per_transaction=128" start >/dev/null
# ran TEST-BINARY PATTERN: runs it, and fails if nothing ran (a skipped test is no pass). The test left
# out reads the source tree, which isn't here.
ran() {
  "/t/$1.test" -test.v -test.timeout 10m -test.run "$2" -test.skip '^TestLogLinesNameErrors$' >out 2>&1 || { grep -v "^=== " out; exit 1; }
  grep -E "^--- (PASS|SKIP)" out
  grep -q "^--- PASS" out
}
export KY_TEST_POSTGRES_DSN="postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable"
ran server '^TestFenceThroughPgBouncer$' # starts a PgBouncer of its own
pgbouncer -q /t/pgbouncer.ini 2>bouncer & sleep 1
export KY_TEST_POSTGRES_DSN="postgres://postgres@127.0.0.1:6432/postgres?sslmode=disable" KY_TEST_POOLED=1
trap 'grep -E "WARNING|ERROR" bouncer | sort | uniq -c | tail -20' EXIT
ran qmark .
atonce='Concurren|Race|AtOnce|During|Overlap|Serializable|Together|WaitOut|ReplicaLock|StartLock'
ran server "$atonce"
ran store "$atonce"
ran drive "$atonce"
RUN
image=$(sed -n 's/^ *image: \(.*library\/postgres:.*\)$/\1/p' .github/workflows/ci.yml | head -1)
docker run --rm -v "$work:/t:ro" --entrypoint sh "$image" -euc '
apk add -q pgbouncer; pgbouncer --version | head -1
exec su postgres -c "sh /t/run.sh"'
