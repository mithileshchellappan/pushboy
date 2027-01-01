package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

const tenantPushSuccessBatchLimit = 1000

func (s *PostgresStore) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	for len(receipts) > 0 {
		if receipts[0].Status != model.DeliveryStatusSuccess {
			if err := s.applyTenantPushOutcome(ctx, receipts[0]); err != nil {
				return err
			}
			receipts = receipts[1:]
			continue
		}
		n := 1
		for n < min(len(receipts), tenantPushSuccessBatchLimit) && receipts[n].Status == model.DeliveryStatusSuccess {
			n++
		}
		if err := s.applyTenantPushSuccesses(ctx, receipts[:n]); err != nil {
			return err
		}
		receipts = receipts[n:]
	}
	return nil
}

func (s *PostgresStore) applyTenantPushSuccesses(ctx context.Context, receipts []model.DeliveryReceipt) error {
	type jobKey struct {
		tenantID uuid.UUID
		jobID    string
	}
	var jobs []jobKey
	byJob := make(map[jobKey][]model.DeliveryReceipt)
	for _, receipt := range receipts {
		if receipt.TenantID == uuid.Nil || receipt.ClaimID == uuid.Nil {
			continue
		}
		key := jobKey{receipt.TenantID, receipt.JobID}
		if byJob[key] == nil {
			jobs = append(jobs, key)
		}
		byJob[key] = append(byJob[key], receipt)
	}
	for _, job := range jobs {
		if err := s.applyTenantPushJobSuccesses(ctx, job.tenantID, job.jobID, byJob[job]); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) applyTenantPushJobSuccesses(ctx context.Context, tenantID uuid.UUID, jobID string, receipts []model.DeliveryReceipt) error {
	receiptIDs := make([]string, 0, len(receipts))
	claimIDs := make([]uuid.UUID, 0, len(receipts))
	dispatchedAt := make([]time.Time, 0, len(receipts))
	for _, receipt := range receipts {
		receiptIDs = append(receiptIDs, receipt.ID)
		claimIDs = append(claimIDs, receipt.ClaimID)
		dispatchedAt = append(dispatchedAt, requiredTime(receipt.DispatchedAt))
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	locked, err := lockTenantPushOutcomeJob(ctx, tx, tenantID, jobID)
	if !locked || err != nil {
		return err
	}

	_, err = tx.ExecContext(ctx, `
		WITH input AS (
			SELECT DISTINCT ON (receipt_id, claim_id) receipt_id, claim_id, dispatched_at
			FROM unnest($3::text[], $4::uuid[], $5::timestamptz[])
				WITH ORDINALITY AS u(receipt_id, claim_id, dispatched_at, position)
			ORDER BY receipt_id, claim_id, position
		), succeeded AS (
			UPDATE delivery_receipts r SET status = 'SUCCESS', status_reason = NULL, dispatched_at = i.dispatched_at
			FROM input i
			WHERE r.tenant_id = $1 AND r.job_id = $2 AND r.id = i.receipt_id
				AND r.claim_id = i.claim_id AND r.status = 'SENDING'
			RETURNING 1
		), counts AS (
			SELECT count(*) AS added FROM succeeded
		), settlement AS (
			SELECT c.added, j.completed_at IS NULL AND j.status IN ('IN_PROGRESS', 'DISPATCHED', 'FAILED') AND (j.scan_complete OR j.status = 'FAILED')
				AND j.total_count - (j.success_count::bigint + j.failure_count + j.skipped_count + j.unknown_count)
					BETWEEN 1 AND c.added AS complete
			FROM publish_jobs j CROSS JOIN counts c
			WHERE j.tenant_id = $1 AND j.id = $2 AND c.added > 0
		)
		UPDATE publish_jobs j SET success_count = j.success_count + s.added,
			status = CASE WHEN s.complete AND j.status <> 'FAILED' THEN 'COMPLETED' ELSE j.status END,
			completed_at = CASE WHEN s.complete THEN clock_timestamp() ELSE j.completed_at END
		FROM settlement s WHERE j.tenant_id = $1 AND j.id = $2`,
		tenantID, jobID, pq.Array(receiptIDs), pq.Array(claimIDs), pq.Array(dispatchedAt))
	if err != nil {
		return fmt.Errorf("record tenant push successes: %w", err)
	}
	return tx.Commit()
}

func (s *PostgresStore) applyTenantPushOutcome(ctx context.Context, receipt model.DeliveryReceipt) error {
	status, reason := tenantPushReceiptResult(receipt)
	if status == "" || receipt.TenantID == uuid.Nil || receipt.ClaimID == uuid.Nil {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	locked, err := lockTenantPushOutcomeJob(ctx, tx, receipt.TenantID, receipt.JobID)
	if !locked || err != nil {
		return err
	}
	var tokenID string
	err = tx.QueryRowContext(ctx, `
		SELECT token_id FROM delivery_receipts
		WHERE tenant_id = $1 AND job_id = $2 AND id = $3 AND claim_id = $4 AND status = 'SENDING'`,
		receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID).Scan(&tokenID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read claimed tenant push receipt: %w", err)
	}

	if receipt.InvalidateRegistration && receipt.AdmittedRegistrationVersion > 0 &&
		(reason == model.TenantPushReasonInvalidRegistration || reason == model.TenantPushReasonRegistrationMismatch) {
		current, err := scanTenantPushAttempt(tx.QueryRowContext(ctx, tenantPushInvalidationSelect, receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID), receipt.TenantID)
		if err != nil && !errors.Is(err, ErrTenantPushRecipientStale) {
			return err
		}
		if err == nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tokens SET is_deleted = TRUE, invalidated_at = clock_timestamp(), invalidation_reason = 'provider_invalid_token'
				WHERE tenant_id = $1 AND id = $2 AND provider_config_id = $3
				  AND superseded_at IS NULL AND NOT is_deleted AND registration_version = $4
				  AND ($5::timestamptz IS NULL OR registration_confirmed_at <= $5)`,
				receipt.TenantID, tokenID, current.ProviderRef.RouteID, receipt.AdmittedRegistrationVersion, optionalTime(receipt.TokenInvalidSince)); err != nil {
				return fmt.Errorf("invalidate tenant push registration: %w", err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE delivery_receipts SET status = $5, status_reason = NULLIF($6, ''), dispatched_at = $7
		WHERE tenant_id = $1 AND job_id = $2 AND id = $3 AND claim_id = $4 AND status = 'SENDING'`,
		receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID, status, reason, requiredTime(receipt.DispatchedAt)); err != nil {
		return fmt.Errorf("record tenant push outcome: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE publish_jobs SET
			failure_count = failure_count + ($3 = 'FAILED')::integer,
			skipped_count = skipped_count + ($3 = 'SKIPPED')::integer,
			unknown_count = unknown_count + ($3 = 'UNKNOWN')::integer
		WHERE tenant_id = $1 AND id = $2`, receipt.TenantID, receipt.JobID, status); err != nil {
		return fmt.Errorf("count tenant push outcome: %w", err)
	}
	if err := completeTenantPushJob(ctx, tx, receipt.TenantID, receipt.JobID); err != nil {
		return fmt.Errorf("complete tenant push job: %w", err)
	}
	return tx.Commit()
}

func lockTenantPushOutcomeJob(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, jobID string) (bool, error) {
	var locked int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM publish_jobs WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`,
		tenantID, jobID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock tenant push job for outcome: %w", err)
	}
	return true, nil
}

func tenantPushReceiptResult(receipt model.DeliveryReceipt) (model.DeliveryStatus, string) {
	switch receipt.Status {
	case model.DeliveryStatusSkipped:
		if receipt.StatusReason == model.TenantPushReasonExpired {
			return receipt.Status, receipt.StatusReason
		}
		return receipt.Status, model.TenantPushReasonRecipientStale
	case model.DeliveryStatusUnknown:
		return receipt.Status, model.TenantPushReasonDeliveryUnknown
	case model.DeliveryStatusFailed:
		switch receipt.StatusReason {
		case model.TenantPushReasonInvalidRegistration, model.TenantPushReasonProviderUnavailable,
			model.TenantPushReasonRegistrationMismatch, model.TenantPushReasonThirdPartyAuth, model.TenantPushReasonPayloadTooLarge:
			return receipt.Status, receipt.StatusReason
		default:
			return receipt.Status, model.TenantPushReasonProviderRejected
		}
	default:
		return "", ""
	}
}
