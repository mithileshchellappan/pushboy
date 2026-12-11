package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func privateLAFixture(t *testing.T) (*PostgresStore, uuid.UUID) {
	t.Helper()
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	var tenant uuid.UUID
	err := store.BootstrapTenant(t.Context(), "Live activity test", func(created Tenant, secret string) error {
		tenant = created.ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, tenant
}

func privateLADevice(t *testing.T, store *PostgresStore, tenant uuid.UUID, owner *uuid.UUID) TenantInstallation {
	t.Helper()
	authorized := "authorized"
	d, _, err := store.EnrollInstallation(t.Context(), tenant, uuid.New(), InstallationObservations{NotificationPermission: &authorized}, owner)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func privateLAToken(t *testing.T, store *PostgresStore, tenant, device, route uuid.UUID, platform model.Platform, role, value string, enabledType string) string {
	t.Helper()
	id, op := uuid.NewString(), uuid.New()
	digest := sha256.Sum256([]byte(value))
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
		   VALUES ($1, $2, $3, $4)`, []any{tenant, device, op, digest[:]}},
		{`INSERT INTO live_activity_tokens (id, tenant_id, device_id, provider_config_id, platform, token_type,
		    token, token_fingerprint, registration_operation_id, registration_version, created_at, last_seen_at)
		   VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 1, now(), now())`,
			[]any{id, tenant, device, route, platform, role, value, digest[:], op}},
	} {
		if _, err := store.db.ExecContext(t.Context(), statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if enabledType != "" {
		if _, err := store.db.ExecContext(t.Context(), `
			INSERT INTO device_live_activity_settings
			    (tenant_id, device_id, activity_type, auto_start_enabled, selected_start_registration_id, binding_version, last_operation_id)
			VALUES ($1, $2, $3, true, $4, 1, $5)`, tenant, device, enabledType, id, op); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func privateLARequest(tenant uuid.UUID, activityID string, action model.LiveActivityAction) PrivateLADispatchRequest {
	return PrivateLADispatchRequest{TenantID: tenant, ActivityID: activityID, OperationID: uuid.New(),
		Action: action, Payload: []byte(`{"b":2,"a":1}`)}
}

func privateLADispatch(t *testing.T, store *PostgresStore, req PrivateLADispatchRequest, count int) *LiveActivityDispatch {
	t.Helper()
	_, dispatch, err := store.CreatePrivateLADispatch(t.Context(), req)
	if err != nil || dispatch.TotalCount != count {
		t.Fatalf("%s %s with %d recipients: %+v, %v", req.Action, req.ActivityID, count, dispatch, err)
	}
	return dispatch
}

func privateLAClaims(t *testing.T, store *PostgresStore, d *LiveActivityDispatch) map[string]model.DeliveryReceipt {
	t.Helper()
	ids, err := store.PrivateLARecipients(t.Context(), d.TenantID, d.ID, "", 10)
	if err != nil || len(ids) != d.TotalCount {
		t.Fatalf("recipients: %v, %v", ids, err)
	}
	receipts := make(map[string]model.DeliveryReceipt)
	for _, id := range ids {
		claimID := uuid.New()
		attempt, err := store.ClaimPrivateLAAttempt(t.Context(), d.TenantID, d.ID, id, claimID)
		if err != nil || attempt.InstanceID == uuid.Nil {
			t.Fatalf("claim: %+v, %v", attempt, err)
		}
		if err := store.AdmitPrivateLAAttempt(t.Context(), d.TenantID, d.ID, id, claimID, attempt); err != nil {
			t.Fatalf("admit private LA attempt: %v", err)
		}
		receipts[attempt.TokenID] = model.DeliveryReceipt{TenantID: d.TenantID, JobID: d.ID, ID: id, ClaimID: claimID,
			Status: model.DeliveryStatusSuccess}
	}
	return receipts
}

func TestPostgresPrivateLAOwnershipAndLateOutcomes(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	a, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "b"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := privateLADevice(t, store, tenant, &a.UID)
	other := privateLADevice(t, store, tenant, &a.UID)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "device-fcm", "match")
	otherToken := privateLAToken(t, store, tenant, other.ID, route, model.FCM, "update", "other-fcm", "match")
	req := privateLARequest(tenant, "a-match", model.LiveActivityActionStart)
	req.UserUID, req.ActivityType = a.UID, "match"
	start := privateLADispatch(t, store, req, 2)
	receipts := privateLAClaims(t, store, start)
	submitted := receipts[token]
	attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, start.ID, submitted.ID, submitted.ClaimID)
	if err != nil {
		t.Fatal(err)
	}

	for _, user := range []uuid.UUID{b.UID, a.UID} {
		device, err = store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		}, InstallationIdentification{UID: &user})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CheckPrivateLAAttempt(ctx, tenant, start.ID, submitted.ID, submitted.ClaimID); !errors.Is(err, ErrPrivateLAAttemptStale) {
		t.Fatalf("start under returned owner = %v", err)
	}
	binding := PrivateLAUpdateBinding{TenantID: tenant, DeviceID: device.ID, OwnershipVersion: device.OwnershipVersion,
		ActivityID: req.ActivityID, InstanceID: attempt.InstanceID, RegistrationID: token, LocalActivityID: "local"}
	if _, err := store.BindPrivateLAUpdate(ctx, binding); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("late binding = %v", err)
	}
	for i := 0; i < 2; i++ {
		for _, receipt := range receipts {
			if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
				t.Fatal(err)
			}
		}
	}
	dispatch, err := store.GetPrivateLADispatch(ctx, tenant, req.ActivityID, start.ID)
	if err != nil || dispatch.Status != "COMPLETED" || dispatch.SuccessCount != 2 {
		t.Fatalf("late successes must count once: %+v, %v", dispatch, err)
	}
	var state string
	var endpoint *string
	err = store.db.QueryRowContext(ctx, `SELECT state, update_token_id FROM live_activity_token_activities
		WHERE tenant_id = $1 AND instance_id = $2`, tenant, attempt.InstanceID).Scan(&state, &endpoint)
	if err != nil || state != "detached" || endpoint != nil {
		t.Fatalf("late success changed stale instance: %s %v %v", state, endpoint, err)
	}
	update := privateLADispatch(t, store, privateLARequest(tenant, req.ActivityID, model.LiveActivityActionUpdate), 1)
	if rs := privateLAClaims(t, store, update); rs[otherToken].ID == "" {
		t.Fatalf("other installation was lost: %v", rs)
	}
	end := privateLADispatch(t, store, privateLARequest(tenant, req.ActivityID, model.LiveActivityActionEnd), 1)
	for _, receipt := range privateLAClaims(t, store, end) {
		if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.CreatePrivateLADispatch(ctx, privateLARequest(tenant, req.ActivityID, model.LiveActivityActionUpdate)); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("update after end = %v", err)
	}
	req.Payload = []byte(`{"a":1,"b":2}`)
	if _, replay, err := store.CreatePrivateLADispatch(ctx, req); err != nil || replay.ID != start.ID {
		t.Fatalf("reordered idempotent retry = %+v, %v", replay, err)
	}
	req.OperationID = uuid.New()
	if _, _, err := store.CreatePrivateLADispatch(ctx, req); !errors.Is(err, Errors.Conflict) {
		t.Fatalf("restart with closed logical ID = %v", err)
	}
}

func TestPostgresPrivateLAFCMTopicMembershipAndEndpointReuse(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	d := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, d.ID, route, model.FCM, "update", "shared-fcm", "")
	for _, topic := range []string{"first", "second"} {
		if _, err := store.CreateTenantTopic(ctx, tenant, topic, topic); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTenantTopicMembership(ctx, tenant, d.UID, topic, TopicMembershipLaneAll, true); err != nil {
			t.Fatal(err)
		}
	}
	start := privateLARequest(tenant, "no-opt-in", model.LiveActivityActionStart)
	start.TopicID, start.ActivityType = "first", "match"
	empty := privateLADispatch(t, store, start, 0)
	job, replay, err := store.CreatePrivateLADispatch(ctx, start)
	if err != nil || empty.Status != "FAILED" || job.Status != model.LiveActivityJobStatusFailed || replay.ID != empty.ID {
		t.Fatalf("zero-token start replay = %+v, %+v, %v", job, replay, err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO device_live_activity_settings (tenant_id, device_id, activity_type, auto_start_enabled,
		    selected_start_registration_id, binding_version, last_operation_id)
		SELECT tenant_id, device_id, 'match', true, id, 1, registration_operation_id
		FROM live_activity_tokens WHERE id = $1`, token); err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{"first", "second"} {
		start := privateLARequest(tenant, "activity-"+topic, model.LiveActivityActionStart)
		start.TopicID, start.ActivityType = topic, "match"
		dispatch := privateLADispatch(t, store, start, 1)
		for _, receipt := range privateLAClaims(t, store, dispatch) {
			if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
				t.Fatal(err)
			}
		}
	}
	var activeCount int
	if err := store.db.QueryRowContext(ctx, `
		SELECT count(*) FROM live_activity_token_activities WHERE tenant_id = $1 AND update_token_id = $2 AND state = 'active'`,
		tenant, token).Scan(&activeCount); err != nil || activeCount != 2 {
		t.Fatalf("FCM shared endpoint across first and second activity = %d, %v", activeCount, err)
	}

	update := privateLADispatch(t, store, privateLARequest(tenant, "activity-first", model.LiveActivityActionUpdate), 1)
	receipt := privateLAClaims(t, store, update)[token]
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		UPDATE user_topic_subscriptions SET la_subscribed_at = NULL, la_membership_id = NULL
		WHERE tenant_id = $1 AND user_uid = $2 AND topic_id = 'first'`, tenant, d.UID); err != nil {
		t.Fatal(err)
	}
	privateLAAdmitAfterChange(t, store, receipt, tx, false, nil)
	for _, subscribe := range []bool{false, true} {
		if err := store.SetTenantTopicMembership(ctx, tenant, d.UID, "first", TopicMembershipLaneLiveActivity, subscribe); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CheckPrivateLAAttempt(ctx, tenant, update.ID, receipt.ID, receipt.ClaimID); !errors.Is(err, ErrPrivateLAAttemptStale) {
		t.Fatalf("rejoined membership revived old activity = %v", err)
	}

	privateLADispatch(t, store, privateLARequest(tenant, "activity-first", model.LiveActivityActionUpdate), 0)
	privateLADispatch(t, store, privateLARequest(tenant, "activity-second", model.LiveActivityActionUpdate), 1)
	var blocker *TopicActivityConflict
	if err := store.DeleteTenantTopic(ctx, tenant, "first"); !errors.As(err, &blocker) || blocker.ActivityID != "activity-first" || blocker.EndDispatchID != "" {
		t.Fatalf("delete active topic: %+v, %v", blocker, err)
	}
	privateLADispatch(t, store, privateLARequest(tenant, "activity-first", model.LiveActivityActionEnd), 0)
	if err := store.DeleteTenantTopic(ctx, tenant, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantTopic(ctx, tenant, "first", "first again"); err != nil {
		t.Fatal(err)
	}
	job, err = store.GetPrivateLAJob(ctx, tenant, "activity-first")
	if err != nil || job.Status != model.LiveActivityJobStatusClosed {
		t.Fatalf("deleted topic job = %+v, %v", job, err)
	}

	receipt.Status = model.DeliveryStatusFailed
	receipt.StatusReason = model.TenantPushReasonInvalidRegistration
	receipt.InvalidateRegistration = true
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	var invalidated bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT invalidated_at IS NOT NULL FROM live_activity_tokens WHERE tenant_id = $1 AND id = $2`,
		tenant, token).Scan(&invalidated); err != nil || !invalidated {
		t.Fatalf("late definitive rejection after topic deletion = %t, %v", invalidated, err)
	}
}

func TestPostgresPrivateLAStartConfirmationAfterAdmission(t *testing.T) {
	for _, tc := range []struct {
		name      string
		platform  model.Platform
		claimed   bool
		admitted  bool
		outcome   model.DeliveryStatus
		revoke    string
		noRefresh bool
		wantBound bool
	}{
		{name: "accepted APNs", claimed: true, admitted: true, outcome: model.DeliveryStatusSuccess, wantBound: true},
		{name: "admitted APNs", claimed: true, admitted: true, wantBound: true},
		{name: "unknown admitted APNs", claimed: true, admitted: true, outcome: model.DeliveryStatusUnknown, wantBound: true},
		{name: "unknown unadmitted APNs", claimed: true, outcome: model.DeliveryStatusUnknown},
		{name: "claimed unadmitted APNs", claimed: true},
		{name: "pending APNs"},
		{name: "rotated APNs", claimed: true, admitted: true, outcome: model.DeliveryStatusSuccess, revoke: "rotation"},
		{name: "changed APNs owner", claimed: true, admitted: true, outcome: model.DeliveryStatusSuccess, revoke: "owner"},
		{name: "revoked APNs consent", claimed: true, admitted: true, outcome: model.DeliveryStatusSuccess, revoke: "consent"},
		{name: "late FCM success", platform: model.FCM, claimed: true, admitted: true, outcome: model.DeliveryStatusSuccess, wantBound: true},
		{name: "unadmitted FCM success", platform: model.FCM, claimed: true, outcome: model.DeliveryStatusSuccess, noRefresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			device := privateLADevice(t, store, tenant, nil)
			platform, role := model.APNS, model.LiveActivityTokenTypeStart
			if tc.platform == model.FCM {
				platform, role = model.FCM, model.LiveActivityTokenTypeUpdate
			}
			route := pushRegistrationTestProvider(t, store, tenant, platform, "production", "project")
			registrationID := privateLAToken(t, store, tenant, device.ID, route, platform, string(role), "aabb", "match")
			start := privateLARequest(tenant, "activity", model.LiveActivityActionStart)
			start.UserUID, start.ActivityType = device.UID, "match"
			start.Options = []byte(`{"alert":{"title":"Match"},"attributesType":"MatchAttributes","attributes":{}}`)
			dispatch := privateLADispatch(t, store, start, 1)
			var instanceID uuid.UUID
			receipt := model.DeliveryReceipt{TenantID: tenant, JobID: dispatch.ID, ClaimID: uuid.New(), Status: tc.outcome}
			if err := store.db.QueryRowContext(ctx, `
				SELECT id, la_instance_id FROM delivery_receipts WHERE tenant_id = $1 AND la_dispatch_id = $2`,
				tenant, dispatch.ID).Scan(&receipt.ID, &instanceID); err != nil {
				t.Fatal(err)
			}
			var attempt PrivateLAAttempt
			if tc.claimed {
				var err error
				attempt, err = store.ClaimPrivateLAAttempt(ctx, tenant, dispatch.ID, receipt.ID, receipt.ClaimID)
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.admitted {
				if err := store.AdmitPrivateLAAttempt(ctx, tenant, dispatch.ID, receipt.ID, receipt.ClaimID, attempt); err != nil {
					t.Fatal(err)
				}
			}
			if tc.outcome != "" && platform == model.APNS {
				if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
					t.Fatal(err)
				}
			}

			if !tc.noRefresh {
				id := uuid.MustParse(registrationID)
				rawToken := "aabb"
				if tc.revoke == "rotation" {
					rawToken = "ccdd"
				}
				confirmed, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, TenantLiveActivityRegistrationChange{
					TenantPushRegistrationChange: TenantPushRegistrationChange{
						OperationID: uuid.New(), ProviderConfigID: route, Token: rawToken,
						ExpectedRegistrationID: &id, ExpectedRegistrationVersion: 1,
					},
					ExpectedOwnershipVersion: device.OwnershipVersion, Role: role,
				})
				if err != nil || confirmed.RegistrationVersion != 2 || (confirmed.ID != id) != (tc.revoke == "rotation") {
					t.Fatalf("confirm or rotate start endpoint = %+v, %v", confirmed, err)
				}
			}
			switch tc.revoke {
			case "owner":
				owner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "new"}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
					OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
				}, InstallationIdentification{UID: &owner.UID}); err != nil {
					t.Fatal(err)
				}
			case "consent":
				if _, err := store.UpdateLiveActivitySetting(ctx, tenant, device.ID, "match", TenantLiveActivitySettingChange{
					OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion, ExpectedBindingVersion: 1,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.noRefresh && (tc.outcome == "" && tc.claimed || platform == model.FCM) {
				if err := store.AdmitPrivateLAAttempt(ctx, tenant, dispatch.ID, receipt.ID, receipt.ClaimID, attempt); !errors.Is(err, ErrPrivateLAAttemptStale) {
					t.Fatalf("fresh provider attempt after confirmation = %v", err)
				}
			}

			update := privateLARequest(tenant, start.ActivityID, model.LiveActivityActionUpdate)
			if tc.wantBound {
				if _, _, err := store.CreatePrivateLADispatch(ctx, update); !errors.Is(err, Errors.Conflict) {
					t.Fatalf("update waiting for admitted start = %v", err)
				}
			}
			binding := PrivateLAUpdateBinding{
				TenantID: tenant, DeviceID: device.ID, OwnershipVersion: device.OwnershipVersion,
				ActivityID: start.ActivityID, InstanceID: instanceID, LocalActivityID: "local", Token: "abcd",
			}
			if platform == model.FCM {
				if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
					t.Fatal(err)
				}
				binding.RegistrationID, binding.Token = registrationID, ""
			}
			bound, err := store.BindPrivateLAUpdate(ctx, binding)
			if tc.wantBound {
				if err != nil || bound.RegistrationID == "" || bound.BindingVersion != 1 {
					t.Fatalf("late binding after unchanged endpoint confirmation = %+v, %v", bound, err)
				}
				privateLADispatch(t, store, update, 1)
			} else {
				if !errors.Is(err, Errors.NotFound) {
					t.Fatalf("binding for an ineligible start = %+v, %v", bound, err)
				}
				if got := privateLADispatch(t, store, update, 0); got.Status != "COMPLETED" {
					t.Fatalf("update waiting for an ineligible start = %s", got.Status)
				}
			}
		})
	}
}

func TestPostgresPrivateLAAPNSBindingAndAdmission(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.APNS, "production", "app")
	const updateToken = "ABCD"
	begin := func(activityID, activityType, raw string) PrivateLAUpdateBinding {
		t.Helper()
		start := privateLAToken(t, store, tenant, device.ID, route, model.APNS, "start", raw, activityType)
		req := privateLARequest(tenant, activityID, model.LiveActivityActionStart)
		req.UserUID, req.ActivityType = device.UID, activityType
		if _, _, err := store.CreatePrivateLADispatch(ctx, req); !errors.Is(err, ErrInvalidTenantResource) {
			t.Fatalf("APNs start missing required options = %v", err)
		}
		req.Options = []byte(`{"alert":{"title":"Match"},"attributesType":"MatchAttributes","attributes":{}}`)
		dispatch := privateLADispatch(t, store, req, 1)
		receipt := privateLAClaims(t, store, dispatch)[start]
		attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, dispatch.ID, receipt.ID, receipt.ClaimID)
		if err != nil {
			t.Fatal(err)
		}
		return PrivateLAUpdateBinding{TenantID: tenant, DeviceID: device.ID, OwnershipVersion: device.OwnershipVersion,
			ActivityID: activityID, InstanceID: attempt.InstanceID, Token: updateToken, LocalActivityID: activityID}
	}
	first := begin("first", "first-type", "aabb")
	bound, err := store.BindPrivateLAUpdate(ctx, first)
	if err != nil || bound.BindingVersion != 1 || bound.RegistrationID == "" {
		t.Fatalf("first binding = %+v, %v", bound, err)
	}
	first.Token = "abcd"
	if replay, err := store.BindPrivateLAUpdate(ctx, first); err != nil || replay != bound {
		t.Fatalf("binding replay with canonical token = %+v, %v", replay, err)
	}
	second := begin("second", "second-type", "ccdd")
	if _, err := store.BindPrivateLAUpdate(ctx, second); !errors.Is(err, Errors.Conflict) {
		t.Fatalf("duplicate APNs update endpoint = %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE device_live_activity_settings SET auto_start_enabled = false, selected_start_registration_id = NULL,
		    binding_version = binding_version + 1
		WHERE tenant_id = $1 AND device_id = $2 AND activity_type = 'second-type'`, tenant, device.ID); err != nil {
		t.Fatal(err)
	}
	second.Token = "beef"
	if _, err := store.BindPrivateLAUpdate(ctx, second); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("APNs update registration after revoked start consent = %v", err)
	}
	var unregistered bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT NOT EXISTS (SELECT 1 FROM live_activity_tokens WHERE tenant_id = $1 AND token = 'beef')`,
		tenant).Scan(&unregistered); err != nil || !unregistered {
		t.Fatalf("unproven APNs callback persisted an endpoint = %t, %v", !unregistered, err)
	}

	d := privateLADispatch(t, store, privateLARequest(tenant, first.ActivityID, model.LiveActivityActionUpdate), 1)
	receipt := privateLAClaims(t, store, d)[bound.RegistrationID]
	first.Token = "aa11"
	if _, err := store.BindPrivateLAUpdate(ctx, first); !errors.Is(err, Errors.Conflict) {
		t.Fatalf("rotation with stale binding version = %v", err)
	}
	first.ExpectedBindingVersion = 1
	rotated, err := store.BindPrivateLAUpdate(ctx, first)
	if err != nil || rotated.BindingVersion != 2 || rotated.RegistrationID == bound.RegistrationID {
		t.Fatalf("rotate APNs update endpoint = %+v, %v", rotated, err)
	}
	if _, err := store.CheckPrivateLAAttempt(ctx, tenant, d.ID, receipt.ID, receipt.ClaimID); !errors.Is(err, ErrPrivateLAAttemptStale) {
		t.Fatalf("admission after endpoint rotation = %v", err)
	}
	var scrubbed bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT token = '' AND token_fingerprint IS NULL AND superseded_at IS NOT NULL
		FROM live_activity_tokens WHERE tenant_id = $1 AND id = $2`, tenant, bound.RegistrationID).Scan(&scrubbed); err != nil || !scrubbed {
		t.Fatalf("rotated endpoint history = %t, %v", scrubbed, err)
	}
	d = privateLADispatch(t, store, privateLARequest(tenant, first.ActivityID, model.LiveActivityActionUpdate), 1)
	receipt = privateLAClaims(t, store, d)[rotated.RegistrationID]
	change, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = change.Rollback() }()
	if _, err := change.ExecContext(ctx, `
		UPDATE provider_configs SET credential_version = credential_version + 1 WHERE tenant_id = $1 AND id = $2`, tenant, route); err != nil {
		t.Fatal(err)
	}

	privateLAAdmitAfterChange(t, store, receipt, change, true, ErrPrivateLAAttemptStale)

	d = privateLADispatch(t, store, privateLARequest(tenant, first.ActivityID, model.LiveActivityActionUpdate), 1)
	receipt = privateLAClaims(t, store, d)[rotated.RegistrationID]
	receipt.Status = model.DeliveryStatusFailed
	receipt.StatusReason = model.TenantPushReasonInvalidRegistration
	receipt.InvalidateRegistration = true
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `
		SELECT token = '' AND token_fingerprint IS NULL AND invalidated_at IS NOT NULL AND superseded_at IS NOT NULL
		FROM live_activity_tokens WHERE tenant_id = $1 AND id = $2`, tenant, rotated.RegistrationID).Scan(&scrubbed); err != nil || !scrubbed {
		t.Fatalf("invalidated endpoint history = %t, %v", scrubbed, err)
	}
}

func privateLAAdmitAfterChange(t *testing.T, store *PostgresStore, receipt model.DeliveryReceipt, change *sql.Tx, commit bool, want error) {
	t.Helper()
	ctx := t.Context()
	var blockerPID int
	if err := change.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID); err != nil {
		t.Fatal(err)
	}
	admission := make(chan error, 1)
	go func() {
		_, err := store.CheckPrivateLAAttempt(ctx, receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID)
		admission <- err
	}()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case err := <-admission:
			t.Fatalf("admission returned while change was unresolved: %v", err)
		case <-deadline:
			t.Fatal("admission never waited on the in-flight change")
		case <-time.After(5 * time.Millisecond):
		}
		var blocked bool
		err := store.db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blockerPID).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
	}
	var err error
	if commit {
		err = change.Commit()
	} else {
		err = change.Rollback()
	}
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-admission:
		if !errors.Is(err, want) {
			t.Fatalf("admission after change = %v, want %v", err, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("admission remained blocked after change")
	}
}

func TestPostgresPrivateLAMigrationPreservesLegacyAssociation(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	if err := m.Migrate(34); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`INSERT INTO users (id, created_at) VALUES ('legacy-user', now())`,
		`INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at)
		    VALUES ('legacy-token', 'legacy-user', 'fcm', 'update', 'legacy-token', now(), now())`,
		`INSERT INTO live_activity_jobs (id, activity_id, activity_type, user_id, status, latest_payload, created_at, updated_at)
		    VALUES ('legacy-job', 'legacy-activity', 'match', 'legacy-user', 'ACTIVE', '{}', now(), now())`,
		`INSERT INTO live_activity_dispatches (id, live_activity_job_id, action, payload, status, total_count, success_count, failure_count, created_at)
		    VALUES ('legacy-update', 'legacy-job', 'update', '{}', 'QUEUED', 0, 0, 0, now())`,
		`INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
		    VALUES ('legacy-activity', 'legacy-token', now(), now())`,
	} {
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	var preserved bool
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM live_activity_dispatches d
		    JOIN live_activity_jobs j ON j.id = d.live_activity_job_id
		    JOIN live_activity_token_activities a ON a.activity_id = j.activity_id
		    JOIN live_activity_tokens t ON t.id = a.token_id
		    WHERE d.id = 'legacy-update' AND t.id = 'legacy-token'
		      AND d.tenant_id IS NULL AND j.tenant_id IS NULL AND a.tenant_id IS NULL AND t.tenant_id IS NULL
		      AND t.user_id = j.user_id AND t.token_type = 'update'
		)`).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("migrated legacy cohort preserved = %t, %v", preserved, err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	var tokenID string
	if err := db.QueryRowContext(ctx, `
		SELECT token_id FROM live_activity_token_activities WHERE activity_id = 'legacy-activity'`).Scan(&tokenID); err != nil || tokenID != "legacy-token" {
		t.Fatalf("rolled back legacy cohort = %q, %v", tokenID, err)
	}
}

func TestPostgresPrivateLADeletionRedactsDirectPayloadAndPreservesHistory(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	d := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, d.ID, route, model.FCM, "update", "deleted-endpoint", "match")
	if _, err := store.CreateTenantTopic(ctx, tenant, "shared", "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, d.UID, "shared", TopicMembershipLaneAll, true); err != nil {
		t.Fatal(err)
	}
	direct := privateLARequest(tenant, "direct", model.LiveActivityActionStart)
	direct.UserUID, direct.ActivityType = d.UID, "match"
	direct.Payload = []byte(`{"private":"account content"}`)
	direct.Options = []byte(`{"alert":{"title":"Private"}}`)
	directDispatch := privateLADispatch(t, store, direct, 1)
	for _, receipt := range privateLAClaims(t, store, directDispatch) {
		if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
			t.Fatal(err)
		}
	}
	shared := privateLARequest(tenant, "topic", model.LiveActivityActionStart)
	shared.TopicID, shared.ActivityType = "shared", "match"
	privateLADispatch(t, store, shared, 1)

	if err := store.DeleteTenantUser(ctx, tenant, d.UID); err != nil {
		t.Fatal(err)
	}
	job, err := store.GetPrivateLAJob(ctx, tenant, direct.ActivityID)
	if err != nil || job.Status != model.LiveActivityJobStatusClosed || string(job.LatestPayload) != "{}" || job.Options != nil {
		t.Fatalf("direct job after deletion = %+v, %v", job, err)
	}
	dispatch, err := store.GetPrivateLADispatch(ctx, tenant, direct.ActivityID, directDispatch.ID)
	if err != nil || string(dispatch.Payload) != "{}" || dispatch.Options != nil || dispatch.SuccessCount != 1 {
		t.Fatalf("direct dispatch after deletion = %+v, %v", dispatch, err)
	}
	job, err = store.GetPrivateLAJob(ctx, tenant, shared.ActivityID)
	if err != nil || job.Status != model.LiveActivityJobStatusActive || string(job.LatestPayload) == "{}" {
		t.Fatalf("shared topic job after deletion = %+v, %v", job, err)
	}
	var scrubbed bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT t.token = '' AND t.registration_operation_id IS NULL AND i.state = 'ended'
		FROM live_activity_tokens t JOIN live_activity_token_activities i ON t.tenant_id = i.tenant_id AND t.id = i.update_token_id
		WHERE t.tenant_id = $1 AND t.id = $2 AND i.activity_id = 'direct'`, tenant, token).Scan(&scrubbed); err != nil || !scrubbed {
		t.Fatalf("retired endpoint history = %t, %v", scrubbed, err)
	}
}

func TestPostgresPrivateLAExpiredClaimIsNeverRequeued(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")
	start := privateLARequest(tenant, "pending", model.LiveActivityActionStart)
	start.UserUID, start.ActivityType = device.UID, "match"
	dispatch := privateLADispatch(t, store, start, 1)
	getPending := func(want int) {
		t.Helper()
		pending, err := store.GetPendingPrivateLADispatches(ctx, 10)
		if err != nil || len(pending) != want || want == 1 && pending[0].DispatchID != dispatch.ID {
			t.Fatalf("pending = %+v, want %d, error %v", pending, want, err)
		}
	}
	getPending(1)
	receipt := privateLAClaims(t, store, dispatch)[token]
	if _, err := store.ClaimPrivateLAAttempt(ctx, tenant, dispatch.ID, receipt.ID, receipt.ClaimID); err != nil {
		t.Fatalf("lost acknowledgement retry = %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE delivery_receipts SET la_claimed_at = now() - INTERVAL '6 minutes' WHERE tenant_id = $1 AND id = $2`, tenant, receipt.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ExpirePrivateLAClaims(ctx, 10); err != nil {
		t.Fatal(err)
	}
	getPending(0)
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	var status model.DeliveryStatus
	err := store.db.QueryRowContext(ctx, `
		SELECT status FROM delivery_receipts WHERE tenant_id = $1 AND id = $2`, tenant, receipt.ID).Scan(&status)
	if err != nil || status != model.DeliveryStatusUnknown {
		t.Fatalf("expired and late success = %v, %v", status, err)
	}
	dispatch, err = store.GetPrivateLADispatch(ctx, tenant, start.ActivityID, dispatch.ID)
	if err != nil || dispatch.Status != "COMPLETED" || dispatch.FailureCount != 1 || dispatch.UnknownCount != 1 || dispatch.SuccessCount != 0 {
		t.Fatalf("expired dispatch = %+v, %v", dispatch, err)
	}
}

func TestPostgresPrivateLAWaitingForStartBinding(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")

	start := privateLARequest(tenant, "first", model.LiveActivityActionStart)
	start.UserUID, start.ActivityType = device.UID, "match"
	d := privateLADispatch(t, store, start, 1)
	update := privateLARequest(tenant, start.ActivityID, model.LiveActivityActionUpdate)
	if _, _, err := store.CreatePrivateLADispatch(ctx, update); !errors.Is(err, Errors.Conflict) {
		t.Fatalf("update waiting for start = %v", err)
	}
	first := privateLAClaims(t, store, d)[token]
	attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, d.ID, first.ID, first.ClaimID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPrivateLAOutcome(ctx, first); err != nil {
		t.Fatal(err)
	}
	binding := PrivateLAUpdateBinding{TenantID: tenant, DeviceID: device.ID, OwnershipVersion: device.OwnershipVersion,
		ActivityID: start.ActivityID, InstanceID: attempt.InstanceID, RegistrationID: token, LocalActivityID: "fcm-local"}
	if bound, err := store.BindPrivateLAUpdate(ctx, binding); err != nil || bound.BindingVersion != 1 || bound.RegistrationID != token {
		t.Fatalf("binding FCM local ID after provider success = %+v, %v", bound, err)
	}

	privateLADispatch(t, store, update, 1)

	privateLADispatch(t, store, privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd), 1)

	start.ActivityID, start.OperationID = "second", uuid.New()
	d = privateLADispatch(t, store, start, 1)
	second := privateLAClaims(t, store, d)[token]
	end := privateLADispatch(t, store, privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd), 0)
	if end.Status != "COMPLETED" {
		t.Fatalf("end with pending start = %+v", end)
	}
	if err := store.ApplyPrivateLAOutcome(ctx, second); err != nil {
		t.Fatal(err)
	}
	var endedWithoutBinding bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT i.state = 'ended' AND i.update_token_id IS NULL
		FROM live_activity_token_activities i JOIN delivery_receipts r ON r.tenant_id = i.tenant_id AND r.la_instance_id = i.instance_id
		WHERE r.tenant_id = $1 AND r.id = $2`, tenant, second.ID).Scan(&endedWithoutBinding); err != nil || !endedWithoutBinding {
		t.Fatalf("late start outcome after end = %t, %v", endedWithoutBinding, err)
	}
}

func TestPostgresPrivateLASettlementAcrossExpiry(t *testing.T) {
	for _, action := range []model.LiveActivityAction{model.LiveActivityActionStart, model.LiveActivityActionEnd} {
		t.Run(string(action), func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			device := privateLADevice(t, store, tenant, nil)
			route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
			token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")
			start := privateLARequest(tenant, "match", model.LiveActivityActionStart)
			start.UserUID, start.ActivityType = device.UID, "match"
			dispatch := privateLADispatch(t, store, start, 1)
			receipt := privateLAClaims(t, store, dispatch)[token]
			if action == model.LiveActivityActionEnd {
				if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
					t.Fatal(err)
				}
				dispatch = privateLADispatch(t, store, privateLARequest(tenant, start.ActivityID, action), 1)
				receipt = privateLAClaims(t, store, dispatch)[token]
			}
			receipt.Status = model.DeliveryStatusFailed

			guard, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = guard.Rollback() }()
			var pid int
			if err := guard.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM live_activity_jobs
				WHERE tenant_id = $1 AND activity_id = $2 FOR UPDATE`, tenant, start.ActivityID).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			settled := make(chan error, 1)
			go func() { settled <- store.ApplyPrivateLAOutcome(ctx, receipt) }()
			waitForPrivateLALock(t, ctx, store.db, pid)
			var expiry time.Time
			if err := guard.QueryRowContext(ctx, `UPDATE live_activity_jobs SET expires_at = statement_timestamp()
				WHERE tenant_id = $1 AND activity_id = $2 RETURNING expires_at`, tenant, start.ActivityID).Scan(&expiry); err != nil {
				t.Fatal(err)
			}
			if err := guard.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-settled; err != nil {
				t.Fatal(err)
			}
			job, err := store.GetPrivateLAJob(ctx, tenant, start.ActivityID)
			if err != nil || job.Status != model.LiveActivityJobStatusClosed || job.ClosedAt == nil || !job.ClosedAt.Equal(expiry) {
				t.Fatalf("settled job %+v, expiry %v, error %v", job, expiry, err)
			}
			done, err := store.GetPrivateLADispatch(ctx, tenant, start.ActivityID, dispatch.ID)
			if err != nil || done.CompletedAt == nil || done.CompletedAt.Before(expiry) {
				t.Fatalf("settled dispatch %+v, expiry %v, error %v", done, expiry, err)
			}
		})
	}
}

func TestPostgresPrivateLAExpiredJobPreventsDeliveryAndBinding(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")

	start := privateLARequest(tenant, "activity", model.LiveActivityActionStart)
	start.UserUID, start.ActivityType = device.UID, "match"
	d := privateLADispatch(t, store, start, 1)
	receipt := privateLAClaims(t, store, d)[token]
	attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, d.ID, receipt.ID, receipt.ClaimID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		UPDATE live_activity_jobs SET expires_at = now() - INTERVAL '1 minute' WHERE tenant_id = $1 AND activity_id = $2`,
		tenant, start.ActivityID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckPrivateLAAttempt(ctx, tenant, d.ID, receipt.ID, receipt.ClaimID); !errors.Is(err, ErrPrivateLAAttemptStale) {
		t.Fatalf("admission after expiration = %v", err)
	}
	expired, err := store.GetPrivateLAJob(ctx, tenant, start.ActivityID)
	if err != nil || expired.Status != model.LiveActivityJobStatusClosed || expired.ClosedAt == nil || !expired.ClosedAt.Equal(*expired.ExpiresAt) {
		t.Fatalf("expired activity %+v, %v", expired, err)
	}
	for _, action := range []model.LiveActivityAction{model.LiveActivityActionUpdate, model.LiveActivityActionEnd} {
		if _, _, err := store.CreatePrivateLADispatch(ctx, privateLARequest(tenant, start.ActivityID, action)); !errors.Is(err, Errors.NotFound) {
			t.Fatalf("%s after expiration = %v", action, err)
		}
	}
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	binding := PrivateLAUpdateBinding{TenantID: tenant, DeviceID: device.ID, OwnershipVersion: device.OwnershipVersion,
		ActivityID: start.ActivityID, InstanceID: attempt.InstanceID, RegistrationID: token, LocalActivityID: "local"}
	if _, err := store.BindPrivateLAUpdate(ctx, binding); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("binding after expiration = %v", err)
	}
	var noBinding bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT update_token_id IS NULL FROM live_activity_token_activities WHERE tenant_id = $1 AND instance_id = $2`,
		tenant, attempt.InstanceID).Scan(&noBinding); err != nil || !noBinding {
		t.Fatalf("late start outcome after expiration = %t, %v", noBinding, err)
	}
	replacement := start
	replacement.ActivityID, replacement.OperationID = "replacement", uuid.New()
	privateLADispatch(t, store, replacement, 1)
	previous, err := store.GetPrivateLAJob(ctx, tenant, start.ActivityID)
	if err != nil || previous.ClosedAt == nil || !previous.ClosedAt.Equal(*expired.ClosedAt) {
		t.Fatalf("historical closedAt changed after replacement: %+v, %v", previous, err)
	}
}

func TestPostgresPrivateLATopicStartConcurrentUserDeletion(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")
	if _, err := store.CreateTenantTopic(ctx, tenant, "topic", "Topic"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, "topic", TopicMembershipLaneAll, true); err != nil {
		t.Fatal(err)
	}
	direct := privateLARequest(tenant, "direct", model.LiveActivityActionStart)
	direct.UserUID, direct.ActivityType = device.UID, "other"
	dispatch := privateLADispatch(t, store, direct, 0)
	guard, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Rollback() }()
	var guardPID int
	if err := guard.QueryRowContext(ctx, `
		SELECT pg_backend_pid() FROM live_activity_jobs WHERE id = $1 FOR UPDATE`, dispatch.LiveActivityJobID).Scan(&guardPID); err != nil {
		t.Fatal(err)
	}
	deleted := make(chan error, 1)
	go func() { deleted <- store.DeleteTenantUser(ctx, tenant, device.UID) }()
	waitForPrivateLALock(t, ctx, store.db, guardPID)

	topic := privateLARequest(tenant, "topic-run", model.LiveActivityActionStart)
	topic.TopicID, topic.ActivityType = "topic", "match"
	_, started, err := store.CreatePrivateLADispatch(ctx, topic)
	if err != nil || started.TotalCount != 1 {
		t.Fatalf("topic start while deletion holds the user lock = %+v, %v", started, err)
	}
	if err := guard.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	var state string
	if err := store.db.QueryRowContext(ctx, `
		SELECT state FROM live_activity_token_activities WHERE tenant_id = $1 AND job_id = $2`,
		tenant, started.LiveActivityJobID).Scan(&state); err != nil || state != "detached" {
		t.Fatalf("topic participation after deletion = %q, %v", state, err)
	}
}

func waitForPrivateLALock(t *testing.T, ctx context.Context, db *sql.DB, blocker int) int {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for {
		var waiter int
		err := db.QueryRowContext(ctx, `SELECT COALESCE(max(pid), 0) FROM pg_stat_activity
			WHERE $1 = ANY(pg_blocking_pids(pid))`, blocker).Scan(&waiter)
		if err != nil {
			t.Fatal(err)
		}
		if waiter != 0 {
			return waiter
		}
		select {
		case <-deadline:
			t.Fatalf("no database session waited for %d", blocker)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestPostgresPrivateLATopicDeleteDuringBinding(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "device", "match")
	if _, err := store.CreateTenantTopic(ctx, tenant, "topic", "Topic"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, "topic", TopicMembershipLaneAll, true); err != nil {
		t.Fatal(err)
	}
	start := privateLARequest(tenant, "topic-run", model.LiveActivityActionStart)
	start.TopicID, start.ActivityType = "topic", "match"
	dispatch := privateLADispatch(t, store, start, 1)
	receipt := privateLAClaims(t, store, dispatch)[token]
	attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, dispatch.ID, receipt.ID, receipt.ClaimID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	guard, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guard.Rollback() }()
	var guardPID int
	if err := guard.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM tenant_devices
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenant, device.ID).Scan(&guardPID); err != nil {
		t.Fatal(err)
	}
	bound, deleted := make(chan error, 1), make(chan error, 1)
	binding := PrivateLAUpdateBinding{TenantID: tenant, DeviceID: device.ID, OwnershipVersion: device.OwnershipVersion,
		ActivityID: start.ActivityID, InstanceID: attempt.InstanceID, RegistrationID: token, LocalActivityID: "local"}
	go func() {
		_, err := store.BindPrivateLAUpdate(ctx, binding)
		bound <- err
	}()
	binder := waitForPrivateLALock(t, ctx, store.db, guardPID)
	go func() { deleted <- store.DeleteTenantTopic(ctx, tenant, "topic") }()
	waitForPrivateLALock(t, ctx, store.db, binder)
	if err := guard.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-bound; err != nil {
		t.Fatal(err)
	}
	var blocker *TopicActivityConflict
	if err := <-deleted; !errors.As(err, &blocker) || blocker.ActivityID != start.ActivityID {
		t.Fatalf("delete during binding: %+v, %v", blocker, err)
	}
	endGate, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = endGate.Rollback() }()
	if _, err := endGate.ExecContext(ctx, `LOCK TABLE live_activity_dispatches IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	if err := endGate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&guardPID); err != nil {
		t.Fatal(err)
	}
	var end *LiveActivityDispatch
	accepted := make(chan error, 1)
	go func() {
		var err error
		_, end, err = store.CreatePrivateLADispatch(ctx, privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd))
		accepted <- err
	}()
	ending := waitForPrivateLALock(t, ctx, store.db, guardPID)
	go func() { deleted <- store.DeleteTenantTopic(ctx, tenant, "topic") }()
	waitForPrivateLALock(t, ctx, store.db, ending)
	if err := endGate.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-accepted; err != nil || end.TotalCount != 1 {
		t.Fatalf("end dispatch %+v, %v", end, err)
	}
	if err := <-deleted; !errors.As(err, &blocker) || blocker.EndDispatchID != end.ID {
		t.Fatalf("delete overlapping end %s: %+v, %v", end.ID, blocker, err)
	}
	for _, outcome := range privateLAClaims(t, store, end) {
		if err := store.ApplyPrivateLAOutcome(ctx, outcome); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteTenantTopic(ctx, tenant, "topic"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetTenantTopic(ctx, tenant, "topic"); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("deleted topic still exists: %v", err)
	}
	if _, err := store.BindPrivateLAUpdate(ctx, binding); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("closed topic accepted a late binding: %v", err)
	}
}

func TestPostgresPrivateLARevokedStartCannotKeepUpdateWaiting(t *testing.T) {
	for _, platform := range []model.Platform{model.APNS, model.FCM} {
		t.Run(string(platform), func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			device := privateLADevice(t, store, tenant, nil)
			route := pushRegistrationTestProvider(t, store, tenant, platform, "production", "project")
			role := "start"
			if platform == model.FCM {
				role = "update"
			}
			token := privateLAToken(t, store, tenant, device.ID, route, platform, role, "aabb", "match")
			start := privateLARequest(tenant, "match", model.LiveActivityActionStart)
			start.UserUID, start.ActivityType = device.UID, "match"
			start.Options = []byte(`{"alert":{"title":"Match"},"attributesType":"MatchAttributes","attributes":{}}`)
			d := privateLADispatch(t, store, start, 1)
			receipt := privateLAClaims(t, store, d)[token]
			if platform == model.FCM {
				receipt.Status = model.DeliveryStatusUnknown
			}
			if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
				t.Fatal(err)
			}
			update := privateLARequest(tenant, start.ActivityID, model.LiveActivityActionUpdate)
			if _, _, err := store.CreatePrivateLADispatch(ctx, update); !errors.Is(err, Errors.Conflict) {
				t.Fatalf("update waiting for a possible binding = %v", err)
			}
			_, err := store.UpdateLiveActivitySetting(ctx, tenant, device.ID, "match", TenantLiveActivitySettingChange{
				OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion, ExpectedBindingVersion: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := privateLADispatch(t, store, update, 0); got.Status != "COMPLETED" {
				t.Fatalf("update after revoking pending start consent = %s", got.Status)
			}
		})
	}
}

func TestPostgresPrivateLAStartConflictsWithActiveTarget(t *testing.T) {
	for _, target := range []string{"direct", "topic"} {
		t.Run(target, func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			device := privateLADevice(t, store, tenant, nil)
			route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
			token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")
			first := privateLARequest(tenant, "first", model.LiveActivityActionStart)
			first.ActivityType = "match"
			if target == "direct" {
				first.UserUID = device.UID
			} else {
				first.TopicID = "matches"
				if _, err := store.CreateTenantTopic(ctx, tenant, first.TopicID, "Matches"); err != nil {
					t.Fatal(err)
				}
				if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, first.TopicID, TopicMembershipLaneAll, true); err != nil {
					t.Fatal(err)
				}
			}
			second := first
			second.ActivityID, second.OperationID = "second", uuid.New()

			type startResult struct {
				req      PrivateLADispatchRequest
				job      *LiveActivityJob
				dispatch *LiveActivityDispatch
				err      error
			}
			results := make(chan startResult, 2)
			ready := make(chan struct{})
			for _, req := range []PrivateLADispatchRequest{first, second} {
				go func() {
					<-ready
					job, dispatch, err := store.CreatePrivateLADispatch(ctx, req)
					results <- startResult{req, job, dispatch, err}
				}()
			}
			close(ready)
			winner, loser := <-results, <-results
			if winner.err != nil {
				winner, loser = loser, winner
			}
			if winner.err != nil || winner.dispatch.TotalCount != 1 || !errors.Is(loser.err, Errors.Conflict) ||
				loser.job != nil || loser.dispatch != nil {
				t.Fatalf("concurrent starts returned %v and %v, with dispatches %+v and %+v",
					winner.err, loser.err, winner.dispatch, loser.dispatch)
			}
			receipt := privateLAClaims(t, store, winner.dispatch)[token]
			startAttempt, err := store.CheckPrivateLAAttempt(ctx, tenant, winner.dispatch.ID, receipt.ID, receipt.ClaimID)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
				t.Fatal(err)
			}

			if _, err := store.db.ExecContext(ctx, `
				UPDATE device_live_activity_settings SET auto_start_enabled = false, selected_start_registration_id = NULL
				WHERE tenant_id = $1 AND device_id = $2 AND activity_type = $3`, tenant, device.ID, first.ActivityType); err != nil {
				t.Fatal(err)
			}
			if job, dispatch, err := store.CreatePrivateLADispatch(ctx, loser.req); !errors.Is(err, Errors.Conflict) ||
				job != nil || dispatch != nil {
				t.Fatalf("second start with zero eligible recipients = %+v, %+v, %v", job, dispatch, err)
			}
			job, replay, err := store.CreatePrivateLADispatch(ctx, winner.req)
			if err != nil || job.ID != winner.job.ID || job.Status != model.LiveActivityJobStatusActive ||
				job.ClosedAt != nil || replay.ID != winner.dispatch.ID {
				t.Fatalf("original start replay = %+v, %+v, %v", job, replay, err)
			}
			if _, err := store.GetPrivateLAJob(ctx, tenant, loser.req.ActivityID); !errors.Is(err, Errors.NotFound) {
				t.Fatalf("rejected start persisted a job: %v", err)
			}
			update := privateLADispatch(t, store, privateLARequest(tenant, winner.req.ActivityID, model.LiveActivityActionUpdate), 1)
			updateReceipt := privateLAClaims(t, store, update)[token]
			attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, update.ID, updateReceipt.ID, updateReceipt.ClaimID)
			if err != nil || attempt.InstanceID != startAttempt.InstanceID {
				t.Fatalf("update after conflicting start = %+v, %v", attempt, err)
			}

			otherType := first
			otherType.ActivityID, otherType.OperationID, otherType.ActivityType = "independent", uuid.New(), "other-type"
			privateLADispatch(t, store, otherType, 0)
			if _, err := store.db.ExecContext(ctx, `
				UPDATE live_activity_jobs SET expires_at = now() - INTERVAL '1 minute'
				WHERE tenant_id = $1 AND id = $2`, tenant, job.ID); err != nil {
				t.Fatal(err)
			}
			privateLADispatch(t, store, loser.req, 0)
		})
	}
}

func TestPostgresPrivateLAReplacementPreservesAcceptedEnd(t *testing.T) {
	for _, target := range []string{"direct", "topic"} {
		t.Run(target, func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			device := privateLADevice(t, store, tenant, nil)
			route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
			token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")

			start := privateLARequest(tenant, "first", model.LiveActivityActionStart)
			start.ActivityType = "match"
			if target == "direct" {
				start.UserUID = device.UID
			} else {
				start.TopicID = "matches"
				if _, err := store.CreateTenantTopic(ctx, tenant, start.TopicID, "Matches"); err != nil {
					t.Fatal(err)
				}
				if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, start.TopicID, TopicMembershipLaneAll, true); err != nil {
					t.Fatal(err)
				}
			}
			first := privateLADispatch(t, store, start, 1)
			firstReceipt := privateLAClaims(t, store, first)[token]
			instance, err := store.CheckPrivateLAAttempt(ctx, tenant, first.ID, firstReceipt.ID, firstReceipt.ClaimID)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.ApplyPrivateLAOutcome(ctx, firstReceipt); err != nil {
				t.Fatal(err)
			}
			end := privateLADispatch(t, store, privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd), 1)

			guard, err := store.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = guard.Rollback() }()
			var locked int
			if err := guard.QueryRowContext(ctx, `
				SELECT 1 FROM live_activity_jobs WHERE tenant_id = $1 AND id = $2 AND ending_at IS NOT NULL FOR UPDATE`,
				tenant, first.LiveActivityJobID).Scan(&locked); err != nil {
				t.Fatal(err)
			}

			replacement := start
			replacement.ActivityID, replacement.OperationID = "replacement", uuid.New()
			startCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			newJob, newDispatch, err := store.CreatePrivateLADispatch(startCtx, replacement)
			cancel()
			if err != nil || newDispatch.TotalCount != 1 || newJob.Status != model.LiveActivityJobStatusActive {
				t.Fatalf("replacement during an accepted end = %+v, %+v, %v", newJob, newDispatch, err)
			}
			if err := guard.Rollback(); err != nil {
				t.Fatal(err)
			}

			endReceipt := privateLAClaims(t, store, end)[token]
			attempt, err := store.CheckPrivateLAAttempt(ctx, tenant, end.ID, endReceipt.ID, endReceipt.ClaimID)
			if err != nil || attempt.InstanceID != instance.InstanceID || attempt.Job.Action != model.LiveActivityActionEnd {
				t.Fatalf("accepted end after replacement = %+v, %v", attempt, err)
			}
			if err := store.ApplyPrivateLAOutcome(ctx, endReceipt); err != nil {
				t.Fatal(err)
			}
			oldJob, err := store.GetPrivateLAJob(ctx, tenant, start.ActivityID)
			if err != nil || oldJob.Status != model.LiveActivityJobStatusClosed {
				t.Fatalf("old activity after ending = %+v, %v", oldJob, err)
			}
			newReceipt := privateLAClaims(t, store, newDispatch)[token]
			attempt, err = store.CheckPrivateLAAttempt(ctx, tenant, newDispatch.ID, newReceipt.ID, newReceipt.ClaimID)
			if err != nil || attempt.InstanceID == instance.InstanceID || attempt.Job.Action != model.LiveActivityActionStart {
				t.Fatalf("replacement start after old end completes = %+v, %v", attempt, err)
			}
		})
	}
}

func TestPostgresPrivateLAStartLifetimeAndAvailability(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		platforms              []model.Platform
		outcome                model.DeliveryStatus
		wantActive, wantCapped bool
	}{
		{"APNs failed", []model.Platform{model.APNS}, model.DeliveryStatusFailed, false, true},
		{"APNs ambiguous", []model.Platform{model.APNS}, model.DeliveryStatusUnknown, true, true},
		{"FCM skipped", []model.Platform{model.FCM}, model.DeliveryStatusSkipped, false, false},
		{"FCM accepted", []model.Platform{model.FCM}, model.DeliveryStatusSuccess, true, false},
		{"mixed accepted", []model.Platform{model.APNS, model.FCM}, model.DeliveryStatusSuccess, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			owner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "owner"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			firstDevice := privateLADevice(t, store, tenant, &owner.UID)
			start := privateLARequest(tenant, "order", model.LiveActivityActionStart)
			expiry := time.Now().UTC().Truncate(time.Second).Add(72 * time.Hour)
			start.UserUID, start.ActivityType, start.ExpiresAt = firstDevice.UID, "Order", &expiry
			start.Options = []byte(`{"alert":{"title":"Order"},"attributesType":"OrderAttributes","attributes":{}}`)
			for n, platform := range tc.platforms {
				device := firstDevice
				if n != 0 {
					device = privateLADevice(t, store, tenant, &firstDevice.UID)
				}
				role := "start"
				if platform == model.FCM {
					role = "update"
				}
				route := pushRegistrationTestProvider(t, store, tenant, platform, "production", "order-project")
				privateLAToken(t, store, tenant, device.ID, route, platform, role, "aabb", "Order")
			}
			job, dispatch, err := store.CreatePrivateLADispatch(ctx, start)
			if err != nil {
				t.Fatal(err)
			}
			wantExpiry := expiry
			if tc.wantCapped {
				wantExpiry = job.CreatedAt.Add(8 * time.Hour)
			}
			if !job.ExpiresAt.Equal(wantExpiry) {
				t.Fatalf("expiry %v, want %v", job.ExpiresAt, wantExpiry)
			}
			for _, receipt := range privateLAClaims(t, store, dispatch) {
				receipt.Status = tc.outcome
				if tc.outcome == model.DeliveryStatusFailed {
					receipt.StatusReason, receipt.InvalidateRegistration = model.TenantPushReasonInvalidRegistration, true
				}
				if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
					t.Fatal(err)
				}
			}
			job, err = store.GetPrivateLAJob(ctx, tenant, start.ActivityID)
			if err != nil || (job.Status == model.LiveActivityJobStatusActive) != tc.wantActive {
				t.Fatalf("settled job %+v, %v", job, err)
			}
			setting, err := store.GetLiveActivitySetting(ctx, tenant, firstDevice.ID, "Order")
			if err != nil || !setting.AutoStartEnabled || setting.AutoStartAvailable != (tc.outcome != model.DeliveryStatusFailed) {
				t.Fatalf("effective preference %+v, %v", setting, err)
			}
			start.ActivityID, start.OperationID = "replacement", uuid.New()
			_, _, err = store.CreatePrivateLADispatch(ctx, start)
			if tc.wantActive && !errors.Is(err, Errors.Conflict) || !tc.wantActive && err != nil {
				t.Fatalf("replacement after %s: %v", tc.outcome, err)
			}
		})
	}
}

func TestPostgresPrivateLALifecycleMigration(t *testing.T) {
	migration, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	if err := migration.Migrate(41); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	var tenantID uuid.UUID
	if err := store.BootstrapTenant(ctx, "lifecycle upgrade", func(tenant Tenant, _ string) error { tenantID = tenant.ID; return nil }); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenantID, model.APNS, "sandbox", "com.example.upgrade")
	prepare := func(activity, token string, status model.DeliveryStatus, unknown int) (string, time.Time) {
		t.Helper()
		device := privateLADevice(t, store, tenantID, nil)
		tokenID := privateLAToken(t, store, tenantID, device.ID, route, model.APNS, "start", token, "match")
		req := privateLARequest(tenantID, activity, model.LiveActivityActionStart)
		req.UserUID, req.ActivityType = device.UID, "match"
		req.Options = []byte(`{"alert":{"title":"Match"},"attributesType":"MatchAttributes","attributes":{}}`)
		d := privateLADispatch(t, store, req, 1)
		var completedAt time.Time
		if err := db.QueryRowContext(ctx, `
            WITH expired AS (
                UPDATE live_activity_jobs SET expires_at = created_at + INTERVAL '30 days'
                WHERE tenant_id=$1 AND activity_id=$2
            ), settled AS (
                UPDATE delivery_receipts SET status=$4, dispatched_at=now(), claim_id=gen_random_uuid(), la_attempt_count=1, la_claimed_at=now(), la_admitted_at=now() WHERE tenant_id=$1 AND la_dispatch_id=$3
            )
            UPDATE live_activity_dispatches SET status='COMPLETED',failure_count=1,unknown_count=$5,completed_at=now()
            WHERE tenant_id=$1 AND id=$3 RETURNING completed_at`, tenantID, activity, d.ID, status, unknown).Scan(&completedAt); err != nil {
			t.Fatal(err)
		}
		return tokenID, completedAt
	}
	rejected, completedAt := prepare("rejected", "aabb", model.DeliveryStatusFailed, 0)
	prepare("expired", "eeff", model.DeliveryStatusFailed, 0)
	if _, err := db.ExecContext(ctx, `UPDATE live_activity_jobs SET created_at = created_at - INTERVAL '1 day'
		WHERE tenant_id = $1 AND activity_id = 'expired'`, tenantID); err != nil {
		t.Fatal(err)
	}
	prepare("ambiguous", "ccdd", model.DeliveryStatusUnknown, 1)
	if _, err := db.ExecContext(ctx, `UPDATE live_activity_tokens SET supports_broadcast_channels=true WHERE id=$1`, rejected); err != nil {
		t.Fatal(err)
	}
	if err := migration.Up(); err != nil {
		t.Fatal(err)
	}
	failed, err := store.GetPrivateLAJob(ctx, tenantID, "rejected")
	if err != nil || failed.Status != model.LiveActivityJobStatusFailed || failed.ClosedAt == nil || !failed.ClosedAt.Equal(completedAt) {
		t.Fatalf("migrated rejection %+v, %v", failed, err)
	}
	expired, err := store.GetPrivateLAJob(ctx, tenantID, "expired")
	if err != nil || expired.Status != model.LiveActivityJobStatusClosed || expired.ClosedAt == nil ||
		!expired.ClosedAt.Equal(expired.CreatedAt.Add(8*time.Hour)) || !expired.ClosedAt.Equal(*expired.ExpiresAt) {
		t.Fatalf("migrated expiry %+v, %v", expired, err)
	}
	uncertain, err := store.GetPrivateLAJob(ctx, tenantID, "ambiguous")
	if err != nil || uncertain.Status != model.LiveActivityJobStatusActive || !uncertain.ExpiresAt.Equal(uncertain.CreatedAt.Add(8*time.Hour)) {
		t.Fatalf("migrated ambiguous start %+v, %v", uncertain, err)
	}
	var compatible bool
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(supports_update_token,supports_broadcast_channels) FROM live_activity_tokens WHERE id=$1`, rejected).Scan(&compatible); err != nil || !compatible {
		t.Fatalf("migrated broadcast capability %t, %v", compatible, err)
	}
	if err := migration.Steps(-1); err != nil {
		t.Fatalf("rollback with legacy capabilities: %v", err)
	}
	if err := migration.Up(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE live_activity_tokens SET supports_update_token=false WHERE id=$1`, rejected); err != nil {
		t.Fatal(err)
	}
	if err := migration.Steps(-1); err == nil {
		t.Fatal("discarded an explicit update-token capability")
	}
}
