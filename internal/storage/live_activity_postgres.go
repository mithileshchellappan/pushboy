package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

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

func scanLAToken(scanner interface{ Scan(dest ...any) error }, token *LiveActivityToken) error {
	var platform string
	var tokenType string
	var expiresAt sql.NullTime
	var invalidatedAt sql.NullTime

	if err := scanner.Scan(
		&token.ID,
		&token.UserID,
		&platform,
		&tokenType,
		&token.Token,
		&token.SupportsBroadcastChannels,
		&token.CreatedAt,
		&token.LastSeenAt,
		&expiresAt,
		&invalidatedAt,
	); err != nil {
		return err
	}

	token.Platform = model.Platform(platform)
	token.TokenType = model.LiveActivityTokenType(tokenType)
	token.CreatedAt = token.CreatedAt.UTC()
	token.LastSeenAt = token.LastSeenAt.UTC()
	token.ExpiresAt = nullTimePtr(expiresAt)
	token.InvalidatedAt = nullTimePtr(invalidatedAt)
	return nil
}

const laJobSelectColumns = `
	id,
	activity_id,
	activity_type,
	COALESCE(user_id, ''),
	COALESCE(topic_id, ''),
	status,
	latest_payload,
	COALESCE(options, '{}'::jsonb),
	created_at,
	updated_at,
	expires_at,
	closed_at`

func scanLAJob(scanner interface{ Scan(dest ...any) error }, job *LiveActivityJob) error {
	var status string
	var latestPayload []byte
	var options []byte
	var expiresAt sql.NullTime
	var closedAt sql.NullTime

	if err := scanner.Scan(
		&job.ID,
		&job.ActivityID,
		&job.ActivityType,
		&job.UserID,
		&job.TopicID,
		&status,
		&latestPayload,
		&options,
		&job.CreatedAt,
		&job.UpdatedAt,
		&expiresAt,
		&closedAt,
	); err != nil {
		return err
	}

	job.Status = model.LiveActivityJobStatus(status)
	job.LatestPayload = latestPayload
	job.Options = options
	job.CreatedAt = job.CreatedAt.UTC()
	job.UpdatedAt = job.UpdatedAt.UTC()
	job.ExpiresAt = nullTimePtr(expiresAt)
	job.ClosedAt = nullTimePtr(closedAt)
	return nil
}

func isLAInvalidToken(reason string) bool {
	return strings.Contains(reason, "BadDeviceToken") ||
		strings.Contains(reason, "ExpiredToken") ||
		strings.Contains(reason, "Unregistered") ||
		strings.Contains(reason, "registration-token-not-registered")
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

type liveActivityFanoutScope struct {
	action     model.LiveActivityAction
	jobID      string
	activityID string
	userID     string
	topicID    string
}

func (s *PostgresStore) UpsertLiveActivityToken(ctx context.Context, token *LiveActivityToken) (*LiveActivityToken, error) {
	now := time.Now().UTC()
	if token.ID == "" {
		token.ID = token.Token
	}
	if token.CreatedAt.IsZero() {
		token.CreatedAt = now
	} else {
		token.CreatedAt = token.CreatedAt.UTC()
	}
	token.LastSeenAt = now
	activityID := token.ActivityID

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("error starting LA token upsert transaction: %w", err)
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(
		ctx,
		`INSERT INTO live_activity_tokens(
			id, user_id, platform, token_type, token, supports_broadcast_channels, created_at, last_seen_at, expires_at, invalidated_at
		)
		VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9, NULL)
		ON CONFLICT (platform, token_type, token) WHERE tenant_id IS NULL
		DO UPDATE SET
			user_id = EXCLUDED.user_id,
			supports_broadcast_channels = EXCLUDED.supports_broadcast_channels,
			last_seen_at = EXCLUDED.last_seen_at,
			expires_at = EXCLUDED.expires_at,
			invalidated_at = NULL
		RETURNING id, user_id, platform, token_type, token, supports_broadcast_channels, created_at, last_seen_at, expires_at, invalidated_at`,
		token.ID,
		token.UserID,
		token.Platform,
		token.TokenType,
		token.Token,
		token.SupportsBroadcastChannels,
		token.CreatedAt,
		token.LastSeenAt,
		optionalTime(token.ExpiresAt),
	)

	var stored LiveActivityToken
	if err := scanLAToken(row, &stored); err != nil {
		return nil, fmt.Errorf("error upserting LA token: %w", err)
	}

	if activityID != "" {
		if err := associateLiveActivityTokenTx(ctx, tx, activityID, stored.ID, now); err != nil {
			return nil, err
		}
		stored.ActivityID = activityID
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("error committing LA token upsert transaction: %w", err)
	}
	return &stored, nil
}

func associateLiveActivityTokenTx(ctx context.Context, tx *sql.Tx, activityID string, tokenID string, lastSeenAt time.Time) error {
	if activityID == "" {
		return fmt.Errorf("activityID is required for LA token association")
	}
	if tokenID == "" {
		return fmt.Errorf("tokenID is required for LA token association")
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO live_activity_token_activities(activity_id, token_id, created_at, last_seen_at)
		 VALUES($1, $2, $3, $3)
		 ON CONFLICT (activity_id, token_id)
		 DO UPDATE SET
		    last_seen_at = EXCLUDED.last_seen_at`,
		activityID,
		tokenID,
		lastSeenAt.UTC(),
	); err != nil {
		return fmt.Errorf("error associating LA token with activity: %w", err)
	}
	return nil
}

func (s *PostgresStore) InvalidateLiveActivityToken(ctx context.Context, userID string, tokenValue string) error {
	result, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_tokens
		 SET invalidated_at = NOW()
		 WHERE user_id = $1
		   AND token = $2
		   AND invalidated_at IS NULL`,
		userID,
		tokenValue,
	)
	if err != nil {
		return fmt.Errorf("error invalidating LA token: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}
	return nil
}

func (s *PostgresStore) SubscribeUserToLATopic(ctx context.Context, sub *LiveActivityUserTopicSubscription) (*LiveActivityUserTopicSubscription, error) {
	sub.CreatedAt = requiredTime(sub.CreatedAt)

	row := s.db.QueryRowContext(
		ctx,
		`INSERT INTO user_topic_subscriptions(legacy_la_subscription_id, user_id, topic_id, la_subscribed_at)
		VALUES($1, $2, $3, $4)
		ON CONFLICT (user_id, topic_id)
		DO UPDATE SET
			legacy_la_subscription_id = COALESCE(user_topic_subscriptions.legacy_la_subscription_id, EXCLUDED.legacy_la_subscription_id),
			la_subscribed_at = COALESCE(user_topic_subscriptions.la_subscribed_at, EXCLUDED.la_subscribed_at)
		RETURNING legacy_la_subscription_id, user_id, topic_id, la_subscribed_at`,
		sub.ID,
		sub.UserID,
		sub.TopicID,
		sub.CreatedAt,
	)

	var stored LiveActivityUserTopicSubscription
	if err := row.Scan(&stored.ID, &stored.UserID, &stored.TopicID, &stored.CreatedAt); err != nil {
		return nil, fmt.Errorf("error subscribing user to LA topic: %w", err)
	}
	stored.CreatedAt = stored.CreatedAt.UTC()
	return &stored, nil
}

func (s *PostgresStore) CreateOrGetLAStartJob(
	ctx context.Context,
	job *LiveActivityJob,
	createChannel func(context.Context) (string, error),
) (*LAStartJobResult, error) {
	result, err := s.createOrGetLAStartJob(ctx, job, createChannel)
	if err == nil || createChannel == nil || !errors.Is(err, errLAChannelSetup) {
		return result, err
	}

	fallback, fallbackErr := s.createOrGetLAStartJob(ctx, job, nil)
	if fallbackErr != nil {
		return nil, errors.Join(err, fmt.Errorf("token-only LA start fallback failed: %w", fallbackErr))
	}
	if fallback.Created && fallback.Channel == nil {
		fallback.ChannelError = err
	}
	return fallback, nil
}

func (s *PostgresStore) createOrGetLAStartJob(
	ctx context.Context,
	job *LiveActivityJob,
	createChannel func(context.Context) (string, error),
) (*LAStartJobResult, error) {
	job.CreatedAt = requiredTime(job.CreatedAt)
	job.UpdatedAt = requiredTime(job.UpdatedAt)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		if createChannel != nil {
			return nil, fmt.Errorf("%w: error starting LA start transaction: %w", errLAChannelSetup, err)
		}
		return nil, fmt.Errorf("error starting LA start transaction: %w", err)
	}
	defer tx.Rollback()

	if err := lockLAActivity(ctx, tx, job.ActivityID); err != nil {
		if createChannel != nil {
			return nil, fmt.Errorf("%w: error locking LA activity id: %w", errLAChannelSetup, err)
		}
		return nil, fmt.Errorf("error locking LA activity id: %w", err)
	}

	var existing LiveActivityJob
	err = scanLAJob(
		tx.QueryRowContext(
			ctx,
			`SELECT `+laJobSelectColumns+`
			 FROM live_activity_jobs
			 WHERE activity_id = $1 AND tenant_id IS NULL`,
			job.ActivityID,
		),
		&existing,
	)
	if err == nil {
		if existing.UserID != job.UserID || existing.TopicID != job.TopicID || existing.ActivityType != job.ActivityType {
			return nil, fmt.Errorf(
				"live activity job scope conflicts with requested scope: %w",
				Errors.Conflict,
			)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("error committing existing LA start transaction: %w", err)
		}
		return &LAStartJobResult{Job: &existing}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("error loading LA job by activity id: %w", err)
	}

	channel, _, channelErr := ensureLAChannelTx(
		ctx,
		tx,
		job.ActivityID,
		job.TopicID,
		createChannel,
	)
	if channelErr != nil && !errors.Is(channelErr, errLAChannelCreate) {
		return nil, channelErr
	}

	if job.UserID != "" {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM users WHERE tenant_id IS NULL AND id = $1 FOR UPDATE`, job.UserID); err != nil {
			return nil, fmt.Errorf("error locking LA user scope: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM topics WHERE tenant_id IS NULL AND id = $1 FOR NO KEY UPDATE`, job.TopicID); err != nil {
			return nil, fmt.Errorf("error locking LA topic scope: %w", err)
		}
	}

	closeArgs := []any{job.ActivityType}
	closeQuery := `
		UPDATE live_activity_jobs
		SET status = 'CLOSED',
		    closed_at = NOW(),
		    updated_at = NOW()
		WHERE activity_type = $1
		  AND status = 'ACTIVE'
		  AND closed_at IS NULL`
	if job.UserID != "" {
		closeQuery += `
		  AND user_id = $2
		  AND topic_id IS NULL`
		closeArgs = append(closeArgs, job.UserID)
	} else {
		closeQuery += `
		  AND topic_id = $2
		  AND user_id IS NULL`
		closeArgs = append(closeArgs, job.TopicID)
	}
	if _, err := tx.ExecContext(ctx, closeQuery, closeArgs...); err != nil {
		return nil, fmt.Errorf("error closing existing LA jobs for scope: %w", err)
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO live_activity_jobs(
			id, activity_id, activity_type, user_id, topic_id, status, latest_payload, options, created_at, updated_at, expires_at, closed_at
		)
		VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		job.ID,
		job.ActivityID,
		job.ActivityType,
		nullableString(job.UserID),
		nullableString(job.TopicID),
		job.Status,
		nullableJSONRawMessage(job.LatestPayload),
		nullableJSONRawMessage(job.Options),
		job.CreatedAt,
		job.UpdatedAt,
		optionalTime(job.ExpiresAt),
		optionalTime(job.ClosedAt),
	); err != nil {
		switch laConstraint(err) {
		case "live_activity_jobs_legacy_activity_idx":
			existingJob, getErr := s.GetLAJobByActivityID(ctx, job.ActivityID)
			if getErr != nil {
				return nil, getErr
			}
			return &LAStartJobResult{Job: existingJob}, nil
		case "idx_live_activity_jobs_active_user":
			existingJob, getErr := s.FindLAJobByUserScope(ctx, job.ActivityType, job.UserID)
			if getErr != nil {
				return nil, getErr
			}
			return &LAStartJobResult{Job: existingJob}, nil
		case "idx_live_activity_jobs_active_topic":
			existingJob, getErr := s.FindLAJobByTopicScope(ctx, job.ActivityType, job.TopicID)
			if getErr != nil {
				return nil, getErr
			}
			return &LAStartJobResult{Job: existingJob}, nil
		default:
			return nil, fmt.Errorf("error creating LA start job: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("error committing LA start transaction: %w", err)
	}
	return &LAStartJobResult{
		Job:          job,
		Channel:      channel,
		Created:      true,
		ChannelError: channelErr,
	}, nil
}

func (s *PostgresStore) GetLAJob(ctx context.Context, jobID string) (*LiveActivityJob, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT `+laJobSelectColumns+`
		 FROM live_activity_jobs
		 WHERE id = $1 AND tenant_id IS NULL`,
		jobID,
	)

	var job LiveActivityJob
	if err := scanLAJob(row, &job); err != nil {
		if err == sql.ErrNoRows {
			return nil, Errors.NotFound
		}
		return nil, fmt.Errorf("error getting LA job: %w", err)
	}
	return &job, nil
}

func (s *PostgresStore) GetLAJobByActivityID(ctx context.Context, activityID string) (*LiveActivityJob, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT `+laJobSelectColumns+`
		 FROM live_activity_jobs
		 WHERE activity_id = $1 AND tenant_id IS NULL`,
		activityID,
	)

	var job LiveActivityJob
	if err := scanLAJob(row, &job); err != nil {
		if err == sql.ErrNoRows {
			return nil, Errors.NotFound
		}
		return nil, fmt.Errorf("error getting LA job by activity id: %w", err)
	}
	return &job, nil
}

func (s *PostgresStore) FindLAJobByUserScope(ctx context.Context, activityType string, userID string) (*LiveActivityJob, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT `+laJobSelectColumns+`
		 FROM live_activity_jobs
		 WHERE activity_type = $1
		   AND user_id = $2
		   AND topic_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL
		   AND (expires_at IS NULL OR expires_at > NOW())
		 ORDER BY updated_at DESC
		 LIMIT 1`,
		activityType,
		userID,
	)

	var job LiveActivityJob
	if err := scanLAJob(row, &job); err != nil {
		if err == sql.ErrNoRows {
			return nil, Errors.NotFound
		}
		return nil, fmt.Errorf("error finding LA job by user scope: %w", err)
	}
	return &job, nil
}

func (s *PostgresStore) FindLAJobByTopicScope(ctx context.Context, activityType string, topicID string) (*LiveActivityJob, error) {
	row := s.db.QueryRowContext(
		ctx,
		`SELECT `+laJobSelectColumns+`
		 FROM live_activity_jobs
		 WHERE activity_type = $1
		   AND topic_id = $2
		   AND user_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL
		   AND (expires_at IS NULL OR expires_at > NOW())
		 ORDER BY updated_at DESC
		 LIMIT 1`,
		activityType,
		topicID,
	)

	var job LiveActivityJob
	if err := scanLAJob(row, &job); err != nil {
		if err == sql.ErrNoRows {
			return nil, Errors.NotFound
		}
		return nil, fmt.Errorf("error finding LA job by topic scope: %w", err)
	}
	return &job, nil
}

func (s *PostgresStore) UpdateLAJobPayloadIfActive(ctx context.Context, jobID string, payload json.RawMessage, options json.RawMessage, updatedAt time.Time) error {
	updatedAt = requiredTime(updatedAt)

	result, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_jobs
		 SET latest_payload = $1,
		     options = $2,
		     updated_at = $3
		 WHERE id = $4
		   AND tenant_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL
		   AND (expires_at IS NULL OR expires_at > NOW())`,
		nullableJSONRawMessage(payload),
		nullableJSONRawMessage(options),
		updatedAt,
		jobID,
	)
	if err != nil {
		return fmt.Errorf("error updating LA job payload: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}
	return nil
}

func (s *PostgresStore) RollbackLAStartJob(ctx context.Context, jobID string) error {
	if _, err := s.db.ExecContext(
		ctx,
		`DELETE FROM live_activity_jobs
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL
		   AND NOT EXISTS (
			SELECT 1
			FROM live_activity_dispatches
			WHERE live_activity_job_id = $1
		   )`,
		jobID,
	); err != nil {
		return fmt.Errorf("error rolling back LA start job: %w", err)
	}
	return nil
}

func (s *PostgresStore) CloseLAJobIfActive(ctx context.Context, jobID string, updatedAt time.Time) error {
	updatedAt = requiredTime(updatedAt)

	result, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_jobs
		 SET status = 'CLOSED',
		     closed_at = COALESCE(closed_at, NOW()),
		     updated_at = $2
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL`,
		jobID,
		updatedAt,
	)
	if err != nil {
		return fmt.Errorf("error closing LA job: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}
	return nil
}

func (s *PostgresStore) FailLAJobIfActive(ctx context.Context, jobID string) error {
	result, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_jobs
		 SET status = 'FAILED',
		     closed_at = COALESCE(closed_at, NOW()),
		     updated_at = NOW()
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL`,
		jobID,
	)
	if err != nil {
		return fmt.Errorf("error failing LA job: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}
	return nil
}

func (s *PostgresStore) CreateLADispatch(ctx context.Context, dispatch *LiveActivityDispatch) (*LiveActivityDispatch, error) {
	dispatch.CreatedAt = requiredTime(dispatch.CreatedAt)

	var id string
	err := s.db.QueryRowContext(
		ctx,
		`INSERT INTO live_activity_dispatches(
			id, live_activity_job_id, action, payload, options, status, total_count, success_count, failure_count, created_at, completed_at
		)
		SELECT $1, j.id, $3, $4, $5, $6, $7, $8, $9, $10, $11
		 FROM live_activity_jobs j WHERE j.id = $2 AND j.tenant_id IS NULL
		 RETURNING id`,
		dispatch.ID,
		dispatch.LiveActivityJobID,
		dispatch.Action,
		nullableJSONRawMessage(dispatch.Payload),
		nullableJSONRawMessage(dispatch.Options),
		dispatch.Status,
		dispatch.TotalCount,
		dispatch.SuccessCount,
		dispatch.FailureCount,
		dispatch.CreatedAt,
		optionalTime(dispatch.CompletedAt),
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("error creating LA dispatch: %w", err)
	}
	return dispatch, nil
}

func (s *PostgresStore) UpdateLADispatchStatus(ctx context.Context, dispatchID string, status string) error {
	result, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_dispatches
		 SET status = $1,
		     completed_at = CASE WHEN $1 IN ('COMPLETED', 'FAILED') THEN NOW() ELSE completed_at END
		 WHERE id = $2 AND tenant_id IS NULL`,
		status,
		dispatchID,
	)
	if err != nil {
		return fmt.Errorf("error updating LA dispatch status: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}
	return nil
}

func (s *PostgresStore) MarkLADispatchEnqueued(ctx context.Context, dispatchID string) error {
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_dispatches
		 SET status = 'QUEUED'
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status = 'ENQUEUE_PENDING'`,
		dispatchID,
	)
	if err != nil {
		return fmt.Errorf("error marking LA dispatch enqueued: %w", err)
	}
	return nil
}

func (s *PostgresStore) NewLATokenPager(
	ctx context.Context,
	dispatchID string,
) (LiveActivityTokenPager, error) {
	var action string
	scope := liveActivityFanoutScope{}
	err := s.db.QueryRowContext(
		ctx,
		`SELECT lad.action,
		        laj.id,
		        laj.activity_id,
		        COALESCE(laj.user_id, ''),
		        COALESCE(laj.topic_id, '')
		 FROM live_activity_dispatches lad
		 JOIN live_activity_jobs laj ON laj.id = lad.live_activity_job_id
		 WHERE lad.id = $1 AND lad.tenant_id IS NULL`,
		dispatchID,
	).Scan(&action, &scope.jobID, &scope.activityID, &scope.userID, &scope.topicID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, Errors.NotFound
		}
		return nil, fmt.Errorf("error loading LA dispatch fanout scope: %w", err)
	}

	scope.action = model.LiveActivityAction(action)
	return &postgresLATokenPager{store: s, scope: scope}, nil
}

type postgresLATokenPager struct {
	store *PostgresStore
	scope liveActivityFanoutScope
}

func (p *postgresLATokenPager) Next(
	ctx context.Context,
	cursor string,
	batchSize int,
) (*LiveActivityTokenBatch, error) {
	var rows *sql.Rows
	var err error

	switch {
	case p.scope.action != model.LiveActivityActionStart && p.scope.userID != "":
		rows, err = p.store.db.QueryContext(ctx, laTokenBatchByActivityAndUserQuery, p.scope.activityID, p.scope.userID, cursor, batchSize+1, p.scope.jobID)
	case p.scope.action != model.LiveActivityActionStart:
		rows, err = p.store.db.QueryContext(ctx, laTokenBatchByActivityAndTopicQuery, p.scope.activityID, p.scope.topicID, cursor, batchSize+1, p.scope.jobID)
	case p.scope.userID != "":
		rows, err = p.store.db.QueryContext(ctx, laTokenBatchByUserQuery, p.scope.userID, cursor, model.LiveActivityTokenTypeStart, batchSize+1)
	default:
		rows, err = p.store.db.QueryContext(ctx, laTokenBatchByTopicQuery, p.scope.topicID, cursor, model.LiveActivityTokenTypeStart, batchSize+1)
	}

	if err != nil {
		return nil, fmt.Errorf("error getting LA token batch: %w", err)
	}
	defer rows.Close()

	var tokens []LiveActivityToken
	for rows.Next() {
		var token LiveActivityToken
		if err := scanLAToken(rows, &token); err != nil {
			return nil, fmt.Errorf("error scanning LA token: %w", err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating LA token batch: %w", err)
	}

	batch := &LiveActivityTokenBatch{Tokens: tokens}
	if len(tokens) > batchSize {
		batch.HasMore = true
		batch.Tokens = tokens[:batchSize]
		batch.NextCursor = tokens[batchSize-1].ID
	}
	return batch, nil
}

type laOutcomeDelta struct {
	success int
	failure int
}

func (s *PostgresStore) CompleteLADispatchEnqueue(ctx context.Context, dispatchID string, totalCount int) error {
	if totalCount == 0 {
		return s.completeEmptyLADispatch(ctx, dispatchID)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("error starting LA dispatch enqueue completion transaction: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE live_activity_dispatches
		 SET total_count = $1,
		     status = 'DISPATCHED'
		 WHERE id = $2 AND tenant_id IS NULL`,
		totalCount,
		dispatchID,
	); err != nil {
		return fmt.Errorf("error completing LA dispatch enqueue: %w", err)
	}

	if err := completeLADispatchIfReadyTx(ctx, tx, dispatchID); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("error committing LA dispatch enqueue completion: %w", err)
	}
	return nil
}

func (s *PostgresStore) FailLADispatchEnqueue(ctx context.Context, dispatchID string, totalCount int) error {
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE live_activity_dispatches
		 SET total_count = $2,
		     status = 'FAILED',
		     completed_at = NOW()
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status IN ('ENQUEUE_PENDING', 'QUEUED', 'IN_PROGRESS')`,
		dispatchID,
		totalCount,
	)
	if err != nil {
		return fmt.Errorf("error failing LA dispatch enqueue: %w", err)
	}
	return nil
}

func (s *PostgresStore) SupersedeLADispatchIfStale(ctx context.Context, dispatchID string, emittedCount int) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE live_activity_dispatches d
		SET status = 'SUPERSEDED', completed_at = NOW(), total_count = $2
		WHERE d.id = $1
			AND d.tenant_id IS NULL
			AND d.action = 'update'
			AND d.status IN ('QUEUED', 'IN_PROGRESS')
			AND EXISTS (
				SELECT 1 FROM live_activity_dispatches newer
				WHERE newer.live_activity_job_id = d.live_activity_job_id
					AND newer.action = 'update'
					AND newer.created_at > d.created_at
					AND newer.status IN ('QUEUED', 'IN_PROGRESS', 'DISPATCHED', 'COMPLETED')
			)`, dispatchID, emittedCount)

	if err != nil {
		return false, fmt.Errorf("error superseding LA dispatch: %v", err)
	}
	rowsAffected, _ := result.RowsAffected()
	return rowsAffected > 0, nil

}

func (s *PostgresStore) ApplyLAOutcomeBatch(ctx context.Context, outcomes []model.LASendOutcome) error {
	if len(outcomes) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("error starting LA outcome transaction: %w", err)
	}
	defer tx.Rollback()

	deltas, invalidTokenIDs, staleChannels := summarizeLAOutcomes(outcomes)
	if err := invalidateLATokensTx(ctx, tx, invalidTokenIDs); err != nil {
		return err
	}
	if err := deleteStaleLAChannelsTx(ctx, tx, staleChannels); err != nil {
		return err
	}

	if err := associateSuccessfulFCMStartsTx(ctx, tx, outcomes, time.Now().UTC()); err != nil {
		return err
	}

	if err := applyLAOutcomeDeltasTx(ctx, tx, deltas); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("error committing LA outcome transaction: %w", err)
	}
	return nil
}

func (s *PostgresStore) completeEmptyLADispatch(ctx context.Context, dispatchID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("error starting empty LA dispatch completion transaction: %w", err)
	}
	defer tx.Rollback()

	var activityID string
	if err := tx.QueryRowContext(ctx, `SELECT j.activity_id
		FROM live_activity_dispatches d
		JOIN live_activity_jobs j ON j.id = d.live_activity_job_id
		WHERE d.id = $1 AND d.tenant_id IS NULL`, dispatchID).Scan(&activityID); err != nil {
		return fmt.Errorf("error resolving empty LA dispatch activity: %w", err)
	}
	// Provisioning must finish before deciding whether a manual channel keeps
	// this activity alive. Hold the shared activity lock through the transition.
	if err := lockLAActivity(ctx, tx, activityID); err != nil {
		return fmt.Errorf("error locking empty LA dispatch activity: %w", err)
	}

	var action string
	var jobID string
	var dispatchStatus string
	err = tx.QueryRowContext(
		ctx,
		// Channel subscribers may have started activities locally without ever
		// registering a remote-start token. Their logical job must stay active.
		`UPDATE live_activity_dispatches d
		 SET total_count = 0,
		     status = CASE WHEN d.action = 'start' AND NOT EXISTS (
		         SELECT 1 FROM live_activity_jobs j
		         JOIN live_activity_channels c ON c.tenant_id IS NULL AND c.activity_id = j.activity_id AND c.topic_id = j.topic_id
		         WHERE j.id = d.live_activity_job_id
		     ) THEN 'FAILED' ELSE 'COMPLETED' END,
		     completed_at = NOW()
		 WHERE d.id = $1 AND d.tenant_id IS NULL
		 RETURNING d.action, d.live_activity_job_id, d.status`,
		dispatchID,
	).Scan(&action, &jobID, &dispatchStatus)
	if err != nil {
		return fmt.Errorf("error completing empty LA dispatch: %w", err)
	}

	if (action == string(model.LiveActivityActionStart) && dispatchStatus == "FAILED") || action == string(model.LiveActivityActionEnd) {
		status := model.LiveActivityJobStatusClosed
		if action == string(model.LiveActivityActionStart) {
			status = model.LiveActivityJobStatusFailed
		}
		if _, err := tx.ExecContext(ctx, `UPDATE live_activity_jobs
			SET status = $1, closed_at = COALESCE(closed_at, NOW()), updated_at = NOW()
			WHERE id = $2 AND tenant_id IS NULL AND status = 'ACTIVE' AND closed_at IS NULL`, status, jobID); err != nil {
			return fmt.Errorf("error terminating empty LA job: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("error committing empty LA dispatch completion: %w", err)
	}
	return nil
}

type laChannelMapping struct {
	activityID string
	channelID  string
}

type laTokenActivity struct {
	activityID string
	tokenID    string
}

func summarizeLAOutcomes(outcomes []model.LASendOutcome) (
	map[string]laOutcomeDelta,
	map[string]struct{},
	map[laChannelMapping]struct{},
) {
	deltas := make(map[string]laOutcomeDelta)
	invalidTokenIDs := make(map[string]struct{})
	staleChannels := make(map[laChannelMapping]struct{})

	for _, outcome := range outcomes {
		dispatchID := outcome.Receipt.JobID
		delta := deltas[dispatchID]
		switch outcome.Receipt.Status {
		case model.DeliveryStatusSuccess:
			delta.success++
		case model.DeliveryStatusFailed:
			delta.failure++
			if outcome.Task.ChannelID == "" && isLAInvalidToken(outcome.Receipt.StatusReason) {
				invalidTokenIDs[outcome.Receipt.TokenID] = struct{}{}
			}
			if outcome.Task.ChannelID != "" &&
				outcome.ProviderReason == "ChannelNotRegistered" &&
				outcome.Task.LAJob != nil &&
				outcome.Task.LAJob.ActivityID != "" {
				staleChannels[laChannelMapping{
					activityID: outcome.Task.LAJob.ActivityID,
					channelID:  outcome.Task.ChannelID,
				}] = struct{}{}
			}
		}
		deltas[dispatchID] = delta
	}

	return deltas, invalidTokenIDs, staleChannels
}

func invalidateLATokensTx(ctx context.Context, tx *sql.Tx, invalidTokenIDs map[string]struct{}) error {
	if len(invalidTokenIDs) == 0 {
		return nil
	}

	tokenIDs := make([]string, 0, len(invalidTokenIDs))
	for tokenID := range invalidTokenIDs {
		tokenIDs = append(tokenIDs, tokenID)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE live_activity_tokens
		 SET invalidated_at = NOW()
		 WHERE id = ANY($1)
		   AND tenant_id IS NULL
		   AND invalidated_at IS NULL`,
		pq.Array(tokenIDs),
	); err != nil {
		return fmt.Errorf("error invalidating LA tokens: %w", err)
	}
	return nil
}

func associateSuccessfulFCMStartsTx(
	ctx context.Context,
	tx *sql.Tx,
	outcomes []model.LASendOutcome,
	lastSeenAt time.Time,
) error {
	associations := make(map[laTokenActivity]struct{})
	for _, outcome := range outcomes {
		if outcome.Receipt.Status != model.DeliveryStatusSuccess ||
			outcome.Task.ChannelID != "" ||
			outcome.Task.LAJob == nil ||
			outcome.Task.LAJob.Action != model.LiveActivityActionStart ||
			outcome.Task.LAJob.ActivityID == "" ||
			outcome.Task.Target.Platform != model.FCM ||
			outcome.Receipt.TokenID == "" {
			continue
		}
		associations[laTokenActivity{
			activityID: outcome.Task.LAJob.ActivityID,
			tokenID:    outcome.Receipt.TokenID,
		}] = struct{}{}
	}
	if len(associations) == 0 {
		return nil
	}

	activityIDs := make([]string, 0, len(associations))
	tokenIDs := make([]string, 0, len(associations))
	for association := range associations {
		activityIDs = append(activityIDs, association.activityID)
		tokenIDs = append(tokenIDs, association.tokenID)
	}

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO live_activity_token_activities(activity_id, token_id, created_at, last_seen_at)
		 SELECT a.activity_id, a.token_id, $3, $3
		 FROM unnest($1::text[], $2::text[]) AS a(activity_id, token_id)
		 WHERE NOT EXISTS (
		     SELECT 1 FROM live_activity_tokens t WHERE t.id = a.token_id AND t.tenant_id IS NOT NULL
		 )
		 ON CONFLICT (activity_id, token_id)
		 DO UPDATE SET last_seen_at = EXCLUDED.last_seen_at`,
		pq.Array(activityIDs),
		pq.Array(tokenIDs),
		lastSeenAt.UTC(),
	); err != nil {
		return fmt.Errorf("error associating LA tokens with activities: %w", err)
	}
	return nil
}

func deleteStaleLAChannelsTx(
	ctx context.Context,
	tx *sql.Tx,
	channels map[laChannelMapping]struct{},
) error {
	for channel := range channels {
		if _, err := tx.ExecContext(
			ctx,
			`DELETE FROM live_activity_channels
			 WHERE tenant_id IS NULL AND activity_id = $1
			   AND channel_id = $2`,
			channel.activityID,
			channel.channelID,
		); err != nil {
			return fmt.Errorf("error deleting stale live activity channel: %w", err)
		}
	}
	return nil
}

func applyLAOutcomeDeltasTx(ctx context.Context, tx *sql.Tx, deltas map[string]laOutcomeDelta) error {
	if len(deltas) == 0 {
		return nil
	}

	dispatchIDs := make([]string, 0, len(deltas))
	successDeltas := make([]int, 0, len(deltas))
	failureDeltas := make([]int, 0, len(deltas))
	for dispatchID, delta := range deltas {
		dispatchIDs = append(dispatchIDs, dispatchID)
		successDeltas = append(successDeltas, delta.success)
		failureDeltas = append(failureDeltas, delta.failure)
	}

	if _, err := tx.ExecContext(
		ctx,
		`WITH deltas(dispatch_id, success_delta, failure_delta) AS (
			SELECT *
			FROM unnest($1::text[], $2::integer[], $3::integer[])
		 ),
		 updated AS (
			UPDATE live_activity_dispatches d
			SET success_count = d.success_count + deltas.success_delta,
			    failure_count = d.failure_count + deltas.failure_delta,
			    status = CASE
				WHEN d.status = 'DISPATCHED'
				 AND d.success_count + deltas.success_delta
				     + d.failure_count + deltas.failure_delta >= d.total_count
				THEN 'COMPLETED'
				ELSE d.status
			    END,
			    completed_at = CASE
				WHEN d.status = 'DISPATCHED'
				 AND d.success_count + deltas.success_delta
				     + d.failure_count + deltas.failure_delta >= d.total_count
				THEN NOW()
				ELSE d.completed_at
			    END
			FROM deltas
			WHERE d.id = deltas.dispatch_id AND d.tenant_id IS NULL
			RETURNING d.action, d.live_activity_job_id, d.status
		 )
		 UPDATE live_activity_jobs j
		 SET status = 'CLOSED',
		     closed_at = COALESCE(j.closed_at, NOW()),
		     updated_at = NOW()
		 FROM updated
		 WHERE updated.action = 'end'
		   AND updated.status = 'COMPLETED'
		   AND j.id = updated.live_activity_job_id
		   AND j.status = 'ACTIVE'
		   AND j.closed_at IS NULL`,
		pq.Array(dispatchIDs),
		pq.Array(successDeltas),
		pq.Array(failureDeltas),
	); err != nil {
		return fmt.Errorf("error applying LA dispatch outcome deltas: %w", err)
	}
	return nil
}

func completeLADispatchIfReadyTx(ctx context.Context, tx *sql.Tx, dispatchID string) error {
	var action string
	var jobID string
	err := tx.QueryRowContext(
		ctx,
		`UPDATE live_activity_dispatches
		 SET status = 'COMPLETED',
		     completed_at = NOW()
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status = 'DISPATCHED'
		   AND success_count + failure_count >= total_count
		 RETURNING action, live_activity_job_id`,
		dispatchID,
	).Scan(&action, &jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("error completing LA dispatch: %w", err)
	}

	if action == string(model.LiveActivityActionEnd) {
		return closeLAJobAfterEndDispatchTx(ctx, tx, jobID)
	}
	return nil
}

func closeLAJobAfterEndDispatchTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE live_activity_jobs
		 SET status = 'CLOSED',
		     closed_at = COALESCE(closed_at, NOW()),
		     updated_at = NOW()
		 WHERE id = $1
		   AND tenant_id IS NULL
		   AND status = 'ACTIVE'
		   AND closed_at IS NULL`,
		jobID,
	); err != nil {
		return fmt.Errorf("error closing LA job after end dispatch: %w", err)
	}
	return nil
}

func (s *PostgresStore) InvalidateExpiredLAUpdateTokens(ctx context.Context, limit int) (int, error) {
	result, err := s.db.ExecContext(
		ctx,
		`WITH candidates AS (
			SELECT id
			FROM live_activity_tokens
			WHERE tenant_id IS NULL
			  AND platform = 'apns'
			  AND token_type = 'update'
			  AND invalidated_at IS NULL
			  AND expires_at IS NOT NULL
			  AND expires_at <= NOW()
			ORDER BY expires_at
			LIMIT $1
		)
		UPDATE live_activity_tokens lat
		SET invalidated_at = NOW()
		FROM candidates
		WHERE lat.id = candidates.id`,
		limit,
	)
	if err != nil {
		return 0, fmt.Errorf("error invalidating expired LA update tokens: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	return int(rowsAffected), nil
}

// Keep pending-start eligibility and token selection in one statement snapshot;
// a separate pending-state read can admit tokens registered after start completion.
const laTokenBatchByActivityAndUserQuery = `
WITH pending_start AS MATERIALIZED (
         SELECT EXISTS (
               SELECT 1 FROM live_activity_dispatches
               WHERE live_activity_job_id = $5 AND action = 'start'
                 AND status IN ('ENQUEUE_PENDING', 'QUEUED', 'IN_PROGRESS', 'DISPATCHED')
         ) AS pending
       )
       (
       SELECT lat.id, lat.user_id, lat.platform, lat.token_type, lat.token, lat.supports_broadcast_channels,
              lat.created_at, lat.last_seen_at, lat.expires_at, lat.invalidated_at
       FROM live_activity_tokens lat
       WHERE lat.user_id = $2
         AND lat.id > $3
         AND lat.invalidated_at IS NULL
         AND (lat.expires_at IS NULL OR lat.expires_at > NOW())
         AND lat.token_type = 'update'
         AND (SELECT pending FROM pending_start)
       ORDER BY lat.id
       LIMIT $4
       ) UNION ALL (
       SELECT lat.id, lat.user_id, lat.platform, lat.token_type, lat.token, lat.supports_broadcast_channels,
              lat.created_at, lat.last_seen_at, lat.expires_at, lat.invalidated_at
       FROM live_activity_token_activities lata
       JOIN live_activity_tokens lat ON lat.id = lata.token_id
       WHERE lata.activity_id = $1
         AND lat.user_id = $2
         AND lata.token_id > $3
         AND lat.invalidated_at IS NULL
         AND (lat.expires_at IS NULL OR lat.expires_at > NOW())
         AND lat.token_type = 'update'
         AND NOT (SELECT pending FROM pending_start)
       ORDER BY lata.token_id
       LIMIT $4
       )
       ORDER BY id
       LIMIT $4`

const laTokenBatchByActivityAndTopicQuery = `
WITH pending_start AS MATERIALIZED (
         SELECT EXISTS (
               SELECT 1 FROM live_activity_dispatches
               WHERE live_activity_job_id = $5 AND action = 'start'
                 AND status IN ('ENQUEUE_PENDING', 'QUEUED', 'IN_PROGRESS', 'DISPATCHED')
         ) AS pending
       )
       (
       SELECT lat.id, lat.user_id, lat.platform, lat.token_type, lat.token, lat.supports_broadcast_channels,
              lat.created_at, lat.last_seen_at, lat.expires_at, lat.invalidated_at
       FROM live_activity_tokens lat
       JOIN user_topic_subscriptions sub
         ON sub.user_id = lat.user_id AND sub.legacy_la_topic_id = $2
       WHERE lat.id > $3
         AND lat.invalidated_at IS NULL
         AND (lat.expires_at IS NULL OR lat.expires_at > NOW())
         AND lat.token_type = 'update'
         AND (SELECT pending FROM pending_start)
       ORDER BY lat.id
       LIMIT $4
       ) UNION ALL (
       SELECT lat.id, lat.user_id, lat.platform, lat.token_type, lat.token, lat.supports_broadcast_channels,
              lat.created_at, lat.last_seen_at, lat.expires_at, lat.invalidated_at
       FROM live_activity_token_activities lata
       JOIN live_activity_tokens lat ON lat.id = lata.token_id
       JOIN user_topic_subscriptions sub
         ON sub.user_id = lat.user_id AND sub.legacy_la_topic_id = $2
       WHERE lata.activity_id = $1
         AND lata.token_id > $3
         AND lat.invalidated_at IS NULL
         AND (lat.expires_at IS NULL OR lat.expires_at > NOW())
         AND lat.token_type = 'update'
         AND NOT (SELECT pending FROM pending_start)
       ORDER BY lata.token_id
       LIMIT $4
       )
       ORDER BY id
       LIMIT $4`

const laTokenBatchByUserQuery = `
       SELECT lat.id, lat.user_id, lat.platform, lat.token_type, lat.token, lat.supports_broadcast_channels,
              lat.created_at, lat.last_seen_at, lat.expires_at, lat.invalidated_at
       FROM live_activity_tokens lat
       WHERE lat.user_id = $1
         AND lat.id > $2
         AND lat.invalidated_at IS NULL
         AND (lat.expires_at IS NULL OR lat.expires_at > NOW())
         AND (
               (lat.platform = 'apns' AND lat.token_type = $3)
               OR (lat.platform = 'fcm' AND lat.token_type = 'update')
         )
       ORDER BY lat.id
       LIMIT $4`

const laTokenBatchByTopicQuery = `
       SELECT lat.id, lat.user_id, lat.platform, lat.token_type, lat.token, lat.supports_broadcast_channels,
              lat.created_at, lat.last_seen_at, lat.expires_at, lat.invalidated_at
       FROM live_activity_tokens lat
       JOIN user_topic_subscriptions sub
         ON sub.user_id = lat.user_id
         AND sub.legacy_la_topic_id = $1
       WHERE lat.id > $2
         AND lat.invalidated_at IS NULL
         AND (lat.expires_at IS NULL OR lat.expires_at > NOW())
         AND (
               (lat.platform = 'apns' AND lat.token_type = $3)
               OR (lat.platform = 'fcm' AND lat.token_type = 'update')
         )
       ORDER BY lat.id
       LIMIT $4`
