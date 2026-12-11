package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

const legacyRegistrationBackfillSchemaVersion = 42

func BackfillLegacyRegistrations(ctx context.Context, db *sql.DB, tenantID uuid.UUID, records *csv.Reader) (int64, int64, error) {
	if db == nil || tenantID == uuid.Nil || records == nil {
		return 0, 0, errors.New("invalid legacy registration backfill input")
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, 0, legacyRegistrationBackfillError("begin", err)
	}
	defer tx.Rollback()

	if err := prepareLegacyRegistrationBackfill(ctx, tx); err != nil {
		return 0, 0, err
	}

	count, err := loadLegacyRegistrationManifest(ctx, tx, tenantID, records)
	if err != nil || count == 0 {
		return 0, 0, err
	}

	if err := lockLegacyRegistrationBackfillRows(ctx, tx, tenantID); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, classifyLegacyRegistrationMappings, tenantID); err != nil {
		return 0, 0, legacyRegistrationBackfillError("validate mappings", err)
	}

	var line int64
	var reason string
	err = tx.QueryRowContext(ctx, `
		SELECT record_line, failure FROM pg_temp.legacy_registration_candidates
		WHERE failure IS NOT NULL ORDER BY record_line LIMIT 1
	`).Scan(&line, &reason)
	if err == nil {
		return 0, 0, fmt.Errorf("legacy registration backfill line %d: %s", line, reason)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, legacyRegistrationBackfillError("read mapping validation", err)
	}

	var expected, alreadyMapped int64
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FILTER (WHERE new_mapping), count(*) FILTER (WHERE NOT new_mapping)
		FROM pg_temp.legacy_registration_candidates
	`).Scan(&expected, &alreadyMapped); err != nil {
		return 0, 0, legacyRegistrationBackfillError("count registration mappings", err)
	}
	if expected+alreadyMapped != count {
		return 0, 0, errors.New("legacy registration backfill mapping counts changed")
	}
	if expected == 0 {
		return 0, alreadyMapped, nil
	}
	if _, err := tx.ExecContext(ctx, `ANALYZE pg_temp.legacy_registration_candidates`); err != nil {
		return 0, 0, legacyRegistrationBackfillError("analyze registration mappings", err)
	}

	statements := []struct {
		stage, query      string
		mapsRegistrations bool
	}{
		{"create legacy installations", `
			INSERT INTO tenant_devices (tenant_id, id, user_uid, origin)
			SELECT $1, device_id, user_uid, 'legacy' FROM pg_temp.legacy_registration_candidates WHERE new_mapping
		`, false},
		{"record mapping provenance", `
			INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
			SELECT $1, device_id, operation_id, request_digest FROM pg_temp.legacy_registration_candidates WHERE new_mapping
		`, false},
		{"map push registrations", `
			UPDATE tokens t
			SET tenant_id = $1, user_id = NULL, device_id = m.device_id, provider_config_id = m.provider_config_id,
			    registration_id = m.registration_id, token = m.normalized_token, token_fingerprint = m.token_fingerprint,
			    registration_version = 1, registration_operation_id = m.operation_id,
			    registration_confirmed_at = COALESCE(t.registration_confirmed_at, t.created_at)
			FROM pg_temp.legacy_registration_candidates m
			WHERE m.new_mapping AND m.lane = 'push' AND t.id = m.legacy_registration_id AND t.tenant_id IS NULL
		`, true},
		{"map Live Activity registrations", `
			UPDATE live_activity_tokens t
			SET tenant_id = $1, user_id = NULL, device_id = m.device_id, provider_config_id = m.provider_config_id,
			    public_registration_id = m.registration_id, token = m.normalized_token, token_fingerprint = m.token_fingerprint,
			    registration_version = 1, registration_operation_id = m.operation_id
			FROM pg_temp.legacy_registration_candidates m
			WHERE m.new_mapping AND m.lane = 'live_activity' AND t.id = m.legacy_registration_id AND t.tenant_id IS NULL
		`, true},
	}
	var mapped int64
	for _, statement := range statements {
		result, err := tx.ExecContext(ctx, statement.query, tenantID)
		if err != nil {
			return 0, 0, legacyRegistrationBackfillError(statement.stage, err)
		}
		if statement.mapsRegistrations {
			n, err := result.RowsAffected()
			if err != nil {
				return 0, 0, legacyRegistrationBackfillError("count mapped registrations", err)
			}
			mapped += n
		}
	}
	if mapped != expected {
		return 0, 0, errors.New("legacy registration backfill mapping counts changed")
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, legacyRegistrationBackfillError("commit", err)
	}

	return mapped, alreadyMapped, nil
}

func prepareLegacyRegistrationBackfill(ctx context.Context, tx *sql.Tx) error {
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&schema); err != nil {
		return legacyRegistrationBackfillError("identify database schema", err)
	}
	if _, err := tx.ExecContext(ctx, `
		SELECT pg_catalog.pg_advisory_xact_lock_shared(pg_catalog.hashtextextended($1 || ':pushboy-schema', 0))
	`, schema); err != nil {
		return legacyRegistrationBackfillError("lock database schema", err)
	}
	if _, err := tx.ExecContext(ctx, `
		SELECT pg_catalog.set_config('search_path', $1, true)
	`, "pg_catalog, "+pq.QuoteIdentifier(schema)+", pg_temp"); err != nil {
		return legacyRegistrationBackfillError("select database schema", err)
	}

	var supported bool
	err := tx.QueryRowContext(ctx, `
		SELECT count(*) = 1 AND count(*) FILTER (WHERE version = $1 AND NOT dirty) = 1
		FROM `+pq.QuoteIdentifier(schema)+`.schema_migrations
	`, legacyRegistrationBackfillSchemaVersion).Scan(&supported)
	if err != nil {
		var pgErr *pq.Error
		if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
			return legacyRegistrationBackfillError("read schema version", err)
		}
	}
	if !supported {
		return fmt.Errorf("legacy registration backfill requires a clean schema at version %d", legacyRegistrationBackfillSchemaVersion)
	}
	return nil
}

func loadLegacyRegistrationManifest(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, records *csv.Reader) (int64, error) {
	if _, err := tx.ExecContext(ctx, `
		CREATE TEMP TABLE legacy_registration_manifest (
			record_line bigint NOT NULL,
			lane text NOT NULL,
			legacy_registration_id text NOT NULL,
			legacy_user_id text NOT NULL,
			user_uid uuid NOT NULL,
			provider_config_id uuid NOT NULL,
			request_digest bytea NOT NULL
		) ON COMMIT DROP
	`); err != nil {
		return 0, legacyRegistrationBackfillError("create temporary manifest", err)
	}

	copyRows, err := tx.PrepareContext(ctx, pq.CopyInSchema("pg_temp", "legacy_registration_manifest",
		"record_line", "lane", "legacy_registration_id", "legacy_user_id", "user_uid", "provider_config_id", "request_digest"))
	if err != nil {
		return 0, legacyRegistrationBackfillError("prepare manifest upload", err)
	}
	defer func() { _ = copyRows.Close() }()

	var count int64
	for {
		record, err := records.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var parseErr *csv.ParseError
			if errors.As(err, &parseErr) {
				return 0, fmt.Errorf("legacy registration backfill could not read CSV at line %d", parseErr.Line)
			}
			return 0, errors.New("legacy registration backfill could not read CSV")
		}
		line, _ := records.FieldPos(0)
		if len(record) != 5 || (record[0] != "push" && record[0] != "live_activity") ||
			!legacyBackfillText(record[1]) || !legacyBackfillText(record[2]) {
			return 0, fmt.Errorf("legacy registration backfill line %d: invalid mapping fields", line)
		}
		userUID, userErr := uuid.Parse(record[3])
		providerConfigID, routeErr := uuid.Parse(record[4])
		if userErr != nil || routeErr != nil || userUID == uuid.Nil || providerConfigID == uuid.Nil ||
			userUID.String() != record[3] || providerConfigID.String() != record[4] {
			return 0, fmt.Errorf("legacy registration backfill line %d: invalid destination identifiers", line)
		}
		digest := sha256.Sum256(fmt.Appendf(nil, "legacy-registration-backfill\x00v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
			tenantID, record[0], record[1], record[2], userUID, providerConfigID))
		if _, err := copyRows.ExecContext(ctx, line, record[0], record[1], record[2], userUID, providerConfigID, digest[:]); err != nil {
			return 0, legacyRegistrationBackfillError("upload manifest", err)
		}
		count++
	}
	if _, err := copyRows.ExecContext(ctx); err != nil {
		return 0, legacyRegistrationBackfillError("finish manifest upload", err)
	}
	if err := copyRows.Close(); err != nil {
		return 0, legacyRegistrationBackfillError("close manifest upload", err)
	}

	var duplicateLine sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		SELECT min(first_line) FROM (
			SELECT min(record_line) AS first_line FROM pg_temp.legacy_registration_manifest
			GROUP BY lane, legacy_registration_id HAVING count(*) > 1
		) duplicate_sources
	`).Scan(&duplicateLine); err != nil {
		return 0, legacyRegistrationBackfillError("check for duplicate sources", err)
	}
	if duplicateLine.Valid {
		return 0, fmt.Errorf("legacy registration backfill line %d: duplicate source registration", duplicateLine.Int64)
	}
	if _, err := tx.ExecContext(ctx, `ANALYZE pg_temp.legacy_registration_manifest`); err != nil {
		return 0, legacyRegistrationBackfillError("analyze manifest", err)
	}
	return count, nil
}

func legacyBackfillText(value string) bool {
	return value != "" && utf8.ValidString(value) && !strings.ContainsAny(value, "\x00\n")
}

func lockLegacyRegistrationBackfillRows(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID) error {
	var missingLine sql.NullInt64
	if err := tx.QueryRowContext(ctx, `
		WITH requested AS (SELECT DISTINCT user_uid FROM pg_temp.legacy_registration_manifest),
		     locked AS (
			 SELECT u.uid FROM users u JOIN requested r ON u.uid = r.user_uid
			 WHERE u.tenant_id = $1 AND u.kind = 'identified' AND u.deleted_at IS NULL
			 ORDER BY u.uid FOR NO KEY UPDATE OF u
		     )
		SELECT min(m.record_line) FROM pg_temp.legacy_registration_manifest m
		WHERE NOT EXISTS (SELECT 1 FROM locked l WHERE l.uid = m.user_uid)
	`, tenantID).Scan(&missingLine); err != nil {
		return legacyRegistrationBackfillError("lock destination users", err)
	}
	if missingLine.Valid {
		return fmt.Errorf("legacy registration backfill line %d: destination must be an existing identified user in this tenant", missingLine.Int64)
	}

	if err := tx.QueryRowContext(ctx, `
		WITH requested AS (SELECT DISTINCT provider_config_id FROM pg_temp.legacy_registration_manifest),
		     locked AS (
			 SELECT p.id FROM provider_configs p JOIN requested r ON p.id = r.provider_config_id
			 WHERE p.tenant_id = $1 ORDER BY p.id FOR SHARE OF p
		     )
		SELECT min(m.record_line) FROM pg_temp.legacy_registration_manifest m
		WHERE NOT EXISTS (SELECT 1 FROM locked l WHERE l.id = m.provider_config_id)
	`, tenantID).Scan(&missingLine); err != nil {
		return legacyRegistrationBackfillError("lock destination provider routes", err)
	}
	if missingLine.Valid {
		return fmt.Errorf("legacy registration backfill line %d: provider route is missing in this tenant", missingLine.Int64)
	}

	var firstMissingSource sql.NullInt64
	for _, source := range []struct{ lane, table string }{
		{"push", "tokens"},
		{"live_activity", "live_activity_tokens"},
	} {
		if err := tx.QueryRowContext(ctx, `
			WITH locked AS (
			    SELECT m.record_line FROM pg_temp.legacy_registration_manifest m
			    JOIN `+source.table+` t ON t.id = m.legacy_registration_id
			    WHERE m.lane = $1 ORDER BY t.id FOR UPDATE OF t
			)
			SELECT min(m.record_line) FROM pg_temp.legacy_registration_manifest m
			WHERE m.lane = $1 AND NOT EXISTS (SELECT 1 FROM locked l WHERE l.record_line = m.record_line)
		`, source.lane).Scan(&missingLine); err != nil {
			return legacyRegistrationBackfillError("lock source registrations", err)
		}
		if missingLine.Valid && (!firstMissingSource.Valid || missingLine.Int64 < firstMissingSource.Int64) {
			firstMissingSource = missingLine
		}
	}
	if firstMissingSource.Valid {
		return fmt.Errorf("legacy registration backfill line %d: source registration is missing", firstMissingSource.Int64)
	}
	return nil
}

const classifyLegacyRegistrationMappings = `
	CREATE TEMP TABLE legacy_registration_candidates ON COMMIT DROP AS
	WITH source AS (
		SELECT m.*, t.tenant_id AS source_tenant_id, t.user_id AS source_user_id, t.device_id AS source_device_id,
		       t.provider_config_id AS source_route_id, t.registration_operation_id AS source_operation_id,
		       t.registration_id AS source_registration_id, t.platform, t.token, NULL::text AS token_type,
		       false AS supports_broadcast_channels
		FROM pg_temp.legacy_registration_manifest m JOIN tokens t ON t.id = m.legacy_registration_id
		WHERE m.lane = 'push'
		UNION ALL
		SELECT m.*, t.tenant_id, t.user_id, t.device_id, t.provider_config_id, t.registration_operation_id,
		       t.public_registration_id, t.platform, t.token, t.token_type, t.supports_broadcast_channels
		FROM pg_temp.legacy_registration_manifest m JOIN live_activity_tokens t ON t.id = m.legacy_registration_id
		WHERE m.lane = 'live_activity'
	), classified AS (
		SELECT s.*, CASE WHEN s.platform = 'apns' THEN lower(s.token COLLATE "C") ELSE s.token END AS normalized_token,
		       CASE
			   WHEN p.provider <> s.platform THEN 'provider route does not match the source platform'
			   WHEN s.source_tenant_id IS NOT NULL THEN
			       CASE WHEN s.source_tenant_id = $1 AND s.source_route_id = s.provider_config_id
			                  AND s.source_registration_id IS NOT NULL AND d.origin = 'legacy'
			                  AND d.user_uid = s.user_uid AND o.request_digest = s.request_digest
			            THEN NULL ELSE 'source already belongs to a different registration mapping' END
			   WHEN s.source_user_id COLLATE "C" IS DISTINCT FROM s.legacy_user_id THEN 'source owner does not match'
			   WHEN octet_length(s.token) NOT BETWEEN 1 AND 4096
			     OR (s.platform = 'apns' AND (s.token COLLATE "C" !~ '^[0-9A-Fa-f]+$' OR length(s.token) % 2 <> 0))
			     OR (s.platform = 'fcm' AND s.lane = 'live_activity' AND s.token_type <> 'update')
			     OR (s.supports_broadcast_channels AND (s.platform <> 'apns' OR s.token_type <> 'start'))
			       THEN 'source registration is incompatible with tenant registrations'
		       END AS failure
		FROM source s
		JOIN provider_configs p ON p.tenant_id = $1 AND p.id = s.provider_config_id
		LEFT JOIN tenant_devices d ON d.tenant_id = s.source_tenant_id AND d.id = s.source_device_id
		LEFT JOIN tenant_push_registration_operations o ON o.tenant_id = s.source_tenant_id
		         AND o.device_id = s.source_device_id AND o.operation_id = s.source_operation_id
	)
	SELECT record_line, lane, legacy_registration_id, user_uid, provider_config_id, request_digest, failure,
	       source_tenant_id IS NULL AS new_mapping,
	       CASE WHEN source_tenant_id IS NULL THEN gen_random_uuid() END AS device_id,
	       CASE WHEN source_tenant_id IS NULL THEN gen_random_uuid() END AS operation_id,
	       CASE WHEN source_tenant_id IS NULL THEN gen_random_uuid() END AS registration_id,
	       CASE WHEN source_tenant_id IS NULL THEN normalized_token END AS normalized_token,
	       CASE WHEN source_tenant_id IS NULL THEN sha256(convert_to(normalized_token, 'UTF8')) END AS token_fingerprint
	FROM classified
`

func legacyRegistrationBackfillError(stage string, err error) error {
	var pgErr *pq.Error
	if errors.As(err, &pgErr) {
		if pgErr.Code == "23505" && (pgErr.Constraint == "tokens_active_endpoint_idx" ||
			pgErr.Constraint == "live_activity_tokens_current_endpoint_idx") {
			return fmt.Errorf("legacy registration backfill could not %s: destination endpoint conflict", stage)
		}
		return fmt.Errorf("legacy registration backfill could not %s (SQLSTATE %s)", stage, pgErr.Code)
	}
	return fmt.Errorf("legacy registration backfill could not %s", stage)
}
