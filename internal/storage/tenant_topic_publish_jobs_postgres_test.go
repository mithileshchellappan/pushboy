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

func TestPostgresTenantTopicPublishAtDispatch(t *testing.T) {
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
	joining := enroll(tenant, route, "a4")
	leaving := enroll(tenant, route, "a5")
	foreign := enroll(other, otherRoute, "a1")
	set(tenant, retained.UID, TopicMembershipLaneNormal, true)
	set(tenant, rejoined.UID, TopicMembershipLaneAll, true)
	set(tenant, moved.UID, TopicMembershipLaneNormal, true)
	set(tenant, joining.UID, TopicMembershipLaneLiveActivity, true)
	set(tenant, leaving.UID, TopicMembershipLaneAll, true)
	set(other, foreign.UID, TopicMembershipLaneNormal, true)

	payload := &model.NotificationPayload{Title: "Topic publish"}
	scheduledAt := time.Now().Add(-time.Minute)
	job, err := store.CreateTenantTopicJob(ctx, tenant, topicID, payload, PushSchedule{ScheduledAt: &scheduledAt})
	if err != nil || job.Status != model.NotificationJobStatusScheduled || job.TopicID != topicID ||
		job.UserID != "" || job.TenantID != tenant || job.TotalCount != 0 {
		t.Fatalf("scheduled topic job = %+v, %v", job, err)
	}
	if receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 1); err != nil || len(receipts) != 0 {
		t.Fatalf("topic receipts at scheduling = %+v, %v", receipts, err)
	}
	if _, err := store.CreateTenantTopicJob(ctx, tenant, "foreign-only", payload, PushSchedule{}); !errors.Is(err, Errors.NotFound) {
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

	set(tenant, joining.UID, TopicMembershipLaneNormal, true)
	set(tenant, leaving.UID, TopicMembershipLaneNormal, false)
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
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || jobs[0].TenantID != tenant {
		t.Fatalf("queued topic jobs = %+v, %v", jobs, err)
	}
	if queued, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || queued.TopicID != topicID ||
		queued.UserID != "" || queued.Status != model.NotificationJobStatusQueued {
		t.Fatalf("promoted topic job = %+v, %v", queued, err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	r := reserveTargets(t, store, b, 500, 50, 4)
	slots := map[string]int{}
	for _, target := range r.Targets {
		slots[target.Token[:2]] = target.Slot
	}
	for _, prefix := range []string{"a1", "a2", "a3", "a4"} {
		if _, ok := slots[prefix]; !ok {
			t.Fatalf("missing %s", prefix)
		}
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
			_, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[slots["a2"]])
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
	if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[slots["a2"]]); !errors.Is(err, ErrTenantPushRecipientStale) {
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
	if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[slots["a3"]]); !errors.Is(err, ErrTenantPushRecipientStale) {
		t.Fatalf("former owner after round trip = %v", err)
	}

	if attempt, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[slots["a1"]]); err != nil ||
		attempt.Token != strings.Repeat("a1", 32) || attempt.ProviderRef.TenantID != tenant || attempt.ProviderRef.RouteID != route {
		t.Fatalf("retained normal recipient = %+v, %v", attempt, err)
	}
	if attempt, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[slots["a4"]]); err != nil || attempt.Token != strings.Repeat("a4", 32) {
		t.Fatalf("subscriber added after scheduling = %+v, %v", attempt, err)
	}
	if err := store.CheckpointTenantPush(ctx, b, r.ID, []PushResult{
		{Slot: slots["a1"], Status: model.DeliveryStatusSuccess}, {Slot: slots["a4"], Status: model.DeliveryStatusSuccess},
		{Slot: slots["a2"], Status: model.DeliveryStatusSkipped}, {Slot: slots["a3"], Status: model.DeliveryStatusSkipped},
	}); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || pending.Status != model.NotificationJobStatusInProgress || pending.CompletedAt != nil {
		t.Fatalf("outcomes before finalization = %+v, %v", pending, err)
	}
	finishBatch(t, store, b)
	if finished, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || finished.TopicID != topicID ||
		finished.Status != model.NotificationJobStatusCompleted || finished.SuccessCount != 2 || finished.SkippedCount != 2 {
		t.Fatalf("completed topic job = %+v, %v", finished, err)
	}

	oldJob, err := store.CreateTenantTopicJob(ctx, tenant, topicID, payload, PushSchedule{})
	if err != nil || oldJob.TotalCount != 0 {
		t.Fatalf("immediate topic job = %+v, %v", oldJob, err)
	}
	b, _ = claimScanBatch(t, store, tenant, oldJob.ID)
	r = reserveTargets(t, store, b, 500, 50, 4)
	if err := store.DeleteTenantTopic(ctx, tenant, topicID); err != nil {
		t.Fatal(err)
	}
	createTopic(tenant, topicID)
	set(tenant, retained.UID, TopicMembershipLaneNormal, true)
	if readJob, err := store.GetTenantJob(ctx, tenant, oldJob.ID); err != nil || readJob.TopicID != topicID {
		t.Fatalf("read job after topic deletion = %+v, %v", readJob, err)
	}
	for _, target := range r.Targets {
		if _, err := store.CheckTenantPushRecipient(ctx, b, target); !errors.Is(err, ErrTenantPushRecipientStale) {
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
	job, err := store.CreateTenantTopicJob(ctx, tenant, topicID, payload, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	r := reserveTargets(t, store, b, 500, 50, 1)
	if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "topic-endpoint",
		ExpectedRegistrationID: &registration.ID, ExpectedRegistrationVersion: registration.RegistrationVersion,
	}); err != nil {
		t.Fatal(err)
	}
	admitted, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, topicID, TopicMembershipLaneNormal, false); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckpointTenantPush(ctx, b, r.ID, []PushResult{{Slot: 0, Status: model.DeliveryStatusFailed, Reason: model.TenantPushReasonInvalidRegistration, AdmittedVersion: admitted.RegistrationVersion}}); err != nil {
		t.Fatal(err)
	}
	direct, err := store.CreateTenantUserJob(ctx, tenant, device.UID, payload, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = claimScanBatch(t, store, tenant, direct.ID)
	reserveTargets(t, store, b, 500, 50, 0)
	finishBatch(t, store, b)
}
