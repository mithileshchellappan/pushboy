#!/usr/bin/env bash
set -euo pipefail

samples() {
  local side=$1 scenario=$2 arrival i
  local waves=("$3" "$4" "$5" "$3")
  local arrivals=("$scenario")
  if [[ $scenario == pr || $scenario == calibration ]]; then arrivals=(mixed fixed); fi
  for arrival in "${arrivals[@]}"; do
    for i in "${!waves[@]}"; do
      local wave=${waves[i]}
      if [[ $side == head && $arrival == fixed ]]; then wave=${fixed_wave:-$wave}; fi
      printf '{"arrival":"%s","round":%d,"side":"%s","offset_ms":500,"late_ack_ms":1,"accepted_per_second":10,"peak_rss_kib":400,"diagnostics":null,"metrics":{"completed":110,"drain":10,"enrollment_p95":1,"enrollment_p99":2,"first":1,"late_completed":10,"late_first":1,"late_last":10,"publish_ack":1,"wave":%s}}\n' \
        "$arrival" "$((i+1))" "$side" "$wave"
    done
  done
}

compare() {
  local scenario=${5:-mixed}
  jq -L scripts/perf -cne --slurpfile base <(samples base "$scenario" 10 20 100) \
    --slurpfile head <(samples head "$scenario" "$2" "$3" "$4" | sed "${mutation:-}") \
    --arg base_sha base --arg head_sha "$1" --arg scenario "$scenario" --argjson rounds "${rounds:-4}" -f scripts/perf/compare.jq
}

compare head 10 20 100 | grep '"metric":"wave".*"result":"pass"'
compare base 11 21 101 | grep '"metric":"wave".*"result":"calibration"'
if output=$(compare head 11 20 101 2>&1); then exit 1; fi
grep -q '"result":"inconclusive"' <<<"$output"
if output=$(compare head 11 21 101 2>&1); then exit 1; fi
grep -q '"result":"slower in every pair"' <<<"$output"
compare head 11 21 101 pr | grep '"metric":"wave".*"result":"review"'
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

for scenario in mixed solo full fixed; do
  compare head 10 20 100 "$scenario" | jq -se 'length == 11 and last == true' >/dev/null
done
compare head 10 20 100 pr | jq -se 'length == 21 and last == true and
  all(.[:-1][]; (.paired_ms | length) == 4) and
  all(.[:-1][] | select(.metric == "wave"); .base_ms == 15 and .candidate_ms == 15)' >/dev/null
if output=$(fixed_wave=120 compare head 10 20 100 pr 2>&1); then exit 1; fi
grep -q '"arrival":"fixed","metric":"wave".*"result":"slower in every pair"' <<<"$output"
if output=$(fixed_wave=1 compare head 20 30 110 pr 2>&1); then exit 1; fi
grep -q '"arrival":"mixed","metric":"wave".*"result":"slower in every pair"' <<<"$output"
grep -q '"arrival":"fixed","metric":"wave".*"result":"pass"' <<<"$output"

for mutation in '1d' 's/"fixed"/"mixed"/' 's/"round":2/"round":1/' 's/"first":1,//' \
  's/"first":1/"first":-1/' 's/"diagnostics":null/"diagnostics":{}/' 's/"offset_ms":500/"offset_ms":499/' \
  's/"offset_ms":500/"offset_ms":null/' 's/"accepted_per_second":10/"accepted_per_second":0/'; do
  if compare head 10 20 100 pr >/dev/null 2>&1; then echo "Accepted malformed sample: $mutation"; exit 1; fi
done
unset mutation

if output=$(SCENARIO=pr ROUNDS=3 bash scripts/perf/run.sh HEAD HEAD 2>&1); then exit 1; fi
grep -q 'even number of pairs' <<<"$output"

compare base 20 30 110 calibration | jq -se 'length == 21 and all(.[:-1][]; .result == "calibration")' >/dev/null
if output=$(compare head 10 20 100 calibration 2>&1); then exit 1; fi
grep -q 'same commit' <<<"$output"
if output=$(rounds=3 compare base 10 20 100 calibration 2>&1); then exit 1; fi
grep -q 'balanced pairs' <<<"$output"
if output=$(SCENARIO=pr ROUNDS=4 bash scripts/perf/run.sh HEAD HEAD 2>&1); then exit 1; fi
grep -q 'distinct commits' <<<"$output"
if output=$(SCENARIO=calibration ROUNDS=3 bash scripts/perf/run.sh HEAD HEAD 2>&1); then exit 1; fi
grep -q 'even number of pairs' <<<"$output"

profile=$(samples head fixed 10 20 100 | jq -cs '.[0] | .round = 0 | .diagnostics = {
  allocated_bytes: 100, allocations: 5, planner_wait_ms: 1, scanner_wait_ms: 2,
  sender_wait_ms: 3, provider_http_ms: 4, pool_wait_ms: 0
}')
jq -L scripts/perf -e 'include "sample"; valid_sample(true) and (valid_sample(false) | not)' <<<"$profile" >/dev/null
for mutation in '.diagnostics = null' '.diagnostics.scanner_wait_ms = -1' 'del(.diagnostics.pool_wait_ms)' '.diagnostics.extra = 1' 'del(.metrics.wave)'; do
  if jq "$mutation" <<<"$profile" | jq -L scripts/perf -e 'include "sample"; valid_sample(true)' >/dev/null; then
    echo "Accepted invalid diagnostics: $mutation"
    exit 1
  fi
done
stats=$(jq -c .diagnostics <<<"$profile")
if output=$(mutation="s/\"diagnostics\":null/\"diagnostics\":$stats/" compare head 10 20 100 pr 2>&1); then exit 1; fi
grep -q 'instrumented' <<<"$output"

docker() {
  case "$*" in
    *' uname -m') echo x86_64 ;;
    info*) echo 4 ;;
    'run -d '*) echo 'Measuring' >&2; return 1 ;;
  esac
}
export -f docker
objects=$(mktemp -d)
trap 'rm -rf "$objects"' EXIT
GIT_ALTERNATE_OBJECT_DIRECTORIES=$(git rev-parse --path-format=absolute --git-path objects)
export GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_OBJECT_DIRECTORY=$objects

with_line() {
  local blob tree
  blob=$({ git show "HEAD:$1" 2>/dev/null || true; echo "$2"; } | git hash-object -w --stdin)
  GIT_INDEX_FILE=$objects/index git read-tree HEAD
  GIT_INDEX_FILE=$objects/index git update-index --add --cacheinfo "100644,$blob,$1"
  tree=$(GIT_INDEX_FILE=$objects/index git write-tree)
  git -c user.name=test -c user.email=test@localhost commit-tree -m "$1" "$tree"
}

expect_timings() {
  if output=$(SCENARIO=$1 ROUNDS=4 bash scripts/perf/run.sh HEAD "$2" 2>&1); then echo "No timings: $output"; exit 1; fi
  grep -q 'Measuring' <<<"$output"
}

output=$(SCENARIO=pr ROUNDS=4 bash scripts/perf/run.sh HEAD "$(with_line README.md text)")
[[ $output == *'same server'*$'\n'true ]] || exit 1
expect_timings calibration HEAD
expect_timings mixed "$(with_line README.md text)"
expect_timings pr "$(with_line cmd/pushboy/main.go 'func init() { println() }')"
for file in .env .gitattributes go.mod db/migrations/postgres/000001_init_schema.up.sql scripts/perf/seed.sql .github/workflows/performance.yml; do
  expect_timings pr "$(with_line "$file" '// text')"
done
