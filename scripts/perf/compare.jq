def median:
  sort | length as $n | (.[(($n-1)/2 | floor)] + .[($n/2 | floor)]) / 2;

if ($base | length) != $rounds or ($head | length) != $rounds then error("Missing performance results") end |
($base_sha == $head_sha) as $calibration |
[($base[0] | keys[]) as $metric |
  [range($rounds) as $i | ($head[$i][$metric] - $base[$i][$metric])] as $deltas |
  ($deltas | median) as $change |
  {metric: $metric, base_ms: ($base | map(.[$metric]) | median),
   candidate_ms: ($head | map(.[$metric]) | median), paired_ms: $deltas, median_change_ms: $change,
   result: (if $calibration then "calibration"
            elif $change <= 0 then "pass"
            elif $rounds >= 3 and all($deltas[]; . > 0) then "slower in every pair"
            else "inconclusive" end)}
] as $rows |
$rows[],
(if $calibration then "Same revision. Timing variation only."
 elif any($rows[]; .result == "slower in every pair") then error("Consistent slowdown. Investigate before merging.")
 elif any($rows[]; .result == "inconclusive") then error("Positive paired median. Collect more pairs before merging.")
 else true end)
