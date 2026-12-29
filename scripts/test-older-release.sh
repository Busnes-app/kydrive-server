#!/usr/bin/env bash
# Runs a real older release beside this one on one PostgreSQL database (TestRealOlderRelease).
# Usage: KY_TEST_POSTGRES_DSN=postgres://… scripts/test-older-release.sh COMMIT
# COMMIT is the release that is live, one from before drive schema 67. Needs Go and its commit in this clone.
set -euo pipefail
cd "$(dirname "$0")/.."
: "${KY_TEST_POSTGRES_DSN:?names the PostgreSQL server to test on}"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git archive "${1:?names the older commit}" | tar -x -C "$work"
mkdir "$work/cmd/older-release"
cp internal/drive/testdata/older-release/main.go "$work/cmd/older-release/"
(cd "$work" && go build -o "$work/older-release.bin" ./cmd/older-release)
KYDRIVE_OLDER_RELEASE="$work/older-release.bin" go test -count=1 -v -run '^TestRealOlderRelease$' ./internal/drive | tee "$work/out"
grep -q '^--- PASS: TestRealOlderRelease ' "$work/out" # a skipped test is no pass
