package storage

import (
	"errors"
	"os"
	"testing"
)

func TestPostgresLegacyUpgradeToLatest(t *testing.T) {
	const releaseVersion = 16
	t.Run("empty", func(t *testing.T) {
		m, _ := newTenantMigrationFixture(t)
		if err := m.Up(); err != nil {
			t.Fatalf("apply migrations to empty database: %v", err)
		}
		version, dirty, err := m.Version()
		if err != nil || dirty || version <= releaseVersion {
			t.Fatalf("fresh migration version = %d, dirty = %t, error = %v", version, dirty, err)
		}
	})

	t.Run("populated", func(t *testing.T) {
		const consolidationVersion = 30
		m, db := newTenantMigrationFixture(t)
		if err := m.Migrate(releaseVersion); err != nil {
			t.Fatalf("prepare release schema: %v", err)
		}
		ctx := t.Context()
		_, err := db.ExecContext(ctx, `
			INSERT INTO users (id, created_at) VALUES ('old:user', '2026-01-01Z');
			INSERT INTO topics (id, name) VALUES ('both', 'Both'), ('normal', 'Normal'), ('la', 'Live Activity');
			INSERT INTO tokens (id, user_id, platform, token, created_at, is_deleted) VALUES
			    ('old-push', 'old:user', 'fcm', 'shared-provider-token', '2026-01-02Z', false),
			    ('dead-push', 'old:user', 'apns', 'aabb', '2026-01-03Z', true);
			INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at,
			    expires_at, invalidated_at, supports_broadcast_channels) VALUES
			    ('shared-provider-token', 'old:user', 'fcm', 'update', 'shared-provider-token',
			        '2026-01-02Z', '2026-01-03Z', '2026-02-01Z', NULL, false),
			    ('start-token', 'old:user', 'apns', 'start', 'eeff', '2026-01-02Z', '2026-01-03Z', NULL, NULL, true),
			    ('dead-la', 'old:user', 'apns', 'update', 'ccdd', '2026-01-02Z', '2026-01-03Z',
			        '2026-01-06Z', '2026-01-04Z', false);
			INSERT INTO user_topic_subscriptions (id, user_id, topic_id, created_at) VALUES
			    ('normal-both', 'old:user', 'both', '2026-01-03Z'),
			    ('normal-only', 'old:user', 'normal', '2026-01-05Z');
			INSERT INTO live_activity_user_topic_subscriptions (id, user_id, topic_id, created_at) VALUES
			    ('la-both', 'old:user', 'both', '2026-01-04Z'),
			    ('la-only', 'old:user', 'la', '2026-01-08Z');
			INSERT INTO publish_jobs (id, topic_id, user_id, payload, status, total_count,
			    success_count, failure_count, created_at, scheduled_at, completed_at) VALUES
			    ('sent-push', 'both', NULL, '{"title":"title","body":"body","event":"old"}', 'COMPLETED', 2, 1, 1,
			        '2026-01-03Z', NULL, '2026-01-04Z'),
			    ('scheduled-push', NULL, 'old:user', '{"title":"upcoming","event":"next"}', 'SCHEDULED', 0, 0, 0,
			        '2026-01-04Z', '2026-02-01Z', NULL);
			INSERT INTO delivery_receipts (id, job_id, token_id, status, status_reason, dispatched_at) VALUES
			    ('sent-receipt', 'sent-push', 'old-push', 'SUCCESS', NULL, '2026-01-04Z'),
			    ('dead-receipt', 'sent-push', 'dead-push', 'FAILED', 'Unregistered', '2026-01-04Z');
			INSERT INTO live_activity_jobs (id, activity_id, activity_type, topic_id, status, latest_payload,
			    options, created_at, updated_at, expires_at) VALUES
			    ('old-la-job', 'old-activity', 'event', 'both', 'ACTIVE', '{"score":2}', '{"priority":10}',
			        '2026-01-02Z', '2026-01-04Z', '2026-02-01Z');
			INSERT INTO live_activity_dispatches (id, live_activity_job_id, action, payload, status, total_count,
			    success_count, failure_count, created_at, completed_at) VALUES
			    ('sent-start', 'old-la-job', 'start', '{"score":1}', 'COMPLETED', 1, 1, 0,
			        '2026-01-02Z', '2026-01-03Z'),
			    ('queued-update', 'old-la-job', 'update', '{"score":2}', 'QUEUED', 0, 0, 0, '2026-01-04Z', NULL);
			INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at) VALUES
			    ('old-activity', 'shared-provider-token', '2026-01-02Z', '2026-01-03Z'),
			    ('old-activity', 'dead-la', '2026-01-02Z', '2026-01-03Z');
			INSERT INTO live_activity_channels (activity_id, topic_id, channel_id, created_at)
			VALUES ('old-activity', 'both', 'provider-channel', '2026-01-02Z');
		`)
		if err != nil {
			t.Fatalf("seed release schema: %v", err)
		}

		checks := []struct {
			name   string
			before string
			after  string
		}{
			{name: "users", before: `SELECT id, created_at FROM users`},
			{name: "topics", before: `SELECT id, name FROM topics`},
			{name: "normal registrations", before: `SELECT id, user_id, platform, token, created_at, is_deleted FROM tokens`},
			{name: "Live Activity registrations", before: `SELECT id, user_id, platform, token_type, token, created_at,
			    last_seen_at, expires_at, invalidated_at, supports_broadcast_channels FROM live_activity_tokens`},
			{name: "normal topic eligibility",
				before: `SELECT id, user_id, topic_id, created_at FROM user_topic_subscriptions`,
				after: `SELECT legacy_normal_subscription_id AS id, user_id, topic_id, normal_subscribed_at AS created_at
				    FROM user_topic_subscriptions WHERE normal_subscribed_at IS NOT NULL`},
			{name: "Live Activity topic eligibility",
				before: `SELECT id, user_id, topic_id, created_at FROM live_activity_user_topic_subscriptions`,
				after: `SELECT legacy_la_subscription_id AS id, user_id, topic_id, la_subscribed_at AS created_at
				    FROM user_topic_subscriptions WHERE la_subscribed_at IS NOT NULL`},
			{name: "normal jobs", before: `SELECT id, topic_id, user_id, payload, status, total_count,
			    success_count, failure_count, created_at, scheduled_at, completed_at FROM publish_jobs`},
			{name: "delivery receipts", before: `SELECT id, job_id, token_id, status, status_reason, dispatched_at
			    FROM delivery_receipts`},
			{name: "Live Activity jobs", before: `SELECT id, activity_id, activity_type, user_id, topic_id, status,
			    latest_payload, options, created_at, updated_at, expires_at, closed_at FROM live_activity_jobs`},
			{name: "Live Activity dispatches", before: `SELECT id, live_activity_job_id, action, payload, options, status,
			    total_count, success_count, failure_count, created_at, completed_at FROM live_activity_dispatches`},
			{name: "Live Activity associations", before: `SELECT activity_id, token_id, created_at, last_seen_at
			    FROM live_activity_token_activities`},
			{name: "Live Activity channels", before: `SELECT activity_id, topic_id, channel_id, created_at
			    FROM live_activity_channels`},
		}
		snapshot := func(version uint, name, query string) string {
			t.Helper()
			var state string
			statement := `SELECT COALESCE(jsonb_agg(row_data ORDER BY row_data), '[]'::jsonb)::text
			    FROM (SELECT to_jsonb(legacy) AS row_data FROM (` + query + `) legacy) snapshot`
			if err := db.QueryRowContext(ctx, statement).Scan(&state); err != nil {
				t.Fatalf("read %s at version %d: %v", name, version, err)
			}
			return state
		}
		before := make(map[string]string, len(checks))
		for _, check := range checks {
			before[check.name] = snapshot(releaseVersion, check.name, check.before)
		}
		version := uint(releaseVersion)
		for {
			err := m.Steps(1)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				t.Fatalf("apply migration after version %d: %v", version, err)
			}
			nextVersion, dirty, err := m.Version()
			if err != nil || dirty || nextVersion <= version {
				t.Fatalf("migration after version %d left version = %d, dirty = %t, error = %v", version, nextVersion, dirty, err)
			}
			version = nextVersion
			for _, check := range checks {
				query := check.before
				if version >= consolidationVersion && check.after != "" {
					query = check.after
				}
				if got := snapshot(version, check.name, query); got != before[check.name] {
					t.Fatalf("version %d changed %s\nbefore: %s\nafter:  %s", version, check.name, before[check.name], got)
				}
			}
		}
		if version < consolidationVersion {
			t.Fatalf("upgrade stopped at version %d before consolidation at %d", version, consolidationVersion)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM users WHERE id = 'old:user'`); err != nil {
			t.Fatal(err)
		}
		var removed bool
		if err := db.QueryRowContext(ctx, `SELECT
			NOT EXISTS (SELECT 1 FROM tokens WHERE user_id = 'old:user')
			AND NOT EXISTS (SELECT 1 FROM live_activity_tokens WHERE user_id = 'old:user')
			AND NOT EXISTS (SELECT 1 FROM user_topic_subscriptions WHERE user_id = 'old:user')
			AND NOT EXISTS (SELECT 1 FROM publish_jobs WHERE id = 'scheduled-push')
			AND EXISTS (SELECT 1 FROM publish_jobs WHERE id = 'sent-push')`).Scan(&removed); err != nil || !removed {
			t.Fatalf("legacy user cascade = %t, %v", removed, err)
		}
	})
}
