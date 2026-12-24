package storage

import (
	"context"
	"database/sql"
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
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()

	tenantID, jobID := batch.Job.TenantID, batch.Job.ID
	var user, cursorUser, cursorDevice, generation, upper uuid.NullUUID
	var lower uuid.UUID
	var topic sql.NullString
	var complete, expired bool
	err = tx.QueryRowContext(ctx, `
		WITH owned AS MATERIALIZED (
			SELECT lower_uid, upper_uid, cursor_uid, cursor_device, lease_until
			FROM push_batches
			WHERE tenant_id = $1 AND job_id = $2 AND ordinal = $3 AND generation = $4 AND NOT complete
			FOR NO KEY UPDATE
		)
		SELECT j.user_uid, j.tenant_topic_id, j.topic_generation, b.cursor_uid, b.cursor_device,
			b.lower_uid, b.upper_uid, j.expires_at IS NOT NULL AND j.expires_at <= clock_timestamp()
		FROM owned b CROSS JOIN publish_jobs j
		WHERE j.tenant_id = $1 AND j.id = $2 AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
			AND NOT j.scan_complete AND b.lease_until > clock_timestamp()`, tenantID, jobID, batch.Ordinal, epoch).
		Scan(&user, &topic, &generation, &cursorUser, &cursorDevice, &lower, &upper, &expired)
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
		model.TenantPushReasonProviderDisabled, model.TenantPushReasonProviderAuthorizationFailed, lower, upper, batch.Ordinal, epoch}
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

const insertPushPage = `
	WITH members AS (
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
			ORDER BY m.user_uid LIMIT $8 + 2)
	), candidates AS MATERIALIZED (
		SELECT m.uid, m.membership, d.id AS device_id, d.ownership_version
		FROM members m
		LEFT JOIN LATERAL (
			SELECT id, ownership_version FROM devices
			WHERE tenant_id = $1 AND user_uid = m.uid AND retired_at IS NULL
				AND id >= COALESCE(CASE WHEN m.uid = $6 THEN $7 END, '00000000-0000-0000-0000-000000000000')
				AND (m.uid IS DISTINCT FROM $6 OR id <> $7)
			ORDER BY id LIMIT $8 + 1
		) d ON true
		WHERE m.uid IS DISTINCT FROM $6 OR d.id IS NOT NULL
		ORDER BY m.uid, d.id LIMIT $8 + 1
	), page AS MATERIALIZED (
		SELECT * FROM candidates ORDER BY uid, device_id LIMIT $8
	), recipients AS (
		INSERT INTO delivery_receipts (id, job_id, token_id, status, status_reason, dispatched_at, tenant_id, device_id,
			ownership_version, registration_id, registration_version, provider_config_id, credential_version,
			user_uid, normal_membership_id)
		SELECT overlay(overlay(t.endpoint_hex placing '8' from 13 for 1) placing '8' from 17 for 1)::uuid::text,
			$2, t.id,
			CASE WHEN route.skip_reason IS NULL THEN 'PENDING' ELSE 'SKIPPED' END,
			route.skip_reason, CASE WHEN route.skip_reason IS NOT NULL THEN statement_timestamp() END,
			$1, d.device_id, d.ownership_version, t.registration_id, t.registration_version, p.id, p.credential_version,
			CASE WHEN d.membership IS NOT NULL THEN d.uid END, d.membership
		FROM page d
		JOIN LATERAL (
			SELECT id, registration_id, registration_version, provider_config_id, platform,
				encode(substr(sha256(uuid_send($2::text::uuid) || uuid_send(provider_config_id) || token_fingerprint), 1, 16), 'hex') AS endpoint_hex
			FROM tokens
			WHERE tenant_id = $1 AND device_id = d.device_id AND superseded_at IS NULL AND NOT is_deleted
			LIMIT 1
		) t ON true
		JOIN provider_configs p ON p.tenant_id = $1 AND p.id = t.provider_config_id AND p.provider = t.platform
		CROSS JOIN LATERAL (
			SELECT CASE WHEN NOT p.enabled THEN $9::text WHEN p.authorization_failed THEN $10::text END AS skip_reason
		) route`

const advancePushScan = `
		RETURNING id, status
	), counts AS (
		SELECT count(*) AS total, count(*) FILTER (WHERE status = 'SKIPPED') AS skipped,
			array_agg(id) FILTER (WHERE status = 'PENDING') AS pending FROM recipients
	), last_row AS (
		SELECT uid, device_id FROM page ORDER BY uid DESC, device_id DESC LIMIT 1
	), progress AS (
		UPDATE push_batches SET cursor_uid = (SELECT uid FROM last_row), cursor_device = (SELECT device_id FROM last_row),
			page_failures = 0, complete = (SELECT count(*) <= $8 FROM candidates)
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
