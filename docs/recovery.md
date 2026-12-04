# Recoverable Queue Handoff & Delivery Semantics

Pushboy persists accepted work, queue handoff instructions, recipient claims, and delivery outcomes in PostgreSQL so process crashes or transient queue failures do not silently drop accepted jobs or double-count results.

## Transactional Queue Handoff (`queue_handoffs`)

- **Atomic commit:** Accepted immediate tenant push jobs, scheduled-to-queued promotions (`GetScheduledJobs`), and private Live Activity dispatches insert a `PENDING` row into `queue_handoffs` in the **same PostgreSQL transaction** as the domain row.
- **Stable identities:** Each handoff is keyed by `UNIQUE (lane, stage, dedupe_key)` (`push`/`live_activity` × `job`/`task`/`outcome` × job/dispatch ID) with a stable UUID `id`. Retrying publication converges on the same logical identity rather than creating duplicate logical jobs.
- **No secrets in queue payloads:** `queue_handoffs.payload` stores only identifiers (`jobId` / `dispatchId` and `tenantId`); provider credentials and raw device tokens are never copied into queue payloads.
- **Fast-path + relay recovery:** When the API or scheduler publishes a job immediately via `SubmitWithID`, it marks the handoff `PUBLISHED`. If the process crashes or publication fails between commit and enqueue, `HandoffRelay` claims due `PENDING` rows with `FOR UPDATE SKIP LOCKED` and a bounded lease (`lease_expires_at`), publishes them with their stable handoff ID, and marks them `PUBLISHED`.

## Stage Acknowledgements, Bounded Retries & Dead-Lettering

- **Pipeline contract:** `pipeline.Delivery[T]` exposes `ID()`, `Attempt()`, `Ack(ctx)`, and `Nack(ctx) (requeued, err)`.
  - `MasterWorker` and `SenderWorker` call `Ack` only after fanout/dispatch succeeds, and `Nack` on non-shutdown failures (keeping scheduler tracking reservations alive until final settlement).
  - `OutcomeWorker` calls `Ack` only after PostgreSQL commits the outcome batch, and `Nack`s items that exhaust local flush retries or are evicted from the retry buffer.
- **Bounded retries & dead-lettering:**
  - `HandoffRelay` retries failed publications with exponential backoff (capped at 30s) up to `max_attempts` (default `10`). Once `attempt_count >= max_attempts`, the row transitions to `DEAD_LETTERED` with `dead_lettered_at` and a truncated `last_error`.
  - `MemoryPipeline` retries `Nack`ed deliveries on a non-blocking retry queue up to `MaxAttempts` before invoking `OnDeadLetter`.
- **Retention:** `HandoffRelay` periodically prunes `PUBLISHED` rows older than 24 hours (`PrunePublishedQueueHandoffs`). `PENDING` and `DEAD_LETTERED` rows are never pruned automatically.

## Delivery Semantics & Ambiguous Crash Window

- **Ownership admission before provider HTTP:** Every push, private Live Activity, and public broadcast attempt rechecks tenant, route, registration, membership, and ownership/activity eligibility in PostgreSQL immediately before each provider HTTP request (including retries).
- **Replay-safe outcomes:** Outcome persistence (`ApplyPushOutcomeBatch`, `ApplyPrivateLAOutcome`) guards updates on `(tenant_id, job_id/dispatch_id, receipt_id, claim_id, status = 'SENDING')`, so replayed outcomes cannot inflate job counters, corrupt `completed_at`, or invalidate a newer token registration.
- **Ambiguous provider-acceptance / worker-crash window:** Pushboy provides **at-least-once handoff** and **at-most-once claim-guarded outcome accounting**, not exactly-once on-device delivery. If a worker crashes after submitting a request to APNs/FCM but before persisting the provider response, the receipt remains `SENDING` until its claim timeout expires, at which point reconciliation marks it `UNKNOWN` (`delivery_unknown`) rather than blindly re-sending an already-submitted notification.
