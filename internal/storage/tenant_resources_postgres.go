package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

type TenantUser struct {
	UID  uuid.UUID `json:"uid"`
	Kind string    `json:"kind"`
}

type TenantUserIdentity struct {
	Namespace  string `json:"namespace"`
	ExternalID string `json:"externalId"`
}

type TenantUserProperties struct {
	Traits      json.RawMessage `json:"traits"`
	Preferences json.RawMessage `json:"preferences"`
}

var ErrInvalidTenantResource = errors.New("invalid tenant resource")

func validTenantResourceText(value string, maxRunes int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) &&
		strings.TrimSpace(value) != "" && utf8.RuneCountInString(value) <= maxRunes
}

func validateTenantUserIdentity(identity TenantUserIdentity) error {
	if !validTenantResourceText(identity.Namespace, 128) || strings.EqualFold(identity.Namespace, "legacy") {
		return fmt.Errorf("%w: invalid identity namespace", ErrInvalidTenantResource)
	}
	if !validTenantResourceText(identity.ExternalID, 512) {
		return fmt.Errorf("%w: invalid external ID", ErrInvalidTenantResource)
	}
	return nil
}

func (s *PostgresStore) CreateTenantUser(ctx context.Context, tenantID uuid.UUID, identity *TenantUserIdentity, requestID *uuid.UUID) (TenantUser, error) {
	kind := "anonymous"
	if identity != nil {
		if err := validateTenantUserIdentity(*identity); err != nil {
			return TenantUser{}, err
		}
		kind = "identified"
	}

	var requestDigest any
	if requestID != nil {
		payload := kind
		if identity != nil {
			payload += "\x00" + identity.Namespace + "\x00" + identity.ExternalID
		}
		digest := sha256.Sum256([]byte(payload))
		requestDigest = digest[:]
	}

	uid, err := uuid.NewRandom()
	if err != nil {
		return TenantUser{}, fmt.Errorf("generate user UID: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return TenantUser{}, fmt.Errorf("begin tenant user creation: %w", err)
	}
	defer tx.Rollback()

	for {
		err = tx.QueryRowContext(ctx, `
			INSERT INTO users (tenant_id, uid, kind, creation_request_id, creation_request_digest)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (tenant_id, creation_request_id) WHERE creation_request_id IS NOT NULL DO NOTHING
			RETURNING uid`, tenantID, uid, kind, requestID, requestDigest).Scan(&uid)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return TenantUser{}, fmt.Errorf("create tenant user: %w", err)
		}

		var matches bool
		err = tx.QueryRowContext(ctx, `
			SELECT uid, creation_request_digest = $3 FROM users
			WHERE tenant_id = $1 AND creation_request_id = $2 AND deleted_at IS NULL
			FOR KEY SHARE`,
			tenantID, requestID, requestDigest).Scan(&uid, &matches)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return TenantUser{}, fmt.Errorf("get tenant user creation replay: %w", err)
		case !matches:
			return TenantUser{}, Errors.AlreadyExists
		default:
			return TenantUser{UID: uid, Kind: kind}, nil
		}
	}
	if identity != nil {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO tenant_user_identities (tenant_id, user_uid, namespace, external_id)
			VALUES ($1, $2, $3, $4)`, tenantID, uid, identity.Namespace, identity.ExternalID)
		if err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				return TenantUser{}, Errors.AlreadyExists
			}
			return TenantUser{}, fmt.Errorf("create tenant user identity: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return TenantUser{}, fmt.Errorf("commit tenant user creation: %w", err)
	}

	return TenantUser{UID: uid, Kind: kind}, nil
}

func (s *PostgresStore) LinkTenantUserIdentity(ctx context.Context, tenantID, uid uuid.UUID, identity TenantUserIdentity) error {
	if err := validateTenantUserIdentity(identity); err != nil {
		return err
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin tenant user identity link: %w", err)
	}
	defer tx.Rollback()

	var kind string
	err = tx.QueryRowContext(ctx, `SELECT kind FROM users WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL FOR UPDATE`, tenantID, uid).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return Errors.NotFound
	}
	if err != nil {
		return fmt.Errorf("lock tenant user for identity link: %w", err)
	}
	if kind != "identified" {
		return Errors.Conflict
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO tenant_user_identities (tenant_id, user_uid, namespace, external_id)
		SELECT $1, $2, $3, $4
		WHERE EXISTS (SELECT 1 FROM tenant_user_identities WHERE tenant_id = $1 AND user_uid = $2)
		ON CONFLICT (tenant_id, namespace, external_id) DO NOTHING
	`, tenantID, uid, identity.Namespace, identity.ExternalID); err != nil {
		return fmt.Errorf("link tenant user identity: %w", err)
	}

	owner, err := resolveTenantUserIdentity(ctx, tx, tenantID, &identity)
	if err != nil {
		return err
	}
	if owner == uuid.Nil || owner != uid {
		return Errors.Conflict
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tenant user identity link: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetTenantUser(ctx context.Context, tenantID, uid uuid.UUID) (TenantUser, error) {
	user := TenantUser{UID: uid}
	err := s.db.QueryRowContext(ctx, `SELECT kind FROM users WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL`, tenantID, uid).Scan(&user.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantUser{}, Errors.NotFound
	}
	if err != nil {
		return TenantUser{}, fmt.Errorf("get tenant user: %w", err)
	}
	return user, nil
}

func (s *PostgresStore) GetTenantUserProperties(ctx context.Context, tenantID, uid uuid.UUID) (TenantUserProperties, error) {
	var properties TenantUserProperties
	err := s.db.QueryRowContext(ctx, `
		SELECT traits, preferences FROM users WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL`,
		tenantID, uid,
	).Scan(&properties.Traits, &properties.Preferences)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantUserProperties{}, Errors.NotFound
	}
	if err != nil {
		return TenantUserProperties{}, fmt.Errorf("get tenant user properties: %w", err)
	}
	return properties, nil
}

func validTenantUserPropertyNumberExpansion(document json.RawMessage) bool {
	if !bytes.ContainsAny(document, "eE") {
		return true
	}

	remaining := 8192
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err != nil {
			return errors.Is(err, io.EOF)
		}
		number, ok := token.(json.Number)
		if !ok {
			continue
		}
		marker := strings.IndexAny(string(number), "eE")
		if marker < 0 {
			continue
		}
		exponent, err := strconv.Atoi(string(number[marker+1:]))
		if err != nil {
			return false
		}
		switch {
		case exponent < 0:
			remaining += exponent
		case exponent > marker && strings.Trim(string(number[:marker]), "-0.") != "":
			remaining -= exponent - marker
		}
		if remaining < 0 {
			return false
		}
	}
}

func (s *PostgresStore) UpdateTenantUserProperties(ctx context.Context, tenantID, uid uuid.UUID, properties TenantUserProperties) error {
	if (properties.Traits == nil && properties.Preferences == nil) ||
		!validTenantUserPropertyNumberExpansion(properties.Traits) ||
		!validTenantUserPropertyNumberExpansion(properties.Preferences) {
		return ErrInvalidTenantResource
	}

	traits := sql.NullString{String: string(properties.Traits), Valid: properties.Traits != nil}
	preferences := sql.NullString{String: string(properties.Preferences), Valid: properties.Preferences != nil}
	result, err := s.db.ExecContext(ctx, `
		UPDATE users
		SET traits = COALESCE($3::jsonb, traits), preferences = COALESCE($4::jsonb, preferences)
		WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL`, tenantID, uid, traits, preferences)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) {
			switch pqErr.Code {
			case "22P02", "22P05", "22003", "22021":
				return ErrInvalidTenantResource
			case "23514":
				if pqErr.Constraint == "users_traits_check" || pqErr.Constraint == "users_preferences_check" {
					return ErrInvalidTenantResource
				}
			}
		}
		return fmt.Errorf("update tenant user properties: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count updated tenant user properties: %w", err)
	}
	if updated == 0 {
		return Errors.NotFound
	}
	return nil
}

type TenantUserListItem struct {
	TenantUser
	CreatedAt time.Time
}

func (s *PostgresStore) ListTenantUsers(ctx context.Context, tenantID uuid.UUID, query PageQuery) ([]TenantUserListItem, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT uid, kind, created_at
		FROM users
		WHERE tenant_id = $1 AND deleted_at IS NULL
		  AND ($2::timestamptz IS NULL OR (created_at, uid) < ($2, NULLIF($3, '')::uuid))
		ORDER BY created_at DESC, uid DESC
		LIMIT $4`,
		tenantID, cursorTimeArg(query.Cursor.SortValue), query.Cursor.ID, query.Limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list tenant users: %w", err)
	}
	defer rows.Close()

	var users []TenantUserListItem
	for rows.Next() {
		var user TenantUserListItem
		if err := rows.Scan(&user.UID, &user.Kind, &user.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan tenant user: %w", err)
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

func (s *PostgresStore) DeleteTenantUser(ctx context.Context, tenantID, uid uuid.UUID) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin tenant user deletion: %w", err)
	}
	defer tx.Rollback()

	var deleted bool
	err = tx.QueryRowContext(ctx, `
		SELECT deleted_at IS NOT NULL FROM users
		WHERE tenant_id = $1 AND uid = $2 FOR NO KEY UPDATE
	`, tenantID, uid).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return Errors.NotFound
	}
	if err != nil {
		return fmt.Errorf("lock tenant user for deletion: %w", err)
	}
	if deleted {
		return nil
	}

	if err := s.redactTenantUserJobs(ctx, tx, tenantID, uid); err != nil {
		return err
	}

	if err := redactDeletedUserPrivateLA(ctx, tx, tenantID, uid); err != nil {
		return fmt.Errorf("redact deleted user's private live activities: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tenant_devices
		SET retired_at = COALESCE(retired_at, clock_timestamp()),
		    installation_created_at = NULL, last_seen_at = NULL, last_ownership_operation_id = NULL,
		    os = NULL, os_version = NULL, app_version = NULL, locale = NULL, timezone = NULL,
		    notification_permission = NULL, location_latitude = NULL, location_longitude = NULL,
		    location_source = NULL, location_observed_at = NULL
		WHERE tenant_id = $1 AND id IN (
			SELECT id FROM tenant_devices WHERE tenant_id = $1 AND user_uid = $2 ORDER BY id FOR UPDATE
		)
	`, tenantID, uid); err != nil {
		return fmt.Errorf("retire tenant user installations: %w", err)
	}

	for _, cleanup := range []struct {
		name  string
		query string
	}{
		{"push registrations", `
			DELETE FROM tokens t USING tenant_devices d
			WHERE t.tenant_id = $1 AND d.tenant_id = t.tenant_id AND d.id = t.device_id AND d.user_uid = $2
		`},
		{"live activity settings", `
			DELETE FROM device_live_activity_settings s USING tenant_devices d
			WHERE s.tenant_id = $1 AND d.tenant_id = s.tenant_id AND d.id = s.device_id AND d.user_uid = $2
		`},
		{"live activity endpoints", `
			UPDATE live_activity_tokens t
			SET id = CASE WHEN d.origin = 'legacy'
			                AND (t.id COLLATE "C" = t.token
			                  OR (t.platform = 'apns' AND lower(t.id COLLATE "C") = t.token))
			              THEN gen_random_uuid()::text ELSE t.id END,
			    token = '', token_fingerprint = NULL, registration_operation_id = NULL,
			    superseded_at = COALESCE(t.superseded_at, statement_timestamp()),
			    invalidated_at = COALESCE(t.invalidated_at, statement_timestamp())
			FROM tenant_devices d
			WHERE t.tenant_id = $1 AND d.tenant_id = t.tenant_id AND d.id = t.device_id AND d.user_uid = $2
		`},
		{"push registration operations", `
			DELETE FROM tenant_push_registration_operations o USING tenant_devices d
			WHERE o.tenant_id = $1 AND d.tenant_id = o.tenant_id AND d.id = o.device_id AND d.user_uid = $2
		`},
		{"installation ownership operations", `
			DELETE FROM tenant_device_ownership_operations o USING tenant_devices d
			WHERE o.tenant_id = $1 AND d.tenant_id = o.tenant_id AND d.id = o.device_id AND d.user_uid = $2
		`},
		{"identities", `DELETE FROM tenant_user_identities WHERE tenant_id = $1 AND user_uid = $2`},
		{"topic memberships", `DELETE FROM user_topic_subscriptions WHERE tenant_id = $1 AND user_uid = $2`},
	} {
		if _, err := tx.ExecContext(ctx, cleanup.query, tenantID, uid); err != nil {
			return fmt.Errorf("delete tenant user %s: %w", cleanup.name, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE users SET deleted_at = clock_timestamp(), traits = '{}', preferences = '{}',
		    creation_request_id = NULL, creation_request_digest = NULL
		WHERE tenant_id = $1 AND uid = $2
	`, tenantID, uid); err != nil {
		return fmt.Errorf("mark tenant user deleted: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tenant user deletion: %w", err)
	}
	return nil
}

func (s *PostgresStore) CreateTenantTopic(ctx context.Context, tenantID uuid.UUID, id, name string) (Topic, error) {
	if !validTenantResourceText(id, 128) || id == "." || id == ".." {
		return Topic{}, fmt.Errorf("%w: invalid topic ID", ErrInvalidTenantResource)
	}
	if !validTenantResourceText(name, 255) {
		return Topic{}, fmt.Errorf("%w: invalid topic name", ErrInvalidTenantResource)
	}

	_, err := s.db.ExecContext(ctx, `INSERT INTO topics (tenant_id, id, name) VALUES ($1, $2, $3)`, tenantID, id, name)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return Topic{}, Errors.AlreadyExists
		}
		return Topic{}, fmt.Errorf("create tenant topic: %w", err)
	}
	return Topic{ID: id, Name: name}, nil
}

func (s *PostgresStore) GetTenantTopic(ctx context.Context, tenantID uuid.UUID, id string) (Topic, error) {
	topic := Topic{ID: id}
	err := s.db.QueryRowContext(ctx, `SELECT name FROM topics WHERE tenant_id = $1 AND id = $2`, tenantID, id).Scan(&topic.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return Topic{}, Errors.NotFound
	}
	if err != nil {
		return Topic{}, fmt.Errorf("get tenant topic: %w", err)
	}
	return topic, nil
}

func (s *PostgresStore) ListTenantTopics(ctx context.Context, tenantID uuid.UUID, query TopicListQuery) ([]Topic, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name
		FROM topics
		WHERE tenant_id = $1 AND ($2::text IS NULL OR id > $2)
		ORDER BY id
		LIMIT NULLIF($3::int, 0)
	`, tenantID, query.AfterID, query.Limit)
	if err != nil {
		return nil, fmt.Errorf("list tenant topics: %w", err)
	}
	defer rows.Close()

	topics := []Topic{}
	for rows.Next() {
		var topic Topic
		if err := rows.Scan(&topic.ID, &topic.Name); err != nil {
			return nil, fmt.Errorf("scan tenant topic: %w", err)
		}
		topics = append(topics, topic)
	}
	return topics, rows.Err()
}

type TopicActivityConflict struct {
	ActivityID    string `json:"activityId"`
	EndDispatchID string `json:"endDispatchId,omitempty"`
}

func (*TopicActivityConflict) Error() string { return "topic has an active private Live Activity" }
func (*TopicActivityConflict) Unwrap() error { return Errors.Conflict }

func (s *PostgresStore) DeleteTenantTopic(ctx context.Context, tenantID uuid.UUID, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM topics WHERE tenant_id = $1 AND id = $2`, tenantID, id)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) {
			switch pqErr.Code {
			case "PB001":
				var blocker TopicActivityConflict
				if err := json.Unmarshal([]byte(pqErr.Detail), &blocker); err != nil {
					return fmt.Errorf("read blocking Live Activity: %w", err)
				}
				return &blocker
			case "23001", "23503":
				return Errors.Conflict
			}
		}
		return fmt.Errorf("delete tenant topic: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count deleted tenant topics: %w", err)
	}
	if deleted == 0 {
		return Errors.NotFound
	}
	return nil
}
