package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func newTenantMigrationFixture(t *testing.T) (*migrate.Migrate, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("PUSHBOY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	databaseURL, err := url.Parse(dsn)
	if err != nil || (databaseURL.Scheme != "postgres" && databaseURL.Scheme != "postgresql") {
		t.Fatal("PUSHBOY_TEST_DATABASE_URL must be a PostgreSQL URL")
	}

	ctx := t.Context()
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := pq.QuoteIdentifier("tenant_migration_" + uuid.NewString())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	params := databaseURL.Query()
	params.Set("search_path", schema)
	databaseURL.RawQuery = params.Encode()

	migrationDir, err := filepath.Abs("../../db/migrations/postgres")
	if err != nil {
		t.Fatal(err)
	}
	sourceURL := url.URL{Scheme: "file", Path: migrationDir}
	m, err := migrate.New(sourceURL.String(), databaseURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sourceErr, databaseErr := m.Close(); sourceErr != nil || databaseErr != nil {
			t.Errorf("close migration runner: %v", errors.Join(sourceErr, databaseErr))
		}
	})
	db, err := sql.Open("postgres", databaseURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return m, db
}

func TestPostgresTenantMigrationRollback(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(18); err != nil {
		t.Fatalf("apply migration 18: %v", err)
	}

	rollBack := func(from uint, blocked bool) {
		t.Helper()
		err := m.Steps(-1)
		if blocked {
			var migrationErr database.Error
			var postgresErr *pq.Error
			if !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &postgresErr) || postgresErr.Code != "55000" {
				t.Fatalf("rollback from %d with tenant data = %v", from, err)
			}
		} else if err != nil {
			t.Fatalf("rollback from %d with empty tables: %v", from, err)
		}
		if version, dirty, err := m.Version(); err != nil || version != from-1 || dirty != blocked {
			t.Fatalf("rollback from %d left version %d, dirty %t, error %v", from, version, dirty, err)
		}
	}

	tenant := Tenant{ID: uuid.New()}
	keyID := uuid.New()
	if _, err := db.ExecContext(ctx, `
		WITH app AS (INSERT INTO tenants (id, name) VALUES ($1, 'Rollback test') RETURNING id)
		INSERT INTO tenant_api_keys (id, tenant_id, secret_hash, scopes)
		SELECT $2, id, sha256('rollback key'), ARRAY['read'] FROM app`, tenant.ID, keyID); err != nil {
		t.Fatal(err)
	}
	priorUID := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenant_users (tenant_id, uid, kind) VALUES ($1, $2, 'identified')`, tenant.ID, priorUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_user_identities (tenant_id, user_uid, namespace, external_id)
		VALUES ($1, $2, 'accounts', 'account-42')`, tenant.ID, priorUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_topics (tenant_id, id, name) VALUES ($1, 'updates', 'Updates')`, tenant.ID); err != nil {
		t.Fatal(err)
	}

	if err := m.Migrate(19); err != nil {
		t.Fatalf("upgrade from migration 18 with existing tenant resources: %v", err)
	}
	if err := m.Migrate(20); err != nil {
		t.Fatalf("upgrade from migration 19 with existing tenant resources: %v", err)
	}
	var topicName string
	if err := db.QueryRowContext(ctx, `SELECT name FROM tenant_topics WHERE tenant_id = $1 AND id = 'updates'`, tenant.ID).Scan(&topicName); err != nil || topicName != "Updates" {
		t.Fatalf("historical tenant topic after migration 20 = %q, %v", topicName, err)
	}
	rollBack(20, false)
	if err := m.Migrate(20); err != nil {
		t.Fatalf("reapply migration 20: %v", err)
	}
	providerID := uuid.New()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO provider_configs (tenant_id, id, provider, environment, application_id,
			enabled, credential_version, credential_key_id, credential_nonce, credential_ciphertext)
		VALUES ($1, $2, 'apns', 'production', 'com.example.app', true, 1, 'test',
			decode(repeat('00', 12), 'hex'), decode(repeat('00', 16), 'hex'))`, tenant.ID, providerID); err != nil {
		t.Fatal(err)
	}
	rollBack(20, true)
	if err := m.Force(20); err != nil {
		t.Fatalf("restore recorded migration version 20: %v", err)
	}
	if err := m.Migrate(22); err != nil {
		t.Fatalf("apply installations and ownership migrations: %v", err)
	}
	deviceID := uuid.New()
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_devices (tenant_id, id, user_uid, origin)
		VALUES ($1, $2, $3, 'registered')`, tenant.ID, deviceID, priorUID); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(23); err != nil {
		t.Fatalf("upgrade from migration 22 with existing tenant data: %v", err)
	}
	var authFailed bool
	if err := db.QueryRowContext(ctx, `
		SELECT authorization_failed FROM provider_configs WHERE tenant_id = $1 AND id = $2`,
		tenant.ID, providerID).Scan(&authFailed); err != nil || authFailed {
		t.Fatalf("existing provider authorization flag = %t, %v", authFailed, err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id, channel_id, provisioning_id, state)
		VALUES ($1, 'upgrade-activity', 'updates', $2, 'upgrade-channel', $3, 'active')`, tenant.ID, providerID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(24); err != nil {
		t.Fatalf("apply scoped push registration migration: %v", err)
	}
	legacyTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	registrations := []struct {
		deviceID uuid.UUID
		versions []int
		exact    bool
	}{
		{deviceID, []int{1}, true},
		{uuid.New(), []int{2, 3}, true},
		{uuid.New(), []int{1, 3}, false},
	}
	for i, fixture := range registrations {
		if fixture.deviceID != deviceID {
			if _, err := db.ExecContext(ctx, `INSERT INTO tenant_devices(tenant_id, id, user_uid, origin) VALUES ($1,$2,$3,'registered')`, tenant.ID, fixture.deviceID, priorUID); err != nil {
				t.Fatal(err)
			}
		}
		for j, version := range fixture.versions {
			token := fmt.Sprintf("%02x%02x", i, j)
			fingerprint := sha256.Sum256([]byte(token))
			var supersededAt *time.Time
			if j+1 < len(fixture.versions) {
				supersededAt = &legacyTime
			}
			if _, err := db.ExecContext(ctx, `
                WITH op AS (
                    INSERT INTO tenant_push_registration_operations(tenant_id, device_id, operation_id, request_digest)
                    VALUES ($1, $2, gen_random_uuid(), $3)
                    RETURNING tenant_id, device_id, operation_id
                )
                INSERT INTO tokens(id, tenant_id, device_id, provider_config_id, registration_id, platform, token,
                    token_fingerprint, registration_version, registration_operation_id, created_at, superseded_at)
                SELECT gen_random_uuid()::text, tenant_id, device_id, $4, gen_random_uuid(), 'apns', $5,
                    $3, $6, operation_id, $7, $8 FROM op`,
				tenant.ID, fixture.deviceID, fingerprint[:], providerID, token, version, legacyTime, supersededAt); err != nil {
				t.Fatal(err)
			}
		}
	}

	if _, err := db.ExecContext(ctx, `
		INSERT INTO topics (id, name) VALUES ('pre-25-topic', 'Pre-25 topic')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO publish_jobs (id, topic_id, payload, status, total_count, success_count, failure_count, created_at, completed_at)
		VALUES ('pre-25-job', 'pre-25-topic', '{"title":"pre-25"}', 'COMPLETED', 2, 1, 1, $1, $1)`, legacyTime); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO delivery_receipts (id, job_id, token_id, status, status_reason, dispatched_at)
		VALUES ('pre-25-receipt', 'pre-25-job', 'pre-25-token', 'FAILED', 'legacy reason', $1)`, legacyTime); err != nil {
		t.Fatal(err)
	}
	checkPre25Rows := func() {
		t.Helper()
		var payloadTitle, jobStatus, receiptStatus, reason string
		var totalCount, successCount, failureCount int
		var createdAt, completedAt, dispatchedAt time.Time
		err := db.QueryRowContext(ctx, `
			SELECT j.payload->>'title', j.status, j.total_count, j.success_count, j.failure_count, j.created_at, j.completed_at,
			       r.status, r.status_reason, r.dispatched_at
			FROM publish_jobs j JOIN delivery_receipts r ON r.job_id = j.id
			WHERE j.id = 'pre-25-job' AND j.topic_id = 'pre-25-topic' AND r.id = 'pre-25-receipt' AND r.token_id = 'pre-25-token'`).
			Scan(&payloadTitle, &jobStatus, &totalCount, &successCount, &failureCount, &createdAt, &completedAt, &receiptStatus, &reason, &dispatchedAt)
		if err != nil || payloadTitle != "pre-25" || jobStatus != "COMPLETED" || totalCount != 2 || successCount != 1 || failureCount != 1 ||
			!createdAt.Equal(legacyTime) || !completedAt.Equal(legacyTime) || receiptStatus != "FAILED" || reason != "legacy reason" ||
			!dispatchedAt.Equal(legacyTime) {
			t.Fatalf("pre-25 rows did not survive migration: %v", err)
		}
	}
	if err := m.Migrate(25); err != nil {
		t.Fatalf("apply scoped push job migration: %v", err)
	}
	for _, fixture := range registrations {
		var confirmedAt time.Time
		err := db.QueryRowContext(ctx, `SELECT registration_confirmed_at FROM tokens
            WHERE tenant_id = $1 AND device_id = $2 AND superseded_at IS NULL`, tenant.ID, fixture.deviceID).Scan(&confirmedAt)
		if err != nil || (fixture.exact && !confirmedAt.Equal(legacyTime)) || (!fixture.exact && !confirmedAt.After(legacyTime)) {
			t.Fatalf("versions %v confirmation time = %v, err=%v", fixture.versions, confirmedAt, err)
		}
	}

	checkPre25Rows()
	const scopedJobID = "tenant-rollback-job"
	if _, err := db.ExecContext(ctx, `
		INSERT INTO publish_jobs (id, tenant_id, user_uid, payload, status, total_count, success_count, failure_count, created_at)
		VALUES ($1, $2, $3, '{}', 'QUEUED', 0, 0, 0, now())`, scopedJobID, tenant.ID, priorUID); err != nil {
		t.Fatalf("create job on historical database: %v", err)
	}
	rollBack(25, true)
	var jobUID uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT user_uid FROM publish_jobs WHERE tenant_id = $1 AND id = $2`, tenant.ID, scopedJobID).Scan(&jobUID); err != nil || jobUID != priorUID {
		t.Fatalf("job owner after blocked rollback = %s, %v", jobUID, err)
	}
	if err := m.Force(25); err != nil {
		t.Fatalf("restore recorded migration version 25: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM publish_jobs WHERE id = $1", scopedJobID); err != nil {
		t.Fatal(err)
	}
	rollBack(25, false)
	checkPre25Rows()
	if _, err := db.ExecContext(ctx, `
        WITH removed AS (DELETE FROM tokens WHERE tenant_id = $1 RETURNING registration_operation_id)
        DELETE FROM tenant_push_registration_operations WHERE operation_id IN (SELECT registration_operation_id FROM removed)`, tenant.ID); err != nil {
		t.Fatal(err)
	}

	rollBack(24, false)
	rollBack(23, true)
	var channelProviderID uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT provider_config_id FROM tenant_live_activity_channels WHERE tenant_id = $1 AND activity_id = 'upgrade-activity'`, tenant.ID).Scan(&channelProviderID); err != nil || channelProviderID != providerID {
		t.Fatalf("channel provider after blocked rollback = %s, %v", channelProviderID, err)
	}
	if err := m.Force(23); err != nil {
		t.Fatalf("restore recorded migration version 23: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM tenant_live_activity_channels WHERE tenant_id = $1 AND activity_id = 'upgrade-activity'`, tenant.ID); err != nil {
		t.Fatal(err)
	}
	rollBack(23, false)
	if res, err := db.ExecContext(ctx, "DELETE FROM tenant_devices WHERE tenant_id = $1", tenant.ID); err != nil {
		t.Fatal(err)
	} else if count, err := res.RowsAffected(); count != int64(len(registrations)) || err != nil {
		t.Fatalf("expected installations to survive migration and rollback, deleted %d rows: %v", count, err)
	}
	rollBack(22, false)
	rollBack(21, false)

	res, err := db.ExecContext(ctx, "DELETE FROM provider_configs WHERE tenant_id = $1", tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	removed, err := res.RowsAffected()
	if removed != 1 || err != nil {
		t.Fatalf("expected provider row to survive blocked rollback, deleted %d rows: %v", removed, err)
	}
	rollBack(20, false)

	var metadataAbsent bool
	err = db.QueryRowContext(ctx, `
		SELECT creation_request_id IS NULL AND creation_request_digest IS NULL
		FROM tenant_users WHERE tenant_id = $1 AND uid = $2`, tenant.ID, priorUID,
	).Scan(&metadataAbsent)
	if err != nil || !metadataAbsent {
		t.Fatalf("request metadata absent from pre-upgrade user = %t, %v", metadataAbsent, err)
	}
	rollBack(19, false)
	if err := m.Migrate(19); err != nil {
		t.Fatalf("reapply migration 19: %v", err)
	}
	requestID, createdUID := uuid.New(), uuid.New()
	digest := sha256.Sum256([]byte("anonymous"))
	if _, err := db.ExecContext(ctx, `
		INSERT INTO tenant_users (tenant_id, uid, kind, creation_request_id, creation_request_digest)
		VALUES ($1, $2, 'anonymous', $3, $4)`, tenant.ID, createdUID, requestID, digest[:]); err != nil {
		t.Fatal(err)
	}
	rollBack(19, true)
	var replayUID uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT uid FROM tenant_users WHERE tenant_id = $1 AND creation_request_id = $2 AND creation_request_digest = $3`, tenant.ID, requestID, digest[:]).Scan(&replayUID); err != nil || replayUID != createdUID {
		t.Fatalf("replay record after blocked rollback = %s, %v, want %s", replayUID, err, createdUID)
	}
	if err := m.Force(19); err != nil {
		t.Fatalf("restore recorded migration version 19: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM tenant_users WHERE tenant_id = $1 AND uid = $2`, tenant.ID, createdUID); err != nil {
		t.Fatal(err)
	}
	rollBack(19, false)
	rollBack(18, true)
	var rowsRemain bool
	err = db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tenant_users u
			JOIN tenant_user_identities i ON i.tenant_id = u.tenant_id AND i.user_uid = u.uid
			WHERE u.tenant_id = $1 AND u.uid = $2 AND u.kind = 'identified'
				AND i.namespace = 'accounts' AND i.external_id = 'account-42'
		) AND EXISTS (
			SELECT 1 FROM tenant_topics WHERE tenant_id = $1 AND id = 'updates' AND name = 'Updates'
		)
	`, tenant.ID, priorUID).Scan(&rowsRemain)
	if err != nil || !rowsRemain {
		t.Fatalf("tenant rows after blocked rollback = %t, error = %v", rowsRemain, err)
	}
	if err := m.Force(18); err != nil {
		t.Fatalf("restore recorded migration version 18: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM tenant_topics; DELETE FROM tenant_users"); err != nil {
		t.Fatalf("empty test resource tables: %v", err)
	}
	rollBack(18, false)
	var tablesRemain bool
	err = db.QueryRowContext(ctx, `
		SELECT to_regclass('tenant_users') IS NOT NULL OR to_regclass('tenant_user_identities') IS NOT NULL
			OR to_regclass('tenant_topics') IS NOT NULL
	`).Scan(&tablesRemain)
	if err != nil || tablesRemain {
		t.Fatalf("tenant resource tables after empty rollback = %t, error = %v", tablesRemain, err)
	}

	rollBack(17, true)
	var valid bool
	if err := db.QueryRowContext(ctx, `
		SELECT secret_hash = sha256('rollback key') AND scopes = ARRAY['read'] AND revoked_at IS NULL
		FROM tenant_api_keys WHERE tenant_id = $1 AND id = $2`, tenant.ID, keyID).Scan(&valid); err != nil || !valid {
		t.Fatalf("bootstrap key after blocked rollback = %t, %v", valid, err)
	}
	if err := m.Force(17); err != nil {
		t.Fatalf("restore recorded migration version 17: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM tenant_api_keys; DELETE FROM tenants"); err != nil {
		t.Fatalf("empty test tenant tables: %v", err)
	}
	rollBack(17, false)
	err = db.QueryRowContext(ctx, `
		SELECT to_regclass('tenants') IS NOT NULL OR to_regclass('tenant_api_keys') IS NOT NULL
	`).Scan(&tablesRemain)
	if err != nil || tablesRemain {
		t.Fatalf("tenant tables after empty rollback = %t, error = %v", tablesRemain, err)
	}
}

func TestPostgresResourceConsolidation(t *testing.T) {
	for _, from := range []uint{16, 25} {
		t.Run(fmt.Sprintf("from-%d", from), func(t *testing.T) {
			m, db := newTenantMigrationFixture(t)
			ctx := t.Context()
			if err := m.Migrate(from); err != nil {
				t.Fatalf("prepare source schema: %v", err)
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
					t.Fatalf("verification failed (%t, %v): %s", ok, err, query)
				}
			}
			exec(`
				INSERT INTO users (id, created_at) VALUES ('old:user', '2026-01-01Z');
				INSERT INTO topics (id, name) VALUES ('shared-topic', 'Shared Topic');
				INSERT INTO tokens (id, user_id, platform, token, created_at, is_deleted)
				VALUES ('old-push', 'old:user', 'apns', 'abcd', '2026-01-02Z', true);
				INSERT INTO user_topic_subscriptions (id, user_id, topic_id, created_at)
				VALUES ('old-push-membership', 'old:user', 'shared-topic', '2026-01-03Z');
				INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at, expires_at, invalidated_at)
				VALUES ('old-la', 'old:user', 'apns', 'update', 'efab', '2026-01-02Z', '2026-01-03Z', '2026-01-05Z', '2026-01-04Z');
				INSERT INTO live_activity_user_topic_subscriptions (id, user_id, topic_id, created_at)
				VALUES ('old-la-membership', 'old:user', 'shared-topic', '2026-01-04Z');
				INSERT INTO live_activity_channels (activity_id, topic_id, channel_id, created_at)
				VALUES ('shared-activity', 'shared-topic', 'provider-channel', '2026-01-02Z');
				INSERT INTO live_activity_jobs (id, activity_id, activity_type, topic_id, status, latest_payload, created_at, updated_at)
				VALUES ('old-la-job', 'shared-activity', 'event', 'shared-topic', 'ACTIVE', '{}', '2026-01-02Z', '2026-01-02Z');
				INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
				VALUES ('shared-activity', 'old-la', '2026-01-02Z', '2026-01-03Z');
			`)
			first, second := uuid.New(), uuid.New()
			sharedUID, secondOnlyUID, requestID, deviceID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
			firstRoute, secondRoute := uuid.New(), uuid.New()
			firstProvisioning, secondProvisioning := uuid.New(), uuid.New()
			if from == 25 {
				exec(`INSERT INTO tenants (id, name) VALUES ($1, 'first'), ($2, 'second')`, first, second)
				exec(`
					INSERT INTO tenant_users (tenant_id, uid, kind, created_at, creation_request_id, creation_request_digest)
					VALUES ($1, $3, 'identified', '2026-02-01Z', $4, decode(repeat('ab', 32), 'hex')),
					       ($2, $3, 'anonymous', '2026-02-01Z', $4, decode(repeat('cd', 32), 'hex'))`,
					first, second, sharedUID, requestID)
				exec(`INSERT INTO tenant_users (tenant_id, uid, kind) VALUES ($1, $2, 'anonymous')`, second, secondOnlyUID)
				exec(`INSERT INTO tenant_user_identities (tenant_id, user_uid, namespace, external_id)
				      VALUES ($1, $2, 'account', 'known-owner')`, first, sharedUID)
				exec(`INSERT INTO tenant_devices (tenant_id, id, user_uid, origin, ownership_version)
				      VALUES ($1, $2, $3, 'registered', 3)`, first, deviceID, sharedUID)
				exec(`INSERT INTO publish_jobs (id, tenant_id, user_uid, payload, status, total_count, success_count, failure_count, created_at)
				      VALUES ('scoped-job', $1, $2, '{}', 'QUEUED', 1, 0, 0, '2026-02-02Z')`, first, sharedUID)
				exec(`INSERT INTO delivery_receipts (id, job_id, token_id, status, tenant_id, device_id, ownership_version,
				           registration_id, registration_version, provider_config_id, credential_version)
				      VALUES ('scoped-receipt', 'scoped-job', 'snapshot-token', 'PENDING', $1, $2, 3, gen_random_uuid(), 2, $3, 1)`,
					first, deviceID, firstRoute)
				exec(`INSERT INTO tenant_topics (tenant_id, id, name) VALUES
				      ($1, 'shared-topic', 'Shared Topic'), ($2, 'shared-topic', 'Shared Topic'), ($2, 'second-only', 'Second Only')`, first, second)
				exec(`INSERT INTO provider_configs (tenant_id, id, provider, environment, application_id, enabled,
				           credential_version, credential_key_id, credential_nonce, credential_ciphertext)
				      SELECT tenant_id, route_id, 'apns', 'production', 'com.example.app', true, 1, 'test',
				             decode(repeat('00', 12), 'hex'), decode(repeat('00', 16), 'hex')
				      FROM (VALUES ($1::uuid, $2::uuid), ($3::uuid, $4::uuid)) AS routes(tenant_id, route_id)`,
					first, firstRoute, second, secondRoute)
				exec(`INSERT INTO tenant_live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id,
				           channel_id, provisioning_id, state, deletion_attempt, created_at)
				      VALUES ($1, 'shared-activity', 'shared-topic', $2, 'provider-channel', $3, 'active', 0, '2026-02-03Z'),
				             ($4, 'shared-activity', 'shared-topic', $5, 'provider-channel', $6, 'deleting', 2, '2026-02-04Z'),
				             ($4, 'uncertain', 'shared-topic', $5, NULL, gen_random_uuid(), 'ambiguous', 0, '2026-02-04Z'),
				             ($4, 'starting', 'shared-topic', $5, NULL, gen_random_uuid(), 'provisioning', 0, '2026-02-04Z')`,
					first, firstRoute, firstProvisioning, second, secondRoute, secondProvisioning)
			}
			if err := m.Migrate(26); err != nil {
				t.Fatalf("consolidate resources: %v", err)
			}
			verify(`SELECT to_regclass('tenant_users') IS NULL AND to_regclass('tenant_topics') IS NULL
			        AND to_regclass('tenant_live_activity_channels') IS NULL`)
			verify(`SELECT EXISTS (
				SELECT 1 FROM users u
				JOIN tokens p ON p.user_id = u.id
				JOIN user_topic_subscriptions normal ON normal.user_id = u.id
				JOIN live_activity_user_topic_subscriptions la ON la.user_id = u.id AND la.topic_id = normal.topic_id
				JOIN live_activity_tokens lat ON lat.user_id = u.id
				JOIN live_activity_token_activities a ON a.token_id = lat.id
				JOIN live_activity_channels c ON c.activity_id = a.activity_id AND c.topic_id = la.topic_id
				JOIN live_activity_jobs j ON j.activity_id = c.activity_id AND j.topic_id = c.topic_id
				JOIN topics t ON t.legacy_id = c.topic_id
				WHERE u.id = 'old:user' AND u.tenant_id IS NULL AND u.uid IS NULL AND t.tenant_id IS NULL
				  AND p.id = 'old-push' AND p.tenant_id IS NULL AND p.device_id IS NULL AND p.is_deleted
				  AND normal.created_at = '2026-01-03Z' AND la.created_at = '2026-01-04Z'
				  AND lat.invalidated_at = '2026-01-04Z' AND lat.expires_at = '2026-01-05Z'
				  AND c.tenant_id IS NULL AND c.provider_config_id IS NULL
				  AND c.channel_id = 'provider-channel' AND c.created_at = '2026-01-02Z'
				  AND j.id = 'old-la-job' AND j.status = 'ACTIVE'
			)`)
			if from == 16 {
				verify(`SELECT (SELECT count(*) FROM users) = 1 AND (SELECT count(*) FROM topics) = 1
				        AND (SELECT count(*) FROM live_activity_channels) = 1
				        AND NOT EXISTS (SELECT 1 FROM tenants)`)
				return
			}

			verify(`SELECT (SELECT count(*) FROM users
			                 WHERE uid = $1 AND tenant_id IN ($2, $3) AND id IS NULL AND creation_request_id = $4) = 2
			        AND (SELECT count(*) FROM topics
			             WHERE tenant_id IN ($2, $3) AND id = 'shared-topic' AND name = 'Shared Topic' AND legacy_id IS NULL) = 2
			        AND EXISTS (
			             SELECT 1 FROM users u
			             JOIN tenant_user_identities i ON i.tenant_id = u.tenant_id AND i.user_uid = u.uid
			             JOIN tenant_devices d ON d.tenant_id = u.tenant_id AND d.user_uid = u.uid
			             JOIN publish_jobs j ON j.tenant_id = u.tenant_id AND j.user_uid = u.uid
			             JOIN delivery_receipts r ON r.tenant_id = j.tenant_id AND r.job_id = j.id AND r.device_id = d.id
			             WHERE u.tenant_id = $2 AND u.uid = $1 AND u.kind = 'identified' AND u.created_at = '2026-02-01Z'
			               AND u.creation_request_digest = decode(repeat('ab', 32), 'hex') AND i.external_id = 'known-owner'
			               AND d.ownership_version = 3 AND r.ownership_version = 3 AND r.registration_version = 2
			               AND r.id = 'scoped-receipt' AND r.status = 'PENDING' AND r.dispatched_at IS NULL
			        )`, sharedUID, first, second, requestID)
			verify(`SELECT EXISTS (
			             SELECT 1 FROM live_activity_channels WHERE tenant_id = $1 AND activity_id = 'shared-activity'
			               AND provider_config_id = $2 AND provisioning_id = $3 AND state = 'active'
			               AND topic_id = 'shared-topic' AND channel_id = 'provider-channel' AND created_at = '2026-02-03Z'
			         ) AND EXISTS (
			             SELECT 1 FROM live_activity_channels WHERE tenant_id = $4 AND activity_id = 'shared-activity'
			               AND provider_config_id = $5 AND provisioning_id = $6 AND state = 'deleting' AND deletion_attempt = 2
			               AND topic_id = 'shared-topic' AND channel_id = 'provider-channel' AND created_at = '2026-02-04Z'
			         ) AND (SELECT count(*) FROM live_activity_channels WHERE tenant_id = $4 AND channel_id IS NULL
			                 AND state IN ('ambiguous', 'provisioning')) = 2`,
				first, firstRoute, firstProvisioning, second, secondRoute, secondProvisioning)

			exec(`INSERT INTO live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id, provisioning_id, state)
			      VALUES ($1, 'new-reservation', 'shared-topic', $2, gen_random_uuid(), 'provisioning')`, first, firstRoute)
			verify(`SELECT EXISTS (SELECT 1 FROM live_activity_channels WHERE tenant_id = $1 AND activity_id = 'new-reservation'
			           AND provider = 'apns' AND channel_id IS NULL AND deletion_attempt = 0 AND created_at IS NOT NULL)`, first)

			for _, statement := range []struct {
				query string
				args  []any
			}{
				{`INSERT INTO tenant_devices (tenant_id, id, user_uid, origin) VALUES ($1, gen_random_uuid(), $2, 'registered')`,
					[]any{first, secondOnlyUID}},
				{`INSERT INTO user_topic_subscriptions (id, user_id, topic_id, created_at)
				  VALUES ('unscoped-to-scoped', 'old:user', 'second-only', now())`, nil},
				{`INSERT INTO live_activity_channels (activity_id, topic_id, channel_id, created_at)
				  VALUES ('unscoped-channel', 'second-only', 'unscoped-provider-channel', now())`, nil},
				{`INSERT INTO live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id, provisioning_id, state, created_at)
				  VALUES ($1, 'wrong-topic', 'second-only', $2, gen_random_uuid(), 'provisioning', now())`, []any{first, firstRoute}},
				{`INSERT INTO live_activity_channels (tenant_id, activity_id, topic_id, provider_config_id, provisioning_id, state, created_at)
				  VALUES ($1, 'wrong-route', 'shared-topic', $2, gen_random_uuid(), 'provisioning', now())`, []any{first, secondRoute}},
			} {
				_, err := db.ExecContext(ctx, statement.query, statement.args...)
				var pgErr *pq.Error
				if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
					t.Fatalf("cross-scope reference = %v, want foreign-key violation: %s", err, statement.query)
				}
			}

			var migrationErr database.Error
			var pgErr *pq.Error
			if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
				t.Fatalf("consolidation downgrade = %v, want explicit rollback guard", err)
			}
			verify(`SELECT (SELECT count(*) FROM users WHERE uid = $1) = 2
			        AND (SELECT count(*) FROM live_activity_channels WHERE activity_id = 'shared-activity') = 3`, sharedUID)
		})
	}
}

func TestPostgresPushRegistrationInvalidationMigration(t *testing.T) {
	ctx := t.Context()
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(28); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'registration migration')`, tenant); err != nil {
		t.Fatal(err)
	}
	deviceID := uuid.New()
	if _, err := db.ExecContext(ctx, `
		WITH owner AS (INSERT INTO users (tenant_id, uid, kind) VALUES ($1, gen_random_uuid(), 'anonymous') RETURNING uid)
		INSERT INTO tenant_devices (tenant_id, id, user_uid, origin) SELECT $1, $2, uid, 'registered' FROM owner`, tenant, deviceID); err != nil {
		t.Fatal(err)
	}
	provider := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	registrationID := uuid.New()
	const endpoint = "historical-endpoint"
	operationID := uuid.New()
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s\x00%s", uuid.Nil, 0, provider, endpoint))
	fingerprint := sha256.Sum256([]byte(endpoint))
	confirmedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `
		WITH op AS (
			INSERT INTO tenant_push_registration_operations (tenant_id, device_id, operation_id, request_digest)
			VALUES ($1, $2, $8, $9) RETURNING tenant_id, device_id, operation_id
		)
		INSERT INTO tokens (id, tenant_id, device_id, provider_config_id, registration_id, platform, token,
		    token_fingerprint, registration_version, registration_operation_id, created_at, registration_confirmed_at, is_deleted)
		SELECT gen_random_uuid()::text, tenant_id, device_id, $3, $4, 'fcm', $6,
		    $7, 1, operation_id, $5, $5, TRUE FROM op`,
		tenant, deviceID, provider, registrationID, confirmedAt, endpoint, fingerprint[:], operationID, digest[:]); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(43); err != nil {
		t.Fatalf("upgrade populated migration 28: %v", err)
	}
	want := TenantPushRegistration{
		ID: registrationID, ProviderConfigID: provider, Provider: model.FCM, RegistrationVersion: 1, ConfirmedAt: confirmedAt,
	}
	if current, err := store.GetPushRegistration(ctx, tenant, deviceID); err != nil || current != want {
		t.Fatalf("historically invalid registration after upgrade: %+v, %v", current, err)
	}
	replay, err := store.RegisterPush(ctx, tenant, deviceID, TenantPushRegistrationChange{
		OperationID: operationID, ProviderConfigID: provider, Token: endpoint,
	})
	if err != nil || replay != want {
		t.Fatalf("historical registration replay after upgrade: %+v, %v", replay, err)
	}
	if err := m.Migrate(28); err != nil {
		t.Fatalf("rollback with unknown invalidation evidence: %v", err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatalf("reapply migration 29: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE tokens SET invalidated_at = statement_timestamp(), invalidation_reason = 'backend_request'
		WHERE tenant_id = $1 AND registration_id = $2`, tenant, registrationID); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("rollback with known invalidation evidence: %v", err)
	}
	if err := m.Force(29); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(43); err != nil {
		t.Fatal(err)
	}
	if current, err := store.GetPushRegistration(ctx, tenant, deviceID); err != nil ||
		current.Valid || current.InvalidationReason != "backend_request" || current.InvalidatedAt.IsZero() {
		t.Fatalf("invalidation evidence after blocked rollback: %+v, %v", current, err)
	}
}
