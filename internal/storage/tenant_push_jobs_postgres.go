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
)

type TenantJobReceipt struct {
	ID             string
	DeviceID       uuid.UUID
	RegistrationID uuid.UUID
	Status         model.DeliveryStatus
	StatusReason   string
	DispatchedAt   *time.Time
	RetryAt        *time.Time `json:",omitempty"`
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
        )
        SELECT created_at FROM accepted`, tenantID, userUID, topicID, jobID, payloadJSON, status,
		optionalTime(schedule.ScheduledAt), optionalTime(schedule.ExpiresAt)).Scan(&job.CreatedAt)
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
	_, err := tx.ExecContext(ctx, `
        WITH redacted AS (UPDATE publish_jobs SET payload = 'null'::jsonb,
            status = CASE WHEN completed_at IS NOT NULL OR status='FAILED' THEN status WHEN batch_count=0 THEN 'COMPLETED' ELSE 'DISPATCHED' END,
            coverage = CASE WHEN completed_at IS NULL AND batch_count=0 THEN 'unscanned' ELSE coverage END,
            completed_at = CASE WHEN batch_count=0 THEN coalesce(completed_at,clock_timestamp()) ELSE completed_at END
        WHERE tenant_id=$1 AND user_uid=$2 RETURNING id,completed_at)
        UPDATE push_batches SET available_at=statement_timestamp()
        WHERE tenant_id=$1 AND job_id IN (SELECT id FROM redacted WHERE completed_at IS NULL)
            AND NOT complete AND lease_until IS NULL`, tenantID, uid)
	return err
}

const readPushJob = `
    SELECT j.id, coalesce(j.tenant_topic_id,''), coalesce(j.user_uid::text,''), NULLIF(j.payload,'null'::jsonb), j.status,
        j.total_count + coalesce(b.total,0), j.success_count + coalesce(b.accepted,0), j.failure_count + coalesce(b.failed,0),
        j.created_at, j.completed_at, j.scheduled_at, j.tenant_id, j.skipped_count + coalesce(b.skipped,0),
        j.unknown_count + coalesce(b.unknown,0), j.expires_at, j.coverage
    FROM publish_jobs j LEFT JOIN LATERAL (
        SELECT sum(total_count) total, sum(success_count) accepted, sum(failure_count) failed,
            sum(skipped_count) skipped, sum(unknown_count) unknown
        FROM push_batches WHERE tenant_id=j.tenant_id AND job_id=j.id AND j.completed_at IS NULL
    ) b ON true `

func (s *PostgresStore) GetTenantJob(ctx context.Context, tenantID uuid.UUID, jobID string) (*PublishJob, error) {
	job, err := scanPublishJob(s.db.QueryRowContext(ctx, readPushJob+`WHERE tenant_id = $1 AND id = $2`, tenantID, jobID))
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
	rows, err := tx.QueryContext(ctx, readPushJob+`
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
        (SELECT id::text, (target->>'device_id')::uuid, (target->>'registration_id')::uuid, status, reason, dispatched_at, retry_at
            FROM push_exceptions WHERE tenant_id=$1 AND job_id=$2 AND id>coalesce(nullif($3,'')::uuid,'00000000-0000-0000-0000-000000000000')
            ORDER BY push_exceptions.id LIMIT $4)
        UNION ALL
        (SELECT id, device_id, registration_id, status, COALESCE(status_reason, ''), dispatched_at, NULL
            FROM delivery_receipts WHERE tenant_id=$1 AND job_id=$2 AND id>$3 AND status='PENDING'
            ORDER BY id LIMIT $4)
        UNION ALL
        (SELECT id, device_id, registration_id, status, COALESCE(status_reason, ''), dispatched_at, NULL
            FROM delivery_receipts WHERE tenant_id=$1 AND job_id=$2 AND id>$3 AND status<>'PENDING'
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
		if err := rows.Scan(&receipt.ID, &receipt.DeviceID, &receipt.RegistrationID, &receipt.Status, &receipt.StatusReason, &dispatchedAt, &receipt.RetryAt); err != nil {
			return nil, fmt.Errorf("read tenant push receipt: %w", err)
		}
		receipt.DispatchedAt = nullTimePtr(dispatchedAt)
		receipts = append(receipts, receipt)
	}
	return receipts, rows.Err()
}

func (s *PostgresStore) RecordTenantPushFanoutFailure(ctx context.Context, tenantID uuid.UUID, jobID string) error {
	return retryTenantPushDBWithin(ctx, tenantPushDBRetryBudget, func(ctx context.Context) error {
		_, err := s.db.ExecContext(ctx, `UPDATE publish_jobs SET status='FAILED', coverage='unscanned', completed_at=clock_timestamp()
            WHERE tenant_id=$1 AND id=$2 AND batch_count=0 AND status='QUEUED' AND completed_at IS NULL`, tenantID, jobID)
		return err
	}, retryableTenantPushWriteError)
}

func (s *PostgresStore) FinalizeTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error {
	_, err := s.db.ExecContext(ctx, `
        WITH ready AS MATERIALIZED (
            SELECT batch_count, payload='null'::jsonb AS redacted FROM publish_jobs
            WHERE tenant_id=$1 AND id=$2 AND completed_at IS NULL AND remaining_batches=0 AND batch_count>0
            FOR NO KEY UPDATE
        ), totals AS (
            SELECT sum(total_count) total, sum(success_count) accepted, sum(failure_count) failed,
                sum(skipped_count) skipped, sum(unknown_count) unknown, bool_or(stopped) stopped,
                bool_and(scanned) scanned, count(*) batches
            FROM push_batches WHERE tenant_id=$1 AND job_id=$2 AND complete
        ), finalized AS (
            UPDATE publish_jobs j SET total_count=t.total, success_count=t.accepted, failure_count=t.failed,
                skipped_count=t.skipped, unknown_count=t.unknown, completed_at=clock_timestamp(),
                scan_complete=t.scanned, coverage=CASE WHEN t.scanned THEN 'complete' WHEN t.total=0 THEN 'unscanned' ELSE 'partial' END,
                status=CASE WHEN j.status='FAILED' OR (t.stopped AND NOT r.redacted) THEN 'FAILED' ELSE 'COMPLETED' END
            FROM ready r, totals t WHERE j.tenant_id=$1 AND j.id=$2 AND r.batch_count=t.batches
                AND t.total=t.accepted+t.failed+t.skipped+t.unknown
                AND NOT EXISTS (SELECT FROM push_exceptions WHERE tenant_id=$1 AND job_id=$2 AND retry_at IS NOT NULL)
            RETURNING j.id
        )
        DELETE FROM push_batches WHERE tenant_id=$1 AND job_id IN (SELECT id FROM finalized)`, tenantID, jobID)
	return err
}

func (s *PostgresStore) GetRecoverableTenantPushJobs(ctx context.Context, minAge time.Duration, limit int, excluded ...string) ([]PublishJob, error) {
	if limit < 1 {
		return nil, ErrInvalidTenantResource
	}
	return readPushOffers(s.db.QueryContext(ctx, `
        WITH due AS (
            (SELECT id,tenant_id,coalesce(scheduled_at,created_at) due_at FROM publish_jobs
             WHERE tenant_id IS NOT NULL AND completed_at IS NULL AND status <> 'SCHEDULED' AND remaining_batches=0
               AND coalesce(scheduled_at,created_at)<=statement_timestamp()-make_interval(secs=>$2)
               AND id<>ALL(coalesce($3::text[],ARRAY[]::text[]))
             ORDER BY coalesce(scheduled_at,created_at),id LIMIT $1)
            UNION ALL
            (SELECT job_id,tenant_id,greatest(available_at,lease_until) FROM push_batches
             WHERE NOT complete AND greatest(available_at,lease_until)<=statement_timestamp()
             ORDER BY greatest(available_at,lease_until),job_id LIMIT $1)
        )
        SELECT j.id,j.payload,j.tenant_id
        FROM (SELECT tenant_id,id,min(due_at) due_at FROM due GROUP BY tenant_id,id) d
        JOIN publish_jobs j USING (tenant_id,id) WHERE j.completed_at IS NULL
        ORDER BY d.due_at,j.id LIMIT $1`, limit, max(0, minAge.Seconds()), pq.Array(excluded)))
}

func readPushOffers(rows *sql.Rows, err error) ([]PublishJob, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []PublishJob
	for rows.Next() {
		var j PublishJob
		var data []byte
		if err := rows.Scan(&j.ID, &data, &j.TenantID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &j.Payload); err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}
