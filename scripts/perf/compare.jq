def median:
  sort | length as $n | (.[(($n-1)/2 | floor)] + .[($n/2 | floor)]) / 2;

if ($base | length) != $rounds or ($head | length) != $rounds then error("Missing performance results") end |
($ARGS.named.scenario == "pr") as $pr |
if $pr and ($rounds < 4 or $rounds % 2 != 0) then error("PR comparisons require at least four balanced pairs") end |
if $pr and $base_sha == $head_sha then error("PR comparisons require distinct commits") end |
($base[0] | keys) as $metrics |
if ($metrics | length) == 0 or any(($base + $head)[];
  type != "object" or keys != $metrics or any(.[]; type != "number" or isnan or (isfinite | not) or . < 0))
then error("Missing or invalid latency measurements") end |
($base_sha == $head_sha) as $calibration |
[$metrics[] as $metric |
  [range($rounds) as $i | ($head[$i][$metric] - $base[$i][$metric])] as $deltas |
  ($deltas | median) as $change |
  ($base | map(.[$metric]) | median) as $baseline |
  {metric: $metric, base_ms: $baseline,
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
