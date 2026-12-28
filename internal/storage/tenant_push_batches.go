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
	if err := s.pushSlots.acquire(ctx); err != nil {
		return model.PushPlan{}, err
	}
	defer s.pushSlots.release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.PushPlan{}, err
	}
	defer tx.Rollback()

	var routes []byte
	var planned int
	var members int64
	var expired bool
	err = tx.QueryRowContext(ctx, `
        WITH job AS MATERIALIZED (
            SELECT tenant_topic_id, batch_count, expires_at
            FROM publish_jobs WHERE tenant_id = $1 AND id = $2 AND completed_at IS NULL AND status <> 'SCHEDULED'
            FOR NO KEY UPDATE
        )
        SELECT batch_count, expires_at IS NOT NULL AND expires_at <= clock_timestamp(),
            CASE WHEN batch_count = 0 AND tenant_topic_id IS NOT NULL THEN
                (SELECT COALESCE(sum(subscribers),0)::bigint FROM topic_subscriber_counts
                    WHERE tenant_id = $1 AND topic_id = job.tenant_topic_id)
            ELSE 0 END,
            (SELECT json_object_agg(id, credential_version) FROM provider_configs
                WHERE tenant_id = $1 AND enabled AND NOT authorization_failed)
        FROM job`, tenantID, jobID).Scan(&planned, &expired, &members, &routes)
	if errors.Is(err, sql.ErrNoRows) {
		return model.PushPlan{}, nil
	}
	if err != nil {
		return model.PushPlan{}, fmt.Errorf("lock push plan: %w", err)
	}
	if expired && planned == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE publish_jobs SET status='FAILED', completed_at=clock_timestamp(), coverage='unscanned'
            WHERE tenant_id=$1 AND id=$2`, tenantID, jobID); err != nil {
			return model.PushPlan{}, err
		}
		return model.PushPlan{}, tx.Commit()
	}

	plan := model.PushPlan{EstimatedMembers: members}
	if len(routes) > 0 {
		if err := json.Unmarshal(routes, &plan.RouteVersions); err != nil {
			return model.PushPlan{}, fmt.Errorf("decode provider versions: %w", err)
		}
	}
	if planned == 0 {
		count := pushRangeCount(members)
		bounds := make([]string, count)
		for i := range bounds {
			bounds[i] = uuid.UUID{byte(i * 256 / count)}.String()
			plan.Ordinals = append(plan.Ordinals, i)
		}
		_, err = tx.ExecContext(ctx, `
            WITH plan AS (
                UPDATE publish_jobs SET batch_count = $3, remaining_batches = $3, status='IN_PROGRESS'
                WHERE tenant_id = $1 AND id = $2 RETURNING tenant_id, id
            )
            INSERT INTO push_batches (tenant_id, job_id, ordinal, lower_uid, upper_uid,available_at)
            SELECT tenant_id, id, n - 1, lower_uid, lead(lower_uid) OVER (ORDER BY n),statement_timestamp()
            FROM plan CROSS JOIN unnest($4::uuid[]) WITH ORDINALITY AS ranges(lower_uid,n)`,
			tenantID, jobID, count, pq.Array(bounds))
		if err != nil {
			return model.PushPlan{}, fmt.Errorf("create push ranges: %w", err)
		}
	} else {
		var available pq.Int64Array
		err = tx.QueryRowContext(ctx, `
            SELECT array_agg(ordinal ORDER BY ordinal) FROM push_batches
            WHERE tenant_id = $1 AND job_id = $2 AND NOT complete AND greatest(available_at,lease_until) <= statement_timestamp()`, tenantID, jobID).Scan(&available)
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
	if len(plan.Ordinals) == 0 {
		return plan, s.FinalizeTenantJobDispatch(ctx, tenantID, jobID)
	}
	return plan, nil
}

func (s *PostgresStore) ClaimTenantPushBatch(ctx context.Context, batch model.PushBatch, ttl time.Duration) (int64, error) {
	if err := s.pushSlots.acquire(ctx); err != nil {
		return 0, err
	}
	defer s.pushSlots.release()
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
            SELECT generation, lease_until, available_at FROM push_batches
            WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND NOT complete FOR NO KEY UPDATE
        )
        UPDATE push_batches b SET generation = l.generation + ($4::bigint = 0)::int,
            lease_until = clock_timestamp() + make_interval(secs => $5)
        FROM locked l WHERE b.tenant_id=$1 AND b.job_id=$2 AND b.ordinal=$3
            AND (($4=0 AND greatest(l.lease_until,l.available_at) <= clock_timestamp())
                OR ($4>0 AND l.generation=$4 AND l.lease_until > clock_timestamp()))
        RETURNING b.generation`, batch.Job.TenantID, batch.Job.ID, batch.Ordinal, generation, ttl.Seconds()).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("lease push range: %w", err)
	}
	return current, nil
}

const stopFailedPushJob = `
        stopped AS (
            UPDATE publish_jobs SET status='FAILED' WHERE tenant_id=$1 AND id=$2 AND completed_at IS NULL
                AND status<>'FAILED' AND payload<>'null'::jsonb AND (SELECT stop FROM failed) RETURNING id
        )
        UPDATE push_batches SET available_at=statement_timestamp() WHERE tenant_id=$1 AND job_id IN (SELECT id FROM stopped)
            AND ordinal<>$3 AND NOT complete AND lease_until IS NULL`

func (s *PostgresStore) RecordTenantPushBatchFailure(ctx context.Context, batch model.PushBatch, generation int64) error {
	_, err := s.db.ExecContext(ctx, `
        WITH failed AS (UPDATE push_batches SET page_failures = page_failures + 1, lease_until = NULL,
            available_at = clock_timestamp() + CASE WHEN page_failures>=2 THEN 0 ELSE page_failures+1 END * interval '10 seconds'
        WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND generation=$4 AND NOT complete AND lease_until>clock_timestamp()
        RETURNING page_failures>=3 AS stop),`+stopFailedPushJob,
		batch.Job.TenantID, batch.Job.ID, batch.Ordinal, generation)
	return err
}
