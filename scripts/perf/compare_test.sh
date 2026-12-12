#!/usr/bin/env bash
set -euo pipefail

compare() {
  jq -cne --slurpfile base <(printf '{"wave":%s}\n' 10 20 100) \
    --slurpfile head <(printf '{"wave":%s}\n' "$2" "$3" "$4") \
    --arg base_sha base --arg head_sha "$1" --argjson rounds 3 -f scripts/perf/compare.jq
}

compare head 10 20 100 | grep -q '"result":"pass"'
compare base 11 21 101 | grep -q '"result":"calibration"'
if output=$(compare head 11 12 101 2>&1); then exit 1; fi
grep -q '"result":"inconclusive"' <<<"$output"
if output=$(compare head 11 21 101 2>&1); then exit 1; fi
grep -q '"result":"slower in every pair"' <<<"$output"
