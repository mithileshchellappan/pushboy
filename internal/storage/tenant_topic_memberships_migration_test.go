package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func TestPostgresTopicMembershipConsolidation(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	if err := m.Migrate(29); err != nil {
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
		INSERT INTO users (id) VALUES ('normal'), ('both'), ('la');
		INSERT INTO topics (id, name) VALUES ('shared-topic', 'Shared Topic');
		INSERT INTO user_topic_subscriptions (id, user_id, topic_id, created_at) VALUES
		    ('historical-id', 'normal', 'shared-topic', '2026-01-03T03:04:05.123456+01:00'),
		    ('normal-overlap-id', 'both', 'shared-topic', '2026-01-04Z');
		INSERT INTO live_activity_user_topic_subscriptions (id, user_id, topic_id, created_at) VALUES
		    ('historical-id', 'la', 'shared-topic', '2026-01-05Z'),
		    ('la-overlap-id', 'both', 'shared-topic', '2026-01-06Z');

	`)
	first, second := uuid.New(), uuid.New()
	sharedUID, secondUID := uuid.New(), uuid.New()
	exec(`INSERT INTO tenants (id, name) VALUES ($1, 'First'), ($2, 'Second')`, first, second)
	exec(`INSERT INTO users (tenant_id, uid, kind) VALUES ($1, $3, 'anonymous'), ($2, $3, 'anonymous'), ($2, $4, 'anonymous')`,
		first, second, sharedUID, secondUID)
	exec(`INSERT INTO topics (tenant_id, id, name) VALUES
		($1, 'shared-topic', 'Shared Topic'), ($2, 'shared-topic', 'Shared Topic'), ($2, 'second-only', 'Second Only')`, first, second)

	if err := m.Migrate(30); err != nil {
		t.Fatalf("consolidate memberships: %v", err)
	}
	verify(`SELECT to_regclass('live_activity_user_topic_subscriptions') IS NULL
		AND (SELECT count(*) FROM user_topic_subscriptions) = 3
		AND NOT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE tenant_id IS NOT NULL OR user_uid IS NOT NULL)
		AND EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'normal' AND topic_id = 'shared-topic'
		    AND legacy_normal_subscription_id = 'historical-id' AND normal_subscribed_at = '2026-01-03T02:04:05.123456Z'
		    AND legacy_la_subscription_id IS NULL AND la_subscribed_at IS NULL)
		AND EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'both' AND topic_id = 'shared-topic'
		    AND legacy_normal_subscription_id = 'normal-overlap-id' AND normal_subscribed_at = '2026-01-04Z'
		    AND legacy_la_subscription_id = 'la-overlap-id' AND la_subscribed_at = '2026-01-06Z')
		AND EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'la' AND topic_id = 'shared-topic'
		    AND legacy_normal_subscription_id IS NULL AND normal_subscribed_at IS NULL
		    AND legacy_la_subscription_id = 'historical-id' AND la_subscribed_at = '2026-01-05Z')`)
	if err := m.Steps(-1); err != nil {
		t.Fatalf("roll back memberships: %v", err)
	}
	verify(`SELECT (SELECT count(*) FROM user_topic_subscriptions
		WHERE topic_id = 'shared-topic' AND (id, user_id, created_at) IN (
		    ('historical-id', 'normal', TIMESTAMPTZ '2026-01-03T02:04:05.123456Z'),
		    ('normal-overlap-id', 'both', TIMESTAMPTZ '2026-01-04Z'))) = 2
		AND (SELECT count(*) FROM live_activity_user_topic_subscriptions
		WHERE topic_id = 'shared-topic' AND (id, user_id, created_at) IN (
		    ('historical-id', 'la', TIMESTAMPTZ '2026-01-05Z'),
		    ('la-overlap-id', 'both', TIMESTAMPTZ '2026-01-06Z'))) = 2`)
	if err := m.Migrate(30); err != nil {
		t.Fatalf("reapply membership migration: %v", err)
	}

	const insert = `INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, la_subscribed_at)
		VALUES ($1, $2, $3, $4, $5)`
	now := time.Now().UTC()
	exec(insert, first, sharedUID, "shared-topic", now, now)
	exec(insert, second, sharedUID, "shared-topic", now, nil)
	for _, test := range []struct {
		query string
		code  string
		args  []any
	}{
		{insert, "23505", []any{first, sharedUID, "shared-topic", now, nil}},
		{insert, "23503", []any{first, secondUID, "shared-topic", now, nil}},
		{insert, "23503", []any{first, sharedUID, "second-only", now, nil}},
		{insert, "23514", []any{second, secondUID, "second-only", nil, nil}},
		{`INSERT INTO user_topic_subscriptions (user_id, topic_id, legacy_normal_subscription_id, normal_subscribed_at)
		  VALUES ('both', 'second-only', 'legacy-to-tenant', now())`, "23503", nil},
	} {
		var pgErr *pq.Error
		_, err := db.ExecContext(ctx, test.query, test.args...)
		if !errors.As(err, &pgErr) || string(pgErr.Code) != test.code {
			t.Fatalf("bad membership SQLSTATE = %v, want %s: %s", err, test.code, test.query)
		}
	}

	if err := m.Migrate(43); err != nil {
		t.Fatal(err)
	}
	var normalID, laID uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT normal_membership_id, la_membership_id
		FROM user_topic_subscriptions WHERE tenant_id = $1 AND user_uid = $2 AND topic_id = 'shared-topic'`,
		first, sharedUID).Scan(&normalID, &laID); err != nil {
		t.Fatal(err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	verify(`SELECT count(*) = 5 AND count(legacy_topic_id) = 3
		AND bool_and((tenant_id IS NULL) = (legacy_topic_id IS NOT NULL))
		FROM user_topic_subscriptions`)
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	verify(`SELECT count(legacy_normal_topic_id) = 2 AND count(legacy_la_topic_id) = 2
		AND bool_and((legacy_normal_topic_id IS NOT NULL) = (tenant_id IS NULL AND normal_subscribed_at IS NOT NULL))
		AND bool_and((legacy_la_topic_id IS NOT NULL) = (tenant_id IS NULL AND la_subscribed_at IS NOT NULL))
		FROM user_topic_subscriptions`)
	if err := m.Migrate(45); err != nil {
		t.Fatal(err)
	}
	var pgErr *pq.Error
	for _, query := range []string{
		`UPDATE user_topic_subscriptions SET user_id = 'normal' WHERE user_id = 'both'`,
		`UPDATE user_topic_subscriptions SET legacy_normal_subscription_id = 'historical-id' WHERE user_id = 'both'`,
		`UPDATE user_topic_subscriptions SET legacy_la_subscription_id = 'historical-id' WHERE user_id = 'both'`,
	} {
		if _, err := db.ExecContext(ctx, query); !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			t.Fatalf("expected duplicate key for %s, got %v", query, err)
		}
	}
	_, err := db.ExecContext(ctx, `INSERT INTO user_topic_subscriptions
		(user_id, topic_id, legacy_la_subscription_id, la_subscribed_at)
		VALUES ('la', 'second-only', 'unassigned', now())`)
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("unassigned membership in tenant topic = %v", err)
	}

	exec(`DELETE FROM topics WHERE tenant_id IS NULL AND id = 'shared-topic'`)
	verify(`SELECT count(*) = 2
		AND count(*) FILTER (WHERE tenant_id = $1 AND normal_membership_id = $3 AND la_membership_id = $4
			AND normal_subscribed_at = $5 AND la_subscribed_at = $5) = 1
		AND count(*) FILTER (WHERE tenant_id = $2 AND normal_subscribed_at = $5 AND la_subscribed_at IS NULL) = 1
		FROM user_topic_subscriptions WHERE user_uid = $6`, first, second, normalID, laID, now, sharedUID)
	verify(`SELECT NOT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE tenant_id IS NULL)`)
	if err := m.Migrate(30); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("rollback with tenant memberships = %v", err)
	}
	verify(`SELECT (SELECT count(*) FROM user_topic_subscriptions WHERE tenant_id IS NOT NULL) = 2
	    AND to_regclass('live_activity_user_topic_subscriptions') IS NULL`)
}

func TestPostgresTopicSubscriberCountMigration(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	ctx := t.Context()
	store := &PostgresStore{db: db}
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	tenant := createTenantResourceTestTenant(t, store)
	if _, err := store.CreateTenantTopic(ctx, tenant, "alerts", "Alerts"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id) VALUES ('legacy');
		INSERT INTO topics (id, name) VALUES ('alerts', 'Legacy alerts');
		INSERT INTO user_topic_subscriptions (user_id, topic_id, legacy_normal_subscription_id, normal_subscribed_at)
		VALUES ('legacy', 'alerts', 'subscription', now());
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (tenant_id, uid, kind)
		SELECT $1, lpad(to_hex(n), 32, '0')::uuid, 'anonymous' FROM generate_series(1, 64) n`, tenant); err != nil {
		t.Fatal(err)
	}
	subscribe := func(start, end int) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO user_topic_subscriptions (tenant_id, user_uid, topic_id, normal_subscribed_at, normal_membership_id)
			SELECT $1, lpad(to_hex(n), 32, '0')::uuid, 'alerts', now(), gen_random_uuid()
			FROM generate_series($2::int, $3::int) n`, tenant, start, end); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want int64) {
		t.Helper()
		topic, err := store.GetTenantTopic(ctx, tenant, "alerts")
		if err != nil || topic.NormalSubscriberCount != want {
			t.Fatalf("subscriber count = %d, want %d: %v", topic.NormalSubscriberCount, want, err)
		}
	}

	subscribe(1, 32)
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	var pid int
	if err := writer.QueryRowContext(ctx, `UPDATE topics SET name = 'renamed' WHERE tenant_id = $1 AND id = 'alerts' RETURNING pg_backend_pid()`, tenant).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	migrated := make(chan error, 1)
	go func() { migrated <- m.Steps(1) }()
	waitForPrivateLALock(t, ctx, db, pid)
	_, lockErr := writer.ExecContext(ctx, `LOCK TABLE user_topic_subscriptions IN ROW EXCLUSIVE MODE NOWAIT`)
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-migrated; err != nil {
		t.Fatal(err)
	}
	if lockErr != nil {
		t.Fatalf("migration blocked membership writes before locking topics: %v", lockErr)
	}
	check(32)
	subscribe(33, 64)
	check(64)
	var shards int
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FROM topic_subscriber_counts WHERE tenant_id = $1 AND topic_id = 'alerts' AND subscribers = 4
	`, tenant).Scan(&shards); err != nil || shards != 16 {
		t.Fatalf("shards with four subscribers = %d, want 16: %v", shards, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM users WHERE tenant_id = $1 AND uid::text LIKE '%0'`, tenant); err != nil {
		t.Fatal(err)
	}
	check(60)
	if err := m.Steps(-1); err != nil {
		t.Fatal(err)
	}
	var dropped bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('topic_subscriber_counts') IS NULL`).Scan(&dropped); err != nil || !dropped {
		t.Fatalf("subscriber counts not removed on rollback: %v", err)
	}
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	check(60)
	if err := store.DeleteTenantTopic(ctx, tenant, "alerts"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantTopic(ctx, tenant, "alerts", "Alerts"); err != nil {
		t.Fatal(err)
	}
	check(0)
}
