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
	ErrTenantPushExpired        = fmt.Errorf("%w: job expired", ErrTenantPushRecipientStale)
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

func (s *PostgresStore) CreateTenantUserJob(ctx context.Context, tenantID, userUID uuid.UUID, payload *model.NotificationPayload, schedule PushSchedule) (*PublishJob, error) {
	return s.createTenantPushJob(ctx, tenantID, uuid.NullUUID{UUID: userUID, Valid: true}, "", payload, schedule)
}

func (s *PostgresStore) CreateTenantTopicJob(ctx context.Context, tenantID uuid.UUID, topicID string, payload *model.NotificationPayload, schedule PushSchedule) (*PublishJob, error) {
	if !validTenantResourceText(topicID, 128) || topicID == "." || topicID == ".." {
		return nil, Errors.NotFound
	}
	return s.createTenantPushJob(ctx, tenantID, uuid.NullUUID{}, topicID, payload, schedule)
}

func (s *PostgresStore) createTenantPushJob(ctx context.Context, tenantID uuid.UUID, userUID uuid.NullUUID, topicID string, payload *model.NotificationPayload, schedule PushSchedule) (*PublishJob, error) {
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("serialize tenant push payload: %w", err)
	}
	jobID := uuid.NewString()
	status := model.NotificationJobStatusQueued
	if schedule.ScheduledAt != nil {
		status = model.NotificationJobStatusScheduled
	}
	job := &PublishJob{
		ID: jobID, TenantID: tenantID, TopicID: topicID, Payload: payload,
		Status: status, ScheduledAt: schedule.ScheduledAt, ExpiresAt: schedule.ExpiresAt,
	}
	if userUID.Valid {
		job.UserID = userUID.UUID.String()
	}
	err = s.db.QueryRowContext(ctx, `
		WITH target_user AS (
			SELECT uid FROM users WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL
			FOR SHARE
		), target_topic AS (
			SELECT id, push_generation FROM topics WHERE $2 IS NULL AND tenant_id = $1 AND id = $3
			FOR KEY SHARE
		), target AS (
			SELECT uid, NULL::text AS topic_id, NULL::uuid AS generation FROM target_user
			UNION ALL
			SELECT NULL::uuid, id, push_generation FROM target_topic
		), accepted AS (
			INSERT INTO publish_jobs (id, tenant_id, user_uid, tenant_topic_id, topic_generation, payload, status,
				total_count, success_count, failure_count, created_at, scheduled_at, expires_at, scan_complete)
			SELECT $4, a.id, target.uid, target.topic_id, target.generation, $5, $6, 0, 0, 0, clock_timestamp(), $7, $8, false
			FROM target JOIN tenants a ON a.id = $1 AND a.disabled_at IS NULL
			RETURNING id, tenant_id, status, created_at
		), handoff AS (
			INSERT INTO queue_handoffs (id, tenant_id, lane, stage, dedupe_key, payload, status, attempt_count, max_attempts, next_attempt_at)
			SELECT gen_random_uuid(), tenant_id, 'push', 'job', id,
				jsonb_build_object('jobId', id, 'tenantId', tenant_id::text), 'PENDING', 0, $9, clock_timestamp()
			FROM accepted WHERE status = 'QUEUED'
		)
		SELECT created_at FROM accepted`, tenantID, userUID, topicID, jobID, payloadJSON, status,
		optionalTime(schedule.ScheduledAt), optionalTime(schedule.ExpiresAt), DefaultQueueHandoffMaxAttempts).Scan(&job.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("create tenant push job: %w", err)
	}
	job.CreatedAt = job.CreatedAt.UTC()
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
		UPDATE publish_jobs j SET payload = 'null'::jsonb, scan_complete = true, skipped_count = a.skipped_count,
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
			created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count, expires_at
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
			created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count, expires_at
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
			WHERE tenant_id = $1 AND job_id = $2 AND id > $3 AND status = 'PENDING'
			ORDER BY id LIMIT $4)
		UNION ALL
		(SELECT id, device_id, registration_id, status, COALESCE(status_reason, ''), dispatched_at
			FROM delivery_receipts
			WHERE tenant_id = $1 AND job_id = $2 AND id > $3 AND status <> 'PENDING'
			ORDER BY id LIMIT $4)
		ORDER BY id LIMIT $4`, tenantID, jobID, cursor, limit)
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
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM delivery_receipts
		WHERE tenant_id = $1 AND job_id = $2 AND id > $3 AND status = 'PENDING'
			AND EXISTS (SELECT 1 FROM publish_jobs WHERE tenant_id = $1 AND id = $2
				AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED') AND (expires_at IS NULL OR expires_at > statement_timestamp()))
		ORDER BY id LIMIT $4`, tenantID, jobID, cursor, batchSize)
	if err != nil {
		return nil, fmt.Errorf("list tenant push recipient IDs: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read tenant push recipient ID: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

const tenantPushMembershipFilter = `WHERE d.tenant_topic_id IS NULL OR EXISTS (
				SELECT 1 FROM user_topic_subscriptions m
				WHERE m.tenant_id = d.tenant_id AND m.topic_id = d.tenant_topic_id AND m.user_uid = d.user_uid
					AND m.normal_membership_id = d.normal_membership_id AND m.normal_subscribed_at IS NOT NULL
				%s
			)`

const tenantPushRecipientColumns = `r.tenant_id, r.device_id, r.ownership_version, r.token_id, r.registration_id,
				r.registration_version, r.provider_config_id, r.credential_version, j.tenant_topic_id, r.normal_membership_id, j.status, j.expires_at,
				CASE WHEN j.tenant_topic_id IS NULL THEN j.user_uid ELSE r.user_uid END AS user_uid`

const tenantPushReadReceipt = `
		WITH receipt AS MATERIALIZED (
			SELECT job_id, tenant_id, device_id, ownership_version, token_id, registration_id, registration_version,
				provider_config_id, credential_version, normal_membership_id, user_uid, claim_id, status
			FROM delivery_receipts
			WHERE tenant_id = $1 AND job_id IS NOT DISTINCT FROM $2 AND id = $3
		), recipient AS MATERIALIZED (
			SELECT ` + tenantPushRecipientColumns + `%s
			FROM receipt r
			JOIN publish_jobs j ON j.id = r.job_id AND j.tenant_id = r.tenant_id
			WHERE r.claim_id = $4 AND r.status = 'SENDING'
		), `

var (
	tenantPushClaim = `
		WITH locked_job AS MATERIALIZED (
			SELECT status, expires_at, user_uid, tenant_topic_id, payload->>'os' AS target_os
			FROM publish_jobs WHERE tenant_id = $1 AND id = $2 FOR SHARE
		), recipient AS (
			UPDATE delivery_receipts r SET status = 'SENDING', claim_id = $4, claimed_at = COALESCE(r.claimed_at, clock_timestamp())
			FROM locked_job j
			WHERE r.tenant_id = $1 AND r.job_id IS NOT DISTINCT FROM $2 AND r.id = $3
				AND (j.expires_at IS NULL OR j.expires_at > clock_timestamp())
				AND ((r.status = 'PENDING' AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED'))
					OR (r.status = 'SENDING' AND r.claim_id = $4))
			RETURNING ` + tenantPushRecipientColumns + `, j.target_os
		), eligible AS (
			WITH ` + tenantPushEligibility("", fmt.Sprintf(tenantPushMembershipFilter, ""), "", "", "") + `
		)
		SELECT e.* FROM recipient LEFT JOIN eligible e ON true`
	tenantPushAdmissionSelect = fmt.Sprintf(tenantPushReadReceipt, ", j.payload->>'os' AS target_os") +
		tenantPushEligibility("FOR SHARE OF u, d", fmt.Sprintf(tenantPushMembershipFilter, "FOR SHARE OF m"), "FOR SHARE OF t", "FOR SHARE OF p", "FOR SHARE OF a")
	tenantPushInvalidationSelect = fmt.Sprintf(tenantPushReadReceipt, "") +
		tenantPushEligibility("FOR SHARE OF d", "", "FOR NO KEY UPDATE OF t", "FOR SHARE OF p", "FOR SHARE OF a")
)

func tenantPushEligibility(installationLock, membershipFilter, registrationLock, routeLock, tenantLock string) string {
	eligible, expired, owner := "", "false", ""
	if membershipFilter != "" {
		owner = `AND (r.target_os IS NULL OR lower(d.os) = r.target_os)
			JOIN users u ON u.tenant_id = r.tenant_id AND u.uid = r.user_uid AND u.deleted_at IS NULL
			`
		eligible = "WHERE status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED', 'FAILED')"
		expired = "expires_at IS NOT NULL AND expires_at <= clock_timestamp()"
	}
	return fmt.Sprintf(`installation AS MATERIALIZED (
			SELECT r.* FROM recipient r
			JOIN devices d ON d.tenant_id = r.tenant_id AND d.id = r.device_id AND d.user_uid = r.user_uid
				AND d.ownership_version = r.ownership_version AND d.retired_at IS NULL
			%s%s
		), registration AS MATERIALIZED (
			SELECT d.tenant_id, d.provider_config_id, d.credential_version, t.token, t.platform, t.registration_version, d.status, d.expires_at
			FROM installation d
			JOIN tokens t ON t.id = d.token_id AND t.tenant_id = d.tenant_id AND t.device_id = d.device_id
				AND t.registration_id = d.registration_id
				AND d.registration_version BETWEEN COALESCE(t.registration_activation_version, t.registration_version) AND t.registration_version
				AND t.provider_config_id = d.provider_config_id AND t.superseded_at IS NULL AND NOT t.is_deleted
			%s
			%s
		), route AS MATERIALIZED (
			SELECT t.tenant_id, t.token, t.platform, p.id, p.credential_version, t.registration_version, t.status, t.expires_at
			FROM registration t
			JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
				AND p.credential_version = t.credential_version AND p.enabled AND NOT p.authorization_failed
			%s
		), admitted AS MATERIALIZED (
			SELECT r.* FROM route r JOIN tenants a ON a.id = r.tenant_id AND a.disabled_at IS NULL
			%s
		)
		SELECT token, platform, id, credential_version, registration_version, %s FROM admitted
		%s`, owner, installationLock, membershipFilter, registrationLock, routeLock, tenantLock, expired, eligible)
}

func scanTenantPushAttempt(row *sql.Row, tenantID uuid.UUID) (TenantPushAttempt, error) {
	attempt := TenantPushAttempt{ProviderRef: model.ProviderRef{TenantID: tenantID}}
	var expired bool
	err := row.Scan(&attempt.Token, &attempt.Platform, &attempt.ProviderRef.RouteID, &attempt.CredentialVersion, &attempt.RegistrationVersion, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return TenantPushAttempt{}, ErrTenantPushRecipientStale
	}
	if err != nil {
		return TenantPushAttempt{}, fmt.Errorf("check tenant push recipient: %w", err)
	}
	if expired {
		return TenantPushAttempt{}, ErrTenantPushExpired
	}
	return attempt, nil
}

func (s *PostgresStore) ClaimTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (TenantPushAttempt, error) {
	if claimID == uuid.Nil {
		return TenantPushAttempt{}, ErrInvalidTenantResource
	}
	if err := s.pushSlots.acquire(ctx); err != nil {
		return TenantPushAttempt{}, err
	}
	defer s.pushSlots.release()
	claim, err := s.pushClaim.prepare(ctx, s.db, tenantPushClaim)
	if err != nil {
		return TenantPushAttempt{}, fmt.Errorf("prepare push claim: %w", err)
	}
	var token, platform sql.NullString
	var route uuid.NullUUID
	var credentialVersion, registrationVersion sql.NullInt64
	var expired sql.NullBool
	for range 2 {
		err = claim.QueryRowContext(ctx, tenantID, jobID, receiptID, claimID).
			Scan(&token, &platform, &route, &credentialVersion, &registrationVersion, &expired)
		if !errors.Is(err, sql.ErrNoRows) {
			break
		}
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return TenantPushAttempt{}, ErrTenantPushRecipientDone
	case err != nil:
		return TenantPushAttempt{}, fmt.Errorf("claim tenant push recipient: %w", err)
	case !route.Valid:
		return TenantPushAttempt{}, ErrTenantPushRecipientStale
	case expired.Bool:
		return TenantPushAttempt{}, ErrTenantPushExpired
	}
	return TenantPushAttempt{
		Token: token.String, Platform: model.Platform(platform.String),
		ProviderRef:       model.ProviderRef{TenantID: tenantID, RouteID: route.UUID},
		CredentialVersion: credentialVersion.Int64, RegistrationVersion: registrationVersion.Int64,
	}, nil
}

func (s *PostgresStore) CheckTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (TenantPushAttempt, error) {
	if err := s.pushSlots.acquire(ctx); err != nil {
		return TenantPushAttempt{}, err
	}
	defer s.pushSlots.release()
	admission, err := s.pushAdmission.prepare(ctx, s.db, tenantPushAdmissionSelect)
	if err != nil {
		return TenantPushAttempt{}, fmt.Errorf("prepare push admission: %w", err)
	}
	return scanTenantPushAttempt(admission.QueryRowContext(ctx, tenantID, jobID, receiptID, claimID), tenantID)
}

func (s *PostgresStore) FinalizeTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE publish_jobs SET
			status = CASE WHEN success_count + failure_count + skipped_count + unknown_count = total_count
				THEN 'COMPLETED' ELSE 'DISPATCHED' END,
			completed_at = CASE WHEN success_count + failure_count + skipped_count + unknown_count = total_count
				THEN clock_timestamp() END
		WHERE tenant_id = $1 AND id = $2 AND scan_complete AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')`, tenantID, jobID)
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
		WHERE tenant_id = $1 AND id = $2 AND remaining_batches = 0
			AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
		FOR NO KEY UPDATE`, tenantID, jobID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock tenant push job for enqueue failure: %w", err)
	}
	return failPushFanout(ctx, tx, tenantID, jobID)
}

func failPushFanout(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string) error {
	if _, err := skipPendingTenantPushRecipients(ctx, tx, tenantID, jobID, true, model.TenantPushReasonEnqueueFailed); err != nil {
		return err
	}
	if err := completeTenantPushJob(ctx, tx, tenantID, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

func skipPendingTenantPushRecipients(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string, fanoutFailed bool, reason string) (int64, error) {
	var skipped int64
	err := tx.QueryRowContext(ctx, `
		WITH skipped AS (
			UPDATE delivery_receipts
			SET status = 'SKIPPED', status_reason = $3, dispatched_at = clock_timestamp()
			WHERE tenant_id = $1 AND job_id = $2 AND status = 'PENDING'
			RETURNING id
		), counts AS (
			SELECT count(*) AS added FROM skipped
		)
		UPDATE publish_jobs SET status = CASE WHEN NOT scan_complete OR counts.added > 0 OR ($4 AND status <> 'DISPATCHED') THEN 'FAILED' ELSE status END,
			skipped_count = skipped_count + counts.added
		FROM counts WHERE tenant_id = $1 AND id = $2
		RETURNING counts.added`, tenantID, jobID, reason, fanoutFailed).Scan(&skipped)
	if err != nil {
		return 0, fmt.Errorf("record tenant push enqueue failure: %w", err)
	}
	return skipped, nil
}

func completeTenantPushJob(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE publish_jobs SET completed_at = clock_timestamp(),
			status = CASE WHEN status = 'FAILED' THEN status ELSE 'COMPLETED' END
		WHERE tenant_id = $1 AND id = $2 AND status IN ('IN_PROGRESS', 'DISPATCHED', 'FAILED') AND (scan_complete OR status = 'FAILED')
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
			j.tenant_id, j.skipped_count, j.unknown_count, j.expires_at
		FROM publish_jobs j
		WHERE j.tenant_id IS NOT NULL
			AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
			AND j.payload IS NOT NULL AND j.payload <> 'null'::jsonb
			AND COALESCE(j.scheduled_at, j.created_at) <= statement_timestamp() - make_interval(secs => $2)
			AND (
				(j.remaining_batches > 0 AND NOT j.scan_complete AND (
					j.expires_at <= statement_timestamp() OR EXISTS (
						SELECT 1 FROM push_batches b WHERE b.tenant_id = j.tenant_id AND b.job_id = j.id
							AND NOT b.complete AND b.available_at <= statement_timestamp()
							AND (b.lease_until IS NULL OR b.lease_until <= statement_timestamp())
					)
				))
				OR (j.id <> ALL(COALESCE($3::text[], ARRAY[]::text[])) AND (
					(NOT j.scan_complete AND j.batch_count = 0) OR (
						SELECT true FROM delivery_receipts r
						WHERE r.tenant_id = j.tenant_id AND r.job_id = j.id AND r.status = 'PENDING'
						ORDER BY r.id LIMIT 1
					)
				))
			)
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
			WHERE tenant_id IS NOT NULL AND scan_complete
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
