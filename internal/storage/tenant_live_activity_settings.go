package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

func validLAActivityType(activityType string) bool {
	return activityType != "" && activityType == strings.TrimSpace(activityType) &&
		utf8.ValidString(activityType) && utf8.RuneCountInString(activityType) <= 128 &&
		strings.IndexFunc(activityType, unicode.IsControl) == -1
}

func (s *PostgresStore) GetLiveActivitySetting(ctx context.Context, tenantID, deviceID uuid.UUID, activityType string) (TenantLiveActivitySetting, error) {
	if !validLAActivityType(activityType) {
		return TenantLiveActivitySetting{}, ErrInvalidTenantResource
	}
	return readLiveActivitySetting(ctx, s.db, tenantID, deviceID, activityType)
}

func readLiveActivitySetting(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, tenantID, deviceID uuid.UUID, activityType string) (TenantLiveActivitySetting, error) {
	var origin string
	var retired bool
	var selectedID uuid.NullUUID
	setting := TenantLiveActivitySetting{ActivityType: activityType}
	err := db.QueryRowContext(ctx, `
		SELECT d.origin, d.retired_at IS NOT NULL, COALESCE(s.auto_start_enabled, false),
		       COALESCE(s.binding_version, 0), s.selected_start_registration_id,
               COALESCE(s.auto_start_enabled AND d.notification_permission IN ('authorized', 'provisional', 'ephemeral')
                    AND t.id IS NOT NULL AND p.enabled AND NOT p.authorization_failed AND a.disabled_at IS NULL, false)
		FROM tenant_devices d
		LEFT JOIN device_live_activity_settings s
		  ON s.tenant_id = d.tenant_id AND s.device_id = d.id AND s.activity_type = $3 AND d.origin = 'registered'
		LEFT JOIN live_activity_tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id AND t.id = s.selected_start_registration_id
            AND t.superseded_at IS NULL AND t.invalidated_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > statement_timestamp())
            AND ((t.platform = 'apns' AND t.token_type = 'start') OR (t.platform = 'fcm' AND t.token_type = 'update'))
        LEFT JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
        JOIN tenants a ON a.id = d.tenant_id
        WHERE d.tenant_id = $1 AND d.id = $2
	`, tenantID, deviceID, activityType).Scan(&origin, &retired, &setting.AutoStartEnabled, &setting.BindingVersion, &selectedID, &setting.AutoStartAvailable)
	if err := checkPushRegistrationDevice(origin, retired, err); err != nil {
		return TenantLiveActivitySetting{}, err
	}
	if selectedID.Valid {
		setting.SelectedStartRegistrationID = &selectedID.UUID
	}
	return setting, nil
}

func (s *PostgresStore) UpdateLiveActivitySetting(ctx context.Context, tenantID, deviceID uuid.UUID, activityType string, change TenantLiveActivitySettingChange) (TenantLiveActivitySetting, error) {
	if !validLAActivityType(activityType) || change.OperationID == uuid.Nil || change.ExpectedBindingVersion < 0 ||
		change.AutoStartEnabled != (change.SelectedStartRegistrationID != nil) ||
		(change.SelectedStartRegistrationID != nil && *change.SelectedStartRegistrationID == uuid.Nil) {
		return TenantLiveActivitySetting{}, ErrInvalidTenantResource
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantLiveActivitySetting{}, fmt.Errorf("begin live activity setting update: %w", err)
	}
	defer tx.Rollback()
	if err := lockLARegistrationDevice(ctx, tx, tenantID, deviceID, change.ExpectedOwnershipVersion); err != nil {
		return TenantLiveActivitySetting{}, err
	}

	var selectedID string
	var selected any
	if change.SelectedStartRegistrationID != nil {
		selectedID = change.SelectedStartRegistrationID.String()
		selected = selectedID
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "live-activity-setting\x00%d\x00%s\x00%d\x00%t\x00%s",
		change.ExpectedOwnershipVersion, activityType, change.ExpectedBindingVersion, change.AutoStartEnabled, selectedID))
	replay, err := recordLARegistrationOperation(ctx, tx, tenantID, deviceID, change.OperationID, digest)
	if err != nil {
		return TenantLiveActivitySetting{}, err
	}

	var currentVersion int64
	var currentOperation uuid.UUID
	err = tx.QueryRowContext(ctx, `
		SELECT binding_version, last_operation_id FROM device_live_activity_settings
		WHERE tenant_id = $1 AND device_id = $2 AND activity_type = $3
	`, tenantID, deviceID, activityType).Scan(&currentVersion, &currentOperation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return TenantLiveActivitySetting{}, fmt.Errorf("read current live activity setting: %w", err)
	}
	if replay {
		if currentOperation != change.OperationID || currentVersion-1 != change.ExpectedBindingVersion {
			return TenantLiveActivitySetting{}, ErrLiveActivityRegistrationConflict
		}
		return readLiveActivitySetting(ctx, tx, tenantID, deviceID, activityType)
	}
	if currentVersion != change.ExpectedBindingVersion || currentVersion == math.MaxInt64 {
		return TenantLiveActivitySetting{}, ErrLiveActivityRegistrationConflict
	}

	if change.AutoStartEnabled {
		var startCapable bool
		err := tx.QueryRowContext(ctx, `
			SELECT (platform = 'apns' AND token_type = 'start') OR (platform = 'fcm' AND token_type = 'update')
			FROM live_activity_tokens
			WHERE tenant_id = $1 AND device_id = $2 AND id = $3
			  AND superseded_at IS NULL AND invalidated_at IS NULL
			  AND (expires_at IS NULL OR expires_at > statement_timestamp())
			FOR UPDATE
		`, tenantID, deviceID, selectedID).Scan(&startCapable)
		if errors.Is(err, sql.ErrNoRows) {
			return TenantLiveActivitySetting{}, Errors.NotFound
		}
		if err != nil {
			return TenantLiveActivitySetting{}, fmt.Errorf("read live activity start registration: %w", err)
		}
		if !startCapable {
			return TenantLiveActivitySetting{}, ErrInvalidTenantResource
		}
	}
	currentVersion++
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO device_live_activity_settings
		    (tenant_id, device_id, activity_type, auto_start_enabled, selected_start_registration_id, binding_version, last_operation_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (tenant_id, device_id, activity_type) DO UPDATE
		SET auto_start_enabled = EXCLUDED.auto_start_enabled,
		    selected_start_registration_id = EXCLUDED.selected_start_registration_id,
		    binding_version = EXCLUDED.binding_version,
		    last_operation_id = EXCLUDED.last_operation_id
	`, tenantID, deviceID, activityType, change.AutoStartEnabled, selected, currentVersion, change.OperationID); err != nil {
		return TenantLiveActivitySetting{}, fmt.Errorf("write live activity setting: %w", err)
	}
	setting, err := readLiveActivitySetting(ctx, tx, tenantID, deviceID, activityType)
	if err != nil {
		return TenantLiveActivitySetting{}, err
	}
	if err := tx.Commit(); err != nil {
		return TenantLiveActivitySetting{}, fmt.Errorf("commit live activity setting: %w", err)
	}
	return setting, nil
}
