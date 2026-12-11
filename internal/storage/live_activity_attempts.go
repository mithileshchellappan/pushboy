package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

var (
	ErrPrivateLAAttemptStale = errors.New("private live activity recipient changed")
	ErrPrivateLAAttemptDone  = errors.New("private live activity recipient already claimed or completed")
)

type PrivateLAAttempt struct {
	TenantPushAttempt
	model.PrivateLiveActivityIdentity
	Job                 model.LAJobItem
	TokenID             string
	SupportsUpdateToken bool
}

func (s *PostgresStore) GetPendingPrivateLADispatches(ctx context.Context, limit int, excluded ...string) ([]model.LAJobItem, error) {
	if limit < 1 {
		return nil, ErrInvalidTenantResource
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.tenant_id, d.id
		FROM live_activity_dispatches d
		WHERE d.tenant_id IS NOT NULL AND d.status = 'DISPATCHED'
		  AND d.id <> ALL(COALESCE($2::text[], ARRAY[]::text[])) AND EXISTS (
		    SELECT 1 FROM delivery_receipts r WHERE r.tenant_id = d.tenant_id
		        AND r.la_dispatch_id = d.id AND r.status = 'PENDING'
		        AND (r.la_retry_at IS NULL OR r.la_retry_at <= statement_timestamp())
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM queue_handoffs q
		    WHERE q.lane = 'live_activity' AND q.stage = 'job' AND q.dedupe_key = d.id AND q.status = 'DEAD_LETTERED'
		  )
		ORDER BY d.created_at, d.id LIMIT $1`, limit, pq.Array(excluded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []model.LAJobItem
	for rows.Next() {
		var job model.LAJobItem
		if err := rows.Scan(&job.TenantID, &job.DispatchID); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func (s *PostgresStore) PrivateLARecipients(ctx context.Context, tenantID uuid.UUID, dispatchID, cursor string, limit int) ([]string, error) {
	if limit < 1 {
		return nil, ErrInvalidTenantResource
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.id
		FROM delivery_receipts r JOIN live_activity_dispatches d ON d.tenant_id = r.tenant_id AND d.id = r.la_dispatch_id
		WHERE r.tenant_id = $1 AND r.la_dispatch_id = $2 AND r.id > $3 AND r.status = 'PENDING'
		  AND d.status = 'DISPATCHED'
		  AND (r.la_retry_at IS NULL OR r.la_retry_at <= statement_timestamp())
		ORDER BY r.id LIMIT $4`, tenantID, dispatchID, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PostgresStore) ClaimPrivateLAAttempt(ctx context.Context, tenantID uuid.UUID, dispatchID, receiptID string, claimID uuid.UUID) (PrivateLAAttempt, error) {
	if tenantID == uuid.Nil || claimID == uuid.Nil {
		return PrivateLAAttempt{}, ErrInvalidTenantResource
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE delivery_receipts r
		SET status = 'SENDING', claim_id = $4, la_claimed_at = COALESCE(r.la_claimed_at, clock_timestamp()),
		    la_retry_at = NULL, la_attempt_count = r.la_attempt_count + (r.status = 'PENDING')::int
		FROM live_activity_dispatches d
		WHERE r.tenant_id = $1 AND r.la_dispatch_id = $2 AND r.id = $3
		    AND ((r.status = 'PENDING' AND (r.la_retry_at IS NULL OR r.la_retry_at <= statement_timestamp()))
		        OR (r.status = 'SENDING' AND r.claim_id = $4))
		    AND d.tenant_id = r.tenant_id AND d.id = r.la_dispatch_id AND d.status = 'DISPATCHED'`,
		tenantID, dispatchID, receiptID, claimID)
	if err != nil {
		return PrivateLAAttempt{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return PrivateLAAttempt{}, err
	}
	if count == 0 {
		return PrivateLAAttempt{}, ErrPrivateLAAttemptDone
	}
	return s.CheckPrivateLAAttempt(ctx, tenantID, dispatchID, receiptID, claimID)
}

func (s *PostgresStore) CheckPrivateLAAttempt(ctx context.Context, tenantID uuid.UUID, dispatchID, receiptID string, claimID uuid.UUID) (PrivateLAAttempt, error) {
	return readPrivateLAAttempt(ctx, s.db, tenantID, dispatchID, receiptID, claimID, false)
}

func (s *PostgresStore) AdmitPrivateLAAttempt(ctx context.Context, tenantID uuid.UUID, dispatchID, receiptID string, claimID uuid.UUID, expected PrivateLAAttempt) error {
	if expected.Job.Action != model.LiveActivityActionStart {
		current, err := s.CheckPrivateLAAttempt(ctx, tenantID, dispatchID, receiptID, claimID)
		if err != nil {
			return err
		}
		if !expected.MatchesAdmission(current) {
			return ErrPrivateLAAttemptStale
		}
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := readPrivateLAAttempt(ctx, tx, tenantID, dispatchID, receiptID, claimID, false)
	if err != nil {
		return err
	}
	if !expected.MatchesAdmission(current) {
		return ErrPrivateLAAttemptStale
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE delivery_receipts SET la_admitted_at = clock_timestamp()
		WHERE tenant_id = $1 AND la_dispatch_id = $2 AND id = $3 AND claim_id = $4 AND la_admitted_at IS NULL`,
		tenantID, dispatchID, receiptID, claimID); err != nil {
		return err
	}
	return tx.Commit()
}

func (a PrivateLAAttempt) MatchesAdmission(current PrivateLAAttempt) bool {
	return a.Job.Action == current.Job.Action && a.TenantPushAttempt == current.TenantPushAttempt && a.TokenID == current.TokenID &&
		a.PrivateLiveActivityIdentity == current.PrivateLiveActivityIdentity &&
		a.SupportsUpdateToken == current.SupportsUpdateToken
}

type privateLAAttemptReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readPrivateLAAttempt(ctx context.Context, db privateLAAttemptReader, tenantID uuid.UUID, dispatchID, receiptID string, claimID uuid.UUID, startOutcome bool) (PrivateLAAttempt, error) {
	var attempt PrivateLAAttempt
	attempt.ProviderRef.TenantID = tenantID
	attempt.Job.TenantID = tenantID
	attempt.Job.DispatchID = dispatchID
	var payload, options []byte
	err := db.QueryRowContext(ctx, readPrivateLAAttemptSQL, tenantID, dispatchID, receiptID, claimID, startOutcome).Scan(
		&attempt.Token, &attempt.Platform, &attempt.ProviderRef.RouteID, &attempt.CredentialVersion,
		&attempt.TokenID, &attempt.InstanceID, &attempt.InstallationID, &attempt.OwnershipVersion, &attempt.DispatchVersion,
		&attempt.SupportsUpdateToken, &attempt.Job.JobID, &attempt.Job.ActivityID, &attempt.Job.Activity,
		&attempt.Job.Action, &payload, &options, &attempt.Job.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PrivateLAAttempt{}, ErrPrivateLAAttemptStale
	}
	attempt.Job.Payload = payload
	attempt.Job.Options = options
	return attempt, err
}

const readPrivateLAAttemptSQL = `
	WITH dispatch_scope AS MATERIALIZED (
	    SELECT j.tenant_id, j.id, j.user_uid, j.tenant_topic_id, j.activity_id, j.activity_type, j.ending_at,
	           dispatch.action, dispatch.payload, dispatch.options, dispatch.created_at, dispatch.private_version
	    FROM live_activity_dispatches dispatch
	    JOIN live_activity_jobs j ON j.tenant_id = dispatch.tenant_id AND j.id = dispatch.live_activity_job_id
	    WHERE dispatch.tenant_id = $1 AND dispatch.id = $2 AND dispatch.status = 'DISPATCHED'
	        AND j.delivery_class = 'private' AND j.status = 'ACTIVE' AND j.closed_at IS NULL
	        AND j.expires_at > statement_timestamp() AND (
	            (dispatch.action = 'start' AND j.ending_at IS NULL)
	            OR (dispatch.action IN ('update', 'end') AND dispatch.private_version = j.private_dispatch_version
	                AND (dispatch.action = 'end') = (j.ending_at IS NOT NULL))
	        )
	    FOR SHARE OF j
	), claimed AS MATERIALIZED (
	    SELECT j.*, r.device_id, r.ownership_version, r.la_instance_id, r.provider_config_id,
	           r.token_id, r.registration_id, r.registration_version, r.credential_version, r.la_binding_version, r.la_admitted_at
	    FROM dispatch_scope j
	    JOIN delivery_receipts r ON r.tenant_id = j.tenant_id AND r.la_dispatch_id = $2
	    WHERE r.id = $3 AND r.claim_id = $4 AND r.status = 'SENDING'
	    FOR SHARE OF r
	), installation AS MATERIALIZED (
	    SELECT r.*, d.user_uid AS current_owner
	    FROM claimed r
	    JOIN tenant_devices d ON d.tenant_id = r.tenant_id AND d.id = r.device_id
	        AND d.ownership_version = r.ownership_version AND d.origin = 'registered' AND d.retired_at IS NULL
	        AND d.notification_permission IN ('authorized', 'provisional', 'ephemeral')
	    FOR SHARE OF d
	), participation AS MATERIALIZED (
	    SELECT d.*, i.platform
	    FROM installation d
	    JOIN live_activity_token_activities i ON i.tenant_id = d.tenant_id AND i.job_id = d.id
	        AND i.instance_id = d.la_instance_id AND i.device_id = d.device_id AND i.provider_config_id = d.provider_config_id
	        AND i.original_user_uid = d.current_owner AND i.ownership_version = d.ownership_version
	    WHERE (d.user_uid = d.current_owner OR EXISTS (
	        SELECT 1 FROM user_topic_subscriptions m
	        WHERE m.tenant_id = i.tenant_id AND m.user_uid = i.original_user_uid AND m.topic_id = d.tenant_topic_id
	            AND m.la_membership_id = i.membership_id
	        FOR SHARE OF m
	    )) AND (
	        (d.action = 'start' AND i.state = 'start_requested' AND EXISTS (
	            SELECT 1 FROM device_live_activity_settings settings
	            WHERE settings.tenant_id = i.tenant_id AND settings.device_id = i.device_id
	                AND settings.activity_type = d.activity_type AND settings.auto_start_enabled
	                AND settings.selected_start_registration_id = d.token_id AND settings.binding_version = d.la_binding_version
	            FOR SHARE OF settings
	        ))
	        OR (d.action IN ('update', 'end') AND i.state = 'active'
	            AND i.update_token_id = d.token_id AND i.binding_version = d.la_binding_version)
	    )
	    FOR SHARE OF i
	), registration AS MATERIALIZED (
	    SELECT i.*, t.token, COALESCE(t.supports_update_token, t.supports_broadcast_channels) AS supports_update_token
	    FROM participation i
	    JOIN live_activity_tokens t ON t.tenant_id = i.tenant_id AND t.device_id = i.device_id
	        AND t.id = i.token_id AND t.id = i.registration_id::text
	        AND (t.registration_version = i.registration_version OR $5::boolean)
	        AND t.provider_config_id = i.provider_config_id AND t.platform = i.platform
	        AND t.superseded_at IS NULL AND t.invalidated_at IS NULL
	        AND (t.expires_at IS NULL OR t.expires_at > statement_timestamp())
	    WHERE (NOT $5::boolean OR (i.action = 'start' AND i.platform = 'fcm' AND i.la_admitted_at IS NOT NULL))
	        AND ((i.action = 'start' AND i.platform = 'apns' AND t.token_type = 'start')
	        OR ((i.action <> 'start' OR i.platform = 'fcm') AND t.token_type = 'update'))
	    FOR SHARE OF t
	), route AS MATERIALIZED (
	    SELECT t.*
	    FROM registration t
	    JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
	        AND p.credential_version = t.credential_version AND p.enabled AND NOT p.authorization_failed
	    FOR SHARE OF p
	)
	SELECT r.token, r.platform, r.provider_config_id, r.credential_version, r.token_id, r.la_instance_id,
	       r.device_id, r.ownership_version, r.private_version,
	       r.supports_update_token, r.id, r.activity_id, r.activity_type, r.action, r.payload, r.options, r.created_at
	FROM route r JOIN tenants a ON a.id = r.tenant_id AND a.disabled_at IS NULL
	FOR SHARE OF a`

func (s *PostgresStore) ApplyPrivateLAOutcome(ctx context.Context, receipt model.DeliveryReceipt) error {
	switch receipt.Status {
	case model.DeliveryStatusSkipped, model.DeliveryStatusUnknown, model.DeliveryStatusFailed, model.DeliveryStatusSuccess:
	default:
		return ErrInvalidTenantResource
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var action model.LiveActivityAction
	var expiry sql.NullTime
	err = tx.QueryRowContext(ctx, `
		SELECT d.action, j.expires_at FROM live_activity_dispatches d JOIN live_activity_jobs j ON j.tenant_id = d.tenant_id AND j.id = d.live_activity_job_id
		WHERE d.tenant_id = $1 AND d.id = $2 FOR UPDATE OF j, d`, receipt.TenantID, receipt.JobID).Scan(&action, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var deviceID uuid.UUID
	var attempts int
	err = tx.QueryRowContext(ctx, `
		SELECT device_id, la_attempt_count FROM delivery_receipts
		WHERE tenant_id = $1 AND la_dispatch_id = $2 AND id = $3 AND claim_id = $4 AND status = 'SENDING'
		FOR UPDATE`, receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID).Scan(&deviceID, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	if receipt.Status == model.DeliveryStatusFailed && receipt.StatusReason == model.TenantPushReasonProviderUnavailable &&
		attempts > 0 && attempts <= min(receipt.RetryLimit, math.MaxInt32-1) {
		backoff := 4 * time.Second
		if attempts == 1 {
			backoff = time.Second
		}
		if receipt.RetryBackoff > 0 {
			backoff = receipt.RetryBackoff << min(attempts-1, 4)
			backoff += rand.N(backoff/4 + 1)
		}
		retryAt := sql.NullTime{Time: receipt.RetryAt, Valid: !receipt.RetryAt.IsZero()}
		observedAt := sql.NullTime{Time: receipt.DispatchedAt, Valid: !receipt.DispatchedAt.IsZero()}
		result, err := tx.ExecContext(ctx, `
			WITH retry AS (
			    SELECT GREATEST(
			        statement_timestamp(),
			        COALESCE($6::timestamptz, statement_timestamp()) + $5::bigint * INTERVAL '1 microsecond',
			        $7::timestamptz
			    ) AS due_at
			)
			UPDATE delivery_receipts SET status = 'PENDING', claim_id = NULL, la_claimed_at = NULL, la_admitted_at = NULL,
			    la_retry_at = retry.due_at
			FROM retry WHERE tenant_id = $1 AND la_dispatch_id = $2 AND id = $3 AND claim_id = $4
			    AND retry.due_at < $8::timestamptz`,
			receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID, backoff.Microseconds()+1, observedAt, retryAt, expiry)
		if err != nil {
			return err
		}
		if queued, err := result.RowsAffected(); err != nil {
			return err
		} else if queued != 0 {
			return tx.Commit()
		}
	}

	invalidates := receipt.RejectedRegistration()
	if invalidates || (receipt.Status == model.DeliveryStatusSuccess && action == model.LiveActivityActionStart) {
		var locked int
		err = tx.QueryRowContext(ctx, `
			SELECT 1 FROM tenant_devices WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, receipt.TenantID, deviceID).Scan(&locked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := applyCurrentPrivateLAOutcome(ctx, tx, receipt, invalidates); err != nil {
				return err
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE delivery_receipts SET status = $5, status_reason = $6, dispatched_at = $7
		WHERE tenant_id = $1 AND la_dispatch_id = $2 AND id = $3 AND claim_id = $4`,
		receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID, receipt.Status,
		nullableString(privateLAOutcomeReason(receipt)), requiredTime(receipt.DispatchedAt)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE live_activity_dispatches SET
		    success_count = success_count + ($3 = 'SUCCESS')::int,
		    failure_count = failure_count + ($3 <> 'SUCCESS')::int,
		    skipped_count = skipped_count + ($3 = 'SKIPPED')::int,
		    unknown_count = unknown_count + ($3 = 'UNKNOWN')::int
		WHERE tenant_id = $1 AND id = $2`, receipt.TenantID, receipt.JobID, receipt.Status); err != nil {
		return err
	}
	if err := completePrivateLADispatch(ctx, tx, receipt.TenantID, receipt.JobID); err != nil {
		return err
	}
	return tx.Commit()
}

func applyCurrentPrivateLAOutcome(ctx context.Context, tx *sql.Tx, receipt model.DeliveryReceipt, invalidates bool) error {
	if invalidates {
		_, err := tx.ExecContext(ctx, `
			WITH current_endpoint AS MATERIALIZED (
			    SELECT t.id FROM delivery_receipts r
			    JOIN tenant_devices d ON d.tenant_id = r.tenant_id AND d.id = r.device_id
			        AND d.ownership_version = r.ownership_version AND d.retired_at IS NULL AND d.origin = 'registered'
			    JOIN live_activity_tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id AND t.id = r.token_id
			        AND t.id = r.registration_id::text AND t.registration_version = r.registration_version AND t.provider_config_id = r.provider_config_id
			        AND t.superseded_at IS NULL AND t.invalidated_at IS NULL
			    JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
			        AND p.credential_version = r.credential_version AND p.enabled AND NOT p.authorization_failed
			    JOIN tenants a ON a.id = r.tenant_id AND a.disabled_at IS NULL
			    WHERE r.tenant_id = $1 AND r.la_dispatch_id = $2 AND r.id = $3
			        AND r.claim_id = $4 AND r.status = 'SENDING'
			        AND ($5::timestamptz IS NULL OR t.last_seen_at <= $5)
			    FOR UPDATE OF t FOR SHARE OF p, a
			)
			UPDATE live_activity_tokens t SET invalidated_at = clock_timestamp(),
			    token = CASE WHEN t.platform = 'apns' AND t.token_type = 'update' THEN '' ELSE t.token END,
			    token_fingerprint = CASE WHEN t.platform = 'apns' AND t.token_type = 'update' THEN NULL ELSE t.token_fingerprint END,
			    registration_operation_id = CASE WHEN t.platform = 'apns' AND t.token_type = 'update' THEN NULL ELSE t.registration_operation_id END,
			    superseded_at = CASE WHEN t.platform = 'apns' AND t.token_type = 'update' THEN clock_timestamp() ELSE t.superseded_at END
			FROM current_endpoint e WHERE t.tenant_id = $1 AND t.id = e.id`,
			receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID, receipt.TokenInvalidSince)
		return err
	}
	attempt, err := readPrivateLAAttempt(ctx, tx, receipt.TenantID, receipt.JobID, receipt.ID, receipt.ClaimID, true)
	if errors.Is(err, ErrPrivateLAAttemptStale) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
			UPDATE live_activity_token_activities SET update_token_id = $3, state = 'active', last_seen_at = now()
			WHERE tenant_id = $1 AND instance_id = $2 AND state = 'start_requested'`,
		receipt.TenantID, attempt.InstanceID, attempt.TokenID)
	return err
}

func privateLAOutcomeReason(receipt model.DeliveryReceipt) string {
	switch receipt.Status {
	case model.DeliveryStatusSkipped:
		return model.TenantPushReasonRecipientStale
	case model.DeliveryStatusUnknown:
		return model.TenantPushReasonDeliveryUnknown
	case model.DeliveryStatusFailed:
		switch receipt.StatusReason {
		case model.TenantPushReasonProviderUnavailable, model.TenantPushReasonProviderDisabled,
			model.TenantPushReasonProviderAuthorizationFailed, model.TenantPushReasonInvalidRegistration,
			model.TenantPushReasonRegistrationMismatch, model.TenantPushReasonThirdPartyAuth,
			model.TenantPushReasonPayloadTooLarge, model.TenantPushReasonBadCollapseID:
			return receipt.StatusReason
		default:
			return model.TenantPushReasonProviderRejected
		}
	}
	return ""
}

func completePrivateLADispatch(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, dispatchID string) error {
	var action model.LiveActivityAction
	var jobID string
	var noPossibleAcceptance bool
	var completedAt time.Time
	err := tx.QueryRowContext(ctx, `
		UPDATE live_activity_dispatches SET status = 'COMPLETED', completed_at = statement_timestamp()
		WHERE tenant_id = $1 AND id = $2 AND status = 'DISPATCHED' AND total_count = success_count + failure_count
		RETURNING action, live_activity_job_id, success_count = 0 AND unknown_count = 0, completed_at`, tenantID, dispatchID).Scan(&action, &jobID, &noPossibleAcceptance, &completedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if action == model.LiveActivityActionStart && noPossibleAcceptance {
		_, err = tx.ExecContext(ctx, `
            UPDATE live_activity_jobs j SET status = CASE WHEN expires_at <= $3 THEN 'CLOSED' ELSE 'FAILED' END,
                closed_at = LEAST(expires_at, $3), updated_at = $3
            WHERE tenant_id = $1 AND id = $2 AND status = 'ACTIVE' AND ending_at IS NULL
                AND NOT EXISTS (SELECT 1 FROM live_activity_token_activities i
                    WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.state = 'active')`, tenantID, jobID, completedAt)
		return err
	}
	if action != model.LiveActivityActionEnd {
		return nil
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE live_activity_jobs SET status = 'CLOSED', closed_at = LEAST(expires_at, $3), updated_at = $3
		WHERE tenant_id = $1 AND id = $2 AND status = 'ACTIVE'`, tenantID, jobID, completedAt)
	return err
}

func (s *PostgresStore) ExpirePrivateLAClaims(ctx context.Context, limit int) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT tenant_id, la_dispatch_id
		FROM delivery_receipts
		WHERE la_dispatch_id IS NOT NULL AND status = 'SENDING' AND la_claimed_at <= now() - INTERVAL '5 minutes'
		ORDER BY tenant_id, la_dispatch_id LIMIT $1`, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	type dispatchKey struct {
		tenantID uuid.UUID
		id       string
	}
	var dispatches []dispatchKey
	for rows.Next() {
		var key dispatchKey
		if err := rows.Scan(&key.tenantID, &key.id); err != nil {
			return err
		}
		dispatches = append(dispatches, key)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, key := range dispatches {
		if err := s.expirePrivateLADispatchClaims(ctx, key.tenantID, key.id); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresStore) expirePrivateLADispatchClaims(ctx context.Context, tenantID uuid.UUID, dispatchID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var locked string
	err = tx.QueryRowContext(ctx, `
		SELECT j.id FROM live_activity_dispatches d JOIN live_activity_jobs j ON j.tenant_id = d.tenant_id AND j.id = d.live_activity_job_id
		WHERE d.tenant_id = $1 AND d.id = $2 AND d.status = 'DISPATCHED' FOR UPDATE OF j, d SKIP LOCKED`, tenantID, dispatchID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE delivery_receipts SET status = 'UNKNOWN', status_reason = $3, dispatched_at = now()
		WHERE tenant_id = $1 AND la_dispatch_id = $2 AND status = 'SENDING'
		    AND la_claimed_at <= now() - INTERVAL '5 minutes'`, tenantID, dispatchID, model.TenantPushReasonDeliveryUnknown)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE live_activity_dispatches SET failure_count = failure_count + $3, unknown_count = unknown_count + $3
		WHERE tenant_id = $1 AND id = $2`,
		tenantID, dispatchID, count); err != nil {
		return fmt.Errorf("count expired private LA attempts: %w", err)
	}
	if err := completePrivateLADispatch(ctx, tx, tenantID, dispatchID); err != nil {
		return err
	}
	return tx.Commit()
}
