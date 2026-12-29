package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
)

type TenantPushClaim struct {
	Source                   TenantPushClaimSource
	ExpectedOwnershipVersion int64
}

type TenantPushClaimSource struct {
	RegistrationID      uuid.UUID `json:"registrationId"`
	RegistrationVersion int64     `json:"registrationVersion"`
	OwnershipVersion    int64     `json:"ownershipVersion"`
}

type PushEndpointBoundError struct {
	Source TenantPushClaimSource
}

func (*PushEndpointBoundError) Error() string { return "push endpoint already bound" }

func (*PushEndpointBoundError) Unwrap() error { return ErrPushRegistrationConflict }

func (s *PostgresStore) ClaimPush(ctx context.Context, tenantID, deviceID uuid.UUID, change TenantPushRegistrationChange, claim TenantPushClaim) (TenantPushRegistration, error) {
	if claim.ExpectedOwnershipVersion < 1 || claim.Source.RegistrationID == uuid.Nil ||
		claim.Source.RegistrationVersion < 1 || claim.Source.OwnershipVersion < 1 {
		return TenantPushRegistration{}, ErrInvalidTenantResource
	}
	return s.registerPush(ctx, tenantID, deviceID, change, &claim, nil)
}

func checkPushEndpointBinding(ctx context.Context, tx *sql.Tx, tenantID, deviceID, providerConfigID uuid.UUID, fingerprint []byte, token string) error {
	var source TenantPushClaimSource
	var sourceToken string
	var eligible bool
	err := tx.QueryRowContext(ctx, `
		SELECT t.registration_id, t.registration_version, d.ownership_version, t.token,
		       d.retired_at IS NULL AND (d.origin = 'registered' OR d.user_uid = target.user_uid)
		FROM tokens t
		JOIN devices d ON d.tenant_id = t.tenant_id AND d.id = t.device_id
		JOIN devices target ON target.tenant_id = t.tenant_id AND target.id = $4
		WHERE t.tenant_id = $1 AND t.provider_config_id = $2 AND t.token_fingerprint = $3
		  AND t.device_id <> $4 AND t.superseded_at IS NULL AND NOT t.is_deleted
	`, tenantID, providerConfigID, fingerprint, deviceID).Scan(&source.RegistrationID, &source.RegistrationVersion,
		&source.OwnershipVersion, &sourceToken, &eligible)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check active push endpoint: %w", err)
	}
	if eligible && sourceToken == token {
		return &PushEndpointBoundError{Source: source}
	}
	return ErrPushRegistrationConflict
}

func lockPushClaimInstallations(ctx context.Context, tx *sql.Tx, tenantID, targetID, providerConfigID uuid.UUID, claim TenantPushClaim, mobile *MobileAccess) (uuid.UUID, error) {
	var targetOwner uuid.UUID
	var sourceID, sourceOwner uuid.NullUUID
	err := tx.QueryRowContext(ctx, `
		SELECT d.user_uid, source.id, source.user_uid
		FROM devices d
		LEFT JOIN tokens t ON t.tenant_id = d.tenant_id AND t.registration_id = $3
		  AND t.provider_config_id = $4 AND t.registration_version = $5
		LEFT JOIN devices source ON source.tenant_id = t.tenant_id AND source.id = t.device_id
		  AND t.superseded_at IS NULL AND NOT t.is_deleted
		WHERE d.tenant_id = $1 AND d.id = $2
	`, tenantID, targetID, claim.Source.RegistrationID, providerConfigID, claim.Source.RegistrationVersion).Scan(&targetOwner, &sourceID, &sourceOwner)
	if errors.Is(err, sql.ErrNoRows) {
		if mobile != nil {
			return uuid.Nil, ErrTenantInstallationRetired
		}
		return uuid.Nil, Errors.NotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("read push claim installations: %w", err)
	}
	users, err := lockInstallationUsers(ctx, tx, tenantID, targetOwner, sourceOwner.UUID)
	if err != nil {
		return uuid.Nil, err
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, user_uid, ownership_version, origin, retired_at IS NOT NULL, mobile_credential_hash
		FROM devices
		WHERE tenant_id = $1 AND ((id = $2 AND user_uid = $4) OR (id = $3 AND user_uid = $5))
		ORDER BY id FOR UPDATE
	`, tenantID, targetID, sourceID, targetOwner, sourceOwner)
	if err != nil {
		return uuid.Nil, fmt.Errorf("lock push claim installations: %w", err)
	}
	defer rows.Close()
	targetFound := false
	var eligibleSourceID uuid.UUID
	var sourceErr error
	for rows.Next() {
		var id, owner uuid.UUID
		var ownershipVersion int64
		var origin string
		var retired bool
		var hash []byte
		if err := rows.Scan(&id, &owner, &ownershipVersion, &origin, &retired, &hash); err != nil {
			return uuid.Nil, fmt.Errorf("read locked push claim installation: %w", err)
		}
		if id == targetID {
			if mobile != nil {
				if err := verifyMobileCredential(hash, mobile.CredentialHash, nil); err != nil {
					return uuid.Nil, err
				}
			}
			if err := checkPushRegistrationDevice(origin, retired, nil); err != nil {
				return uuid.Nil, err
			}
			if users[owner] == "" || ownershipVersion != claim.ExpectedOwnershipVersion {
				return uuid.Nil, ErrPushRegistrationConflict
			}
			targetFound = true
		} else if (origin == "registered" || owner == targetOwner) && !retired && users[owner] != "" &&
			ownershipVersion == claim.Source.OwnershipVersion {
			if mobile != nil && verifyMobileCredential(hash, mobile.SourceHash, nil) != nil {
				sourceErr = ErrMobileAccess
				continue
			}
			eligibleSourceID = id
		}
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, fmt.Errorf("read locked push claim installations: %w", err)
	}
	if !targetFound {
		return uuid.Nil, ErrPushRegistrationConflict
	}
	return eligibleSourceID, sourceErr
}

func invalidatePushClaimSource(ctx context.Context, tx *sql.Tx, tenantID, deviceID, providerConfigID uuid.UUID, source TenantPushClaimSource, fingerprint []byte, token string) error {
	if deviceID == uuid.Nil || source.RegistrationVersion == math.MaxInt64 {
		return ErrPushRegistrationConflict
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE tokens SET is_deleted = true, registration_version = registration_version + 1,
		    invalidated_at = clock_timestamp(), invalidation_reason = 'endpoint_claimed'
		WHERE tenant_id = $1 AND device_id = $2 AND provider_config_id = $3
		  AND registration_id = $4 AND registration_version = $5
		  AND token_fingerprint = $6 AND token COLLATE "C" = $7 AND superseded_at IS NULL AND NOT is_deleted
	`, tenantID, deviceID, providerConfigID, source.RegistrationID, source.RegistrationVersion, fingerprint, token)
	if err != nil {
		return fmt.Errorf("invalidate claimed push registration: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count invalidated push claim registrations: %w", err)
	}
	if updated != 1 {
		return ErrPushRegistrationConflict
	}
	return nil
}

func retireLegacyInstallationIfUnused(ctx context.Context, tx *sql.Tx, tenantID, deviceID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE devices d SET retired_at = clock_timestamp()
		WHERE d.tenant_id = $1 AND d.id = $2 AND d.origin = 'legacy' AND d.retired_at IS NULL
		  AND NOT EXISTS (
		    SELECT 1 FROM tokens t WHERE t.tenant_id = d.tenant_id AND t.device_id = d.id
		      AND t.superseded_at IS NULL AND NOT t.is_deleted
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM live_activity_tokens t WHERE t.tenant_id = d.tenant_id AND t.device_id = d.id
		      AND t.superseded_at IS NULL
		  )
	`, tenantID, deviceID)
	if err != nil {
		return fmt.Errorf("retire claimed legacy installation: %w", err)
	}
	return nil
}
