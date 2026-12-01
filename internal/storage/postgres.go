package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	pq "github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

type PostgresStore struct {
	db *sql.DB
}

var _ Store = (*PostgresStore)(nil)

func OpenPostgresStore(databaseURL string, upgrade bool) (*PostgresStore, error) {
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(100)
	db.SetMaxIdleConns(50)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(2 * time.Minute)
	if err := prepareSchema(db, upgrade); err != nil {
		db.Close()
		return nil, fmt.Errorf("prepare database: %w", err)
	}
	return &PostgresStore{db: db}, nil
}

func prepareSchema(db *sql.DB, upgrade bool) error {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	const migrationLock = "hashtextextended(current_schema() || ':pushboy-schema', 0)"
	if _, err := conn.ExecContext(context.Background(), "SELECT pg_advisory_lock("+migrationLock+")"); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock("+migrationLock+")")
	driver, err := postgres.WithConnection(context.Background(), conn, &postgres.Config{})
	if err != nil {
		return err
	}
	files, err := iofs.New(os.DirFS("db/migrations"), "postgres")
	if err != nil {
		return err
	}
	defer files.Close()
	m, err := migrate.NewWithInstance("iofs", files, "postgres", driver)
	if err != nil {
		return err
	}
	version, dirty, err := m.Version()
	if err != nil && !errors.Is(err, migrate.ErrNilVersion) {
		return err
	}
	if dirty {
		return fmt.Errorf("schema %d has an incomplete migration", version)
	}
	if errors.Is(err, migrate.ErrNilVersion) {
		var existing bool
		err := conn.QueryRowContext(context.Background(), `
			SELECT EXISTS (SELECT 1 FROM pg_class
				WHERE relnamespace = current_schema()::regnamespace AND relkind IN ('r','p')
				  AND relname IN ('users', 'topics', 'tokens', 'publish_jobs', 'tenants', 'live_activity_channels'))`).Scan(&existing)
		if err != nil {
			return err
		}
		if existing {
			return errors.New("Pushboy tables exist without a migration version; restore the recorded version before upgrading")
		}
	}
	if err == nil {
		file, _, err := files.ReadUp(version)
		if err != nil {
			return fmt.Errorf("schema %d is unknown to this binary: %w", version, err)
		}
		file.Close()
		_, err = files.Next(version)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !upgrade {
			return fmt.Errorf("schema %d requires an offline upgrade; stop old processes and run pushboy migrate", version)
		}
	}
	err = m.Up()
	if errors.Is(err, migrate.ErrNoChange) {
		return nil
	}
	return err
}

func scanPublishJob(scanner interface{ Scan(dest ...any) error }) (*PublishJob, error) {
	var job PublishJob
	var payloadJSON []byte
	var status string
	var completedAt sql.NullTime
	var scheduledAt sql.NullTime
	var tenantID uuid.NullUUID

	err := scanner.Scan(
		&job.ID,
		&job.TopicID,
		&job.UserID,
		&payloadJSON,
		&status,
		&job.TotalCount,
		&job.SuccessCount,
		&job.FailureCount,
		&job.CreatedAt,
		&completedAt,
		&scheduledAt,
		&tenantID,
		&job.SkippedCount,
		&job.UnknownCount,
	)
	if err != nil {
		return nil, err
	}

	job.TenantID = tenantID.UUID
	job.Status = model.NotificationJobStatus(status)
	job.CreatedAt = job.CreatedAt.UTC()
	job.CompletedAt = nullTimePtr(completedAt)
	job.ScheduledAt = nullTimePtr(scheduledAt)

	if len(payloadJSON) > 0 {
		var payload model.NotificationPayload
		if err := json.Unmarshal(payloadJSON, &payload); err != nil {
			return nil, fmt.Errorf("error deserializing payload: %w", err)
		}
		job.Payload = &payload
	}

	return &job, nil
}

// User operations

func (s *PostgresStore) CreateUser(ctx context.Context, user *User) (*User, error) {
	createdAt := time.Now().UTC()
	user.CreatedAt = createdAt

	query := `INSERT INTO users(id, created_at) VALUES($1, $2)`
	_, err := s.db.ExecContext(ctx, query, user.ID, createdAt)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return nil, Errors.AlreadyExists
		}
		return nil, fmt.Errorf("error creating user: %w", err)
	}

	return user, nil
}

func (s *PostgresStore) GetUser(ctx context.Context, userID string) (*User, error) {
	query := `SELECT id, created_at FROM users WHERE tenant_id IS NULL AND id = $1`
	row := s.db.QueryRowContext(ctx, query, userID)

	var user User
	err := row.Scan(&user.ID, &user.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("error getting user: %w", err)
	}

	user.CreatedAt = user.CreatedAt.UTC()
	return &user, nil
}

func (s *PostgresStore) ListUsers(ctx context.Context, query PageQuery) ([]User, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT id, created_at
		FROM users
		WHERE tenant_id IS NULL AND ($1::timestamptz IS NULL
			OR (created_at, id) < ($1::timestamptz, $2))
		ORDER BY created_at DESC, id DESC
		LIMIT $3`,
		cursorTimeArg(query.Cursor.SortValue),
		query.Cursor.ID,
		query.Limit,
	)
	if err != nil {
		return nil, fmt.Errorf("error listing users: %w", err)
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var user User
		if err := rows.Scan(&user.ID, &user.CreatedAt); err != nil {
			return nil, fmt.Errorf("error scanning user: %w", err)
		}
		user.CreatedAt = user.CreatedAt.UTC()
		users = append(users, user)
	}

	return users, rows.Err()
}

func (s *PostgresStore) DeleteUser(ctx context.Context, userID string) error {
	query := `DELETE FROM users WHERE tenant_id IS NULL AND id = $1`
	result, err := s.db.ExecContext(ctx, query, userID)
	if err != nil {
		return fmt.Errorf("error deleting user: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}

	return nil
}

// Token operations

func (s *PostgresStore) CreateToken(ctx context.Context, token *Token) (*Token, error) {
	createdAt := time.Now().UTC()
	token.CreatedAt = createdAt

	query := `INSERT INTO tokens(id, user_id, platform, token, created_at) VALUES($1, $2, $3, $4, $5)`
	_, err := s.db.ExecContext(ctx, query, token.ID, token.UserID, token.Platform, token.Token, createdAt)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return nil, Errors.AlreadyExists
		}
		return nil, fmt.Errorf("error creating token: %w", err)
	}

	return token, nil
}

func (s *PostgresStore) GetTokensByUserID(ctx context.Context, userID string) ([]Token, error) {
	query := `SELECT id, user_id, platform, token, created_at FROM tokens WHERE tenant_id IS NULL AND user_id = $1 AND is_deleted = FALSE`
	rows, err := s.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("error getting tokens: %w", err)
	}
	defer rows.Close()

	var tokens []Token
	for rows.Next() {
		var token Token
		if err := rows.Scan(&token.ID, &token.UserID, &token.Platform, &token.Token, &token.CreatedAt); err != nil {
			return nil, fmt.Errorf("error scanning token: %w", err)
		}
		token.CreatedAt = token.CreatedAt.UTC()
		tokens = append(tokens, token)
	}

	return tokens, rows.Err()
}

func (s *PostgresStore) GetTokenBatchForTopic(ctx context.Context, topicID string, cursor string, batchSize int) (*TokenBatch, error) {
	query := `
		SELECT t.id, t.token, t.platform
		FROM user_topic_subscriptions uts
		JOIN tokens t ON t.user_id = uts.user_id
		WHERE uts.topic_id = $1
			AND uts.tenant_id IS NULL
			AND uts.normal_subscribed_at IS NOT NULL
			AND t.tenant_id IS NULL
			AND t.is_deleted = FALSE
			AND t.id > $2
		ORDER BY t.id
		LIMIT $3`
	rows, err := s.db.QueryContext(ctx, query, topicID, cursor, batchSize+1)
	if err != nil {
		return nil, fmt.Errorf("error getting token batch for topic: %w", err)
	}
	defer rows.Close()

	var tokens []Token
	for rows.Next() {
		var token Token
		if err := rows.Scan(&token.ID, &token.Token, &token.Platform); err != nil {
			return nil, fmt.Errorf("error scanning token: %w", err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error getting token batch for topic: %w", err)
	}

	batch := &TokenBatch{
		Tokens:  tokens,
		HasMore: false,
	}

	if len(tokens) > batchSize {
		batch.HasMore = true
		batch.Tokens = tokens[:batchSize]
		batch.NextCursor = tokens[batchSize-1].ID
	}
	return batch, nil
}

func (s *PostgresStore) GetTokenBatchForUser(ctx context.Context, userID string, cursor string, batchSize int) (*TokenBatch, error) {
	query := `SELECT id, token, platform FROM tokens WHERE tenant_id IS NULL AND user_id = $1 AND is_deleted = FALSE AND id > $2 ORDER BY id LIMIT $3`
	rows, err := s.db.QueryContext(ctx, query, userID, cursor, batchSize+1)
	if err != nil {
		return nil, fmt.Errorf("error getting token batch for topic: %w", err)
	}
	defer rows.Close()

	var tokens []Token
	for rows.Next() {
		var token Token
		if err := rows.Scan(&token.ID, &token.Token, &token.Platform); err != nil {
			return nil, fmt.Errorf("error scanning token: %w", err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error getting token batch for topic: %w", err)
	}

	batch := &TokenBatch{
		Tokens:  tokens,
		HasMore: false,
	}

	if len(tokens) > batchSize {
		batch.HasMore = true
		batch.Tokens = tokens[:batchSize]
		batch.NextCursor = tokens[batchSize-1].ID
	}
	return batch, nil
}

func (s *PostgresStore) GetTokenCountForTopic(ctx context.Context, topicID string) (int, error) {
	var count int
	query := `
		SELECT COUNT(*)
		FROM tokens t
		WHERE t.tenant_id IS NULL AND t.user_id IN (
			SELECT user_id FROM user_topic_subscriptions
			WHERE topic_id = $1 AND tenant_id IS NULL AND normal_subscribed_at IS NOT NULL
		)
		AND t.is_deleted = FALSE`
	if err := s.db.QueryRowContext(ctx, query, topicID).Scan(&count); err != nil {
		return 0, fmt.Errorf("error counting topic tokens: %w", err)
	}
	return count, nil
}

func (s *PostgresStore) GetTokenCountForUser(ctx context.Context, userID string) (int, error) {
	var count int
	query := `SELECT COUNT(*) FROM tokens WHERE tenant_id IS NULL AND user_id = $1 AND is_deleted = FALSE`
	if err := s.db.QueryRowContext(ctx, query, userID).Scan(&count); err != nil {
		return 0, fmt.Errorf("error counting user tokens: %w", err)
	}
	return count, nil
}

func (s *PostgresStore) DeleteToken(ctx context.Context, tokenID string) error {
	query := `DELETE FROM tokens WHERE tenant_id IS NULL AND id = $1`
	result, err := s.db.ExecContext(ctx, query, tokenID)
	if err != nil {
		return fmt.Errorf("error deleting token: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}

	return nil
}

func (s *PostgresStore) SoftDeleteToken(ctx context.Context, tokenID string) error {
	query := `UPDATE tokens SET is_deleted = TRUE WHERE tenant_id IS NULL AND id = $1 AND is_deleted = FALSE`
	result, err := s.db.ExecContext(ctx, query, tokenID)
	if err != nil {
		return fmt.Errorf("error soft deleting token: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}

	return nil
}

func (s *PostgresStore) BulkSoftDeleteToken(ctx context.Context, tokenIDs []string) error {
	if len(tokenIDs) == 0 {
		return nil
	}

	query := `UPDATE tokens SET is_deleted = TRUE WHERE tenant_id IS NULL AND id = ANY($1) AND is_deleted = FALSE`
	result, err := s.db.ExecContext(ctx, query, pq.Array(tokenIDs))
	if err != nil {
		return fmt.Errorf("error bulk soft deleting tokens: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}

	return nil
}

// Topic operations

func (s *PostgresStore) CreateTopic(ctx context.Context, topic *Topic) error {
	topic.ID = strings.TrimSpace(topic.ID)
	topic.Name = strings.TrimSpace(topic.Name)
	if topic.ID == "" || topic.Name == "" {
		return fmt.Errorf("topic id and name are required")
	}

	query := `INSERT INTO topics(id, name) VALUES($1, $2)`
	_, err := s.db.ExecContext(ctx, query, topic.ID, topic.Name)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return Errors.AlreadyExists
		}
		return fmt.Errorf("error creating topic: %w", err)
	}

	return nil
}

func (s *PostgresStore) ListTopics(ctx context.Context) ([]Topic, error) {
	query := `SELECT id, name FROM topics WHERE tenant_id IS NULL`
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("error listing topics: %w", err)
	}
	defer rows.Close()

	var topics []Topic
	for rows.Next() {
		var topic Topic
		if err := rows.Scan(&topic.ID, &topic.Name); err != nil {
			return nil, fmt.Errorf("error scanning topic: %w", err)
		}
		topics = append(topics, topic)
	}

	return topics, rows.Err()
}

func (s *PostgresStore) GetTopicByID(ctx context.Context, topicID string) (*Topic, error) {
	query := `SELECT id, name FROM topics WHERE tenant_id IS NULL AND id = $1`
	row := s.db.QueryRowContext(ctx, query, topicID)

	var topic Topic
	err := row.Scan(&topic.ID, &topic.Name)
	if err == sql.ErrNoRows {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("error getting topic: %w", err)
	}

	return &topic, nil
}

func (s *PostgresStore) DeleteTopic(ctx context.Context, topicID string) error {
	query := `DELETE FROM topics WHERE tenant_id IS NULL AND id = $1`
	result, err := s.db.ExecContext(ctx, query, topicID)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23503" {
			return Errors.Conflict
		}
		return fmt.Errorf("error deleting topic: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return Errors.NotFound
	}

	return nil
}

// User-Topic subscription operations

func (s *PostgresStore) SubscribeUserToTopic(ctx context.Context, sub *UserTopicSubscription) (*UserTopicSubscription, error) {
	sub.ID = fmt.Sprintf("sub:%s:%s", sub.UserID, sub.TopicID)
	createdAt := time.Now().UTC()
	sub.CreatedAt = createdAt

	query := `INSERT INTO user_topic_subscriptions(legacy_normal_subscription_id, user_id, topic_id, normal_subscribed_at)
		VALUES($1, $2, $3, $4)
		ON CONFLICT (user_id, topic_id) DO UPDATE SET
			legacy_normal_subscription_id = EXCLUDED.legacy_normal_subscription_id,
			normal_subscribed_at = EXCLUDED.normal_subscribed_at
		WHERE user_topic_subscriptions.normal_subscribed_at IS NULL`
	result, err := s.db.ExecContext(ctx, query, sub.ID, sub.UserID, sub.TopicID, createdAt)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") {
			return nil, Errors.AlreadyExists
		}
		return nil, fmt.Errorf("error subscribing user to topic: %w", err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return nil, Errors.AlreadyExists
	}

	return sub, nil
}

func (s *PostgresStore) UnsubscribeUserFromTopic(ctx context.Context, userID, topicID string) error {
	query := `WITH membership AS MATERIALIZED (
		SELECT la_subscribed_at FROM user_topic_subscriptions
		WHERE user_id = $1 AND topic_id = $2 AND tenant_id IS NULL AND normal_subscribed_at IS NOT NULL
		FOR UPDATE
	), updated AS (
		UPDATE user_topic_subscriptions SET legacy_normal_subscription_id = NULL, normal_subscribed_at = NULL
		WHERE user_id = $1 AND topic_id = $2 AND tenant_id IS NULL
			AND EXISTS (SELECT 1 FROM membership WHERE la_subscribed_at IS NOT NULL)
		RETURNING 1
	), deleted AS (
		DELETE FROM user_topic_subscriptions
		WHERE user_id = $1 AND topic_id = $2 AND tenant_id IS NULL
			AND EXISTS (SELECT 1 FROM membership WHERE la_subscribed_at IS NULL)
		RETURNING 1
	)
	SELECT EXISTS (SELECT 1 FROM updated UNION ALL SELECT 1 FROM deleted)`
	var changed bool
	err := s.db.QueryRowContext(ctx, query, userID, topicID).Scan(&changed)
	if err != nil {
		return fmt.Errorf("error unsubscribing user from topic: %w", err)
	}

	if !changed {
		return Errors.NotFound
	}

	return nil
}

func (s *PostgresStore) GetUserSubscriptions(ctx context.Context, userID string) ([]UserTopicSubscription, error) {
	query := `SELECT legacy_normal_subscription_id, user_id, topic_id, normal_subscribed_at
		FROM user_topic_subscriptions WHERE user_id = $1 AND tenant_id IS NULL AND normal_subscribed_at IS NOT NULL`
	rows, err := s.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("error getting user subscriptions: %w", err)
	}
	defer rows.Close()

	var subs []UserTopicSubscription
	for rows.Next() {
		var sub UserTopicSubscription
		if err := rows.Scan(&sub.ID, &sub.UserID, &sub.TopicID, &sub.CreatedAt); err != nil {
			return nil, fmt.Errorf("error scanning subscription: %w", err)
		}
		sub.CreatedAt = sub.CreatedAt.UTC()
		subs = append(subs, sub)
	}

	return subs, rows.Err()
}

func (s *PostgresStore) GetTopicSubscribers(ctx context.Context, topicID string) ([]User, error) {
	query := `SELECT u.id, u.created_at FROM users u
		INNER JOIN user_topic_subscriptions s ON u.id = s.user_id
		WHERE s.topic_id = $1 AND s.tenant_id IS NULL AND s.normal_subscribed_at IS NOT NULL`
	rows, err := s.db.QueryContext(ctx, query, topicID)
	if err != nil {
		return nil, fmt.Errorf("error getting topic subscribers: %w", err)
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var user User
		if err := rows.Scan(&user.ID, &user.CreatedAt); err != nil {
			return nil, fmt.Errorf("error scanning user: %w", err)
		}
		user.CreatedAt = user.CreatedAt.UTC()
		users = append(users, user)
	}

	return users, rows.Err()
}

func (s *PostgresStore) ListTopicSubscribers(ctx context.Context, topicID string, query PageQuery) ([]TopicSubscriber, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT u.id, u.created_at, sub.normal_subscribed_at
		FROM user_topic_subscriptions sub
		INNER JOIN users u ON u.id = sub.user_id AND u.tenant_id IS NULL
		WHERE sub.topic_id = $1
			AND sub.tenant_id IS NULL
			AND sub.normal_subscribed_at IS NOT NULL
			AND (
				$2::timestamptz IS NULL
				OR (sub.normal_subscribed_at, sub.user_id) < ($2::timestamptz, $3)
			)
		ORDER BY sub.normal_subscribed_at DESC, sub.user_id DESC
		LIMIT $4`,
		topicID,
		cursorTimeArg(query.Cursor.SortValue),
		query.Cursor.ID,
		query.Limit,
	)
	if err != nil {
		return nil, fmt.Errorf("error listing topic subscribers: %w", err)
	}
	defer rows.Close()

	var subscribers []TopicSubscriber
	for rows.Next() {
		var subscriber TopicSubscriber
		if err := rows.Scan(&subscriber.ID, &subscriber.CreatedAt, &subscriber.SubscribedAt); err != nil {
			return nil, fmt.Errorf("error scanning topic subscriber: %w", err)
		}
		subscriber.CreatedAt = subscriber.CreatedAt.UTC()
		subscriber.SubscribedAt = subscriber.SubscribedAt.UTC()
		subscribers = append(subscribers, subscriber)
	}

	return subscribers, rows.Err()
}

func (s *PostgresStore) GetTopicSubscriberCount(ctx context.Context, topicID string) (int, error) {
	var count int
	query := `SELECT COUNT(*) FROM user_topic_subscriptions
		WHERE topic_id = $1 AND tenant_id IS NULL AND normal_subscribed_at IS NOT NULL`
	err := s.db.QueryRowContext(ctx, query, topicID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("error counting topic subscribers: %w", err)
	}
	return count, nil
}

// Publish job operations

func (s *PostgresStore) CreatePublishJob(ctx context.Context, job *PublishJob) (*PublishJob, error) {
	// Serialize payload to JSON
	payloadJSON, err := json.Marshal(job.Payload)
	if err != nil {
		return nil, fmt.Errorf("error serializing payload: %w", err)
	}

	createdAt := requiredTime(job.CreatedAt)
	job.CreatedAt = createdAt

	query := `INSERT INTO publish_jobs(id, topic_id, payload, status, total_count, success_count, failure_count, created_at, scheduled_at)
		VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9)`
	_, err = s.db.ExecContext(ctx, query, job.ID, job.TopicID, payloadJSON, string(job.Status), job.TotalCount, job.SuccessCount, job.FailureCount, createdAt, optionalTime(job.ScheduledAt))
	if err != nil {
		return nil, fmt.Errorf("error creating publish job: %w", err)
	}

	return job, nil
}

func (s *PostgresStore) CreateUserPublishJob(ctx context.Context, job *PublishJob) (*PublishJob, error) {
	// Verify user exists
	var userExists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE tenant_id IS NULL AND id = $1)`, job.UserID).Scan(&userExists)
	if err != nil {
		return nil, fmt.Errorf("error checking user existence: %w", err)
	}
	if !userExists {
		return nil, Errors.NotFound
	}

	// Serialize payload to JSON
	payloadJSON, err := json.Marshal(job.Payload)
	if err != nil {
		return nil, fmt.Errorf("error serializing payload: %w", err)
	}

	createdAt := requiredTime(job.CreatedAt)
	job.CreatedAt = createdAt

	query := `INSERT INTO publish_jobs(id, user_id, payload, status, total_count, success_count, failure_count, created_at, scheduled_at) VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9)`
	_, err = s.db.ExecContext(ctx, query, job.ID, job.UserID, payloadJSON, string(job.Status), job.TotalCount, job.SuccessCount, job.FailureCount, createdAt, optionalTime(job.ScheduledAt))
	if err != nil {
		return nil, fmt.Errorf("error creating user publish job: %w", err)
	}
	return job, nil
}

func (s *PostgresStore) FetchPendingJobs(ctx context.Context, limit int) ([]PublishJob, error) {
	query := `SELECT id, COALESCE(topic_id, ''), COALESCE(user_id, ''), payload, status, total_count, success_count, failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count
		FROM publish_jobs WHERE tenant_id IS NULL AND status = 'PENDING' LIMIT $1`
	rows, err := s.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("error fetching pending jobs: %w", err)
	}
	defer rows.Close()

	var jobs []PublishJob
	for rows.Next() {
		job, err := scanPublishJob(rows)
		if err != nil {
			return nil, fmt.Errorf("error scanning job: %w", err)
		}
		jobs = append(jobs, *job)
	}

	return jobs, rows.Err()
}

func (s *PostgresStore) UpdateJobStatus(ctx context.Context, jobID string, status model.NotificationJobStatus) error {
	var query string
	if status == model.NotificationJobStatusCompleted {
		query = `UPDATE publish_jobs SET status = $1, completed_at = NOW() WHERE id = $2 AND tenant_id IS NULL`
	} else {
		query = `UPDATE publish_jobs SET status = $1 WHERE id = $2 AND tenant_id IS NULL`
	}
	_, err := s.db.ExecContext(ctx, query, string(status), jobID)
	return err
}

func (s *PostgresStore) FinalizeJobDispatch(ctx context.Context, jobID string, totalCount int) error {
	if totalCount == 0 {
		_, err := s.db.ExecContext(
			ctx,
			`UPDATE publish_jobs SET total_count = $1, status = 'COMPLETED', completed_at = NOW() WHERE id = $2 AND tenant_id IS NULL`,
			totalCount,
			jobID,
		)
		if err != nil {
			return fmt.Errorf("error finalizing empty dispatch: %w", err)
		}
		return nil
	}

	_, err := s.db.ExecContext(
		ctx,
		`UPDATE publish_jobs SET total_count = $1, status = 'DISPATCHED' WHERE id = $2 AND tenant_id IS NULL`,
		totalCount,
		jobID,
	)
	if err != nil {
		return fmt.Errorf("error finalizing dispatch: %w", err)
	}
	return nil
}

func (s *PostgresStore) GetJobStatus(ctx context.Context, jobID string) (*PublishJob, error) {
	query := `
		SELECT
			pj.id,
			COALESCE(pj.topic_id, ''),
			COALESCE(pj.user_id, ''),
			pj.payload,
			pj.status,
			pj.total_count,
			pj.success_count,
			pj.failure_count,
			pj.created_at,
			pj.completed_at,
			pj.scheduled_at,
			pj.tenant_id,
			pj.skipped_count,
			pj.unknown_count
		FROM publish_jobs pj
		WHERE pj.id = $1 AND pj.tenant_id IS NULL`

	row := s.db.QueryRowContext(ctx, query, jobID)

	job, err := scanPublishJob(row)
	if err == sql.ErrNoRows {
		return nil, Errors.NotFound
	}
	if err != nil {
		return nil, fmt.Errorf("error getting job status: %w", err)
	}

	return job, nil
}

func (s *PostgresStore) ListTopicNotifications(ctx context.Context, topicID string, query NotificationListQuery) ([]PublishJob, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT
			pj.id,
			COALESCE(pj.topic_id, ''),
			COALESCE(pj.user_id, ''),
			pj.payload,
			pj.status,
			pj.total_count,
			pj.success_count,
			pj.failure_count,
			pj.created_at,
			pj.completed_at,
			pj.scheduled_at,
			pj.tenant_id,
			pj.skipped_count,
			pj.unknown_count
		FROM publish_jobs pj
		WHERE pj.topic_id = $1 AND pj.tenant_id IS NULL
			AND ($2 = '' OR pj.status = $2)
			AND (
				$3::timestamptz IS NULL
				OR (COALESCE(pj.scheduled_at, pj.created_at), pj.id) < ($3::timestamptz, $4)
			)
		ORDER BY COALESCE(pj.scheduled_at, pj.created_at) DESC, pj.id DESC
		LIMIT $5`,
		topicID,
		string(query.Status),
		cursorTimeArg(query.Cursor.SortValue),
		query.Cursor.ID,
		query.Limit,
	)
	if err != nil {
		return nil, fmt.Errorf("error listing topic notifications: %w", err)
	}
	defer rows.Close()

	var jobs []PublishJob
	for rows.Next() {
		job, err := scanPublishJob(rows)
		if err != nil {
			return nil, fmt.Errorf("error scanning topic notification: %w", err)
		}
		jobs = append(jobs, *job)
	}

	return jobs, rows.Err()
}

func (s *PostgresStore) ListUserNotifications(ctx context.Context, userID string, query NotificationListQuery) ([]PublishJob, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`WITH eligible_jobs AS (
			SELECT
				pj.id,
				pj.topic_id,
				pj.user_id,
				pj.payload,
				pj.status,
				pj.total_count,
				pj.success_count,
				pj.failure_count,
				pj.created_at,
				pj.completed_at,
				pj.scheduled_at,
				COALESCE(pj.scheduled_at, pj.created_at) AS effective_at
			FROM publish_jobs pj
			WHERE pj.user_id = $1 AND pj.tenant_id IS NULL

			UNION ALL

			SELECT
				pj.id,
				pj.topic_id,
				pj.user_id,
				pj.payload,
				pj.status,
				pj.total_count,
				pj.success_count,
				pj.failure_count,
				pj.created_at,
				pj.completed_at,
				pj.scheduled_at,
				COALESCE(pj.scheduled_at, pj.created_at) AS effective_at
			FROM publish_jobs pj
			INNER JOIN user_topic_subscriptions sub
				ON sub.topic_id = pj.topic_id
				AND sub.user_id = $1
				AND sub.tenant_id IS NULL
			WHERE pj.topic_id IS NOT NULL AND pj.tenant_id IS NULL
				AND COALESCE(pj.scheduled_at, pj.created_at) >= sub.normal_subscribed_at
		)
		SELECT
			id,
			COALESCE(topic_id, ''),
			COALESCE(user_id, ''),
			payload,
			status,
			total_count,
			success_count,
			failure_count,
			created_at,
			completed_at,
			scheduled_at,
			NULL::uuid,
			0,
			0
		FROM eligible_jobs
		WHERE ($2 = '' OR status = $2)
			AND (
				$3::timestamptz IS NULL
				OR (effective_at, id) < ($3::timestamptz, $4)
			)
		ORDER BY effective_at DESC, id DESC
		LIMIT $5`,
		userID,
		string(query.Status),
		cursorTimeArg(query.Cursor.SortValue),
		query.Cursor.ID,
		query.Limit,
	)
	if err != nil {
		return nil, fmt.Errorf("error listing user notifications: %w", err)
	}
	defer rows.Close()

	var jobs []PublishJob
	for rows.Next() {
		job, err := scanPublishJob(rows)
		if err != nil {
			return nil, fmt.Errorf("error scanning user notification: %w", err)
		}
		jobs = append(jobs, *job)
	}

	return jobs, rows.Err()
}

func (s *PostgresStore) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	legacy := make([]model.DeliveryReceipt, 0, len(receipts))
	for _, receipt := range receipts {
		if receipt.TenantID == uuid.Nil {
			legacy = append(legacy, receipt)
		} else if err := s.applyTenantPushOutcome(ctx, receipt); err != nil {
			return err
		}
	}
	if len(legacy) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("error starting outcome transaction: %w", err)
	}
	defer tx.Rollback()

	legacy, err = filterLegacyPushOutcomes(ctx, tx, legacy)
	if err != nil {
		return fmt.Errorf("check legacy push outcome scope: %w", err)
	}
	deltas, failureReceipts := summarizePushReceipts(legacy)
	if err := s.bulkInsertReceiptsTx(ctx, tx, failureReceipts); err != nil {
		return fmt.Errorf("error bulk recording failure receipts: %w", err)
	}

	for jobID, delta := range deltas {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE publish_jobs SET success_count = success_count + $1, failure_count = failure_count + $2 WHERE id = $3 AND tenant_id IS NULL`,
			delta.success,
			delta.failure,
			jobID,
		); err != nil {
			return fmt.Errorf("error updating counters for job %s: %w", jobID, err)
		}

		if _, err := tx.ExecContext(
			ctx,
			`UPDATE publish_jobs
			SET status = 'COMPLETED', completed_at = NOW()
			WHERE id = $1 AND tenant_id IS NULL
			AND status = 'DISPATCHED'
			AND success_count + failure_count >= total_count`,
			jobID,
		); err != nil {
			return fmt.Errorf("error completing job %s: %w", jobID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("error committing outcome transaction: %w", err)
	}

	return nil
}

func filterLegacyPushOutcomes(ctx context.Context, tx *sql.Tx, receipts []model.DeliveryReceipt) ([]model.DeliveryReceipt, error) {
	jobs := make([]string, 0, len(receipts))
	tokens := make([]string, 0, len(receipts))
	for _, receipt := range receipts {
		jobs = append(jobs, receipt.JobID)
		tokens = append(tokens, receipt.TokenID)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, true FROM publish_jobs WHERE id = ANY($1) AND tenant_id IS NOT NULL
		UNION ALL
		SELECT id, false FROM tokens WHERE id = ANY($2) AND tenant_id IS NOT NULL`, pq.Array(jobs), pq.Array(tokens))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	scopedJobs := make(map[string]bool)
	scopedTokens := make(map[string]bool)
	for rows.Next() {
		var id string
		var isJob bool
		if err := rows.Scan(&id, &isJob); err != nil {
			return nil, err
		}
		if isJob {
			scopedJobs[id] = true
		} else {
			scopedTokens[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	legacy := receipts[:0]
	for _, receipt := range receipts {
		if !scopedJobs[receipt.JobID] && !scopedTokens[receipt.TokenID] {
			legacy = append(legacy, receipt)
		}
	}
	return legacy, nil
}

func (s *PostgresStore) bulkInsertReceiptsTx(ctx context.Context, tx *sql.Tx, receipts []model.DeliveryReceipt) error {
	if len(receipts) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, pq.CopyIn("delivery_receipts", "id", "job_id", "token_id", "status", "status_reason", "dispatched_at"))
	if err != nil {
		return fmt.Errorf("error preparing bulk receipt insert: %w", err)
	}

	for _, r := range receipts {
		if _, err := stmt.ExecContext(ctx, r.ID, r.JobID, r.TokenID, string(r.Status), r.StatusReason, requiredTime(r.DispatchedAt)); err != nil {
			_ = stmt.Close()
			return fmt.Errorf("error buffering receipt for job %s token %s: %w", r.JobID, r.TokenID, err)
		}
	}

	if _, err := stmt.ExecContext(ctx); err != nil {
		_ = stmt.Close()
		return fmt.Errorf("error flushing bulk receipt insert: %w", err)
	}

	if err := stmt.Close(); err != nil {
		return fmt.Errorf("error closing bulk receipt insert: %w", err)
	}

	return nil
}

func (s *PostgresStore) IncrementJobCounters(ctx context.Context, jobID string, success int, failure int) error {
	query := `UPDATE publish_jobs SET success_count = success_count + $1, failure_count = failure_count + $2 WHERE id = $3 AND tenant_id IS NULL`
	_, err := s.db.ExecContext(ctx, query, success, failure, jobID)
	return err
}

func (s *PostgresStore) CompleteJobIfDone(ctx context.Context, jobID string) error {
	_, err := s.db.ExecContext(
		ctx,
		`UPDATE publish_jobs
		SET status = 'COMPLETED', completed_at = NOW()
		WHERE id = $1 AND tenant_id IS NULL
		AND status = 'DISPATCHED'
		AND success_count + failure_count >= total_count`,
		jobID,
	)
	if err != nil {
		return fmt.Errorf("error completing job: %w", err)
	}
	return nil
}

// Delivery receipt operations

func (s *PostgresStore) RecordDeliveryReceipt(ctx context.Context, receipt *model.DeliveryReceipt) error {
	query := `INSERT INTO delivery_receipts(id, job_id, token_id, status, status_reason, dispatched_at)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE NOT EXISTS (SELECT 1 FROM publish_jobs WHERE id = $2 AND tenant_id IS NOT NULL)
			AND NOT EXISTS (SELECT 1 FROM tokens WHERE id = $3 AND tenant_id IS NOT NULL)`
	_, err := s.db.ExecContext(ctx, query, receipt.ID, receipt.JobID, receipt.TokenID, string(receipt.Status), receipt.StatusReason, requiredTime(receipt.DispatchedAt))
	return err
}

func (s *PostgresStore) GetScheduledJobs(ctx context.Context) ([]PublishJob, error) {
	query := `UPDATE publish_jobs SET status = 'QUEUED' WHERE id IN (SELECT id FROM publish_jobs WHERE tenant_id IS NOT NULL AND status = 'SCHEDULED' AND scheduled_at <= NOW() FOR UPDATE SKIP LOCKED) RETURNING id, COALESCE(topic_id, ''), COALESCE(user_id, user_uid::text, ''), payload,
		    status, total_count, success_count, failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count`

	rows, err := s.db.QueryContext(ctx, query)

	if err != nil {
		return nil, fmt.Errorf("error fetching pending jobs: %w", err)
	}
	defer rows.Close()

	var jobs []PublishJob
	for rows.Next() {
		job, err := scanPublishJob(rows)
		if err != nil {
			return nil, fmt.Errorf("error scanning job: %w", err)
		}
		jobs = append(jobs, *job)
	}

	return jobs, rows.Err()

}

func (s *PostgresStore) Close() error {
	return s.db.Close()
}
