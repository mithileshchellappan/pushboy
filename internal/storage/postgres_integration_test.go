package storage

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPostgresLegacyUserListIndex(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(31); err != nil {
		t.Fatalf("prepare source schema: %v", err)
	}
	indexDefinition := func() string {
		t.Helper()
		var definition string
		if err := db.QueryRowContext(t.Context(), `SELECT pg_get_indexdef('idx_users_created_id'::regclass)`).Scan(&definition); err != nil {
			t.Fatalf("read legacy user list index: %v", err)
		}
		return definition
	}
	original := indexDefinition()
	if err := m.Steps(1); err != nil {
		t.Fatalf("narrow legacy user list index: %v", err)
	}
	if got, want := indexDefinition(), original+" WHERE (tenant_id IS NULL)"; got != want {
		t.Fatalf("legacy user list index = %q, want %q", got, want)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatalf("restore legacy user list index: %v", err)
	}
	if got := indexDefinition(); got != original {
		t.Fatalf("restored legacy user list index = %q, want %q", got, original)
	}
}

func TestPostgresLegacyPublishJob(t *testing.T) {
	databaseURL := os.Getenv("PUSHBOY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	dsn, err := url.Parse(databaseURL)
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") {
		t.Fatal("PUSHBOY_TEST_DATABASE_URL must be a PostgreSQL URL")
	}

	t.Chdir("../..")
	ctx := t.Context()
	admin, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	schema := pq.QuoteIdentifier("pushboy_test_" + uuid.NewString())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	params := dsn.Query()
	params.Set("search_path", schema)
	dsn.RawQuery = params.Encode()

	legacy, err := migrate.New("file://db/migrations/postgres", dsn.String())
	if err != nil {
		t.Fatalf("open legacy migrations: %v", err)
	}
	migrateErr := legacy.Migrate(1)
	sourceErr, databaseErr := legacy.Close()
	if err := errors.Join(migrateErr, sourceErr, databaseErr); err != nil {
		t.Fatalf("prepare schema at migration 1: %v", err)
	}

	const legacyTimestamp = "2026-01-02T03:04:05+02:00"
	wantTime := time.Date(2026, 1, 2, 1, 4, 5, 0, time.UTC)
	fixture, err := sql.Open("postgres", dsn.String())
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	_, seedErr := fixture.ExecContext(ctx, `
		INSERT INTO topics (id, name) VALUES ('legacy-topic', 'Legacy topic');
		INSERT INTO publish_jobs
			(id, topic_id, title, body, status, total_count, success_count, failure_count, created_at)
		VALUES ('legacy-job', 'legacy-topic', 'Legacy title', 'Legacy body', 'DISPATCHED', 2, 0, 1, '`+legacyTimestamp+`');
		INSERT INTO delivery_receipts
			(id, job_id, token_id, status, dispatched_at)
		VALUES ('legacy-receipt', 'legacy-job', 'legacy-token', 'FAILED', '`+legacyTimestamp+`');
	`)
	if err := errors.Join(seedErr, fixture.Close()); err != nil {
		t.Fatalf("seed legacy job and receipt: %v", err)
	}

	if store, err := OpenPostgresStore(dsn.String(), false, 50); err == nil {
		_ = store.Close()
		t.Fatal("starting the server upgraded an existing schema")
	}
	store, err := OpenPostgresStore(dsn.String(), true, 50)
	if err != nil {
		t.Fatalf("upgrade legacy database offline: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	readJob := func() (*PublishJob, error) {
		return scanPublishJob(store.db.QueryRowContext(ctx, `
			SELECT id, topic_id, COALESCE(user_id, ''), payload, status, total_count, success_count,
			    failure_count, created_at, completed_at, scheduled_at, tenant_id, skipped_count, unknown_count
			FROM publish_jobs WHERE id = 'legacy-job' AND tenant_id IS NULL`))
	}
	job, err := readJob()
	if err != nil {
		t.Fatalf("read migrated job: %v", err)
	}
	if job.TopicID != "legacy-topic" || !job.CreatedAt.Equal(wantTime) {
		t.Fatalf("migrated job target and time = %q, %s", job.TopicID, job.CreatedAt)
	}
	if job.Payload == nil || job.Payload.Title != "Legacy title" || job.Payload.Body != "Legacy body" {
		t.Fatalf("migrated job payload = %+v", job.Payload)
	}

	if _, err := store.db.ExecContext(ctx, `
		ALTER TABLE publish_jobs ADD CONSTRAINT reject_test_completion CHECK (status <> 'COMPLETED')
	`); err != nil {
		t.Fatalf("install completion failure: %v", err)
	}
	receipts := []model.DeliveryReceipt{{
		ID:           "new-receipt",
		JobID:        job.ID,
		TokenID:      "new-token",
		Status:       model.DeliveryStatusFailed,
		DispatchedAt: wantTime,
	}}
	var pgErr *pq.Error
	if err := store.ApplyPushOutcomeBatch(ctx, receipts); !errors.As(err, &pgErr) || pgErr.Constraint != "reject_test_completion" {
		t.Fatalf("apply batch with completion blocked: %v", err)
	}

	job, err = readJob()
	if err != nil {
		t.Fatalf("read job after rollback: %v", err)
	}
	if job.Status != model.NotificationJobStatusDispatched || job.FailureCount != 1 || job.CompletedAt != nil {
		t.Fatalf("job after rollback = %s, %d failures, completion %v", job.Status, job.FailureCount, job.CompletedAt)
	}
	var legacyDispatchedAt time.Time
	if err := store.db.QueryRowContext(ctx, `
		SELECT dispatched_at FROM delivery_receipts WHERE id = 'legacy-receipt' AND job_id = 'legacy-job'
	`).Scan(&legacyDispatchedAt); err != nil || !legacyDispatchedAt.Equal(wantTime) {
		t.Fatalf("legacy receipt dispatch time = %s, error = %v", legacyDispatchedAt, err)
	}

	if _, err := store.db.ExecContext(ctx, "ALTER TABLE publish_jobs DROP CONSTRAINT reject_test_completion"); err != nil {
		t.Fatalf("remove completion failure: %v", err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, receipts); err != nil {
		t.Fatalf("retry batch: %v", err)
	}
	job, err = readJob()
	if err != nil {
		t.Fatalf("read job after retry: %v", err)
	}
	if job.Status != model.NotificationJobStatusCompleted || job.FailureCount != 2 || job.CompletedAt == nil {
		t.Fatalf("job after retry = %s, %d failures, completion %v", job.Status, job.FailureCount, job.CompletedAt)
	}

	var receiptCount int
	if err := store.db.QueryRowContext(ctx, `
		SELECT count(*) FROM delivery_receipts WHERE job_id = 'legacy-job'
	`).Scan(&receiptCount); err != nil || receiptCount != 2 {
		t.Fatalf("receipt count after retry = %d, error = %v", receiptCount, err)
	}

	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{
		ID:           "deleted-job-receipt",
		JobID:        "deleted-legacy-job",
		TokenID:      "new-token",
		Status:       model.DeliveryStatusFailed,
		DispatchedAt: wantTime,
	}}); err != nil {
		t.Fatalf("apply receipt for deleted legacy job: %v", err)
	}
}

func TestPostgresGetScheduledJobsLimitsBatchSize(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatalf("migrate test schema: %v", err)
	}
	store := &PostgresStore{db: db}

	ctx := t.Context()
	var tenantID uuid.UUID
	if err := store.BootstrapTenant(ctx, "sched-limit-"+uuid.NewString(), func(tenant Tenant, _ string) error {
		tenantID = tenant.ID
		return nil
	}); err != nil {
		t.Fatalf("bootstrap tenant: %v", err)
	}

	user, err := store.CreateTenantUser(ctx, tenantID, nil, nil)
	if err != nil {
		t.Fatalf("create tenant user: %v", err)
	}

	totalJobs := ScheduledJobsBatchLimit + 2
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO publish_jobs (id, tenant_id, user_uid, payload, status, total_count, success_count, failure_count, created_at, scheduled_at)
		SELECT 'sched-' || g::text, $1::uuid, $2::uuid, '{"title":"hi","body":"due"}'::jsonb, 'SCHEDULED', 0, 0, 0, $3::timestamptz, $3::timestamptz + (g * interval '1 millisecond')
		FROM generate_series(1, $4) AS g
	`, tenantID, user.UID, past, totalJobs); err != nil {
		t.Fatalf("seed due scheduled jobs: %v", err)
	}

	if delay, found, err := store.NextScheduledPush(ctx); err != nil || !found || delay >= 0 {
		t.Fatalf("due job delay %v, found %t, error %v", delay, found, err)
	}
	first, err := store.GetScheduledJobs(ctx)
	if err != nil {
		t.Fatalf("first GetScheduledJobs: %v", err)
	}
	if len(first) != ScheduledJobsBatchLimit {
		t.Fatalf("first GetScheduledJobs len = %d, want %d", len(first), ScheduledJobsBatchLimit)
	}

	second, err := store.GetScheduledJobs(ctx)
	if err != nil {
		t.Fatalf("second GetScheduledJobs: %v", err)
	}
	if len(second) != 2 {
		t.Fatalf("second GetScheduledJobs len = %d, want 2", len(second))
	}
	if _, found, err := store.NextScheduledPush(ctx); err != nil || found {
		t.Fatalf("promoted jobs still scheduled: found %t, error %v", found, err)
	}
	future := time.Now().Add(time.Hour)
	if _, err := store.CreateTenantUserJob(ctx, tenantID, user.UID, &model.NotificationPayload{Title: "Later"}, &future); err != nil {
		t.Fatal(err)
	}
	if delay, found, err := store.NextScheduledPush(ctx); err != nil || !found || delay <= 0 {
		t.Fatalf("future job delay %v, found %t, error %v", delay, found, err)
	}
	gotSecond := map[string]bool{second[0].ID: true, second[1].ID: true}
	if !gotSecond["sched-501"] || !gotSecond["sched-502"] {
		t.Fatalf("second batch IDs = [%s %s], want sched-501 and sched-502 (oldest first)", second[0].ID, second[1].ID)
	}
}

func TestPostgresRefusesUnversionedData(t *testing.T) {
	_, db := newTenantMigrationFixture(t)
	t.Chdir("../..")
	if _, err := db.Exec("CREATE TABLE users (id text); INSERT INTO users VALUES ('retained')"); err != nil {
		t.Fatal(err)
	}
	for _, upgrade := range []bool{false, true} {
		if err := prepareSchema(db, upgrade); err == nil || !strings.Contains(err.Error(), "without a migration version") {
			t.Fatalf("prepareSchema(upgrade=%t) = %v", upgrade, err)
		}
	}
	var intact bool
	if err := db.QueryRow("SELECT id = 'retained' AND to_regclass('topics') IS NULL FROM users").Scan(&intact); err != nil || !intact {
		t.Fatalf("unversioned data preserved = %t, err = %v", intact, err)
	}
}

func runConcurrently(count int, run func(int)) {
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := 0; i < count; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			<-start
			run(i)
		}(i)
	}
	close(start)
	group.Wait()
}

func openPostgresTestStore(t testing.TB, databaseURL string) *PostgresStore {
	t.Helper()
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working directory: %v", err)
	}
	if err := os.Chdir(filepath.Clean(filepath.Join(workingDirectory, "..", ".."))); err != nil {
		t.Fatalf("change to repository root: %v", err)
	}
	store, storeErr := OpenPostgresStore(databaseURL, false, 50)
	if err := os.Chdir(workingDirectory); err != nil {
		t.Fatalf("restore working directory: %v", err)
	}
	if storeErr != nil {
		t.Fatalf("create store: %v", storeErr)
	}
	return store
}
