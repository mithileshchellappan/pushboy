package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

var ErrLiveActivityRegistrationConflict = errors.New("live activity registration or setting conflict")

type TenantLiveActivityRegistration struct {
	ID                        uuid.UUID                   `json:"id"`
	ProviderConfigID          uuid.UUID                   `json:"providerConfigId"`
	Provider                  model.Platform              `json:"provider"`
	Role                      model.LiveActivityTokenType `json:"role"`
	RegistrationVersion       int64                       `json:"registrationVersion"`
	Valid                     bool                        `json:"valid"`
	SupportsBroadcastChannels bool                        `json:"supportsBroadcastChannels"`
	SupportsUpdateToken       bool                        `json:"supportsUpdateToken"`
	ConfirmedAt               time.Time                   `json:"confirmedAt"`
	InvalidatedAt             time.Time                   `json:"invalidatedAt,omitzero"`
}

type TenantLiveActivityRegistrationChange struct {
	TenantPushRegistrationChange
	ExpectedOwnershipVersion  int64
	Role                      model.LiveActivityTokenType
	Disable                   bool
	SupportsBroadcastChannels bool
	SupportsUpdateToken       *bool
}

type TenantLiveActivitySetting struct {
	ActivityType                string     `json:"activityType"`
	AutoStartEnabled            bool       `json:"autoStartEnabled"`
	AutoStartAvailable          bool       `json:"autoStartAvailable"`
	BindingVersion              int64      `json:"bindingVersion"`
	SelectedStartRegistrationID *uuid.UUID `json:"selectedStartRegistrationId,omitempty"`
}

type TenantLiveActivitySettingChange struct {
	OperationID                 uuid.UUID
	ExpectedOwnershipVersion    int64
	ExpectedBindingVersion      int64
	AutoStartEnabled            bool
	SelectedStartRegistrationID *uuid.UUID
}

func (s *PostgresStore) ListLiveActivityRegistrations(ctx context.Context, tenantID, deviceID uuid.UUID) ([]TenantLiveActivityRegistration, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.origin, d.retired_at IS NOT NULL, t.id, t.provider_config_id,
		       COALESCE(t.platform, ''), COALESCE(t.token_type, ''), COALESCE(t.registration_version, 0),
		       t.invalidated_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > statement_timestamp()),
		       COALESCE(t.supports_broadcast_channels, false), COALESCE(t.supports_update_token, t.supports_broadcast_channels, false), t.last_seen_at, t.invalidated_at
		FROM tenant_devices d
		LEFT JOIN live_activity_tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id
		    AND t.superseded_at IS NULL AND d.origin = 'registered'
		WHERE d.tenant_id = $1 AND d.id = $2
		ORDER BY t.id
	`, tenantID, deviceID)
	if err != nil {
		return nil, fmt.Errorf("list live activity registrations: %w", err)
	}
	defer rows.Close()

	registrations := []TenantLiveActivityRegistration{}
	deviceFound := false
	for rows.Next() {
		deviceFound = true
		var origin string
		var retired bool
		var id, providerID uuid.NullUUID
		var confirmedAt, invalidatedAt sql.NullTime
		var registration TenantLiveActivityRegistration
		err := rows.Scan(&origin, &retired, &id, &providerID, &registration.Provider, &registration.Role,
			&registration.RegistrationVersion, &registration.Valid, &registration.SupportsBroadcastChannels, &registration.SupportsUpdateToken,
			&confirmedAt, &invalidatedAt)
		if err := checkPushRegistrationDevice(origin, retired, err); err != nil {
			return nil, err
		}
		if id.Valid {
			registration.ID, registration.ProviderConfigID = id.UUID, providerID.UUID
			registration.ConfirmedAt, registration.InvalidatedAt = confirmedAt.Time.UTC(), invalidatedAt.Time.UTC()
			registrations = append(registrations, registration)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !deviceFound {
		return nil, Errors.NotFound
	}
	return registrations, nil
}

func (s *PostgresStore) UpdateLiveActivityRegistration(ctx context.Context, tenantID, deviceID uuid.UUID, change TenantLiveActivityRegistrationChange) (TenantLiveActivityRegistration, error) {
	return s.updateLiveActivityRegistration(ctx, tenantID, deviceID, change, nil)
}

func (s *PostgresStore) updateLiveActivityRegistration(ctx context.Context, tenantID, deviceID uuid.UUID, change TenantLiveActivityRegistrationChange, source *TenantPushClaimSource) (TenantLiveActivityRegistration, error) {
	var registration TenantLiveActivityRegistration
	var expectedID uuid.UUID
	if change.ExpectedRegistrationID != nil {
		expectedID = *change.ExpectedRegistrationID
	}
	if change.OperationID == uuid.Nil || change.ExpectedRegistrationVersion < 0 ||
		(expectedID == uuid.Nil) != (change.ExpectedRegistrationVersion == 0) ||
		(change.ExpectedRegistrationID != nil && expectedID == uuid.Nil) {
		return registration, ErrInvalidTenantResource
	}
	if change.Disable {
		if expectedID == uuid.Nil || change.ProviderConfigID != uuid.Nil || change.Role != "" ||
			change.Token != "" || change.SupportsBroadcastChannels || change.SupportsUpdateToken != nil {
			return registration, ErrInvalidTenantResource
		}
	} else if change.ProviderConfigID == uuid.Nil || len(change.Token) == 0 ||
		len(change.Token) > MaxPushRegistrationTokenBytes || !utf8.ValidString(change.Token) || strings.ContainsRune(change.Token, 0) ||
		(change.Role != model.LiveActivityTokenTypeStart && change.Role != model.LiveActivityTokenTypeUpdate) {
		return registration, ErrInvalidTenantResource
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return registration, fmt.Errorf("begin live activity registration update: %w", err)
	}
	defer tx.Rollback()
	if source == nil {
		if err := lockLARegistrationDevice(ctx, tx, tenantID, deviceID, change.ExpectedOwnershipVersion); err != nil {
			return registration, err
		}
	}

	token := change.Token
	if !change.Disable {
		err := tx.QueryRowContext(ctx, `SELECT provider FROM provider_configs WHERE tenant_id = $1 AND id = $2`,
			tenantID, change.ProviderConfigID).Scan(&registration.Provider)
		if errors.Is(err, sql.ErrNoRows) {
			return registration, Errors.NotFound
		}
		if err != nil {
			return registration, fmt.Errorf("read live activity provider: %w", err)
		}
		if registration.Provider == model.APNS {
			if change.Role != model.LiveActivityTokenTypeStart {
				return registration, ErrInvalidTenantResource
			}
			if _, err := hex.DecodeString(token); err != nil {
				return registration, ErrInvalidTenantResource
			}
			token = strings.ToLower(token)
		} else if registration.Provider != model.FCM || change.Role != model.LiveActivityTokenTypeUpdate || change.SupportsBroadcastChannels || change.SupportsUpdateToken != nil {
			return registration, ErrInvalidTenantResource
		}
	}

	fingerprint := sha256.Sum256([]byte(token))
	var sourceBinding liveActivityClaimSource
	if source != nil {
		sourceBinding, err = lockLAClaimDevices(ctx, tx, tenantID, deviceID, change, *source, fingerprint[:], token)
		if err != nil {
			return registration, err
		}
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "live-activity-registration\x00%d\x00%s\x00%d\x00%t\x00%s\x00%s\x00%t\x00%s",
		change.ExpectedOwnershipVersion, expectedID, change.ExpectedRegistrationVersion, change.Disable,
		change.ProviderConfigID, change.Role, change.SupportsBroadcastChannels, token))
	if change.SupportsUpdateToken != nil {
		digest = sha256.Sum256(fmt.Appendf(nil, "private-update-token\x00%x\x00%t", digest, *change.SupportsUpdateToken))
	}
	if source != nil {
		digest = sha256.Sum256(fmt.Appendf(nil, "claim\x00%x\x00%s\x00%d\x00%d", digest,
			source.RegistrationID, source.RegistrationVersion, source.OwnershipVersion))
	}
	replay, err := recordLARegistrationOperation(ctx, tx, tenantID, deviceID, change.OperationID, digest)
	if err != nil {
		return registration, err
	}

	var current TenantLiveActivityRegistration
	var currentToken string
	var invalidatedAt sql.NullTime
	var replayOperation any
	if replay {
		replayOperation = change.OperationID
	}
	err = tx.QueryRowContext(ctx, `
		SELECT id, provider_config_id, platform, token_type, registration_version,
		       invalidated_at IS NULL AND (expires_at IS NULL OR expires_at > statement_timestamp()),
		       supports_broadcast_channels, COALESCE(supports_update_token, supports_broadcast_channels), last_seen_at, invalidated_at, token
		FROM live_activity_tokens WHERE tenant_id = $1 AND device_id = $2 AND superseded_at IS NULL
		  AND (($4::uuid IS NULL AND id = $3) OR registration_operation_id = $4)
		FOR UPDATE
	`, tenantID, deviceID, expectedID.String(), replayOperation).Scan(&current.ID, &current.ProviderConfigID, &current.Provider, &current.Role,
		&current.RegistrationVersion, &current.Valid, &current.SupportsBroadcastChannels, &current.SupportsUpdateToken, &current.ConfirmedAt, &invalidatedAt, &currentToken)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return registration, fmt.Errorf("read current live activity registration: %w", err)
	}
	if current.Provider == model.APNS && current.Role == model.LiveActivityTokenTypeUpdate {
		return registration, ErrInvalidTenantResource
	}
	if replay {
		if errors.Is(err, sql.ErrNoRows) {
			return registration, ErrLiveActivityRegistrationConflict
		}
		current.ConfirmedAt, current.InvalidatedAt = current.ConfirmedAt.UTC(), invalidatedAt.Time.UTC()
		return current, nil
	}
	if current.ID != expectedID || current.RegistrationVersion != change.ExpectedRegistrationVersion ||
		current.RegistrationVersion == math.MaxInt64 ||
		(current.ID != uuid.Nil && !change.Disable && (current.Provider != registration.Provider || current.Role != change.Role)) {
		return registration, ErrLiveActivityRegistrationConflict
	}

	nextVersion := current.RegistrationVersion + 1
	rotating := false
	switch {
	case change.Disable:
		registration = current
		registration.Valid = false
		err = tx.QueryRowContext(ctx, `
			UPDATE live_activity_tokens
			SET invalidated_at = statement_timestamp(), registration_version = $4, registration_operation_id = $5
			WHERE tenant_id = $1 AND device_id = $2 AND id = $3
			RETURNING invalidated_at
		`, tenantID, deviceID, current.ID.String(), nextVersion, change.OperationID).Scan(&registration.InvalidatedAt)
	case current.ID != uuid.Nil && current.ProviderConfigID == change.ProviderConfigID && currentToken == token:
		if source != nil {
			return registration, ErrLiveActivityRegistrationConflict
		}
		registration = current
		registration.Valid = true

		err = tx.QueryRowContext(ctx, `
			UPDATE live_activity_tokens
			SET last_seen_at = statement_timestamp(), invalidated_at = NULL, expires_at = NULL,
			    registration_version = $4, registration_operation_id = $5, supports_broadcast_channels = $6, supports_update_token = $7
			WHERE tenant_id = $1 AND device_id = $2 AND id = $3
			RETURNING last_seen_at
		`, tenantID, deviceID, current.ID.String(), nextVersion, change.OperationID, change.SupportsBroadcastChannels, change.SupportsUpdateToken).
			Scan(&registration.ConfirmedAt)
	default:
		registration.ProviderConfigID = change.ProviderConfigID
		registration.Role = change.Role
		if source == nil {
			err = checkLAEndpointBinding(ctx, tx, tenantID, deviceID, registration, fingerprint[:], token)
		} else {
			err = retireLAClaimSource(ctx, tx, tenantID, sourceBinding, registration, *source, fingerprint[:], token)
		}
		if err != nil {
			return registration, err
		}
		rotating = current.ID != uuid.Nil
		if rotating {
			if _, err := tx.ExecContext(ctx, `
				UPDATE live_activity_tokens SET superseded_at = statement_timestamp()
				WHERE tenant_id = $1 AND device_id = $2 AND id = $3
			`, tenantID, deviceID, current.ID.String()); err != nil {
				return registration, fmt.Errorf("supersede live activity registration: %w", err)
			}
		}
		registration.ID, err = uuid.NewRandom()
		if err != nil {
			return registration, fmt.Errorf("generate live activity registration ID: %w", err)
		}
		registration.Valid = true

		err = tx.QueryRowContext(ctx, `
			INSERT INTO live_activity_tokens (
				id, tenant_id, device_id, provider_config_id, platform, token_type, token, token_fingerprint,
				registration_version, registration_operation_id, supports_broadcast_channels, supports_update_token, created_at, last_seen_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, statement_timestamp(), statement_timestamp())
			RETURNING last_seen_at
		`, registration.ID.String(), tenantID, deviceID, registration.ProviderConfigID, registration.Provider, registration.Role,
			token, fingerprint[:], nextVersion, change.OperationID, change.SupportsBroadcastChannels, change.SupportsUpdateToken).Scan(&registration.ConfirmedAt)
	}
	if err != nil {
		if constraint := laConstraint(err); constraint == "live_activity_tokens_current_endpoint_idx" || constraint == "live_activity_tokens_current_fcm_idx" {
			return TenantLiveActivityRegistration{}, ErrLiveActivityRegistrationConflict
		}
		return TenantLiveActivityRegistration{}, fmt.Errorf("write live activity registration: %w", err)
	}
	if !change.Disable {
		registration.SupportsBroadcastChannels = change.SupportsBroadcastChannels
		registration.SupportsUpdateToken = change.SupportsBroadcastChannels
		if change.SupportsUpdateToken != nil {
			registration.SupportsUpdateToken = *change.SupportsUpdateToken
		}
	}
	if rotating || change.Disable {
		var selectedID any
		if rotating && current.ProviderConfigID == registration.ProviderConfigID {
			selectedID = registration.ID.String()
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE device_live_activity_settings
			SET selected_start_registration_id = $4::text, auto_start_enabled = $4::text IS NOT NULL,
			    binding_version = binding_version + 1, last_operation_id = $5
			WHERE tenant_id = $1 AND device_id = $2 AND selected_start_registration_id = $3
		`, tenantID, deviceID, current.ID.String(), selectedID, change.OperationID); err != nil {
			return TenantLiveActivityRegistration{}, fmt.Errorf("update bindings for changed live activity registration: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return TenantLiveActivityRegistration{}, fmt.Errorf("commit live activity registration: %w", err)
	}
	registration.RegistrationVersion = nextVersion
	registration.ConfirmedAt, registration.InvalidatedAt = registration.ConfirmedAt.UTC(), registration.InvalidatedAt.UTC()
	return registration, nil
}

func lockLARegistrationDevice(ctx context.Context, tx *sql.Tx, tenantID, deviceID uuid.UUID, expectedOwnershipVersion int64) error {
	if deviceID == uuid.Nil || expectedOwnershipVersion < 1 {
		return ErrInvalidTenantResource
	}
	var origin string
	var retired bool
	var version int64
	err := tx.QueryRowContext(ctx, `
		SELECT origin, retired_at IS NOT NULL, ownership_version FROM tenant_devices
		WHERE tenant_id = $1 AND id = $2 FOR UPDATE
	`, tenantID, deviceID).Scan(&origin, &retired, &version)
	if err := checkPushRegistrationDevice(origin, retired, err); err != nil {
		return err
	}
	if version != expectedOwnershipVersion {
		return ErrInstallationOwnershipConflict
	}
	return nil
}

func recordLARegistrationOperation(ctx context.Context, tx *sql.Tx, tenantID, deviceID, operationID uuid.UUID, digest [32]byte) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING
	`, tenantID, deviceID, operationID, digest[:])
	if err != nil {
		return false, fmt.Errorf("record live activity operation: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return false, err
	}
	var previous []byte
	err = tx.QueryRowContext(ctx, `
		SELECT request_digest FROM tenant_push_registration_operations
		WHERE tenant_id = $1 AND device_id = $2 AND operation_id = $3
	`, tenantID, deviceID, operationID).Scan(&previous)
	if err != nil {
		return false, fmt.Errorf("read earlier live activity operation: %w", err)
	}
	if !bytes.Equal(previous, digest[:]) {
		return false, ErrLiveActivityRegistrationConflict
	}
	return true, nil
}
