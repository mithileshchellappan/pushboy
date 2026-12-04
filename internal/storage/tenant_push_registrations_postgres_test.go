package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func pushRegistrationTestTenant(t *testing.T, store *PostgresStore) uuid.UUID {
	t.Helper()
	tenant := ownershipTestTenant(t, store)
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM tokens WHERE tenant_id = $1`,
			`DELETE FROM tenant_push_registration_operations WHERE tenant_id = $1`,
			`DELETE FROM provider_configs WHERE tenant_id = $1`,
		} {
			if _, err := store.db.Exec(query, tenant); err != nil {
				t.Error(err)
			}
		}
	})
	return tenant
}

func enrollPushRegistrationTestDevice(t *testing.T, store *PostgresStore, tenant uuid.UUID) TenantInstallation {
	t.Helper()
	os := "test-os"
	device, _, err := store.EnrollInstallation(t.Context(), tenant, uuid.New(), InstallationObservations{OS: &os}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return device
}

func pushRegistrationTestProvider(t *testing.T, store *PostgresStore, tenant uuid.UUID, provider model.Platform, environment, app string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := store.db.ExecContext(t.Context(), `
		INSERT INTO provider_configs (tenant_id, id, provider, environment, application_id, enabled,
			credential_version, credential_key_id, credential_nonce, credential_ciphertext)
		VALUES ($1, $2, $3, $4, $5, true, 1, 'test', decode(repeat('00', 12), 'hex'), decode(repeat('00', 16), 'hex'))
	`, tenant, id, provider, environment, app)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPostgresUserPushRegistrationInvalidationWaitsForOwnership(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := pushRegistrationTestTenant(t, store)
	foreign := pushRegistrationTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	device, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
	}, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "account", ExternalID: "first"}})
	if err != nil {
		t.Fatal(err)
	}
	newOwner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "second"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	change := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "fixture-endpoint"}
	registration, err := store.RegisterPush(ctx, tenant, device.ID, change)
	if err != nil {
		t.Fatal(err)
	}
	initial := TenantUserPushRegistration{TenantPushRegistration: registration, OwnershipVersion: device.OwnershipVersion}
	if registrations, err := store.ListTenantUserPushRegistrations(ctx, tenant, device.UID); err != nil ||
		len(registrations) != 1 || registrations[0] != initial {
		t.Fatalf("current owner's registrations = %+v, err = %v", registrations, err)
	}
	if _, err := store.ListTenantUserPushRegistrations(ctx, foreign, device.UID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("foreign user lookup = %v, want not found", err)
	}
	if err := store.InvalidateTenantUserPushRegistration(ctx, foreign, device.UID, registration.ID,
		initial.OwnershipVersion, initial.RegistrationVersion); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("foreign user invalidation = %v, want not found", err)
	}

	transfer, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transfer.Rollback() }()
	var blocker int
	err = transfer.QueryRowContext(ctx, `
		UPDATE tenant_devices SET user_uid = $3, ownership_version = ownership_version + 1
		WHERE tenant_id = $1 AND id = $2 RETURNING pg_backend_pid()
	`, tenant, device.ID, newOwner.UID).Scan(&blocker)
	if err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() {
		result <- store.InvalidateTenantUserPushRegistration(ctx, tenant, device.UID, registration.ID,
			initial.OwnershipVersion, initial.RegistrationVersion)
	}()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		var waiting bool
		err := store.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("invalidation finished before the account transfer committed: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-poll.C:
		}
	}
	if err := transfer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, Errors.NotFound) {
		t.Fatalf("invalidation after the account transfer = %v, want not found", err)
	}

	if registrations, err := store.ListTenantUserPushRegistrations(ctx, tenant, device.UID); err != nil || len(registrations) != 0 {
		t.Fatalf("former owner's registrations = %+v, err = %v", registrations, err)
	}
	transferred := initial
	transferred.OwnershipVersion++
	if registrations, err := store.ListTenantUserPushRegistrations(ctx, tenant, newOwner.UID); err != nil ||
		len(registrations) != 1 || registrations[0] != transferred {
		t.Fatalf("new owner's registrations = %+v, err = %v", registrations, err)
	}

	returned, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: transferred.OwnershipVersion,
	}, InstallationIdentification{UID: &device.UID})
	if err != nil || returned.UID != device.UID {
		t.Fatalf("restore first owner = %+v, err = %v", returned, err)
	}
	if err := store.InvalidateTenantUserPushRegistration(ctx, tenant, device.UID, registration.ID,
		initial.OwnershipVersion, initial.RegistrationVersion); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("invalidation with stale ownership version after A → B → A = %v, want conflict", err)
	}

	change.OperationID = uuid.New()
	change.ExpectedRegistrationID = &registration.ID
	change.ExpectedRegistrationVersion = registration.RegistrationVersion
	confirmed, err := store.RegisterPush(ctx, tenant, device.ID, change)
	if err != nil || confirmed.ID != registration.ID || confirmed.RegistrationVersion != registration.RegistrationVersion+1 {
		t.Fatalf("confirm same endpoint = %+v, err = %v", confirmed, err)
	}
	if err := store.InvalidateTenantUserPushRegistration(ctx, tenant, device.UID, registration.ID,
		returned.OwnershipVersion, registration.RegistrationVersion); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("invalidation with stale registration version = %v, want conflict", err)
	}
	if err := store.InvalidateTenantUserPushRegistration(ctx, tenant, device.UID, confirmed.ID,
		returned.OwnershipVersion, confirmed.RegistrationVersion); err != nil {
		t.Fatal(err)
	}
	if registrations, err := store.ListTenantUserPushRegistrations(ctx, tenant, device.UID); err != nil || len(registrations) != 0 {
		t.Fatalf("invalidated registrations = %+v, err = %v", registrations, err)
	}
	confirmed.Valid = false
	current, err := store.GetPushRegistration(ctx, tenant, device.ID)
	confirmed.InvalidatedAt = current.InvalidatedAt
	confirmed.InvalidationReason = "backend_request"
	if err != nil || current != confirmed || current.InvalidatedAt.IsZero() || current.InvalidatedAt.Before(current.ConfirmedAt) {
		t.Fatalf("invalidated registration record = %+v, err = %v", current, err)
	}
}

func TestPostgresPushRegistrationRotationAndReplay(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := pushRegistrationTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	provider := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.app")
	if _, err := store.GetPushRegistration(ctx, tenant, device.ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("never registered: %v", err)
	}
	first := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: provider, Token: strings.Repeat("Ab", 32)}
	initial, err := store.RegisterPush(ctx, tenant, device.ID, first)
	if err != nil || !initial.Valid || initial.ID == uuid.Nil || initial.RegistrationVersion != 1 || initial.Provider != model.APNS ||
		initial.ConfirmedAt.IsZero() || initial.ConfirmedAt.Location() != time.UTC || !initial.InvalidatedAt.IsZero() || initial.InvalidationReason != "" {
		t.Fatalf("initial registration: %+v, %v", initial, err)
	}
	first.Token = strings.ToLower(first.Token)
	if retry, err := store.RegisterPush(ctx, tenant, device.ID, first); err != nil || retry != initial {
		t.Fatalf("canonical replay: %+v, %v", retry, err)
	}
	invalid := first
	invalid.OperationID, invalid.Token = uuid.New(), "not hexadecimal"
	if _, err := store.RegisterPush(ctx, tenant, device.ID, invalid); !errors.Is(err, ErrInvalidTenantResource) {
		t.Fatalf("bad APNs endpoint: %v", err)
	}
	confirm := TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: provider, Token: first.Token,
		ExpectedRegistrationID: &initial.ID, ExpectedRegistrationVersion: 1,
	}
	confirmed, err := store.RegisterPush(ctx, tenant, device.ID, confirm)
	if err != nil || confirmed.ID != initial.ID || confirmed.RegistrationVersion != 2 || !confirmed.Valid ||
		!confirmed.ConfirmedAt.After(initial.ConfirmedAt) || !confirmed.InvalidatedAt.IsZero() || confirmed.InvalidationReason != "" {
		t.Fatalf("confirm registration: %+v, %v", confirmed, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE tokens SET is_deleted = true WHERE tenant_id = $1 AND registration_id = $2`, tenant, confirmed.ID); err != nil {
		t.Fatal(err)
	}
	confirmed.Valid = false
	if current, err := store.GetPushRegistration(ctx, tenant, device.ID); err != nil || current != confirmed {
		t.Fatalf("invalidated current registration: %+v, %v", current, err)
	}
	if retry, err := store.RegisterPush(ctx, tenant, device.ID, confirm); err != nil || retry != confirmed {
		t.Fatalf("replay revived or changed invalidated slot: %+v, %v", retry, err)
	}
	rotate := TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: provider, Token: strings.Repeat("Cd", 32),
		ExpectedRegistrationID: &confirmed.ID, ExpectedRegistrationVersion: 2,
	}
	rotated, err := store.RegisterPush(ctx, tenant, device.ID, rotate)
	if err != nil || rotated.ID == confirmed.ID || rotated.RegistrationVersion != 3 || !rotated.Valid {
		t.Fatalf("rotate current endpoint: %+v, %v", rotated, err)
	}
	for _, stale := range []TenantPushRegistrationChange{first, confirm, {
		OperationID: first.OperationID, ProviderConfigID: provider, Token: first.Token,
		ExpectedRegistrationID: &rotated.ID, ExpectedRegistrationVersion: rotated.RegistrationVersion,
	}, {
		OperationID: uuid.New(), ProviderConfigID: provider, Token: first.Token,
		ExpectedRegistrationID: &confirmed.ID, ExpectedRegistrationVersion: rotated.RegistrationVersion,
	}} {
		if _, err := store.RegisterPush(ctx, tenant, device.ID, stale); !errors.Is(err, ErrPushRegistrationConflict) {
			t.Fatalf("stale operation %v: %v", stale.OperationID, err)
		}
	}
	var oldKept bool
	digest := sha256.Sum256([]byte(first.Token))
	err = store.db.QueryRowContext(ctx, `
		SELECT superseded_at IS NOT NULL AND is_deleted AND token = $3 AND token_fingerprint = $4 AND registration_version = 2
		FROM tokens WHERE tenant_id = $1 AND registration_id = $2
	`, tenant, initial.ID, first.Token, digest[:]).Scan(&oldKept)
	if err != nil || !oldKept {
		t.Fatalf("historical registration preserved: %v, %v", oldKept, err)
	}
	var storedOS string
	var owner uuid.UUID
	var ownershipVersion int64
	err = store.db.QueryRowContext(ctx, `
		SELECT user_uid, ownership_version, os FROM tenant_devices WHERE tenant_id = $1 AND id = $2
	`, tenant, device.ID).Scan(&owner, &ownershipVersion, &storedOS)
	if err != nil || owner != device.UID || ownershipVersion != device.OwnershipVersion || storedOS != "test-os" {
		t.Fatalf("ownership or metadata changed: %v, %v, %v, %v", owner, ownershipVersion, storedOS, err)
	}
}

func TestPostgresConcurrentPushRegistrationScopes(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant, other := pushRegistrationTestTenant(t, store), pushRegistrationTestTenant(t, store)
	first, second := enrollPushRegistrationTestDevice(t, store, tenant), enrollPushRegistrationTestDevice(t, store, tenant)
	otherDevice := enrollPushRegistrationTestDevice(t, store, other)
	provider := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project-one")
	otherRoute := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project-two")
	foreignProvider := pushRegistrationTestProvider(t, store, other, model.FCM, "production", "project-one")
	token := " example.Endpoint/AbC::1 "
	ids := []uuid.UUID{first.ID, second.ID}
	changes := []TenantPushRegistrationChange{
		{OperationID: uuid.New(), ProviderConfigID: provider, Token: token},
		{OperationID: uuid.New(), ProviderConfigID: provider, Token: token},
	}
	registrations := make([]TenantPushRegistration, 2)
	errs := make([]error, 2)
	runConcurrently(2, func(i int) {
		registrations[i], errs[i] = store.RegisterPush(ctx, tenant, ids[i], changes[i])
	})
	winner, loser := 0, 1
	if errs[1] == nil {
		winner, loser = 1, 0
	}
	if errs[winner] != nil || registrations[winner].RegistrationVersion != 1 || !errors.Is(errs[loser], ErrPushRegistrationConflict) {
		t.Fatalf("same endpoint outcomes: %+v, %v", registrations, errs)
	}
	if _, err := store.GetPushRegistration(ctx, tenant, ids[loser]); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("conflicting claim created a registration: %v", err)
	}
	var exactToken string
	if err := store.db.QueryRowContext(ctx, `SELECT token FROM tokens WHERE registration_id = $1`, registrations[winner].ID).Scan(&exactToken); err != nil || exactToken != token {
		t.Fatalf("FCM endpoint round trip was not exact: %v", err)
	}
	foreign := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: foreignProvider, Token: token}
	if _, err := store.RegisterPush(ctx, tenant, ids[loser], foreign); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("foreign provider configuration: %v", err)
	}
	if _, err := store.RegisterPush(ctx, tenant, otherDevice.ID, changes[loser]); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("foreign installation: %v", err)
	}
	if _, err := store.RegisterPush(ctx, other, otherDevice.ID, foreign); err != nil {
		t.Fatalf("same endpoint in its independent tenant: %v", err)
	}
	changes[loser].ProviderConfigID = otherRoute
	onOtherRoute, err := store.RegisterPush(ctx, tenant, ids[loser], changes[loser])
	if err != nil || onOtherRoute.ID == registrations[winner].ID {
		t.Fatalf("same endpoint on another provider route: %+v, %v", onOtherRoute, err)
	}
	runConcurrently(2, func(i int) {
		registrations[i], errs[i] = store.RegisterPush(ctx, tenant, ids[loser], changes[loser])
	})
	for i, retry := range registrations {
		if errs[i] != nil || retry != onOtherRoute {
			t.Fatalf("concurrent exact retry: %+v, %v", retry, errs[i])
		}
	}
}

func TestPostgresPushRegistrationPreservesLegacyToken(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := pushRegistrationTestTenant(t, store)
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	provider := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.app")
	userID := device.UID.String()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO users (id) VALUES ($1)`, userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := store.db.Exec(`DELETE FROM users WHERE tenant_id IS NULL AND id = $1`, userID); err != nil {
			t.Error(err)
		}
	})
	token := strings.ReplaceAll(uuid.NewString(), "-", "") + strings.Repeat("ac", 16)
	legacyID := uuid.NewString()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tokens (id, user_id, platform, token, created_at) VALUES ($1, $2, 'apns', $3, now())`, legacyID, userID, token); err != nil {
		t.Fatal(err)
	}
	registered, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: provider, Token: token,
	})
	if err != nil {
		t.Fatalf("tenant registration with same value as unscoped token: %v", err)
	}
	var pgErr *pq.Error
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tokens (id, user_id, platform, token, created_at) VALUES ($1, $2, 'fcm', $3, now())`, uuid.NewString(), userID, token); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("legacy global uniqueness changed: %v", err)
	}
	var legacyToken string
	if err := store.db.QueryRowContext(ctx, `SELECT token FROM tokens WHERE tenant_id IS NULL AND id = $1`, legacyID).Scan(&legacyToken); err != nil || legacyToken != token {
		t.Fatalf("legacy token changed after registration: %v", err)
	}
	var internalID string
	if err := store.db.QueryRowContext(ctx, `SELECT id FROM tokens WHERE tenant_id = $1 AND registration_id = $2`, tenant, registered.ID).Scan(&internalID); err != nil || internalID == registered.ID.String() || internalID == legacyID {
		t.Fatalf("tenant registration shares public and internal IDs: %v", err)
	}
}
