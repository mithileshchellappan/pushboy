include "sample";

def median:
  sort | length as $n | (.[(($n-1)/2 | floor)] + .[($n/2 | floor)]) / 2;

def samples($runs; $side; $arrival):
  $runs | map(select(.arrival == $arrival)) |
  if length != $rounds then error("Missing performance results for \($arrival) \($side)") end |
  if any(to_entries[]; .key + 1 != .value.round or .value.side != $side) then error("Unpaired results") end |
  if any(.[]; valid_sample(false) | not)
  then error("Missing, instrumented or invalid latency measurements for \($arrival) \($side)") end |
  map(.metrics);

($scenario == "pr") as $pr |
($pr or $scenario == "calibration") as $pr_scale |
if $pr_scale and ($rounds < 4 or $rounds % 2 != 0) then error("PR workloads require at least four balanced pairs") end |
if $pr and $base_sha == $head_sha then error("PR comparisons require distinct commits") end |
if $scenario == "calibration" and $base_sha != $head_sha then error("Calibration requires the same commit on both sides") end |
(if $pr_scale then ["mixed","fixed"] else [$scenario] end) as $arrivals |
if any([$base,$head][]; length != $rounds * ($arrivals | length)) then error("Missing performance results") end |
($base_sha == $head_sha) as $calibration |
[$arrivals[] as $arrival |
  samples($base; "base"; $arrival) as $base |
  samples($head; "head"; $arrival) as $head |
  metrics[] as $metric |
  [range($rounds) as $i | ($head[$i][$metric] - $base[$i][$metric])] as $deltas |
  ($deltas | median) as $change |
  ($base | map(.[$metric])) as $values |
  ($values | median) as $baseline |
  (if $pr and $rounds == 8 then [$baseline, ($values[:4] | median)] | min else $baseline end) as $gate |
  {arrival:$arrival, metric: $metric, base_ms: $baseline, gate_base_ms: $gate,
   candidate_ms: ($head | map(.[$metric]) | median), paired_ms: $deltas, median_change_ms: $change,
   result: (if $calibration then "calibration"
            elif $change <= 0 then "pass"
            elif $pr and ($change < 5 or $change < $gate * 0.1) then "review"
            elif $rounds >= 3 and all($deltas[]; . > 0) then "slower in every pair"
            elif $pr and $rounds == 8 then "blocked"
            else "inconclusive" end)}
] as $rows |
$rows[],
(if $calibration then "Same revision. Timing variation only."
 elif any($rows[]; .result == "slower in every pair") then error("Consistent slowdown. Investigate before merging.")
 elif any($rows[]; .result == "blocked") then error("Slowdown still reaches both thresholds after eight pairs.")
 elif any($rows[]; .result == "inconclusive") then
   if $pr and $rounds == 4 then "Inconclusive after four pairs. Confirm with four more pairs per arrival.\n" | halt_error(42)
   else error("Positive paired median. Collect more pairs before merging.") end
 else true end)
