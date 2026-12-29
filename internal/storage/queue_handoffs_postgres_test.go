package storage

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPostgresQueueHandoffTransactionalInsertLeaseRetryAndPrune(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}

	tenant := tenantPushJobTestTenant(t, store)
	insert := func(key string) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := insertQueueHandoffTx(ctx, tx, tenant, QueueLaneLiveActivity, QueueStageJob, key, []byte("{}"), 2); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	first, second := uuid.NewString(), uuid.NewString()
	insert(first)
	insert(first)
	claimed1, err := store.ClaimPendingQueueHandoffs(ctx, QueueLaneLiveActivity, QueueStageJob, "relay-1", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimPendingQueueHandoffs (relay-1): %v", err)
	}
	if len(claimed1) != 1 || claimed1[0].DedupeKey != first {
		t.Fatalf("claimed1 = %+v, want single handoff for immediate job %s", claimed1, first)
	}
	claimed2, err := store.ClaimPendingQueueHandoffs(ctx, QueueLaneLiveActivity, QueueStageJob, "relay-2", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimPendingQueueHandoffs (relay-2): %v", err)
	}
	if len(claimed2) != 0 {
		t.Fatalf("claimed2 = %d rows, want 0 while leased by relay-1", len(claimed2))
	}

	if _, err := store.db.ExecContext(ctx, `UPDATE queue_handoffs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, claimed1[0].ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	reclaimed, err := store.ClaimPendingQueueHandoffs(ctx, QueueLaneLiveActivity, QueueStageJob, "relay-2", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("reclaim expired lease: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0].ID != claimed1[0].ID || reclaimed[0].AttemptCount != 0 {
		t.Fatalf("reclaimed = %+v, want same ID %s", reclaimed, claimed1[0].ID)
	}

	if err := store.MarkQueueHandoffPublished(ctx, claimed1[0].ID, "relay-1"); err != nil {
		t.Fatal(err)
	}
	if status, err := store.RecordQueueHandoffFailure(ctx, claimed1[0].ID, "relay-1", 0, "stale"); err != nil || status != "" {
		t.Fatalf("stale failure = (%q, %v)", status, err)
	}
	if err := store.MarkQueueHandoffPublished(ctx, reclaimed[0].ID, "relay-2"); err != nil {
		t.Fatalf("MarkQueueHandoffPublished: %v", err)
	}
	if err := store.MarkQueueHandoffPublished(ctx, reclaimed[0].ID, "relay-2"); err != nil {
		t.Fatalf("second MarkQueueHandoffPublished: %v", err)
	}

	if status, err := store.RecordQueueHandoffFailure(ctx, reclaimed[0].ID, "relay-2", 0, "lost acknowledgement"); err != nil || status != "" {
		t.Fatalf("failure after publication = (%q, %v)", status, err)
	}

	insert(second)
	schedClaim, err := store.ClaimPendingQueueHandoffs(ctx, QueueLaneLiveActivity, QueueStageJob, "relay-1", 30*time.Second, 10)
	if err != nil || len(schedClaim) != 1 || schedClaim[0].DedupeKey != second {
		t.Fatalf("claim scheduled handoff = (%+v, %v), want [%s]", schedClaim, err, second)
	}
	status, err := store.RecordQueueHandoffFailure(ctx, schedClaim[0].ID, "relay-1", 0, "queue unavailable")
	if err != nil || status != QueueHandoffPending {
		t.Fatalf("first failure = (%q, %v), want PENDING", status, err)
	}

	schedClaim2, err := store.ClaimPendingQueueHandoffs(ctx, QueueLaneLiveActivity, QueueStageJob, "relay-1", 30*time.Second, 10)
	if err != nil || len(schedClaim2) != 1 || schedClaim2[0].AttemptCount != 1 {
		t.Fatalf("second claim = (%+v, %v), want attempt_count=1", schedClaim2, err)
	}
	status, err = store.RecordQueueHandoffFailure(ctx, schedClaim2[0].ID, "relay-1", 0, "still unavailable")
	if err != nil || status != QueueHandoffDeadLettered {
		t.Fatalf("second failure = (%q, %v), want DEAD_LETTERED", status, err)
	}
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
