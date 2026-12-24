package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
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
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	payload := &model.NotificationPayload{Title: "Hello", Body: "World"}

	if _, err := db.ExecContext(ctx, `ALTER TABLE queue_handoffs ADD CONSTRAINT reject_push CHECK (lane <> 'push')`); err != nil {
		t.Fatal(err)
	}
	var rejected *pq.Error
	if _, err := store.CreateTenantUserJob(ctx, tenant, device.UID, payload, PushSchedule{}); !errors.As(err, &rejected) || rejected.Constraint != "reject_push" {
		t.Fatalf("rejected handoff = %v", err)
	}
	var persisted bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM publish_jobs WHERE tenant_id = $1)`, tenant).Scan(&persisted); err != nil || persisted {
		t.Fatalf("job persisted after handoff failure = %t, %v", persisted, err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE queue_handoffs DROP CONSTRAINT reject_push`); err != nil {
		t.Fatal(err)
	}
	immJob, err := store.CreateTenantUserJob(ctx, tenant, device.UID, payload, PushSchedule{})
	if err != nil {
		t.Fatalf("CreateTenantUserJob (immediate): %v", err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "handoff-project")
	if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: device.ID.String(),
	}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Minute)
	schedJob, err := store.CreateTenantUserJob(ctx, tenant, device.UID, payload, PushSchedule{ScheduledAt: &past})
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
	claimed2, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-2", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("ClaimPendingQueueHandoffs (relay-2): %v", err)
	}
	if len(claimed2) != 0 {
		t.Fatalf("claimed2 = %d rows, want 0 while leased by relay-1", len(claimed2))
	}

	if _, err := store.db.ExecContext(ctx, `UPDATE queue_handoffs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, claimed1[0].ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if err := store.MarkQueueHandoffPublished(ctx, claimed1[0].ID, "relay-1"); err != nil {
		t.Fatal(err)
	}
	if status, err := store.RecordQueueHandoffFailure(ctx, claimed1[0].ID, "relay-1", 0, "expired"); err != nil || status != "" {
		t.Fatalf("expired failure = (%q, %v)", status, err)
	}
	reclaimed, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, "relay-2", 30*time.Second, 10)
	if err != nil {
		t.Fatalf("reclaim expired lease: %v", err)
	}
	if len(reclaimed) != 1 || reclaimed[0].ID != claimed1[0].ID || reclaimed[0].AttemptCount != 0 {
		t.Fatalf("reclaimed = %+v, want same ID %s", reclaimed, claimed1[0].ID)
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

	promoted, err := store.GetScheduledJobs(ctx)
	if err != nil {
		t.Fatalf("GetScheduledJobs: %v", err)
	}
	if len(promoted) != 1 || promoted[0].ID != schedJob.ID {
		t.Fatalf("promoted = %+v, want [%s]", promoted, schedJob.ID)
	}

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
	if failed, err := store.GetTenantJob(ctx, tenant, schedJob.ID); err != nil || failed.Status != model.NotificationJobStatusFailed ||
		failed.TotalCount != 0 || failed.SkippedCount != 0 || failed.CompletedAt == nil {
		t.Fatalf("unscanned dead-lettered job = %+v, %v", failed, err)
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

	recoverable, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil {
		t.Fatalf("GetRecoverableTenantPushJobs: %v", err)
	}
	if len(recoverable) != 1 || recoverable[0].ID != immJob.ID {
		t.Fatalf("recovery after pruning = %+v, want only unscanned job %s", recoverable, immJob.ID)
	}

	gotJob, err := store.GetTenantPublishJobByID(ctx, tenant, immJob.ID)
	if err != nil || gotJob.ID != immJob.ID || gotJob.TenantID != tenant {
		t.Fatalf("GetTenantPublishJobByID = (%+v, %v), want %s", gotJob, err, immJob.ID)
	}
	if _, err := store.GetTenantPublishJobByID(ctx, uuid.New(), immJob.ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant GetTenantPublishJobByID err = %v, want NotFound", err)
	}
}

func TestPostgresPushHandoffReleasePreservesAttemptsAndOwnership(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenant, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := store.CreateTenantUserJob(ctx, tenant, user.UID, &model.NotificationPayload{Title: "Overflow"}, PushSchedule{}); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(owner string, count int) []QueueHandoff {
		t.Helper()
		rows, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, owner, time.Minute, 4)
		if err != nil || len(rows) != count {
			t.Fatalf("%s claimed %v, %v, want %d", owner, rows, err, count)
		}
		return rows
	}
	first := claim("relay-1", 4)
	if err := store.AcknowledgeTenantPushJobPublication(ctx, tenant, first[1].DedupeKey); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleasePushJobHandoffs(ctx, "relay-1", first[1:]); err != nil {
		t.Fatal(err)
	}
	for _, row := range claim("relay-2", 2) {
		if row.AttemptCount != 0 || (row.ID != first[2].ID && row.ID != first[3].ID) {
			t.Fatalf("unexpected reclaimed handoff: %+v", row)
		}
	}
	if err := store.ReleasePushJobHandoffs(ctx, "relay-1", first[1:]); err != nil {
		t.Fatal(err)
	}
	claim("relay-3", 0)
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

func TestPostgresPushHandoffExhaustionSettlesOnlyUnsentRecipients(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	first := enrollPushRegistrationTestDevice(t, store, tenant)
	second := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := db.ExecContext(ctx, `UPDATE devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`, tenant, second.ID, first.UID); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "handoff-exhaustion")
	for _, device := range []TenantInstallation{first, second} {
		if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: device.ID.String(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	create := func() string {
		t.Helper()
		job, err := store.CreateTenantUserJob(ctx, tenant, first.UID, &model.NotificationPayload{Title: "two recipients"}, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE queue_handoffs SET max_attempts = 1 WHERE dedupe_key = $1`, job.ID); err != nil {
			t.Fatal(err)
		}
		return job.ID
	}

	claimHandoff := func(jobID, owner string) uuid.UUID {
		t.Helper()
		leases, err := store.ClaimPendingQueueHandoffs(ctx, QueueLanePush, QueueStageJob, owner, time.Minute, 1)
		if err != nil || len(leases) != 1 || leases[0].TenantID != tenant || leases[0].DedupeKey != jobID {
			t.Fatalf("claim handoff for %s = %+v, %v", jobID, leases, err)
		}
		return leases[0].ID
	}

	jobID := create()
	scanTenantPushJob(t, store, tenant, jobID, 2)
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, jobID, "", 3)
	if err != nil || len(ids) != 2 {
		t.Fatalf("pending receipts = (%v, %v)", ids, err)
	}
	claim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, ids[0], claim); err != nil {
		t.Fatal(err)
	}
	handoff := claimHandoff(jobID, "relay")
	if _, err := db.ExecContext(ctx, `
		CREATE FUNCTION reject_failed_job() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected failed-job write';
		END $$;
		CREATE TRIGGER reject_failed_job BEFORE UPDATE ON publish_jobs
		FOR EACH ROW WHEN (NEW.status = 'FAILED') EXECUTE FUNCTION reject_failed_job();`); err != nil {
		t.Fatal(err)
	}
	if status, err := store.RecordQueueHandoffFailure(ctx, handoff, "relay", 0, "queue full"); err == nil || status != "" {
		t.Fatalf("injected final failure = (%q, %v)", status, err)
	}
	var handoffStatus string
	var attempts int
	if err := db.QueryRowContext(ctx, `SELECT status, attempt_count FROM queue_handoffs WHERE id = $1`, handoff).Scan(&handoffStatus, &attempts); err != nil || handoffStatus != QueueHandoffPending || attempts != 0 {
		t.Fatalf("aborted transaction changed handoff: (%q, %d, %v)", handoffStatus, attempts, err)
	}
	if ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, jobID, "", 3); err != nil || len(ids) != 1 {
		t.Fatalf("aborted transaction changed pending receipts: (%v, %v)", ids, err)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER reject_failed_job ON publish_jobs`); err != nil {
		t.Fatal(err)
	}
	if status, err := store.RecordQueueHandoffFailure(ctx, handoff, "relay", 0, "queue full"); err != nil || status != QueueHandoffDeadLettered {
		t.Fatalf("final failure = (%q, %v)", status, err)
	}
	got, err := store.GetTenantJob(ctx, tenant, jobID)
	if err != nil || got.Status != model.NotificationJobStatusFailed || got.SkippedCount != 1 || got.CompletedAt != nil {
		t.Fatalf("failed job with in-flight claim = (%+v, %v)", got, err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, ids[1], uuid.New()); !errors.Is(err, ErrTenantPushRecipientDone) {
		t.Fatalf("late claim of unsent receipt = %v", err)
	}
	outcome := model.DeliveryReceipt{TenantID: tenant, JobID: jobID, ID: ids[0], ClaimID: claim, Status: model.DeliveryStatusSuccess}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{outcome, outcome}); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetTenantJob(ctx, tenant, jobID)
	if err != nil || got.Status != model.NotificationJobStatusFailed || got.SkippedCount != 1 || got.SuccessCount != 1 || got.CompletedAt == nil {
		t.Fatalf("failed job with late outcome = (%+v, %v)", got, err)
	}
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, jobID, "", 3)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("settled receipts = (%v, %v)", receipts, err)
	}
	for _, receipt := range receipts {
		if receipt.ID == ids[1] && (receipt.Status != model.DeliveryStatusSkipped || receipt.StatusReason != model.TenantPushReasonEnqueueFailed || receipt.DispatchedAt == nil) {
			t.Fatalf("unsent receipt = %+v", receipt)
		}
	}

	dispatchedID := create()
	scanTenantPushJob(t, store, tenant, dispatchedID, 2)
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, dispatchedID); err != nil {
		t.Fatal(err)
	}
	handoff = claimHandoff(dispatchedID, "relay")
	if status, err := store.RecordQueueHandoffFailure(ctx, handoff, "relay", 0, "ambiguous publication"); err != nil || status != QueueHandoffPublished {
		t.Fatalf("failure after successful fanout = (%q, %v)", status, err)
	}
	recovered, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil || len(recovered) != 1 || recovered[0].ID != dispatchedID || recovered[0].SkippedCount != 0 {
		t.Fatalf("accepted publication recovery = (%+v, %v)", recovered, err)
	}

	consumedID := create()
	handoff = claimHandoff(consumedID, "publisher")
	if _, err := db.ExecContext(ctx, `UPDATE queue_handoffs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, handoff); err != nil {
		t.Fatal(err)
	}
	retry := claimHandoff(consumedID, "relay")
	if retry != handoff {
		t.Fatalf("competing final lease = %v, want %s", retry, handoff)
	}
	if err := store.AcknowledgeTenantPushJobPublication(ctx, tenant, consumedID); err != nil {
		t.Fatal(err)
	}
	if status, err := store.RecordQueueHandoffFailure(ctx, retry, "relay", 0, "queue full on competing publisher"); err != nil || status != "" {
		t.Fatalf("competing failure after consumption = (%q, %v)", status, err)
	}
	if got, err := store.GetTenantJob(ctx, tenant, consumedID); err != nil || got.Status != model.NotificationJobStatusQueued || got.SkippedCount != 0 {
		t.Fatalf("competing failure altered worker-owned job: (%+v, %v)", got, err)
	}
	scanTenantPushJob(t, store, tenant, consumedID, 2)
	if pending, err := store.GetTenantPushRecipientBatch(ctx, tenant, consumedID, "", 3); err != nil || len(pending) != 2 {
		t.Fatalf("pending worker-owned recipients = (%v, %v)", pending, err)
	}

	legacyID := create()
	scanTenantPushJob(t, store, tenant, legacyID, 2)
	if _, err := db.ExecContext(ctx, `UPDATE queue_handoffs SET status = 'DEAD_LETTERED', attempt_count = max_attempts,
		dead_lettered_at = clock_timestamp() WHERE dedupe_key = $1`, legacyID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if done, err := store.RepairDeadLetteredPushHandoffs(ctx, 10); err != nil || !done {
			t.Fatalf("repair historical handoff = (%v, %v)", done, err)
		}
	}
	got, err = store.GetTenantJob(ctx, tenant, legacyID)
	if err != nil || got.Status != model.NotificationJobStatusFailed || got.SkippedCount != 2 || got.CompletedAt == nil {
		t.Fatalf("historical failed job = (%+v, %v)", got, err)
	}
}
