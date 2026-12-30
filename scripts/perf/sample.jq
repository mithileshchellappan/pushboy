def valid: type == "number" and (isnan | not) and isfinite and . >= 0;
def metrics: ["completed","drain","enrollment_p95","enrollment_p99","first","late_completed","late_first","late_last","publish_ack","wave"];
def diagnostics: ["allocated_bytes","allocations","planner_wait_ms","pool_wait_ms","provider_http_ms","scanner_wait_ms","sender_wait_ms"];

def valid_sample($profile):
  (.metrics | type == "object" and keys == metrics and all(.[]; valid))
  and (.offset_ms | valid) and (.arrival != "fixed" or .offset_ms >= 500)
  and (.late_ack_ms | valid) and (.accepted_per_second | valid and . > 0)
  and (.peak_rss_kib | valid and . > 0) and has("diagnostics")
  and (if $profile then
         .diagnostics | type == "object" and keys == diagnostics and all(.[]; valid)
       else .diagnostics == null end);
