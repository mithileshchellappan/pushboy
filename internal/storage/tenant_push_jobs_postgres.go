package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

var (
	ErrTenantPushRecipientStale = errors.New("tenant push recipient changed")
	ErrTenantPushRecipientDone  = errors.New("tenant push recipient already claimed or finished")
)

type TenantJobReceipt struct {
	ID             string
	DeviceID       uuid.UUID
	RegistrationID uuid.UUID
	Status         model.DeliveryStatus
	StatusReason   string
	DispatchedAt   *time.Time
}

type TenantPushAttempt struct {
	Token               string
	Platform            model.Platform
	ProviderRef         model.ProviderRef
	CredentialVersion   int64
	RegistrationVersion int64
}

func (s *PostgresStore) CreateTenantUserJob(ctx context.Context, tenantID, userUID uuid.UUID, payload *model.NotificationPayload, scheduledAt *time.Time) (*PublishJob, error) {
	return s.createTenantPushJob(ctx, tenantID, uuid.NullUUID{UUID: userUID, Valid: true}, "", payload, scheduledAt)
}

func (s *PostgresStore) CreateTenantTopicJob(ctx context.Context, tenantID uuid.UUID, topicID string, payload *model.NotificationPayload, scheduledAt *time.Time) (*PublishJob, error) {
	if !validTenantResourceText(topicID, 128) || topicID == "." || topicID == ".." {
		return nil, Errors.NotFound
	}
	return s.createTenantPushJob(ctx, tenantID, uuid.NullUUID{}, topicID, payload, scheduledAt)
}

func (s *PostgresStore) createTenantPushJob(ctx context.Context, tenantID uuid.UUID, userUID uuid.NullUUID, topicID string, payload *model.NotificationPayload, scheduledAt *time.Time) (*PublishJob, error) {
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("serialize tenant push payload: %w", err)
	}
	jobID := uuid.NewString()
	status := model.NotificationJobStatusQueued
	if scheduledAt != nil {
		status = model.NotificationJobStatusScheduled
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		WITH target_user AS (
			SELECT uid FROM users WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL
			FOR KEY SHARE
		), target_topic AS (
			SELECT id FROM topics WHERE $2 IS NULL AND tenant_id = $1 AND id = $3
			FOR KEY SHARE
		), target AS (
			SELECT uid, NULL::text AS topic_id FROM target_user
			UNION ALL
			SELECT NULL::uuid, id FROM target_topic
		)
		INSERT INTO publish_jobs (id, tenant_id, user_uid, tenant_topic_id, payload, status, total_count,
			success_count, failure_count, created_at, scheduled_at)
		SELECT $4, a.id, target.uid, target.topic_id, $5, $6, 0, 0, 0, clock_timestamp(), $7
		FROM target JOIN tenants a ON a.id = $1 AND a.disabled_at IS NULL`,
		tenantID, userUID, topicID, jobID, payloadJSON, status, optionalTime(scheduledAt))
	if err != nil {
		return nil, fmt.Errorf("create tenant push job: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if inserted == 0 {
		return nil, Errors.NotFound
	}

	job, err := scanPublishJob(tx.QueryRowContext(ctx, `
		WITH target_users AS MATERIALIZED (
			SELECT $2::uuid AS uid, NULL::uuid AS normal_membership_id WHERE $2 IS NOT NULL
			UNION ALL
			SELECT m.user_uid, m.normal_membership_id
			FROM user_topic_subscriptions m
			JOIN users u ON u.tenant_id = m.tenant_id AND u.uid = m.user_uid AND u.deleted_at IS NULL
			WHERE $2 IS NULL AND m.tenant_id = $1 AND m.topic_id = $3 AND m.normal_subscribed_at IS NOT NULL
		), installations AS MATERIALIZED (
			SELECT d.id, d.ownership_version, CASE WHEN u.normal_membership_id IS NOT NULL THEN u.uid END AS user_uid,
				u.normal_membership_id
			FROM target_users u
			JOIN tenant_devices d ON d.tenant_id = $1 AND d.user_uid = u.uid AND d.retired_at IS NULL
		), audience AS (
			SELECT row_number() OVER ()::integer AS ordinal, t.id AS token_id, d.id AS device_id,
				d.ownership_version, t.registration_id, t.registration_version, p.id AS provider_config_id,
				p.credential_version, d.user_uid, d.normal_membership_id, route.skip_reason
			FROM installations d
			JOIN tokens t ON t.tenant_id = $1 AND t.device_id = d.id
			JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
			CROSS JOIN LATERAL (
				SELECT CASE WHEN NOT p.enabled THEN $5::text WHEN p.authorization_failed THEN $6::text END AS skip_reason
			) route
			WHERE t.superseded_at IS NULL AND NOT t.is_deleted
		), batches AS (
			SELECT (ordinal - 1) / 512 AS page, max(ordinal) AS last_ordinal, skip_reason,
				array_agg(ROW(ordinal, token_id, device_id, ownership_version, registration_id, registration_version,
					provider_config_id, credential_version, user_uid, normal_membership_id)::topic_push_recipient) AS recipients
			FROM audience GROUP BY (ordinal - 1) / 512, skip_reason
		), receipts AS (
			INSERT INTO delivery_receipts (id, job_id, token_id, status, status_reason, dispatched_at, tenant_id, device_id,
				ownership_version, registration_id, registration_version, provider_config_id, credential_version,
				user_uid, normal_membership_id)
			SELECT CASE WHEN $2 IS NULL THEN topic_push_receipt_id($4, ordinal) ELSE gen_random_uuid()::text END, $4, token_id,
				CASE WHEN skip_reason IS NULL THEN 'PENDING' ELSE 'SKIPPED' END,
				skip_reason, CASE WHEN skip_reason IS NOT NULL THEN statement_timestamp() END,
				$1, device_id, ownership_version, registration_id, registration_version, provider_config_id,
				credential_version, user_uid, normal_membership_id
			FROM batches b CROSS JOIN LATERAL unnest(b.recipients) r
			WHERE $2 IS NOT NULL OR b.page = 0 OR skip_reason IS NOT NULL
			RETURNING status
		), pages AS (
			INSERT INTO topic_push_pages (tenant_id, job_id, last_id, recipients)
			SELECT $1, $4, topic_push_receipt_id($4, last_ordinal), recipients
			FROM batches WHERE $2 IS NULL AND page > 0 AND skip_reason IS NULL
			RETURNING cardinality(recipients) AS n
		), counts AS (
			SELECT count(*) + COALESCE((SELECT sum(n) FROM pages), 0) AS total,
				count(*) FILTER (WHERE status = 'SKIPPED') AS skipped FROM receipts
		)
		UPDATE publish_jobs
		SET total_count = counts.total, skipped_count = counts.skipped
		FROM counts
		WHERE tenant_id = $1 AND id = $4
		RETURNING id, COALESCE(tenant_topic_id, ''), COALESCE(user_uid::text, ''), payload, status, total_count, success_count, failure_count,
			created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count`,
		tenantID, userUID, topicID, jobID, model.TenantPushReasonProviderDisabled, model.TenantPushReasonProviderAuthorizationFailed))
	if err != nil {
		return nil, fmt.Errorf("snapshot tenant push recipients: %w", err)
	}
	if job.Status == model.NotificationJobStatusQueued {
		handoffPayload, err := json.Marshal(queueHandoffJobRef{
			JobID:    job.ID,
			TenantID: tenantID.String(),
		})
		if err != nil {
			return nil, fmt.Errorf("marshal tenant push handoff: %w", err)
		}
		if err := insertQueueHandoffTx(ctx, tx, tenantID, QueueLanePush, QueueStageJob, job.ID, handoffPayload, DefaultQueueHandoffMaxAttempts); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tenant push job: %w", err)
	}
	return job, nil
}

func (s *PostgresStore) redactTenantUserJobs(ctx context.Context, tx *sql.Tx, tenantID, uid uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `
		SELECT id FROM publish_jobs WHERE tenant_id = $1 AND user_uid = $2 ORDER BY id FOR NO KEY UPDATE`,
		tenantID, uid); err != nil {
		return fmt.Errorf("lock deleted user's push jobs: %w", err)
	}

	_, err := tx.ExecContext(ctx, `
		WITH skipped AS (
			UPDATE delivery_receipts r
			SET status = 'SKIPPED', status_reason = $3, dispatched_at = statement_timestamp()
			FROM publish_jobs j
			WHERE j.tenant_id = $1 AND j.user_uid = $2 AND r.tenant_id = j.tenant_id AND r.job_id = j.id
				AND r.status = 'PENDING'
			RETURNING r.job_id
		), counts AS (
			SELECT job_id, count(*) AS added FROM skipped GROUP BY job_id
		), affected AS (
			SELECT j.id, j.skipped_count + COALESCE(c.added, 0) AS skipped_count,
				j.success_count + j.failure_count + j.skipped_count + j.unknown_count + COALESCE(c.added, 0) = j.total_count AS settled
			FROM publish_jobs j LEFT JOIN counts c ON c.job_id = j.id
			WHERE j.tenant_id = $1 AND j.user_uid = $2
		)
		UPDATE publish_jobs j SET payload = 'null'::jsonb, skipped_count = a.skipped_count,
			status = CASE WHEN j.status IN ('COMPLETED', 'FAILED') THEN j.status
				WHEN a.settled THEN 'COMPLETED' ELSE 'DISPATCHED' END,
			completed_at = CASE WHEN a.settled THEN COALESCE(j.completed_at, statement_timestamp()) ELSE j.completed_at END
		FROM affected a WHERE j.tenant_id = $1 AND j.user_uid = $2 AND j.id = a.id`, tenantID, uid, model.TenantPushReasonRecipientStale)
	if err != nil {
		return fmt.Errorf("redact deleted user's push jobs: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetTenantJob(ctx context.Context, tenantID uuid.UUID, jobID string) (*PublishJob, error) {
	job, err := scanPublishJob(s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(tenant_topic_id, ''), COALESCE(user_uid::text, ''), NULLIF(payload, 'null'::jsonb), status, total_count, success_count, failure_count,
			created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count
		FROM publish_jobs
		WHERE tenant_id = $1 AND id = $2`, tenantID, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read tenant push job: %w", err)
	}
	return job, nil
}

func (s *PostgresStore) ListTenantUserNotifications(ctx context.Context, tenantID, uid uuid.UUID, query NotificationListQuery) ([]PublishJob, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin tenant user notification read: %w", err)
	}
	defer tx.Rollback()

	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM users WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL)`, tenantID, uid).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check tenant user: %w", err)
	}
	if !exists {
		return nil, Errors.NotFound
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, '', user_uid::text, payload, status, total_count, success_count, failure_count,
			created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count
		FROM publish_jobs
		WHERE tenant_id = $1 AND user_uid = $2 AND ($3 = '' OR status = $3)
			AND ($4::timestamptz IS NULL OR (COALESCE(scheduled_at, created_at), id) < ($4, $5))
		ORDER BY COALESCE(scheduled_at, created_at) DESC, id DESC LIMIT $6`,
		tenantID, uid, query.Status, cursorTimeArg(query.Cursor.SortValue), query.Cursor.ID, query.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []PublishJob
	for rows.Next() {
		job, err := scanPublishJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, *job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tenant user notification read: %w", err)
	}
	return jobs, nil
}

func (s *PostgresStore) ListTenantJobReceipts(ctx context.Context, tenantID uuid.UUID, jobID, cursor string, limit int) ([]TenantJobReceipt, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM publish_jobs WHERE tenant_id = $1 AND id = $2)`, tenantID, jobID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check tenant push job: %w", err)
	}
	if !exists {
		return nil, Errors.NotFound
	}
	rows, err := s.db.QueryContext(ctx, `
		(SELECT id, device_id, registration_id, status, COALESCE(status_reason, ''), dispatched_at
		 FROM delivery_receipts
		 WHERE tenant_id = $1 AND job_id = $2 AND id > $3
		 ORDER BY id LIMIT $4)
		UNION ALL
		(SELECT topic_push_receipt_id($2, r.ordinal) AS id, r.device_id, r.registration_id,
			CASE WHEN p.skipped_at IS NULL THEN 'PENDING' ELSE 'SKIPPED' END,
			CASE WHEN p.skipped_at IS NULL THEN '' ELSE $5::text END, p.skipped_at
		 FROM (SELECT last_id, recipients, skipped_at FROM topic_push_pages
			   WHERE tenant_id = $1 AND job_id = $2 AND last_id > $3 ORDER BY last_id LIMIT $4) p
		 CROSS JOIN LATERAL unnest(p.recipients) r
		 WHERE topic_push_receipt_id($2, r.ordinal) > $3 ORDER BY p.last_id, r.ordinal LIMIT $4)
		ORDER BY id LIMIT $4`, tenantID, jobID, cursor, limit, model.TenantPushReasonEnqueueFailed)
	if err != nil {
		return nil, fmt.Errorf("list tenant push receipts: %w", err)
	}
	defer rows.Close()
	receipts := make([]TenantJobReceipt, 0)
	for rows.Next() {
		var receipt TenantJobReceipt
		var dispatchedAt sql.NullTime
		if err := rows.Scan(&receipt.ID, &receipt.DeviceID, &receipt.RegistrationID, &receipt.Status, &receipt.StatusReason, &dispatchedAt); err != nil {
			return nil, fmt.Errorf("read tenant push receipt: %w", err)
		}
		receipt.DispatchedAt = nullTimePtr(dispatchedAt)
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func (s *PostgresStore) GetTenantPushRecipientBatch(ctx context.Context, tenantID uuid.UUID, jobID, cursor string, batchSize int) ([]string, error) {
	var ids []string
	for {
		page, next, err := s.pendingPushRecipients(ctx, tenantID, jobID, cursor, batchSize-len(ids))
		if err != nil {
			return nil, err
		}
		ids = append(ids, page...)
		if next == "" {
			return ids, nil
		}
		if len(page) > 0 {
			cursor = page[len(page)-1]
		}
		// Moving a frozen page and inserting its receipts must commit together before any sender can claim it.
		_, err = s.db.ExecContext(ctx, `
			WITH page AS (
				DELETE FROM topic_push_pages
				WHERE tenant_id = $1 AND job_id = $2 AND last_id = $3 AND skipped_at IS NULL
					AND EXISTS (SELECT 1 FROM publish_jobs WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE)
				RETURNING recipients
			)
			INSERT INTO delivery_receipts (id, job_id, token_id, status, tenant_id, device_id, ownership_version,
				registration_id, registration_version, provider_config_id, credential_version, user_uid, normal_membership_id)
			SELECT topic_push_receipt_id($2, r.ordinal), $2, r.token_id, 'PENDING', $1, r.device_id, r.ownership_version,
				r.registration_id, r.registration_version, r.provider_config_id, r.credential_version, r.user_uid, r.normal_membership_id
			FROM page CROSS JOIN LATERAL unnest(page.recipients) r`, tenantID, jobID, next)
		if err != nil {
			return nil, fmt.Errorf("expand topic push page: %w", err)
		}
	}
}

func (s *PostgresStore) pendingPushRecipients(ctx context.Context, tenantID uuid.UUID, jobID, cursor string, batchSize int) ([]string, string, error) {
	rows, err := s.db.QueryContext(ctx, `
		(SELECT id, false AS staged FROM delivery_receipts
		 WHERE tenant_id = $1 AND job_id = $2 AND id > $3 AND status = 'PENDING'
		 ORDER BY id LIMIT $4)
		UNION ALL
		(SELECT last_id, true FROM topic_push_pages
		 WHERE tenant_id = $1 AND job_id = $2 AND last_id > $3 AND skipped_at IS NULL
		 ORDER BY last_id LIMIT 1)
		ORDER BY id LIMIT $4`, tenantID, jobID, cursor, batchSize)
	if err != nil {
		return nil, "", fmt.Errorf("list tenant push recipient IDs: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var staged bool
		if err := rows.Scan(&id, &staged); err != nil {
			return nil, "", fmt.Errorf("read tenant push recipient ID: %w", err)
		}
		if staged {
			return ids, id, nil
		}
		ids = append(ids, id)
	}
	return ids, "", rows.Err()
}

const tenantPushMembershipFilter = `WHERE d.tenant_topic_id IS NULL OR EXISTS (
				SELECT 1 FROM user_topic_subscriptions m
				WHERE m.tenant_id = d.tenant_id AND m.topic_id = d.tenant_topic_id AND m.user_uid = d.user_uid
					AND m.normal_membership_id = d.normal_membership_id AND m.normal_subscribed_at IS NOT NULL
				%s
			)`

var (
	tenantPushRecipientSelect    = tenantPushRecipientQuery("", fmt.Sprintf(tenantPushMembershipFilter, ""), "", "", "")
	tenantPushAdmissionSelect    = tenantPushRecipientQuery("FOR SHARE OF d", fmt.Sprintf(tenantPushMembershipFilter, "FOR SHARE OF m"), "FOR SHARE OF t", "FOR SHARE OF p", "FOR SHARE OF a")
	tenantPushInvalidationSelect = tenantPushRecipientQuery("FOR SHARE OF d", "", "FOR NO KEY UPDATE OF t", "FOR SHARE OF p", "FOR SHARE OF a")
)

func tenantPushRecipientQuery(installationLock, membershipFilter, registrationLock, routeLock, tenantLock string) string {
	return fmt.Sprintf(`
		WITH receipt AS MATERIALIZED (
			SELECT job_id, tenant_id, device_id, ownership_version, token_id, registration_id, registration_version,
				provider_config_id, credential_version, normal_membership_id, user_uid, claim_id, status
			FROM delivery_receipts
			WHERE tenant_id = $1 AND job_id = $2 AND id = $3
		), recipient AS MATERIALIZED (
			SELECT r.tenant_id, r.device_id, r.ownership_version, r.token_id, r.registration_id,
				r.registration_version, r.provider_config_id, r.credential_version, j.tenant_topic_id, r.normal_membership_id,
				CASE WHEN j.tenant_topic_id IS NULL THEN j.user_uid ELSE r.user_uid END AS user_uid
			FROM receipt r
			JOIN publish_jobs j ON j.id = r.job_id AND j.tenant_id = r.tenant_id
			WHERE r.claim_id = $4 AND r.status = 'SENDING'
		), installation AS MATERIALIZED (
			SELECT r.* FROM recipient r
			JOIN tenant_devices d ON d.tenant_id = r.tenant_id AND d.id = r.device_id AND d.user_uid = r.user_uid
				AND d.ownership_version = r.ownership_version AND d.retired_at IS NULL
			%s
		), registration AS MATERIALIZED (
			SELECT d.tenant_id, d.provider_config_id, d.credential_version, t.token, t.platform, t.registration_version
			FROM installation d
			JOIN tokens t ON t.id = d.token_id AND t.tenant_id = d.tenant_id AND t.device_id = d.device_id
				AND t.registration_id = d.registration_id
				AND d.registration_version BETWEEN COALESCE(t.registration_activation_version, t.registration_version) AND t.registration_version
				AND t.provider_config_id = d.provider_config_id AND t.superseded_at IS NULL AND NOT t.is_deleted
			%s
			%s
		), route AS MATERIALIZED (
			SELECT t.tenant_id, t.token, t.platform, p.id, p.credential_version, t.registration_version
			FROM registration t
			JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
				AND p.credential_version = t.credential_version AND p.enabled AND NOT p.authorization_failed
			%s
		)
		SELECT r.token, r.platform, r.id, r.credential_version, r.registration_version
		FROM route r JOIN tenants a ON a.id = r.tenant_id AND a.disabled_at IS NULL
		%s`, installationLock, membershipFilter, registrationLock, routeLock, tenantLock)
}

type tenantPushRecipientReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readTenantPushRecipient(ctx context.Context, db tenantPushRecipientReader, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID, lockForInvalidation bool) (TenantPushAttempt, error) {
	query := tenantPushRecipientSelect
	if lockForInvalidation {
		query = tenantPushInvalidationSelect
	}
	return scanTenantPushAttempt(db.QueryRowContext(ctx, query, tenantID, jobID, receiptID, claimID), tenantID)
}

func scanTenantPushAttempt(row *sql.Row, tenantID uuid.UUID) (TenantPushAttempt, error) {
	attempt := TenantPushAttempt{ProviderRef: model.ProviderRef{TenantID: tenantID}}
	err := row.Scan(&attempt.Token, &attempt.Platform, &attempt.ProviderRef.RouteID, &attempt.CredentialVersion, &attempt.RegistrationVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantPushAttempt{}, ErrTenantPushRecipientStale
	}
	if err != nil {
		return TenantPushAttempt{}, fmt.Errorf("check tenant push recipient: %w", err)
	}
	return attempt, nil
}

func (s *PostgresStore) ClaimTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (TenantPushAttempt, error) {
	if claimID == uuid.Nil {
		return TenantPushAttempt{}, ErrInvalidTenantResource
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return TenantPushAttempt{}, err
	}
	defer tx.Rollback()

	var status model.NotificationJobStatus
	err = tx.QueryRowContext(ctx, `
		SELECT status FROM publish_jobs WHERE tenant_id = $1 AND id = $2 FOR SHARE`, tenantID, jobID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantPushAttempt{}, ErrTenantPushRecipientDone
	}
	if err != nil {
		return TenantPushAttempt{}, fmt.Errorf("lock tenant push job: %w", err)
	}
	claimable := status == model.NotificationJobStatusQueued || status == model.NotificationJobStatusInProgress ||
		status == model.NotificationJobStatusDispatched
	result, err := tx.ExecContext(ctx, `
		UPDATE delivery_receipts SET status = 'SENDING', claim_id = $4, claimed_at = COALESCE(claimed_at, clock_timestamp())
		WHERE tenant_id = $1 AND job_id = $2 AND id = $3
			AND ((status = 'PENDING' AND $5) OR (status = 'SENDING' AND claim_id = $4))`,
		tenantID, jobID, receiptID, claimID, claimable)
	if err != nil {
		return TenantPushAttempt{}, fmt.Errorf("claim tenant push recipient: %w", err)
	}
	claimed, err := result.RowsAffected()
	if err != nil {
		return TenantPushAttempt{}, err
	}
	if claimed == 0 {
		return TenantPushAttempt{}, ErrTenantPushRecipientDone
	}

	attempt, attemptErr := readTenantPushRecipient(ctx, tx, tenantID, jobID, receiptID, claimID, false)
	if attemptErr != nil && !errors.Is(attemptErr, ErrTenantPushRecipientStale) {
		return TenantPushAttempt{}, attemptErr
	}
	if err := tx.Commit(); err != nil {
		return TenantPushAttempt{}, fmt.Errorf("commit tenant push recipient claim: %w", err)
	}
	return attempt, attemptErr
}

func (s *PostgresStore) CheckTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (TenantPushAttempt, error) {
	return scanTenantPushAttempt(s.db.QueryRowContext(ctx, tenantPushAdmissionSelect, tenantID, jobID, receiptID, claimID), tenantID)
}

func (s *PostgresStore) FinalizeTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE publish_jobs SET
			status = CASE WHEN success_count + failure_count + skipped_count + unknown_count = total_count
				THEN 'COMPLETED' ELSE 'DISPATCHED' END,
			completed_at = CASE WHEN success_count + failure_count + skipped_count + unknown_count = total_count
				THEN clock_timestamp() END
		WHERE tenant_id = $1 AND id = $2 AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')`, tenantID, jobID)
	return err
}

func (s *PostgresStore) RecordTenantPushFanoutFailure(ctx context.Context, tenantID uuid.UUID, jobID string) error {
	return retryTenantPushDBWithin(ctx, tenantPushDBRetryBudget, func(ctx context.Context) error {
		return s.failTenantJobDispatch(ctx, tenantID, jobID)
	}, retryableTenantPushWriteError)
}

func (s *PostgresStore) failTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var id string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM publish_jobs
		WHERE tenant_id = $1 AND id = $2
			AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
		FOR NO KEY UPDATE`, tenantID, jobID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock tenant push job for enqueue failure: %w", err)
	}
	if _, err := skipPendingTenantPushRecipients(ctx, tx, tenantID, jobID, true); err != nil {
		return err
	}
	if err := completeTenantPushJob(ctx, tx, tenantID, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

// skipPendingTenantPushRecipients runs with the publish job locked.
func skipPendingTenantPushRecipients(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string, fanoutFailed bool) (int64, error) {
	var skipped int64
	err := tx.QueryRowContext(ctx, `
		WITH skipped AS (
			UPDATE delivery_receipts
			SET status = 'SKIPPED', status_reason = $3, dispatched_at = clock_timestamp()
			WHERE tenant_id = $1 AND job_id = $2 AND status = 'PENDING'
			RETURNING id
		), skipped_pages AS (
			UPDATE topic_push_pages SET skipped_at = statement_timestamp()
			WHERE tenant_id = $1 AND job_id = $2 AND skipped_at IS NULL
			RETURNING cardinality(recipients) AS n
		), counts AS (
			SELECT count(*) + COALESCE((SELECT sum(n) FROM skipped_pages), 0) AS added FROM skipped
		)
		UPDATE publish_jobs SET status = CASE WHEN counts.added > 0 OR ($4 AND status <> 'DISPATCHED') THEN 'FAILED' ELSE status END,
			skipped_count = skipped_count + counts.added
		FROM counts WHERE tenant_id = $1 AND id = $2
		RETURNING counts.added`, tenantID, jobID, model.TenantPushReasonEnqueueFailed, fanoutFailed).Scan(&skipped)
	if err != nil {
		return 0, fmt.Errorf("record tenant push enqueue failure: %w", err)
	}
	return skipped, nil
}

func completeTenantPushJob(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE publish_jobs SET completed_at = clock_timestamp(),
			status = CASE WHEN status = 'FAILED' THEN status ELSE 'COMPLETED' END
		WHERE tenant_id = $1 AND id = $2 AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED', 'FAILED')
			AND completed_at IS NULL AND success_count + failure_count + skipped_count + unknown_count = total_count`, tenantID, jobID)
	return err
}

func (s *PostgresStore) GetRecoverableTenantPushJobs(ctx context.Context, minAge time.Duration, limit int, excluded ...string) ([]PublishJob, error) {
	if limit < 1 {
		return nil, ErrInvalidTenantResource
	}
	if minAge < 0 {
		minAge = 0
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT j.id, COALESCE(j.tenant_topic_id, ''), COALESCE(j.user_uid::text, ''), j.payload, j.status,
			j.total_count, j.success_count, j.failure_count, j.created_at, j.completed_at, j.scheduled_at,
			j.tenant_id, j.skipped_count, j.unknown_count
		FROM publish_jobs j
		WHERE j.tenant_id IS NOT NULL
			AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
			AND j.payload IS NOT NULL AND j.payload <> 'null'::jsonb
			AND COALESCE(j.scheduled_at, j.created_at) <= statement_timestamp() - make_interval(secs => $2)
			AND j.id <> ALL(COALESCE($3::text[], ARRAY[]::text[]))
			AND (EXISTS (
				SELECT 1 FROM delivery_receipts r
				WHERE r.tenant_id = j.tenant_id AND r.job_id = j.id AND r.status = 'PENDING'
			) OR EXISTS (
				SELECT 1 FROM topic_push_pages p
				WHERE p.tenant_id = j.tenant_id AND p.job_id = j.id AND p.skipped_at IS NULL
			))
			AND NOT EXISTS (
				SELECT 1 FROM queue_handoffs q
				WHERE q.tenant_id = j.tenant_id AND q.lane = 'push' AND q.stage = 'job'
					AND q.dedupe_key = j.id AND q.status IN ('PENDING', 'DEAD_LETTERED')
			)
		ORDER BY COALESCE(j.scheduled_at, j.created_at) ASC, j.id ASC
		LIMIT $1`, limit, minAge.Seconds(), pq.Array(excluded))
	if err != nil {
		return nil, fmt.Errorf("list recoverable tenant push jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var jobs []PublishJob
	for rows.Next() {
		job, err := scanPublishJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan recoverable tenant push job: %w", err)
		}
		jobs = append(jobs, *job)
	}
	return jobs, rows.Err()
}

func (s *PostgresStore) ReconcileTenantPushJobs(ctx context.Context, claimTimeout, minSettleAge time.Duration, limit int) error {
	if limit < 1 || claimTimeout <= 0 {
		return ErrInvalidTenantResource
	}
	if minSettleAge < 0 {
		minSettleAge = 0
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT tenant_id, job_id
		FROM delivery_receipts
		WHERE job_id IS NOT NULL AND tenant_id IS NOT NULL
			AND status = 'SENDING' AND claimed_at <= statement_timestamp() - make_interval(secs => $2)
		ORDER BY tenant_id, job_id
		LIMIT $1`, limit, claimTimeout.Seconds())
	if err != nil {
		return fmt.Errorf("list expired tenant push claims: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type jobKey struct {
		tenantID uuid.UUID
		id       string
	}
	var expiredJobs []jobKey
	for rows.Next() {
		var key jobKey
		if err := rows.Scan(&key.tenantID, &key.id); err != nil {
			return fmt.Errorf("scan expired tenant push claim job: %w", err)
		}
		expiredJobs = append(expiredJobs, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range expiredJobs {
		if err := s.expireTenantPushJobClaims(ctx, key.tenantID, key.id, claimTimeout); err != nil {
			return err
		}
	}

	if _, err := s.db.ExecContext(ctx, `
		WITH settled AS (
			SELECT tenant_id, id
			FROM publish_jobs
			WHERE tenant_id IS NOT NULL
				AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
				AND completed_at IS NULL
				AND success_count + failure_count + skipped_count + unknown_count = total_count
				AND COALESCE(scheduled_at, created_at) <= statement_timestamp() - make_interval(secs => $2)
			ORDER BY COALESCE(scheduled_at, created_at) ASC, id ASC
			LIMIT $1
			FOR NO KEY UPDATE SKIP LOCKED
		)
		UPDATE publish_jobs j
		SET status = 'COMPLETED', completed_at = clock_timestamp()
		FROM settled s
		WHERE j.tenant_id = s.tenant_id AND j.id = s.id`, limit, minSettleAge.Seconds()); err != nil {
		return fmt.Errorf("settle orphaned tenant push jobs: %w", err)
	}
	return nil
}

func (s *PostgresStore) expireTenantPushJobClaims(ctx context.Context, tenantID uuid.UUID, jobID string, claimTimeout time.Duration) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var locked string
	err = tx.QueryRowContext(ctx, `
		SELECT id FROM publish_jobs
		WHERE tenant_id = $1 AND id = $2
			AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED', 'FAILED')
		FOR NO KEY UPDATE SKIP LOCKED`, tenantID, jobID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock tenant push job for claim expiration: %w", err)
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE delivery_receipts
		SET status = 'UNKNOWN', status_reason = $3, dispatched_at = clock_timestamp()
		WHERE tenant_id = $1 AND job_id = $2
			AND status = 'SENDING' AND claimed_at <= statement_timestamp() - make_interval(secs => $4)`,
		tenantID, jobID, model.TenantPushReasonDeliveryUnknown, claimTimeout.Seconds())
	if err != nil {
		return fmt.Errorf("expire tenant push claims: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE publish_jobs SET unknown_count = unknown_count + $3
		WHERE tenant_id = $1 AND id = $2`, tenantID, jobID, count); err != nil {
		return fmt.Errorf("count expired tenant push claims: %w", err)
	}
	if err := completeTenantPushJob(ctx, tx, tenantID, jobID); err != nil {
		return err
	}
	return tx.Commit()
}
