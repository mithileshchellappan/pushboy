package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPostgresMappedLiveActivityMigration(t *testing.T) {
	ctx := t.Context()
	migration, db := newTenantMigrationFixture(t)
	if err := migration.Migrate(43); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant, foreignTenant := uuid.New(), uuid.New()
	owner, legacyDevice, nativeDevice := uuid.New(), uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'deleted owner'), ($2, 'active owner')`, tenant, foreignTenant); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	foreignRoute := pushRegistrationTestProvider(t, store, foreignTenant, model.FCM, "production", "test-project")
	if _, err := db.ExecContext(ctx, `
		WITH owners AS (
		    INSERT INTO users (tenant_id, uid, kind, deleted_at)
		    VALUES ($1, $3, 'identified', '2026-01-03Z'), ($2, $3, 'identified', NULL)
		)
		INSERT INTO devices (tenant_id, id, user_uid, origin, retired_at)
		VALUES ($1, $4, $3, 'legacy', '2026-01-02Z'), ($1, $5, $3, 'registered', '2026-01-02Z'),
		       ($2, $4, $3, 'legacy', NULL)
	`, tenant, foreignTenant, owner, legacyDevice, nativeDevice); err != nil {
		t.Fatal(err)
	}
	mapperID := privateLAToken(t, store, foreignTenant, legacyDevice, foreignRoute, model.FCM, "update", "mapped-active-endpoint", "")
	if err := migration.Migrate(36); err != nil {
		t.Fatal(err)
	}
	legacyUUID, nativeID, foreignID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `
		WITH fixture (activity_id, id, tenant_id, device_id, provider_config_id) AS (
		    VALUES ('legacy-text', 'erased-fcm-endpoint', $1::uuid, $2::uuid, $3::uuid),
		           ('legacy-uuid', $4, $1, $2, $3), ('native', $5, $1, $6, $3), ('foreign', $7, $8, $2, $9)
		), history AS (
		    INSERT INTO live_activity_tokens (id, tenant_id, device_id, provider_config_id, platform, token_type,
		        token, registration_version, created_at, last_seen_at, superseded_at, invalidated_at)
		    SELECT id, tenant_id, device_id, provider_config_id, 'fcm', 'update', '', 2, '2026-01-01Z', '2026-01-02Z', '2026-01-03Z', '2026-01-03Z'
		    FROM fixture RETURNING id
		)
		INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
		SELECT activity_id, id, '2026-01-01Z', '2026-01-02Z' FROM fixture JOIN history USING (id)
	`, tenant, legacyDevice, route, legacyUUID, nativeID, nativeDevice, foreignID, foreignTenant, foreignRoute); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		WITH owner AS (INSERT INTO users (id) VALUES ('unmapped-owner'))
		INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at)
		VALUES ('unmapped-token', 'unmapped-owner', 'fcm', 'update', 'unmapped-token', now(), now())
	`); err != nil {
		t.Fatal(err)
	}
	if err := migration.Migrate(37); err != nil {
		t.Fatal(err)
	}
	t.Run("upgrade preserves activity history", func(t *testing.T) {
		cases := []struct {
			activity, oldID string
			rekey           bool
		}{
			{"legacy-text", "erased-fcm-endpoint", true}, {"legacy-uuid", legacyUUID, true},
			{"native", nativeID, false}, {"foreign", foreignID, false},
		}
		for _, tc := range cases {
			var newID string
			var oldKeyExists bool
			err := db.QueryRowContext(ctx, `
				SELECT t.id, EXISTS (SELECT 1 FROM live_activity_tokens WHERE id = $2)
				FROM live_activity_tokens t JOIN live_activity_token_activities a ON a.token_id = t.id
				WHERE a.activity_id = $1 AND a.created_at = '2026-01-01Z' AND a.last_seen_at = '2026-01-02Z'
				  AND t.token = '' AND t.public_registration_id IS NULL AND t.registration_version = 2 AND t.invalidated_at = '2026-01-03Z'
			`, tc.activity, tc.oldID).Scan(&newID, &oldKeyExists)
			if err != nil {
				t.Fatalf("read preserved activity %q: %v", tc.activity, err)
			}
			if _, err := uuid.Parse(newID); err != nil || (newID != tc.oldID) != tc.rekey || oldKeyExists == tc.rekey {
				t.Fatalf("activity %q linked to %q with original key %q present = %t, want rekey = %t", tc.activity, newID, tc.oldID, oldKeyExists, tc.rekey)
			}
		}
		var unmappedPreserved bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM live_activity_tokens WHERE id = 'unmapped-token' AND token = 'unmapped-token' AND tenant_id IS NULL
		)`).Scan(&unmappedPreserved); err != nil || !unmappedPreserved {
			t.Fatalf("unmapped registration preserved = %t, %v", unmappedPreserved, err)
		}
	})

	t.Run("rollback waits for mapper", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		writer, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writer.Rollback() }()
		var writerPID int
		if err := writer.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&writerPID); err != nil {
			t.Fatal(err)
		}
		publicID := uuid.New()
		if _, err := writer.ExecContext(ctx, `UPDATE live_activity_tokens SET public_registration_id = $1 WHERE id = $2`, publicID, mapperID); err != nil {
			t.Fatal(err)
		}
		var rollbackErr error
		rollbackDone := make(chan struct{})
		go func() {
			defer close(rollbackDone)
			rollbackErr = migration.Steps(-1)
		}()
		defer func() {
			_ = writer.Rollback()
			<-rollbackDone
		}()
		waitForPrivateLALock(t, ctx, db, writerPID)
		if err := writer.Commit(); err != nil {
			t.Fatal(err)
		}
		<-rollbackDone
		var migrationErr database.Error
		var pgErr *pq.Error
		if !errors.As(rollbackErr, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
			t.Fatalf("rollback with a committed mapped registration ID: %v", rollbackErr)
		}
		var persisted uuid.UUID
		if err := db.QueryRowContext(ctx, `SELECT public_registration_id FROM live_activity_tokens WHERE id = $1`, mapperID).Scan(&persisted); err != nil || persisted != publicID {
			t.Fatalf("mapped registration ID = %v, want %v: %v", persisted, publicID, err)
		}
	})
}

func TestPostgresMappedLegacyPushDeliveryAndClaim(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "legacy-owner"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{}, &user.UID)
	if err != nil {
		t.Fatal(err)
	}
	other := enrollPushRegistrationTestDevice(t, store, tenant)
	foreignTenant := pushRegistrationTestTenant(t, store)
	foreignRoute := pushRegistrationTestProvider(t, store, foreignTenant, model.FCM, "production", "test-project")
	foreignDevice := enrollPushRegistrationTestDevice(t, store, foreignTenant)
	const token = "mapped-normal-fixture"
	mapToken := func(token, id string) (uuid.UUID, uuid.UUID) {
		t.Helper()
		source, registrationID, operationID := uuid.New(), uuid.New(), uuid.New()
		fingerprint := sha256.Sum256([]byte(token))
		if _, err := store.db.ExecContext(ctx, `
		WITH device AS (
		    INSERT INTO devices (tenant_id, id, user_uid, origin) VALUES ($1, $2, $3, 'legacy')
		    RETURNING tenant_id, id
		), operation AS (
		    INSERT INTO push_registration_operations (tenant_id, device_id, operation_id, request_digest)
		    SELECT tenant_id, id, $4, $5 FROM device RETURNING tenant_id, device_id, operation_id
		)
		INSERT INTO tokens (id, tenant_id, device_id, provider_config_id, registration_id, platform, token,
		    token_fingerprint, registration_version, registration_operation_id, created_at, registration_confirmed_at)
		SELECT $9, tenant_id, device_id, $6, $7, 'fcm', $8, $5, 1, operation_id, now(), now()
		FROM operation
		`, tenant, source, user.UID, operationID, fingerprint[:], route, registrationID, token, id); err != nil {
			t.Fatal(err)
		}
		return source, registrationID
	}
	source, registrationID := mapToken(token, "mapped-normal-id")
	if _, err := store.CreateTenantTopic(ctx, tenant, "mapped", "Mapped"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, user.UID, "mapped", TopicMembershipLaneNormal, true); err != nil {
		t.Fatal(err)
	}

	payload := &model.NotificationPayload{Title: "Mapped endpoint"}
	direct, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	topic, err := store.CreateTenantTopicJob(ctx, tenant, "mapped", payload, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	var receipts []model.DeliveryReceipt
	for _, job := range []*PublishJob{direct, topic} {
		scanTenantPushJob(t, store, tenant, job.ID, 1)
		list, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 10)
		if err != nil || len(list) != 1 || list[0].RegistrationID != registrationID {
			t.Fatalf("mapped recipient at dispatch: %+v, %v", list, err)
		}
		receipt := model.DeliveryReceipt{TenantID: tenant, JobID: job.ID, ID: list[0].ID, ClaimID: uuid.New(), DispatchedAt: time.Now()}
		if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, receipt.ID, receipt.ClaimID); err != nil {
			t.Fatal(err)
		}
		if attempt, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, receipt.ID, receipt.ClaimID); err != nil ||
			attempt.Token != token || attempt.ProviderRef.RouteID != route {
			t.Fatalf("mapped recipient admission failed or selected the wrong route: %v", err)
		}
		receipts = append(receipts, receipt)
	}

	change := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: token}
	wantSource := TenantPushClaimSource{RegistrationID: registrationID, RegistrationVersion: 1, OwnershipVersion: 1}
	var bound *PushEndpointBoundError
	if _, err := store.RegisterPush(ctx, tenant, other.ID, change); !errors.Is(err, ErrPushRegistrationConflict) || errors.As(err, &bound) {
		t.Fatalf("foreign owner got a mapped claim source: %v", err)
	}
	if _, err := store.ClaimPush(ctx, tenant, other.ID, change, TenantPushClaim{
		Source: wantSource, ExpectedOwnershipVersion: other.OwnershipVersion,
	}); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("foreign owner claimed a mapped endpoint: %v", err)
	}
	foreignChange := change
	foreignChange.ProviderConfigID = foreignRoute
	if _, err := store.ClaimPush(ctx, foreignTenant, foreignDevice.ID, foreignChange, TenantPushClaim{
		Source: wantSource, ExpectedOwnershipVersion: foreignDevice.OwnershipVersion,
	}); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("foreign tenant claimed a mapped endpoint: %v", err)
	}
	if _, err := store.RegisterPush(ctx, tenant, target.ID, change); !errors.As(err, &bound) || bound.Source != wantSource {
		t.Fatalf("same owner did not get mapped claim source: %v", err)
	}
	claim := TenantPushClaim{Source: wantSource, ExpectedOwnershipVersion: target.OwnershipVersion}
	claimed, err := store.ClaimPush(ctx, tenant, target.ID, change, claim)
	if err != nil || !claimed.Valid || claimed.ID == registrationID {
		t.Fatalf("same-owner claim: %+v, %v", claimed, err)
	}
	if replay, err := store.ClaimPush(ctx, tenant, target.ID, change, claim); err != nil || replay != claimed {
		t.Fatalf("same-owner claim retry: %+v, %v", replay, err)
	}
	var retired bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT d.retired_at IS NOT NULL AND t.registration_version = 2 AND t.is_deleted
		    AND t.invalidation_reason = 'endpoint_claimed'
		FROM devices d JOIN tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id
		WHERE d.tenant_id = $1 AND d.id = $2 AND t.id = 'mapped-normal-id' AND t.registration_id = $3
	`, tenant, source, registrationID).Scan(&retired); err != nil || !retired {
		t.Fatalf("mapped endpoint and installation retirement: %t, %v", retired, err)
	}
	for i := range receipts {
		receipt := &receipts[i]
		if _, err := store.CheckTenantPushRecipient(ctx, tenant, receipt.JobID, receipt.ID, receipt.ClaimID); !errors.Is(err, ErrTenantPushRecipientStale) {
			t.Fatalf("old receipt admitted after the claim: %v", err)
		}
		receipt.Status, receipt.StatusReason = model.DeliveryStatusFailed, model.TenantPushReasonInvalidRegistration
		receipt.InvalidateRegistration = true
	}
	if err := store.ApplyPushOutcomeBatch(ctx, receipts); err != nil {
		t.Fatal(err)
	}
	active, err := store.ListTenantUserPushRegistrations(ctx, tenant, user.UID)
	if err != nil || len(active) != 1 || active[0].TenantPushRegistration != claimed {
		t.Fatalf("active registrations after stale failure: %+v, %v", active, err)
	}
	postClaim, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	scanTenantPushJob(t, store, tenant, postClaim.ID, 1)
	final, err := store.ListTenantJobReceipts(ctx, tenant, postClaim.ID, "", 10)
	if err != nil || len(final) != 1 || final[0].RegistrationID != claimed.ID || final[0].DeviceID != target.ID {
		t.Fatalf("normal fanout retained the claimed source: %+v, %v", final, err)
	}
	const revokedToken = "revoked-normal-fixture"
	_, revokedID := mapToken(revokedToken, "revoked-normal-id")
	replace := TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: revokedToken,
		ExpectedRegistrationID: &claimed.ID, ExpectedRegistrationVersion: claimed.RegistrationVersion,
	}
	if _, err := store.RegisterPush(ctx, tenant, target.ID, replace); !errors.As(err, &bound) || bound.Source.RegistrationID != revokedID {
		t.Fatalf("mapped source before revocation: %v", err)
	}
	claim.Source = bound.Source
	if err := store.InvalidateTenantUserPushRegistration(ctx, tenant, user.UID, revokedID, claim.Source.OwnershipVersion, claim.Source.RegistrationVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimPush(ctx, tenant, target.ID, replace, claim); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("claim resurrected a revoked source: %v", err)
	}
}

func TestPostgresMappedLegacyLiveActivityClaim(t *testing.T) {
	ctx := t.Context()
	migration, db := newTenantMigrationFixture(t)
	if err := migration.Migrate(37); err != nil {
		t.Fatal(err)
	}
	if err := migration.Migrate(35); err != nil {
		t.Fatalf("roll back without mapped registrations: %v", err)
	}
	if err := migration.Up(); err != nil {
		t.Fatalf("upgrade after legacy registration rollback: %v", err)
	}
	store := &PostgresStore{db: db}
	tenant := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'legacy claim test')`, tenant); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "legacy-owner"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := privateLADevice(t, store, tenant, &user.UID)
	other := privateLADevice(t, store, tenant, nil)
	source, publicID, operationID, normalID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	rawID := uuid.NewString()
	fingerprint := sha256.Sum256([]byte(rawID))
	if _, err := store.db.ExecContext(ctx, `
		WITH device AS (
		    INSERT INTO devices (tenant_id, id, user_uid, origin) VALUES ($1, $2, $3, 'legacy')
		    RETURNING tenant_id, id
		), operation AS (
		    INSERT INTO push_registration_operations (tenant_id, device_id, operation_id, request_digest)
		    SELECT tenant_id, id, $4, $5 FROM device RETURNING tenant_id, device_id, operation_id
		), normal_registration AS (
		    INSERT INTO tokens (id, tenant_id, device_id, provider_config_id, registration_id, platform, token,
		        token_fingerprint, registration_version, registration_operation_id, created_at, registration_confirmed_at)
		    SELECT 'mapped-normal-id', tenant_id, device_id, $7, $9, 'fcm', $6, $5, 1, operation_id, now(), now()
		    FROM operation
		), registration AS (
		    INSERT INTO live_activity_tokens (id, tenant_id, device_id, provider_config_id, platform, token_type,
		        token, token_fingerprint, registration_operation_id, registration_version, public_registration_id,
		        created_at, last_seen_at, invalidated_at, expires_at)
		    SELECT $6, tenant_id, device_id, $7, 'fcm', 'update', $6, $5, operation_id, 1, $8,
		        '2026-01-01Z', '2026-01-02Z', '2026-01-03Z', '2026-01-04Z' FROM operation RETURNING id
		)
		INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
		SELECT 'legacy-instance', id, '2026-01-01Z', '2026-01-02Z' FROM registration
	`, tenant, source, user.UID, operationID, fingerprint[:], rawID, route, publicID, normalID); err != nil {
		t.Fatal(err)
	}

	normalChange := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: rawID}
	normalSource := TenantPushClaimSource{RegistrationID: normalID, RegistrationVersion: 1, OwnershipVersion: 1}
	if _, err := store.ClaimPush(ctx, tenant, target.ID, normalChange, TenantPushClaim{
		Source: normalSource, ExpectedOwnershipVersion: target.OwnershipVersion,
	}); err != nil {
		t.Fatalf("claim normal endpoint before the disabled LA binding: %v", err)
	}
	native := privateLADevice(t, store, tenant, nil)
	nativeID := privateLAToken(t, store, tenant, native.ID, route, model.FCM, "update", "other-endpoint", "")
	if _, err := db.ExecContext(ctx, `UPDATE live_activity_tokens SET id = $1 WHERE id = $2`, publicID.String(), nativeID); err != nil {
		t.Fatal(err)
	}

	change := TenantLiveActivityRegistrationChange{
		TenantPushRegistrationChange: TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: rawID},
		ExpectedOwnershipVersion:     target.OwnershipVersion,
		Role:                         model.LiveActivityTokenTypeUpdate,
	}
	var bound *LiveActivityEndpointBoundError
	wantSource := TenantPushClaimSource{RegistrationID: publicID, RegistrationVersion: 1, OwnershipVersion: 1}
	if _, err := store.UpdateLiveActivityRegistration(ctx, tenant, other.ID, change); !errors.Is(err, ErrLiveActivityRegistrationConflict) || errors.As(err, &bound) {
		t.Fatalf("foreign owner got a mapped LA claim source: %v", err)
	}
	if _, err := store.ClaimLiveActivityRegistration(ctx, tenant, other.ID, change, wantSource); !errors.Is(err, ErrLiveActivityRegistrationConflict) {
		t.Fatalf("foreign owner claimed a mapped LA endpoint: %v", err)
	}
	if _, err := store.UpdateLiveActivityRegistration(ctx, tenant, target.ID, change); !errors.As(err, &bound) || bound.Source != wantSource {
		t.Fatalf("same owner did not get an opaque LA claim source: %v", err)
	}
	rawSource := wantSource
	rawSource.RegistrationID = uuid.MustParse(rawID)
	if _, err := store.ClaimLiveActivityRegistration(ctx, tenant, target.ID, change, rawSource); !errors.Is(err, ErrLiveActivityRegistrationConflict) {
		t.Fatalf("historical LA token accepted as a claim source ID: %v", err)
	}
	claimed, err := store.ClaimLiveActivityRegistration(ctx, tenant, target.ID, change, wantSource)
	if err != nil || !claimed.Valid || claimed.ID == publicID || claimed.ID.String() == rawID {
		t.Fatalf("same-owner LA claim: %+v, %v", claimed, err)
	}
	if replay, err := store.ClaimLiveActivityRegistration(ctx, tenant, target.ID, change, wantSource); err != nil || replay != claimed {
		t.Fatalf("same-owner LA claim retry: %+v, %v", replay, err)
	}
	var preserved bool
	if err := store.db.QueryRowContext(ctx, `
		SELECT d.retired_at IS NOT NULL AND t.registration_version = 2 AND t.superseded_at IS NOT NULL
		    AND t.invalidated_at = '2026-01-03Z' AND t.expires_at = '2026-01-04Z'
		    AND EXISTS (SELECT 1 FROM live_activity_token_activities WHERE token_id = t.id AND activity_id = 'legacy-instance')
		    AND NOT EXISTS (SELECT 1 FROM device_live_activity_settings WHERE tenant_id = $1 AND device_id = $5)
		    AND NOT EXISTS (SELECT 1 FROM live_activity_token_activities WHERE tenant_id = $1 AND device_id = $5)
		FROM devices d JOIN live_activity_tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id
		WHERE d.tenant_id = $1 AND d.id = $2 AND t.id = $3 AND t.public_registration_id = $4
	`, tenant, source, rawID, publicID, target.ID).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("LA claim lost history or created settings or activity instances: %t, %v", preserved, err)
	}

	if _, err := db.ExecContext(ctx, `
		WITH unissued AS (
		    INSERT INTO live_activity_tokens (id, tenant_id, device_id, provider_config_id, platform, token_type,
		        token, token_fingerprint, registration_operation_id, registration_version, superseded_at, created_at, last_seen_at)
		    SELECT 'old-unissued-token', tenant_id, device_id, provider_config_id, platform, token_type,
		        'old-unissued-token', sha256('old-unissued-token'::bytea), registration_operation_id, 1, now(), created_at, last_seen_at
		    FROM live_activity_tokens WHERE tenant_id = $1 AND id = $2 RETURNING id
		)
		INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
		SELECT 'old-unissued-activity', id, now(), now() FROM unissued
	`, tenant, rawID); err != nil {
		t.Fatal(err)
	}
	foreignTenant := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'foreign legacy claim test')`, foreignTenant); err != nil {
		t.Fatal(err)
	}
	foreignRoute := pushRegistrationTestProvider(t, store, foreignTenant, model.FCM, "production", "test-project")
	foreignDevice := privateLADevice(t, store, foreignTenant, nil)
	foreignID := privateLAToken(t, store, foreignTenant, foreignDevice.ID, foreignRoute, model.FCM, "update", rawID, "")
	if err := store.DeleteTenantUser(ctx, foreignTenant, user.UID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("delete mapped registration from another tenant: %v", err)
	}
	for range 2 {
		if err := store.DeleteTenantUser(ctx, tenant, user.UID); err != nil {
			t.Fatalf("delete the former owner of a retired mapped LA endpoint: %v", err)
		}
	}
	if err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM live_activity_tokens t
		    JOIN live_activity_token_activities a ON a.token_id = t.id
		    WHERE t.tenant_id = $1 AND t.device_id = $2 AND t.id <> $3
		      AND t.id ~ '^[0-9a-f-]{36}$' AND t.token = '' AND t.token_fingerprint IS NULL
		      AND t.public_registration_id = $4 AND t.registration_version = 2
		      AND t.invalidated_at = '2026-01-03Z' AND t.expires_at = '2026-01-04Z'
		      AND a.activity_id = 'legacy-instance' AND a.created_at = '2026-01-01Z' AND a.last_seen_at = '2026-01-02Z'
		) AND NOT EXISTS (
		    SELECT 1 FROM live_activity_tokens WHERE tenant_id = $1 AND (id = $3 OR token = $3)
		) AND NOT EXISTS (
		    SELECT 1 FROM live_activity_token_activities WHERE token_id = $3
		) AND EXISTS (
		    SELECT 1 FROM live_activity_tokens t JOIN live_activity_token_activities a ON a.token_id = t.id
		    WHERE t.tenant_id = $1 AND t.device_id = $2 AND t.id <> 'old-unissued-token'
		      AND t.token = '' AND t.public_registration_id IS NULL AND a.activity_id = 'old-unissued-activity'
		) AND EXISTS (
		    SELECT 1 FROM live_activity_tokens WHERE tenant_id = $1 AND id = $5 AND token = ''
		) AND EXISTS (
		    SELECT 1 FROM live_activity_tokens WHERE tenant_id = $6 AND id = $7 AND token = $3 AND invalidated_at IS NULL
		)
	`, tenant, source, rawID, publicID, claimed.ID.String(), foreignTenant, foreignID).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("delete did not scrub the raw ID while retaining scoped history: %t, %v", preserved, err)
	}
	if err := migration.Migrate(37); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := migration.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("populated rollback must preserve the mapped LA public ID: %v", err)
	}
}
