def median:
  sort | length as $n | (.[(($n-1)/2 | floor)] + .[($n/2 | floor)]) / 2;

if ($base | length) != $rounds or ($head | length) != $rounds
then error("Missing performance results")
else
  [($base[0] | keys[]) as $metric |
    ($base | map(.[$metric]) | median) as $before |
    ($head | map(.[$metric]) | median) as $after |
    {metric: $metric, base_ms: $before, candidate_ms: $after, change_ms: ($after - $before)}
  ] as $rows |
  $rows[], (if any($rows[]; .change_ms > 0) then error("Slower median. Investigate and rerun before merging.") else true end)
end
