# Recoverable Queue Handoff & Delivery Semantics

Pushboy persists accepted work, queue handoff instructions, recipient claims, and delivery outcomes in PostgreSQL so process crashes or transient queue failures do not silently drop accepted jobs or double-count results.

## Transactional Queue Handoff (`queue_handoffs`)

- **Atomic commit:** Accepted immediate tenant push jobs, scheduled-to-queued promotions (`GetScheduledJobs`), and Live Activity dispatches insert a `PENDING` row into `queue_handoffs` in the **same PostgreSQL transaction** as the domain row.
- **Stable identities:** Pushboy persists a single job-stage handoff per push job or Live Activity dispatch, keyed by `(lane, stage, dedupe_key)`. Normal push uses the job ID as its queue message ID on every publication path. The current in-memory queue admits one copy of a push job per process while its fanout or recipient tasks are active. A later recovery can republish the same job.
- **No secrets in queue payloads:** `queue_handoffs.payload` stores only identifiers (`jobId` / `dispatchId` and `tenantId`); provider credentials and raw device tokens are never copied into queue payloads.
- **Publication leases:** For normal push, the API, scheduler, and relay acquire a lease before publishing a pending handoff. The API returns the job ID once acceptance is durable, including when a queue publication attempt needs a retry. A master acknowledges a pending handoff before fanout so a lost publisher acknowledgement cannot cause a relay to fail work the master has already started.

## Stage Acknowledgements, Bounded Retries & Dead-Lettering

- **Pipeline contract:** `pipeline.Delivery[T]` exposes `ID()`, `Attempt()`, `Ack(ctx)`, and `Nack(ctx, cause) (requeued, err)`.
  - `MasterWorker` and `SenderWorker` call `Ack` only after fanout/dispatch succeeds, and `Nack` on non-shutdown failures (keeping scheduler tracking reservations alive until final settlement).
  - `OutcomeWorker` calls `Ack` only after PostgreSQL commits the outcome batch, and `Nack`s items that exhaust local flush retries or are evicted from the retry buffer.
- **Bounded retries & dead-lettering:**
  - Failed publications are retried with exponential backoff (capped at 30s) up to `max_attempts` (default `10`). If a `QUEUED` or `IN_PROGRESS` normal push job exhausts publication retries with unclaimed recipients, the same transaction records `DEAD_LETTERED`, moves the job to `FAILED`, and marks pending receipts `SKIPPED` with `enqueue_failed`. In-flight claims can still record outcomes, and the job records its completion time once every receipt settles.
  - A `DISPATCHED` normal push job has finished fanout and may still have `PENDING` receipts. If its publication retries exhaust, the relay reconciles the handoff as `PUBLISHED`, preserving those receipts for normal dispatch or recovery.
  - `MemoryPipeline` retries `Nack`ed deliveries on a non-blocking retry queue up to `MaxAttempts` before invoking `OnDeadLetter`.
- The relay prunes published handoffs older than 24 hours in the background. After a full pass of 10,000 rows it checks again in five seconds. Otherwise it checks every five minutes. Pending and dead-lettered handoffs stay available for recovery.

On shutdown the outcome worker drains received results and their pending database retries before it exits. Failed writes to PostgreSQL remain with the worker once the outcome queue closes. It retries with backoff through the configured worker shutdown deadline and uses a final five-second write window after cancellation. Any receipts still unsettled at the deadline are logged and can later settle as `UNKNOWN`.

## Delivery Semantics & Ambiguous Crash Window

- **Ownership admission before provider HTTP:** Before each provider request, including retries, Pushboy checks the tenant and route in PostgreSQL. Push notifications and Live Activities also check each recipient’s eligibility. APNs broadcasts check the channel.
- **Replay-safe outcomes:** Outcome persistence (`ApplyPushOutcomeBatch`, `ApplyPrivateLAOutcome`) guards updates on `(tenant_id, job_id/dispatch_id, receipt_id, claim_id, status = 'SENDING')`, so replayed outcomes cannot inflate job counters, corrupt `completed_at`, or invalidate a newer token registration.
- **Ambiguous provider-acceptance / worker-crash window:** Pushboy provides **at-least-once handoff** and **at-most-once claim-guarded outcome accounting**, not exactly-once on-device delivery. If a worker crashes after submitting a request to APNs/FCM but before persisting the provider response, the receipt remains `SENDING` until its claim timeout expires, at which point reconciliation marks it `UNKNOWN` (`delivery_unknown`) rather than blindly re-sending an already-submitted notification.
