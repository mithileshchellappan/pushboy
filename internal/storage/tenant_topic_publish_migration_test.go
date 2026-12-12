package storage

import (
	"errors"
	"reflect"
	"testing"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPostgresTenantTopicPublishMigration(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	if err := m.Migrate(32); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(query string, args ...any) {
		t.Helper()
		var ok bool
		if err := db.QueryRowContext(ctx, query, args...).Scan(&ok); err != nil || !ok {
			t.Fatalf("migration verification = %t, %v", ok, err)
		}
	}
	const membershipDate = "2026-01-03T02:04:05.123456Z"
	exec(`
		INSERT INTO users (id) VALUES ('legacy-user');
		INSERT INTO topics (id, name) VALUES ('shared-topic', 'Legacy Topic');
		INSERT INTO user_topic_subscriptions (user_id, topic_id, legacy_normal_subscription_id, normal_subscribed_at)
		VALUES ('legacy-user', 'shared-topic', 'legacy-membership', '2026-01-03T02:04:05.123456Z');
		INSERT INTO publish_jobs (id, topic_id, payload, status, total_count, success_count, failure_count, created_at)
		VALUES ('legacy-job', 'shared-topic', '{}', 'COMPLETED', 1, 1, 0, now());
		INSERT INTO delivery_receipts (id, job_id, token_id, status, dispatched_at)
		VALUES ('legacy-receipt', 'legacy-job', 'legacy-token', 'SUCCESS', now());
	`)
	tenant, normal, laOnly := uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO tenants (id, name) VALUES ($1, 'Scoped Tenant')`, tenant)
	exec(`INSERT INTO users (tenant_id, uid, kind) VALUES ($1, $2, 'anonymous'), ($1, $3, 'anonymous')`, tenant, normal, laOnly)
	exec(`INSERT INTO topics (tenant_id, id, name) VALUES ($1, 'shared-topic', 'Scoped Topic')`, tenant)
	exec(`
		INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, la_subscribed_at)
		VALUES ($1, $2, 'shared-topic', $4, NULL), ($1, $3, 'shared-topic', NULL, $4)`, tenant, normal, laOnly, membershipDate)
	exec(`INSERT INTO publish_jobs (id, tenant_id, user_uid, payload, status, total_count, success_count, failure_count, created_at)
		VALUES ('direct-job', $1, $2, '{}', 'QUEUED', 1, 0, 0, now())`, tenant, normal)
	exec(`
		INSERT INTO delivery_receipts (id, job_id, token_id, status, tenant_id, device_id, ownership_version,
		    registration_id, registration_version, provider_config_id, credential_version)
		VALUES ('direct-receipt', 'direct-job', 'direct-token', 'PENDING', $1, gen_random_uuid(), 1,
		    gen_random_uuid(), 1, gen_random_uuid(), 1)`, tenant)

	for i := 0; i < 2; i++ {
		if err := m.Steps(1); err != nil {
			t.Fatal(err)
		}
		verify(`SELECT to_regclass('idx_delivery_receipts_job_id') IS NULL
			AND to_regclass('delivery_receipts_tenant_job_page_idx') IS NULL
			AND pg_get_indexdef('delivery_receipts_job_page_idx'::regclass) LIKE '% USING btree (job_id, id)'`)
		verify(`SELECT
			EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE tenant_id = $1 AND user_uid = $2
				AND normal_subscribed_at = $4 AND normal_membership_id IS NOT NULL)
			AND EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE tenant_id = $1 AND user_uid = $3
				AND la_subscribed_at = $4 AND normal_membership_id IS NULL)
			AND EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'legacy-user'
				AND normal_subscribed_at = $4 AND normal_membership_id IS NULL)
			AND EXISTS (SELECT 1 FROM publish_jobs WHERE id = 'legacy-job' AND topic_id = 'shared-topic' AND tenant_topic_id IS NULL)
			AND EXISTS (SELECT 1 FROM publish_jobs WHERE id = 'direct-job' AND user_uid = $2 AND tenant_topic_id IS NULL)
			AND (SELECT count(*) FROM delivery_receipts WHERE id IN ('legacy-receipt', 'direct-receipt')
				AND user_uid IS NULL AND normal_membership_id IS NULL) = 2`, tenant, normal, laOnly, membershipDate)
		if i == 0 {
			if err := m.Steps(-1); err != nil {
				t.Fatal(err)
			}
			verify(`SELECT count(*) = 2 FROM delivery_receipts WHERE id IN ('legacy-receipt', 'direct-receipt')`)
			verify(`SELECT to_regclass('delivery_receipts_job_page_idx') IS NULL
				AND pg_get_indexdef('idx_delivery_receipts_job_id'::regclass) LIKE '% USING btree (job_id)'
				AND pg_get_indexdef('delivery_receipts_tenant_job_page_idx'::regclass)
					LIKE '% USING btree (tenant_id, job_id, id) WHERE (tenant_id IS NOT NULL)'`)
		}
	}
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	job, err := store.CreateTenantTopicJob(ctx, tenant, "shared-topic", &model.NotificationPayload{Title: "Migration"}, nil)
	if err != nil || job.TopicID != "shared-topic" {
		t.Fatalf("publish after migration = %+v, %v", job, err)
	}
	if err := m.Migrate(33); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("migration rollback with a topic job = %v", err)
	}
	verify(`SELECT EXISTS (SELECT 1 FROM publish_jobs WHERE id = $1 AND tenant_topic_id = 'shared-topic')`, job.ID)
}

func TestPostgresTopicPushPageRollback(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	if err := m.Migrate(42); err != nil {
		t.Fatal(err)
	}
	tenant, job := uuid.New(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'Snapshot rollback')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO publish_jobs
		(id, tenant_id, tenant_topic_id, payload, status, total_count, success_count, failure_count, skipped_count, created_at)
		VALUES ($1, $2, 'alerts', '{}', 'QUEUED', 2, 0, 0, 1, now())`, job, tenant); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO topic_push_pages (tenant_id, job_id, last_id, recipients, skipped_at)
		SELECT $1, $2, topic_push_receipt_id($2, n),
			ARRAY[ROW(n, 'token', gen_random_uuid(), 1, gen_random_uuid(), 2, gen_random_uuid(), 3,
				gen_random_uuid(), gen_random_uuid())::topic_push_recipient],
			CASE WHEN n = 2 THEN now() END FROM generate_series(1, 2) n`, tenant, job); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	before, err := store.ListTenantJobReceipts(ctx, tenant, job, "", 10)
	if err != nil || len(before) != 2 || before[0].Status != model.DeliveryStatusPending ||
		before[1].StatusReason != model.TenantPushReasonEnqueueFailed || before[1].DispatchedAt == nil {
		t.Fatalf("snapshot before downgrade = %+v, %v", before, err)
	}
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('topic_push_pages') IS NULL AND
		(SELECT count(*) FROM delivery_receipts WHERE job_id = $1 AND ownership_version = 1
		 AND registration_version = 2 AND credential_version = 3) = 2`, job).Scan(&valid); err != nil || !valid {
		t.Fatalf("downgrade did not expand both pages: %v", err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	after, err := store.ListTenantJobReceipts(ctx, tenant, job, "", 10)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("receipts after upgrade = %+v, want %+v, %v", after, before, err)
	}
}
