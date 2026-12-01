package storage

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/model"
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
		INSERT INTO tokens (id, user_id, platform, token, created_at) VALUES
		    ('push-normal', 'normal', 'apns', 'push-normal', now()),
		    ('push-both', 'both', 'apns', 'push-both', now()),
		    ('push-la', 'la', 'apns', 'push-la', now());
		INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at) VALUES
		    ('la-normal', 'normal', 'apns', 'start', 'la-normal', now(), now()),
		    ('la-both', 'both', 'apns', 'start', 'la-both', now(), now()),
		    ('la-la', 'la', 'apns', 'start', 'la-la', now(), now());
		INSERT INTO publish_jobs (id, topic_id, payload, status, total_count, success_count, failure_count, created_at, scheduled_at) VALUES
		    ('before', 'shared-topic', '{}', 'COMPLETED', 0, 0, 0, '2026-01-03Z', NULL),
		    ('on-boundary', 'shared-topic', '{}', 'COMPLETED', 0, 0, 0, '2026-01-03Z', '2026-01-04Z');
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

	store := &PostgresStore{db: db}
	push, err := store.GetTokenBatchForTopic(ctx, "shared-topic", "", 10)
	if err != nil || len(push.Tokens) != 2 || push.Tokens[0].ID != "push-both" || push.Tokens[1].ID != "push-normal" {
		t.Fatalf("normal tokens = %+v, %v", push, err)
	}
	laPager := &postgresLATokenPager{store: store, scope: liveActivityFanoutScope{topicID: "shared-topic", action: model.LiveActivityActionStart}}
	la, err := laPager.Next(ctx, "", 10)
	if err != nil || len(la.Tokens) != 2 || la.Tokens[0].ID != "la-both" || la.Tokens[1].ID != "la-la" {
		t.Fatalf("LA tokens = %+v, %v", la, err)
	}
	if count, err := store.GetTopicSubscriberCount(ctx, "shared-topic"); err != nil || count != 2 {
		t.Fatalf("legacy subscriber count = %d, %v", count, err)
	}
	boundary := time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC)
	subs, err := store.GetUserSubscriptions(ctx, "both")
	if err != nil || len(subs) != 1 || subs[0].ID != "normal-overlap-id" || !subs[0].CreatedAt.Equal(boundary) {
		t.Fatalf("legacy subscriptions = %+v, %v", subs, err)
	}
	for user, want := range map[string][]string{"both": {"on-boundary"}, "la": nil} {
		jobs, err := store.ListUserNotifications(ctx, user, NotificationListQuery{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, job := range jobs {
			ids = append(ids, job.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("legacy notifications for %q = %v, want %v", user, ids, want)
		}
	}

	exec(`
		INSERT INTO publish_jobs (id, topic_id, user_id, payload, status, total_count, success_count, failure_count, created_at, scheduled_at) VALUES
			('filtered-direct', NULL, 'both', '{}', 'FAILED', 0, 0, 0, '2026-01-08Z', NULL),
			('filtered-topic', 'shared-topic', NULL, '{}', 'FAILED', 0, 0, 0, '2026-01-08Z', NULL),
			('tie-d', NULL, 'both', '{}', 'COMPLETED', 0, 0, 0, '2026-01-05Z', '2026-01-06Z'),
			('tie-c', 'shared-topic', NULL, '{}', 'COMPLETED', 0, 0, 0, '2026-01-07Z', '2026-01-06Z'),
			('tie-b', NULL, 'both', '{}', 'COMPLETED', 0, 0, 0, '2026-01-06Z', NULL),
			('tie-a', 'shared-topic', NULL, '{}', 'COMPLETED', 0, 0, 0, '2026-01-06Z', NULL);
	`)
	page := NotificationListQuery{Limit: 1, Status: model.NotificationJobStatusCompleted}
	for _, want := range []string{"tie-d", "tie-c", "tie-b", "tie-a", "on-boundary"} {
		jobs, err := store.ListUserNotifications(ctx, "both", page)
		if err != nil || len(jobs) != 1 || jobs[0].ID != want {
			t.Fatalf("legacy notification page after %q = %+v, %v, want %q", page.Cursor.ID, jobs, err, want)
		}
		at := jobs[0].CreatedAt
		if jobs[0].ScheduledAt != nil {
			at = *jobs[0].ScheduledAt
		}
		page.Cursor = PageCursor{SortValue: at, ID: jobs[0].ID}
	}

	if err := store.UnsubscribeUserFromTopic(ctx, "both", "shared-topic"); err != nil {
		t.Fatal(err)
	}
	if err := store.UnsubscribeUserFromTopic(ctx, "both", "shared-topic"); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("repeat legacy normal unsubscribe = %v", err)
	}
	legacyLAAt := time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC)
	refreshed, err := store.SubscribeUserToLATopic(ctx, &LiveActivityUserTopicSubscription{
		ID: "new-la-id", UserID: "both", TopicID: "shared-topic", CreatedAt: legacyLAAt.Add(time.Hour),
	})
	if err != nil || refreshed.ID != "la-overlap-id" || !refreshed.CreatedAt.Equal(legacyLAAt) {
		t.Fatalf("legacy LA subscription after normal unsubscribe = %+v, %v", refreshed, err)
	}
	normal, err := store.SubscribeUserToTopic(ctx, &UserTopicSubscription{UserID: "both", TopicID: "shared-topic"})
	if err != nil || normal.ID != "sub:both:shared-topic" {
		t.Fatalf("legacy normal resubscribe = %+v, %v", normal, err)
	}
	if _, err := store.SubscribeUserToTopic(ctx, &UserTopicSubscription{UserID: "both", TopicID: "shared-topic"}); !errors.Is(err, Errors.AlreadyExists) {
		t.Fatalf("repeat legacy normal subscribe = %v", err)
	}
	verify(`SELECT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'both'
	    AND legacy_normal_subscription_id = 'sub:both:shared-topic' AND normal_subscribed_at IS NOT NULL
	    AND legacy_la_subscription_id = 'la-overlap-id' AND la_subscribed_at = $1)`, legacyLAAt)
	if err := store.UnsubscribeUserFromTopic(ctx, "normal", "shared-topic"); err != nil {
		t.Fatal(err)
	}
	verify(`SELECT NOT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'normal')`)

	if _, err := store.SubscribeUserToTopic(ctx, &UserTopicSubscription{UserID: "normal", TopicID: "shared-topic"}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		results <- store.UnsubscribeUserFromTopic(ctx, "normal", "shared-topic")
	}()
	go func() {
		<-start
		_, err := store.SubscribeUserToLATopic(ctx, &LiveActivityUserTopicSubscription{
			ID: "new-la-id", UserID: "normal", TopicID: "shared-topic", CreatedAt: boundary,
		})
		results <- err
	}()
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Errorf("concurrent legacy lane change: %v", err)
		}
	}
	verify(`SELECT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'normal'
	    AND normal_subscribed_at IS NULL AND legacy_normal_subscription_id IS NULL
	    AND legacy_la_subscription_id = 'new-la-id' AND la_subscribed_at = $1)`, boundary)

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
