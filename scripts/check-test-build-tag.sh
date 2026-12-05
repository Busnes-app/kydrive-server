#!/usr/bin/env bash
# The suite end-to-end build tag (kye2e) and the private hosted build tag (kyhosted) open
# multi-tenant startup, so they may appear only in the gate files, docs and these checks, and
# no release path may pass build tags at all
# (KyCalendar docs/superpowers/specs/2026-11-24-multi-tenant-e2e-design.md, Mechanism).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
tag=kye2e
fail=0

stray=$(git grep -l -i -e "$tag" -e kyhosted -- . \
  ':!internal/config/gate_release.go' ':!internal/config/gate_kye2e.go' ':!internal/config/gate_hosted.go' \
  ':!internal/config/gate_release_test.go' ':!internal/config/gate_kye2e_test.go' ':!internal/config/gate_hosted_test.go' \
  ':!*.md' ':!scripts/check-test-build-tag.sh' ':!scripts/check-release-image.sh' || true)
if [ -n "$stray" ]; then
  echo "::error::the $tag or kyhosted build tag appears outside the gate files:" >&2
  echo "$stray" >&2
  fail=1
fi

# A -tags (or GOFLAGS) in a release path would let a release build pass the tag without editing
# a gate file. git describe --tags is the only other use of the word there.
mapfile -t release < <(git ls-files -- Makefile '*Makefile' 'Dockerfile*' '*/Dockerfile*' 'docker-compose*.yml' \
  .github/workflows/ci.yml .github/workflows/release-image.yml .github/workflows/dependency-release.yml)
if found=$(grep -n -H -E -- '(^|[^[:alnum:]_])-{1,2}tags([=[:space:]"]|$)|GOFLAGS' "${release[@]}" | grep -v 'git describe'); then
  echo "::error::a release path passes build tags:" >&2
  echo "$found" >&2
  fail=1
fi

# The three gate files exist and say what they must.
gate() { # file build-line multiTenantBuild vaultBrowserBuild hostedBuild
  { grep -qx "//go:build $2" "$1" && grep -qx "const multiTenantBuild = $3" "$1" &&
    grep -qx "const vaultBrowserBuild = $4" "$1" && grep -qx "const hostedBuild = $5" "$1"; } ||
    { echo "::error::$1 must be //go:build $2 with multiTenantBuild = $3, vaultBrowserBuild = $4, hostedBuild = $5" >&2; fail=1; }
}
gate internal/config/gate_release.go '!kye2e && !kyhosted' false false false
gate internal/config/gate_kye2e.go 'kye2e && !kyhosted' true true false
gate internal/config/gate_hosted.go 'kyhosted && !kye2e' true false true

# Every package whose tests depend on the build runs below in the test build.
for d in $(git grep -l -e multiTenantBuild -e taggedBuild -e hostedBuild -- '*_test.go' | xargs -r -n1 dirname | sort -u); do
  case "$d" in internal/config) ;;
  *) echo "::error::$d has tests that depend on the build; add it to the tagged run below" >&2; fail=1 ;;
  esac
done
[ "$fail" -eq 0 ] || exit 1

# The packages whose tests depend on the build, complete, in the test build: each such test
# asserts the release refusal in a release build and the tagged behaviour here (the untagged
# CI legs run the release side).
pkgs=(./internal/config/)
go vet -tags "$tag" "${pkgs[@]}"
go test -count=1 -tags "$tag" "${pkgs[@]}"

# The hosted build runs only multi, only with its own issuers and commands. The rest of the
# package's tests set up single mode, which this build refuses, so only its own run.
go vet -tags kyhosted "${pkgs[@]}" ./cmd/...
go test -count=1 -tags kyhosted -run '^TestHostedBuild' "${pkgs[@]}"

# Both tags together do not compile.
if out=$(go build -tags "$tag",kyhosted ./internal/config/ 2>&1); then
  echo "::error::$tag and kyhosted together compiled; they must not" >&2; exit 1
fi
grep -q 'undefined: multiTenantBuild' <<<"$out" ||
  { echo "::error::$tag,kyhosted failed for another reason:" >&2; echo "$out" >&2; exit 1; }
