#!/usr/bin/env bash
set -euo pipefail

samples() {
  local side=$1 scenario=$2 arrival i
  local waves=("$3" "$4" "$5" "$3")
  if [[ ${rounds:-4} == 8 ]]; then waves+=("${waves[@]}"); fi
  local arrivals=("$scenario")
  if [[ $scenario == pr || $scenario == calibration ]]; then arrivals=(mixed fixed); fi
  for arrival in "${arrivals[@]}"; do
    for i in "${!waves[@]}"; do
      local wave=${waves[i]} late=10
      if [[ $arrival == mixed && $side == base ]]; then late=${base_late[i]:-10}; fi
      if [[ $arrival == mixed && $side == head ]]; then late=${head_late[i]:-10}; fi
      if [[ $side == head && $arrival == fixed ]]; then wave=${fixed_wave:-$wave}; fi
      printf '{"arrival":"%s","round":%d,"side":"%s","offset_ms":500,"late_ack_ms":1,"accepted_per_second":10,"peak_rss_kib":400,"diagnostics":null,"metrics":{"completed":110,"drain":10,"enrollment_p95":1,"enrollment_p99":2,"first":1,"late_completed":%s,"late_first":1,"late_last":10,"publish_ack":1,"wave":%s}}\n' \
        "$arrival" "$((i+1))" "$side" "$late" "$wave"
    done
  done
}

compare() {
  local scenario=${5:-mixed}
  jq -L scripts/perf -cne --slurpfile base <(samples base "$scenario" 10 20 100) \
    --slurpfile head <(samples head "$scenario" "$2" "$3" "$4" | sed "${mutation:-}") \
    --arg base_sha base --arg head_sha "$1" --arg scenario "$scenario" --argjson rounds "${rounds:-4}" -f scripts/perf/compare.jq
}

expect_status() {
  local expected=$1 status=0
  shift
  output=$(compare "$@" 2>&1) || status=$?
  if ((status != expected)); then
    echo "Expected $expected, got $status: $output" >&2
    exit 1
  fi
}

compare head 10 20 100 | grep '"metric":"wave".*"result":"pass"'
compare base 11 21 101 | grep '"metric":"wave".*"result":"calibration"'
expect_status 5 head 11 20 101
grep -q '"result":"inconclusive"' <<<"$output"
if output=$(compare head 11 21 101 2>&1); then exit 1; fi
grep -q '"result":"slower in every pair"' <<<"$output"
compare head 11 21 101 pr | grep '"metric":"wave".*"result":"review"'
expect_status 42 head 20 30 95 pr
grep -q '"result":"inconclusive"' <<<"$output"
expect_status 5 head 20 30 110 pr
grep -q '"result":"slower in every pair"' <<<"$output"
expect_status 5 head 20 null 110 pr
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

fixed_wave=120 expect_status 5 head 20 30 95 pr
grep -q '"arrival":"mixed","metric":"wave".*"result":"inconclusive"' <<<"$output"
grep -q '"arrival":"fixed","metric":"wave".*"result":"slower in every pair"' <<<"$output"

replay_127() {
  local base_late=(1621 1809 1920 2143 4860 4349 2878 3556)
  local head_late=(1829 2228 2097 1791 3197 2398 4536 4822)
  local rounds=4
  expect_status 42 head 10 20 100 pr
  rounds=8
  expect_status 5 head 10 20 100 pr
  jq -Rne '[inputs | fromjson? | objects] | length == 20 and
    any(.[]; .arrival == "mixed" and .metric == "late_completed" and .result == "blocked" and
      .base_ms == 2510.5 and .gate_base_ms == 1864.5 and .median_change_ms == 192.5 and
      .paired_ms == [208,419,177,-352,-1663,-1951,1658,1266])' <<<"$output" >/dev/null
  compare base 10 20 100 calibration | jq -se 'length == 21 and all(.[:-1][]; .result == "calibration")' >/dev/null
  head_late=("${head_late[@]:0:4}" "${base_late[@]:4}")
  compare head 10 20 100 pr | jq -se 'length == 21 and last == true and
    all(.[:-1][]; (.paired_ms | length) == 8 and .result == "pass")' >/dev/null
  base_late=(100 100 100 100 20 20 20 20)
  head_late=(110 110 110 90 26 26 26 26)
  expect_status 5 head 10 20 100 pr
  grep -q '"base_ms":60,"gate_base_ms":60,.*"median_change_ms":6,"result":"blocked"' <<<"$output"
  mutation='s/"round":8/"round":5/' expect_status 5 head 10 20 100 pr
  grep -q 'Unpaired results' <<<"$output"
}
replay_127

for mutation in '1d' 's/"fixed"/"mixed"/' 's/"round":2/"round":1/' 's/"first":1,//' \
  's/"first":1/"first":-1/' 's/"diagnostics":null/"diagnostics":{}/' 's/"offset_ms":500/"offset_ms":499/' \
  's/"offset_ms":500/"offset_ms":null/' 's/"accepted_per_second":10/"accepted_per_second":0/'; do
  expect_status 5 head 20 30 95 pr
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
