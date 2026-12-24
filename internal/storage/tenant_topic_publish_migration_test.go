package storage

import (
	"errors"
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
	verify(`SELECT EXISTS (SELECT 1 FROM delivery_receipts WHERE id = 'legacy-receipt' AND legacy_job_id = 'legacy-job')
		AND EXISTS (SELECT 1 FROM delivery_receipts WHERE id = 'direct-receipt' AND legacy_job_id IS NULL)`)
	exec(`DELETE FROM publish_jobs WHERE id IN ('legacy-job', 'direct-job')`)
	verify(`SELECT NOT EXISTS (SELECT 1 FROM delivery_receipts WHERE id IN ('legacy-receipt', 'direct-receipt'))`)
	store := &PostgresStore{db: db}
	device := enrollPushRegistrationTestDevice(t, store, tenant)
	exec(`UPDATE devices SET user_uid = $3 WHERE tenant_id = $1 AND id = $2`, tenant, device.ID, normal)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "migration-project")
	if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "migration-endpoint",
	}); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantTopicJob(ctx, tenant, "shared-topic", &model.NotificationPayload{Title: "Migration"}, PushSchedule{})
	if err != nil || job.TopicID != "shared-topic" {
		t.Fatalf("publish after migration = %+v, %v", job, err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 1)
	receipts, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 2)
	if err != nil || len(receipts) != 1 || receipts[0].DeviceID != device.ID {
		t.Fatalf("migrated subscription receipts = %+v, %v", receipts, err)
	}
	claim := uuid.New()
	if attempt, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, receipts[0].ID, claim); err != nil || attempt.Token != "migration-endpoint" {
		t.Fatalf("migrated subscriber claim = %+v, %v", attempt, err)
	}
	if err := store.FinalizeTenantJobDispatch(ctx, tenant, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{{
		TenantID: tenant, JobID: job.ID, ID: receipts[0].ID, ClaimID: claim, Status: model.DeliveryStatusSuccess,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(33); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("migration rollback with a topic job = %v", err)
	}
	verify(`SELECT EXISTS (SELECT 1 FROM publish_jobs WHERE id = $1 AND tenant_topic_id = 'shared-topic' AND status = 'COMPLETED' AND success_count = 1)`, job.ID)
}
