package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPostgresQueueHandoffTransactionalInsertLeaseRetryAndPrune(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}

	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenant, nil, nil)
	if err != nil {
		t.Fatalf("CreateTenantUser: %v", err)
	}
	payload := &model.NotificationPayload{Title: "Hello", Body: "World"}

	// 1. Immediate job commits a PENDING queue_handoffs row in the same transaction.
	immJob, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, nil)
	if err != nil {
		t.Fatalf("CreateTenantUserJob (immediate): %v", err)
	}
	// 2. Scheduled job does NOT commit a handoff until GetScheduledJobs promotes it.
	past := time.Now().UTC().Add(-time.Minute)
	schedJob, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, &past)
	if err != nil {
		t.Fatalf("CreateTenantUserJob (scheduled): %v", err)
	}

	claimed1, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-1", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimPendingQueueHandoffs (relay-1): %v", err)
	}
	if len(claimed1) != 1 || claimed1[0].DedupeKey != immJob.ID {
		t.Fatalf("claimed1 = %+v, want single handoff for immediate job %s", claimed1, immJob.ID)
	}
	// Second concurrent relay must skip the leased row.
	claimed2, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-2", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimPendingQueueHandoffs (relay-2): %v", err)
	}
	if len(claimed2) != 0 {
		t.Fatalf("claimed2 = %d rows, want 0 while leased by relay-1", len(claimed2))
	}

	// Simulate lease expiry (relay-1 crashed before publishing) and verify relay-2 reclaims with the SAME handoff ID.
	if _, err := store.db.ExecContext(ctx, `UPDATE queue_handoffs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, claimed1[0].ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	reclaimed, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-2", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("reclaim expired lease: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0].ID != claimed1[0].ID {
		t.Fatalf("reclaimed = %+v, want same ID %s", reclaimed, claimed1[0].ID)
	}

	// Mark immediate handoff PUBLISHED (and verify idempotency).
	if err := store.MarkQueueHandoffPublished(ctx, reclaimed[0].ID, "relay-2"); err != nil {
		t.Fatalf("MarkQueueHandoffPublished: %v", err)
	}
	if err := store.MarkQueueHandoffPublished(ctx, reclaimed[0].ID, "relay-2"); err != nil {
		t.Fatalf("second MarkQueueHandoffPublished: %v", err)
	}

	// 3. GetScheduledJobs promotes scheduled job AND inserts its PENDING handoff atomically.
	promoted, err := store.GetScheduledJobs(ctx)
	if err != nil {
		t.Fatalf("GetScheduledJobs: %v", err)
	}
	if len(promoted) != 1 || promoted[0].ID != schedJob.ID {
		t.Fatalf("promoted = %+v, want [%s]", promoted, schedJob.ID)
	}

	// Set max_attempts=2 on the scheduled handoff and verify bounded retry -> DEAD_LETTERED.
	if _, err := store.db.ExecContext(ctx, `UPDATE queue_handoffs SET max_attempts = 2 WHERE dedupe_key = $1`, schedJob.ID); err != nil {
		t.Fatalf("set max_attempts: %v", err)
	}
	schedClaim, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-1", 30*time.Second, 10)
	if err != nil || len(schedClaim) != 1 || schedClaim[0].DedupeKey != schedJob.ID {
		t.Fatalf("claim scheduled handoff = (%+v, %v), want [%s]", schedClaim, err, schedJob.ID)
	}
	status, err := store.RecordQueueHandoffFailure(ctx, schedClaim[0].ID, "relay-1", 0, "queue unavailable")
	if err != nil || status != QueueHandoffPending {
		t.Fatalf("first failure = (%q, %v), want PENDING", status, err)
	}

	schedClaim2, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-1", 30*time.Second, 10)
	if err != nil || len(schedClaim2) != 1 || schedClaim2[0].AttemptCount != 1 {
		t.Fatalf("second claim = (%+v, %v), want attempt_count=1", schedClaim2, err)
	}
	status, err = store.RecordQueueHandoffFailure(ctx, schedClaim2[0].ID, "relay-1", 0, "still unavailable")
	if err != nil || status != QueueHandoffDeadLettered {
		t.Fatalf("second failure = (%q, %v), want DEAD_LETTERED", status, err)
	}

	// 4. PrunePublishedQueueHandoffs deletes old PUBLISHED rows but preserves DEAD_LETTERED rows.
	if _, err := store.db.ExecContext(ctx, `UPDATE queue_handoffs SET published_at = clock_timestamp() - interval '48 hours' WHERE id = $1`, claimed1[0].ID); err != nil {
		t.Fatalf("age published_at: %v", err)
	}
	pruned, err := store.PrunePublishedQueueHandoffs(ctx, 24*time.Hour, 100)
	if err != nil {
		t.Fatalf("PrunePublishedQueueHandoffs: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}

	var remaining int
	var dlStatus string
	if err := store.db.QueryRowContext(ctx, `SELECT count(*), COALESCE(max(status), '') FROM queue_handoffs`).Scan(&remaining, &dlStatus); err != nil {
		t.Fatalf("count remaining handoffs: %v", err)
	}
	if remaining != 1 || dlStatus != QueueHandoffDeadLettered {
		t.Fatalf("remaining = (%d, %q), want (1, DEAD_LETTERED)", remaining, dlStatus)
	}

	// Dead-lettered handoff must be excluded from GetRecoverableTenantPushJobs.
	recoverable, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil {
		t.Fatalf("GetRecoverableTenantPushJobs: %v", err)
	}
	for _, r := range recoverable {
		if r.ID == schedJob.ID {
			t.Fatalf("dead-lettered job %s was unexpectedly returned by GetRecoverableTenantPushJobs", schedJob.ID)
		}
	}

	// 5. GetTenantPublishJobByID returns the persisted job cleanly and 404s for another tenant.
	gotJob, err := store.GetTenantPublishJobByID(ctx, tenant, immJob.ID)
	if err != nil || gotJob.ID != immJob.ID || gotJob.TenantID != tenant {
		t.Fatalf("GetTenantPublishJobByID = (%+v, %v), want %s", gotJob, err, immJob.ID)
	}
	if _, err := store.GetTenantPublishJobByID(ctx, uuid.New(), immJob.ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant GetTenantPublishJobByID err = %v, want NotFound", err)
	}

	// 6. AbortPendingQueueHandoff returns true for unleased PENDING rows and false once leased.
	abortableJob, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, nil)
	if err != nil {
		t.Fatalf("CreateTenantUserJob (abortable): %v", err)
	}
	aborted, err := store.AbortPendingQueueHandoff(ctx, QueueLanePush, QueueStageJob, abortableJob.ID)
	if err != nil || !aborted {
		t.Fatalf("AbortPendingQueueHandoff (unleased) = (%v, %v), want (true, nil)", aborted, err)
	}
	leasedJob, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, nil)
	if err != nil {
		t.Fatalf("CreateTenantUserJob (leased): %v", err)
	}
	if _, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-1", 30*time.Second, 10); err != nil {
		t.Fatalf("claim leasedJob: %v", err)
	}
	aborted, err = store.AbortPendingQueueHandoff(ctx, QueueLanePush, QueueStageJob, leasedJob.ID)
	if err != nil || aborted {
		t.Fatalf("AbortPendingQueueHandoff (leased) = (%v, %v), want (false, nil)", aborted, err)
	}
}

func TestPostgresQueueHandoffMigrationDownUp(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	requireHandoffTable := func(want bool) {
		t.Helper()
		var exists bool
		if err := db.QueryRowContext(t.Context(), `SELECT to_regclass('queue_handoffs') IS NOT NULL`).Scan(&exists); err != nil || exists != want {
			t.Fatalf("queue_handoffs present = %t, want %t: %v", exists, want, err)
		}
	}
	if err := m.Migrate(40); err != nil {
		t.Fatalf("apply migration 40: %v", err)
	}
	requireHandoffTable(true)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("roll back migration 40: %v", err)
	}
	requireHandoffTable(false)
	if err := m.Migrate(40); err != nil {
		t.Fatalf("reapply migration 40: %v", err)
	}
	requireHandoffTable(true)
}
