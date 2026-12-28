package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

type PostgresStore struct {
	db            *sql.DB
	subscribe     preparedStatement
	scanSlots     dbSlots
	pushSlots     dbSlots
	pushRange     preparedStatement
	pushPage      preparedStatement
	pushTargets   preparedStatement
	pushAdmission preparedStatement
}

type dbSlots chan struct{}

func (slots dbSlots) acquire(ctx context.Context) error {
	if slots == nil {
		return nil
	}
	select {
	case slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (slots dbSlots) release() {
	if slots != nil {
		<-slots
	}
}

type preparedStatement struct {
	mu   sync.Mutex
	stmt *sql.Stmt
}

func (q *preparedStatement) prepare(ctx context.Context, db *sql.DB, query string) (*sql.Stmt, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stmt == nil {
		stmt, err := db.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		q.stmt = stmt
	}
	return q.stmt, nil
}

func (q *preparedStatement) close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.stmt == nil {
		return nil
	}
	return q.stmt.Close()
}

func OpenPostgresStore(databaseURL string, upgrade bool, maxOpenConns int) (*PostgresStore, error) {
	if maxOpenConns < 1 {
		return nil, errors.New("database pool must allow at least one open connection")
	}
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(min(maxOpenConns, 50))
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(2 * time.Minute)
	if err := prepareSchema(db, upgrade); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("prepare database: %w", err)
	}
	return &PostgresStore{
		db:        db,
		scanSlots: make(dbSlots, min(8, max(2, maxOpenConns/4))),
		pushSlots: make(dbSlots, max(1, maxOpenConns/2)),
	}, nil
}

func prepareSchema(db *sql.DB, upgrade bool) error {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	const migrationLock = "hashtextextended(current_schema() || ':pushboy-schema', 0)"
	if _, err := conn.ExecContext(context.Background(), "SELECT pg_advisory_lock("+migrationLock+")"); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock("+migrationLock+")")
	}()
	driver, err := postgres.WithConnection(context.Background(), conn, &postgres.Config{})
	if err != nil {
		return err
	}
	files, err := iofs.New(os.DirFS("db/migrations"), "postgres")
	if err != nil {
		return err
	}
	defer func() { _ = files.Close() }()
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
			return errors.New("the schema has Pushboy tables without a migration version; restore the recorded version before upgrading")
		}
	}
	if err == nil {
		file, _, err := files.ReadUp(version)
		if err != nil {
			return fmt.Errorf("schema %d is unknown to this binary: %w", version, err)
		}
		_ = file.Close()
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
	if version > 0 && version < 49 {
		if err := m.Migrate(49); err != nil {
			return err
		}
		version = 49
	}
	if version == 49 {
		var active bool
		if err := conn.QueryRowContext(context.Background(), `SELECT EXISTS (SELECT FROM publish_jobs WHERE tenant_id IS NOT NULL AND completed_at IS NULL
        AND (remaining_batches>0 OR (total_count>0 AND status IN ('QUEUED','IN_PROGRESS','DISPATCHED','FAILED'))))`).Scan(&active); err != nil {
			return err
		}
		if active {
			return errors.New("drain selected normal push jobs before upgrading")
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
		&job.ExpiresAt,
		&job.Coverage,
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

const ScheduledJobsBatchLimit = 500

func (s *PostgresStore) NextScheduledPush(ctx context.Context) (time.Duration, bool, error) {
	var next, now time.Time
	err := s.db.QueryRowContext(ctx, `
		SELECT scheduled_at, statement_timestamp() FROM publish_jobs
		WHERE tenant_id IS NOT NULL AND status = 'SCHEDULED' AND scheduled_at IS NOT NULL
		ORDER BY scheduled_at LIMIT 1`).Scan(&next, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return next.Sub(now), err == nil, err
}

func (s *PostgresStore) GetScheduledJobs(ctx context.Context) ([]PublishJob, error) {
	query := `
		WITH promoted AS (
			UPDATE publish_jobs SET status = 'QUEUED' WHERE id IN (
				SELECT id FROM publish_jobs
				WHERE tenant_id IS NOT NULL AND status = 'SCHEDULED' AND scheduled_at <= NOW()
				ORDER BY scheduled_at ASC, id ASC
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			) RETURNING id, COALESCE(tenant_topic_id, '') AS tenant_topic_id, COALESCE(user_uid::text, '') AS user_uid_text, payload,
				status, total_count, success_count, failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count, expires_at, coverage
        )
        SELECT id, tenant_topic_id, user_uid_text, payload,
			status, total_count, success_count, failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count, expires_at, coverage
		FROM promoted`

	rows, err := s.db.QueryContext(ctx, query, ScheduledJobsBatchLimit)

	if err != nil {
		return nil, fmt.Errorf("error fetching pending jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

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

func (s *PostgresStore) PoolStats() sql.DBStats {
	return s.db.Stats()
}

func (s *PostgresStore) Close() error {
	return errors.Join(s.subscribe.close(), s.pushRange.close(), s.pushPage.close(), s.pushTargets.close(), s.pushAdmission.close(), s.db.Close())
}
