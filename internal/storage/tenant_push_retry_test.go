package storage

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestRetryTenantPushDBStops(t *testing.T) {
	t.Run("terminal DNS error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		unavailable := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}
		calls := 0
		err := RetryTenantPushDB(ctx, func(context.Context) error {
			calls++
			return unavailable
		})
		if !errors.Is(err, unavailable) || calls != 1 {
			t.Fatalf("error = %v, attempts = %d, want terminal DNS error after one attempt", err, calls)
		}
	})

	t.Run("retry budget exhausted", func(t *testing.T) {
		attempts := 0
		err := retryTenantPushDBWithin(t.Context(), 80*time.Millisecond, func(context.Context) error {
			attempts++
			return &pq.Error{Code: "53300"}
		}, retryableTenantPushDBError)
		if !errors.Is(err, context.DeadlineExceeded) || attempts == 0 {
			t.Fatalf("error = %v, attempts = %d, want exhausted retry budget", err, attempts)
		}
	})

	t.Run("caller cancels", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		err := RetryTenantPushDB(ctx, func(context.Context) error {
			attempts++
			cancel()
			return &pq.Error{Code: "57014"}
		})
		if !errors.Is(err, context.Canceled) || attempts != 1 {
			t.Fatalf("error = %v, attempts = %d, want cancellation after one attempt", err, attempts)
		}
	})
}

func TestPostgresTenantPushRetryAllowsSlowFanoutPage(t *testing.T) {
	_, db := newTenantMigrationFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `
		CREATE VIEW publish_jobs AS
		SELECT 'job'::text AS id, 'QUEUED'::text AS status, NULL::timestamptz AS expires_at,
			'00000000-0000-0000-0000-000000000000'::uuid AS tenant_id;
		CREATE VIEW delivery_receipts AS
		SELECT 'receipt'::text AS id, 'job'::text AS job_id, 'PENDING'::text AS status,
			'00000000-0000-0000-0000-000000000000'::uuid AS tenant_id
		FROM pg_sleep(2.1)`); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	var ids []string
	attempts := 0
	err := RetryTenantPushDB(ctx, func(ctx context.Context) error {
		attempts++
		var err error
		ids, err = store.GetTenantPushRecipientBatch(ctx, uuid.Nil, "job", "", 1)
		return err
	})
	if err != nil || attempts != 1 || !slices.Equal(ids, []string{"receipt"}) {
		t.Fatalf("slow fanout page = %v, attempts = %d, error = %v", ids, attempts, err)
	}
}

func TestPostgresTenantPushFanoutFailureRetriesTerminalWrite(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tenant := tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "test-endpoint",
	}); err != nil {
		t.Fatal(err)
	}
	scheduledAt := time.Now().Add(-time.Minute)
	job, err := store.CreateTenantUserJob(ctx, tenant, device.UID, &model.NotificationPayload{Title: "Scheduled"}, PushSchedule{ScheduledAt: &scheduledAt})
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := store.GetScheduledJobs(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("scheduled promotion = %v, %v", jobs, err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 1)

	stopped, stop := context.WithCancel(ctx)
	stop()
	if err := store.RecordTenantPushFanoutFailure(stopped, tenant, job.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("persistence after worker stop = %v", err)
	}
	t.Run("lock exceeds terminal write budget", func(t *testing.T) {
		lock, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Rollback() }()
		if _, err := lock.ExecContext(ctx, `SELECT id FROM publish_jobs WHERE id = $1 FOR UPDATE`, job.ID); err != nil {
			t.Fatal(err)
		}
		err = retryTenantPushDBWithin(ctx, 150*time.Millisecond, func(ctx context.Context) error {
			return store.failTenantJobDispatch(ctx, tenant, job.ID)
		}, retryableTenantPushWriteError)
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			t.Fatalf("blocked terminal write did not stop at its retry budget: %v", err)
		}
	})

	queued, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || queued.Status != model.NotificationJobStatusQueued {
		t.Fatalf("unsuccessful terminal write changed job: %+v, %v", queued, err)
	}

	if _, err := db.ExecContext(ctx, `
		CREATE SEQUENCE fanout_failure_attempts;
		CREATE FUNCTION fault_first_fanout_failure() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF nextval('fanout_failure_attempts') = 1 THEN
				RAISE EXCEPTION USING ERRCODE = '53300', MESSAGE = 'injected database pressure';
			END IF;
			PERFORM pg_sleep(2.1);
			RETURN NEW;
		END $$;
		CREATE TRIGGER fault_first_fanout_failure BEFORE UPDATE OF status ON publish_jobs
		FOR EACH ROW WHEN (OLD.status = 'QUEUED' AND NEW.status = 'FAILED')
		EXECUTE FUNCTION fault_first_fanout_failure();`); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := db.QueryRowContext(ctx, `SELECT last_value FROM fanout_failure_attempts`).Scan(&attempts); err != nil || attempts != 2 {
		t.Fatalf("terminal write attempts = %d, %v", attempts, err)
	}
	failed, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || failed.Status != model.NotificationJobStatusFailed || failed.SkippedCount != 1 || failed.CompletedAt == nil {
		t.Fatalf("terminal job = %+v, %v", failed, err)
	}
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 2)
	if err != nil || len(receipts) != 1 || receipts[0].Status != model.DeliveryStatusSkipped ||
		receipts[0].StatusReason != model.TenantPushReasonEnqueueFailed {
		t.Fatalf("terminal receipts = %+v, %v", receipts, err)
	}
}

func TestPostgresTenantPushFanoutFailureSettlesDispatchedPendingReceipts(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	otherTenant := tenantPushJobTestTenant(t, store)
	firstDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	secondDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := db.ExecContext(ctx, `UPDATE devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`,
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

	for _, allClaimed := range []bool{false, true} {
		job, err := store.CreateTenantUserJob(ctx, tenant, firstDevice.UID, &model.NotificationPayload{Title: "Recovery"}, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		scanTenantPushJob(t, store, tenant, job.ID, 2)
		ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 3)
		if err != nil || len(ids) != 2 {
			t.Fatalf("pending receipts = %v, %v", ids, err)
		}
		claimed := ids[:1]
		if allClaimed {
			claimed = ids
		}
		var outcomes []model.DeliveryReceipt
		for _, id := range claimed {
			claimID := uuid.New()
			if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, id, claimID); err != nil {
				t.Fatal(err)
			}
			outcomes = append(outcomes, model.DeliveryReceipt{TenantID: tenant, JobID: job.ID, ID: id, ClaimID: claimID,
				Status: model.DeliveryStatusSuccess, DispatchedAt: time.Now().UTC()})
		}
		if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
			t.Fatal(err)
		}

		if err := store.AcknowledgeTenantPushJobPublication(ctx, tenant, job.ID); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordTenantPushFanoutFailure(ctx, otherTenant, job.ID); err != nil {
			t.Fatal(err)
		}
		before, err := store.GetTenantJob(ctx, tenant, job.ID)
		if err != nil || before.Status != model.NotificationJobStatusDispatched || before.SkippedCount != 0 {
			t.Fatalf("enqueue or foreign failure changed dispatched job: %+v, %v", before, err)
		}
		if !allClaimed {
			recoverable, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10)
			if err != nil || len(recoverable) != 1 || recoverable[0].ID != job.ID {
				t.Fatalf("expected the partial job in recovery: %+v, %v", recoverable, err)
			}
		}

		for range 2 {
			if err := store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID); err != nil {
				t.Fatal(err)
			}
		}
		wantStatus, wantSkipped := model.NotificationJobStatusFailed, 1
		if allClaimed {
			wantStatus, wantSkipped = model.NotificationJobStatusDispatched, 0
		}
		after, err := store.GetTenantJob(ctx, tenant, job.ID)
		if err != nil || after.Status != wantStatus || after.SkippedCount != wantSkipped || after.CompletedAt != nil {
			t.Fatalf("job after fanout exhaustion with allClaimed=%t: %+v, %v", allClaimed, after, err)
		}
		if recoverable, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10); err != nil || len(recoverable) != 0 {
			t.Fatalf("job remains in recovery: %+v, %v", recoverable, err)
		}
		if !allClaimed {
			receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, ids[0], 2)
			if err != nil || len(receipts) != 1 || receipts[0].ID != ids[1] || receipts[0].Status != model.DeliveryStatusSkipped ||
				receipts[0].StatusReason != model.TenantPushReasonEnqueueFailed || receipts[0].DispatchedAt == nil {
				t.Fatalf("receipt skipped after fanout exhaustion: %+v, %v", receipts, err)
			}
		}
		for _, outcome := range outcomes {
			if _, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, outcome.ID, outcome.ClaimID); err != nil {
				t.Fatalf("fanout failure disturbed in-flight claim: %v", err)
			}
		}
		if err := store.ApplyPushOutcomeBatch(ctx, outcomes); err != nil {
			t.Fatal(err)
		}
		if allClaimed {
			wantStatus = model.NotificationJobStatusCompleted
		}
		settled, err := store.GetTenantJob(ctx, tenant, job.ID)
		if err != nil || settled.Status != wantStatus || settled.SuccessCount != len(outcomes) ||
			settled.SkippedCount != wantSkipped || settled.CompletedAt == nil {
			t.Fatalf("outcomes did not settle job: %+v, %v", settled, err)
		}
		if err := store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID); err != nil {
			t.Fatal(err)
		}
		unchanged, err := store.GetTenantJob(ctx, tenant, job.ID)
		if err != nil || unchanged.Status != wantStatus || unchanged.SuccessCount != len(outcomes) || unchanged.SkippedCount != wantSkipped ||
			unchanged.CompletedAt == nil || !unchanged.CompletedAt.Equal(*settled.CompletedAt) {
			t.Fatalf("late fanout failure changed settled job: %+v, %v", unchanged, err)
		}
	}
}
