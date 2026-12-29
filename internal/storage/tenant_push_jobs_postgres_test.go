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
	batch.Generation = epoch
	return batch, epoch
}

func reserveTargets(t *testing.T, store *PostgresStore, b model.PushBatch, limit, group, want int) PushReservation {
	t.Helper()
	r, err := store.ReserveTenantPush(t.Context(), b, uuid.New(), limit, group)
	if err != nil || len(r.Targets) != want {
		t.Fatalf("reservation: %d targets want %d, done %t, %v", len(r.Targets), want, r.Done, err)
	}
	return r
}
func acceptTargets(t *testing.T, store *PostgresStore, b model.PushBatch, r PushReservation) {
	t.Helper()
	results := make([]PushResult, 0, len(r.Targets))
	for _, target := range r.Targets {
		results = append(results, PushResult{Slot: target.Slot, Status: model.DeliveryStatusSuccess})
	}
	if err := store.CheckpointTenantPush(t.Context(), b, r.ID, results); err != nil {
		t.Fatal(err)
	}
}
func finishBatch(t *testing.T, store *PostgresStore, b model.PushBatch) {
	t.Helper()
	if !reserveTargets(t, store, b, 500, 50, 0).Done {
		t.Fatal("range still active")
	}
	if err := store.FinalizeTenantJobDispatch(t.Context(), b.Job.TenantID, b.Job.ID); err != nil {
		t.Fatal(err)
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
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, emptyJob); err != nil {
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
	if err := store.RecordTenantPushFanoutFailure(ctx, tenant, failedJob); err != nil {
		t.Fatal(err)
	}
	jobID := createJob(nil)
	b, _ := claimScanBatch(t, store, tenant, jobID)
	r := reserveTargets(t, store, b, 500, 1, 1)
	if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[0]); err != nil {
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
	if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[0]); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("recheck admission after deletion: %v", err)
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
	assertJob(failedJob, model.NotificationJobStatusFailed, 0, 0, 0, true)
	assertJob(jobID, model.NotificationJobStatusDispatched, 2, 0, 0, false)
	if _, err := store.GetTenantJob(ctx, uuid.New(), jobID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("cross-tenant job lookup after deletion: %v", err)
	}

	acceptTargets(t, store, b, r)
	acceptTargets(t, store, b, r)
	finishBatch(t, store, b)
	assertJob(jobID, model.NotificationJobStatusCompleted, 2, 1, 1, true)
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, jobID, "", 3)
	if err != nil || len(receipts) != 0 {
		t.Fatalf("retained receipts after deletion: %+v, %v", receipts, err)
	}
}

func TestPostgresTenantPushGuardedInvalidationAndDuplicateClaims(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 4)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Mixed"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	b.RetryLimit = 2
	r := reserveTargets(t, store, b, 500, 50, 4)
	again, err := store.ReserveTenantPush(ctx, b, r.ID, 500, 50)
	if err != nil || len(again.Targets) != 4 || again.Targets[1] != r.Targets[1] {
		t.Fatalf("lost reservation reply %v %v", again, err)
	}
	if !reserveTargets(t, store, b, 500, 50, 0).Done {
		t.Fatal("competing reservation")
	}
	for _, target := range r.Targets {
		if a, err := store.CheckTenantPushRecipient(ctx, b, target); err != nil || a.RegistrationVersion != 1 || a.Token != target.Token {
			t.Fatalf("admission %v %v", a, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE tokens SET registration_version=2,registration_activation_version=1 WHERE tenant_id=$1 AND token=$2`, tenant, r.Targets[1].Token); err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(time.Hour)
	results := []PushResult{
		{Slot: 3, Status: model.DeliveryStatusPending, Reason: model.TenantPushReasonProviderUnavailable, RetryAt: &due},
		{Slot: 1, Status: model.DeliveryStatusFailed, Reason: model.TenantPushReasonInvalidRegistration, AdmittedVersion: 1},
		{Slot: 0, Status: model.DeliveryStatusFailed, Reason: model.TenantPushReasonMismatch, AdmittedVersion: 1},
		{Slot: 2, Status: model.DeliveryStatusSuccess},
	}
	for _, part := range [][]PushResult{results[:2], results[:2], results, results} {
		if err := store.CheckpointTenantPush(ctx, b, r.ID, part); err != nil {
			t.Fatal(err)
		}
	}
	for i, target := range r.Targets {
		var deleted bool
		if err := store.db.QueryRowContext(ctx, "SELECT is_deleted FROM tokens WHERE tenant_id=$1 AND token=$2", tenant, target.Token).Scan(&deleted); err != nil || deleted != (i == 0) {
			t.Fatalf("invalidated %d = %t %v", i, deleted, err)
		}
	}
	finishBatch(t, store, b)
	if j, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || j.CompletedAt != nil || j.SuccessCount != 1 || j.FailureCount != 2 || j.TotalCount != 4 {
		t.Fatalf("pending job %+v %v", j, err)
	}
	if plan, err := store.PlanTenantPush(ctx, tenant, job.ID); err != nil || len(plan.Ordinals) != 0 {
		t.Fatalf("early retry %+v %v", plan, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE push_exceptions SET retry_at=now() WHERE job_id=$1 AND retry_at IS NOT NULL`, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE push_batches SET available_at=now() WHERE job_id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	next, _ := claimScanBatch(t, store, tenant, job.ID)
	retry := reserveTargets(t, store, next, 500, 50, 1)
	if got := retry.Targets[0]; got.Attempts != 1 || got.RetryLimit != 2 || got.Token != r.Targets[3].Token {
		t.Fatalf("retry %+v", got)
	}
	acceptTargets(t, store, next, retry)
	finishBatch(t, store, next)
	if j, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || j.CompletedAt == nil || j.SuccessCount != 2 || j.FailureCount != 2 || j.TotalCount != 4 {
		t.Fatalf("final job %+v %v", j, err)
	}
	if rows, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 5); err != nil || len(rows) != 2 {
		t.Fatalf("final exceptions %+v %v", rows, err)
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
		stop     bool
	}{
		{name: "sibling failed", update: "SELECT FROM devices WHERE tenant_id=$1 AND id=$2 FOR UPDATE", args: []string{"device"}, stop: true},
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
			if _, err := store.CreateTenantTopic(ctx, tenant, "checks", "Checks"); err != nil {
				t.Fatal(err)
			}
			if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, "checks", TopicMembershipLaneNormal, true); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(ctx, "UPDATE topic_subscriber_counts SET subscribers=129 WHERE tenant_id=$1", tenant); err != nil {
				t.Fatal(err)
			}
			job, err := store.CreateTenantTopicJob(ctx, tenant, "checks", &model.NotificationPayload{Title: "Test"}, PushSchedule{})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := store.PlanTenantPush(ctx, tenant, job.ID)
			if err != nil || len(plan.Ordinals) != 2 {
				t.Fatalf("expected two ranges: %v %v", plan, err)
			}
			b := model.PushBatch{Job: model.JobItem{TenantID: tenant, ID: job.ID}, Ordinal: int(device.UID[0] >> 7), RouteVersions: plan.RouteVersions}
			b.Generation, err = store.ClaimTenantPushBatch(ctx, b, time.Minute)
			if err != nil || b.Generation != 1 {
				t.Fatalf("claim %d %v", b.Generation, err)
			}
			r := reserveTargets(t, store, b, 500, 1, 1)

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
				_, err := store.CheckTenantPushRecipient(admitCtx, b, r.Targets[0])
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
			if tt.stop {
				sibling := b
				sibling.Ordinal = 1 - b.Ordinal
				if epoch, err := store.ClaimTenantPushBatch(ctx, sibling, time.Minute); err != nil || epoch != 1 {
					t.Fatalf("sibling %d %v", epoch, err)
				}
				if _, err := store.db.ExecContext(ctx, "UPDATE push_batches SET page_failures=2 WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3", tenant, job.ID, sibling.Ordinal); err != nil {
					t.Fatal(err)
				}
				if err := store.RecordTenantPushBatchFailure(ctx, sibling, 1); err != nil {
					t.Fatal(err)
				}
				if j, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || j.Status != model.NotificationJobStatusFailed {
					t.Fatalf("sibling did not stop job: %+v %v", j, err)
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

func TestPostgresTenantPushClaimCommitFailure(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(t.Context(), tenant, uid, &model.NotificationPayload{Title: "Claim"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `
		CREATE FUNCTION reject_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'claim commit rejected';
		END $$;
		CREATE CONSTRAINT TRIGGER reject_claim AFTER UPDATE ON push_batches
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_claim()`); err != nil {
		t.Fatal(err)
	}
	attempt, err := store.ReserveTenantPush(ctx, b, uuid.New(), 1, 1)
	if len(attempt.Targets) > 0 || err == nil || !strings.Contains(err.Error(), "claim commit rejected") {
		t.Fatalf("claim despite failed commit: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM push_windows WHERE job_id=$1`, job.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("windows %d %v", count, err)
	}
}

func TestPostgresTenantPushCrashRecoveryAndClaimExpiration(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 500)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Crash"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	acceptTargets(t, store, b, reserveTargets(t, store, b, 500, 50, 50))
	lost := reserveTargets(t, store, b, 500, 50, 50)
	var removed, moved, route uuid.UUID
	if err := store.db.QueryRowContext(ctx, `SELECT slots->100->>'device_id',slots->101->>'device_id',slots->101->>'provider_config_id' FROM push_windows WHERE job_id=$1`, job.ID).Scan(&removed, &moved, &route); err != nil {
		t.Fatal(err)
	}
	other := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := store.db.ExecContext(ctx, `UPDATE tokens SET is_deleted=true WHERE tenant_id=$1 AND device_id=$2`, tenant, removed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE devices SET user_uid=$3,ownership_version=ownership_version+1 WHERE tenant_id=$1 AND id=$2`, tenant, moved, other.UID); err != nil {
		t.Fatal(err)
	}
	os := "android"
	newcomer, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{OS: &os}, &uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RegisterPush(ctx, tenant, newcomer.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "newcomer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE push_batches SET lease_until=now() WHERE job_id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	next, _ := claimScanBatch(t, store, tenant, job.ID)
	if _, err := store.CheckTenantPushRecipient(ctx, b, lost.Targets[0]); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("stale generation %v", err)
	}
	acceptTargets(t, store, b, lost)
	reserveTargets(t, store, next, 500, 50, 0)
	for start := 100; start < 500; start += 50 {
		r := reserveTargets(t, store, next, 500, 50, 50)
		var results []PushResult
		for i, target := range r.Targets {
			slot := i + start
			if target.Slot != slot || target.Token == "newcomer" {
				t.Fatalf("shifted slot %d", slot)
			}
			a, err := store.CheckTenantPushRecipient(ctx, next, target)
			status := model.DeliveryStatusSuccess
			if slot < 102 && errors.Is(err, ErrTenantPushRecipientStale) {
				status = model.DeliveryStatusSkipped
			} else if err != nil || slot < 102 || a.Token != target.Token {
				t.Fatalf("unexpected slot %d %v", slot, err)
			}
			results = append(results, PushResult{Slot: slot, Status: status})
		}
		if err := store.CheckpointTenantPush(ctx, next, r.ID, results); err != nil {
			t.Fatal(err)
		}
	}
	if !reserveTargets(t, store, next, 500, 50, 0).Done {
		t.Fatal("range not done")
	}
	done := make(chan error, 8)
	for range cap(done) {
		go func() { done <- store.FinalizeTenantJobDispatch(ctx, tenant, job.ID) }()
	}
	for range cap(done) {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	j, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || j.CompletedAt == nil || j.TotalCount != 500 || j.SuccessCount != 448 || j.UnknownCount != 50 || j.SkippedCount != 2 || j.Coverage != "complete" {
		t.Fatalf("final %+v %v", j, err)
	}
	var cursor string
	for range 5 {
		rows, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, cursor, 10)
		if err != nil || len(rows) != 10 {
			t.Fatalf("unknowns %d %v", len(rows), err)
		}
		for _, row := range rows {
			if row.Status != model.DeliveryStatusUnknown || row.ID <= cursor {
				t.Fatalf("invalid exception %+v", row)
			}
			cursor = row.ID
		}
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM push_batches WHERE job_id=$1)+(SELECT count(*) FROM push_windows WHERE job_id=$1)+(SELECT count(*) FROM delivery_receipts WHERE job_id=$1)`, job.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("retained rows %d %v", count, err)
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

func TestPostgresPushReverseInvalidationOrder(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 10)
	var batches [2]model.PushBatch
	var groups [2]PushReservation
	for i := range batches {
		job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Concurrent"}, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		batches[i], _ = claimScanBatch(t, store, tenant, job.ID)
		groups[i] = reserveTargets(t, store, batches[i], 500, 50, 10)
	}
	runConcurrently(2, func(i int) {
		var results []PushResult
		for index := range 10 {
			slot := index
			if i == 1 {
				slot = 9 - index
			}
			results = append(results, PushResult{Slot: slot, Status: model.DeliveryStatusFailed, Reason: model.TenantPushReasonInvalidRegistration, AdmittedVersion: 1})
		}
		if err := store.CheckpointTenantPush(ctx, batches[i], groups[i].ID, results); err != nil {
			t.Error(err)
		}
	})
	for _, b := range batches {
		finishBatch(t, store, b)
		if j, err := store.GetTenantJob(ctx, tenant, b.Job.ID); err != nil || j.FailureCount != 10 || j.Coverage != "complete" {
			t.Fatalf("concurrent invalidation %+v %v", j, err)
		}
	}
	var invalid int
	if err := store.db.QueryRowContext(ctx, "SELECT count(*) FROM tokens WHERE tenant_id=$1 AND is_deleted", tenant).Scan(&invalid); err != nil || invalid != 10 {
		t.Fatalf("invalidated %d %v", invalid, err)
	}
}

func TestPostgresPushCheckpointUpgradeAndRollback(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(48); err != nil {
		t.Fatal(err)
	}
	t.Chdir("../..")
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	makeJob := func() string {
		t.Helper()
		j, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "History"}, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		return j.ID
	}
	historical, queued, previous := makeJob(), makeJob(), makeJob()
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET scan_complete=true WHERE id=$1`, previous); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"QUEUED", "SCHEDULED"} {
		if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET status=$2,scheduled_at=CASE WHEN $2='SCHEDULED' THEN now()+interval '1 hour' END WHERE id=$1`, previous, status); err != nil {
			t.Fatal(err)
		}
		if err := prepareSchema(db, true); err == nil || !strings.Contains(err.Error(), "drain selected") {
			t.Fatalf("reopened %s selection without ranges: %v", status, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET status='COMPLETED',scheduled_at=NULL,completed_at=now() WHERE id=$1`, previous); err != nil {
		t.Fatal(err)
	}
	oldID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO delivery_receipts(id,job_id,token_id,tenant_id,device_id,ownership_version,registration_id,registration_version,provider_config_id,credential_version,status,dispatched_at,claim_id,claimed_at)
 SELECT $1,$2,id,tenant_id,device_id,1,registration_id,registration_version,provider_config_id,1,'SUCCESS',now(),gen_random_uuid(),now() FROM tokens WHERE tenant_id=$3`, oldID, historical, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET total_count=1,success_count=1 WHERE id=$1`, historical); err != nil {
		t.Fatal(err)
	}
	if err := prepareSchema(db, true); err == nil || !strings.Contains(err.Error(), "drain selected") {
		t.Fatalf("upgrade with active work %v", err)
	}
	if v, dirty, err := m.Version(); err != nil || dirty || v != 49 {
		t.Fatalf("migration refusal %d %v %v", v, dirty, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET status='COMPLETED',completed_at=now(),scan_complete=true WHERE id=$1`, historical); err != nil {
		t.Fatal(err)
	}
	empty := makeJob()
	if _, err := db.ExecContext(ctx, `WITH scanned AS (
		UPDATE publish_jobs SET scan_complete=true,batch_count=1 WHERE id=$1 RETURNING id,tenant_id
	)
	INSERT INTO push_batches(job_id,tenant_id,ordinal,lower_uid,complete)
	SELECT id,tenant_id,0,'00000000-0000-0000-0000-000000000000',true FROM scanned`, empty); err != nil {
		t.Fatal(err)
	}
	if err := prepareSchema(db, true); err == nil || !strings.Contains(err.Error(), "drain selected") {
		t.Fatalf("reopened an empty scan awaiting finalization: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET status='COMPLETED',completed_at=now() WHERE id=$1`, empty); err != nil {
		t.Fatal(err)
	}
	if err := prepareSchema(db, true); err != nil {
		t.Fatal(err)
	}
	if plan, err := store.PlanTenantPush(ctx, tenant, empty); err != nil || len(plan.Ordinals) > 0 {
		t.Fatalf("replanned completed scan %+v %v", plan, err)
	}
	if j, err := store.GetTenantJob(ctx, tenant, historical); err != nil || j.Coverage != "legacy" || j.SuccessCount != 1 {
		t.Fatalf("historical job %+v %v", j, err)
	}
	if rows, err := store.ListTenantJobReceipts(ctx, tenant, historical, "", 2); err != nil || len(rows) != 1 || rows[0].ID != oldID || rows[0].Status != model.DeliveryStatusSuccess {
		t.Fatalf("legacy receipts %v %v", rows, err)
	}
	if _, err := store.ListTenantJobReceipts(ctx, uuid.New(), historical, "", 2); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("foreign history %v", err)
	}
	b, _ := claimScanBatch(t, store, tenant, queued)
	r := reserveTargets(t, store, b, 500, 50, 1)
	if err := store.CheckpointTenantPush(ctx, b, r.ID, []PushResult{{Status: model.DeliveryStatusUnknown, Reason: model.TenantPushReasonDeliveryUnknown}}); err != nil {
		t.Fatal(err)
	}
	finishBatch(t, store, b)
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	var outcomes int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM delivery_receipts WHERE (job_id=$1 AND id=$2 AND status='SUCCESS') OR (job_id=$3 AND status='UNKNOWN')`, historical, oldID, queued).Scan(&outcomes); err != nil || outcomes != 2 {
		t.Fatalf("preserved %d outcomes %v", outcomes, err)
	}
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	if rows, err := store.ListTenantJobReceipts(ctx, tenant, queued, "", 2); err != nil || len(rows) != 1 || rows[0].Status != model.DeliveryStatusUnknown {
		t.Fatalf("historical unknown %v %v", rows, err)
	}
}
