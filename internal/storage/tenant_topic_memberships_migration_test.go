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

	exec(`DELETE FROM topics WHERE tenant_id IS NULL AND id = 'shared-topic'`)
	verify(`SELECT NOT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE tenant_id IS NULL)
	    AND (SELECT count(*) FROM user_topic_subscriptions WHERE tenant_id IS NOT NULL) = 2`)

	var migrationErr database.Error
	var pgErr *pq.Error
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
	if err := m.Migrate(41); err != nil {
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
	if err := m.Steps(1); err != nil {
		t.Fatal(err)
	}
	check(32)
	subscribe(33, 64)
	check(64)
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
