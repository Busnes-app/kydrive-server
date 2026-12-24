#!/usr/bin/env bash
# kydrive-server fence-restored-database through a real PgBouncer in session mode, as on a hosted
# cell. Usage: scripts/test-fence-pgbouncer.sh. Needs Go and Docker; the container is removed.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go test -c -o "$work/server.test" ./cmd/server
chmod 755 "$work" # the container's postgres user reads it
image=$(sed -n 's/^ *image: \(.*library\/postgres:.*\)$/\1/p' .github/workflows/ci.yml | head -1)
docker run --rm -i -v "$work:/t:ro" --entrypoint sh "$image" -euc '
apk add -q pgbouncer; pgbouncer --version | head -1
su postgres -c "initdb -A trust -D /tmp/d >/dev/null && pg_ctl -D /tmp/d -w -l /tmp/l start >/dev/null"
cd /tmp
su postgres -c "KY_TEST_POSTGRES_DSN=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable \
  /t/server.test -test.v -test.run \"^TestFenceThroughPgBouncer\$\"" | tee /tmp/out
grep -q "^--- PASS: TestFenceThroughPgBouncer" /tmp/out' # a skipped test is no pass
