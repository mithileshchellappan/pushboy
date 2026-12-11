package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

const tenantPushOutcomeBatchLimit = 1000

func (s *PostgresStore) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	for batch := range slices.Chunk(receipts, tenantPushOutcomeBatchLimit) {
		if err := s.applyTenantPushOutcomes(ctx, batch); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) applyTenantPushOutcomes(ctx context.Context, receipts []model.DeliveryReceipt) error {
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
		if err := s.applyTenantPushJobOutcomes(ctx, job.tenantID, job.jobID, byJob[job]); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) applyTenantPushJobOutcomes(ctx context.Context, tenantID uuid.UUID, jobID string, receipts []model.DeliveryReceipt) error {
	receiptIDs := make([]string, 0, len(receipts))
	claimIDs := make([]uuid.UUID, 0, len(receipts))
	dispatchedAt := make([]time.Time, 0, len(receipts))
	statuses := make([]string, 0, len(receipts))
	reasons := make([]string, 0, len(receipts))
	type claim struct {
		id      string
		claimID uuid.UUID
	}
	seen := make(map[claim]bool, len(receipts))
	var invalidIDs []string
	var invalidClaims []uuid.UUID
	var versions []int64
	var cutoffs []*time.Time
	for _, receipt := range receipts {
		status, reason := tenantPushReceiptResult(receipt)
		key := claim{receipt.ID, receipt.ClaimID}
		if status == "" || seen[key] {
			continue
		}
		seen[key] = true
		receiptIDs = append(receiptIDs, receipt.ID)
		claimIDs = append(claimIDs, receipt.ClaimID)
		dispatchedAt = append(dispatchedAt, requiredTime(receipt.DispatchedAt))
		statuses = append(statuses, string(status))
		reasons = append(reasons, reason)
		if receipt.RejectedRegistration() && receipt.AdmittedRegistrationVersion > 0 {
			invalidIDs = append(invalidIDs, receipt.ID)
			invalidClaims = append(invalidClaims, receipt.ClaimID)
			versions = append(versions, receipt.AdmittedRegistrationVersion)
			cutoffs = append(cutoffs, receipt.TokenInvalidSince)
		}
	}
	if len(receiptIDs) == 0 {
		return nil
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

	if len(invalidIDs) > 0 {
		if _, err := tx.ExecContext(ctx, tenantPushBatchInvalidation, tenantID, jobID,
			pq.Array(invalidIDs), pq.Array(invalidClaims), pq.Array(versions), pq.Array(cutoffs)); err != nil {
			return fmt.Errorf("invalidate tenant push registrations: %w", err)
		}
	}

	_, err = tx.ExecContext(ctx, `
		WITH settled AS (
			UPDATE delivery_receipts r SET status = i.status, status_reason = NULLIF(i.reason, ''), dispatched_at = i.dispatched_at
			FROM unnest($3::text[], $4::uuid[], $5::text[], $6::text[], $7::timestamptz[]) AS i(id, claim_id, status, reason, dispatched_at)
			WHERE r.tenant_id = $1 AND r.job_id = $2 AND r.id = i.id AND r.claim_id = i.claim_id AND r.status = 'SENDING'
			RETURNING r.status
		), counts AS (
			SELECT count(*) AS added, count(*) FILTER (WHERE status = 'SUCCESS') AS successes,
				count(*) FILTER (WHERE status = 'FAILED') AS failures, count(*) FILTER (WHERE status = 'SKIPPED') AS skips,
				count(*) FILTER (WHERE status = 'UNKNOWN') AS unknowns FROM settled
		), settlement AS (
			SELECT c.*, j.completed_at IS NULL AND j.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED', 'FAILED')
				AND j.total_count = j.success_count::bigint + j.failure_count + j.skipped_count + j.unknown_count + c.added AS complete
			FROM publish_jobs j CROSS JOIN counts c
			WHERE j.tenant_id = $1 AND j.id = $2 AND c.added > 0
		)
		UPDATE publish_jobs j SET success_count = j.success_count + s.successes, failure_count = j.failure_count + s.failures,
			skipped_count = j.skipped_count + s.skips, unknown_count = j.unknown_count + s.unknowns,
			status = CASE WHEN s.complete AND j.status <> 'FAILED' THEN 'COMPLETED' ELSE j.status END,
			completed_at = CASE WHEN s.complete THEN clock_timestamp() ELSE j.completed_at END
		FROM settlement s WHERE j.tenant_id = $1 AND j.id = $2`,
		tenantID, jobID, pq.Array(receiptIDs), pq.Array(claimIDs), pq.Array(statuses), pq.Array(reasons), pq.Array(dispatchedAt))
	if err != nil {
		return fmt.Errorf("record tenant push outcomes: %w", err)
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
	case model.DeliveryStatusSuccess:
		return receipt.Status, ""
	case model.DeliveryStatusSkipped:
		return receipt.Status, model.TenantPushReasonRecipientStale
	case model.DeliveryStatusUnknown:
		return receipt.Status, model.TenantPushReasonDeliveryUnknown
	case model.DeliveryStatusFailed:
		switch receipt.StatusReason {
		case model.TenantPushReasonInvalidRegistration, model.TenantPushReasonProviderUnavailable,
			model.TenantPushReasonRegistrationMismatch, model.TenantPushReasonThirdPartyAuth,
			model.TenantPushReasonPayloadTooLarge, model.TenantPushReasonBadCollapseID:
			return receipt.Status, receipt.StatusReason
		default:
			return receipt.Status, model.TenantPushReasonProviderRejected
		}
	default:
		return "", ""
	}
}
