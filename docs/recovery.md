# Recoverable Queue Handoff & Delivery Semantics

Pushboy persists accepted work, queue handoff instructions, recipient claims, and delivery outcomes in PostgreSQL so process crashes or transient queue failures do not silently drop accepted jobs or double-count results.

## Transactional Queue Handoff (`queue_handoffs`)

Immediate push jobs, scheduled promotions and Live Activity dispatches insert a `PENDING` handoff in the same PostgreSQL transaction as the job or dispatch. A scheduled push wakes the scheduler after commit. The scheduler checks the next deadline against the database clock and promotes due jobs in batches of up to 500.

Each handoff is unique by `(lane, stage, dedupe_key)`. Its payload holds only the tenant and job or dispatch IDs. Normal push uses the same ID for the job, the notification and every queue offer.

After commit, the API or scheduler offers immediate or newly due work to the bounded queue without waiting for space. The API returns HTTP 202 even when the queue is full. A master acknowledges a pending handoff before fanout. The relay leases pending handoffs to recover missed offers, including a crash after commit. If one tenant fills the queue, the relay can still offer other tenants in that poll. It releases the leases for deferred jobs together. They stay pending without consuming a retry. If the relay crashes, the leases expire after 30 seconds. The in-memory queue coalesces ordinary offers of the same job. Recovery can reoffer a lost range while other ranges or recipients for that job are still active.

## Recovery during push dispatch

Normal push jobs, ranges and receipts each use a shared queue. The next reader rotates between ready tenants. Within each tenant, the queue hands out retries first in retry order, then fresh work in admission order. Concurrent workers can start and finish out of order. Scheduled promotion and recovery consider other tenants in the fetched group when a tenant is blocked. Work still waiting in PostgreSQL may have to wait for another poll.

A lone tenant can use all configured workers. Each buffered queue can accept one extra offer for an unrepresented tenant. Planning and range scanning can each start one extra assignment for a tenant with no work in progress at that stage. The queue admits at most the buffer size plus the reader count plus one, including active work and retries. With a zero buffer the producer waits for a reader. Senders share the configured HTTP capacity. An active range runs until completion, error or loss of its lease. Live Activities use separate queues and workers.

A new job starts with zero selected recipients. The master uses the normal topic subscriber count to choose 1–256 disjoint user UUID ranges. A direct send uses one range. The ranges cover the entire UUID space even when the count is stale. After committing the plan in PostgreSQL, the master queues each range with the job and the current provider versions. Each window can select newly enabled routes and newer credentials. It skips revisions older than the master observed. The receipt pins the selected version for client reuse. Admission rechecks eligibility and requires that exact version on every attempt.

A scanner claims a range for 30 seconds and renews it every 10 seconds. Each page commits its receipts and user/device cursor together. A new claim increments the generation, so a previous owner cannot advance the cursor. The scheduler reoffers unclaimed or expired ranges through the master. Recovery also replays pending receipts. A duplicate offer must win the corresponding database claim to do work. An empty audience completes once all ranges finish.

Scanners retry transient renewal errors within the lease. When page retries fail, the current owner releases its lease and delays the next claim by 10 seconds after the first failure and 20 after the second. Progress resets this count. Three consecutive failures on the same page fail the job and skip pending receipts. In-flight claims can still settle. Losing a lease or shutting down leaves the range available for recovery after lease expiry.

Before rolling migration 49 back, allow all active range scans to finish. The rollback refuses to discard unfinished ranges on active jobs.

The first receipt for an installation or provider endpoint wins, even if skipped. Moving a token to a new installation on the same route during a scan cannot produce a second receipt for that endpoint. Changing accounts or replacing the token on the same installation cannot produce a second receipt for that installation.

Expiry stops new attempts. A job that expires before dispatch fails. Pending receipts skipped on expiry record `expired`. Requests already in flight can still settle.

## Stage Acknowledgements, Bounded Retries & Dead-Lettering

- **Pipeline contract:** `pipeline.Delivery[T]` exposes `ID()`, `Attempt()`, `Ack(ctx)`, and `Nack(ctx, cause) (requeued, err)`.
  - Masters and senders call `Ack` only after fanout/dispatch succeeds, and `Nack` on non-shutdown failures (keeping scheduler tracking reservations alive until final settlement).
  - `OutcomeWorker` calls `Ack` only after PostgreSQL commits the outcome batch, and `Nack`s items that exhaust local flush retries or are evicted from the retry buffer.
- **Bounded retries & dead-lettering:**
  - Failed publications are retried with exponential backoff (capped at 30s) up to `max_attempts` (default `10`). If a `QUEUED` or `IN_PROGRESS` normal push job exhausts publication retries with an unfinished scan or unclaimed recipients, the same transaction records `DEAD_LETTERED`, moves the job to `FAILED`, and marks pending receipts `SKIPPED` with `enqueue_failed`. In-flight claims can still record outcomes, and the job records its completion time once every receipt settles.
  - A `DISPATCHED` normal push job has finished fanout and may still have `PENDING` receipts. If its publication retries exhaust, the relay reconciles the handoff as `PUBLISHED`, preserving those receipts for normal dispatch or recovery.
  - Both in-memory queue implementations allow three attempts per delivery. Only the normal push job queue records a terminal fanout failure after exhausting them. Shutdown and publication errors leave work for recovery.
- The relay prunes published handoffs older than 24 hours in the background. After a full pass of 10,000 rows it checks again in five seconds. Otherwise it checks every five minutes. Pending and dead-lettered handoffs stay available for recovery.

## Delivery Semantics & Ambiguous Crash Window

- **Ownership admission before provider HTTP:** Before each provider request, including retries, Pushboy checks the tenant and route in PostgreSQL. Push notifications and Live Activities also check each recipient’s eligibility. APNs broadcasts check the channel.
- **Replay-safe outcomes:** Outcome persistence (`ApplyPushOutcomeBatch`, `ApplyPrivateLAOutcome`) guards updates on `(tenant_id, job_id/dispatch_id, receipt_id, claim_id, status = 'SENDING')`, so replayed outcomes cannot inflate job counters, corrupt `completed_at`, or invalidate a newer token registration.
- **Ambiguous provider-acceptance / worker-crash window:** Pushboy provides **at-least-once handoff** and **at-most-once claim-guarded outcome accounting**, not exactly-once on-device delivery. If a worker crashes after submitting a request to APNs/FCM but before persisting the provider response, the receipt remains `SENDING` until its claim timeout expires, at which point reconciliation marks it `UNKNOWN` (`delivery_unknown`) rather than blindly re-sending an already-submitted notification.
