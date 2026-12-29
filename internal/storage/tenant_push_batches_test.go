package storage

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPushRangeSizing(t *testing.T) {
	for members, want := range map[int64]int{0: 1, 128: 1, 129: 2, 256: 2, 257: 4, 20000: 4, 20001: 8, 640001: 256, 3000000: 256} {
		if got := pushRangeCount(members); got != want {
			t.Errorf("%d members planned %d ranges, want %d", members, got, want)
		}
	}
}

func TestPostgresPushRangeRecovery(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	if _, err := store.CreateTenantTopic(ctx, tenant, "alerts", "Alerts"); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "range-project")
	for _, uid := range []uuid.UUID{{}, {0x40}, {0x80}, {0xc0}, uuid.Max} {
		if _, err := store.db.ExecContext(ctx, `INSERT INTO users (tenant_id,uid,kind) VALUES ($1,$2,'anonymous')`, tenant, uid); err != nil {
			t.Fatal(err)
		}
		d := enrollPushRegistrationTestDevice(t, store, tenant)
		if _, err := store.db.ExecContext(ctx, `UPDATE devices SET user_uid=$3 WHERE tenant_id=$1 AND id=$2`, tenant, d.ID, uid); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenant, d.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: d.ID.String()}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO user_topic_subscriptions (tenant_id,user_uid,topic_id,normal_subscribed_at,normal_membership_id) VALUES ($1,$2,'alerts',now(),gen_random_uuid())`, tenant, uid); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE topic_subscriber_counts SET subscribers=200 WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantTopicJob(ctx, tenant, "alerts", &model.NotificationPayload{Title: "Race"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	runConcurrently(3, func(_ int) {
		if got, err := store.PlanTenantPush(ctx, tenant, job.ID); err != nil || got.RouteVersions[route] != 1 || !slices.Equal(got.Ordinals, []int{0, 1, 2, 3}) {
			t.Errorf("concurrent plan = %v, %v", got, err)
		}
	})
	if _, err := store.db.ExecContext(ctx, `UPDATE topic_subscriber_counts SET subscribers=0 WHERE tenant_id=$1`, tenant); err != nil {
		t.Fatal(err)
	}
	item := model.JobItem{ID: job.ID, TenantID: tenant}
	batch := model.PushBatch{Job: item, Ordinal: 3, RouteVersions: map[uuid.UUID]int64{route: 1}}
	foreign := batch
	foreign.Job.TenantID = uuid.New()
	if got, err := store.ClaimTenantPushBatch(ctx, foreign, time.Minute); err != nil || got != 0 {
		t.Fatalf("foreign claim %d, %v", got, err)
	}
	var epochs [2]int64
	runConcurrently(2, func(i int) {
		epoch, err := store.ClaimTenantPushBatch(ctx, batch, time.Minute)
		if err != nil {
			t.Error(err)
		}
		epochs[i] = epoch
	})
	if epochs[0]+epochs[1] != 1 {
		t.Fatalf("duplicate claims %v", epochs)
	}
	batch.Generation = 1
	reserveTargets(t, store, batch, 1, 1, 1)
	if err := store.RecordTenantPushFanoutFailure(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 1, job.ID); err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("missed offer alongside an active range = %v, %v", jobs, err)
	}
	runConcurrently(3, func(i int) {
		b := model.PushBatch{Job: item, Ordinal: i, RouteVersions: batch.RouteVersions}
		if epoch, err := store.ClaimTenantPushBatch(ctx, b, time.Minute); err != nil || epoch != 1 {
			t.Errorf("claim %d = %d, %v", i, epoch, err)
		}
	})
	if _, err := store.db.ExecContext(ctx, `UPDATE push_batches SET lease_until=now()-interval '1 minute' WHERE job_id=$1 AND ordinal=3`, job.ID); err != nil {
		t.Fatal(err)
	}
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10, job.ID); err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("recovery alongside healthy siblings = %v, %v", jobs, err)
	}
	if got, err := store.PlanTenantPush(ctx, tenant, job.ID); err != nil || !slices.Equal(got.Ordinals, []int{3}) {
		t.Fatalf("recovery plan %v, %v", got, err)
	}
	if ok, err := store.RenewTenantPushBatch(ctx, batch, 1, time.Minute); err != nil || ok {
		t.Fatalf("expired renewal %v %v", ok, err)
	}
	if epoch, err := store.ClaimTenantPushBatch(ctx, batch, time.Minute); err != nil || epoch != 2 {
		t.Fatalf("takeover = %d, %v", epoch, err)
	}
	if !reserveTargets(t, store, batch, 2, 2, 0).Done {
		t.Fatal("expired owner still active")
	}
	if ok, err := store.RenewTenantPushBatch(ctx, batch, 1, time.Minute); err != nil || ok {
		t.Fatalf("stale renewal %v %v", ok, err)
	}
	if ok, err := store.RenewTenantPushBatch(ctx, batch, 2, time.Minute); err != nil || !ok {
		t.Fatalf("active renewal %v %v", ok, err)
	}
	runConcurrently(4, func(i int) {
		epoch := int64(1)
		if i == 3 {
			epoch = 2
		}
		b := model.PushBatch{Job: item, Ordinal: i, RouteVersions: batch.RouteVersions}
		b.Generation = epoch
		if i == 3 {
			if r, err := store.ReserveTenantPush(ctx, b, uuid.New(), 2, 2); err != nil || len(r.Targets) > 0 {
				t.Errorf("recover pending %v %v", r, err)
				return
			}
		}
		r, err := store.ReserveTenantPush(ctx, b, uuid.New(), 2, 2)
		if err != nil || len(r.Targets) != 1 {
			t.Errorf("range %d: %v %v", i, r, err)
			return
		}
		if err := store.CheckpointTenantPush(ctx, b, r.ID, []PushResult{{Slot: 0, Status: model.DeliveryStatusSuccess}}); err != nil {
			t.Error(err)
			return
		}
		if r, err := store.ReserveTenantPush(ctx, b, uuid.New(), 2, 2); err != nil || !r.Done {
			t.Errorf("close range %v %v", r, err)
		}
	})
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || got.TotalCount != 5 || got.Status != model.NotificationJobStatusCompleted || got.SuccessCount != 4 || got.UnknownCount != 1 {
		t.Fatalf("final job = %+v, %v", got, err)
	}
}

func TestPostgresPushRangeFailureBudget(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	user := enrollScanDevices(t, store, tenant, 2)
	job, err := store.CreateTenantUserJob(ctx, tenant, user, &model.NotificationPayload{Title: "Page failure"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	for i := range 4 {
		if i == 1 {
			acceptTargets(t, store, batch, reserveTargets(t, store, batch, 1, 1, 1))
			if err := store.RecordTenantPushBatchFailure(ctx, batch, epoch-1); err != nil {
				t.Fatal(err)
			}
		}
		runConcurrently(2, func(int) {
			if err := store.RecordTenantPushBatchFailure(ctx, batch, epoch); err != nil {
				t.Error(err)
			}
		})
		if i < 3 {
			if claim, err := store.ClaimTenantPushBatch(ctx, batch, time.Minute); err != nil || claim != 0 {
				t.Fatalf("claimed during backoff %d, %v", claim, err)
			}
			if _, err := store.db.ExecContext(ctx, `UPDATE push_batches SET available_at=now() WHERE job_id=$1`, job.ID); err != nil {
				t.Fatal(err)
			}
		}
		epoch, err = store.ClaimTenantPushBatch(ctx, batch, time.Minute)
		if err != nil || epoch == 0 {
			t.Fatalf("after failure %d got generation %d, %v", i, epoch, err)
		}
		batch.Generation = epoch
	}
	finishBatch(t, store, batch)
	failed, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || failed.Status != model.NotificationJobStatusFailed || failed.SuccessCount != 1 || failed.Coverage != "partial" || failed.CompletedAt == nil {
		t.Fatalf("failed range job = %+v, %v", failed, err)
	}
}

func TestPostgresPushRangeMigration(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(48); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	ctx := t.Context()
	tenant := tenantPushJobTestTenant(t, store)
	user := enrollScanDevices(t, store, tenant, 2)
	job, err := store.CreateTenantUserJob(ctx, tenant, user, &model.NotificationPayload{Title: "Migration"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET scan_user_uid=$1,scan_device_id=(SELECT id FROM devices WHERE user_uid=$1 ORDER BY id LIMIT 1) WHERE id=$2`, user, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	var carried bool
	if err := db.QueryRowContext(ctx, `SELECT cursor_uid=$1 AND cursor_device=(SELECT id FROM devices WHERE user_uid=$1 ORDER BY id LIMIT 1) FROM push_batches WHERE job_id=$2`, user, job.ID).Scan(&carried); err != nil || !carried {
		t.Fatalf("lost cursor %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET remaining_batches=0,scan_complete=true WHERE id=$1`, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE publish_jobs SET scan_complete=false,scan_user_uid=$1 WHERE id=$2`, user, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("rollback of active ranges = %v", err)
	}
}

func TestPostgresPushRangeExpiryDuringUserDeletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "expiry"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, _ := claimScanBatch(t, store, tenant, job.ID)
	if _, err := store.db.ExecContext(ctx, "UPDATE publish_jobs SET expires_at=now()-interval '1 minute' WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM devices WHERE tenant_id=$1 AND user_uid=$2 FOR UPDATE", tenant, uid).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	deletion := make(chan error, 1)
	go func() { deletion <- store.DeleteTenantUser(ctx, tenant, uid) }()
	deleting := waitForPrivateLALock(t, ctx, store.db, pid)
	store.scanSlots = make(chan struct{}, 1)
	scan := make(chan error, 1)
	go func() { _, err := store.ReserveTenantPush(ctx, batch, uuid.New(), 5, 5); scan <- err }()
	waitForPrivateLALock(t, ctx, store.db, deleting)
	waiting, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	if _, err := store.ReserveTenantPush(waiting, batch, uuid.New(), 5, 5); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("scan waiting for capacity: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-deletion; err != nil {
		t.Fatal(err)
	}
	if err := <-scan; err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	status, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || status.Status != model.NotificationJobStatusCompleted {
		t.Fatalf("expired scan altered redacted job: %+v %v", status, err)
	}
}

func TestPostgresRecoverySkipsLeasedRanges(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	ready := func() string {
		t.Helper()
		job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Recovery"}, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	claimScanBatch(t, store, tenant, ready())
	lost := ready()
	if jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 1); err != nil || len(jobs) != 1 || jobs[0].ID != lost {
		t.Fatalf("healthy range displaced the lost job: %v, %v", jobs, err)
	}
}

func TestPostgresPushRecoveryLimitsDistinctJobs(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	if _, err := store.CreateTenantTopic(ctx, tenant, "due", "Due"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO topic_subscriber_counts(tenant_id,topic_id,shard,subscribers) VALUES($1,'due',0,129)`, tenant); err != nil {
		t.Fatal(err)
	}
	a, err := store.CreateTenantTopicJob(ctx, tenant, "due", &model.NotificationPayload{Title: "Two due"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := store.PlanTenantPush(ctx, tenant, a.ID); err != nil || len(p.Ordinals) != 2 {
		t.Fatalf("older ranges %v %v", p, err)
	}
	uid := enrollScanDevices(t, store, tenant, 1)
	b, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "One due"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if p, err := store.PlanTenantPush(ctx, tenant, b.ID); err != nil || len(p.Ordinals) != 1 {
		t.Fatalf("later range %v %v", p, err)
	}
	jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 2, a.ID)
	if err != nil || len(jobs) != 2 || jobs[0].ID != a.ID || jobs[1].ID != b.ID {
		t.Fatalf("two due jobs, got %v %v", jobs, err)
	}
}
