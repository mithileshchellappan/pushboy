# Push delivery and recovery

## Recovery during push dispatch

PostgreSQL stores accepted jobs before the API offers immediate work to the bounded queue. HTTP 202 includes the stable job and notification ID even if that offer fails. New schedules wake the scheduler, which promotes up to 500 due jobs at a time using database time. A separate recovery poll finds committed jobs that missed publication, available ranges, expired leases, due retries and missed finalizations. Duplicate offers compete for one database generation. A healthy lease stays with its owner.

Normal push has shared queues for jobs, ranges and reserved targets. Readers rotate between ready tenants. Within a tenant, retries precede new work. Scheduled promotion and recovery consider other tenants in a fetched group when a queue is full.

A lone tenant can use all configured workers. Each buffered queue can accept one extra offer for an unrepresented tenant. Planning and range scanning can each start one extra assignment for a tenant with no work in progress at that stage. The queue admits at most the buffer size plus the reader count plus one, including active work and retries. With a zero buffer the producer waits for a reader. Senders share the configured HTTP capacity. An active range runs until completion, error or loss of its lease. Live Activities use separate queues and workers.

The master plans one range for a direct send or 1–256 disjoint user UUID ranges for a topic. Estimates affect range count only. A scanner renews a 30-second lease every 10 seconds. It reads up to 500 members and advances a separate device cursor within a user. Changes ahead of a cursor can affect later windows. A recreated topic has a different generation.

The range owner saves each bounded window's ordered registration, installation, ownership, membership and credential versions once. It commits separate reserved and settled bitmaps. Each group reserves at most 50 slots before any HTTP request. Tokens are read from current registrations and never copied into recovery state. Window creation serializes briefly on the job row. Exact installation UUIDs and pairs of route UUID and full endpoint fingerprint remain in compact arrays until finalization. This prevents a second selection across ranges or transfers, including after a skip. A GIN index prefixes each key with the job UUID. The sender checks exact keys in windows that overlap the current page. Budget disk space and WAL for the index as well as the arrays.

Senders acquire provider capacity and recheck the active generation, lease, deadline, tenant, route and original identity against PostgreSQL. Reconfirming an active endpoint preserves eligibility. Replacement or invalidation breaks it. A route can rotate before selection. Once selected, the pinned credential version must still match. No connection is held during queue or provider waits. An ownership change after admission cannot recall an in-flight request.

## Checkpoints and interruptions

The range collects one group of responses and commits settled bits, counters, guarded invalidations, exceptions and any cursor advance together. Repeating a checkpoint ignores settled slots. After a lost reservation reply the owner reuses the same reservation ID. A new generation records every reserved slot without a durable result as `UNKNOWN`, even if the previous owner crashed before HTTP. Only untouched slots and known retries can send again. Missing or inconsistent active window state stops new attempts across the job and leaves coverage incomplete.

Proven pre-submission failures and temporary refusals can retry within `MAX_RETRY_NOTIFICATION` and the optional deadline. Retry exceptions retain their original identities, budgets and due times. Backoff includes jitter and respects provider hints. An ambiguous response never triggers automatic replay. A collapse key is a presentation option. Provider acceptance does not prove delivery to the phone.

A failed page backs off for 10 seconds and then 20 seconds. Progress resets this count. Three consecutive failures stop new attempts for the job. Cancellation and expiry also stop new attempts. Workers can settle admitted requests. On forced shutdown a bounded drain tries to persist known responses. Remaining reservations are recovered as unknown.

The last range signals finalization. Recovery can repeat it after a lost reply. Finalization checks the planned range count, reconciles all selected targets and requires zero pending retries. It preserves totals and terminal exceptions and releases range and window state atomically. See [setup and migration](setup.md#migration-50-and-normal-push-history) for the read contract and rollback limits.

## Live Activities

Private Live Activities retain transactional `queue_handoffs`, per-recipient claims, retries and receipts. The relay leases pending handoffs, retries failed publication with bounded backoff and prunes published handoffs after 24 hours. Claim IDs fence repeated outcomes. Public APNs broadcasts check the channel and route before sending. Live Activity workers have separate process-local capacity.
