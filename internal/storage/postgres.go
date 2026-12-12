package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/google/uuid"
	pq "github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"golang.org/x/sync/semaphore"
)

type PostgresStore struct {
	db             *sql.DB
	pushSlots      *semaphore.Weighted
	pushClaim      *sql.Stmt
	pushBatchClaim *sql.Stmt
	claimsMu       sync.Mutex
	waitingClaims  map[pushClaimKey]*pushClaimBatch
	pushAdmission  *sql.Stmt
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
	store, err := newPostgresStore(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func newPostgresStore(db *sql.DB) (*PostgresStore, error) {
	claim, err := db.Prepare(tenantPushClaim)
	if err != nil {
		return nil, fmt.Errorf("prepare push claim: %w", err)
	}
	batch, err := db.Prepare(tenantPushBatchClaim)
	if err != nil {
		_ = claim.Close()
		return nil, fmt.Errorf("prepare push claim batch: %w", err)
	}
	admission, err := db.Prepare(tenantPushAdmissionSelect)
	if err != nil {
		_ = claim.Close()
		_ = batch.Close()
		return nil, fmt.Errorf("prepare push admission check: %w", err)
	}
	// Keep registration, job creation and outcome writes moving during a send burst.
	limit := max(1, db.Stats().MaxOpenConnections/2)
	return &PostgresStore{
		db: db, pushSlots: semaphore.NewWeighted(int64(limit)),
		pushClaim: claim, pushBatchClaim: batch, pushAdmission: admission,
		waitingClaims: make(map[pushClaimKey]*pushClaimBatch),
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

func (s *PostgresStore) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	legacy := make([]model.DeliveryReceipt, 0, len(receipts))
	for len(receipts) > 0 {
		n := min(len(receipts), tenantPushOutcomeBatchLimit)
		tenantReceipts := make([]model.DeliveryReceipt, 0, n)
		for _, receipt := range receipts[:n] {
			if receipt.TenantID == uuid.Nil {
				legacy = append(legacy, receipt)
			} else {
				tenantReceipts = append(tenantReceipts, receipt)
			}
		}
		if err := s.applyTenantPushOutcomes(ctx, tenantReceipts); err != nil {
			return err
		}
		receipts = receipts[n:]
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

	jobIDs := make([]string, 0, len(deltas))
	for jobID := range deltas {
		jobIDs = append(jobIDs, jobID)
	}
	slices.Sort(jobIDs)
	for _, jobID := range jobIDs {
		delta := deltas[jobID]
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
		SELECT id, true FROM publish_jobs WHERE id = ANY($1) AND tenant_id IS NULL
		UNION ALL
		SELECT id, false FROM tokens WHERE id = ANY($2) AND tenant_id IS NOT NULL`, pq.Array(jobs), pq.Array(tokens))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	legacyJobs := make(map[string]bool)
	scopedTokens := make(map[string]bool)
	for rows.Next() {
		var id string
		var isLegacyJob bool
		if err := rows.Scan(&id, &isLegacyJob); err != nil {
			return nil, err
		}
		if isLegacyJob {
			legacyJobs[id] = true
		} else {
			scopedTokens[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	legacy := receipts[:0]
	for _, receipt := range receipts {
		if legacyJobs[receipt.JobID] && !scopedTokens[receipt.TokenID] {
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
				status, total_count, success_count, failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count
		), handoffs AS (
			INSERT INTO queue_handoffs (id, tenant_id, lane, stage, dedupe_key, payload, status, attempt_count, max_attempts, next_attempt_at)
			SELECT gen_random_uuid(), p.tenant_id, 'push', 'job', p.id,
				jsonb_build_object('jobId', p.id, 'tenantId', p.tenant_id::text),
				'PENDING', 0, $2, clock_timestamp()
			FROM promoted p
			ON CONFLICT (lane, stage, dedupe_key) DO NOTHING
		)
		SELECT id, tenant_topic_id, user_uid_text, payload,
			status, total_count, success_count, failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count
		FROM promoted`

	rows, err := s.db.QueryContext(ctx, query, ScheduledJobsBatchLimit, DefaultQueueHandoffMaxAttempts)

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

func (s *PostgresStore) Close() error {
	return s.db.Close()
}
