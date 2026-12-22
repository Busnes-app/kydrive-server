#!/usr/bin/env bash
# Runs one shard of internal/api's tests: scripts/test-api-shard.sh SHARD SHARDS [go test flags].
# Top-level tests are listed from the test binary, sorted and dealt round-robin, so a new test
# lands in a shard by itself. Before running, every shard's -run pattern is resolved by the same
# binary; together they must select each listed test exactly once.
set -euo pipefail
cd "$(dirname "$0")/.."

shard=${1:?shard number} shards=${2:?shard count}
shift 2
if ! [[ $shard =~ ^[1-9][0-9]*$ && $shards =~ ^[1-9][0-9]*$ ]] || ((shard > shards)); then
  echo "no shard $shard of $shards" >&2
  exit 1
fi

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export LC_ALL=C

go test -race -c -o "$tmp/api.test" ./internal/api
names() { "$tmp/api.test" -test.list "$1" >"$tmp/out" && awk '/^(Test|Example|Fuzz)/' "$tmp/out"; }
pattern() { awk -v s="$1" -v n="$shards" 'NR % n == s % n' "$tmp/all" | paste -sd'|' - | sed 's/.*/^(&)$/'; }

names . >"$tmp/list"
sort "$tmp/list" >"$tmp/all"
test -s "$tmp/all"
for ((s = 1; s <= shards; s++)); do
  names "$(pattern "$s")" >"$tmp/shard-$s"
  echo "shard $s: $(wc -l <"$tmp/shard-$s") of $(wc -l <"$tmp/all") tests"
  test -s "$tmp/shard-$s"
done
sort "$tmp"/shard-* >"$tmp/sum"
diff "$tmp/all" "$tmp/sum" || {
  echo "the shards do not add up to the full test list (<: full list, >: shards)" >&2
  exit 1
}

go test -race -count=1 "$@" -run "$(pattern "$shard")" ./internal/api
