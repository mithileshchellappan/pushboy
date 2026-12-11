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

func TestPostgresTenantTopicPublishSnapshot(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant, other := tenantPushJobTestTenant(t, store), tenantPushJobTestTenant(t, store)
	const topicID = "topic-publish"
	createTopic := func(tenantID uuid.UUID, id string) {
		t.Helper()
		if _, err := store.CreateTenantTopic(ctx, tenantID, id, id); err != nil {
			t.Fatal(err)
		}
	}
	createTopic(tenant, topicID)
	createTopic(other, topicID)
	createTopic(other, "foreign-only")
	route := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.publish")
	otherRoute := pushRegistrationTestProvider(t, store, other, model.APNS, "sandbox", "com.example.publish")
	enroll := func(tenantID, routeID uuid.UUID, prefix string) TenantInstallation {
		t.Helper()
		device := enrollPushRegistrationTestDevice(t, store, tenantID)
		device, err := store.IdentifyInstallation(ctx, tenantID, device.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		}, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "test", ExternalID: prefix}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenantID, device.ID, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: routeID, Token: strings.Repeat(prefix, 32),
		}); err != nil {
			t.Fatal(err)
		}
		return device
	}
	set := func(tenantID, uid uuid.UUID, lane string, subscribed bool) {
		t.Helper()
		if err := store.SetTenantTopicMembership(ctx, tenantID, uid, topicID, lane, subscribed); err != nil {
			t.Fatal(err)
		}
	}

	retained := enroll(tenant, route, "a1")
	rejoined := enroll(tenant, route, "a2")
	moved := enroll(tenant, route, "a3")
	laOnly := enroll(tenant, route, "a4")
	foreign := enroll(other, otherRoute, "a1")
	set(tenant, retained.UID, TopicMembershipLaneNormal, true)
	set(tenant, rejoined.UID, TopicMembershipLaneAll, true)
	set(tenant, moved.UID, TopicMembershipLaneNormal, true)
	set(tenant, laOnly.UID, TopicMembershipLaneLiveActivity, true)
	set(other, foreign.UID, TopicMembershipLaneNormal, true)

	payload := &model.NotificationPayload{Title: "Topic publish"}
	scheduledAt := time.Now().Add(-time.Minute)
	job, err := store.CreateTenantTopicJob(ctx, tenant, topicID, payload, &scheduledAt)
	if err != nil || job.Status != model.NotificationJobStatusScheduled || job.TopicID != topicID ||
		job.UserID != "" || job.TenantID != tenant || job.TotalCount != 3 {
		t.Fatalf("scheduled topic snapshot = %+v, %v", job, err)
	}
	if _, err := store.CreateTenantTopicJob(ctx, tenant, "foreign-only", payload, nil); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("publish to foreign topic = %v", err)
	}
	if _, err := store.GetTenantJob(ctx, other, job.ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("read topic job from other tenant = %v", err)
	}
	if _, err := store.ListTenantJobReceipts(ctx, other, job.ID, "", 10); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("read topic receipts from other tenant = %v", err)
	}
	if jobs, err := store.ListTenantUserNotifications(ctx, tenant, retained.UID, NotificationListQuery{Limit: 10}); err != nil || len(jobs) != 0 {
		t.Fatalf("direct history contains topic jobs = %+v, %v", jobs, err)
	}

	set(tenant, laOnly.UID, TopicMembershipLaneNormal, true)
	set(tenant, retained.UID, TopicMembershipLaneAll, true)
	set(tenant, retained.UID, TopicMembershipLaneLiveActivity, false)
	registration, err := store.GetPushRegistration(ctx, tenant, retained.ID)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed, err := store.RegisterPush(ctx, tenant, retained.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: strings.Repeat("a1", 32),
		ExpectedRegistrationID: &registration.ID, ExpectedRegistrationVersion: registration.RegistrationVersion,
	}); err != nil || refreshed.ID != registration.ID || refreshed.RegistrationVersion != registration.RegistrationVersion+1 {
		t.Fatalf("confirm scheduled recipient: %+v, %v", refreshed, err)
	}

	jobs, err := store.GetScheduledJobs(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].TopicID != topicID ||
		jobs[0].UserID != "" || jobs[0].Status != model.NotificationJobStatusQueued {
		t.Fatalf("queued topic jobs = %+v, %v", jobs, err)
	}
	list, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 10)
	if err != nil || len(list) != 3 {
		t.Fatalf("topic receipts = %+v, %v", list, err)
	}
	receipts := make(map[uuid.UUID]string)
	for _, receipt := range list {
		receipts[receipt.DeviceID] = receipt.ID
	}
	for _, device := range []TenantInstallation{retained, rejoined, moved} {
		if receipts[device.ID] == "" {
			t.Fatalf("missing receipt for %s: %+v", device.ID, list)
		}
	}

	rejoinedClaim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, receipts[rejoined.ID], rejoinedClaim); err != nil {
		t.Fatal(err)
	}
	t.Run("admission waits for unsubscribe", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		tx, err := store.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()

		var blocker int
		err = tx.QueryRowContext(ctx, `
			UPDATE user_topic_subscriptions SET normal_subscribed_at = NULL, normal_membership_id = NULL
			WHERE tenant_id = $1 AND user_uid = $2 AND topic_id = $3
			RETURNING pg_backend_pid()`, tenant, rejoined.UID, topicID).Scan(&blocker)
		if err != nil {
			t.Fatal(err)
		}
		admission := make(chan error, 1)
		go func() {
			_, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, receipts[rejoined.ID], rejoinedClaim)
			admission <- err
		}()
		poll := time.NewTicker(10 * time.Millisecond)
		defer poll.Stop()
		for {
			var waiting bool
			if err := store.db.QueryRowContext(ctx, `
				SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case err := <-admission:
				t.Fatalf("admission finished before unsubscribe committed: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-poll.C:
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-admission:
			if !errors.Is(err, ErrTenantPushRecipientStale) {
				t.Fatalf("admission after unsubscribe committed: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	})
	set(tenant, rejoined.UID, TopicMembershipLaneNormal, true)
	if _, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, receipts[rejoined.ID], rejoinedClaim); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("rejoined recipient admission = %v", err)
	}

	identified, err := store.IdentifyInstallation(ctx, tenant, moved.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: moved.OwnershipVersion,
	}, InstallationIdentification{UID: &retained.UID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.IdentifyInstallation(ctx, tenant, moved.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: identified.OwnershipVersion,
	}, InstallationIdentification{UID: &moved.UID}); err != nil {
		t.Fatal(err)
	}
	movedClaim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, receipts[moved.ID], movedClaim); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("former owner after round trip = %v", err)
	}

	retainedClaim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, receipts[retained.ID], retainedClaim); err != nil {
		t.Fatal(err)
	}
	if attempt, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, receipts[retained.ID], retainedClaim); err != nil ||
		attempt.Token != strings.Repeat("a1", 32) || attempt.ProviderRef.TenantID != tenant || attempt.ProviderRef.RouteID != route {
		t.Fatalf("retained normal recipient = %+v, %v", attempt, err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{
		{TenantID: tenant, JobID: job.ID, ID: receipts[retained.ID], ClaimID: retainedClaim, Status: model.DeliveryStatusSuccess},
		{TenantID: tenant, JobID: job.ID, ID: receipts[rejoined.ID], ClaimID: rejoinedClaim, Status: model.DeliveryStatusSkipped},
		{TenantID: tenant, JobID: job.ID, ID: receipts[moved.ID], ClaimID: movedClaim, Status: model.DeliveryStatusSkipped},
	}); err != nil {
		t.Fatal(err)
	}
	if finished, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || finished.TopicID != topicID ||
		finished.Status != model.NotificationJobStatusCompleted || finished.SuccessCount != 1 || finished.SkippedCount != 2 {
		t.Fatalf("completed topic job = %+v, %v", finished, err)
	}

	oldJob, err := store.CreateTenantTopicJob(ctx, tenant, topicID, payload, nil)
	if err != nil || oldJob.TotalCount != 4 {
		t.Fatalf("immediate topic snapshot = %+v, %v", oldJob, err)
	}
	if err := store.DeleteTenantTopic(ctx, tenant, topicID); err != nil {
		t.Fatal(err)
	}
	createTopic(tenant, topicID)
	set(tenant, retained.UID, TopicMembershipLaneNormal, true)
	if readJob, err := store.GetTenantJob(ctx, tenant, oldJob.ID); err != nil || readJob.TopicID != topicID {
		t.Fatalf("read job after topic deletion = %+v, %v", readJob, err)
	}
	list, err = store.ListTenantJobReceipts(ctx, tenant, oldJob.ID, "", 10)
	if err != nil || len(list) != 4 {
		t.Fatalf("topic receipts after deletion = %+v, %v", list, err)
	}
	for _, receipt := range list {
		if _, err := store.ClaimTenantPushRecipient(ctx, tenant, oldJob.ID, receipt.ID, uuid.New()); !errors.Is(err, ErrTenantPushRecipientStale) {
			t.Fatalf("recipient from deleted topic = %v", err)
		}
	}
}

func TestPostgresTenantTopicInvalidRegistrationAfterUnsubscribe(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "topic-project")
	registration, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "topic-endpoint",
	})
	if err != nil {
		t.Fatal(err)
	}
	const topicID = "topic-invalid-registration"
	if _, err := store.CreateTenantTopic(ctx, tenant, topicID, topicID); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, topicID, TopicMembershipLaneNormal, true); err != nil {
		t.Fatal(err)
	}
	payload := &model.NotificationPayload{Title: "Topic publish"}
	job, err := store.CreateTenantTopicJob(ctx, tenant, topicID, payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := store.GetTenantPushRecipientBatch(ctx, tenant, job.ID, "", 2)
	if err != nil || len(ids) != 1 {
		t.Fatalf("topic recipients = %v, %v", ids, err)
	}
	claim := uuid.New()
	if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "topic-endpoint",
		ExpectedRegistrationID: &registration.ID, ExpectedRegistrationVersion: registration.RegistrationVersion,
	}); err != nil {
		t.Fatal(err)
	}
	admitted, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, ids[0], claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, topicID, TopicMembershipLaneNormal, false); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{
		TenantID: tenant, JobID: job.ID, ID: ids[0], ClaimID: claim, Status: model.DeliveryStatusFailed,
		StatusReason: model.TenantPushReasonInvalidRegistration, InvalidateRegistration: true,
		AdmittedRegistrationVersion: admitted.RegistrationVersion,
	}}); err != nil {
		t.Fatal(err)
	}
	direct, err := store.CreateTenantUserJob(ctx, tenant, device.UID, payload, nil)
	if err != nil || direct.TotalCount != 0 {
		t.Fatalf("direct job still targets definitively invalid registration: %+v, %v", direct, err)
	}
}

func TestPostgresTenantTopicPublishBeforeAnalyze(t *testing.T) {
	migrations, db := newTenantMigrationFixture(t)
	if err := migrations.Up(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := &PostgresStore{db: db}
	tenantID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'publisher')`, tenantID); err != nil {
		t.Fatal(err)
	}
	const topicID = "news"
	if _, err := store.CreateTenantTopic(ctx, tenantID, topicID, topicID); err != nil {
		t.Fatal(err)
	}
	routeID := pushRegistrationTestProvider(t, store, tenantID, model.FCM, "production", "test-project")

	if _, err := db.ExecContext(ctx, `
		ALTER TABLE users SET (autovacuum_enabled = false);
		ALTER TABLE tenant_devices SET (autovacuum_enabled = false);
		ALTER TABLE tokens SET (autovacuum_enabled = false);
		ALTER TABLE user_topic_subscriptions SET (autovacuum_enabled = false);`); err != nil {
		t.Fatal(err)
	}
	const recipients = 2000
	if _, err := db.ExecContext(ctx, `
		WITH subscribers AS (
			INSERT INTO users (tenant_id, uid, kind)
			SELECT $1, gen_random_uuid(), 'anonymous' FROM generate_series(1, $4::int)
			RETURNING tenant_id, uid
		), memberships AS (
			INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, normal_membership_id)
			SELECT tenant_id, uid, $2, now(), gen_random_uuid() FROM subscribers
		), devices AS (
			INSERT INTO tenant_devices (tenant_id, id, user_uid, origin)
			SELECT tenant_id, gen_random_uuid(), uid, 'registered' FROM subscribers
			RETURNING tenant_id, id
		), operations AS (
			INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
			SELECT tenant_id, id, gen_random_uuid(), sha256(uuid_send(id)) FROM devices
			RETURNING tenant_id, device_id, operation_id
		)
		INSERT INTO tokens (id, platform, token, created_at, tenant_id, device_id, provider_config_id, registration_id,
			token_fingerprint, registration_version, registration_operation_id, registration_confirmed_at)
		SELECT gen_random_uuid()::text, 'fcm', device_id::text, now(), tenant_id, device_id, $3, gen_random_uuid(),
			sha256(uuid_send(device_id)), 1, operation_id, now() FROM operations`, tenantID, topicID, routeID, recipients); err != nil {
		t.Fatal(err)
	}

	snapshotCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	job, err := store.CreateTenantTopicJob(snapshotCtx, tenantID, topicID, &model.NotificationPayload{Title: "News"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if job.TotalCount != recipients || job.SkippedCount != 0 {
		t.Fatalf("snapshot counts = %d total, %d skipped", job.TotalCount, job.SkippedCount)
	}
}
