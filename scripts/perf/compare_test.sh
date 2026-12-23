#!/usr/bin/env bash
set -euo pipefail

compare() {
  jq -cne --slurpfile base <(printf '{"wave":%s}\n' 10 20 100 10) \
    --slurpfile head <(printf '{"wave":%s}\n' "$2" "$3" "$4" "$2") \
    --arg base_sha base --arg head_sha "$1" --arg scenario "${5:-mixed}" --argjson rounds 4 -f scripts/perf/compare.jq
}

compare head 10 20 100 | grep -q '"result":"pass"'
compare base 11 21 101 | grep -q '"result":"calibration"'
if output=$(compare head 11 20 101 2>&1); then exit 1; fi
grep -q '"result":"inconclusive"' <<<"$output"
if output=$(compare head 11 21 101 2>&1); then exit 1; fi
grep -q '"result":"slower in every pair"' <<<"$output"
compare head 11 21 101 pr | grep -q '"result":"review"'
if output=$(compare head 20 30 95 pr 2>&1); then exit 1; fi
grep -q '"result":"inconclusive"' <<<"$output"
if output=$(compare head 20 30 110 pr 2>&1); then exit 1; fi
grep -q '"result":"slower in every pair"' <<<"$output"
if output=$(compare head 20 null 110 pr 2>&1); then exit 1; fi
grep -q 'invalid latency' <<<"$output"
if output=$(compare base 10 20 100 pr 2>&1); then exit 1; fi
grep -q 'distinct commits' <<<"$output"
if output=$(compare head 10 1e999 100 pr 2>&1); then exit 1; fi
grep -q 'invalid latency' <<<"$output"
if output=$(compare head 15 25 105 pr 2>&1); then exit 1; fi
grep -q '"result":"slower in every pair"' <<<"$output"

if output=$(SCENARIO=pr ROUNDS=3 bash scripts/perf/run.sh HEAD HEAD 2>&1); then exit 1; fi
grep -q 'even number of pairs' <<<"$output"
