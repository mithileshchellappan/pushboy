package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	QueueLanePush         = "push"
	QueueLaneLiveActivity = "live_activity"

	QueueStageJob = "job"

	QueueHandoffPending      = "PENDING"
	QueueHandoffPublished    = "PUBLISHED"
	QueueHandoffDeadLettered = "DEAD_LETTERED"

	DefaultQueueHandoffMaxAttempts = 10
	maxQueueHandoffErrorLen        = 512
)

type QueueHandoff struct {
	ID             uuid.UUID
	TenantID       uuid.UUID
	Lane           string
	Stage          string
	DedupeKey      string
	Payload        json.RawMessage
	Status         string
	AttemptCount   int
	MaxAttempts    int
	NextAttemptAt  time.Time
	LeaseOwner     string
	LeaseExpiresAt *time.Time
	PublishedAt    *time.Time
	DeadLetteredAt *time.Time
	LastError      string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

type queueHandoffJobRef struct {
	JobID      string `json:"jobId,omitempty"`
	DispatchID string `json:"dispatchId,omitempty"`
	TenantID   string `json:"tenantId"`
}

func insertQueueHandoffTx(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, lane, stage, dedupeKey string, payload json.RawMessage, maxAttempts int) error {
	if tenantID == uuid.Nil || dedupeKey == "" || len(payload) == 0 {
		return ErrInvalidTenantResource
	}
	if maxAttempts < 1 {
		maxAttempts = DefaultQueueHandoffMaxAttempts
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('queue_handoffs') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("check queue_handoffs table: %w", err)
	}
	if !exists {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO queue_handoffs (id, tenant_id, lane, stage, dedupe_key, payload, status, attempt_count, max_attempts, next_attempt_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'PENDING', 0, $7, clock_timestamp())
		ON CONFLICT (lane, stage, dedupe_key) DO NOTHING`,
		uuid.New(), tenantID, lane, stage, dedupeKey, payload, maxAttempts)
	if err != nil {
		return fmt.Errorf("insert queue handoff (%s/%s/%s): %w", lane, stage, dedupeKey, err)
	}
	return nil
}

func (s *PostgresStore) ClaimPendingQueueHandoffs(ctx context.Context, lane, stage, leaseOwner string, leaseTTL time.Duration, limit int) ([]QueueHandoff, error) {
	if lane == "" || stage == "" || strings.TrimSpace(leaseOwner) == "" || leaseTTL <= 0 || limit < 1 {
		return nil, ErrInvalidTenantResource
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH due AS (
			SELECT id
			FROM queue_handoffs
			WHERE status = 'PENDING'
				AND lane = $1
				AND stage = $2
				AND next_attempt_at <= statement_timestamp()
				AND (lease_expires_at IS NULL OR lease_expires_at <= statement_timestamp())
			ORDER BY next_attempt_at ASC, id ASC
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE queue_handoffs q
		SET lease_owner = $4,
			lease_expires_at = clock_timestamp() + make_interval(secs => $5),
			updated_at = clock_timestamp()
		FROM due
		WHERE q.id = due.id
		RETURNING q.id, q.tenant_id, q.lane, q.stage, q.dedupe_key, q.payload, q.status,
			q.attempt_count, q.max_attempts, q.next_attempt_at,
			COALESCE(q.lease_owner, ''), q.lease_expires_at, q.published_at, q.dead_lettered_at,
			COALESCE(q.last_error, ''), q.created_at, q.updated_at`,
		lane, stage, limit, leaseOwner, leaseTTL.Seconds())
	if err != nil {
		return nil, fmt.Errorf("claim pending queue handoffs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var handoffs []QueueHandoff
	for rows.Next() {
		var h QueueHandoff
		var leaseExp, pubAt, dlAt sql.NullTime
		if err := rows.Scan(
			&h.ID, &h.TenantID, &h.Lane, &h.Stage, &h.DedupeKey, &h.Payload, &h.Status,
			&h.AttemptCount, &h.MaxAttempts, &h.NextAttemptAt,
			&h.LeaseOwner, &leaseExp, &pubAt, &dlAt,
			&h.LastError, &h.CreatedAt, &h.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan queue handoff: %w", err)
		}
		if leaseExp.Valid {
			t := leaseExp.Time
			h.LeaseExpiresAt = &t
		}
		if pubAt.Valid {
			t := pubAt.Time
			h.PublishedAt = &t
		}
		if dlAt.Valid {
			t := dlAt.Time
			h.DeadLetteredAt = &t
		}
		handoffs = append(handoffs, h)
	}
	return handoffs, rows.Err()
}

func (s *PostgresStore) MarkQueueHandoffPublished(ctx context.Context, id uuid.UUID, leaseOwner string) error {
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return ErrInvalidTenantResource
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE queue_handoffs
		SET status = 'PUBLISHED',
			published_at = clock_timestamp(),
			lease_owner = NULL,
			lease_expires_at = NULL,
			last_error = NULL,
			updated_at = clock_timestamp()
		WHERE id = $1 AND status = 'PENDING' AND lease_owner = $2`,
		id, leaseOwner)
	if err != nil {
		return fmt.Errorf("mark queue handoff published: %w", err)
	}
	return nil
}

func (s *PostgresStore) MarkQueueHandoffPublishedByDedupeKey(ctx context.Context, lane, stage, dedupeKey string) error {
	if lane == "" || stage == "" || dedupeKey == "" {
		return ErrInvalidTenantResource
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE queue_handoffs
		SET status = 'PUBLISHED',
			published_at = clock_timestamp(),
			lease_owner = NULL,
			lease_expires_at = NULL,
			last_error = NULL,
			updated_at = clock_timestamp()
		WHERE lane = $1 AND stage = $2 AND dedupe_key = $3 AND status = 'PENDING'`,
		lane, stage, dedupeKey)
	if err != nil {
		return fmt.Errorf("mark queue handoff published by dedupe key: %w", err)
	}
	return nil
}

// AbortPendingQueueHandoff atomically claims and closes an unleased PENDING handoff
// when a fast-path publisher is about to fail the job. It returns aborted=false if a
// relay has already leased or published the handoff, in which case the caller must
// treat the durably committed job as accepted rather than failing it.
func (s *PostgresStore) AbortPendingQueueHandoff(ctx context.Context, lane, stage, dedupeKey string) (bool, error) {
	if lane == "" || stage == "" || dedupeKey == "" {
		return false, ErrInvalidTenantResource
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE queue_handoffs
		SET status = 'PUBLISHED',
			published_at = clock_timestamp(),
			last_error = 'aborted_before_publish',
			updated_at = clock_timestamp()
		WHERE lane = $1 AND stage = $2 AND dedupe_key = $3
			AND status = 'PENDING' AND lease_owner IS NULL`,
		lane, stage, dedupeKey)
	if err != nil {
		return false, fmt.Errorf("abort pending queue handoff: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

func (s *PostgresStore) HasPendingPrivateLADispatch(ctx context.Context, tenantID uuid.UUID, dispatchID string) (bool, error) {
	if tenantID == uuid.Nil || dispatchID == "" {
		return false, ErrInvalidTenantResource
	}
	var pending bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM live_activity_dispatches d
			WHERE d.tenant_id = $1 AND d.id = $2 AND d.status = 'DISPATCHED'
				AND EXISTS (
					SELECT 1 FROM delivery_receipts r
					WHERE r.tenant_id = d.tenant_id AND r.la_dispatch_id = d.id AND r.status = 'PENDING'
				)
		)`, tenantID, dispatchID).Scan(&pending)
	if err != nil {
		return false, fmt.Errorf("check pending private LA dispatch: %w", err)
	}
	return pending, nil
}

func (s *PostgresStore) RecordQueueHandoffFailure(ctx context.Context, id uuid.UUID, leaseOwner string, retryDelay time.Duration, errMsg string) (string, error) {
	if id == uuid.Nil || strings.TrimSpace(leaseOwner) == "" {
		return "", ErrInvalidTenantResource
	}
	if retryDelay < 0 {
		retryDelay = 0
	}
	errMsg = strings.TrimSpace(errMsg)
	if len(errMsg) > maxQueueHandoffErrorLen {
		errMsg = errMsg[:maxQueueHandoffErrorLen]
	}

	var status string
	err := s.db.QueryRowContext(ctx, `
		UPDATE queue_handoffs
		SET attempt_count = attempt_count + 1,
			status = CASE WHEN attempt_count + 1 >= max_attempts THEN 'DEAD_LETTERED' ELSE 'PENDING' END,
			dead_lettered_at = CASE WHEN attempt_count + 1 >= max_attempts THEN clock_timestamp() ELSE NULL END,
			next_attempt_at = CASE WHEN attempt_count + 1 >= max_attempts THEN next_attempt_at ELSE clock_timestamp() + make_interval(secs => $3) END,
			lease_owner = NULL,
			lease_expires_at = NULL,
			last_error = NULLIF($4, ''),
			updated_at = clock_timestamp()
		WHERE id = $1 AND status = 'PENDING' AND lease_owner = $2
		RETURNING status`,
		id, leaseOwner, retryDelay.Seconds(), errMsg).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("record queue handoff failure: %w", err)
	}
	return status, nil
}

func (s *PostgresStore) PrunePublishedQueueHandoffs(ctx context.Context, olderThan time.Duration, limit int) (int64, error) {
	if olderThan < 0 || limit < 1 {
		return 0, ErrInvalidTenantResource
	}
	result, err := s.db.ExecContext(ctx, `
		WITH expired AS (
			SELECT ctid
			FROM queue_handoffs
			WHERE status = 'PUBLISHED'
				AND published_at <= statement_timestamp() - make_interval(secs => $1)
			ORDER BY published_at ASC, id ASC
			LIMIT $2
		)
		DELETE FROM queue_handoffs
		WHERE ctid IN (SELECT ctid FROM expired)`,
		olderThan.Seconds(), limit)
	if err != nil {
		return 0, fmt.Errorf("prune published queue handoffs: %w", err)
	}
	return result.RowsAffected()
}

func (s *PostgresStore) GetTenantPublishJobByID(ctx context.Context, tenantID uuid.UUID, jobID string) (*PublishJob, error) {
	if tenantID == uuid.Nil || jobID == "" {
		return nil, ErrInvalidTenantResource
	}
	job, err := scanPublishJob(s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(tenant_topic_id, ''), COALESCE(user_uid::text, ''), payload, status,
			total_count, success_count, failure_count, created_at, completed_at, scheduled_at,
			tenant_id, skipped_count, unknown_count
		FROM publish_jobs
		WHERE tenant_id = $1 AND id = $2`,
		tenantID, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get tenant publish job: %w", err)
	}
	return job, nil
}
