package storage

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

func enrollScanDevices(t *testing.T, store *PostgresStore, tenant uuid.UUID, count int) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	owner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "scan", ExternalID: uuid.NewString()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "scan-project")
	os := "android"
	for range count {
		d, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{OS: &os}, &owner.UID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenant, d.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: d.ID.String()}); err != nil {
			t.Fatal(err)
		}
	}
	return owner.UID
}

func TestPostgresConcurrentPushScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 23)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "All devices"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	ids, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 1)
	if err != nil || done || len(ids) != 1 {
		t.Fatalf("first page = %v, %v, %v", ids, done, err)
	}
	claim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{TenantID: tenant, JobID: job.ID, ID: ids[0], ClaimID: claim, Status: model.DeliveryStatusSuccess}}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileTenantPushJobs(ctx, time.Minute, 0, 10); err != nil {
		t.Fatal(err)
	}
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	current, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || current.Status != model.NotificationJobStatusQueued || current.SuccessCount != 1 {
		t.Fatalf("partial scan = %+v, %v", current, err)
	}

	seen := map[string]bool{ids[0]: true}
	var mu sync.Mutex
	var scans sync.WaitGroup
	for range 3 {
		scans.Add(1)
		go func() {
			defer scans.Done()
			for {
				page, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 3)
				if err != nil || len(page) > 3 {
					t.Errorf("page = %v, %v", page, err)
					return
				}
				mu.Lock()
				for _, id := range page {
					if key, err := uuid.Parse(id); err != nil || key.Variant() != uuid.RFC4122 || key.Version() != 8 {
						t.Errorf("invalid receipt UUID %s", id)
					}
					if seen[id] {
						t.Errorf("duplicate receipt %s", id)
					}
					seen[id] = true
				}
				mu.Unlock()
				if done {
					return
				}
			}
		}()
	}
	scans.Wait()
	pending, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 30)
	if err != nil || len(seen) != 23 || len(pending) != 22 {
		t.Fatalf("scanned %d, pending %d: %v", len(seen), len(pending), err)
	}
	want := append(pending, ids[0])
	slices.Sort(want)
	var history []string
	cursor := ""
	for len(history) < len(want) {
		page, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, cursor, 5)
		if err != nil || len(page) == 0 || len(page) > 5 {
			t.Fatalf("receipt history page = %v, %v", page, err)
		}
		for _, receipt := range page {
			history = append(history, receipt.ID)
		}
		cursor = page[len(page)-1].ID
	}
	if !slices.Equal(history, want) {
		t.Fatalf("mixed receipt history = %v, want %v", history, want)
	}
}

func TestPostgresPushScanDoesNotFollowRecreatedTopic(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	const topic = "alerts"
	if _, err := store.CreateTenantTopic(ctx, tenant, topic, topic); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantTopicJob(ctx, tenant, topic, &model.NotificationPayload{Title: "Original topic"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTenantTopic(ctx, tenant, topic); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantTopic(ctx, tenant, topic, topic); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, uid, topic, TopicMembershipLaneNormal, true); err != nil {
		t.Fatal(err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 0)
}

func TestPostgresPushExpiresAcrossRecovery(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 3)
	until := time.Now().UTC().Truncate(time.Microsecond).Add(time.Hour)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Flash"}, PushSchedule{ExpiresAt: &until})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AcknowledgeTenantPushJobPublication(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	ids, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 2)
	if err != nil || done || len(ids) != 2 {
		t.Fatalf("page = %v, %v, %v", ids, done, err)
	}
	claim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.GetRecoverableTenantPushJobs(ctx, 0, 10)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].ExpiresAt == nil || !jobs[0].ExpiresAt.Equal(until) {
		t.Fatalf("recoverable jobs = %+v, %v", jobs, err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE publish_jobs SET expires_at = now() - interval '1 minute' WHERE id = $1", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); !errors.Is(err, ErrTenantPushExpired) {
		t.Fatalf("expired admission = %v", err)
	}
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[1], uuid.New()); !errors.Is(err, ErrTenantPushRecipientDone) {
		t.Fatalf("expired claim = %v", err)
	}
	if ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 2); err != nil || len(ids) != 0 {
		t.Fatalf("expired pending = %v, %v", ids, err)
	}
	if page, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 2); err != nil || !done || len(page) != 0 {
		t.Fatalf("expired scan = %v, %v, %v", page, done, err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{TenantID: tenant, JobID: job.ID, ID: ids[0], ClaimID: claim, Status: model.DeliveryStatusSkipped, StatusReason: model.TenantPushReasonExpired}}); err != nil {
		t.Fatal(err)
	}
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 3)
	if err != nil || len(receipts) != 2 || receipts[0].StatusReason != model.TenantPushReasonExpired || receipts[1].StatusReason != model.TenantPushReasonExpired {
		t.Fatalf("expired receipts = %+v, %v", receipts, err)
	}
	settled, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || settled.Status != model.NotificationJobStatusFailed || settled.SkippedCount != 2 || settled.TotalCount != 2 || settled.CompletedAt == nil {
		t.Fatalf("expired job = %+v, %v", settled, err)
	}
}

func TestPostgresPushScanRollbackRequiresDrain(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(t.Context(), tenant, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantUserJob(t.Context(), tenant, user.UID, &model.NotificationPayload{Title: "Pending"}, PushSchedule{}); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("rollback with an unscanned job = %v", err)
	}
}

func TestPostgresPushScanEndpointTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	store.db.SetMaxOpenConns(1)
	tenant := tenantPushJobTestTenant(t, store)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "transfer-project")
	user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "one"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(id string) TenantInstallation {
		t.Helper()
		os := "android"
		d, _, err := store.EnrollInstallation(ctx, tenant, uuid.MustParse(id), InstallationObservations{OS: &os}, &user.UID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	first := enroll("10000000-0000-4000-8000-000000000001")
	next := enroll("20000000-0000-4000-8000-000000000002")
	other := enroll("30000000-0000-4000-8000-000000000003")
	if _, err := store.RegisterPush(ctx, tenant, other.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "other-endpoint"}); err != nil {
		t.Fatal(err)
	}
	change := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "shared-endpoint"}
	source, err := store.RegisterPush(ctx, tenant, first.ID, change)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, user.UID, &model.NotificationPayload{Title: "Transfer"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	ids, done, err := store.ScanTenantPushPage(ctx, batch, epoch, 1)
	if err != nil || done || len(ids) != 1 {
		t.Fatalf("first page = %v, %v, %v", ids, done, err)
	}
	claim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{ID: ids[0], TenantID: tenant, JobID: job.ID, ClaimID: claim, Status: model.DeliveryStatusSuccess, DispatchedAt: time.Now()}}); err != nil {
		t.Fatal(err)
	}
	change.OperationID = uuid.New()
	_, err = store.ClaimPush(ctx, tenant, next.ID, change, TenantPushClaim{
		Source:                   TenantPushClaimSource{RegistrationID: source.ID, RegistrationVersion: source.RegistrationVersion, OwnershipVersion: first.OwnershipVersion},
		ExpectedOwnershipVersion: next.OwnershipVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	ids, done, err = store.ScanTenantPushPage(ctx, batch, epoch, 2)
	if err != nil || !done || len(ids) != 1 {
		t.Fatalf("remaining page after transfer = %v, %v, %v", ids, done, err)
	}
	if attempt, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], uuid.New()); err != nil || attempt.Token != "other-endpoint" {
		t.Fatalf("unrelated device after transfer = %+v, %v", attempt, err)
	}
}

func TestPostgresPushAdmissionExpiresWaitingForDevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Deadline"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	ids, _, err := store.ScanTenantPushPage(ctx, batch, epoch, 1)
	if err != nil || len(ids) != 1 {
		t.Fatalf("page = %v, %v", ids, err)
	}
	claim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT id FROM devices WHERE tenant_id=$1 AND user_uid=$2 FOR UPDATE", tenant, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE publish_jobs SET expires_at = clock_timestamp() + interval '200 milliseconds' WHERE id = $1", job.ID); err != nil {
		t.Fatal(err)
	}
	release := time.AfterFunc(350*time.Millisecond, func() { _ = tx.Rollback() })
	defer release.Stop()
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); !errors.Is(err, ErrTenantPushExpired) {
		t.Fatalf("admission after deadline = %v", err)
	}
}
