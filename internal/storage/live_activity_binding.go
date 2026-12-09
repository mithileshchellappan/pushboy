package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

type PrivateLAUpdateBinding struct {
	TenantID               uuid.UUID
	DeviceID               uuid.UUID
	OwnershipVersion       int64
	ExpectedBindingVersion int64
	ActivityID             string
	InstanceID             uuid.UUID
	RegistrationID         string
	Token                  string
	LocalActivityID        string
}

type PrivateLAUpdateBindingResult struct {
	BindingVersion int64
	RegistrationID string
}

func (s *PostgresStore) BindPrivateLAUpdate(ctx context.Context, req PrivateLAUpdateBinding) (PrivateLAUpdateBindingResult, error) {
	var result PrivateLAUpdateBindingResult
	if req.TenantID == uuid.Nil || req.DeviceID == uuid.Nil || req.InstanceID == uuid.Nil || req.OwnershipVersion < 1 ||
		req.ExpectedBindingVersion < 0 || !validTenantResourceText(req.ActivityID, 128) ||
		!validTenantResourceText(req.LocalActivityID, 256) || (req.RegistrationID == "") == (req.Token == "") {
		return result, ErrInvalidTenantResource
	}
	if req.Token != "" {
		if len(req.Token) > MaxPushRegistrationTokenBytes {
			return result, ErrInvalidTenantResource
		}
		if _, err := hex.DecodeString(req.Token); err != nil {
			return result, ErrInvalidTenantResource
		}
		req.Token = strings.ToLower(req.Token)
	} else {
		registrationID, err := uuid.Parse(req.RegistrationID)
		if err != nil || registrationID == uuid.Nil {
			return result, ErrInvalidTenantResource
		}
		req.RegistrationID = registrationID.String()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()

	var jobID string
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx, `
		SELECT j.id, j.expires_at FROM live_activity_jobs j
		WHERE j.tenant_id = $1 AND j.activity_id = $2 AND j.delivery_class = 'private' AND j.status = 'ACTIVE'
		    AND j.ending_at IS NULL AND j.expires_at > statement_timestamp() FOR UPDATE OF j`,
		req.TenantID, req.ActivityID).Scan(&jobID, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return result, Errors.NotFound
	}
	if err != nil {
		return result, err
	}

	var userUID uuid.UUID
	err = tx.QueryRowContext(ctx, `
		SELECT d.user_uid FROM tenant_devices d JOIN users u ON u.tenant_id = d.tenant_id AND u.uid = d.user_uid
		WHERE d.tenant_id = $1 AND d.id = $2 AND d.ownership_version = $3 AND d.origin = 'registered'
		    AND d.retired_at IS NULL AND u.deleted_at IS NULL
		    AND d.notification_permission IN ('authorized', 'provisional', 'ephemeral') FOR UPDATE OF d`,
		req.TenantID, req.DeviceID, req.OwnershipVersion).Scan(&userUID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, Errors.NotFound
	}
	if err != nil {
		return result, err
	}

	var bindingVersion int64
	var tokenID, localID string
	var platform model.Platform
	var providerConfigID uuid.UUID
	err = tx.QueryRowContext(ctx, `
		SELECT i.binding_version, COALESCE(i.update_token_id, ''), COALESCE(i.local_activity_id, ''),
		       i.platform, i.provider_config_id
		FROM live_activity_token_activities i
		JOIN live_activity_jobs j ON j.tenant_id = i.tenant_id AND j.id = i.job_id
		JOIN provider_configs p ON p.tenant_id = i.tenant_id AND p.id = i.provider_config_id AND p.provider = i.platform
		    AND p.enabled AND NOT p.authorization_failed
		JOIN tenants a ON a.id = i.tenant_id AND a.disabled_at IS NULL
		WHERE i.tenant_id = $1 AND i.job_id = $2 AND i.instance_id = $3 AND i.device_id = $4
		    AND i.ownership_version = $5 AND i.original_user_uid = $6 AND i.state IN ('start_requested', 'active')
		    AND j.expires_at > statement_timestamp()
		    AND (j.user_uid = i.original_user_uid OR EXISTS (
		        SELECT 1 FROM user_topic_subscriptions m
		        WHERE m.tenant_id = i.tenant_id AND m.user_uid = i.original_user_uid AND m.topic_id = j.tenant_topic_id
		            AND m.la_membership_id = i.membership_id
		        FOR SHARE OF m
		    ))
		    AND (i.state = 'active' OR EXISTS (
		        SELECT 1 FROM delivery_receipts r JOIN live_activity_dispatches d ON d.tenant_id = r.tenant_id
		            AND d.id = r.la_dispatch_id AND d.live_activity_job_id = j.id AND d.action = 'start'
		        JOIN device_live_activity_settings settings ON settings.tenant_id = i.tenant_id AND settings.device_id = i.device_id
		            AND settings.activity_type = j.activity_type AND settings.auto_start_enabled
		            AND settings.binding_version = r.la_binding_version AND settings.selected_start_registration_id = r.token_id
		        JOIN live_activity_tokens start_token ON start_token.tenant_id = i.tenant_id AND start_token.device_id = i.device_id
		            AND start_token.id = r.token_id
		            AND start_token.provider_config_id = i.provider_config_id AND start_token.platform = i.platform
		            AND ((i.platform = 'apns' AND start_token.token_type = 'start')
		                OR (i.platform = 'fcm' AND start_token.token_type = 'update'))
		            AND start_token.superseded_at IS NULL AND start_token.invalidated_at IS NULL
		            AND (start_token.expires_at IS NULL OR start_token.expires_at > statement_timestamp())
		        WHERE r.tenant_id = i.tenant_id AND r.la_instance_id = i.instance_id
		            AND r.la_admitted_at IS NOT NULL AND r.status IN ('SENDING', 'SUCCESS', 'UNKNOWN')
		            AND r.provider_config_id = p.id AND r.credential_version = p.credential_version
		        FOR SHARE OF r, settings, start_token
		    ))
		FOR UPDATE OF i FOR SHARE OF p, a`, req.TenantID, jobID, req.InstanceID, req.DeviceID, req.OwnershipVersion,
		userUID).Scan(&bindingVersion, &tokenID, &localID, &platform, &providerConfigID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, Errors.NotFound
	}
	if err != nil {
		return result, err
	}
	if (platform == model.APNS) != (req.Token != "") {
		return result, ErrInvalidTenantResource
	}

	var matches bool
	if platform == model.APNS {
		if tokenID != "" {
			err = tx.QueryRowContext(ctx, `
				SELECT token COLLATE "C" = $3 AND superseded_at IS NULL AND invalidated_at IS NULL
				       AND (expires_at IS NULL OR expires_at > statement_timestamp())
				FROM live_activity_tokens WHERE tenant_id = $1 AND id = $2`,
				req.TenantID, tokenID, req.Token).Scan(&matches)
		}
	} else {
		err = tx.QueryRowContext(ctx, `
			SELECT true FROM live_activity_tokens WHERE tenant_id = $1 AND device_id = $2 AND id = $3
			    AND provider_config_id = $4 AND platform = 'fcm' AND token_type = 'update'
			    AND superseded_at IS NULL AND invalidated_at IS NULL AND (expires_at IS NULL OR expires_at > statement_timestamp())`,
			req.TenantID, req.DeviceID, req.RegistrationID, providerConfigID).Scan(&matches)
		matches = matches && tokenID == req.RegistrationID
	}
	if errors.Is(err, sql.ErrNoRows) {
		return result, Errors.NotFound
	}
	if err != nil {
		return result, err
	}

	if matches && localID == req.LocalActivityID {
		return PrivateLAUpdateBindingResult{BindingVersion: bindingVersion, RegistrationID: tokenID}, tx.Commit()
	}
	if bindingVersion != req.ExpectedBindingVersion || bindingVersion == math.MaxInt64 ||
		(localID != "" && localID != req.LocalActivityID) {
		return result, Errors.Conflict
	}

	nextID := req.RegistrationID
	if platform == model.APNS {
		nextID, err = registerPrivateAPNsUpdate(ctx, tx, req, providerConfigID, tokenID, bindingVersion+1, expiresAt)
		if err != nil {
			return result, err
		}
	}
	err = tx.QueryRowContext(ctx, `
		UPDATE live_activity_token_activities
		SET state = 'active', update_token_id = $3, local_activity_id = $4,
		    binding_version = binding_version + 1, last_seen_at = now()
		WHERE tenant_id = $1 AND instance_id = $2 RETURNING binding_version`,
		req.TenantID, req.InstanceID, nextID, req.LocalActivityID).Scan(&bindingVersion)
	switch laConstraint(err) {
	case "live_activity_token_activities_apns_idx", "live_activity_token_activities_local_idx":
		return result, Errors.Conflict
	}
	if err != nil {
		return result, err
	}
	return PrivateLAUpdateBindingResult{BindingVersion: bindingVersion, RegistrationID: nextID}, tx.Commit()
}

func registerPrivateAPNsUpdate(ctx context.Context, tx *sql.Tx, req PrivateLAUpdateBinding, route uuid.UUID, oldID string, version int64, expiry time.Time) (string, error) {
	fingerprint := sha256.Sum256([]byte(req.Token))
	var inUse bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM live_activity_tokens
		    WHERE tenant_id = $1 AND provider_config_id = $2 AND token_type = 'update'
		        AND token_fingerprint = $3 AND superseded_at IS NULL AND id <> $4
		)`, req.TenantID, route, fingerprint[:], oldID).Scan(&inUse)
	if err != nil {
		return "", err
	}
	if inUse {
		return "", Errors.Conflict
	}

	if oldID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE live_activity_tokens SET token = '', token_fingerprint = NULL, registration_operation_id = NULL,
			    superseded_at = COALESCE(superseded_at, statement_timestamp()),
			    invalidated_at = COALESCE(invalidated_at, statement_timestamp())
			WHERE tenant_id = $1 AND device_id = $2 AND id = $3 AND platform = 'apns' AND token_type = 'update'`,
			req.TenantID, req.DeviceID, oldID); err != nil {
			return "", err
		}
	}
	id, operationID := uuid.NewString(), uuid.New()
	digest := sha256.Sum256([]byte("private-apns-update\x00" + req.InstanceID.String() + "\x00" + req.Token))
	if _, err := recordLARegistrationOperation(ctx, tx, req.TenantID, req.DeviceID, operationID, digest); err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO live_activity_tokens (
		    id, tenant_id, device_id, provider_config_id, platform, token_type, token, token_fingerprint,
		    registration_version, registration_operation_id, created_at, last_seen_at, expires_at
		) VALUES ($1, $2, $3, $4, 'apns', 'update', $5, $6, $7, $8, statement_timestamp(), statement_timestamp(),
		    LEAST($9::timestamptz, statement_timestamp() + INTERVAL '8 hours'))`,
		id, req.TenantID, req.DeviceID, route, req.Token, fingerprint[:], version, operationID, expiry)
	if laConstraint(err) == "live_activity_tokens_current_endpoint_idx" {
		return "", Errors.Conflict
	}
	return id, err
}
