package storage

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	AdminViewerRole  = "viewer"
	AdminManagerRole = "admin"
)

var ErrInvalidAdminLogin = errors.New("invalid operator login")

type AdminTenant struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Role string    `json:"role"`
}

func (s *PostgresStore) BootstrapAdminOperator(ctx context.Context, name string, tenantID uuid.UUID, role string, handoff func(string) error) error {
	if !validAdminName(name) || handoff == nil || tenantID == uuid.Nil {
		return errors.New("operator bootstrap requires a name of 1 to 160 bytes, a tenant UUID and a credential handoff")
	}
	if role != AdminViewerRole && role != AdminManagerRole {
		return errors.New("operator role must be admin or viewer")
	}
	login, digest, err := generateAdminSecret()
	if err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin operator bootstrap: %w", err)
	}
	defer tx.Rollback()

	var enabledTenant uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT id FROM tenants WHERE id = $1 AND disabled_at IS NULL FOR SHARE`, tenantID).Scan(&enabledTenant)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("tenant does not exist or is disabled")
	}
	if err != nil {
		return fmt.Errorf("check operator tenant: %w", err)
	}

	var createdName string
	err = tx.QueryRowContext(ctx, `INSERT INTO admin_operators (name, login_digest) VALUES ($1, $2)
		ON CONFLICT DO NOTHING RETURNING name`, name, digest[:]).Scan(&createdName)
	created := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("create operator: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO admin_tenant_memberships (operator_name, tenant_id, role) VALUES ($1, $2, $3)
		ON CONFLICT (operator_name, tenant_id) DO UPDATE SET role = EXCLUDED.role`, name, tenantID, role); err != nil {
		return fmt.Errorf("grant operator membership: %w", err)
	}
	if created {
		if err := handoff(login); err != nil {
			return fmt.Errorf("hand off operator login credential: %w", err)
		}
	}
	return tx.Commit()
}

func (s *PostgresStore) RevokeAdminMembership(ctx context.Context, name string, tenantID uuid.UUID) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM admin_tenant_memberships WHERE operator_name = $1 AND tenant_id = $2`, name, tenantID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

func (s *PostgresStore) RotateAdminLogin(ctx context.Context, name string, handoff func(string) error) error {
	if !validAdminName(name) || handoff == nil {
		return errors.New("operator rotation requires a name of 1 to 160 bytes and a credential handoff")
	}
	login, digest, err := generateAdminSecret()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var updatedName string
	err = tx.QueryRowContext(ctx, `UPDATE admin_operators SET login_digest = $2, session_digest = NULL, session_expires_at = NULL
		WHERE name = $1 RETURNING name`, name, digest[:]).Scan(&updatedName)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("operator does not exist")
	}
	if err != nil {
		return fmt.Errorf("rotate operator login credential: %w", err)
	}
	if err := handoff(login); err != nil {
		return fmt.Errorf("hand off operator login credential: %w", err)
	}
	return tx.Commit()
}

func (s *PostgresStore) StartAdminSession(ctx context.Context, name, login string, lifetimeSeconds int) (string, error) {
	digest, ok := adminSecretDigest(login)
	if !ok || !validAdminName(name) {
		return "", ErrInvalidAdminLogin
	}
	var stored []byte
	err := s.db.QueryRowContext(ctx, `SELECT login_digest FROM admin_operators WHERE name = $1`, name).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidAdminLogin
	}
	if err != nil {
		return "", fmt.Errorf("look up operator login: %w", err)
	}
	if subtle.ConstantTimeCompare(stored, digest[:]) != 1 {
		return "", ErrInvalidAdminLogin
	}

	session, sessionDigest, err := generateAdminSecret()
	if err != nil {
		return "", err
	}
	var updatedName string
	err = s.db.QueryRowContext(ctx, `UPDATE admin_operators SET session_digest = $3,
		session_expires_at = statement_timestamp() + $4 * interval '1 second'
		WHERE name = $1 AND login_digest = $2 RETURNING name`, name, stored, sessionDigest[:], lifetimeSeconds).Scan(&updatedName)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidAdminLogin
	}
	if err != nil {
		return "", fmt.Errorf("start operator session: %w", err)
	}
	return session, nil
}

func (s *PostgresStore) EndAdminSession(ctx context.Context, session string) error {
	digest, ok := adminSecretDigest(session)
	if !ok {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE admin_operators SET session_digest = NULL, session_expires_at = NULL WHERE session_digest = $1`, digest[:])
	return err
}

func (s *PostgresStore) AuthenticateAdminSession(ctx context.Context, session string) (string, error) {
	digest, ok := adminSecretDigest(session)
	if !ok {
		return "", ErrInvalidAdminLogin
	}
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM admin_operators WHERE session_digest = $1
		AND session_expires_at > statement_timestamp()`, digest[:]).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrInvalidAdminLogin
	}
	return name, err
}

func (s *PostgresStore) ListAdminTenants(ctx context.Context, name string) ([]AdminTenant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.name, m.role FROM admin_tenant_memberships m
		JOIN tenants t ON t.id = m.tenant_id WHERE m.operator_name = $1 AND t.disabled_at IS NULL ORDER BY t.name`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	memberships := make([]AdminTenant, 0)
	for rows.Next() {
		var membership AdminTenant
		if err := rows.Scan(&membership.ID, &membership.Name, &membership.Role); err != nil {
			return nil, err
		}
		memberships = append(memberships, membership)
	}
	return memberships, rows.Err()
}

func (s *PostgresStore) AdminTenantRole(ctx context.Context, name string, tenantID uuid.UUID) (string, error) {
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT m.role FROM admin_tenant_memberships m JOIN tenants t ON t.id = m.tenant_id
		WHERE m.operator_name = $1 AND t.id = $2 AND t.disabled_at IS NULL`, name, tenantID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Errors.NotFound
	}
	return role, err
}

func validAdminName(name string) bool {
	return len(name) > 0 && len(name) <= 160 && strings.TrimSpace(name) == name && utf8.ValidString(name) && !strings.ContainsRune(name, 0)
}

func generateAdminSecret() (string, [sha256.Size]byte, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", [sha256.Size]byte{}, fmt.Errorf("generate operator credential: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(secret[:]), sha256.Sum256(secret[:]), nil
}

func adminSecretDigest(secret string) ([sha256.Size]byte, bool) {
	if len(secret) != base64.RawURLEncoding.EncodedLen(32) {
		return [sha256.Size]byte{}, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(secret)
	if err != nil || len(decoded) != 32 {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(decoded), true
}

type AdminServerKey struct {
	ID        uuid.UUID  `json:"id"`
	Scopes    []string   `json:"scopes"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
}

func (s *PostgresStore) ListAdminServerKeys(ctx context.Context, tenantID uuid.UUID) ([]AdminServerKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, scopes, created_at, expires_at, revoked_at
		FROM tenant_api_keys WHERE tenant_id = $1 ORDER BY created_at DESC, id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]AdminServerKey, 0)
	for rows.Next() {
		var key AdminServerKey
		if err := rows.Scan(&key.ID, pq.Array(&key.Scopes), &key.CreatedAt, &key.ExpiresAt, &key.RevokedAt); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}
