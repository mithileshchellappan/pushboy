def median:
  sort | length as $n | (.[(($n-1)/2 | floor)] + .[($n/2 | floor)]) / 2;

def valid: type == "number" and (isnan | not) and isfinite and . >= 0;
def metrics: ["completed","drain","enrollment_p95","enrollment_p99","first","late_completed","late_first","late_last","publish_ack","wave"];
def diagnostics: ["allocated_bytes","allocations","planner_wait_ms","pool_wait_ms","provider_http_ms","scanner_wait_ms","sender_wait_ms"];

def samples($runs; $side; $arrival):
  $runs | map(select(.arrival == $arrival)) |
  if length != $rounds then error("Missing performance results for \($arrival) \($side)") end |
  if any(to_entries[]; .key + 1 != .value.round or .value.side != $side) then error("Unpaired results") end |
  if any(.[]; (.metrics | type != "object" or keys != metrics or any(.[]; valid | not))
    or (.offset_ms | valid | not) or ($arrival == "fixed" and .offset_ms < 500)
    or (.late_ack_ms | valid | not) or (.accepted_per_second | valid and . > 0 | not)
    or (.peak_rss_kib | valid and . > 0 | not) or (has("diagnostics") | not)
    or (.diagnostics != null and (.diagnostics | type != "object" or keys != diagnostics or any(.[]; valid | not))))
  then error("Missing or invalid latency measurements for \($arrival) \($side)") end |
  map(.metrics);

($scenario == "pr") as $pr |
if $pr and ($rounds < 4 or $rounds % 2 != 0) then error("PR comparisons require at least four balanced pairs") end |
if $pr and $base_sha == $head_sha then error("PR comparisons require distinct commits") end |
(if $pr then ["mixed","fixed"] else [$scenario] end) as $arrivals |
if any([$base,$head][]; length != $rounds * ($arrivals | length)) then error("Missing performance results") end |
($base_sha == $head_sha) as $calibration |
[$arrivals[] as $arrival |
  samples($base; "base"; $arrival) as $base |
  samples($head; "head"; $arrival) as $head |
  metrics[] as $metric |
  [range($rounds) as $i | ($head[$i][$metric] - $base[$i][$metric])] as $deltas |
  ($deltas | median) as $change |
  ($base | map(.[$metric]) | median) as $baseline |
  {arrival:$arrival, metric: $metric, base_ms: $baseline,
   candidate_ms: ($head | map(.[$metric]) | median), paired_ms: $deltas, median_change_ms: $change,
   result: (if $calibration then "calibration"
            elif $change <= 0 then "pass"
            elif $pr and ($change < 5 or $change < $baseline * 0.1) then "review"
            elif $rounds >= 3 and all($deltas[]; . > 0) then "slower in every pair"
            else "inconclusive" end)}
] as $rows |
$rows[],
(if $calibration then "Same revision. Timing variation only."
 elif any($rows[]; .result == "slower in every pair") then error("Consistent slowdown. Investigate before merging.")
 elif any($rows[]; .result == "inconclusive") then error("Positive paired median. Collect more pairs before merging.")
 else true end)
