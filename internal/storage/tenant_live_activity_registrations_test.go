package storage

import (
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPostgresTenantLiveActivityRegistrationMigration(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	if err := m.Migrate(33); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id) VALUES ('old-owner'), ('legacy-refreshed');
		INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at)
		VALUES ('legacy-token', 'old-owner', 'fcm', 'update', 'shared-fixture', '2026-01-01Z', '2026-01-02Z');
		INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
		VALUES ('legacy-activity', 'legacy-token', '2026-01-02Z', '2026-01-03Z');
	`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(34); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("legacy-only rollback: %v", err)
	}
	if err := m.Migrate(34); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'fixture')`, tenant); err != nil {
		t.Fatal(err)
	}
	provider := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "fixture-project")
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	other := enrollPushRegistrationTestDevice(t, store, tenant)
	change := TenantLiveActivityRegistrationChange{
		TenantPushRegistrationChange: TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: provider, Token: "shared-fixture"},
		ExpectedOwnershipVersion:     device.OwnershipVersion,
		Role:                         model.LiveActivityTokenTypeUpdate,
	}

	results := make(chan error, 2)
	for _, id := range []uuid.UUID{device.ID, other.ID} {
		go func() {
			_, err := store.UpdateLiveActivityRegistration(ctx, tenant, id, change)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if !errors.Is(first, ErrLiveActivityRegistrationConflict) || second != nil {
		t.Fatalf("same endpoint registered concurrently: %v, %v", first, second)
	}

	legacy, err := store.UpsertLiveActivityToken(ctx, &LiveActivityToken{
		ID: "legacy-retry", UserID: "legacy-refreshed", Platform: model.FCM,
		TokenType: model.LiveActivityTokenTypeUpdate, Token: "shared-fixture",
	})
	if err != nil || legacy.ID != "legacy-token" || legacy.UserID != "legacy-refreshed" {
		t.Fatalf("legacy upsert did not select the original row: %+v, %v", legacy, err)
	}
	var preserved bool
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM live_activity_tokens WHERE tenant_id = $1 AND token = 'shared-fixture') = 1
		AND EXISTS (SELECT 1 FROM live_activity_token_activities WHERE token_id = 'legacy-token'
		    AND activity_id = 'legacy-activity' AND created_at = '2026-01-02Z' AND last_seen_at = '2026-01-03Z')
	`, tenant).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("registrations and historical association preserved: %t, %v", preserved, err)
	}
	apns := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.fixture")
	apnsChange := TenantLiveActivityRegistrationChange{
		TenantPushRegistrationChange: TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: apns, Token: "AABB"},
		ExpectedOwnershipVersion:     device.OwnershipVersion,
		Role:                         model.LiveActivityTokenTypeStart,
		SupportsBroadcastChannels:    true,
	}
	start, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, apnsChange)
	if err != nil || !start.SupportsBroadcastChannels || start.Role != model.LiveActivityTokenTypeStart {
		t.Fatalf("APNs start registration: %+v, %v", start, err)
	}
	apnsChange.Token = "aabb"
	if replay, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, apnsChange); err != nil || replay != start {
		t.Fatalf("normalized APNs endpoint did not replay: %+v, %v", replay, err)
	}
	apnsChange.OperationID, apnsChange.Role, apnsChange.SupportsBroadcastChannels = uuid.New(), model.LiveActivityTokenTypeUpdate, false
	if _, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, apnsChange); !errors.Is(err, ErrInvalidTenantResource) {
		t.Fatalf("registered an APNs per-activity endpoint without an instance: %v", err)
	}

	updateID, updateOperation := uuid.New(), uuid.New()
	digest := sha256.Sum256([]byte("aabb"))
	if _, err := db.ExecContext(ctx, `
		WITH operation AS (
			INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
			VALUES ($1, $2, $3, $6) RETURNING tenant_id, device_id, operation_id
		)
		INSERT INTO live_activity_tokens (id, tenant_id, device_id, provider_config_id, platform, token_type,
		    token, token_fingerprint, registration_version, registration_operation_id, created_at, last_seen_at)
		SELECT $4, tenant_id, device_id, $5, 'apns', 'update', 'aabb', $6, 1, operation_id, now(), now()
		FROM operation
	`, tenant, device.ID, updateOperation, updateID.String(), apns, digest[:]); err != nil {
		t.Fatal(err)
	}
	disableUpdate, rotateUpdate := uuid.New(), uuid.New()
	for _, change := range []TenantLiveActivityRegistrationChange{
		{
			TenantPushRegistrationChange: TenantPushRegistrationChange{
				OperationID: disableUpdate, ExpectedRegistrationID: &updateID, ExpectedRegistrationVersion: 1,
			},
			ExpectedOwnershipVersion: device.OwnershipVersion, Disable: true,
		},
		{
			TenantPushRegistrationChange: TenantPushRegistrationChange{
				OperationID: rotateUpdate, ExpectedRegistrationID: &updateID, ExpectedRegistrationVersion: 1,
				ProviderConfigID: apns, Token: "bbcc",
			},
			ExpectedOwnershipVersion: device.OwnershipVersion, Role: model.LiveActivityTokenTypeStart,
		},
	} {
		if _, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, change); !errors.Is(err, ErrInvalidTenantResource) {
			t.Fatalf("generic registration wrote to an APNs per-activity endpoint: %v", err)
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM live_activity_tokens WHERE tenant_id = $1 AND device_id = $2
		    AND platform = 'apns' AND token_type = 'update') = 1
		AND EXISTS (SELECT 1 FROM live_activity_tokens WHERE id = $3 AND registration_version = 1 AND token = 'aabb'
		    AND invalidated_at IS NULL AND superseded_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM tenant_push_registration_operations WHERE tenant_id = $1 AND device_id = $2
		    AND operation_id IN ($4, $5, $6))
	`, tenant, device.ID, updateID.String(), apnsChange.OperationID, disableUpdate, rotateUpdate).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("rejected mutations changed APNs per-activity registration state: %t, %v", preserved, err)
	}
	setting := TenantLiveActivitySettingChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		AutoStartEnabled: true, SelectedStartRegistrationID: &updateID,
	}
	if _, err := store.UpdateLiveActivitySetting(ctx, tenant, device.ID, "Event", setting); !errors.Is(err, ErrInvalidTenantResource) {
		t.Fatalf("APNs update registration selected for starts: %v", err)
	}
	setting.SelectedStartRegistrationID = &start.ID
	if _, err := store.UpdateLiveActivitySetting(ctx, tenant, device.ID, "Event", setting); err != nil {
		t.Fatalf("APNs start registration selection: %v", err)
	}

	slot := enrollPushRegistrationTestDevice(t, store, tenant)
	otherFCM := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "other-fixture")
	for i, route := range []uuid.UUID{provider, otherFCM} {
		candidate := change
		candidate.ProviderConfigID, candidate.OperationID = route, uuid.New()
		candidate.Token = "slot-token-" + string(rune('a'+i))
		go func() {
			_, err := store.UpdateLiveActivityRegistration(ctx, tenant, slot.ID, candidate)
			results <- err
		}()
	}
	first, second = <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if !errors.Is(first, ErrLiveActivityRegistrationConflict) || second != nil {
		t.Fatalf("competing first writes to one FCM slot: %v, %v", first, second)
	}

	sameToken := apnsChange
	sameToken.OperationID, sameToken.Role, sameToken.SupportsBroadcastChannels = uuid.New(), model.LiveActivityTokenTypeStart, true
	source := TenantPushClaimSource{RegistrationID: start.ID, RegistrationVersion: start.RegistrationVersion, OwnershipVersion: device.OwnershipVersion}
	for _, target := range []uuid.UUID{other.ID, slot.ID} {
		go func() {
			_, err := store.ClaimLiveActivityRegistration(ctx, tenant, target, sameToken, source)
			results <- err
		}()
	}
	first, second = <-results, <-results
	if first == nil {
		first, second = second, first
	}
	if !errors.Is(first, ErrLiveActivityRegistrationConflict) || second != nil {
		t.Fatalf("two competing claims of one APNs start endpoint: %v, %v", first, second)
	}
	if _, err := store.UpdateLiveActivitySetting(ctx, tenant, device.ID, "Event", setting); !errors.Is(err, ErrLiveActivityRegistrationConflict) {
		t.Fatalf("source opt-in replay after claim must be stale: %v", err)
	}
	sourceSetting, err := store.GetLiveActivitySetting(ctx, tenant, device.ID, "Event")
	if err != nil || sourceSetting.AutoStartEnabled || sourceSetting.SelectedStartRegistrationID != nil || sourceSetting.BindingVersion != 2 {
		t.Fatalf("source setting was not cleared: %+v, %v", sourceSetting, err)
	}
	if _, err := store.ClaimLiveActivityRegistration(ctx, tenant, other.ID, apnsChange, TenantPushClaimSource{
		RegistrationID: updateID, RegistrationVersion: 1, OwnershipVersion: device.OwnershipVersion,
	}); !errors.Is(err, ErrInvalidTenantResource) {
		t.Fatalf("claimed an APNs per-activity update endpoint: %v", err)
	}

	firstRoute, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, TenantLiveActivityRegistrationChange{
		TenantPushRegistrationChange: TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: apns, Token: "ccdd"},
		ExpectedOwnershipVersion:     device.OwnershipVersion, Role: model.LiveActivityTokenTypeStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	setting.OperationID, setting.ExpectedBindingVersion, setting.SelectedStartRegistrationID = uuid.New(), 2, &firstRoute.ID
	if _, err := store.UpdateLiveActivitySetting(ctx, tenant, device.ID, "Event", setting); err != nil {
		t.Fatal(err)
	}
	otherAPNs := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.other")
	rerouted, err := store.UpdateLiveActivityRegistration(ctx, tenant, device.ID, TenantLiveActivityRegistrationChange{
		TenantPushRegistrationChange: TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: otherAPNs, Token: "eeff",
			ExpectedRegistrationID: &firstRoute.ID, ExpectedRegistrationVersion: firstRoute.RegistrationVersion,
		},
		ExpectedOwnershipVersion: device.OwnershipVersion, Role: model.LiveActivityTokenTypeStart,
	})
	if err != nil || rerouted.ProviderConfigID != otherAPNs {
		t.Fatalf("cross-route rotation: %+v, %v", rerouted, err)
	}
	afterRotation, err := store.GetLiveActivitySetting(ctx, tenant, device.ID, "Event")
	if err != nil || afterRotation.AutoStartEnabled || afterRotation.SelectedStartRegistrationID != nil || afterRotation.BindingVersion != 4 {
		t.Fatalf("cross-route rotation preserved prior consent: %+v, %v", afterRotation, err)
	}

	if err := m.Migrate(35); err != nil {
		t.Fatalf("migrate to the current deletion schema: %v", err)
	}
	if err := store.DeleteTenantUser(ctx, tenant, device.UID); err != nil {
		t.Fatalf("delete user with LA settings and endpoints: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM live_activity_tokens WHERE tenant_id = $1 AND device_id = $2 AND id IN ($3, $4)
		    AND token = '' AND token_fingerprint IS NULL AND registration_operation_id IS NULL
		    AND invalidated_at IS NOT NULL AND superseded_at IS NOT NULL) = 2
		AND NOT EXISTS (SELECT 1 FROM device_live_activity_settings WHERE tenant_id = $1 AND device_id = $2)
		AND NOT EXISTS (SELECT 1 FROM tenant_push_registration_operations WHERE tenant_id = $1 AND device_id = $2)
	`, tenant, device.ID, start.ID.String(), updateID.String()).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("deleted account's raw tokens and settings erased, historical rows preserved: %t, %v", preserved, err)
	}

	if err := m.Steps(-1); err != nil {
		t.Fatalf("restore registration-only schema: %v", err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("populated rollback must refuse: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM live_activity_tokens WHERE tenant_id = $1)`,
		tenant).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("registration preserved after refused rollback: %t, %v", preserved, err)
	}
}
