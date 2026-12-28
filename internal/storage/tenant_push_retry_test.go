package storage

import (
	"context"
	"errors"
	"net"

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
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Slow"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION slow_page() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_sleep(2.1);RETURN NEW; END $$;
 CREATE TRIGGER slow_page BEFORE INSERT ON push_windows FOR EACH ROW EXECUTE FUNCTION slow_page()`); err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	attempts := 0
	var r PushReservation
	err = RetryTenantPushReservation(ctx, func(ctx context.Context) error {
		attempts++
		var e error
		r, e = store.ReserveTenantPush(ctx, b, id, 500, 50)
		return e
	})
	if err != nil || attempts != 1 || len(r.Targets) != 1 {
		t.Fatalf("slow page %v attempts %d %v", r, attempts, err)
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
			return store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID)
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
	if err != nil || failed.Status != model.NotificationJobStatusFailed || failed.SkippedCount != 0 || failed.CompletedAt == nil {
		t.Fatalf("terminal job = %+v, %v", failed, err)
	}
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 2)
	if err != nil || len(receipts) != 0 {
		t.Fatalf("terminal receipts = %+v, %v", receipts, err)
	}
}
