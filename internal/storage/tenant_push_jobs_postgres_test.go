package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func newIsolatedPushStore(t *testing.T) *PostgresStore {
	t.Helper()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store, err := newPostgresStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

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
		SELECT pg_backend_pid() FROM users WHERE tenant_id = $1 AND uid = $2 FOR UPDATE`, tenant, user.UID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := deletion.ExecContext(ctx, `UPDATE users SET deleted_at = clock_timestamp() WHERE tenant_id = $1 AND uid = $2`,
		tenant, user.UID); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := store.CreateTenantUserJob(ctx, tenant, user.UID, &model.NotificationPayload{Title: "Hello"}, nil)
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
		job, err := store.CreateTenantUserJob(ctx, tenant, uid, payload, scheduledAt)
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
	scheduledJob := createJob(&scheduledAt)
	failedJob := createJob(nil)
	if err := store.RecordTenantPushFanoutFailure(ctx, tenant, failedJob); err != nil {
		t.Fatal(err)
	}
	jobID := createJob(nil)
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
	if _, err := store.CreateTenantUserJob(ctx, tenant, uid, payload, nil); !errors.Is(err, Errors.NotFound) {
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
	assertJob(scheduledJob, model.NotificationJobStatusCompleted, 2, 2, 0, true)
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

func TestPostgresTenantPushScheduledSnapshotAndLegacyIsolation(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant, otherTenant := tenantPushJobTestTenant(t, store), tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	sibling := enrollPushRegistrationTestDevice(t, store, tenant)
	lateDevice := enrollPushRegistrationTestDevice(t, store, tenant)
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
	sibling = changeOwner(sibling, target)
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
		UPDATE tenant_devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`, otherTenant, foreignDevice.ID, device.UID); err != nil {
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
	job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Scoped"}, &scheduledAt)
	if err != nil || job.TenantID != tenant || job.UserID != legacyID || job.Status != model.NotificationJobStatusScheduled || job.TotalCount != 2 {
		t.Fatalf("scheduled snapshot: %+v, %v", job, err)
	}
	if _, err := store.GetTenantJob(ctx, otherTenant, job.ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant job lookup: %v", err)
	}
	if _, err := store.ListTenantJobReceipts(ctx, otherTenant, job.ID, "", 1); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant receipt lookup: %v", err)
	}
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
		t.Fatalf("snapshot wrong devices: %+v, %+v", movedReceipt, retainedReceipt)
	}

	forged := model.DeliveryReceipt{ID: uuid.NewString(), JobID: job.ID, TokenID: "legacy-token", Status: model.DeliveryStatusFailed}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{forged}); err != nil {
		t.Fatal(err)
	}

	if refreshed, err := store.RegisterPush(ctx, tenant, sibling.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: siblingToken,
		ExpectedRegistrationID: &siblingRegistration.ID, ExpectedRegistrationVersion: siblingRegistration.RegistrationVersion,
	}); err != nil || refreshed.ID != siblingRegistration.ID || refreshed.RegistrationVersion != siblingRegistration.RegistrationVersion+1 {
		t.Fatalf("confirm scheduled recipient: %+v, %v", refreshed, err)
	}

	moved := changeOwner(device, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "test", ExternalID: "different"}})
	changeOwner(moved, target)
	lateDevice = changeOwner(lateDevice, target)
	if _, err := store.RegisterPush(ctx, tenant, lateDevice.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: strings.Repeat("a3", 32),
	}); err != nil {
		t.Fatal(err)
	}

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
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{success, success}); err != nil {
		t.Fatal(err)
	}
	finished, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || finished.TotalCount != 2 || finished.SuccessCount != 1 || finished.FailureCount != 0 || finished.SkippedCount != 1 ||
		finished.Status != model.NotificationJobStatusCompleted || finished.CompletedAt == nil {
		t.Fatalf("scheduled job before fanout finalization: %+v, %v", finished, err)
	}
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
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
	partialJob, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Partial"}, nil)
	if err != nil || partialJob.TotalCount != 3 {
		t.Fatalf("new job did not snapshot all current devices: %+v, %v", partialJob, err)
	}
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

func newPushClaimTarget(t *testing.T, ctx context.Context, store *PostgresStore) (*PublishJob, string, uuid.UUID) {
	t.Helper()
	tenant := tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "push-project")
	if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "endpoint",
	}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Hello"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 2)
	if err != nil || len(ids) != 1 {
		t.Fatalf("recipients: %v, %v", ids, err)
	}
	return job, ids[0], route
}

func TestPostgresTenantPushReusesEligibilityStatements(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	store.db.SetMaxOpenConns(1)
	job, receiptID, _ := newPushClaimTarget(t, ctx, store)
	claim := uuid.New()
	for pass := range 2 {
		if pass == 1 {
			store.db.SetMaxIdleConns(0)
			store.db.SetMaxIdleConns(1)
		}
		for range 2 {
			if _, err := store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, claim); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CheckTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, claim); err != nil {
				t.Fatal(err)
			}
		}
		var reused int
		if err := store.db.QueryRowContext(ctx, `
			SELECT count(DISTINCT statement) FROM pg_prepared_statements
			WHERE statement IN ($1, $2) AND generic_plans + custom_plans >= 2`,
			tenantPushClaim, tenantPushAdmissionSelect).Scan(&reused); err != nil || reused != 2 {
			t.Fatalf("reused eligibility statements = %d, want 2: %v", reused, err)
		}
	}
}

func TestPostgresTenantPushClaimCommitFailure(t *testing.T) {
	ctx := t.Context()
	store := newIsolatedPushStore(t)
	job, receiptID, _ := newPushClaimTarget(t, ctx, store)
	if _, err := store.db.ExecContext(ctx, `
		CREATE FUNCTION reject_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'claim commit rejected';
		END $$;
		CREATE CONSTRAINT TRIGGER reject_claim AFTER UPDATE ON delivery_receipts
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_claim()`); err != nil {
		t.Fatal(err)
	}
	attempt, err := store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, uuid.New())
	if attempt != (TenantPushAttempt{}) || err == nil || !strings.Contains(err.Error(), "claim commit rejected") {
		t.Fatalf("claim despite failed commit: %+v, %v", attempt, err)
	}
	if pending, err := store.GetTenantPushRecipientBatch(ctx, job.TenantID, job.ID, "", 2); err != nil || len(pending) != 1 || pending[0] != receiptID {
		t.Fatalf("lost pending receipt after failed commit: %v, %v", pending, err)
	}
}

func TestPostgresTenantPushGuardedInvalidationAndDuplicateClaims(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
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
		job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Scoped"}, nil)
		if err != nil || job.TotalCount != 1 {
			t.Fatalf("create job: %+v, %v", job, err)
		}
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
	invalid.StatusReason = model.TenantPushReasonRegistrationMismatch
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
	invalid.StatusReason = model.TenantPushReasonInvalidRegistration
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
	if replay, err := store.RegisterPush(ctx, tenant, device.ID, confirmation); err != nil || replay != current {
		t.Fatalf("replay changed provider invalidation evidence: %+v, %v", replay, err)
	}

	job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Empty"}, nil)
	if err != nil || job.TotalCount != 0 {
		t.Fatalf("invalidated endpoint should be excluded: %+v, %v", job, err)
	}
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
	register(&reconfirmed)
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, pendingJobID, pendingReceiptID, uuid.New()); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("receipt from before registration invalidation was admitted after reactivation: %v", err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, jobID, receiptID, uuid.New()); err != nil {
		t.Fatalf("claim newly accepted recipient after reactivation and reconfirmation: %v", err)
	}
}

func TestPostgresTenantPushAdmissionWaitsForConcurrentChanges(t *testing.T) {
	store := tenantKeyManagementStore(t)
	const changeOwner = `
		UPDATE tenant_devices SET user_uid = $3, ownership_version = ownership_version + 1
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
			job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Test"}, nil)
			if err != nil {
				t.Fatal(err)
			}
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

func waitForPushClaimLock(t *testing.T, ctx context.Context, store *PostgresStore, pid int) int {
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

func TestPostgresTenantPushAdmissionRejectsRotationDuringClaim(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	job, receiptID, route := newPushClaimTarget(t, ctx, store)
	blocker, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	var pid int
	if err := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM delivery_receipts WHERE id = $1 FOR UPDATE`, receiptID).Scan(&pid); err != nil {
		t.Fatal(err)
	}

	claimID := uuid.New()
	claimed := make(chan error, 1)
	var attempt TenantPushAttempt
	go func() {
		var err error
		attempt, err = store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, claimID)
		claimed <- err
	}()
	waitForPushClaimLock(t, ctx, store, pid)
	if _, err := blocker.ExecContext(ctx, `
		UPDATE provider_configs SET credential_version = credential_version + 1
		WHERE tenant_id = $1 AND id = $2`, job.TenantID, route); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err != nil || attempt.ProviderRef.RouteID != route || attempt.CredentialVersion != 1 {
		t.Fatalf("claim snapshot: %+v, %v", attempt, err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, claimID); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("admission after credential rotation: %v", err)
	}
}

func TestPostgresTenantPushRetryWaitsBehindFanoutFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	job, receiptID, _ := newPushClaimTarget(t, ctx, store)
	claimID := uuid.New()
	original, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Rollback() }()
	var pid int
	// Queue failure ahead of the retry instead of letting its shared lock pass the first claim.
	if err := original.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM publish_jobs WHERE id = $1 FOR NO KEY UPDATE`, job.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	row := original.StmtContext(ctx, store.pushClaim).QueryRowContext(ctx, job.TenantID, job.ID, receiptID, claimID)
	want, err := scanTenantPushAttempt(row, job.TenantID)
	if err != nil {
		t.Fatal(err)
	}

	failed := make(chan error, 1)
	go func() { failed <- store.RecordTenantPushFanoutFailure(ctx, job.TenantID, job.ID) }()
	failurePID := waitForPushClaimLock(t, ctx, store, pid)
	retried := make(chan error, 1)
	var attempt TenantPushAttempt
	go func() {
		var err error
		attempt, err = store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, claimID)
		retried <- err
	}()
	waitForPushClaimLock(t, ctx, store, failurePID)
	if err := original.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
	if err := <-retried; err != nil || attempt != want {
		t.Fatalf("same claim retry after fanout failure = %+v, %v; want %+v", attempt, err, want)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, receiptID, uuid.New()); !errors.Is(err, ErrTenantPushRecipientDone) {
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
	if _, err := store.db.ExecContext(ctx, `UPDATE tenant_devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`,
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
	job, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Concurrent claims"}, nil)
	if err != nil {
		t.Fatal(err)
	}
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
	firstClaimPID := waitForPushClaimLock(t, ctx, store, blockerPID)

	siblingClaim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[1], siblingClaim); err != nil {
		t.Fatalf("sibling claim waited for the blocked claim: %v", err)
	}
	failure := make(chan error, 1)
	go func() {
		failure <- store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID)
	}()
	waitForPushClaimLock(t, ctx, store, firstClaimPID)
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
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claimID); err != nil {
		t.Fatalf("could not resume the same claim after enqueue failure: %v", err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], uuid.New()); !errors.Is(err, ErrTenantPushRecipientDone) {
		t.Fatalf("another claim acquired a receipt after enqueue failure: %v", err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, ids[0], claimID); err != nil {
		t.Fatalf("enqueue failure removed first claim: %v", err)
	}
}

func TestPostgresTenantPushCrashRecoveryAndClaimExpiration(t *testing.T) {
	ctx := t.Context()
	store := newIsolatedPushStore(t)

	tenant := tenantPushJobTestTenant(t, store)
	firstDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	secondDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := store.db.ExecContext(ctx, `UPDATE tenant_devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`,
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

	// 1. Immediate job left QUEUED after crash: skipped when minAge=30s, recovered on startup (minAge=0) or after aging, and excluded when tracked.
	queuedJob, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Orphaned queued"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10); err != nil || len(jobs) != 0 {
		t.Fatalf("recovery bypassed the pending handoff: %+v, %v", jobs, err)
	}
	handoff, err := store.ClaimPushJobHandoff(ctx, tenant, queuedJob.ID, "fast", time.Minute)
	if err != nil || handoff == uuid.Nil {
		t.Fatalf("claim = (%v, %v)", handoff, err)
	}
	if err := store.MarkQueueHandoffPublished(ctx, handoff, "fast"); err != nil {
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

	// 2. Partial dispatch: first receipt claimed and succeeded, job marked DISPATCHED, second receipt left PENDING.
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

	// 3. Stuck SENDING claim: fresh claim is untouched; custom claimTimeout (e.g. for long OUTCOME_FLUSH_SECONDS) preserves claims within the window; expired claim transitions to UNKNOWN (never PENDING) and completes the job.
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
	// With a 15-minute claim timeout (e.g. high OUTCOME_FLUSH_SECONDS), a 6-minute-old claim must remain SENDING.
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
	// Late outcome for the expired claim must be a no-op (no double counting).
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

	// 4. A promoted job with no handoff, as on old deployments, remains recoverable.
	past := time.Now().UTC().Add(-time.Minute)
	schedJob, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Scheduled orphan"}, &past)
	if err != nil {
		t.Fatal(err)
	}
	due, err := store.GetScheduledJobs(ctx)
	if err != nil || len(due) != 1 || due[0].ID != schedJob.ID {
		t.Fatalf("GetScheduledJobs = %+v, %v", due, err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM queue_handoffs WHERE lane = 'push' AND stage = 'job' AND dedupe_key = $1`, schedJob.ID); err != nil {
		t.Fatal(err)
	}
	recovered, err = store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil || len(recovered) != 1 || recovered[0].ID != schedJob.ID {
		t.Fatalf("scheduled orphan recovery = %+v, %v", recovered, err)
	}

	// 5. Zero-recipient job stuck in QUEUED is settled directly to COMPLETED by ReconcileTenantPushJobs.
	emptyUser, err := store.CreateTenantUser(ctx, tenant, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	emptyJob, err := store.CreateTenantUserJob(ctx, tenant, emptyUser.UID, &model.NotificationPayload{Title: "Empty orphan"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, 5*time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	settledEmpty, err := store.GetTenantJob(ctx, tenant, emptyJob.ID)
	if err != nil || settledEmpty.Status != model.NotificationJobStatusCompleted || settledEmpty.CompletedAt == nil {
		t.Fatalf("orphaned 0-recipient job = %+v, %v, want COMPLETED", settledEmpty, err)
	}

	// 6. Redacted job (deleted user) is never returned by GetRecoverableTenantPushJobs.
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

func TestPostgresTenantPushReservesPoolCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	store.db.SetMaxOpenConns(2)
	limited, err := newPostgresStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	job, receipt, _ := newPushClaimTarget(t, ctx, limited)
	blocker, err := tenantKeyManagementStore(t).db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	var pid int
	if err := blocker.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM delivery_receipts WHERE id=$1 FOR UPDATE`, receipt).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	claim := uuid.New()
	done := make(chan error, 1)
	go func() {
		_, err := limited.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, receipt, claim)
		done <- err
	}()
	waitForPushClaimLock(t, ctx, limited, pid)

	wait, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if _, err := limited.CheckTenantPushRecipient(wait, job.TenantID, job.ID, receipt, claim); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admission bypassed the push query limit: %v", err)
	}
	if ids, err := limited.GetTenantPushRecipientBatch(ctx, job.TenantID, job.ID, "", 1); err != nil || len(ids) != 1 {
		t.Fatalf("other queries could not use the free connection: %v, %v", ids, err)
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := limited.CheckTenantPushRecipient(ctx, job.TenantID, job.ID, receipt, claim); err != nil {
		t.Fatal(err)
	}
}

func pushBatchTargets(t *testing.T, store *PostgresStore, n int) (*PublishJob, []string) {
	t.Helper()
	ctx := t.Context()
	tenant := tenantPushJobTestTenant(t, store)
	owner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "audit", ExternalID: "batch-owner"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "batch-project")
	for range n {
		device := enrollPushRegistrationTestDevice(t, store, tenant)
		if _, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		}, InstallationIdentification{UID: &owner.UID}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: device.ID.String(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, owner.UID, &model.NotificationPayload{Title: "batch"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 10)
	if err != nil || len(ids) != n {
		t.Fatalf("snapshot: %v, %v", ids, err)
	}
	return job, ids
}

func TestPostgresTenantPushClaimsWaitingSenders(t *testing.T) {
	for _, reject := range []bool{false, true} {
		name := "mixed"
		if reject {
			name = "rollback"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			store := newIsolatedPushStore(t)
			job, ids := pushBatchTargets(t, store, 5)
			key := pushClaimKey{job.TenantID, job.ID}
			if _, err := store.db.ExecContext(ctx, `UPDATE delivery_receipts SET ownership_version=ownership_version+1 WHERE id=$1`, ids[1]); err != nil {
				t.Fatal(err)
			}
			taken := uuid.New()
			if _, err := store.ClaimTenantPushRecipient(ctx, job.TenantID, job.ID, ids[2], taken); err != nil {
				t.Fatal(err)
			}
			if reject {
				if _, err := store.db.ExecContext(ctx, `
                    CREATE FUNCTION reject_group() RETURNS trigger LANGUAGE plpgsql AS $$
                    BEGIN RAISE EXCEPTION 'batch commit rejected'; END $$;
                    CREATE CONSTRAINT TRIGGER reject_group AFTER UPDATE ON delivery_receipts
                    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_group()`); err != nil {
					t.Fatal(err)
				}
			}
			slots := int64(max(1, store.db.Stats().MaxOpenConnections/2))
			if err := store.pushSlots.Acquire(ctx, slots); err != nil {
				t.Fatal(err)
			}
			type result struct {
				attempt TenantPushAttempt
				err     error
			}
			var replies []chan result
			var claims []uuid.UUID
			canceled, stop := context.WithCancel(ctx)
			defer stop()
			for i, id := range ids {
				claim := uuid.New()
				claims = append(claims, claim)
				reply := make(chan result, 1)
				replies = append(replies, reply)
				wait := ctx
				if i == 4 {
					wait = canceled
				}
				go func() {
					a, err := store.ClaimTenantPushRecipient(wait, job.TenantID, job.ID, id, claim)
					reply <- result{a, err}
				}()
				for {
					store.claimsMu.Lock()
					b := store.waitingClaims[key]
					joined := b != nil && len(b.claims) == i+1
					store.claimsMu.Unlock()
					if joined {
						break
					}
					if ctx.Err() != nil {
						t.Fatalf("sender %d did not join the waiting batch", i)
					}
					time.Sleep(time.Millisecond)
				}
			}
			stop()
			if r := <-replies[4]; !errors.Is(r.err, context.Canceled) {
				t.Fatalf("canceled sender = %+v", r)
			}
			store.pushSlots.Release(slots)
			for i, reply := range replies[:4] {
				got := <-reply
				switch {
				case reject:
					if got.attempt != (TenantPushAttempt{}) || got.err == nil || !strings.Contains(got.err.Error(), "batch commit rejected") {
						t.Fatalf("attempt %d after failed commit = %+v", i, got)
					}
				case i == 1:
					if !errors.Is(got.err, ErrTenantPushRecipientStale) {
						t.Fatalf("stale claim = %+v", got)
					}
				case i == 2:
					if !errors.Is(got.err, ErrTenantPushRecipientDone) {
						t.Fatalf("competing claim = %+v", got)
					}
				default:
					fresh, err := store.CheckTenantPushRecipient(ctx, job.TenantID, job.ID, ids[i], claims[i])
					if got.err != nil || err != nil || got.attempt != fresh {
						t.Fatalf("claim %d = %+v, admission = %+v, %v", i, got, fresh, err)
					}
				}
			}
			var transactions, pending, owned int
			if err := store.db.QueryRowContext(ctx, `
                SELECT count(DISTINCT xmin::text) FILTER (WHERE status='SENDING' AND id<>$3),
                       count(*) FILTER (WHERE status='PENDING'), count(*) FILTER (WHERE id=$3 AND claim_id=$4)
                FROM delivery_receipts WHERE tenant_id=$1 AND job_id=$2`, job.TenantID, job.ID, ids[2], taken).Scan(&transactions, &pending, &owned); err != nil {
				t.Fatal(err)
			}
			if owned != 1 || (reject && (transactions != 0 || pending != 4)) || (!reject && (transactions != 1 || pending != 1)) {
				t.Fatalf("claims used %d transactions, left %d pending and preserved %d existing owners", transactions, pending, owned)
			}
		})
	}
}

func TestPostgresTenantPushBatchSettlesMixedOutcomes(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	statuses := []model.DeliveryStatus{
		model.DeliveryStatusSuccess, model.DeliveryStatusFailed, model.DeliveryStatusSkipped, model.DeliveryStatusUnknown, model.DeliveryStatusFailed,
	}
	job, ids := pushBatchTargets(t, store, len(statuses))
	tenant := job.TenantID
	var outcomes []model.DeliveryReceipt
	for i, id := range ids {
		claim := uuid.New()
		attempt, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, id, claim)
		if err != nil {
			t.Fatal(err)
		}
		outcome := model.DeliveryReceipt{TenantID: tenant, JobID: job.ID, ID: id, ClaimID: claim, Status: statuses[i], DispatchedAt: time.Now().UTC()}
		if i == 1 || i == 4 {
			outcome.InvalidateRegistration = true
			outcome.StatusReason = model.TenantPushReasonInvalidRegistration
			outcome.AdmittedRegistrationVersion = attempt.RegistrationVersion
			if i == 4 {
				beforeRegistration := time.Unix(1, 0).UTC()
				outcome.TokenInvalidSince = &beforeRegistration
			}
		}
		outcomes = append(outcomes, outcome)
	}
	wrongClaim := outcomes[1]
	wrongClaim.ClaimID = uuid.New()
	lateInvalidation := outcomes[1]
	lateInvalidation.ID, lateInvalidation.ClaimID = outcomes[0].ID, outcomes[0].ClaimID
	batch := append([]model.DeliveryReceipt{wrongClaim}, outcomes...)
	batch = append(batch, lateInvalidation)
	for range 2 {
		if err := store.ApplyPushOutcomeBatch(ctx, batch); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || stored.Status != model.NotificationJobStatusCompleted || stored.SuccessCount != 1 || stored.FailureCount != 2 || stored.SkippedCount != 1 || stored.UnknownCount != 1 {
		t.Fatalf("settled counts: %+v, %v", stored, err)
	}
	var transactions int
	var correctInvalidations bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT count(DISTINCT r.xmin::text), bool_and(t.is_deleted = (r.id = $3))
		FROM delivery_receipts r JOIN tokens t ON t.id = r.token_id AND t.tenant_id = r.tenant_id
		WHERE r.tenant_id = $1 AND r.job_id = $2`, tenant, job.ID, ids[1]).Scan(&transactions, &correctInvalidations); err != nil {
		t.Fatal(err)
	}
	if transactions != 1 || !correctInvalidations {
		t.Fatalf("settlement transactions = %d, correct per-registration invalidation = %t", transactions, correctInvalidations)
	}
}
