#!/usr/bin/env bash
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
image=postgres:16-alpine
rounds=${ROUNDS:-4}
scenario=${SCENARIO:-mixed}
cpus=${CPUS:-1}
[[ $rounds =~ ^[1-9][0-9]*$ && $cpus =~ ^[1-9][0-9]*$ ]] || { echo "Use whole positive ROUNDS and CPUS" >&2; exit 1; }
[[ -z ${CPUSET:-} || $CPUSET =~ ^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$ ]] || { echo "Invalid CPUSET" >&2; exit 1; }
case "$scenario" in
  pr|calibration) arrivals=(mixed fixed) ;;
  mixed|fixed|solo|full) arrivals=("$scenario") ;;
  *) echo "Use pr, calibration, mixed, fixed, solo or full" >&2; exit 1 ;;
esac
command -v jq >/dev/null
base=$(git rev-parse --verify --end-of-options "${1:?pass base and candidate revisions}^{commit}")
head=$(git rev-parse --verify --end-of-options "${2:?pass a candidate revision}^{commit}")
if [[ ( $scenario == pr || $scenario == calibration ) && ( $rounds -lt 4 || $((rounds % 2)) -ne 0 ) ]]; then
  echo "PR workloads require an even number of pairs (at least four)" >&2
  exit 1
fi
if [[ $scenario == pr && $base == "$head" ]]; then
  echo "PR comparisons require distinct commits" >&2
  exit 1
fi
if [[ $scenario == calibration && $base != "$head" ]]; then
  echo "Calibration requires the same commit on both sides" >&2
  exit 1
fi
private=$(mktemp -d)
work="$private/lab"
mkdir -m 755 "$work"
name=pushboy-perf-$(basename "$private" | tr '[:upper:]' '[:lower:]')
cleanup() {
  docker rm -fv "$name-driver" >/dev/null 2>&1 || true
  docker rm -fv "$name" >/dev/null 2>&1 || true
  rm -rf "$private"
}
trap cleanup EXIT
arch=$(docker run --rm --network none "$image" uname -m)
setup_cpus=$(docker info --format '{{.NCPU}}')
if ((setup_cpus > 4)); then setup_cpus=4; fi
case "$arch" in
  aarch64) export GOARCH=arm64 ;;
  x86_64) export GOARCH=amd64 ;;
  *) exit 1 ;;
esac
export CGO_ENABLED=0 GOOS=linux

build() {
  local revision dir
  revision=$(git rev-parse --verify --end-of-options "$1^{commit}")
  dir="$work/$revision"
  mkdir -p "$dir"
  git archive "$revision" | tar -xf - -C "$dir"
  (cd "$dir" && go build -trimpath -buildvcs=false -o pushboy ./cmd/pushboy)
  if [[ -f "$dir/scripts/perf/capabilities.json" ]]; then
    jq -cse 'if length == 1 and (.[0].receipts == "required" or .[0].receipts == "independent")
               and .[0].diagnostics == true then .[0] else error("Invalid performance capabilities") end' \
      "$dir/scripts/perf/capabilities.json" > "$private/$revision.json"
  else
    echo '{"receipts":"required","diagnostics":false}' > "$private/$revision.json"
  fi
  chmod -R a+rX "$dir"
}

build "$base"
if [[ $base != "$head" ]]; then build "$head"; fi
base_profile=$(jq -r .diagnostics "$private/$base.json")
head_profile=$(jq -r .diagnostics "$private/$head.json")
go build -trimpath -buildvcs=false -o "$work/driver" ./scripts/perf
mkdir -m 700 "$work/keys"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -sha256 -nodes -days 2 \
  -subj /CN=localhost -addext 'subjectAltName=IP:127.0.0.1' -out "$work/root.pem" -keyout "$work/keys/test.key" 2>/dev/null
chmod 644 "$work/root.pem"
encryption_key=$(openssl rand -base64 32)
{
  echo PROVIDER_ENCRYPTION_ACTIVE_KEY_ID=perf
  printf 'PROVIDER_ENCRYPTION_KEYS={"perf":"%s"}\n' "$encryption_key"
  echo 'POSTGRES_HOST_AUTH_METHOD=trust'
  echo 'POSTGRES_DB=fixture'
  echo 'APNS_ENDPOINT=https://127.0.0.1:8443'
  echo 'SSL_CERT_FILE=/lab/root.pem'
  echo 'SERVER_PORT=127.0.0.1:8080'
} > "$private/vars"

docker run -d --name "$name" --network none --cpus="$setup_cpus" --memory=3g --memory-swap=3g \
  --env-file "$private/vars" -v "$work:/lab:ro" "$image" postgres -c listen_addresses=127.0.0.1 \
  -c shared_preload_libraries=pg_stat_statements -c pg_stat_statements.track_planning=on \
  -c shared_buffers=128MB -c jit=off -c max_parallel_workers_per_gather=0 >/dev/null
for i in {1..60}; do
  if docker exec "$name" pg_isready -h 127.0.0.1 -U postgres >/dev/null; then break; fi
  if ((i == 60)); then echo 'PostgreSQL failed to start' >&2; exit 1; fi
  sleep 1
done

sql() {
  docker exec -i -u postgres "$name" psql -XAtq -v ON_ERROR_STOP=1 "$@"
}
app() {
  docker exec -u postgres -w "/lab/$revision" -e "DATABASE_URL=postgres://postgres@127.0.0.1/$db?sslmode=disable" "$name" ./pushboy "$@"
}
start() {
  docker exec -d -u postgres -w "/lab/$revision" \
    -e "DATABASE_URL=postgres://postgres@127.0.0.1/$db?sslmode=disable" \
    -e PUSHBOY_PERF="$1" -e GOMAXPROCS="$cpus" -e WORKER_COUNT=10 -e SENDER_COUNT=24 -e DATABASE_MAX_OPEN_CONNS=8 \
    -e BATCH_SIZE=256 -e TASK_QUEUE_SIZE=256 -e OUTCOME_BATCH_SIZE=250 -e OUTCOME_FLUSH_SECONDS=1 \
    "$name" sh -ec 'echo $$ >/tmp/push.pid; exec ./pushboy >/tmp/push.log 2>&1'
  for i in {1..40}; do
    if docker exec "$name" wget -qO- http://127.0.0.1:8080/v1/ping 2>/dev/null | grep -q pong; then return; fi
    sleep 1
  done
  echo 'Pushboy failed to start' >&2
  exit 1
}
stop() {
  docker exec -u postgres "$name" sh -ec '
    pid=$(cat /tmp/push.pid)
    test "$(cat /proc/$pid/comm)" = pushboy
    kill -TERM "$pid"
    for i in $(seq 1 135); do [ -e "/proc/$pid/exe" ] || exit 0; sleep 1; done
    exit 1'
}
drive() {
  docker run --rm --name "$name-driver" --network "container:$name" -v "$work:/lab:ro" --entrypoint /lab/driver "$image" "$@"
}

db=fixture
revision=$base
app migrate
schema_version=$(sql -d fixture -c 'SELECT version FROM schema_migrations WHERE NOT dirty')
[[ $schema_version =~ ^[0-9]+$ ]] || { echo "Invalid fixture schema" >&2; exit 1; }
table_prefix=''
if ((schema_version < 43)); then table_prefix=tenant_; fi
sql -d fixture -c 'CREATE EXTENSION pg_stat_statements'
for i in 1 2 3; do app bootstrap "perf-$i" > "$work/keys/t$i"; done
start 0
drive setup
stop
for i in 1 2 3; do
  tenant=$(awk '/^tenant_id:/ {print $2}' "$work/keys/t$i")
  route=$(sql -d fixture -c "select id from provider_configs where tenant_id='$tenant'")
  case "$i" in 1) users=1000000;; 2) users=5000;; 3) users=100;; esac
  if [[ ( $scenario == pr || $scenario == calibration ) && $i == 1 ]]; then users=20000; fi
  for ((first=1; first<=users; first+=50000)); do
    count=$((users-first+1))
    if ((count>50000)); then count=50000; fi
    sql -d fixture -v tenant="$tenant" -v route="$route" -v prefix="$i" -v start="$first" -v n="$count" \
      -v devices="${table_prefix}devices" -v operations="${table_prefix}push_registration_operations" < scripts/perf/seed.sql
    echo "Tenant $i seeded through $((first+count-1))" >&2
  done
  actual=$(sql -d fixture -c "SELECT count(*) FROM users u JOIN ${table_prefix}devices d ON d.tenant_id=u.tenant_id AND d.user_uid=u.uid JOIN tokens t ON t.tenant_id=u.tenant_id AND t.device_id=d.id WHERE u.tenant_id='$tenant' AND NOT t.is_deleted")
  [[ "$actual" == "$users" ]] || { echo "Incorrect fixture for tenant $i" >&2; exit 1; }
done
sql -d fixture -c 'VACUUM (ANALYZE)'

measure() {
  local receipts rss round=$3 perf=0
  revision=$1
  receipts=$(jq -er .receipts "$private/$revision.json")
  if ((round == 0)); then perf=1; fi
  db=bench
  echo "revision=$revision scenario=$arrival side=$2 round=$round PUSHBOY_PERF=$perf receipts=$receipts cpus=$cpus memory=${MEMORY:-1g} cpuset=${CPUSET:-unrestricted}"
  docker update ${CPUSET:+--cpuset-cpus="$CPUSET"} --cpus="$setup_cpus" --memory=3g --memory-swap=3g "$name" >/dev/null
  sql -d postgres -c 'DROP DATABASE IF EXISTS bench' -c 'CREATE DATABASE bench TEMPLATE fixture'
  app migrate
  sql -d bench -c 'CHECKPOINT' -c 'SELECT pg_stat_statements_reset()'
  docker update --cpus="$cpus" --memory="${MEMORY:-1g}" --memory-swap="${MEMORY:-1g}" "$name" >/dev/null
  start "$perf"
  drive "$arrival" "$receipts" | tee "$work/pass"
  rss=$(docker exec "$name" sh -ec 'grep "^VmHWM:" "/proc/$(cat /tmp/push.pid)/status"' | awk '{print $2}')
  stop
  docker exec "$name" sed -n 's/^diagnostics //p' /tmp/push.log > "$private/diagnostics"
  sed -n 's/^metrics //p' "$work/pass" | jq -L scripts/perf -cse --arg side "$2" --arg arrival "$arrival" --argjson round "$round" \
    --argjson rss "$rss" --argjson expected "$perf" --slurpfile stats "$private/diagnostics" '
      include "sample";
      if length != 1 or .[0].arrival != $arrival or ($stats | length) != $expected
      then error("Expected one complete performance sample per run") end |
      .[0] + {side:$side, round:$round, peak_rss_kib:$rss, diagnostics:$stats[0]} |
      if valid_sample($expected == 1) then . else error("Invalid performance sample") end' |
    tee -a "$private/$2-$perf.jsonl"
  sql -d bench -c "SELECT 'eligibility', sum(calls), sum(plans), round(sum(total_plan_time)::numeric,1),
    round(sum(total_exec_time)::numeric,1) FROM pg_stat_statements
    WHERE (query LIKE '%WITH receipt AS MATERIALIZED%' OR query LIKE '%WITH locked_job AS MATERIALIZED%UPDATE delivery_receipts%'
      OR query LIKE '%WITH recipient AS MATERIALIZED%JOIN push_windows%' OR query LIKE '%FROM push_batches b JOIN push_windows w%jsonb_array_elements(w.slots)%')
    AND query NOT LIKE '%pg_stat_statements%'"
  sql -d bench -c "SELECT 'checkpoint', coalesce(sum(calls),0), coalesce(sum(plans),0), round(sum(total_plan_time)::numeric,1),
    round(sum(total_exec_time)::numeric,1) FROM pg_stat_statements
    WHERE query LIKE '%UPDATE push_batches SET success_count%' AND query NOT LIKE '%pg_stat_statements%'"
  sql -d bench -c "SELECT 'provider_version', coalesce(sum(calls),0) FROM pg_stat_statements
    WHERE query LIKE '%SELECT pc.credential_version%FROM provider_configs%' AND query NOT LIKE '%pg_stat_statements%'"
}

measure_pairs() {
  local arrival round
  for arrival in "${arrivals[@]}"; do
    for ((round=$1; round<=rounds; round++)); do
      if ((round%2)); then
        measure "$base" base "$round"
        measure "$head" head "$round"
      else
        measure "$head" head "$round"
        measure "$base" base "$round"
      fi
    done
  done
}

compare_pairs() {
  status=0
  jq -L scripts/perf -cne --slurpfile base "$private/base-0.jsonl" --slurpfile head "$private/head-0.jsonl" \
    --arg base_sha "$base" --arg head_sha "$head" --argjson rounds "$rounds" --arg scenario "$scenario" \
    -f scripts/perf/compare.jq > "$private/comparison" || status=$?
  sed -n '/^{/p' "$private/comparison"
}

measure_pairs 1
compare_pairs
if [[ $scenario == pr && $rounds == 4 && $status == 42 ]]; then
  rounds=8
  measure_pairs 5
  compare_pairs
fi
for arrival in "${arrivals[@]}"; do
  if [[ $base_profile == true ]]; then measure "$base" base 0; fi
  if [[ $head_profile == true ]]; then measure "$head" head 0; fi
done
if ((status != 0)); then exit "$status"; fi
tail -n 1 "$private/comparison"
