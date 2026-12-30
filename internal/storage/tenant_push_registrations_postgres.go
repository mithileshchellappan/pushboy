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
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

const MaxPushRegistrationTokenBytes = 4096

type TenantPushRegistration struct {
	ID                  uuid.UUID      `json:"id"`
	ProviderConfigID    uuid.UUID      `json:"providerConfigId"`
	Provider            model.Platform `json:"provider"`
	RegistrationVersion int64          `json:"registrationVersion"`
	Valid               bool           `json:"valid"`
	ConfirmedAt         time.Time      `json:"confirmedAt,omitzero"`
	InvalidatedAt       time.Time      `json:"invalidatedAt,omitzero"`
	InvalidationReason  string         `json:"invalidationReason,omitempty"`
}

type TenantUserPushRegistration struct {
	TenantPushRegistration
	OwnershipVersion int64 `json:"ownershipVersion"`
}

type TenantPushRegistrationChange struct {
	OperationID                 uuid.UUID
	ProviderConfigID            uuid.UUID
	Token                       string
	ExpectedRegistrationID      *uuid.UUID
	ExpectedRegistrationVersion int64
}

var ErrPushRegistrationConflict = errors.New("push registration conflict")

func (s *PostgresStore) GetPushRegistration(ctx context.Context, tenantID, deviceID uuid.UUID) (TenantPushRegistration, error) {
	return getPushRegistration(ctx, s.db.QueryRowContext, tenantID, deviceID, nil)
}

func getPushRegistration(ctx context.Context, query func(context.Context, string, ...any) *sql.Row, tenantID, deviceID uuid.UUID, mobile *MobileAccess) (TenantPushRegistration, error) {
	var registration TenantPushRegistration
	var hash []byte
	var origin string
	var retired bool
	var id, providerConfigID uuid.NullUUID
	var confirmedAt, invalidatedAt sql.NullTime
	columns := `
		SELECT d.origin, d.retired_at IS NOT NULL, t.registration_id, t.provider_config_id,
		       COALESCE(t.platform, ''), COALESCE(t.registration_version, 0), COALESCE(NOT t.is_deleted, false),
		       t.registration_confirmed_at, t.invalidated_at, COALESCE(t.invalidation_reason, '')`
	dest := []any{&origin, &retired, &id, &providerConfigID, &registration.Provider,
		&registration.RegistrationVersion, &registration.Valid, &confirmedAt, &invalidatedAt, &registration.InvalidationReason}
	if mobile != nil {
		columns += ", d.mobile_credential_hash"
		dest = append(dest, &hash)
	}
	err := query(ctx, columns+`
		FROM devices d
		LEFT JOIN tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id AND t.superseded_at IS NULL
		WHERE d.tenant_id = $1 AND d.id = $2
	`, tenantID, deviceID).Scan(dest...)
	if mobile != nil {
		if err := verifyMobileCredential(hash, mobile.CredentialHash, err); err != nil {
			return TenantPushRegistration{}, err
		}
	}
	if err := checkPushRegistrationDevice(origin, retired, err); err != nil {
		return TenantPushRegistration{}, err
	}
	if !id.Valid {
		return TenantPushRegistration{}, Errors.NotFound
	}
	registration.ID, registration.ProviderConfigID = id.UUID, providerConfigID.UUID
	registration.ConfirmedAt, registration.InvalidatedAt = confirmedAt.Time.UTC(), invalidatedAt.Time.UTC()
	return registration, nil
}

func (s *PostgresStore) ListTenantUserPushRegistrations(ctx context.Context, tenantID, userUID uuid.UUID) ([]TenantUserPushRegistration, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT t.registration_id, t.provider_config_id, COALESCE(t.platform, ''), COALESCE(t.registration_version, 0),
		       COALESCE(d.ownership_version, 0), t.registration_confirmed_at
		FROM users u
		LEFT JOIN (devices d
			JOIN tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id
				AND t.superseded_at IS NULL AND NOT t.is_deleted)
			ON d.tenant_id = u.tenant_id AND d.user_uid = u.uid AND d.retired_at IS NULL
		WHERE u.tenant_id = $1 AND u.uid = $2 AND u.deleted_at IS NULL
		ORDER BY t.registration_id
	`, tenantID, userUID)
	if err != nil {
		return nil, fmt.Errorf("list tenant user push registrations: %w", err)
	}
	defer rows.Close()

	registrations := []TenantUserPushRegistration{}
	foundUser := false
	for rows.Next() {
		foundUser = true
		var id, providerConfigID uuid.NullUUID
		var confirmedAt sql.NullTime
		var registration TenantUserPushRegistration
		if err := rows.Scan(&id, &providerConfigID, &registration.Provider, &registration.RegistrationVersion,
			&registration.OwnershipVersion, &confirmedAt); err != nil {
			return nil, fmt.Errorf("scan tenant user push registration: %w", err)
		}
		if id.Valid {
			registration.ID, registration.ProviderConfigID = id.UUID, providerConfigID.UUID
			registration.Valid = true
			registration.ConfirmedAt = confirmedAt.Time.UTC()
			registrations = append(registrations, registration)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !foundUser {
		return nil, Errors.NotFound
	}
	return registrations, nil
}

func (s *PostgresStore) InvalidateTenantUserPushRegistration(ctx context.Context, tenantID, userUID, registrationID uuid.UUID, expectedOwnershipVersion, expectedRegistrationVersion int64) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin tenant push registration invalidation: %w", err)
	}
	defer tx.Rollback()

	var deviceID uuid.UUID
	var ownershipVersion int64
	err = tx.QueryRowContext(ctx, `
		SELECT d.id, d.ownership_version
		FROM tokens t
		JOIN devices d ON d.tenant_id = t.tenant_id AND d.id = t.device_id
		WHERE t.tenant_id = $1 AND t.registration_id = $3 AND t.superseded_at IS NULL AND NOT t.is_deleted
		  AND d.user_uid = $2 AND d.retired_at IS NULL
		FOR UPDATE OF d
	`, tenantID, userUID, registrationID).Scan(&deviceID, &ownershipVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return Errors.NotFound
	}
	if err != nil {
		return fmt.Errorf("lock tenant push registration installation: %w", err)
	}

	var registrationVersion int64
	err = tx.QueryRowContext(ctx, `
		SELECT registration_version FROM tokens
		WHERE tenant_id = $1 AND device_id = $2 AND registration_id = $3 AND superseded_at IS NULL AND NOT is_deleted
		FOR NO KEY UPDATE
	`, tenantID, deviceID, registrationID).Scan(&registrationVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return Errors.NotFound
	}
	if err != nil {
		return fmt.Errorf("lock tenant push registration: %w", err)
	}
	if ownershipVersion != expectedOwnershipVersion || registrationVersion != expectedRegistrationVersion {
		return ErrPushRegistrationConflict
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tokens SET is_deleted = true, invalidated_at = clock_timestamp(), invalidation_reason = 'backend_request'
		WHERE tenant_id = $1 AND device_id = $2 AND registration_id = $3
	`, tenantID, deviceID, registrationID); err != nil {
		return fmt.Errorf("invalidate tenant push registration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tenant push registration invalidation: %w", err)
	}
	return nil
}

func (s *PostgresStore) RegisterPush(ctx context.Context, tenantID, deviceID uuid.UUID, change TenantPushRegistrationChange) (TenantPushRegistration, error) {
	return s.registerPush(ctx, tenantID, deviceID, change, nil, nil)
}

func (s *PostgresStore) registerPush(ctx context.Context, tenantID, deviceID uuid.UUID, change TenantPushRegistrationChange, claim *TenantPushClaim, mobile *MobileAccess) (TenantPushRegistration, error) {
	if deviceID == uuid.Nil || change.OperationID == uuid.Nil || change.ProviderConfigID == uuid.Nil ||
		change.ExpectedRegistrationVersion < 0 ||
		(change.ExpectedRegistrationID == nil) != (change.ExpectedRegistrationVersion == 0) ||
		(change.ExpectedRegistrationID != nil && *change.ExpectedRegistrationID == uuid.Nil) ||
		len(change.Token) == 0 || len(change.Token) > MaxPushRegistrationTokenBytes || !utf8.ValidString(change.Token) || strings.ContainsRune(change.Token, 0) {
		return TenantPushRegistration{}, ErrInvalidTenantResource
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return TenantPushRegistration{}, fmt.Errorf("begin push registration: %w", err)
	}
	defer tx.Rollback()

	if mobile != nil {
		if err := checkMobileApp(ctx, tx, tenantID); err != nil {
			return TenantPushRegistration{}, err
		}
	}
	var sourceDeviceID uuid.UUID
	if claim != nil {
		sourceDeviceID, err = lockPushClaimInstallations(ctx, tx, tenantID, deviceID, change.ProviderConfigID, *claim, mobile)
	} else if mobile != nil {
		var hash []byte
		err = tx.QueryRowContext(ctx, `
			SELECT mobile_credential_hash FROM devices
			WHERE tenant_id = $1 AND id = $2 AND origin = 'registered' AND retired_at IS NULL FOR UPDATE
		`, tenantID, deviceID).Scan(&hash)
		err = verifyMobileCredential(hash, mobile.CredentialHash, err)
	} else {
		var origin string
		var retired bool
		err = tx.QueryRowContext(ctx, `
			SELECT origin, retired_at IS NOT NULL FROM devices WHERE tenant_id = $1 AND id = $2 FOR UPDATE
		`, tenantID, deviceID).Scan(&origin, &retired)
		err = checkPushRegistrationDevice(origin, retired, err)
	}
	if err != nil {
		return TenantPushRegistration{}, err
	}

	registration := TenantPushRegistration{ProviderConfigID: change.ProviderConfigID, Valid: true}
	err = tx.QueryRowContext(ctx, `SELECT provider FROM provider_configs WHERE tenant_id = $1 AND id = $2`,
		tenantID, change.ProviderConfigID).Scan(&registration.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantPushRegistration{}, Errors.NotFound
	}
	if err != nil {
		return TenantPushRegistration{}, fmt.Errorf("read push registration provider: %w", err)
	}
	token := change.Token
	if registration.Provider == model.APNS {
		if _, err := hex.DecodeString(token); err != nil {
			return TenantPushRegistration{}, ErrInvalidTenantResource
		}
		token = strings.ToLower(token)
	}
	fingerprint := sha256.Sum256([]byte(token))
	var expectedID uuid.UUID
	if change.ExpectedRegistrationID != nil {
		expectedID = *change.ExpectedRegistrationID
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s\x00%s",
		expectedID, change.ExpectedRegistrationVersion, change.ProviderConfigID, token))
	if claim != nil {
		digest = sha256.Sum256(fmt.Appendf(nil, "claim\x00%x\x00%d\x00%s\x00%d\x00%d",
			digest, claim.ExpectedOwnershipVersion, claim.Source.RegistrationID,
			claim.Source.RegistrationVersion, claim.Source.OwnershipVersion))
	}

	var current TenantPushRegistration
	var currentOperation uuid.UUID
	var currentFingerprint []byte
	var currentToken string
	var confirmedAt, invalidatedAt sql.NullTime
	err = tx.QueryRowContext(ctx, `
		SELECT registration_id, provider_config_id, platform, registration_version, NOT is_deleted,
		       registration_operation_id, token_fingerprint, token,
		       registration_confirmed_at, invalidated_at, COALESCE(invalidation_reason, '')
		FROM tokens WHERE tenant_id = $1 AND device_id = $2 AND superseded_at IS NULL FOR UPDATE
	`, tenantID, deviceID).Scan(&current.ID, &current.ProviderConfigID, &current.Provider, &current.RegistrationVersion,
		&current.Valid, &currentOperation, &currentFingerprint, &currentToken,
		&confirmedAt, &invalidatedAt, &current.InvalidationReason)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return TenantPushRegistration{}, fmt.Errorf("lock current push registration: %w", err)
	}

	var priorDigest []byte
	err = tx.QueryRowContext(ctx, `
		SELECT request_digest FROM push_registration_operations
		WHERE tenant_id = $1 AND device_id = $2 AND operation_id = $3
	`, tenantID, deviceID, change.OperationID).Scan(&priorDigest)
	if err == nil {
		if currentOperation == change.OperationID && current.RegistrationVersion-1 == change.ExpectedRegistrationVersion &&
			bytes.Equal(priorDigest, digest[:]) {
			current.ConfirmedAt, current.InvalidatedAt = confirmedAt.Time.UTC(), invalidatedAt.Time.UTC()
			return current, nil
		}
		return TenantPushRegistration{}, ErrPushRegistrationConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return TenantPushRegistration{}, fmt.Errorf("read push registration operation: %w", err)
	}
	if current.ID != expectedID || current.RegistrationVersion != change.ExpectedRegistrationVersion ||
		current.RegistrationVersion == math.MaxInt64 {
		return TenantPushRegistration{}, ErrPushRegistrationConflict
	}

	sameEndpoint := current.ProviderConfigID == change.ProviderConfigID && bytes.Equal(currentFingerprint, fingerprint[:])
	if sameEndpoint && currentToken != token {
		return TenantPushRegistration{}, ErrPushRegistrationConflict
	}
	if claim == nil {
		if err := checkPushEndpointBinding(ctx, tx, tenantID, deviceID, change.ProviderConfigID, fingerprint[:], token); err != nil {
			return TenantPushRegistration{}, err
		}
	} else {
		if err := invalidatePushClaimSource(ctx, tx, tenantID, sourceDeviceID, change.ProviderConfigID, claim.Source, fingerprint[:], token); err != nil {
			return TenantPushRegistration{}, err
		}
		if err := retireLegacyInstallationIfUnused(ctx, tx, tenantID, sourceDeviceID); err != nil {
			return TenantPushRegistration{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO push_registration_operations (tenant_id, device_id, operation_id, request_digest)
		VALUES ($1, $2, $3, $4)
	`, tenantID, deviceID, change.OperationID, digest[:]); err != nil {
		return TenantPushRegistration{}, fmt.Errorf("record push registration operation: %w", err)
	}
	registration.RegistrationVersion = current.RegistrationVersion + 1
	if sameEndpoint {
		registration.ID = current.ID
		err = tx.QueryRowContext(ctx, `
			UPDATE tokens SET registration_version = $3, registration_operation_id = $4, is_deleted = false,
			    registration_activation_version = CASE WHEN is_deleted THEN $3
			        ELSE COALESCE(registration_activation_version, registration_version) END,
			    registration_confirmed_at = clock_timestamp(), invalidated_at = NULL, invalidation_reason = NULL
			WHERE tenant_id = $1 AND registration_id = $2
			RETURNING registration_confirmed_at
		`, tenantID, registration.ID, registration.RegistrationVersion, change.OperationID).Scan(&registration.ConfirmedAt)
	} else {
		if current.ID != uuid.Nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tokens SET superseded_at = clock_timestamp() WHERE tenant_id = $1 AND registration_id = $2
			`, tenantID, current.ID); err != nil {
				return TenantPushRegistration{}, fmt.Errorf("supersede push registration: %w", err)
			}
		}
		registration.ID, err = uuid.NewRandom()
		if err != nil {
			return TenantPushRegistration{}, fmt.Errorf("generate push registration ID: %w", err)
		}
		tokenID, idErr := uuid.NewRandom()
		if idErr != nil {
			return TenantPushRegistration{}, fmt.Errorf("generate push token ID: %w", idErr)
		}
		err = tx.QueryRowContext(ctx, `
			INSERT INTO tokens (id, tenant_id, device_id, provider_config_id, registration_id, platform, token,
			    token_fingerprint, registration_version, registration_operation_id, created_at, registration_confirmed_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, statement_timestamp(), statement_timestamp())
			RETURNING registration_confirmed_at
		`, tokenID.String(), tenantID, deviceID, change.ProviderConfigID, registration.ID, registration.Provider, token,
			fingerprint[:], registration.RegistrationVersion, change.OperationID).Scan(&registration.ConfirmedAt)
	}
	if err != nil {
		var pgErr *pq.Error
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.Constraint == "tokens_active_endpoint_idx" {
			return TenantPushRegistration{}, ErrPushRegistrationConflict
		}
		return TenantPushRegistration{}, fmt.Errorf("write push registration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TenantPushRegistration{}, fmt.Errorf("commit push registration: %w", err)
	}
	registration.ConfirmedAt = registration.ConfirmedAt.UTC()
	return registration, nil
}

func checkPushRegistrationDevice(origin string, retired bool, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return Errors.NotFound
	}
	if err != nil {
		return fmt.Errorf("read push registration installation: %w", err)
	}
	if retired {
		return ErrTenantInstallationRetired
	}
	if origin != "registered" {
		return Errors.NotFound
	}
	return nil
}
