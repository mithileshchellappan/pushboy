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
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

type PushResult struct {
	Slot            int                  `json:"slot"`
	Status          model.DeliveryStatus `json:"status"`
	Reason          string               `json:"reason"`
	RetryAt         *time.Time           `json:"retry_at,omitempty"`
	AdmittedVersion int64                `json:"version,omitempty"`
	InvalidSince    *time.Time           `json:"invalid_since,omitempty"`
}

func (s *PostgresStore) CheckpointTenantPush(ctx context.Context, b model.PushBatch, id uuid.UUID, results []PushResult) error {
	if err := s.pushSlots.acquire(ctx); err != nil {
		return err
	}
	defer s.pushSlots.release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var window uuid.UUID
	var reserved, settled string
	err = tx.QueryRowContext(ctx, `
        SELECT window_id,reserved::text,settled::text FROM push_batches
        WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND generation=$4 AND reservation_generation=$4
            AND reservation_id=$5 AND lease_until>clock_timestamp() AND NOT complete FOR NO KEY UPDATE`,
		b.Job.TenantID, b.Job.ID, b.Ordinal, b.Generation, id).Scan(&window, &reserved, &settled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	valid, err := validPushWindow(ctx, tx, b)
	if err != nil {
		return err
	}
	if !valid {
		return stopPushRange(ctx, tx, b, false)
	}
	return settlePushGroup(ctx, tx, b, window, reserved, settled, results)
}

func settlePushGroup(ctx context.Context, tx *sql.Tx, b model.PushBatch, window uuid.UUID, reserved, settled string, results []PushResult) error {
	var success, failed, skipped, unknown int
	var exceptions []PushResult
	var invalidate bool
	var resolved []int
	tenant, job := b.Job.TenantID, b.Job.ID
	bits := []byte(settled)
	for _, r := range results {
		if r.Slot < 0 || r.Slot >= len(bits) || reserved[r.Slot] != '1' {
			return ErrInvalidTenantResource
		}
		if bits[r.Slot] == '1' {
			continue
		}
		bits[r.Slot] = '1'
		switch r.Status {
		case model.DeliveryStatusSuccess:
			success++
		case model.DeliveryStatusSkipped:
			skipped++
		case model.DeliveryStatusFailed:
			failed++
		case model.DeliveryStatusUnknown:
			unknown++
		case model.DeliveryStatusPending:
			if r.RetryAt == nil {
				return ErrInvalidTenantResource
			}
		default:
			return ErrInvalidTenantResource
		}
		if r.Status == model.DeliveryStatusFailed && (r.Reason == model.TenantPushReasonInvalidRegistration || r.Reason == model.TenantPushReasonMismatch) && r.AdmittedVersion > 0 {
			invalidate = true
		} else {
			r.AdmittedVersion = 0
		}
		if r.Status != model.DeliveryStatusSuccess && r.Status != model.DeliveryStatusSkipped {
			exceptions = append(exceptions, r)
		} else {
			resolved = append(resolved, r.Slot)
		}
	}
	if string(bits) == settled {
		return nil
	}
	if len(exceptions) > 0 {
		data, err := json.Marshal(exceptions)
		if err != nil {
			return err
		}
		if invalidate {
			if _, err := tx.ExecContext(ctx, invalidatePushRegistrations, tenant, job, b.Ordinal, window, data); err != nil {
				return fmt.Errorf("invalidate push registrations: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `
            INSERT INTO push_exceptions (tenant_id,job_id,ordinal,id,target,status,reason,retry_at)
            SELECT tenant_id,job_id,ordinal,(v->>'id')::uuid,
                jsonb_set(v,'{attempts}',to_jsonb((v->>'attempts')::int+1)),status,reason,retry_at
            FROM push_windows CROSS JOIN LATERAL jsonb_array_elements(slots) WITH ORDINALITY slot(v,ord)
            JOIN jsonb_to_recordset($5) r(slot int,status text,reason text,retry_at timestamptz) ON ord-1=r.slot
            WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND id=$4
            ON CONFLICT (job_id,tenant_id,id) DO UPDATE SET status=excluded.status,reason=excluded.reason,
                dispatched_at=excluded.dispatched_at,target=excluded.target,retry_at=excluded.retry_at`, tenant, job, b.Ordinal, window, data); err != nil {
			return fmt.Errorf("record push exceptions: %w", err)
		}
	}
	closed := !strings.ContainsRune(string(bits), '0')
	var scanned, owned bool
	err := tx.QueryRowContext(ctx, `
        UPDATE push_batches SET success_count=success_count+$4,failure_count=failure_count+$5,
            skipped_count=skipped_count+$6,unknown_count=unknown_count+$7,page_failures=0,
            settled=CASE WHEN $9 THEN B'' ELSE $8::varbit END,
            reserved=CASE WHEN $9 THEN B'' ELSE reserved END,
            reservation_id=CASE WHEN reserved<>$8::varbit THEN reservation_id END,
            window_id=CASE WHEN NOT $9 THEN window_id END,
            window_signature=CASE WHEN NOT $9 THEN window_signature END,
            cursor_uid=CASE WHEN $9 AND NOT scanned THEN next_uid ELSE cursor_uid END,
            cursor_device=CASE WHEN $9 AND NOT scanned THEN next_device ELSE cursor_device END,
            scanned=scanned OR ($9 AND last_window)
        WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3
        RETURNING scanned,lease_until>clock_timestamp()`, tenant, job, b.Ordinal, success, failed, skipped, unknown, string(bits), closed).Scan(&scanned, &owned)
	if err != nil {
		return err
	}
	if !owned {
		return nil
	}
	if scanned && len(resolved) > 0 {
		if _, err := tx.ExecContext(ctx, `
            DELETE FROM push_exceptions WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND retry_at IS NOT NULL
              AND id IN (
                SELECT (v->>'id')::uuid FROM push_windows w,
                    jsonb_array_elements(w.slots) WITH ORDINALITY slot(v,ord)
                WHERE w.tenant_id=$1 AND w.job_id=$2 AND w.ordinal=$3 AND w.id=$4 AND (ord-1)=ANY($5::int[])
                    AND (v->>'attempts')::int>0
              )`, tenant, job, b.Ordinal, window, pq.Array(resolved)); err != nil {
			return err
		}
	}
	if closed {
		if _, err := tx.ExecContext(ctx, `
            UPDATE push_windows SET slots=NULL WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND id=$4`, tenant, job, b.Ordinal, window); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const invalidatePushRegistrations = `
    WITH target AS MATERIALIZED (
        SELECT tenant_id,v,r.version,r.invalid_since FROM push_windows
        CROSS JOIN LATERAL jsonb_array_elements(slots) WITH ORDINALITY slot(v,ord)
        JOIN jsonb_to_recordset($5) r(slot int,version bigint,invalid_since timestamptz) ON ord-1=r.slot AND r.version>0
        WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND id=$4
    ), current_device AS MATERIALIZED (
        SELECT v,version,invalid_since FROM target JOIN devices d ON d.id=(v->>'device_id')::uuid AND d.tenant_id=target.tenant_id
            AND d.user_uid=(v->>'uid')::uuid AND d.ownership_version=(v->>'ownership_version')::bigint
            AND d.retired_at IS NULL ORDER BY d.id FOR SHARE OF d
    ), current_token AS MATERIALIZED (
        SELECT t.id,v FROM current_device JOIN tokens t ON t.tenant_id=$1
            AND t.device_id=(v->>'device_id')::uuid AND t.registration_id=(v->>'registration_id')::uuid
            AND t.registration_version=version AND t.provider_config_id=(v->>'provider_config_id')::uuid
            AND t.superseded_at IS NULL AND NOT t.is_deleted
            AND (invalid_since IS NULL OR t.registration_confirmed_at<=invalid_since)
        ORDER BY t.id FOR NO KEY UPDATE OF t
    ), current_route AS MATERIALIZED (
        SELECT t.id FROM current_token t JOIN provider_configs p ON p.tenant_id=$1 AND p.id=(v->>'provider_config_id')::uuid
            AND p.credential_version=(v->>'credential_version')::bigint AND p.enabled AND NOT p.authorization_failed
        JOIN tenants a ON a.id=p.tenant_id AND a.disabled_at IS NULL ORDER BY p.id FOR SHARE OF p,a
    )
    UPDATE tokens SET is_deleted=true,invalidated_at=clock_timestamp(),invalidation_reason='provider_invalid_token'
    WHERE tenant_id=$1 AND id IN (SELECT id FROM current_route)`

func stopPushRange(ctx context.Context, tx *sql.Tx, b model.PushBatch, scanned bool) error {
	tenant, job := b.Job.TenantID, b.Job.ID
	if _, err := tx.ExecContext(ctx, `
        DELETE FROM push_exceptions WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND retry_at IS NOT NULL`, tenant, job, b.Ordinal); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
        WITH failed AS (UPDATE push_batches SET stopped=NOT $4 OR total_count>success_count+failure_count+unknown_count+skipped_count,scanned=$4,
            skipped_count=total_count-success_count-failure_count-unknown_count-bit_count(reserved # settled),
            unknown_count=unknown_count+bit_count(reserved # settled),
            window_id=NULL,window_signature=NULL,reservation_id=NULL,reserved=B'',settled=B''
        WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 RETURNING stopped AS stop),`+stopFailedPushJob, tenant, job, b.Ordinal, scanned); err != nil {
		return err
	}
	return finishPushRange(ctx, tx, b)
}

func finishPushRange(ctx context.Context, tx *sql.Tx, b model.PushBatch) error {
	var owned bool
	err := tx.QueryRowContext(ctx, `
        WITH job AS MATERIALIZED (
            SELECT expires_at,payload='null'::jsonb OR status='FAILED' AS stopped FROM publish_jobs WHERE tenant_id=$1 AND id=$2 FOR NO KEY UPDATE
        ), next AS (
            SELECT min(retry_at) retry_at FROM push_exceptions WHERE tenant_id=$1 AND job_id=$2 AND ordinal=$3 AND retry_at IS NOT NULL
        ), closed AS (
            UPDATE push_batches b SET complete=next.retry_at IS NULL,lease_until=NULL,
                available_at=CASE WHEN job.stopped THEN '-infinity' ELSE coalesce(least(next.retry_at,job.expires_at),'-infinity') END
            FROM next,job WHERE b.tenant_id=$1 AND b.job_id=$2 AND b.ordinal=$3 AND b.lease_until>clock_timestamp()
            RETURNING b.complete
        ), progress AS (
            UPDATE publish_jobs SET remaining_batches=remaining_batches-1
            WHERE tenant_id=$1 AND id=$2 AND (SELECT complete FROM closed)
        ) SELECT EXISTS (SELECT FROM closed)`, b.Job.TenantID, b.Job.ID, b.Ordinal).Scan(&owned)
	if err != nil || !owned {
		return err
	}
	return tx.Commit()
}
