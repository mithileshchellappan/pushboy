package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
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

type PrivateLADispatchRequest struct {
	TenantID     uuid.UUID
	UserUID      uuid.UUID
	TopicID      string
	OperationID  uuid.UUID
	ActivityID   string
	ActivityType string
	Action       model.LiveActivityAction
	Payload      json.RawMessage
	Options      json.RawMessage
	ExpiresAt    *time.Time
}

const privateLAJobColumns = `j.id, j.tenant_id, j.activity_id, j.activity_type, j.user_uid,
	COALESCE(j.tenant_topic_id, ''), CASE WHEN j.status = 'ACTIVE' AND j.expires_at <= statement_timestamp() THEN 'CLOSED' ELSE j.status END,
    j.latest_payload, j.options, j.created_at, j.updated_at, j.expires_at,
    CASE WHEN j.status = 'ACTIVE' AND j.expires_at <= statement_timestamp() THEN j.expires_at ELSE j.closed_at END`

func scanPrivateLAJob(row interface{ Scan(...any) error }) (*LiveActivityJob, error) {
	var job LiveActivityJob
	var userUID uuid.NullUUID
	var payload, options []byte
	err := row.Scan(&job.ID, &job.TenantID, &job.ActivityID, &job.ActivityType, &userUID,
		&job.TenantTopicID, &job.Status, &payload, &options, &job.CreatedAt, &job.UpdatedAt,
		&job.ExpiresAt, &job.ClosedAt)
	job.UserUID = userUID.UUID
	job.LatestPayload = payload
	job.Options = options
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Errors.NotFound
	}
	return &job, err
}

const privateLADispatchColumns = `d.id, d.tenant_id, d.operation_id, d.live_activity_job_id,
	d.action, d.payload, d.options, d.status, d.total_count, d.success_count, d.failure_count,
	d.skipped_count, d.unknown_count, d.created_at, d.completed_at`

func scanPrivateLADispatch(row interface{ Scan(...any) error }) (*LiveActivityDispatch, []byte, error) {
	var dispatch LiveActivityDispatch
	var digest, payload, options []byte
	err := row.Scan(&dispatch.ID, &dispatch.TenantID, &dispatch.OperationID, &dispatch.LiveActivityJobID,
		&dispatch.Action, &payload, &options, &dispatch.Status, &dispatch.TotalCount,
		&dispatch.SuccessCount, &dispatch.FailureCount, &dispatch.SkippedCount, &dispatch.UnknownCount,
		&dispatch.CreatedAt, &dispatch.CompletedAt, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, Errors.NotFound
	}
	dispatch.Payload = payload
	dispatch.Options = options
	return &dispatch, digest, err
}

func (s *PostgresStore) GetPrivateLAJob(ctx context.Context, tenantID uuid.UUID, activityID string) (*LiveActivityJob, error) {
	return scanPrivateLAJob(s.db.QueryRowContext(ctx, `
		SELECT `+privateLAJobColumns+` FROM live_activity_jobs j
		WHERE j.tenant_id = $1 AND j.activity_id = $2 AND j.delivery_class = 'private'`, tenantID, activityID))
}

func (s *PostgresStore) GetPrivateLADispatch(ctx context.Context, tenantID uuid.UUID, activityID, dispatchID string) (*LiveActivityDispatch, error) {
	dispatch, _, err := scanPrivateLADispatch(s.db.QueryRowContext(ctx, `
		SELECT `+privateLADispatchColumns+`, d.request_digest
		FROM live_activity_dispatches d JOIN live_activity_jobs j ON j.tenant_id = d.tenant_id AND j.id = d.live_activity_job_id
		WHERE j.tenant_id = $1 AND j.activity_id = $2 AND d.id = $3 AND j.delivery_class = 'private'`, tenantID, activityID, dispatchID))
	return dispatch, err
}

func (s *PostgresStore) CreatePrivateLADispatch(ctx context.Context, req PrivateLADispatchRequest) (*LiveActivityJob, *LiveActivityDispatch, error) {
	if err := validatePrivateLADispatch(req); err != nil {
		return nil, nil, err
	}
	options, err := model.ParseLiveActivityOptions(req.Options)
	if err != nil {
		return nil, nil, ErrInvalidTenantResource
	}
	encoded, err := canonicalPrivateLARequest(req)
	if err != nil {
		return nil, nil, ErrInvalidTenantResource
	}
	digest := sha256.Sum256(encoded)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	if err := lockLAActivity(ctx, tx, "private-operation/"+req.TenantID.String()+"/"+req.OperationID.String()); err != nil {
		return nil, nil, err
	}
	replay, storedDigest, err := scanPrivateLADispatch(tx.QueryRowContext(ctx, `
		SELECT `+privateLADispatchColumns+`, d.request_digest FROM live_activity_dispatches d
		WHERE d.tenant_id = $1 AND d.operation_id = $2`, req.TenantID, req.OperationID))
	if err == nil {
		if !bytes.Equal(storedDigest, digest[:]) {
			return nil, nil, Errors.Conflict
		}
		job, err := scanPrivateLAJob(tx.QueryRowContext(ctx, `
			SELECT `+privateLAJobColumns+` FROM live_activity_jobs j WHERE j.tenant_id = $1 AND j.id = $2`, req.TenantID, replay.LiveActivityJobID))
		return job, replay, err
	}
	if !errors.Is(err, Errors.NotFound) {
		return nil, nil, err
	}

	if err := lockTenantLAActivity(ctx, tx, req.TenantID, req.ActivityID); err != nil {
		return nil, nil, err
	}
	var job *LiveActivityJob
	if req.Action == model.LiveActivityActionStart {
		job, err = startPrivateLAJob(ctx, tx, req)
	} else {
		job, err = advancePrivateLAJob(ctx, tx, req)
	}
	if err != nil {
		return nil, nil, err
	}

	payload := req.Payload
	if len(bytes.TrimSpace(payload)) == 0 || bytes.Equal(bytes.TrimSpace(payload), []byte("null")) {
		payload = job.LatestPayload
	}
	dispatch, _, err := scanPrivateLADispatch(tx.QueryRowContext(ctx, `
		INSERT INTO live_activity_dispatches AS d
		    (id, tenant_id, operation_id, request_digest, private_version, live_activity_job_id, action,
		     payload, options, status, total_count, success_count, failure_count, created_at)
		SELECT $3, tenant_id, $4, $5, private_dispatch_version, id, $6, $7, $8, 'DISPATCHED', 0, 0, 0, now()
		FROM live_activity_jobs WHERE tenant_id = $1 AND id = $2
		RETURNING `+privateLADispatchColumns+`, d.request_digest`,
		req.TenantID, job.ID, uuid.NewString(), req.OperationID, digest[:], req.Action, payload, nullableJSONRawMessage(req.Options)))
	if err != nil {
		return nil, nil, err
	}
	if err := snapshotPrivateLADispatch(ctx, tx, req, job.ID, dispatch.ID); err != nil {
		return nil, nil, err
	}
	if req.Action == model.LiveActivityActionStart && req.ExpiresAt != nil && job.ExpiresAt.After(job.CreatedAt.Add(8*time.Hour)) {
		job, err = scanPrivateLAJob(tx.QueryRowContext(ctx, `
            UPDATE live_activity_jobs AS j SET expires_at = CASE WHEN EXISTS (
                SELECT 1 FROM live_activity_token_activities i WHERE i.tenant_id = j.tenant_id AND i.job_id = j.id AND i.platform = 'fcm'
            ) THEN expires_at ELSE LEAST(expires_at, created_at + INTERVAL '8 hours') END
            WHERE tenant_id = $1 AND id = $2 RETURNING `+privateLAJobColumns, req.TenantID, job.ID))
		if err != nil {
			return nil, nil, err
		}
	}
	if req.Action == model.LiveActivityActionStart && !options.ValidAPNsStart() {
		var hasAPNs bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM live_activity_token_activities
			    WHERE tenant_id = $1 AND job_id = $2 AND platform = 'apns')`, req.TenantID, job.ID).Scan(&hasAPNs)
		if err != nil {
			return nil, nil, err
		}
		if hasAPNs {
			return nil, nil, ErrInvalidTenantResource
		}
	}
	dispatch, _, err = scanPrivateLADispatch(tx.QueryRowContext(ctx, `
		UPDATE live_activity_dispatches d SET total_count = (
		    SELECT count(*) FROM delivery_receipts r WHERE r.tenant_id = d.tenant_id AND r.la_dispatch_id = d.id
		) WHERE d.tenant_id = $1 AND d.id = $2 RETURNING `+privateLADispatchColumns+`, d.request_digest`, req.TenantID, dispatch.ID))
	if err != nil {
		return nil, nil, err
	}
	if dispatch.TotalCount == 0 {
		switch req.Action {
		case model.LiveActivityActionStart:
			_, err = tx.ExecContext(ctx, `
				WITH failed_job AS (
				    UPDATE live_activity_jobs SET status = 'FAILED', closed_at = now(), updated_at = now()
				    WHERE tenant_id = $1 AND id = $2 RETURNING id
				)
				UPDATE live_activity_dispatches d SET status = 'FAILED', completed_at = now()
				FROM failed_job WHERE d.tenant_id = $1 AND d.id = $3 AND d.live_activity_job_id = failed_job.id`,
				req.TenantID, job.ID, dispatch.ID)
		case model.LiveActivityActionUpdate:
			var pending bool
			err = tx.QueryRowContext(ctx, hasPendingPrivateLAStart, req.TenantID, job.ID).Scan(&pending)
			if err == nil && pending {
				return nil, nil, Errors.Conflict
			}
			if err == nil {
				err = completePrivateLADispatch(ctx, tx, req.TenantID, dispatch.ID)
			}
		case model.LiveActivityActionEnd:
			err = completePrivateLADispatch(ctx, tx, req.TenantID, dispatch.ID)
		}
		if err != nil {
			return nil, nil, err
		}
		dispatch, _, err = scanPrivateLADispatch(tx.QueryRowContext(ctx, `
			SELECT `+privateLADispatchColumns+`, d.request_digest FROM live_activity_dispatches d
			WHERE d.tenant_id = $1 AND d.id = $2`, req.TenantID, dispatch.ID))
		if err != nil {
			return nil, nil, err
		}
		if req.Action != model.LiveActivityActionUpdate {
			job, err = scanPrivateLAJob(tx.QueryRowContext(ctx, `
				SELECT `+privateLAJobColumns+` FROM live_activity_jobs j WHERE j.tenant_id = $1 AND j.id = $2`, req.TenantID, job.ID))
			if err != nil {
				return nil, nil, err
			}
		}
	} else {
		handoffPayload, err := json.Marshal(queueHandoffJobRef{
			DispatchID: dispatch.ID,
			TenantID:   req.TenantID.String(),
		})
		if err != nil {
			return nil, nil, fmt.Errorf("marshal private LA handoff: %w", err)
		}
		if err := insertQueueHandoffTx(ctx, tx, req.TenantID, QueueLaneLiveActivity, QueueStageJob, dispatch.ID, handoffPayload, DefaultQueueHandoffMaxAttempts); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return job, dispatch, nil
}

func canonicalPrivateLARequest(req PrivateLADispatchRequest) ([]byte, error) {
	for _, raw := range []*json.RawMessage{&req.Payload, &req.Options} {
		if len(*raw) == 0 {
			continue
		}
		var value any
		decoder := json.NewDecoder(bytes.NewReader(*raw))
		decoder.UseNumber()
		if !json.Valid(*raw) {
			return nil, ErrInvalidTenantResource
		}
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		*raw = encoded
	}
	return json.Marshal(req)
}

func validatePrivateLADispatch(req PrivateLADispatchRequest) error {
	if req.TenantID == uuid.Nil || req.OperationID == uuid.Nil || !validTenantResourceText(req.ActivityID, 128) ||
		req.ActivityID == "." || req.ActivityID == ".." {
		return ErrInvalidTenantResource
	}
	payload := bytes.TrimSpace(req.Payload)
	if req.Action != model.LiveActivityActionEnd && (len(payload) == 0 || bytes.Equal(payload, []byte("null"))) {
		return ErrInvalidTenantResource
	}
	switch req.Action {
	case model.LiveActivityActionStart:
		if !validTenantResourceText(req.ActivityType, 128) || (req.UserUID == uuid.Nil) == (req.TopicID == "") ||
			(req.TopicID != "" && !validTenantResourceText(req.TopicID, 128)) {
			return ErrInvalidTenantResource
		}
	case model.LiveActivityActionUpdate, model.LiveActivityActionEnd:
		if req.UserUID != uuid.Nil || req.TopicID != "" || req.ActivityType != "" || req.ExpiresAt != nil {
			return ErrInvalidTenantResource
		}
	default:
		return ErrInvalidTenantResource
	}
	return nil
}

func lockTenantLAActivity(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, activityID string) error {
	return lockLAActivity(ctx, tx, "tenant/"+tenantID.String()+"/"+activityID)
}

func startPrivateLAJob(ctx context.Context, tx *sql.Tx, req PrivateLADispatchRequest) (*LiveActivityJob, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
		    SELECT 1 FROM live_activity_jobs WHERE tenant_id = $1 AND activity_id = $2
		    UNION ALL
		    SELECT 1 FROM live_activity_channels WHERE tenant_id = $1 AND activity_id = $2
		)`, req.TenantID, req.ActivityID).Scan(&exists)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, Errors.Conflict
	}

	var tenantEnabled bool
	err = tx.QueryRowContext(ctx, `SELECT disabled_at IS NULL FROM tenants WHERE id = $1`, req.TenantID).Scan(&tenantEnabled)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !tenantEnabled {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, err
	}

	var userUID uuid.NullUUID
	var locked int
	if req.UserUID != uuid.Nil {
		userUID = uuid.NullUUID{UUID: req.UserUID, Valid: true}
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM users
			WHERE tenant_id = $1 AND uid = $2 AND deleted_at IS NULL FOR NO KEY UPDATE`, req.TenantID, req.UserUID).Scan(&locked)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM topics
			WHERE tenant_id = $1 AND id = $2 FOR NO KEY UPDATE`, req.TenantID, req.TopicID).Scan(&locked)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, err
	}

	if req.ExpiresAt != nil && !req.ExpiresAt.After(time.Now()) {
		return nil, ErrInvalidTenantResource
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE live_activity_jobs SET status = 'CLOSED', closed_at = expires_at, updated_at = statement_timestamp()
		WHERE tenant_id = $1 AND activity_type = $2 AND status = 'ACTIVE'
		    AND ending_at IS NULL AND closed_at IS NULL
		    AND expires_at <= statement_timestamp()
		    AND (user_uid = $3 OR tenant_topic_id = $4)`, req.TenantID, req.ActivityType, userUID, nullableString(req.TopicID)); err != nil {
		return nil, err
	}
	job, err := scanPrivateLAJob(tx.QueryRowContext(ctx, `
		INSERT INTO live_activity_jobs AS j
		    (id, tenant_id, activity_id, activity_type, user_uid, tenant_topic_id, status, latest_payload,
		     options, created_at, updated_at, expires_at, delivery_class, private_dispatch_version)
		VALUES ($1, $2, $3, $4, $5, $6, 'ACTIVE', $7, $8, now(), now(), COALESCE($9, now() + INTERVAL '8 hours'), 'private', 1)
		ON CONFLICT DO NOTHING
		RETURNING `+privateLAJobColumns, uuid.NewString(), req.TenantID, req.ActivityID, req.ActivityType, userUID,
		nullableString(req.TopicID), req.Payload, nullableJSONRawMessage(req.Options), req.ExpiresAt))
	if errors.Is(err, Errors.NotFound) {
		return nil, Errors.Conflict
	}
	return job, err
}

func advancePrivateLAJob(ctx context.Context, tx *sql.Tx, req PrivateLADispatchRequest) (*LiveActivityJob, error) {
	return scanPrivateLAJob(tx.QueryRowContext(ctx, `
		UPDATE live_activity_jobs j SET
		    ending_at = CASE WHEN $3 = 'end' THEN now() END,
		    latest_payload = CASE WHEN $3 = 'update' THEN $4 ELSE latest_payload END,
		    options = CASE WHEN $3 = 'update' THEN $5 ELSE options END,
		    updated_at = now(), private_dispatch_version = private_dispatch_version + 1
		FROM tenants a
		WHERE j.tenant_id = $1 AND j.activity_id = $2 AND j.delivery_class = 'private'
		  AND j.status = 'ACTIVE' AND j.ending_at IS NULL AND j.expires_at > statement_timestamp()
		  AND a.id = j.tenant_id AND a.disabled_at IS NULL
		RETURNING `+privateLAJobColumns, req.TenantID, req.ActivityID, req.Action,
		nullableJSONRawMessage(req.Payload), nullableJSONRawMessage(req.Options)))
}

func snapshotPrivateLADispatch(ctx context.Context, tx *sql.Tx, req PrivateLADispatchRequest, jobID, dispatchID string) error {
	query := snapshotPrivateLAUpdates
	if req.Action == model.LiveActivityActionStart {
		query = snapshotPrivateLAStarts
	}
	if _, err := tx.ExecContext(ctx, query, req.TenantID, jobID, dispatchID); err != nil {
		return fmt.Errorf("snapshot private live activity recipients: %w", err)
	}
	return nil
}

const snapshotPrivateLAStarts = `
	WITH targets AS MATERIALIZED (
	    SELECT j.tenant_id, j.id AS job_id, j.activity_id, j.activity_type, j.user_uid, NULL::uuid AS la_membership_id
	    FROM live_activity_jobs j
	    WHERE j.tenant_id = $1 AND j.id = $2 AND j.user_uid IS NOT NULL
	    UNION ALL
	    SELECT j.tenant_id, j.id, j.activity_id, j.activity_type, m.user_uid, m.la_membership_id
	    FROM live_activity_jobs j
	    JOIN user_topic_subscriptions m ON m.tenant_id = j.tenant_id AND m.topic_id = j.tenant_topic_id
	        AND m.la_membership_id IS NOT NULL
	    WHERE j.tenant_id = $1 AND j.id = $2
	), eligible AS MATERIALIZED (
	    SELECT gen_random_uuid() AS instance_id, d.tenant_id, d.id AS device_id, d.user_uid, d.ownership_version,
	           t.id AS token_id, t.registration_version, t.provider_config_id, t.platform,
	           p.credential_version, settings.binding_version, target.la_membership_id, target.job_id, target.activity_id
	    FROM targets target
	    JOIN tenant_devices d ON d.tenant_id = target.tenant_id AND d.user_uid = target.user_uid
	        AND d.origin = 'registered' AND d.retired_at IS NULL
	    JOIN users u ON u.tenant_id = d.tenant_id AND u.uid = d.user_uid AND u.deleted_at IS NULL
	    JOIN device_live_activity_settings settings ON settings.tenant_id = d.tenant_id AND settings.device_id = d.id
	        AND settings.activity_type = target.activity_type AND settings.auto_start_enabled
	    JOIN live_activity_tokens t ON t.tenant_id = d.tenant_id AND t.device_id = d.id
	        AND t.id = settings.selected_start_registration_id AND t.superseded_at IS NULL AND t.invalidated_at IS NULL
	        AND (t.expires_at IS NULL OR t.expires_at > statement_timestamp())
	        AND ((t.platform = 'apns' AND t.token_type = 'start') OR (t.platform = 'fcm' AND t.token_type = 'update'))
	    JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id
	        AND p.provider = t.platform AND p.enabled AND NOT p.authorization_failed
	    WHERE d.notification_permission IN ('authorized', 'provisional', 'ephemeral')
	    ORDER BY d.id FOR SHARE OF d
	), reserved_instances AS (
	    INSERT INTO live_activity_token_activities (instance_id, tenant_id, job_id, activity_id,
	        device_id, original_user_uid, ownership_version, provider_config_id, platform, membership_id,
	        state, binding_version, created_at, last_seen_at)
	    SELECT e.instance_id, e.tenant_id, e.job_id, e.activity_id, e.device_id, e.user_uid, e.ownership_version,
	        e.provider_config_id, e.platform, e.la_membership_id, 'start_requested', 0, now(), now()
	    FROM eligible e
	    RETURNING instance_id
	)
	INSERT INTO delivery_receipts (id, la_dispatch_id, la_instance_id, la_binding_version,
	    tenant_id, device_id, ownership_version, token_id, registration_id, registration_version,
	    provider_config_id, credential_version, status)
	SELECT gen_random_uuid()::text, $3, e.instance_id, e.binding_version, e.tenant_id, e.device_id,
	    e.ownership_version, e.token_id, e.token_id::uuid, e.registration_version, e.provider_config_id,
	    e.credential_version, 'PENDING'
	FROM eligible e
	WHERE (SELECT count(*) FROM reserved_instances) > 0`

const snapshotPrivateLAUpdates = `
	INSERT INTO delivery_receipts (id, la_dispatch_id, la_instance_id, la_binding_version,
	    tenant_id, device_id, ownership_version, token_id, registration_id, registration_version,
	    provider_config_id, credential_version, status)
	SELECT gen_random_uuid()::text, $3, i.instance_id, i.binding_version, i.tenant_id, i.device_id,
	    i.ownership_version, t.id, t.id::uuid, t.registration_version, t.provider_config_id, p.credential_version, 'PENDING'
	FROM live_activity_token_activities i
	JOIN live_activity_jobs j ON j.tenant_id = i.tenant_id AND j.id = i.job_id
	JOIN tenant_devices d ON d.tenant_id = i.tenant_id AND d.id = i.device_id AND d.origin = 'registered'
	    AND d.retired_at IS NULL AND d.user_uid = i.original_user_uid AND d.ownership_version = i.ownership_version
	    AND d.notification_permission IN ('authorized', 'provisional', 'ephemeral')
	JOIN live_activity_tokens t ON t.tenant_id = i.tenant_id AND t.id = i.update_token_id
	    AND t.invalidated_at IS NULL AND t.superseded_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > statement_timestamp())
	JOIN provider_configs p ON p.tenant_id = t.tenant_id AND p.id = t.provider_config_id
	    AND p.enabled AND NOT p.authorization_failed
	WHERE i.tenant_id = $1 AND i.job_id = $2 AND i.state = 'active'
	    AND (j.user_uid = i.original_user_uid OR EXISTS (
	        SELECT 1 FROM user_topic_subscriptions m
	        WHERE m.tenant_id = i.tenant_id AND m.user_uid = i.original_user_uid AND m.topic_id = j.tenant_topic_id
	            AND m.la_membership_id = i.membership_id
	    ))`

const hasPendingPrivateLAStart = `
	SELECT EXISTS (
	    SELECT 1
	    FROM live_activity_jobs j
	    JOIN tenants tenant ON tenant.id = j.tenant_id AND tenant.disabled_at IS NULL
	    JOIN live_activity_token_activities i ON i.tenant_id = j.tenant_id AND i.job_id = j.id
	        AND i.state = 'start_requested'
	    JOIN tenant_devices d ON d.tenant_id = i.tenant_id AND d.id = i.device_id AND d.origin = 'registered'
	        AND d.retired_at IS NULL AND d.user_uid = i.original_user_uid AND d.ownership_version = i.ownership_version
	        AND d.notification_permission IN ('authorized', 'provisional', 'ephemeral')
	    JOIN users u ON u.tenant_id = d.tenant_id AND u.uid = d.user_uid AND u.deleted_at IS NULL
	    JOIN live_activity_dispatches start ON start.tenant_id = j.tenant_id AND start.live_activity_job_id = j.id
	        AND start.action = 'start'
	    JOIN delivery_receipts r ON r.tenant_id = start.tenant_id AND r.la_dispatch_id = start.id
	        AND r.la_instance_id = i.instance_id
	    JOIN device_live_activity_settings settings ON settings.tenant_id = i.tenant_id AND settings.device_id = i.device_id
	        AND settings.activity_type = j.activity_type AND settings.auto_start_enabled
	        AND settings.binding_version = r.la_binding_version AND settings.selected_start_registration_id = r.token_id
	    JOIN live_activity_tokens t ON t.tenant_id = i.tenant_id AND t.device_id = i.device_id AND t.id = r.token_id
	        AND t.provider_config_id = i.provider_config_id AND t.platform = i.platform
	        AND ((i.platform = 'apns' AND t.token_type = 'start') OR (i.platform = 'fcm' AND t.token_type = 'update'))
	        AND t.superseded_at IS NULL AND t.invalidated_at IS NULL
	        AND (t.expires_at IS NULL OR t.expires_at > statement_timestamp())
	    JOIN provider_configs p ON p.tenant_id = i.tenant_id AND p.id = t.provider_config_id AND p.provider = t.platform
	        AND p.id = r.provider_config_id AND p.credential_version = r.credential_version AND p.enabled AND NOT p.authorization_failed
	    WHERE j.tenant_id = $1 AND j.id = $2
	        AND (j.user_uid = i.original_user_uid OR EXISTS (
	            SELECT 1 FROM user_topic_subscriptions m
	            WHERE m.tenant_id = i.tenant_id AND m.user_uid = i.original_user_uid AND m.topic_id = j.tenant_topic_id
	                AND m.la_membership_id = i.membership_id
	        ))
	        AND (
	            (r.status IN ('PENDING', 'SENDING') AND t.registration_version = r.registration_version)
	            OR (r.status IN ('SENDING', 'UNKNOWN', 'SUCCESS') AND r.la_admitted_at IS NOT NULL)
	        )
	)`

func redactDeletedUserPrivateLA(ctx context.Context, tx *sql.Tx, tenantID, userUID uuid.UUID) error {
	_, err := tx.ExecContext(ctx, `
		WITH jobs AS (
		    UPDATE live_activity_jobs SET latest_payload = '{}'::jsonb, options = NULL,
		        status = CASE WHEN status = 'ACTIVE' THEN 'CLOSED' ELSE status END,
		        closed_at = COALESCE(closed_at, LEAST(expires_at, now())), updated_at = now()
		    WHERE tenant_id = $1 AND user_uid = $2 AND delivery_class = 'private'
		    RETURNING id
		)
		UPDATE live_activity_dispatches d
		SET payload = '{}'::jsonb, options = NULL, request_digest = decode(repeat('00', 32), 'hex')
		FROM jobs WHERE d.tenant_id = $1 AND d.live_activity_job_id = jobs.id`, tenantID, userUID)
	return err
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func nullableJSONRawMessage(value json.RawMessage) any {
	trimmed := strings.TrimSpace(string(value))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	return []byte(trimmed)
}

func laConstraint(err error) string {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Constraint
	}
	return ""
}

func lockLAActivity(ctx context.Context, tx *sql.Tx, activityID string) error {
	_, err := tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock(
			hashtext('live-activity-channel'),
			hashtext($1)
		)`,
		activityID,
	)
	return err
}
