package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

const lockMembershipParents = `
		SELECT 1
		FROM users u JOIN topics t ON t.tenant_id = u.tenant_id AND t.id = $3
		WHERE u.tenant_id = $1 AND u.uid = $2 AND u.deleted_at IS NULL
		FOR NO KEY UPDATE OF u FOR KEY SHARE OF t
`

const subscribeMembership = `
	WITH parent AS MATERIALIZED (` + lockMembershipParents + `), subscribed AS (
		INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, la_subscribed_at, normal_membership_id, la_membership_id)
		SELECT $1, $2, $3, CASE WHEN $4 THEN statement_timestamp() END, CASE WHEN $5 THEN statement_timestamp() END,
		        CASE WHEN $4 THEN gen_random_uuid() END, CASE WHEN $5 THEN gen_random_uuid() END
		FROM parent WHERE true
		ON CONFLICT (tenant_id, user_uid, topic_id) DO UPDATE
		SET normal_subscribed_at = COALESCE(user_topic_subscriptions.normal_subscribed_at, EXCLUDED.normal_subscribed_at),
		    la_subscribed_at = COALESCE(user_topic_subscriptions.la_subscribed_at, EXCLUDED.la_subscribed_at),
		    normal_membership_id = COALESCE(user_topic_subscriptions.normal_membership_id, EXCLUDED.normal_membership_id),
		    la_membership_id = COALESCE(user_topic_subscriptions.la_membership_id, EXCLUDED.la_membership_id)
		WHERE (user_topic_subscriptions.normal_subscribed_at IS NULL AND $4)
		   OR (user_topic_subscriptions.la_subscribed_at IS NULL AND $5)
	)
	SELECT 1 FROM parent`

func (s *PostgresStore) SetTenantTopicMembership(ctx context.Context, tenantID, uid uuid.UUID, topicID, lane string, subscribed bool) error {
	normal := lane == TopicMembershipLaneAll || lane == TopicMembershipLaneNormal
	liveActivity := lane == TopicMembershipLaneAll || lane == TopicMembershipLaneLiveActivity
	if !normal && !liveActivity {
		return ErrInvalidTenantResource
	}
	if !validTenantResourceText(topicID, 128) || topicID == "." || topicID == ".." {
		return Errors.NotFound
	}

	var parent int
	if subscribed {
		stmt, err := s.subscribe.prepare(ctx, s.db, subscribeMembership)
		if err != nil {
			return fmt.Errorf("prepare topic subscription: %w", err)
		}
		err = stmt.QueryRowContext(ctx, tenantID, uid, topicID, normal, liveActivity).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			return Errors.NotFound
		}
		if err != nil {
			return fmt.Errorf("subscribe to topic: %w", err)
		}
		return nil
	}

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin tenant topic membership change: %w", err)
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, lockMembershipParents, tenantID, uid, topicID).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return Errors.NotFound
	}
	if err != nil {
		return fmt.Errorf("lock tenant topic membership parents: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		WITH removed AS (
			DELETE FROM user_topic_subscriptions
			WHERE tenant_id = $1 AND user_uid = $2 AND topic_id = $3
			  AND (($4 AND $5) OR ($4 AND la_subscribed_at IS NULL) OR ($5 AND normal_subscribed_at IS NULL))
		)
		UPDATE user_topic_subscriptions
		SET normal_subscribed_at = CASE WHEN $4 THEN NULL ELSE normal_subscribed_at END,
		    la_subscribed_at = CASE WHEN $5 THEN NULL ELSE la_subscribed_at END,
		    normal_membership_id = CASE WHEN $4 THEN NULL ELSE normal_membership_id END,
		    la_membership_id = CASE WHEN $5 THEN NULL ELSE la_membership_id END
		WHERE tenant_id = $1 AND user_uid = $2 AND topic_id = $3 AND NOT ($4 AND $5)
		  AND normal_subscribed_at IS NOT NULL AND la_subscribed_at IS NOT NULL
	`, tenantID, uid, topicID, normal, liveActivity)
	if err != nil {
		return fmt.Errorf("change tenant topic membership: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tenant topic membership change: %w", err)
	}
	return nil
}

func (s *PostgresStore) ListTenantTopicMemberships(ctx context.Context, tenantID, uid uuid.UUID, query TopicListQuery) ([]TenantTopicMembership, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.topic_id, s.normal_subscribed_at, s.la_subscribed_at
		FROM users u
		LEFT JOIN LATERAL (
			SELECT topic_id, normal_subscribed_at, la_subscribed_at
			FROM user_topic_subscriptions
			WHERE tenant_id = u.tenant_id AND user_uid = u.uid AND ($3::text IS NULL OR topic_id > $3)
			ORDER BY topic_id
			LIMIT NULLIF($4::int, 0)
		) s ON true
		WHERE u.tenant_id = $1 AND u.uid = $2 AND u.deleted_at IS NULL
		ORDER BY s.topic_id
	`, tenantID, uid, query.AfterID, query.Limit)
	if err != nil {
		return nil, fmt.Errorf("list tenant topic memberships: %w", err)
	}
	defer rows.Close()

	memberships := []TenantTopicMembership{}
	foundUser := false
	for rows.Next() {
		foundUser = true
		var topicID sql.NullString
		var membership TenantTopicMembership
		if err := rows.Scan(&topicID, &membership.NormalSubscribedAt, &membership.LiveActivitySubscribedAt); err != nil {
			return nil, fmt.Errorf("scan tenant topic membership: %w", err)
		}
		if topicID.Valid {
			membership.TopicID = topicID.String
			memberships = append(memberships, membership)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !foundUser {
		return nil, Errors.NotFound
	}
	return memberships, nil
}
