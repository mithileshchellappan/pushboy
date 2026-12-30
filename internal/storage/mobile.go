package storage

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"slices"

	"github.com/google/uuid"
)

type MobileAccess struct {
	AppKey         uuid.UUID
	DeviceID       uuid.UUID
	CredentialHash [sha256.Size]byte
	SourceHash     [sha256.Size]byte
}

type MobileInstallation struct {
	TenantInstallation
	Kind string `json:"kind"`
}

var (
	ErrMobileAccess      = errors.New("mobile access denied")
	ErrMobileUnavailable = errors.New("mobile app unavailable")
)

func (s *PostgresStore) SetMobileEnabled(ctx context.Context, actor ServerKeyAccess, enabled bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := authorizeMobileManagement(ctx, tx, actor); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tenants SET mobile_enabled = $2 WHERE id = $1`, actor.TenantID, enabled); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) RevokeMobileCredential(ctx context.Context, actor ServerKeyAccess, deviceID uuid.UUID) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockEnrollment(ctx, tx, actor.TenantID, deviceID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE devices SET mobile_enrollment_id = NULL, mobile_credential_hash = NULL
		WHERE tenant_id = $1 AND id = $2 AND mobile_credential_hash IS NOT NULL`, actor.TenantID, deviceID); err != nil {
		return err
	}
	if err := authorizeMobileManagement(ctx, tx, actor); err != nil {
		return err
	}
	return tx.Commit()
}

func authorizeMobileManagement(ctx context.Context, tx *sql.Tx, actor ServerKeyAccess) error {
	auth, err := lockKeyManagement(ctx, tx, actor)
	if err != nil {
		return err
	}
	if !slices.Contains(auth.scopes, "devices:write") {
		return ErrInsufficientKeyScope
	}
	return nil
}

func checkMobileApp(ctx context.Context, tx *sql.Tx, appKey uuid.UUID) error {
	var enabled bool
	err := tx.QueryRowContext(ctx, `
		SELECT mobile_enabled FROM tenants WHERE id = $1 AND disabled_at IS NULL`, appKey).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !enabled {
		return ErrMobileUnavailable
	}
	return err
}

func (s *PostgresStore) MobileInstallation(ctx context.Context, access MobileAccess, operationID uuid.UUID, os *string) (MobileInstallation, bool, error) {
	var device MobileInstallation
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return device, false, err
	}
	defer tx.Rollback()
	if err := checkMobileApp(ctx, tx, access.AppKey); err != nil {
		return device, false, err
	}
	if operationID != uuid.Nil {
		if err := lockEnrollment(ctx, tx, access.AppKey, access.DeviceID); err != nil {
			return device, false, err
		}
	}

	var enrolled uuid.NullUUID
	var hash []byte
	device.ID = access.DeviceID
	err = tx.QueryRowContext(ctx, `
		SELECT d.user_uid, d.ownership_version, u.kind, d.mobile_enrollment_id,
		       CASE WHEN d.retired_at IS NULL AND u.deleted_at IS NULL THEN d.mobile_credential_hash END
		FROM devices d JOIN users u ON u.tenant_id = d.tenant_id AND u.uid = d.user_uid
		WHERE d.tenant_id = $1 AND d.id = $2`, access.AppKey, device.ID).
		Scan(&device.UID, &device.OwnershipVersion, &device.Kind, &enrolled, &hash)
	if errors.Is(err, sql.ErrNoRows) && operationID != uuid.Nil {
		device.Kind = "anonymous"
		device.UID, err = createInstallationOwner(ctx, tx, access.AppKey, device.Kind)
		if err != nil {
			return MobileInstallation{}, false, err
		}
		err = tx.QueryRowContext(ctx, `
			INSERT INTO devices (tenant_id, id, user_uid, origin, last_seen_at, mobile_enrollment_id, mobile_credential_hash, os)
			VALUES ($1, $2, $3, 'registered', clock_timestamp(), $4, $5, $6)
			RETURNING ownership_version`, access.AppKey, device.ID, device.UID, operationID, access.CredentialHash[:], os).
			Scan(&device.OwnershipVersion)
		if err != nil {
			return MobileInstallation{}, false, err
		}
		return device, true, tx.Commit()
	}
	if err := verifyMobileCredential(hash, access.CredentialHash, err); err != nil {
		return MobileInstallation{}, false, err
	}
	if operationID != uuid.Nil && enrolled.UUID != operationID {
		return MobileInstallation{}, false, ErrMobileAccess
	}
	return device, false, nil
}

func verifyMobileCredential(hash []byte, expected [sha256.Size]byte, err error) error {
	if errors.Is(err, sql.ErrNoRows) || err == nil && len(hash) == 0 {
		return ErrTenantInstallationRetired
	}
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(hash, expected[:]) != 1 {
		return ErrMobileAccess
	}
	return nil
}

func (s *PostgresStore) GetMobilePushRegistration(ctx context.Context, access MobileAccess) (TenantPushRegistration, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantPushRegistration{}, err
	}
	defer tx.Rollback()
	if err := checkMobileApp(ctx, tx, access.AppKey); err != nil {
		return TenantPushRegistration{}, err
	}
	return getPushRegistration(ctx, tx.QueryRowContext, access.AppKey, access.DeviceID, &access)
}

func (s *PostgresStore) RegisterMobilePush(ctx context.Context, access MobileAccess, change TenantPushRegistrationChange, claim *TenantPushClaim) (TenantPushRegistration, error) {
	return s.registerPush(ctx, access.AppKey, access.DeviceID, change, claim, &access)
}
