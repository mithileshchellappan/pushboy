package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func tenantPushJobTestTenant(t *testing.T, store *PostgresStore) uuid.UUID {
	t.Helper()
	tenant := pushRegistrationTestTenant(t, store)
	t.Cleanup(func() {
		if _, err := store.db.Exec(`DELETE FROM publish_jobs WHERE tenant_id = $1`, tenant); err != nil {
			t.Error(err)
		}
	})
	return tenant
}

func claimScanBatch(t *testing.T, store *PostgresStore, tenant uuid.UUID, jobID string) (model.PushBatch, int64) {
	t.Helper()
	plan, err := store.PlanTenantPush(t.Context(), tenant, jobID)
	if err != nil || len(plan.Ordinals) != 1 || plan.Ordinals[0] != 0 {
		t.Fatalf("plan for %s = %v, %v", jobID, plan, err)
	}
	batch := model.PushBatch{Job: model.JobItem{TenantID: tenant, ID: jobID}, Ordinal: plan.Ordinals[0], RouteVersions: plan.RouteVersions}
	epoch, err := store.ClaimTenantPushBatch(t.Context(), batch, time.Minute)
	if err != nil || epoch < 1 {
		t.Fatalf("claim for %s = %d, %v", jobID, epoch, err)
	}
	return batch, epoch
}

func scanTenantPushJob(t *testing.T, store *PostgresStore, tenant uuid.UUID, jobID string, wantTotal int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	batch, epoch := claimScanBatch(t, store, tenant, jobID)
	for {
		_, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 2)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	job, err := store.GetTenantJob(ctx, tenant, jobID)
	if err != nil || job.Status != model.NotificationJobStatusQueued || job.TotalCount != wantTotal || job.CompletedAt != nil {
		t.Fatalf("scanned job = %+v, %v, want QUEUED with %d recipients", job, err, wantTotal)
	}
}

func TestPostgresTenantSendWhileUserIsBeingDeleted(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenant, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	deletion, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = deletion.Rollback() }()
	var blocker int
	if err := deletion.QueryRowContext(ctx, `
		SELECT pg_backend_pid() FROM users WHERE tenant_id = $1 AND uid = $2 FOR NO KEY UPDATE`, tenant, user.UID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := store.CreateTenantUserJob(ctx, tenant, user.UID, &model.NotificationPayload{Title: "Hello"}, PushSchedule{})
		result <- err
	}()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var waiting bool
		if err := store.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("send finished before deletion committed: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
	if _, err := deletion.ExecContext(ctx, `UPDATE users SET deleted_at = clock_timestamp() WHERE tenant_id = $1 AND uid = $2`,
		tenant, user.UID); err != nil {
		t.Fatal(err)
	}
	if err := deletion.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, Errors.NotFound) {
		t.Fatalf("send after deletion committed = %v, want not found", err)
	}
}

func TestPostgresTenantUserDeletionRedactsPushJobsAndPreservesLateOutcome(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	sibling := enrollPushRegistrationTestDevice(t, store, tenant)
	firstOwner, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
	}, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "test", ExternalID: "delete-job-owner"}})
	if err != nil {
		t.Fatal(err)
	}
	uid := firstOwner.UID
	listQuery := NotificationListQuery{Limit: 10}
	if jobs, err := store.ListTenantUserNotifications(ctx, tenant, uid, listQuery); err != nil || len(jobs) != 0 {
		t.Fatalf("list notifications for existing user without jobs: %+v, %v", jobs, err)
	}
	if _, err := store.IdentifyInstallation(ctx, tenant, sibling.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: sibling.OwnershipVersion,
	}, InstallationIdentification{UID: &uid}); err != nil {
		t.Fatal(err)
	}
	payload := &model.NotificationPayload{Title: "Deletion test private payload", Body: "Redact all stored content"}
	createJob := func(scheduledAt *time.Time) string {
		t.Helper()
		job, err := store.CreateTenantUserJob(ctx, tenant, uid, payload, PushSchedule{ScheduledAt: scheduledAt})
		if err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	scheduledAt := time.Now().Add(-time.Minute)
	emptyJob := createJob(&scheduledAt)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := completeTenantPushJob(ctx, tx, tenant, emptyJob); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if job, err := store.GetTenantJob(ctx, tenant, emptyJob); err != nil || job.Status != model.NotificationJobStatusScheduled || job.CompletedAt != nil {
		t.Fatalf("outcome settlement changed an empty scheduled job: %+v, %v", job, err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "push-project")
	for _, deviceID := range []uuid.UUID{device.ID, sibling.ID} {
		if _, err := store.RegisterPush(ctx, tenant, deviceID, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: deviceID.String(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	unscannedJob := createJob(nil)
	failedJob := createJob(nil)
	scanTenantPushJob(t, store, tenant, failedJob, 2)
	if err := store.RecordTenantPushFanoutFailure(ctx, tenant, failedJob); err != nil {
		t.Fatal(err)
	}
	jobID := createJob(nil)
	scanTenantPushJob(t, store, tenant, jobID, 2)
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, jobID, "", 3)
	if err != nil || len(ids) != 2 {
		t.Fatalf("get recipients: %v, %v", ids, err)
	}
	claimID := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, ids[0], claimID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, jobID, ids[0], claimID); err != nil {
		t.Fatalf("pre-deletion admission: %v", err)
	}

	if err := store.DeleteTenantUser(ctx, tenant, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantUserJob(ctx, tenant, uid, payload, PushSchedule{}); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("create job for deleted user: %v", err)
	}
	if _, err := store.ListTenantUserNotifications(ctx, tenant, uid, listQuery); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("list notifications for deleted user: %v", err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, jobID, ids[0], claimID); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("recheck admission after deletion: %v", err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, ids[1], uuid.New()); !errors.Is(err, ErrTenantPushRecipientDone) {
		t.Fatalf("claim pending receipt after deletion: %v", err)
	}
	if jobs, err := store.GetScheduledJobs(ctx); err != nil || len(jobs) != 0 {
		t.Fatalf("scheduler found redacted jobs: %+v, %v", jobs, err)
	}

	assertJob := func(id string, status model.NotificationJobStatus, total, skipped, succeeded int, completed bool) {
		t.Helper()
		job, err := store.GetTenantJob(ctx, tenant, id)
		if err != nil || job.Payload != nil || job.Status != status || job.TotalCount != total || job.SkippedCount != skipped ||
			job.SuccessCount != succeeded || job.FailureCount != 0 || job.UnknownCount != 0 || (job.CompletedAt != nil) != completed {
			t.Fatalf("job %s after deletion: %+v, %v", id, job, err)
		}
	}
	assertJob(emptyJob, model.NotificationJobStatusCompleted, 0, 0, 0, true)
	assertJob(unscannedJob, model.NotificationJobStatusCompleted, 0, 0, 0, true)
	assertJob(failedJob, model.NotificationJobStatusFailed, 2, 2, 0, true)
	assertJob(jobID, model.NotificationJobStatusDispatched, 2, 1, 0, false)
	if _, err := store.GetTenantJob(ctx, uuid.New(), jobID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant job lookup after deletion: %v", err)
	}

	late := model.DeliveryReceipt{TenantID: tenant, JobID: jobID, ID: ids[0], ClaimID: claimID,
		Status: model.DeliveryStatusSuccess, DispatchedAt: time.Now().UTC()}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{late, late}); err != nil {
		t.Fatal(err)
	}
	assertJob(jobID, model.NotificationJobStatusCompleted, 2, 1, 1, true)
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, jobID, "", 3)
	if err != nil || len(receipts) != 2 || receipts[0].ID != ids[0] || receipts[0].Status != model.DeliveryStatusSuccess ||
		receipts[1].ID != ids[1] || receipts[1].Status != model.DeliveryStatusSkipped ||
		receipts[1].StatusReason != model.TenantPushReasonRecipientStale || receipts[1].DispatchedAt == nil {
		t.Fatalf("retained receipts after deletion: %+v, %v", receipts, err)
	}
}

func TestPostgresTenantPushScheduledDispatchAndLegacyIsolation(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant, otherTenant := tenantPushJobTestTenant(t, store), tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	sibling := enrollPushRegistrationTestDevice(t, store, tenant)
	departing := enrollPushRegistrationTestDevice(t, store, tenant)
	changeOwner := func(device TenantInstallation, target InstallationIdentification) TenantInstallation {
		t.Helper()
		updated, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		}, target)
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	device = changeOwner(device, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "test", ExternalID: "first"}})
	target := InstallationIdentification{UID: &device.UID}
	departing = changeOwner(departing, target)
	route := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.push")
	otherRoute := pushRegistrationTestProvider(t, store, otherTenant, model.APNS, "sandbox", "com.example.push")
	token := strings.Repeat("a1", 32)
	register := func(tenant, device, route uuid.UUID) TenantPushRegistration {
		t.Helper()
		result, err := store.RegisterPush(ctx, tenant, device, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: token,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	firstRegistration := register(tenant, device.ID, route)
	if _, err := store.RegisterPush(ctx, tenant, departing.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: strings.Repeat("a3", 32),
	}); err != nil {
		t.Fatal(err)
	}
	siblingToken := strings.Repeat("a2", 32)
	siblingRegistration, err := store.RegisterPush(ctx, tenant, sibling.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: siblingToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	foreignDevice := enrollPushRegistrationTestDevice(t, store, otherTenant)
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO users (tenant_id, uid, kind) VALUES ($1, $2, 'identified')`, otherTenant, device.UID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`, otherTenant, foreignDevice.ID, device.UID); err != nil {
		t.Fatal(err)
	}
	register(otherTenant, foreignDevice.ID, otherRoute)

	legacyID := device.UID.String()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO users (id) VALUES ($1)`, legacyID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := store.db.Exec(`DELETE FROM users WHERE tenant_id IS NULL AND id = $1`, legacyID); err != nil {
			t.Error(err)
		}
	})

	scheduledAt := time.Now().Add(-time.Minute)
	job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Scoped"}, PushSchedule{ScheduledAt: &scheduledAt})
	if err != nil || job.TenantID != tenant || job.UserID != legacyID || job.Status != model.NotificationJobStatusScheduled || job.TotalCount != 0 {
		t.Fatalf("scheduled job: %+v, %v", job, err)
	}
	if _, err := store.GetTenantJob(ctx, otherTenant, job.ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant job lookup: %v", err)
	}
	if _, err := store.ListTenantJobReceipts(ctx, otherTenant, job.ID, "", 1); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant receipt lookup: %v", err)
	}
	if receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 1); err != nil || len(receipts) != 0 {
		t.Fatalf("receipts at scheduling: %+v, %v", receipts, err)
	}

	forged := model.DeliveryReceipt{ID: uuid.NewString(), JobID: job.ID, ClaimID: uuid.New(), Status: model.DeliveryStatusFailed}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{forged}); err != nil {
		t.Fatal(err)
	}

	different := InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "test", ExternalID: "different"}}
	departing = changeOwner(departing, different)
	changeOwner(sibling, target)

	legacyJobID := uuid.NewString()
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO publish_jobs (id, user_id, payload, status, scheduled_at, total_count, success_count, failure_count, created_at)
		VALUES ($1, $2, '{"title":"Pre-tenant job"}', 'SCHEDULED', $3, 0, 0, 0, now())`, legacyJobID, legacyID, scheduledAt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := store.db.Exec(`DELETE FROM publish_jobs WHERE tenant_id IS NULL AND id = $1`, legacyJobID); err != nil {
			t.Error(err)
		}
	})
	claimedJobs, err := store.GetScheduledJobs(ctx)
	if err != nil || len(claimedJobs) != 1 || claimedJobs[0].ID != job.ID || claimedJobs[0].TenantID != tenant ||
		claimedJobs[0].UserID != legacyID || claimedJobs[0].Status != model.NotificationJobStatusQueued {
		t.Fatalf("scheduled queue jobs: %+v, %v", claimedJobs, err)
	}
	var legacyStatus model.NotificationJobStatus
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM publish_jobs WHERE tenant_id IS NULL AND id = $1`, legacyJobID).Scan(&legacyStatus); err != nil || legacyStatus != model.NotificationJobStatusScheduled {
		t.Fatalf("unassigned scheduled job = %s, err = %v", legacyStatus, err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 2)
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 1)
	if err != nil || len(receipts) != 1 || receipts[0].Status != model.DeliveryStatusPending || receipts[0].DispatchedAt != nil {
		t.Fatalf("first pending public receipt: %+v, %v", receipts, err)
	}
	page, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, receipts[0].ID, 1)
	if err != nil || len(page) != 1 || page[0].ID == receipts[0].ID {
		t.Fatalf("second pending public receipt: %+v, %v", page, err)
	}
	movedReceipt, retainedReceipt := receipts[0], page[0]
	if movedReceipt.DeviceID != device.ID {
		movedReceipt, retainedReceipt = retainedReceipt, movedReceipt
	}
	if movedReceipt.DeviceID != device.ID || movedReceipt.RegistrationID != firstRegistration.ID ||
		retainedReceipt.DeviceID != sibling.ID {
		t.Fatalf("wrong devices at dispatch: %+v, %+v", movedReceipt, retainedReceipt)
	}
	if refreshed, err := store.RegisterPush(ctx, tenant, sibling.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: siblingToken,
		ExpectedRegistrationID: &siblingRegistration.ID, ExpectedRegistrationVersion: siblingRegistration.RegistrationVersion,
	}); err != nil || refreshed.ID != siblingRegistration.ID || refreshed.RegistrationVersion != siblingRegistration.RegistrationVersion+1 {
		t.Fatalf("confirm scheduled recipient: %+v, %v", refreshed, err)
	}
	moved := changeOwner(device, different)
	changeOwner(moved, target)
	changeOwner(departing, target)
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 3)
	if err != nil || len(ids) != 2 || ids[0] != receipts[0].ID || ids[1] != page[0].ID {
		t.Fatalf("scheduled recipients changed: %v, %v", ids, err)
	}
	receiptID := movedReceipt.ID
	movedClaim, retainedClaim := uuid.New(), uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, otherTenant, job.ID, receiptID, movedClaim); !errors.Is(err, ErrTenantPushRecipientDone) {
		t.Fatalf("cross-tenant send claim: %v", err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, receiptID, movedClaim); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("stale ownership claim: %v", err)
	}

	outcome := model.DeliveryReceipt{TenantID: tenant, JobID: job.ID, ID: receiptID, ClaimID: movedClaim, Status: model.DeliveryStatusSkipped}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{outcome, outcome}); err != nil {
		t.Fatal(err)
	}
	pending, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || pending.Status != model.NotificationJobStatusQueued || pending.TotalCount != 2 || pending.SkippedCount != 1 ||
		pending.SuccessCount != 0 || pending.CompletedAt != nil {
		t.Fatalf("job with one pending receipt: %+v, %v", pending, err)
	}
	if attempt, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, retainedReceipt.ID, retainedClaim); err != nil || attempt.Token != siblingToken {
		t.Fatalf("reconfirmed sibling claim: %v", err)
	}
	if attempt, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, retainedReceipt.ID, retainedClaim); err != nil ||
		attempt.RegistrationVersion != siblingRegistration.RegistrationVersion+1 {
		t.Fatalf("admit reconfirmed sibling: %+v, %v", attempt, err)
	}
	success := model.DeliveryReceipt{TenantID: tenant, JobID: job.ID, ID: retainedReceipt.ID, ClaimID: retainedClaim, Status: model.DeliveryStatusSuccess}
	unscoped := success
	unscoped.TenantID = uuid.Nil
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{unscoped, success, success}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	finished, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || finished.TotalCount != 2 || finished.SuccessCount != 1 || finished.FailureCount != 0 || finished.SkippedCount != 1 ||
		finished.Status != model.NotificationJobStatusCompleted || finished.CompletedAt == nil {
		t.Fatalf("scheduled job after fanout finalization: %+v, %v", finished, err)
	}
	receipts, err = store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 3)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("finished scheduled receipts: %+v, %v", receipts, err)
	}
	for _, receipt := range receipts {
		if receipt.ID == receiptID && (receipt.Status != model.DeliveryStatusSkipped ||
			receipt.StatusReason != model.TenantPushReasonRecipientStale) {
			t.Fatalf("stale scheduled receipt: %+v", receipt)
		}
	}
	partialJob, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Partial"}, PushSchedule{})
	if err != nil || partialJob.TotalCount != 0 {
		t.Fatalf("immediate job at acceptance: %+v, %v", partialJob, err)
	}
	scanTenantPushJob(t, store, tenant, partialJob.ID, 3)
	ids, err = store.GetTenantPushRecipientBatch(ctx, tenant, partialJob.ID, "", 1)
	if err != nil || len(ids) != 1 {
		t.Fatalf("fetch partial job recipient: %v, %v", ids, err)
	}
	partialClaim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, partialJob.ID, ids[0], partialClaim); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTenantPushFanoutFailure(ctx, otherTenant, partialJob.ID); err != nil {
		t.Fatal(err)
	}
	if stillQueued, err := store.GetTenantJob(ctx, tenant, partialJob.ID); err != nil ||
		stillQueued.Status != model.NotificationJobStatusQueued {
		t.Fatalf("foreign enqueue failure changed job: %+v, %v", stillQueued, err)
	}
	if err := store.RecordTenantPushFanoutFailure(ctx, tenant, partialJob.ID); err != nil {
		t.Fatal(err)
	}
	if failed, err := store.GetTenantJob(ctx, tenant, partialJob.ID); err != nil ||
		failed.Status != model.NotificationJobStatusFailed || failed.SkippedCount != 2 || failed.CompletedAt != nil {
		t.Fatalf("enqueue failure did not preserve outstanding claim: %+v, %v", failed, err)
	}

	unknown := model.DeliveryReceipt{TenantID: tenant, JobID: partialJob.ID, ID: ids[0], ClaimID: partialClaim,
		Status: model.DeliveryStatusUnknown, StatusReason: "unchecked provider reply with " + token}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{unknown, unknown}); err != nil {
		t.Fatal(err)
	}
	if failed, err := store.GetTenantJob(ctx, tenant, partialJob.ID); err != nil ||
		failed.Status != model.NotificationJobStatusFailed || failed.SkippedCount != 2 ||
		failed.UnknownCount != 1 || failed.FailureCount != 0 || failed.CompletedAt == nil {
		t.Fatalf("late outcome did not settle failed job: %+v, %v", failed, err)
	}
	receipts, err = store.ListTenantJobReceipts(ctx, tenant, partialJob.ID, "", 3)
	if err != nil || len(receipts) != 3 || receipts[0].ID != unknown.ID ||
		receipts[0].Status != model.DeliveryStatusUnknown || receipts[0].StatusReason != model.TenantPushReasonDeliveryUnknown ||
		receipts[1].StatusReason != model.TenantPushReasonEnqueueFailed || receipts[2].StatusReason != model.TenantPushReasonEnqueueFailed {
		t.Fatalf("delayed outcome receipt or enqueue failure changed: %+v, %v", receipts, err)
	}

}

func TestPostgresTenantPushGuardedInvalidationAndDuplicateClaims(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "push-project")
	token := "example-unredacted-fcm-token"

	register := func(prior *TenantPushRegistration) (TenantPushRegistration, TenantPushRegistrationChange) {
		t.Helper()
		request := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: token}
		if prior != nil {
			request.ExpectedRegistrationID = &prior.ID
			request.ExpectedRegistrationVersion = prior.RegistrationVersion
		}
		registration, err := store.RegisterPush(ctx, tenant, device.ID, request)
		if err != nil {
			t.Fatal(err)
		}
		return registration, request
	}
	first, _ := register(nil)
	createJob := func(status model.NotificationJobStatus) (string, string) {
		t.Helper()
		job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Scoped"}, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		scanTenantPushJob(t, store, tenant, job.ID, 1)
		ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 2)
		if err != nil || len(ids) != 1 {
			t.Fatalf("job recipients: %v, %v", ids, err)
		}
		if status == model.NotificationJobStatusInProgress {
			if _, err := store.db.ExecContext(ctx, `UPDATE publish_jobs SET status = $3 WHERE tenant_id = $1 AND id = $2`,
				tenant, job.ID, status); err != nil {
				t.Fatal(err)
			}
		} else if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
			t.Fatal(err)
		}
		return job.ID, ids[0]
	}

	jobID, receiptID := createJob(model.NotificationJobStatusInProgress)
	const count = 8
	errs := make([]error, count)
	attempts := make([]TenantPushAttempt, count)
	claims := make([]uuid.UUID, count)
	runConcurrently(count, func(i int) {
		claims[i] = uuid.New()
		attempts[i], errs[i] = store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, claims[i])
	})
	claimed := 0
	var claimID uuid.UUID
	for i, err := range errs {
		switch {
		case err == nil:
			claimed++
			claimID = claims[i]
			want := TenantPushAttempt{Token: token, Platform: model.FCM,
				ProviderRef: model.ProviderRef{TenantID: tenant, RouteID: route}, CredentialVersion: 1, RegistrationVersion: first.RegistrationVersion}
			if attempts[i] != want {
				t.Fatalf("claimed wrong route or token: %+v", attempts[i])
			}
		case errors.Is(err, ErrTenantPushRecipientDone):
		default:
			t.Fatal(err)
		}
	}
	if claimed != 1 {
		t.Fatalf("concurrent claim winners: %d", claimed)
	}

	if recovered, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil || recovered.Token != token {
		t.Fatalf("own ambiguous claim could not be recovered: %v", err)
	}
	wrongClaim := model.DeliveryReceipt{TenantID: tenant, JobID: jobID, ID: receiptID, ClaimID: uuid.New(),
		Status: model.DeliveryStatusFailed, StatusReason: model.TenantPushReasonInvalidRegistration, InvalidateRegistration: true,
		AdmittedRegistrationVersion: first.RegistrationVersion}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{wrongClaim}); err != nil {
		t.Fatal(err)
	}
	admitted, err := store.CheckTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID)
	if err != nil {
		t.Fatalf("outcome from foreign claim settled the receipt: %v", err)
	}

	refreshed, confirmation := register(&first)
	if refreshed.ID != first.ID || refreshed.RegistrationVersion != first.RegistrationVersion+1 {
		t.Fatalf("expected same registration with a new version: %+v", refreshed)
	}
	if current, err := store.CheckTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil ||
		current.RegistrationVersion != refreshed.RegistrationVersion {
		t.Fatalf("registration reconfirmed after claim: %+v, %v", current, err)
	}

	invalid := model.DeliveryReceipt{TenantID: tenant, JobID: jobID, ID: receiptID, ClaimID: claimID, Status: model.DeliveryStatusFailed,
		StatusReason: model.TenantPushReasonInvalidRegistration, InvalidateRegistration: true,
		AdmittedRegistrationVersion: admitted.RegistrationVersion}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{invalid, invalid}); err != nil {
		t.Fatal(err)
	}
	if current, err := store.GetPushRegistration(ctx, tenant, device.ID); err != nil || current != refreshed {
		t.Fatalf("old outcome changed refreshed registration: %+v, %v", current, err)
	}
	if job, err := store.GetTenantJob(ctx, tenant, jobID); err != nil || job.FailureCount != 1 ||
		job.Status != model.NotificationJobStatusCompleted {
		t.Fatalf("old outcome double-counted: %+v, %v", job, err)
	}

	jobID, receiptID = createJob(model.NotificationJobStatusDispatched)
	claimID = uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE provider_configs SET credential_version = credential_version + 1
		WHERE tenant_id = $1 AND id = $2`, tenant, route); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("credential version changed after claim: %v", err)
	}
	invalid.JobID, invalid.ID, invalid.ClaimID = jobID, receiptID, claimID
	invalid.AdmittedRegistrationVersion = refreshed.RegistrationVersion
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{invalid}); err != nil {
		t.Fatal(err)
	}
	if current, err := store.GetPushRegistration(ctx, tenant, device.ID); err != nil || current != refreshed {
		t.Fatalf("old provider route invalidated registration: %+v, %v", current, err)
	}

	jobID, receiptID = createJob(model.NotificationJobStatusDispatched)
	claimID = uuid.New()
	if attempt, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil || attempt.CredentialVersion != 2 {
		t.Fatalf("new provider route not used: %+v, %v", attempt, err)
	}
	invalid.JobID, invalid.ID, invalid.ClaimID = jobID, receiptID, claimID
	staleSince := refreshed.ConfirmedAt.Add(-time.Millisecond)
	invalid.TokenInvalidSince = &staleSince
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{invalid}); err != nil {
		t.Fatal(err)
	}
	if current, err := store.GetPushRegistration(ctx, tenant, device.ID); err != nil || current != refreshed {
		t.Fatalf("obsolete provider timestamp changed registration: %+v, %v", current, err)
	}

	jobID, receiptID = createJob(model.NotificationJobStatusDispatched)
	claimID = uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil {
		t.Fatal(err)
	}
	invalid.JobID, invalid.ID, invalid.ClaimID = jobID, receiptID, claimID
	invalid.TokenInvalidSince = nil
	pendingJobID, pendingReceiptID := createJob(model.NotificationJobStatusDispatched)
	if _, err := db.ExecContext(ctx, `
		ALTER TABLE publish_jobs ADD CONSTRAINT reject_test_completion CHECK (status <> 'COMPLETED') NOT VALID
	`); err != nil {
		t.Fatal(err)
	}
	var pgErr *pq.Error
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{invalid}); !errors.As(err, &pgErr) || pgErr.Constraint != "reject_test_completion" {
		t.Fatalf("apply invalidation with completion blocked: %v", err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil {
		t.Fatalf("rolled-back invalidation changed claim or registration: %v", err)
	}
	if _, err := db.ExecContext(ctx, "ALTER TABLE publish_jobs DROP CONSTRAINT reject_test_completion"); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{invalid}); err != nil {
		t.Fatal(err)
	}
	current, err := store.GetPushRegistration(ctx, tenant, device.ID)
	expected := refreshed
	expected.Valid = false
	expected.InvalidatedAt = current.InvalidatedAt
	expected.InvalidationReason = "provider_invalid_token"
	if err != nil || current != expected || current.InvalidatedAt.IsZero() || current.InvalidatedAt.Location() != time.UTC ||
		!current.InvalidatedAt.After(refreshed.ConfirmedAt) {
		t.Fatalf("current registration was not invalidated: %+v, %v", current, err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{invalid}); err != nil {
		t.Fatal(err)
	}
	if job, err := store.GetTenantJob(ctx, tenant, jobID); err != nil || job.FailureCount != 1 || job.Status != model.NotificationJobStatusCompleted {
		t.Fatalf("invalidation retry settled incorrectly: %+v, %v", job, err)
	}
	if replay, err := store.RegisterPush(ctx, tenant, device.ID, confirmation); err != nil || replay != current {
		t.Fatalf("replay changed provider invalidation evidence: %+v, %v", replay, err)
	}

	job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Empty"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 0)
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	if finished, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil ||
		finished.Status != model.NotificationJobStatusCompleted || finished.CompletedAt == nil {
		t.Fatalf("empty job did not finish: %+v, %v", finished, err)
	}
	reconfirmed, _ := register(&current)
	if !reconfirmed.Valid || reconfirmed.ID != current.ID || reconfirmed.RegistrationVersion != current.RegistrationVersion+1 ||
		!reconfirmed.ConfirmedAt.After(current.ConfirmedAt) || !reconfirmed.InvalidatedAt.IsZero() || reconfirmed.InvalidationReason != "" {
		t.Fatalf("reconfirmation did not clear invalidation evidence: %+v", reconfirmed)
	}
	jobID, receiptID = createJob(model.NotificationJobStatusDispatched)
	latest, _ := register(&reconfirmed)
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, pendingJobID, pendingReceiptID, uuid.New()); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("receipt from before registration invalidation was admitted after reactivation: %v", err)
	}
	for _, tc := range []struct {
		reason  string
		version int64
		valid   bool
	}{
		{"registration_mismatch", reconfirmed.RegistrationVersion, true},
		{"third_party_auth_failed", latest.RegistrationVersion, true},
		{"payload_too_large", latest.RegistrationVersion, true},
		{"registration_mismatch", latest.RegistrationVersion, false},
	} {
		claimID = uuid.New()
		if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, claimID); err != nil {
			t.Fatal(err)
		}
		failure := model.DeliveryReceipt{TenantID: tenant, JobID: jobID, ID: receiptID, ClaimID: claimID,
			Status: model.DeliveryStatusFailed, StatusReason: tc.reason, InvalidateRegistration: tc.reason == "registration_mismatch",
			AdmittedRegistrationVersion: tc.version}
		if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{failure}); err != nil {
			t.Fatal(err)
		}
		receipts, err := store.ListTenantJobReceipts(ctx, tenant, jobID, "", 2)
		if err != nil || len(receipts) != 1 || receipts[0].StatusReason != tc.reason {
			t.Errorf("receipt for %s: %+v, %v", tc.reason, receipts, err)
		}
		if got, err := store.GetPushRegistration(ctx, tenant, device.ID); err != nil || got.Valid != tc.valid {
			t.Fatalf("registration after %s at version %d: %+v, %v", tc.reason, tc.version, got, err)
		}
		if tc.valid {
			jobID, receiptID = createJob(model.NotificationJobStatusDispatched)
		}
	}
}

func TestPostgresTenantPushAdmissionWaitsForConcurrentChanges(t *testing.T) {
	store := tenantKeyManagementStore(t)
	const changeOwner = `
		UPDATE devices SET user_uid = $3, ownership_version = ownership_version + 1
		WHERE tenant_id = $1 AND id = $2`
	for _, tt := range []struct {
		name     string
		update   string
		args     []string
		discard  bool
		eligible bool
		keepOpen bool
	}{
		{name: "ownership changed", update: changeOwner, args: []string{"device", "owner"}},
		{name: "stalled switch", update: changeOwner, args: []string{"device", "owner"}, keepOpen: true},
		{name: "ownership rollback", update: changeOwner, args: []string{"device", "owner"}, discard: true},
		{name: "active registration reconfirmed", args: []string{"registration"}, eligible: true, update: `
			UPDATE tokens SET registration_version = registration_version + 1,
				registration_activation_version = COALESCE(registration_activation_version, registration_version)
			WHERE tenant_id = $1 AND registration_id = $2`},
		{name: "registration invalidated", args: []string{"registration"}, update: `
			UPDATE tokens SET is_deleted = TRUE WHERE tenant_id = $1 AND registration_id = $2`},
		{name: "credential rotated", args: []string{"route"}, update: `
			UPDATE provider_configs SET credential_version = credential_version + 1 WHERE tenant_id = $1 AND id = $2`},
		{name: "tenant disabled", update: `UPDATE tenants SET disabled_at = clock_timestamp() WHERE id = $1`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			tenant := tenantPushJobTestTenant(t, store)
			device := enrollPushRegistrationTestDevice(t, store, tenant)
			other := enrollPushRegistrationTestDevice(t, store, tenant)
			route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "push-project")
			registration, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
				OperationID: uuid.New(), ProviderConfigID: route, Token: "concurrent-endpoint",
			})
			if err != nil {
				t.Fatal(err)
			}
			job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Test"}, PushSchedule{})
			if err != nil {
				t.Fatal(err)
			}
			scanTenantPushJob(t, store, tenant, job.ID, 1)
			ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 2)
			if err != nil || len(ids) != 1 {
				t.Fatalf("fetch recipient: %v, %v", ids, err)
			}
			claimID := uuid.New()
			if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claimID); err != nil {
				t.Fatal(err)
			}

			change, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = change.Rollback() }()
			fixture := map[string]uuid.UUID{"device": device.ID, "owner": other.UID, "registration": registration.ID, "route": route}
			args := []any{tenant}
			for _, key := range tt.args {
				args = append(args, fixture[key])
			}
			if _, err := change.ExecContext(ctx, tt.update, args...); err != nil {
				t.Fatal(err)
			}
			var blocker int
			if err := change.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); err != nil {
				t.Fatal(err)
			}

			admission := make(chan error, 1)
			admitCtx, cancelAdmission := context.WithCancel(ctx)
			defer cancelAdmission()
			go func() {
				_, err := store.CheckTenantPushRecipient(admitCtx, tenant, job.ID, ids[0], claimID)
				admission <- err
			}()
			wait := time.NewTicker(20 * time.Millisecond)
			defer wait.Stop()
			for {
				var blocked bool
				if err := store.db.QueryRowContext(ctx, `
					SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`,
					blocker).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-admission:
					t.Fatalf("admission finished before the open update: %v", err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-wait.C:
				}
			}
			if tt.keepOpen {
				cancelAdmission()
				select {
				case err := <-admission:
					if ctx.Err() != nil || err == nil || errors.Is(err, ErrTenantPushRecipientStale) {
						t.Fatalf("stalled admission did not fail after cancellation: %v", err)
					}
				case <-ctx.Done():
					t.Fatal("stalled admission ignored cancellation")
				}
				return
			}
			if tt.discard {
				err = change.Rollback()
			} else {
				err = change.Commit()
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-admission:
				if eligible := tt.discard || tt.eligible; (eligible && err != nil) || (!eligible && !errors.Is(err, ErrTenantPushRecipientStale)) {
					t.Fatalf("admission after concurrent update: %v", err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func newPushClaimTarget(t *testing.T, store *PostgresStore) (*PublishJob, string) {
	t.Helper()
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(t.Context(), tenant, uid, &model.NotificationPayload{Title: "Claim"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	ids, done, err := store.ScanTenantPushPage(t.Context(), batch, epoch, 1)
	if err != nil || !done || len(ids) != 1 {
		t.Fatalf("claim page = %v, %v, %v", ids, done, err)
	}
	return job, ids[0]
}

func TestPostgresTenantPushClaimCommitFailure(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	job, id := newPushClaimTarget(t, store)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `
		CREATE FUNCTION reject_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'claim commit rejected';
		END $$;
		CREATE CONSTRAINT TRIGGER reject_claim AFTER UPDATE ON delivery_receipts
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_claim()`); err != nil {
		t.Fatal(err)
	}
	attempt, err := store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, id, uuid.New())
	if attempt != (TenantPushAttempt{}) || err == nil || !strings.Contains(err.Error(), "claim commit rejected") {
		t.Fatalf("claim despite failed commit: %v", err)
	}
	if ids, err := store.GetTenantPushRecipientBatch(ctx, job.TenantID, job.ID, "", 2); err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("pending after failed commit: %v, %v", ids, err)
	}
}

func TestPostgresTenantPushAdmissionRejectsRotationDuringClaim(t *testing.T) {
	store := tenantKeyManagementStore(t)
	job, id := newPushClaimTarget(t, store)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	var route uuid.UUID
	if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid(), provider_config_id FROM delivery_receipts WHERE id=$1 FOR UPDATE", id).Scan(&pid, &route); err != nil {
		t.Fatal(err)
	}
	claimID := uuid.New()
	claimed := make(chan error, 1)
	go func() {
		attempt, err := store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, id, claimID)
		if err == nil && (attempt.ProviderRef.RouteID != route || attempt.CredentialVersion != 1) {
			err = errors.New("wrong route or revision in claim snapshot")
		}
		claimed <- err
	}()
	waitForPrivateLALock(t, ctx, store.db, pid)
	if _, err := tx.ExecContext(ctx, "UPDATE provider_configs SET credential_version=2 WHERE tenant_id=$1 AND id=$2", job.TenantID, route); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, job.TenantID, job.ID, id, claimID); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("admission after rotation: %v", err)
	}
}

func TestPostgresTenantPushRetryWaitsBehindFanoutFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Retry"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 1)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM publish_jobs WHERE id=$1 FOR NO KEY UPDATE`, job.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	claimID := uuid.New()
	var id string
	if err := tx.QueryRowContext(ctx, `UPDATE delivery_receipts SET status='SENDING', claim_id=$2, claimed_at=now() WHERE job_id=$1 RETURNING id`, job.ID, claimID).Scan(&id); err != nil {
		t.Fatal(err)
	}

	failed := make(chan error, 1)
	go func() { failed <- store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID) }()
	failing := waitForPrivateLALock(t, ctx, store.db, pid)
	store.pushSlots = make(dbSlots, 1)
	retried := make(chan error, 1)
	go func() {
		_, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, id, claimID)
		retried <- err
	}()
	waitForPrivateLALock(t, ctx, store.db, failing)
	waiting, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if _, err := store.CheckTenantPushRecipient(waiting, tenant, job.ID, id, claimID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admission waiting for capacity: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
	if err := <-retried; err != nil {
		t.Fatalf("same claim retry after fanout failure: %v", err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, id, uuid.New()); !errors.Is(err, ErrTenantPushRecipientDone) {
		t.Fatalf("different claim after fanout failure: %v", err)
	}
}

func TestPostgresTenantPushSiblingClaimsShareJobLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	firstDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	siblingDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := store.db.ExecContext(ctx, `UPDATE devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`,
		tenant, siblingDevice.ID, firstDevice.UID); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "push-project")
	for _, device := range []TenantInstallation{firstDevice, siblingDevice} {
		if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: device.ID.String(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Concurrent claims"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 2)
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 3)
	if err != nil || len(ids) != 2 {
		t.Fatalf("recipients: %v, %v", ids, err)
	}
	blocker, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	var blockerPID int
	if err := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM delivery_receipts WHERE id = $1 FOR UPDATE`, ids[0]).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}

	claimID := uuid.New()
	firstClaim := make(chan error, 1)
	go func() {
		_, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claimID)
		firstClaim <- err
	}()
	waitForBlock := func(pid int) int {
		t.Helper()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var waitingPID int
			err := store.db.QueryRowContext(ctx, `SELECT COALESCE(min(pid), 0) FROM pg_stat_activity
				WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))`, pid).Scan(&waitingPID)
			if err != nil {
				t.Fatal(err)
			}
			if waitingPID != 0 {
				return waitingPID
			}
			select {
			case <-ctx.Done():
				t.Fatalf("no transaction blocked by PID %d: %v", pid, ctx.Err())
			case <-ticker.C:
			}
		}
	}
	firstClaimPID := waitForBlock(blockerPID)

	siblingClaim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[1], siblingClaim); err != nil {
		t.Fatalf("sibling claim waited for the blocked claim: %v", err)
	}
	failure := make(chan error, 1)
	go func() {
		failure <- store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID)
	}()
	waitForBlock(firstClaimPID)
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-firstClaim; err != nil {
		t.Fatal(err)
	}
	if err := <-failure; err != nil {
		t.Fatal(err)
	}
	updated, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || updated.Status != model.NotificationJobStatusFailed || updated.SkippedCount != 0 {
		t.Fatalf("enqueue failure unexpectedly skipped claimed receipts: %+v, %v", updated, err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, ids[0], claimID); err != nil {
		t.Fatalf("enqueue failure removed first claim: %v", err)
	}
}

func TestPostgresTenantPushCrashRecoveryAndClaimExpiration(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}

	tenant := tenantPushJobTestTenant(t, store)
	firstDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	secondDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := store.db.ExecContext(ctx, `UPDATE devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`,
		tenant, secondDevice.ID, firstDevice.UID); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "recovery-project")
	for _, device := range []TenantInstallation{firstDevice, secondDevice} {
		if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: device.ID.String(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	queuedJob, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Orphaned queued"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10); err != nil || len(jobs) != 0 {
		t.Fatalf("recovery bypassed the pending handoff: %+v, %v", jobs, err)
	}
	if err := store.AcknowledgeTenantPushJobPublication(ctx, tenant, queuedJob.ID); err != nil {
		t.Fatal(err)
	}
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 30*time.Second, 10); err != nil || len(jobs) != 0 {
		t.Fatalf("fresh queued job should not be recovered with 30s minAge: %+v, %v", jobs, err)
	}
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10, queuedJob.ID); err != nil || len(jobs) != 0 {
		t.Fatalf("excluded queued job should not be returned: %+v, %v", jobs, err)
	}
	recovered, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil || len(recovered) != 1 || recovered[0].ID != queuedJob.ID {
		t.Fatalf("startup recovery = %+v, %v, want [%s]", recovered, err, queuedJob.ID)
	}

	if ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, queuedJob.ID, "", 10); err != nil || len(ids) != 0 {
		t.Fatalf("reading unscanned job produced recipients = %v, %v", ids, err)
	}
	scanTenantPushJob(t, store, tenant, queuedJob.ID, 2)
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, queuedJob.ID, "", 10)
	if err != nil || len(ids) != 2 {
		t.Fatalf("recipients = %v, %v", ids, err)
	}
	claim1 := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, queuedJob.ID, ids[0], claim1); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, queuedJob.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{
		ID: ids[0], TenantID: tenant, JobID: queuedJob.ID, ClaimID: claim1,
		Status: model.DeliveryStatusSuccess, DispatchedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE publish_jobs SET created_at = now() - INTERVAL '1 minute' WHERE id = $1`, queuedJob.ID); err != nil {
		t.Fatal(err)
	}
	recovered, err = store.GetRecoverableTenantPushJobs(ctx, 30*time.Second, 10)
	if err != nil || len(recovered) != 1 || recovered[0].ID != queuedJob.ID {
		t.Fatalf("aged DISPATCHED job recovery = %+v, %v", recovered, err)
	}
	remaining, err := store.GetTenantPushRecipientBatch(ctx, tenant, queuedJob.ID, "", 10)
	if err != nil || len(remaining) != 1 || remaining[0] != ids[1] {
		t.Fatalf("remaining pending recipients = %v, %v, want [%s]", remaining, err, ids[1])
	}

	claim2 := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, queuedJob.ID, ids[1], claim2); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, 5*time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	afterFreshReconcile, err := store.GetTenantJob(ctx, tenant, queuedJob.ID)
	if err != nil || afterFreshReconcile.Status != model.NotificationJobStatusDispatched || afterFreshReconcile.UnknownCount != 0 {
		t.Fatalf("fresh SENDING claim should not expire: %+v, %v", afterFreshReconcile, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE delivery_receipts SET claimed_at = now() - INTERVAL '6 minutes' WHERE id = $1`, ids[1]); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, 15*time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	afterLongTimeout, err := store.GetTenantJob(ctx, tenant, queuedJob.ID)
	if err != nil || afterLongTimeout.Status != model.NotificationJobStatusDispatched || afterLongTimeout.UnknownCount != 0 {
		t.Fatalf("6-minute claim should not expire with 15m claimTimeout: %+v, %v", afterLongTimeout, err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, 5*time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	completedJob, err := store.GetTenantJob(ctx, tenant, queuedJob.ID)
	if err != nil || completedJob.Status != model.NotificationJobStatusCompleted || completedJob.SuccessCount != 1 ||
		completedJob.UnknownCount != 1 || completedJob.CompletedAt == nil {
		t.Fatalf("job after expired claim reconcile = %+v, %v", completedJob, err)
	}
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, queuedJob.ID, "", 10)
	if err != nil || len(receipts) != 2 {
		t.Fatalf("receipts = %+v, %v", receipts, err)
	}
	foundUnknown := false
	for _, r := range receipts {
		if r.ID == ids[1] {
			if r.Status != model.DeliveryStatusUnknown || r.StatusReason != model.TenantPushReasonDeliveryUnknown || r.DispatchedAt == nil {
				t.Fatalf("expired receipt = %+v, want UNKNOWN delivery_unknown", r)
			}
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("missing expired receipt %s in %+v", ids[1], receipts)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{
		ID: ids[1], TenantID: tenant, JobID: queuedJob.ID, ClaimID: claim2,
		Status: model.DeliveryStatusSuccess, DispatchedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatal(err)
	}
	afterLateOutcome, err := store.GetTenantJob(ctx, tenant, queuedJob.ID)
	if err != nil || afterLateOutcome.SuccessCount != 1 || afterLateOutcome.UnknownCount != 1 {
		t.Fatalf("late outcome altered counters: %+v, %v", afterLateOutcome, err)
	}

	interrupted, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Before finalization"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AcknowledgeTenantPushJobPublication(ctx, tenant, interrupted.ID); err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, interrupted.ID)
	claimed, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 3)
	if err != nil || !done || len(claimed) != 2 {
		t.Fatalf("final page = %v, %t, %v", claimed, done, err)
	}
	for _, id := range claimed {
		if _, err := store.ClaimTenantPushRecipient(ctx, tenant, interrupted.ID, id, uuid.New()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE delivery_receipts SET claimed_at = now() - INTERVAL '6 minutes' WHERE job_id = $1`, interrupted.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, 5*time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	if job, err := store.GetTenantJob(ctx, tenant, interrupted.ID); err != nil || job.Status != model.NotificationJobStatusCompleted ||
		job.UnknownCount != 2 || job.CompletedAt == nil {
		t.Fatalf("claims orphaned before finalization = %+v, %v", job, err)
	}

	past := time.Now().UTC().Add(-time.Minute)
	schedJob, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Scheduled orphan"}, PushSchedule{ScheduledAt: &past})
	if err != nil {
		t.Fatal(err)
	}
	due, err := store.GetScheduledJobs(ctx)
	if err != nil || len(due) != 1 || due[0].ID != schedJob.ID {
		t.Fatalf("GetScheduledJobs = %+v, %v", due, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM queue_handoffs WHERE lane = 'push' AND stage = 'job' AND dedupe_key = $1`, schedJob.ID); err != nil {
		t.Fatal(err)
	}
	recovered, err = store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil || len(recovered) != 1 || recovered[0].ID != schedJob.ID {
		t.Fatalf("scheduled orphan recovery = %+v, %v", recovered, err)
	}

	emptyUser, err := store.CreateTenantUser(ctx, tenant, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyJob, err := store.CreateTenantUserJob(ctx, tenant, emptyUser.UID, &model.NotificationPayload{Title: "Empty orphan"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, 5*time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{schedJob.ID, emptyJob.ID} {
		if job, err := store.GetTenantJob(ctx, tenant, id); err != nil || job.Status != model.NotificationJobStatusQueued || job.CompletedAt != nil || job.TotalCount != 0 {
			t.Fatalf("reconciliation settled an unscanned job = %+v, %v", job, err)
		}
	}
	scanTenantPushJob(t, store, tenant, emptyJob.ID, 0)
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, emptyJob.ID); err != nil {
		t.Fatal(err)
	}
	settledEmpty, err := store.GetTenantJob(ctx, tenant, emptyJob.ID)
	if err != nil || settledEmpty.Status != model.NotificationJobStatusCompleted || settledEmpty.CompletedAt == nil {
		t.Fatalf("finalized 0-recipient job = %+v, %v, want COMPLETED", settledEmpty, err)
	}

	if err := store.DeleteTenantUser(ctx, tenant, firstDevice.UID); err != nil {
		t.Fatal(err)
	}
	recovered, err = store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil || len(recovered) != 0 {
		t.Fatalf("redacted job should not be recovered: %+v, %v", recovered, err)
	}
}

func TestPostgresTenantPushRecoveryMigrationDownUp(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	requireClaimedAt := func(want bool) {
		t.Helper()
		var exists bool
		if err := db.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = 'delivery_receipts' AND column_name = 'claimed_at')`).Scan(&exists); err != nil || exists != want {
			t.Fatalf("delivery_receipts.claimed_at present = %t, want %t: %v", exists, want, err)
		}
	}
	if err := m.Migrate(39); err != nil {
		t.Fatalf("apply migration 39: %v", err)
	}
	requireClaimedAt(true)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("roll back migration 39: %v", err)
	}
	requireClaimedAt(false)
	if err := m.Migrate(39); err != nil {
		t.Fatalf("reapply migration 39: %v", err)
	}
	requireClaimedAt(true)
}
