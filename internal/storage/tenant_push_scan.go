package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

func (s *PostgresStore) ScanTenantPushPage(ctx context.Context, batch model.PushBatch, epoch int64, limit int) ([]string, bool, error) {
	if limit < 1 || epoch <= 0 {
		return nil, false, ErrInvalidTenantResource
	}
	if err := s.scanSlots.acquire(ctx); err != nil {
		return nil, false, err
	}
	defer s.scanSlots.release()
	if err := s.pushSlots.acquire(ctx); err != nil {
		return nil, false, err
	}
	defer s.pushSlots.release()
	page, err := s.pushPage.prepare(ctx, s.db, insertPushPage+advancePushScan)
	if err != nil {
		return nil, false, fmt.Errorf("prepare push scan: %w", err)
	}
	ids, done, err := s.scanTenantPushPage(ctx, batch, epoch, limit, page)
	var conflict *pq.Error
	if errors.As(err, &conflict) && conflict.Code == "23505" && (conflict.Constraint == "delivery_receipts_job_device_idx" || conflict.Constraint == "delivery_receipts_pkey") {
		return s.scanTenantPushPage(ctx, batch, epoch, limit, nil)
	}
	return ids, done, err
}

func (s *PostgresStore) scanTenantPushPage(ctx context.Context, batch model.PushBatch, epoch int64, limit int, page *sql.Stmt) ([]string, bool, error) {
	bounds, err := s.pushRange.prepare(ctx, s.db, lockPushRange)
	if err != nil {
		return nil, false, fmt.Errorf("prepare push range: %w", err)
	}
	routes, err := json.Marshal(batch.RouteVersions)
	if err != nil {
		return nil, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	tenantID, jobID := batch.Job.TenantID, batch.Job.ID
	var user, cursorUser, cursorDevice, generation, upper uuid.NullUUID
	var lower uuid.UUID
	var topic, os, provider sql.NullString
	var complete, expired bool
	err = tx.StmtContext(ctx, bounds).QueryRowContext(ctx, tenantID, jobID, batch.Ordinal, epoch).
		Scan(&user, &topic, &generation, &cursorUser, &cursorDevice, &lower, &upper, &os, &provider, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("lock push range: %w", err)
	}
	if expired {
		var active bool
		err := tx.QueryRowContext(ctx, `
			WITH locked AS MATERIALIZED (
				SELECT expires_at FROM publish_jobs WHERE tenant_id = $1 AND id = $2 AND NOT scan_complete
					AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED') FOR NO KEY UPDATE
			)
			SELECT l.expires_at <= clock_timestamp() AND b.lease_until > clock_timestamp()
			FROM locked l CROSS JOIN push_batches b
			WHERE b.tenant_id = $1 AND b.job_id = $2 AND b.ordinal = $3 AND b.generation = $4`,
			tenantID, jobID, batch.Ordinal, epoch).Scan(&active)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
			return nil, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		return nil, true, expirePushScan(ctx, tx, tenantID, jobID)
	}

	args := []any{tenantID, jobID, user, topic, generation, cursorUser, cursorDevice, limit,
		model.TenantPushReasonProviderDisabled, model.TenantPushReasonProviderAuthorizationFailed, lower, upper, batch.Ordinal, epoch,
		routes, os, provider, model.TenantPushReasonRecipientStale}
	var row *sql.Row
	if page != nil {
		row = tx.StmtContext(ctx, page).QueryRowContext(ctx, args...)
	} else {
		row = tx.QueryRowContext(ctx, insertPushPage+" ON CONFLICT DO NOTHING "+advancePushScan, args...)
	}
	var ids pq.StringArray
	var current bool
	err = row.Scan(&ids, &complete, &current)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !current) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("scan tenant push page: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit tenant push page: %w", err)
	}
	return ids, complete, nil
}

const lockPushRange = `
	WITH owned AS MATERIALIZED (
		SELECT lower_uid, upper_uid, cursor_uid, cursor_device, lease_until
		FROM push_batches
		WHERE tenant_id = $1 AND job_id = $2 AND ordinal = $3 AND generation = $4 AND NOT complete
		FOR NO KEY UPDATE
	)
	SELECT j.user_uid, j.tenant_topic_id, j.topic_generation, b.cursor_uid, b.cursor_device,
		b.lower_uid, b.upper_uid, j.payload->>'os', j.payload->>'provider',
		j.expires_at IS NOT NULL AND j.expires_at <= clock_timestamp()
	FROM owned b CROSS JOIN publish_jobs j
	WHERE j.tenant_id = $1 AND j.id = $2 AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
		AND NOT j.scan_complete AND b.lease_until > clock_timestamp()`

const insertPushPage = `
	WITH routes AS MATERIALIZED (
		SELECT p.id, p.credential_version,
			CASE WHEN NOT p.enabled THEN $9::text WHEN p.authorization_failed THEN $10::text
				WHEN a.disabled_at IS NOT NULL OR p.credential_version < ($15::jsonb ->> p.id::text)::bigint THEN $18::text
			END AS skip_reason
		FROM provider_configs p JOIN tenants a ON a.id = p.tenant_id
		WHERE p.tenant_id = $1 AND ($17::text IS NULL OR p.provider = $17)
			AND ($16::text IS DISTINCT FROM 'android' OR p.provider = 'fcm')
	), members AS MATERIALIZED (
		SELECT $3::uuid AS uid, NULL::uuid AS membership WHERE $3 IS NOT NULL
		UNION ALL
		(SELECT m.user_uid, m.normal_membership_id
			FROM user_topic_subscriptions m
			WHERE $3 IS NULL AND m.tenant_id = $1 AND m.topic_id = $4 AND m.normal_subscribed_at IS NOT NULL
				AND m.user_uid >= COALESCE($6::uuid, $11::uuid)
				AND m.user_uid <= COALESCE($12::uuid, 'ffffffff-ffff-ffff-ffff-ffffffffffff')
				AND m.user_uid IS DISTINCT FROM $12
				AND (m.user_uid IS DISTINCT FROM $6 OR $7::uuid IS NOT NULL)
				AND EXISTS (SELECT 1 FROM topics WHERE tenant_id = $1 AND id = $4 AND push_generation IS NOT DISTINCT FROM $5::uuid)
			ORDER BY m.user_uid LIMIT 501)
	), member_page AS MATERIALIZED (
		SELECT uid, membership FROM members ORDER BY uid LIMIT 500
	), devices_scanned AS MATERIALIZED (
		SELECT m.uid, m.membership, d.id AS device_id, d.ownership_version, d.os
		FROM (SELECT uid, membership FROM member_page ORDER BY uid) m
		CROSS JOIN LATERAL (
			SELECT id, ownership_version, os FROM devices
			WHERE tenant_id = $1 AND user_uid = m.uid AND retired_at IS NULL
				AND id >= COALESCE(CASE WHEN m.uid = $6 THEN $7 END, '00000000-0000-0000-0000-000000000000')
				AND (m.uid IS DISTINCT FROM $6 OR id <> $7)
			ORDER BY id LIMIT greatest(128, $8) + 1
		) d
		ORDER BY m.uid, d.id LIMIT greatest(128, $8) + 1
	), candidates AS (
		SELECT d.uid, d.membership, d.device_id, d.ownership_version, t.*,
			count(*) FILTER (WHERE t.provider_config_id = ANY(ARRAY(SELECT id FROM routes WHERE skip_reason IS NULL)))
				OVER (ORDER BY d.uid, d.device_id ROWS UNBOUNDED PRECEDING) AS ready
		FROM devices_scanned d
		LEFT JOIN LATERAL (
			SELECT id, registration_id, registration_version, provider_config_id, token_fingerprint
			FROM tokens
			WHERE tenant_id = $1 AND device_id = d.device_id AND superseded_at IS NULL AND NOT is_deleted
				AND ($16 IS NULL OR lower(d.os) = $16)
			LIMIT 1
		) t ON true
	), page AS MATERIALIZED (
		SELECT * FROM candidates WHERE ready <= $8 ORDER BY uid, device_id LIMIT greatest(128, $8)
	), recipients AS (
		INSERT INTO delivery_receipts (id, job_id, token_id, status, status_reason, dispatched_at, tenant_id, device_id,
			ownership_version, registration_id, registration_version, provider_config_id, credential_version,
			user_uid, normal_membership_id)
		SELECT overlay(overlay(encode(substr(sha256(uuid_send($2::text::uuid) || uuid_send(p.id) || d.token_fingerprint), 1, 16),
				'hex') placing '8' from 13 for 1) placing '8' from 17 for 1)::uuid::text,
			$2, d.id,
			CASE WHEN p.skip_reason IS NULL THEN 'PENDING' ELSE 'SKIPPED' END,
			p.skip_reason, CASE WHEN p.skip_reason IS NOT NULL THEN statement_timestamp() END,
			$1, d.device_id, d.ownership_version, d.registration_id, d.registration_version, p.id, p.credential_version,
			CASE WHEN d.membership IS NOT NULL THEN d.uid END, d.membership
		FROM page d JOIN routes p ON p.id = d.provider_config_id`

const advancePushScan = `
		RETURNING id, status, user_uid, device_id
	), counts AS (
		SELECT count(*) AS total, count(*) FILTER (WHERE status = 'SKIPPED') AS skipped,
			array_agg(id ORDER BY user_uid, device_id) FILTER (WHERE status = 'PENDING') AS pending FROM recipients
	), boundary AS MATERIALIZED (
		SELECT (SELECT count(*) FROM page) < (SELECT count(*) FROM devices_scanned) AS more_devices,
			(SELECT count(*) FROM members) > 500 AS more_members
	), progress AS (
		UPDATE push_batches SET
			cursor_uid = CASE WHEN more_devices THEN (SELECT uid FROM page ORDER BY uid DESC, device_id DESC LIMIT 1)
				ELSE (SELECT uid FROM member_page ORDER BY uid DESC LIMIT 1) END,
			cursor_device = CASE WHEN more_devices THEN (SELECT device_id FROM page ORDER BY uid DESC, device_id DESC LIMIT 1) END,
			page_failures = 0, complete = NOT more_members AND NOT more_devices
		FROM boundary
		WHERE tenant_id = $1 AND job_id = $2 AND ordinal = $13 AND generation = $14
		RETURNING complete, lease_until
	)
	UPDATE publish_jobs SET total_count = total_count + counts.total, skipped_count = skipped_count + counts.skipped,
		remaining_batches = remaining_batches - progress.complete::int,
		scan_complete = remaining_batches = 1 AND progress.complete
	FROM counts, progress WHERE tenant_id = $1 AND id = $2 AND NOT scan_complete
		AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
	RETURNING counts.pending, progress.complete,
		progress.lease_until > clock_timestamp() AND (expires_at IS NULL OR expires_at > clock_timestamp())`
