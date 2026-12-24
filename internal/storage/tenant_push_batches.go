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

func pushRangeCount(members int64) int {
	switch {
	case members <= 128:
		return 1
	case members <= 256:
		return 2
	}
	n := 4
	for n < 256 && members > int64(n)*5000 {
		n *= 2
	}
	return n
}

func (s *PostgresStore) PlanTenantPush(ctx context.Context, tenantID uuid.UUID, jobID string) (model.PushPlan, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.PushPlan{}, err
	}
	defer tx.Rollback()

	var routes []byte
	var planned int
	var members int64
	var complete, replay, expired bool
	err = tx.QueryRowContext(ctx, `
		WITH job AS MATERIALIZED (
			SELECT tenant_topic_id, batch_count, total_count, scan_complete, expires_at
			FROM publish_jobs WHERE tenant_id = $1 AND id = $2 AND status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED')
			FOR NO KEY UPDATE
		)
		SELECT batch_count, scan_complete, total_count > 0, expires_at IS NOT NULL AND expires_at <= clock_timestamp(),
			CASE WHEN batch_count = 0 AND NOT scan_complete AND tenant_topic_id IS NOT NULL THEN
				(SELECT COALESCE(sum(subscribers),0)::bigint FROM topic_subscriber_counts
					WHERE tenant_id = $1 AND topic_id = job.tenant_topic_id)
			ELSE 0 END,
			(SELECT json_object_agg(id, credential_version) FROM (
				SELECT id, credential_version FROM provider_configs
				WHERE tenant_id = $1 AND enabled AND NOT authorization_failed ORDER BY id LIMIT 64
			) AS routes)
		FROM job`, tenantID, jobID).Scan(&planned, &complete, &replay, &expired, &members, &routes)
	if errors.Is(err, sql.ErrNoRows) {
		return model.PushPlan{}, nil
	}
	if err != nil {
		return model.PushPlan{}, fmt.Errorf("lock push plan: %w", err)
	}
	if expired {
		return model.PushPlan{}, expirePushScan(ctx, tx, tenantID, jobID)
	}

	plan := model.PushPlan{EstimatedMembers: members}
	if len(routes) > 0 {
		if err := json.Unmarshal(routes, &plan.RouteVersions); err != nil {
			return model.PushPlan{}, fmt.Errorf("decode provider versions: %w", err)
		}
	}
	if replay || complete {
		plan.Ordinals = append(plan.Ordinals, model.PushBatchReplay)
	}
	if !complete && planned == 0 {
		count := pushRangeCount(members)
		bounds := make([]string, count)
		for i := range bounds {
			bounds[i] = uuid.UUID{byte(i * 256 / count)}.String()
			plan.Ordinals = append(plan.Ordinals, i)
		}
		_, err = tx.ExecContext(ctx, `
			WITH plan AS (
				UPDATE publish_jobs SET batch_count = $3, remaining_batches = $3
				WHERE tenant_id = $1 AND id = $2 RETURNING tenant_id, id
			)
			INSERT INTO push_batches (tenant_id, job_id, ordinal, lower_uid, upper_uid)
			SELECT tenant_id, id, n - 1, lower_uid, lead(lower_uid) OVER (ORDER BY n)
			FROM plan CROSS JOIN unnest($4::uuid[]) WITH ORDINALITY AS ranges(lower_uid,n)`,
			tenantID, jobID, count, pq.Array(bounds))
		if err != nil {
			return model.PushPlan{}, fmt.Errorf("create push ranges: %w", err)
		}
	} else if !complete {
		var available pq.Int64Array
		err = tx.QueryRowContext(ctx, `
			SELECT array_agg(ordinal ORDER BY ordinal) FROM push_batches
			WHERE tenant_id = $1 AND job_id = $2 AND NOT complete AND available_at <= statement_timestamp()
				AND (lease_until IS NULL OR lease_until <= statement_timestamp())`, tenantID, jobID).Scan(&available)
		if err != nil {
			return model.PushPlan{}, fmt.Errorf("read available push ranges: %w", err)
		}
		for _, ordinal := range available {
			plan.Ordinals = append(plan.Ordinals, int(ordinal))
		}
	}
	if err := tx.Commit(); err != nil {
		return model.PushPlan{}, fmt.Errorf("commit push plan: %w", err)
	}
	return plan, nil
}

func expirePushScan(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string) error {
	if _, err := skipPendingTenantPushRecipients(ctx, tx, tenantID, jobID, true, model.TenantPushReasonExpired); err != nil {
		return err
	}
	if err := completeTenantPushJob(ctx, tx, tenantID, jobID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) ClaimTenantPushBatch(ctx context.Context, batch model.PushBatch, ttl time.Duration) (int64, error) {
	return s.leasePushBatch(ctx, batch, 0, ttl)
}

func (s *PostgresStore) RenewTenantPushBatch(ctx context.Context, batch model.PushBatch, generation int64, ttl time.Duration) (bool, error) {
	if generation <= 0 {
		return false, ErrInvalidTenantResource
	}
	current, err := s.leasePushBatch(ctx, batch, generation, ttl)
	return current == generation, err
}

func (s *PostgresStore) leasePushBatch(ctx context.Context, batch model.PushBatch, generation int64, ttl time.Duration) (int64, error) {
	if ttl <= 0 || batch.Ordinal < 0 || batch.Ordinal >= 256 {
		return 0, ErrInvalidTenantResource
	}
	var current int64
	err := s.db.QueryRowContext(ctx, `
		WITH locked AS MATERIALIZED (
			SELECT job_id, tenant_id, ordinal, generation, lease_until, available_at
			FROM push_batches WHERE tenant_id = $1 AND job_id = $2 AND ordinal = $3 AND NOT complete
			FOR NO KEY UPDATE
		), active AS MATERIALIZED (
			SELECT l.*, j.expires_at FROM locked l JOIN publish_jobs j ON j.id = l.job_id AND j.tenant_id = l.tenant_id
			WHERE j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED') AND NOT j.scan_complete FOR SHARE OF j
		)
		UPDATE push_batches b SET generation = CASE WHEN $4::bigint = 0 THEN a.generation + 1 ELSE a.generation END,
			lease_until = clock_timestamp() + make_interval(secs => $5)
		FROM active a WHERE b.tenant_id = $1 AND b.job_id = $2 AND b.ordinal = $3
			AND (a.expires_at IS NULL OR a.expires_at > clock_timestamp()) AND a.available_at <= clock_timestamp()
			AND (($4 = 0 AND (a.lease_until IS NULL OR a.lease_until <= clock_timestamp()))
				OR ($4 > 0 AND a.generation = $4 AND a.lease_until > clock_timestamp()))
		RETURNING b.generation`, batch.Job.TenantID, batch.Job.ID, batch.Ordinal, generation, ttl.Seconds()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("lease push range: %w", err)
	}
	return current, nil
}

func (s *PostgresStore) RecordTenantPushBatchFailure(ctx context.Context, batch model.PushBatch, generation int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	tenantID, jobID := batch.Job.TenantID, batch.Job.ID
	var failures int
	err = tx.QueryRowContext(ctx, `
		WITH owned AS MATERIALIZED (
			SELECT lease_until FROM push_batches
			WHERE tenant_id = $1 AND job_id = $2 AND ordinal = $3 AND generation = $4 AND NOT complete
			FOR NO KEY UPDATE
		), active AS MATERIALIZED (
			SELECT b.lease_until, j.expires_at FROM owned b CROSS JOIN publish_jobs j
			WHERE j.tenant_id = $1 AND j.id = $2 AND NOT j.scan_complete
				AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED') FOR NO KEY UPDATE OF j
		)
		UPDATE push_batches b SET page_failures = page_failures + 1, lease_until = NULL,
			available_at = clock_timestamp() + (page_failures + 1) * interval '10 seconds'
		FROM active a WHERE b.tenant_id = $1 AND b.job_id = $2 AND b.ordinal = $3
			AND a.lease_until > clock_timestamp() AND (a.expires_at IS NULL OR a.expires_at > clock_timestamp())
		RETURNING page_failures`, tenantID, jobID, batch.Ordinal, generation).Scan(&failures)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record push range failure: %w", err)
	}
	if failures >= 3 {
		return failPushFanout(ctx, tx, tenantID, jobID)
	}
	return tx.Commit()
}
