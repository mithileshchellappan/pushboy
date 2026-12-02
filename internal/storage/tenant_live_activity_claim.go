package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
)

type LiveActivityEndpointBoundError struct {
	Source TenantPushClaimSource
}

type liveActivityClaimSource struct {
	deviceID uuid.UUID
	tokenID  string
	legacy   bool
}

func (*LiveActivityEndpointBoundError) Error() string { return "live activity endpoint already bound" }
func (*LiveActivityEndpointBoundError) Unwrap() error { return ErrLiveActivityRegistrationConflict }

func (s *PostgresStore) ClaimLiveActivityRegistration(ctx context.Context, tenantID, deviceID uuid.UUID, change TenantLiveActivityRegistrationChange, source TenantPushClaimSource) (TenantLiveActivityRegistration, error) {
	if change.Disable || source.RegistrationID == uuid.Nil || source.RegistrationVersion < 1 || source.OwnershipVersion < 1 {
		return TenantLiveActivityRegistration{}, ErrInvalidTenantResource
	}
	return s.updateLiveActivityRegistration(ctx, tenantID, deviceID, change, &source)
}

func checkLAEndpointBinding(ctx context.Context, tx *sql.Tx, tenantID, deviceID uuid.UUID, registration TenantLiveActivityRegistration, fingerprint []byte, token string) error {
	var source TenantPushClaimSource
	var sourceID sql.NullString
	var claimable bool
	err := tx.QueryRowContext(ctx, `
		SELECT CASE WHEN d.origin = 'registered' THEN t.id ELSE t.public_registration_id::text END,
		       t.registration_version, d.ownership_version,
		       d.id <> $3 AND d.retired_at IS NULL AND t.token COLLATE "C" = $6
		       AND (d.origin = 'registered' OR d.user_uid = target.user_uid)
		FROM live_activity_tokens t
		JOIN tenant_devices d ON d.tenant_id = t.tenant_id AND d.id = t.device_id
		JOIN tenant_devices target ON target.tenant_id = t.tenant_id AND target.id = $3
		WHERE t.tenant_id = $1 AND t.provider_config_id = $2 AND t.token_type = $4
		  AND t.token_fingerprint = $5 AND t.superseded_at IS NULL
	`, tenantID, registration.ProviderConfigID, deviceID, registration.Role, fingerprint, token).Scan(
		&sourceID, &source.RegistrationVersion, &source.OwnershipVersion, &claimable)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check live activity endpoint binding: %w", err)
	}
	if claimable && sourceID.Valid {
		if source.RegistrationID, err = uuid.Parse(sourceID.String); err == nil && source.RegistrationID != uuid.Nil {
			return &LiveActivityEndpointBoundError{Source: source}
		}
	}
	return ErrLiveActivityRegistrationConflict
}

func lockLAClaimDevices(ctx context.Context, tx *sql.Tx, tenantID, deviceID uuid.UUID, change TenantLiveActivityRegistrationChange, source TenantPushClaimSource, fingerprint []byte, token string) (liveActivityClaimSource, error) {
	if deviceID == uuid.Nil || change.ExpectedOwnershipVersion < 1 {
		return liveActivityClaimSource{}, ErrInvalidTenantResource
	}
	var targetOwner uuid.UUID
	var sourceDeviceID, sourceOwner uuid.NullUUID
	var tokenID sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT target.user_uid, source.id, source.user_uid, source.token_id
		FROM tenant_devices target
		LEFT JOIN LATERAL (
		    SELECT d.id, d.user_uid, t.id AS token_id
		    FROM live_activity_tokens t
		    JOIN tenant_devices d ON d.tenant_id = t.tenant_id AND d.id = t.device_id
		    WHERE t.tenant_id = $1 AND t.provider_config_id = $3 AND t.token_type = $4
		      AND t.device_id <> $5 AND t.superseded_at IS NULL
		      AND t.token_fingerprint = $6 AND t.token COLLATE "C" = $7
		      AND ((d.origin = 'registered' AND t.id = $2::uuid::text)
		        OR (d.origin = 'legacy' AND t.public_registration_id = $2::uuid))
		) source ON true
		WHERE target.tenant_id = $1 AND target.id = $5
	`, tenantID, source.RegistrationID, change.ProviderConfigID, change.Role, deviceID, fingerprint, token).Scan(
		&targetOwner, &sourceDeviceID, &sourceOwner, &tokenID)
	if errors.Is(err, sql.ErrNoRows) {
		return liveActivityClaimSource{}, Errors.NotFound
	}
	if err != nil {
		return liveActivityClaimSource{}, fmt.Errorf("read live activity claim installations: %w", err)
	}
	users, err := lockInstallationUsers(ctx, tx, tenantID, targetOwner, sourceOwner.UUID)
	if err != nil {
		return liveActivityClaimSource{}, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, user_uid, origin, retired_at IS NOT NULL, ownership_version FROM tenant_devices
		WHERE tenant_id = $1 AND ((id = $2 AND user_uid = $4) OR (id = $3 AND user_uid = $5))
		ORDER BY id FOR UPDATE
	`, tenantID, deviceID, sourceDeviceID, targetOwner, sourceOwner)
	if err != nil {
		return liveActivityClaimSource{}, fmt.Errorf("lock live activity claim installations: %w", err)
	}
	defer rows.Close()
	targetFound := false
	var eligibleSource liveActivityClaimSource
	for rows.Next() {
		var id, owner uuid.UUID
		var origin string
		var retired bool
		var version int64
		if err := rows.Scan(&id, &owner, &origin, &retired, &version); err != nil {
			return liveActivityClaimSource{}, fmt.Errorf("read locked live activity claim installation: %w", err)
		}
		if id == deviceID {
			if err := checkPushRegistrationDevice(origin, retired, nil); err != nil {
				return liveActivityClaimSource{}, err
			}
			if users[owner] == "" || version != change.ExpectedOwnershipVersion {
				return liveActivityClaimSource{}, ErrInstallationOwnershipConflict
			}
			targetFound = true
		} else if (origin == "registered" || owner == targetOwner) && !retired && users[owner] != "" &&
			version == source.OwnershipVersion {
			eligibleSource = liveActivityClaimSource{deviceID: id, tokenID: tokenID.String, legacy: origin == "legacy"}
		}
	}
	if err := rows.Err(); err != nil {
		return liveActivityClaimSource{}, err
	}
	if !targetFound {
		return liveActivityClaimSource{}, ErrInstallationOwnershipConflict
	}
	return eligibleSource, nil
}

func retireLAClaimSource(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, binding liveActivityClaimSource, registration TenantLiveActivityRegistration, source TenantPushClaimSource, fingerprint []byte, token string) error {
	if binding.deviceID == uuid.Nil || source.RegistrationVersion == math.MaxInt64 {
		return ErrLiveActivityRegistrationConflict
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE live_activity_tokens
		SET superseded_at = statement_timestamp(), invalidated_at = COALESCE(invalidated_at, statement_timestamp()),
		    registration_version = registration_version + 1
		WHERE tenant_id = $1 AND device_id = $2 AND id = $3 AND provider_config_id = $4 AND token_type = $5
		  AND registration_version = $6 AND token_fingerprint = $7 AND token COLLATE "C" = $8
		  AND superseded_at IS NULL
		  AND (NOT $9 OR public_registration_id = $10)
	`, tenantID, binding.deviceID, binding.tokenID, registration.ProviderConfigID, registration.Role,
		source.RegistrationVersion, fingerprint, token, binding.legacy, source.RegistrationID)
	if err != nil {
		return fmt.Errorf("retire claimed live activity endpoint: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrLiveActivityRegistrationConflict
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE device_live_activity_settings
		SET selected_start_registration_id = NULL, auto_start_enabled = false, binding_version = binding_version + 1
		WHERE tenant_id = $1 AND device_id = $2 AND selected_start_registration_id = $3
	`, tenantID, binding.deviceID, binding.tokenID); err != nil {
		return fmt.Errorf("clear start settings for a claimed live activity endpoint: %w", err)
	}
	if binding.legacy {
		return retireLegacyInstallationIfUnused(ctx, tx, tenantID, binding.deviceID)
	}
	return nil
}
