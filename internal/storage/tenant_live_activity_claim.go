package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

type LiveActivityEndpointBoundError struct {
	Source TenantPushClaimSource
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
	var claimable bool
	err := tx.QueryRowContext(ctx, `
		SELECT t.id, t.registration_version, d.ownership_version,
		       d.id <> $3 AND d.origin = 'registered' AND d.retired_at IS NULL AND t.token COLLATE "C" = $6
		FROM live_activity_tokens t
		JOIN tenant_devices d ON d.tenant_id = t.tenant_id AND d.id = t.device_id
		WHERE t.tenant_id = $1 AND t.provider_config_id = $2 AND t.token_type = $4
		  AND t.token_fingerprint = $5 AND t.superseded_at IS NULL
	`, tenantID, registration.ProviderConfigID, deviceID, registration.Role, fingerprint, token).Scan(
		&source.RegistrationID, &source.RegistrationVersion, &source.OwnershipVersion, &claimable)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check live activity endpoint binding: %w", err)
	}
	if claimable && (registration.Provider == model.FCM || registration.Role == model.LiveActivityTokenTypeStart) {
		return &LiveActivityEndpointBoundError{Source: source}
	}
	return ErrLiveActivityRegistrationConflict
}

func lockLAClaimDevices(ctx context.Context, tx *sql.Tx, tenantID, deviceID uuid.UUID, change TenantLiveActivityRegistrationChange, source TenantPushClaimSource) (uuid.UUID, error) {
	if deviceID == uuid.Nil || change.ExpectedOwnershipVersion < 1 {
		return uuid.Nil, ErrInvalidTenantResource
	}
	var sourceDeviceID uuid.UUID
	err := tx.QueryRowContext(ctx, `
		SELECT device_id FROM live_activity_tokens
		WHERE tenant_id = $1 AND id = $2 AND provider_config_id = $3 AND token_type = $4 AND device_id <> $5
	`, tenantID, source.RegistrationID.String(), change.ProviderConfigID, change.Role, deviceID).Scan(&sourceDeviceID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("read live activity claim source: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, origin, retired_at IS NOT NULL, ownership_version FROM tenant_devices
		WHERE tenant_id = $1 AND id IN ($2, $3) ORDER BY id FOR UPDATE
	`, tenantID, deviceID, sourceDeviceID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("lock live activity claim installations: %w", err)
	}
	defer rows.Close()
	targetFound := false
	var eligibleSource uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var origin string
		var retired bool
		var version int64
		if err := rows.Scan(&id, &origin, &retired, &version); err != nil {
			return uuid.Nil, fmt.Errorf("read locked live activity claim installation: %w", err)
		}
		if id == deviceID {
			if err := checkPushRegistrationDevice(origin, retired, nil); err != nil {
				return uuid.Nil, err
			}
			if version != change.ExpectedOwnershipVersion {
				return uuid.Nil, ErrInstallationOwnershipConflict
			}
			targetFound = true
		} else if origin == "registered" && !retired && version == source.OwnershipVersion {
			eligibleSource = id
		}
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	if !targetFound {
		return uuid.Nil, Errors.NotFound
	}
	return eligibleSource, nil
}

func retireLAClaimSource(ctx context.Context, tx *sql.Tx, tenantID, sourceDeviceID uuid.UUID, registration TenantLiveActivityRegistration, source TenantPushClaimSource, fingerprint []byte, token string) error {
	if sourceDeviceID == uuid.Nil || source.RegistrationVersion == math.MaxInt64 {
		return ErrLiveActivityRegistrationConflict
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE live_activity_tokens
		SET superseded_at = statement_timestamp(), invalidated_at = COALESCE(invalidated_at, statement_timestamp()),
		    registration_version = registration_version + 1
		WHERE tenant_id = $1 AND device_id = $2 AND id = $3 AND provider_config_id = $4 AND token_type = $5
		  AND registration_version = $6 AND token_fingerprint = $7 AND token COLLATE "C" = $8
		  AND superseded_at IS NULL
	`, tenantID, sourceDeviceID, source.RegistrationID.String(), registration.ProviderConfigID, registration.Role,
		source.RegistrationVersion, fingerprint, token)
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
	`, tenantID, sourceDeviceID, source.RegistrationID.String()); err != nil {
		return fmt.Errorf("clear start settings for a claimed live activity endpoint: %w", err)
	}
	return nil
}
