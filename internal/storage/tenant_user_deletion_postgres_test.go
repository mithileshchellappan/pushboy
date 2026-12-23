package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestTenantUserDeletion(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant, foreign := pushRegistrationTestTenant(t, store), pushRegistrationTestTenant(t, store)
	requestID := uuid.New()
	identity := TenantUserIdentity{Namespace: "account", ExternalID: "123"}
	user, err := store.CreateTenantUser(ctx, tenant, &identity, &requestID)
	if err != nil {
		t.Fatal(err)
	}
	alias := TenantUserIdentity{Namespace: "other", ExternalID: "alias"}
	if err := store.LinkTenantUserIdentity(ctx, tenant, user.UID, alias); err != nil {
		t.Fatal(err)
	}
	properties := TenantUserProperties{
		Traits: json.RawMessage(`{"name":"test"}`), Preferences: json.RawMessage(`{"enabled":true}`),
	}
	if err := store.UpdateTenantUserProperties(ctx, tenant, user.UID, properties); err != nil {
		t.Fatal(err)
	}

	ownerTarget := InstallationIdentification{UID: &user.UID}
	setOwner := func(device TenantInstallation, target InstallationIdentification) TenantInstallation {
		t.Helper()
		updated, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		}, target)
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	os := "test-os"
	observations := InstallationObservations{OS: &os, Location: &InstallationLocation{
		Latitude: 30, Longitude: 40, Source: "gps", ObservedAt: time.Now(),
	}}
	device, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), observations, nil)
	if err != nil {
		t.Fatal(err)
	}
	device = setOwner(device, ownerTarget)
	moved := setOwner(enrollPushRegistrationTestDevice(t, store, tenant), ownerTarget)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")

	change := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "old-endpoint"}
	older, err := store.RegisterPush(ctx, tenant, device.ID, change)
	if err != nil {
		t.Fatal(err)
	}
	change.OperationID, change.Token = uuid.New(), "current-endpoint"
	change.ExpectedRegistrationID, change.ExpectedRegistrationVersion = &older.ID, older.RegistrationVersion
	active, err := store.RegisterPush(ctx, tenant, device.ID, change)
	if err != nil {
		t.Fatal(err)
	}
	movedChange := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "moved-endpoint"}
	movedRegistration, err := store.RegisterPush(ctx, tenant, moved.ID, movedChange)
	if err != nil {
		t.Fatal(err)
	}
	moved = setOwner(moved, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "account", ExternalID: "another"}})

	for _, query := range []string{
		`INSERT INTO users (tenant_id, uid, kind) VALUES ($1, $2, 'identified')`,
		`INSERT INTO user_identities (tenant_id, user_uid, namespace, external_id) VALUES ($1, $2, 'account', '123')`,
	} {
		if _, err := store.db.ExecContext(ctx, query, foreign, user.UID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO tenant_devices (tenant_id, id, user_uid, origin, os)
		VALUES ($1, $2, $3, 'registered', 'foreign-os')
	`, foreign, device.ID, user.UID); err != nil {
		t.Fatal(err)
	}
	foreignRoute := pushRegistrationTestProvider(t, store, foreign, model.FCM, "production", "test-project")
	foreignChange := TenantPushRegistrationChange{OperationID: change.OperationID, ProviderConfigID: foreignRoute, Token: change.Token}
	foreignRegistration, err := store.RegisterPush(ctx, foreign, device.ID, foreignChange)
	if err != nil {
		t.Fatal(err)
	}

	if err := store.DeleteTenantUser(ctx, tenant, user.UID); err != nil {
		t.Fatal(err)
	}
	var deletedAt time.Time
	err = store.db.QueryRowContext(ctx, `
		SELECT deleted_at FROM users
		WHERE tenant_id = $1 AND uid = $2 AND traits = '{}'::jsonb AND preferences = '{}'::jsonb
		  AND creation_request_id IS NULL AND creation_request_digest IS NULL
	`, tenant, user.UID).Scan(&deletedAt)
	if err != nil || deletedAt.IsZero() {
		t.Fatalf("redacted user tombstone = %v, %v", deletedAt, err)
	}
	var scrubbed bool
	err = store.db.QueryRowContext(ctx, `
		SELECT retired_at IS NOT NULL AND num_nonnulls(os, os_version, app_version, locale, timezone,
			notification_permission, installation_created_at, last_seen_at, location_latitude, location_longitude,
			location_source, location_observed_at, last_ownership_operation_id) = 0
		FROM tenant_devices WHERE tenant_id = $1 AND id = $2 AND user_uid = $3
	`, tenant, device.ID, user.UID).Scan(&scrubbed)
	if err != nil || !scrubbed {
		t.Fatalf("retired installation metadata scrubbed = %t, %v", scrubbed, err)
	}
	for table, filter := range map[string]string{
		"tokens": "device_id", "tenant_push_registration_operations": "device_id",
		"device_ownership_operations": "device_id", "user_identities": "user_uid",
	} {
		id := device.ID
		if filter == "user_uid" {
			id = user.UID
		}
		var count int
		err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1 AND `+filter+` = $2`, tenant, id).Scan(&count)
		if err != nil || count != 0 {
			t.Fatalf("deleted account rows in %s = %d, %v", table, count, err)
		}
	}

	if rows, err := store.ListTenantUsers(ctx, tenant, PageQuery{Limit: 100}); err != nil {
		t.Fatal(err)
	} else {
		for _, row := range rows {
			if row.UID == user.UID {
				t.Fatalf("deleted user appears in list: %+v", row)
			}
		}
	}
	if err := store.LinkTenantUserIdentity(ctx, tenant, user.UID, alias); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("link deleted user = %v, want NotFound", err)
	}
	if _, err := store.ListTenantUserPushRegistrations(ctx, tenant, user.UID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("deleted user registration list = %v, want NotFound", err)
	}
	if err := store.InvalidateTenantUserPushRegistration(ctx, tenant, user.UID, active.ID,
		device.OwnershipVersion, active.RegistrationVersion); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("invalidate deleted user's registration = %v, want NotFound", err)
	}
	if _, err := store.RegisterPush(ctx, tenant, device.ID, change); !errors.Is(err, ErrTenantInstallationRetired) {
		t.Fatalf("replay registration on retired installation = %v", err)
	}
	if _, err := store.IdentifyInstallation(ctx, tenant, moved.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: moved.OwnershipVersion,
	}, ownerTarget); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("identify by deleted UID = %v, want NotFound", err)
	}

	if replay, err := store.RegisterPush(ctx, tenant, moved.ID, movedChange); err != nil || replay != movedRegistration {
		t.Fatalf("moved device registration replay = %+v, %v", replay, err)
	}
	if replay, err := store.RegisterPush(ctx, foreign, device.ID, foreignChange); err != nil || replay != foreignRegistration {
		t.Fatalf("foreign registration replay = %+v, %v", replay, err)
	}
	if found, err := store.GetTenantUser(ctx, foreign, user.UID); err != nil || found != user {
		t.Fatalf("foreign account with same UID = %+v, %v", found, err)
	}
	fresh := enrollPushRegistrationTestDevice(t, store, tenant)
	if _, err := store.RegisterPush(ctx, tenant, fresh.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: change.Token,
	}); err != nil {
		t.Fatalf("register released endpoint: %v", err)
	}
	replacement, err := store.CreateTenantUser(ctx, tenant, &identity, &requestID)
	if err != nil || replacement.UID == user.UID {
		t.Fatalf("create verified identity with reused key = %+v, %v", replacement, err)
	}
	if err := store.DeleteTenantUser(ctx, tenant, user.UID); err != nil {
		t.Fatalf("retry account deletion: %v", err)
	}
	if replay, err := store.CreateTenantUser(ctx, tenant, &identity, &requestID); err != nil || replay != replacement {
		t.Fatalf("replacement after retry = %+v, %v", replay, err)
	}
}

func TestTenantUserDeletionSerializesWithIdentification(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := ownershipTestTenant(t, store)
	ownerDevice := enrollPushRegistrationTestDevice(t, store, tenant)
	identity := TenantUserIdentity{Namespace: "account", ExternalID: "waiting"}
	ownerDevice, err := store.IdentifyInstallation(ctx, tenant, ownerDevice.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: ownerDevice.OwnershipVersion,
	}, InstallationIdentification{Identity: &identity})
	if err != nil {
		t.Fatal(err)
	}
	incoming := enrollPushRegistrationTestDevice(t, store, tenant)

	block, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = block.Rollback() }()
	var blocker int
	if err := block.QueryRowContext(ctx, `
		SELECT pg_backend_pid() FROM tenant_devices WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE
	`, tenant, ownerDevice.ID).Scan(&blocker); err != nil {
		t.Fatal(err)
	}

	deleted := make(chan error, 1)
	go func() { deleted <- store.DeleteTenantUser(ctx, tenant, ownerDevice.UID) }()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	waitForBlock := func(pid int) int {
		t.Helper()
		for {
			var waiting int
			err := store.db.QueryRowContext(ctx, `
				SELECT COALESCE(min(pid), 0) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
			`, pid).Scan(&waiting)
			if err != nil {
				t.Fatal(err)
			}
			if waiting != 0 {
				return waiting
			}
			select {
			case <-poll.C:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for a transaction blocked by PID %d", pid)
			}
		}
	}
	deletionPID := waitForBlock(blocker)
	identified := make(chan error, 1)
	go func() {
		_, err := store.IdentifyInstallation(ctx, tenant, incoming.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: incoming.OwnershipVersion,
		}, InstallationIdentification{UID: &ownerDevice.UID})
		identified <- err
	}()
	waitForBlock(deletionPID)
	if err := block.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if err := <-identified; !errors.Is(err, Errors.NotFound) {
		t.Fatalf("identify during deletion = %v, want NotFound", err)
	}
	fresh, err := store.IdentifyInstallation(ctx, tenant, incoming.ID, InstallationOwnershipChange{
		OperationID: uuid.New(), ExpectedOwnershipVersion: incoming.OwnershipVersion,
	}, InstallationIdentification{Identity: &identity})
	if err != nil || fresh.UID == ownerDevice.UID {
		t.Fatalf("identify released identity = %+v, %v", fresh, err)
	}
}

func TestTenantUserDeletionMigration(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(27); err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'user deletion migration')`, tenantID); err != nil {
		t.Fatal(err)
	}
	uid := uuid.New()
	if _, err := db.ExecContext(ctx, `
		WITH imported_user AS (
			INSERT INTO users (tenant_id, uid, kind, traits) VALUES ($1, $2, 'identified', '{"x":true}')
			RETURNING tenant_id, uid
		)
		INSERT INTO tenant_user_identities (tenant_id, user_uid, namespace, external_id)
		SELECT tenant_id, uid, 'account', 'current' FROM imported_user
	`, tenantID, uid); err != nil {
		t.Fatal(err)
	}
	deviceID, oldOp, latestOp := uuid.New(), uuid.New(), uuid.New()
	oldDigest := sha256.Sum256([]byte("1\x00identity\x00account\x00old"))
	latestDigest := sha256.Sum256([]byte("2\x00identity\x00account\x00current"))
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_devices (tenant_id, id, user_uid, origin, ownership_version)
		VALUES ($1, $2, $3, 'registered', 3)
	`, tenantID, deviceID, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_device_ownership_operations (tenant_id, device_id, operation_id, request_digest, ownership_version)
		VALUES ($1, $2, $3, $4, 2), ($1, $2, $5, $6, 3)
	`, tenantID, deviceID, oldOp, oldDigest[:], latestOp, latestDigest[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE tenant_devices SET last_ownership_operation_id = $3 WHERE tenant_id = $1 AND id = $2
	`, tenantID, deviceID, latestOp); err != nil {
		t.Fatal(err)
	}
	checkDigests := func() {
		t.Helper()
		for operation, want := range map[uuid.UUID][]byte{oldOp: make([]byte, sha256.Size), latestOp: latestDigest[:]} {
			var digest []byte
			err := db.QueryRowContext(ctx, `
				SELECT request_digest FROM tenant_device_ownership_operations
				WHERE tenant_id = $1 AND device_id = $2 AND operation_id = $3
			`, tenantID, deviceID, operation).Scan(&digest)
			if err != nil || !bytes.Equal(digest, want) {
				t.Fatalf("digest for operation %v did not match expected value: %v", operation, err)
			}
		}
	}
	if err := m.Migrate(28); err != nil {
		t.Fatal(err)
	}
	checkDigests()
	if err := m.Steps(-1); err != nil {
		t.Fatalf("roll back without tombstones: %v", err)
	}
	checkDigests()
	if err := m.Migrate(28); err != nil {
		t.Fatal(err)
	}
	deletedUID := uuid.New()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (tenant_id, uid, kind, deleted_at) VALUES ($1, $2, 'anonymous', now())
	`, tenantID, deletedUID); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var postgresErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &postgresErr) || postgresErr.Code != "55000" {
		t.Fatalf("roll back with tombstones = %v, want PostgreSQL error 55000", err)
	}
	var deletedAt time.Time
	if err := db.QueryRowContext(ctx, `
		SELECT deleted_at FROM users WHERE tenant_id = $1 AND uid = $2
	`, tenantID, deletedUID).Scan(&deletedAt); err != nil || deletedAt.IsZero() {
		t.Fatalf("tombstone after blocked rollback = %v, %v", deletedAt, err)
	}
	if err := m.Force(28); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(42); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	checkDigests()
	var owner uuid.UUID
	if err := db.QueryRowContext(ctx, `
		SELECT user_uid FROM tenant_user_identities
		WHERE tenant_id = $1 AND namespace = 'account' AND external_id = 'current'
	`, tenantID).Scan(&owner); err != nil || owner != uid {
		t.Fatalf("identity after rollback = %v, %v", owner, err)
	}
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	replay, err := store.IdentifyInstallation(ctx, tenantID, deviceID, InstallationOwnershipChange{
		OperationID: latestOp, ExpectedOwnershipVersion: 2,
	}, InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "account", ExternalID: "current"}})
	if err != nil || replay.UID != uid || replay.OwnershipVersion != 3 {
		t.Fatalf("latest historical operation replay = %+v, %v", replay, err)
	}
	if properties, err := store.GetTenantUserProperties(ctx, tenantID, uid); err != nil || string(properties.Traits) != `{"x": true}` {
		t.Fatalf("live user properties after migration = %+v, %v", properties, err)
	}
	if _, err := store.GetTenantUser(ctx, tenantID, deletedUID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("deleted user after upgrade = %v, want NotFound", err)
	}
}
