#!/usr/bin/env bash
# Run the CryptPad cost matrix (docs/superpowers/specs/2026-11-29-cryptpad-cost-measurements.md).
# Usage: scripts/measure-cryptpad.sh [--dry-run] /absolute/prepared-proof /absolute/results [reps] [run...]
# A run is PROFILE[@EXPORT_MINUTES[:SECONDS]][+spread], e.g. docx-5@2:660 or docx-20+spread.
# +spread lifts the per-IP relay-check limit inside the harness only. Default: the full matrix.
# Needs Docker, Chrome, Node 22+, web/node_modules and the built web UI (see VAULT-INTEGRATION.md).
# KYDRIVE_CRYPTPAD_WRAP prefixes the build and each run, e.g. a job-slot command.
set -euo pipefail
dry=0
if [[ ${1:-} == --dry-run ]]; then dry=1; shift; fi
if [[ $# -lt 2 || $1 != /* || $2 != /* ]]; then
  sed -n '2,6p' "$0" >&2
  exit 2
fi
proof=$1 results=$2 reps=${3:-3}
shift $(( $# < 3 ? $# : 3 ))
runs=("$@")
if [[ ${#runs[@]} == 0 ]]; then
  runs=(docx-1 docx-5 docx-20 docx-20+spread docx-10x2 docx-10x2+spread docx-20x1+spread xlsx-5 pptx-5
    docx-5@1:660 docx-5@2:660 docx-5@5:660)
fi
root=$(cd -- "$(dirname -- "$0")/.." && pwd)
read -ra wrap <<< "${KYDRIVE_CRYPTPAD_WRAP:-}"
users() { node "$root/scripts/measure-cryptpad.mjs" --accounts "$1"; }

if (( dry )); then
  node "$root/scripts/measure-cryptpad.mjs" --dry-run
  for run in "${runs[@]}"; do
    profile=${run%%[@+]*}
    printf 'would run %s x%s with %s linked accounts\n' "$run" "$reps" "$(users "$profile")"
  done
  exit 0
fi

mkdir -p -- "$results"
failed=0
binary=$results/api.test
(cd "$root" && "${wrap[@]}" go test -c -o "$binary" ./internal/api)
for rep in $(seq 1 "$reps"); do
  for run in "${runs[@]}"; do
    limit=product spec=$run
    if [[ $spec == *+spread ]]; then limit=spread spec=${spec%+spread}; fi
    profile=${spec%%@*} rest=${spec#*@}
    minutes=0 seconds=180
    if [[ $spec == *@* ]]; then
      minutes=${rest%%:*}
      if [[ $rest == *:* ]]; then seconds=${rest#*:}; fi
    fi
    out=$results/$profile-e$minutes-s$seconds-$limit-r$rep.json
    [[ -s $out ]] && continue
    (cd "$root/internal/api" &&
      KYDRIVE_CRYPTPAD_MEASURE=$out KYDRIVE_CRYPTPAD_INTEGRATION_FIXTURE=$proof \
      KYDRIVE_CRYPTPAD_PROFILE=$profile KYDRIVE_CRYPTPAD_EXPORT_MINUTES=$minutes KYDRIVE_CRYPTPAD_SECONDS=$seconds \
      KYDRIVE_CRYPTPAD_USERS=$(users "$profile") KYDRIVE_CRYPTPAD_RELAY_LIMIT=$limit \
      "${wrap[@]}" "$binary" -test.run '^TestVaultCryptPadMeasure$' -test.count=1 -test.v -test.timeout=40m) \
      > "${out%.json}.log" 2>&1 || { printf 'run %s failed; see %s\n' "$run" "${out%.json}.log" >&2; failed=$((failed + 1)); }
  done
done
shopt -s nullglob
files=("$results"/*.json)
if (( ${#files[@]} )); then node "$root/scripts/measure-cryptpad.mjs" --summarize "${files[@]}"; fi
# Keep going past a failed run, but report an incomplete matrix.
if (( failed )); then printf '%s run(s) failed\n' "$failed" >&2; exit 1; fi
