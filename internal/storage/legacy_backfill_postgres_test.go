package storage

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func legacyBackfillFixture(t *testing.T) (*PostgresStore, uuid.UUID, uuid.UUID) {
	t.Helper()
	migration, db := newTenantMigrationFixture(t)
	if err := migration.Migrate(46); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := uuid.New()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO tenants (id, name) VALUES ($1, 'Backfill')`, tenant); err != nil {
		t.Fatal(err)
	}
	owner, err := store.CreateTenantUser(t.Context(), tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "legacy-owner"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(t.Context(), `
		INSERT INTO users (id, created_at) VALUES ('old:owner', '2026-01-01Z'), ('different:owner', '2026-01-01Z');
		INSERT INTO tokens (id, user_id, platform, token, created_at, is_deleted) VALUES
		    ('normal', 'old:owner', 'apns', 'AaBb', '2026-01-02Z', false),
		    ('dead-normal', 'old:owner', 'apns', 'ccdd', '2026-01-03Z', true),
		    ('unlisted-normal', 'old:owner', 'fcm', 'unlisted-push', '2026-01-04Z', false);
		INSERT INTO live_activity_tokens (id, user_id, platform, token_type, token, created_at, last_seen_at,
		    expires_at, invalidated_at, supports_broadcast_channels) VALUES
		    ('active-fcm-la', 'old:owner', 'fcm', 'update', 'active-fcm-la', '2026-01-02Z', '2026-01-03Z', NULL, NULL, false),
		    ('dead-fcm-la', 'old:owner', 'fcm', 'update', 'dead-fcm-la', '2026-01-02Z', '2026-01-03Z', '2026-03-04Z', '2026-02-01Z', false),
		    ('apns-la', 'old:owner', 'apns', 'start', 'eeff', '2026-01-02Z', '2026-01-03Z', NULL, NULL, true),
		    ('unlisted-la', 'old:owner', 'apns', 'update', '0102', '2026-01-02Z', '2026-01-03Z', NULL, NULL, false);
		INSERT INTO live_activity_token_activities (activity_id, token_id, created_at, last_seen_at)
		VALUES ('legacy-instance', 'active-fcm-la', '2026-01-02Z', '2026-01-03Z'),
		       ('previous-instance', 'dead-fcm-la', '2026-01-02Z', '2026-01-03Z');
		INSERT INTO topics (id, name) VALUES ('legacy-topic', 'Legacy topic');
		INSERT INTO user_topic_subscriptions (user_id, topic_id, legacy_normal_subscription_id,
		    legacy_la_subscription_id, normal_subscribed_at, la_subscribed_at)
		VALUES ('old:owner', 'legacy-topic', 'legacy-push-membership', 'legacy-la-membership', '2026-01-02Z', '2026-01-03Z');
		INSERT INTO publish_jobs (id, user_id, payload, status, total_count, success_count, failure_count, created_at, scheduled_at)
		VALUES ('legacy-job', 'old:owner', '{"title":"Scheduled legacy job"}', 'SCHEDULED', 1, 0, 0, '2026-01-02Z', '2027-01-01Z');
		INSERT INTO delivery_receipts (id, job_id, token_id, status, dispatched_at)
		VALUES ('historical-receipt', 'legacy-job', 'normal', 'SUCCESS', '2026-01-03Z');
		INSERT INTO live_activity_jobs (id, activity_id, activity_type, user_id, status, latest_payload, created_at, updated_at)
		VALUES ('legacy-la-job', 'legacy-instance', 'event', 'old:owner', 'ACTIVE', '{}', '2026-01-02Z', '2026-01-03Z');
		INSERT INTO live_activity_dispatches (id, live_activity_job_id, action, payload, status,
		    total_count, success_count, failure_count, created_at)
		VALUES ('legacy-dispatch', 'legacy-la-job', 'start', '{}', 'QUEUED', 0, 0, 0, '2026-01-02Z');
	`); err != nil {
		t.Fatal(err)
	}
	if err := migration.Up(); err != nil {
		t.Fatal(err)
	}
	return store, tenant, owner.UID
}

func legacyBackfillInput(records ...string) *csv.Reader {
	return csv.NewReader(strings.NewReader(strings.Join(records, "\n")))
}

func legacyBackfillRow(lane, id, legacyUser string, owner, route uuid.UUID) string {
	return strings.Join([]string{lane, id, legacyUser, owner.String(), route.String()}, ",")
}

func legacyBackfillSnapshot(t *testing.T, store *PostgresStore, registrations bool) string {
	t.Helper()
	query := `SELECT jsonb_build_array(
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM users row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM topics row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM user_topic_subscriptions row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM publish_jobs row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM delivery_receipts row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM live_activity_jobs row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM live_activity_dispatches row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM live_activity_token_activities row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM device_live_activity_settings row_data),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM devices row_data WHERE $1),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM push_registration_operations row_data WHERE $1),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM tokens row_data WHERE $1 OR id = 'unlisted-normal'),
	    (SELECT jsonb_agg(to_jsonb(row_data) ORDER BY to_jsonb(row_data)) FROM live_activity_tokens row_data WHERE $1 OR id = 'unlisted-la')
	)::text`
	var state string
	if err := store.db.QueryRowContext(t.Context(), query, registrations).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestPostgresLegacyBackfillPreservesHistoryAndClaimReplay(t *testing.T) {
	store, tenant, owner := legacyBackfillFixture(t)
	ctx := t.Context()
	apns := pushRegistrationTestProvider(t, store, tenant, model.APNS, "production", "com.test.backfill")
	fcm := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	records := []string{
		legacyBackfillRow("push", "normal", "old:owner", owner, apns),
		legacyBackfillRow("push", "dead-normal", "old:owner", owner, apns),
		legacyBackfillRow("live_activity", "active-fcm-la", "old:owner", owner, fcm),
		legacyBackfillRow("live_activity", "dead-fcm-la", "old:owner", owner, fcm),
		legacyBackfillRow("live_activity", "apns-la", "old:owner", owner, apns),
	}
	backfill := func(wantMapped, wantReplay int64) {
		t.Helper()
		mapped, replay, err := BackfillLegacyRegistrations(ctx, store.db, tenant, legacyBackfillInput(records...))
		if err != nil || mapped != wantMapped || replay != wantReplay {
			t.Fatalf("backfill = (%d, %d, %v), want (%d, %d, nil)", mapped, replay, err, wantMapped, wantReplay)
		}
	}
	before := legacyBackfillSnapshot(t, store, false)
	backfill(5, 0)
	if legacyBackfillSnapshot(t, store, false) != before {
		t.Fatal("backfill changed jobs, receipts, subscriptions, associations, consent, or unlisted registrations")
	}
	var pushID, laID uuid.UUID
	var valid bool
	err := store.db.QueryRowContext(ctx, `
		WITH registrations AS (
		    SELECT tenant_id, device_id, registration_version, registration_operation_id FROM tokens WHERE tenant_id IS NOT NULL
		    UNION ALL
		    SELECT tenant_id, device_id, registration_version, registration_operation_id FROM live_activity_tokens WHERE tenant_id IS NOT NULL
		)
		SELECT normal.registration_id, active_la.public_registration_id,
		    normal.user_id IS NULL AND normal.tenant_id = $1 AND normal.provider_config_id = $3
		    AND normal.token = 'aabb' AND normal.created_at = '2026-01-02Z' AND NOT normal.is_deleted
		    AND dead_normal.user_id IS NULL AND dead_normal.tenant_id = $1 AND dead_normal.provider_config_id = $3
		    AND dead_normal.token = 'ccdd' AND dead_normal.created_at = '2026-01-03Z' AND dead_normal.is_deleted
		    AND active_la.user_id IS NULL AND active_la.tenant_id = $1 AND active_la.provider_config_id = $4
		    AND active_la.token = 'active-fcm-la' AND active_la.token_type = 'update' AND active_la.invalidated_at IS NULL
		    AND active_la.created_at = '2026-01-02Z' AND active_la.last_seen_at = '2026-01-03Z'
		    AND dead_la.user_id IS NULL AND dead_la.tenant_id = $1 AND dead_la.provider_config_id = $4
		    AND dead_la.token = 'dead-fcm-la' AND dead_la.token_type = 'update'
		    AND dead_la.invalidated_at = '2026-02-01Z' AND dead_la.expires_at = '2026-03-04Z'
		    AND dead_la.created_at = '2026-01-02Z' AND dead_la.last_seen_at = '2026-01-03Z'
		    AND apns_la.user_id IS NULL AND apns_la.tenant_id = $1 AND apns_la.provider_config_id = $3
		    AND apns_la.token = 'eeff' AND apns_la.token_type = 'start' AND apns_la.supports_broadcast_channels
		    AND (SELECT count(*) = 5 AND count(DISTINCT r.device_id) = 5 FROM registrations r
		         JOIN devices d ON d.tenant_id = r.tenant_id AND d.id = r.device_id
		         JOIN push_registration_operations op ON op.tenant_id = r.tenant_id
		             AND op.device_id = r.device_id AND op.operation_id = r.registration_operation_id
		         WHERE r.tenant_id = $1 AND r.registration_version = 1 AND d.origin = 'legacy'
		           AND d.user_uid = $2 AND d.ownership_version = 1 AND d.notification_permission IS NULL)
		FROM tokens normal, tokens dead_normal, live_activity_tokens active_la,
		     live_activity_tokens dead_la, live_activity_tokens apns_la
		WHERE normal.id = 'normal' AND dead_normal.id = 'dead-normal' AND active_la.id = 'active-fcm-la'
		  AND dead_la.id = 'dead-fcm-la' AND apns_la.id = 'apns-la'
	`, tenant, owner, apns, fcm).Scan(&pushID, &laID, &valid)
	if err != nil || !valid || pushID == uuid.Nil || laID == uuid.Nil {
		t.Fatalf("backfill did not preserve source IDs, history, routes, or distinct legacy installation ownership: %v", err)
	}
	assertReplay := func() {
		t.Helper()
		before := legacyBackfillSnapshot(t, store, true)
		backfill(0, 5)
		if legacyBackfillSnapshot(t, store, true) != before {
			t.Fatal("exact replay changed persisted history or an installation")
		}
	}
	assertReplay()

	target := privateLADevice(t, store, tenant, &owner)
	pushChange := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: apns, Token: "aabb"}
	pushSource := TenantPushClaimSource{RegistrationID: pushID, RegistrationVersion: 1, OwnershipVersion: 1}
	var pushBound *PushEndpointBoundError
	if _, err := store.RegisterPush(ctx, tenant, target.ID, pushChange); !errors.As(err, &pushBound) || pushBound.Source != pushSource {
		t.Fatalf("mapped push endpoint did not expose a claim source to the same owner: %v", err)
	}
	if claim, err := store.ClaimPush(ctx, tenant, target.ID, pushChange, TenantPushClaim{
		Source: pushSource, ExpectedOwnershipVersion: target.OwnershipVersion,
	}); err != nil || !claim.Valid || claim.ID == pushID {
		t.Fatalf("claim backfilled push endpoint: %+v, %v", claim, err)
	}
	laChange := TenantLiveActivityRegistrationChange{
		TenantPushRegistrationChange: TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: fcm, Token: "active-fcm-la"},
		ExpectedOwnershipVersion:     target.OwnershipVersion,
		Role:                         model.LiveActivityTokenTypeUpdate,
	}
	laSource := TenantPushClaimSource{RegistrationID: laID, RegistrationVersion: 1, OwnershipVersion: 1}
	var laBound *LiveActivityEndpointBoundError
	if _, err := store.UpdateLiveActivityRegistration(ctx, tenant, target.ID, laChange); !errors.As(err, &laBound) || laBound.Source != laSource {
		t.Fatalf("mapped Live Activity endpoint did not expose its opaque ID to the same owner: %v", err)
	}
	if claim, err := store.ClaimLiveActivityRegistration(ctx, tenant, target.ID, laChange, laSource); err != nil || !claim.Valid || claim.ID == laID {
		t.Fatalf("claim backfilled Live Activity endpoint: %+v, %v", claim, err)
	}
	assertReplay()
}

func TestPostgresLegacyBackfillRejectsBatchAtomically(t *testing.T) {
	store, tenant, owner := legacyBackfillFixture(t)
	ctx := t.Context()
	apns := pushRegistrationTestProvider(t, store, tenant, model.APNS, "production", "com.test.backfill")
	otherAPNS := pushRegistrationTestProvider(t, store, tenant, model.APNS, "production", "com.test.other")
	fcm := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	foreign := uuid.New()
	if _, err := store.db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'Foreign backfill')`, foreign); err != nil {
		t.Fatal(err)
	}
	foreignAPNS := pushRegistrationTestProvider(t, store, foreign, model.APNS, "production", "com.test.backfill")
	createOwner := func(tenant uuid.UUID) uuid.UUID {
		t.Helper()
		user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "another-user"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return user.UID
	}
	otherOwner, foreignOwner := createOwner(tenant), createOwner(foreign)
	deletedOwner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "deleted-user"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTenantUser(ctx, tenant, deletedOwner.UID); err != nil {
		t.Fatal(err)
	}
	anonymousInstallation, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nativeDevice := privateLADevice(t, store, tenant, &owner)
	if _, err := store.RegisterPush(ctx, tenant, nativeDevice.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: otherAPNS, Token: "aabb",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		INSERT INTO users (id) VALUES (E'line\nowner'), ('old:"quoted",owner');
		INSERT INTO tokens (id, user_id, platform, token, created_at)
		VALUES (E'line\nsource', 'old:owner', 'apns', '0011', now()),
		       ('line-owner', E'line\nowner', 'apns', '2233', now()),
		       ('normal,"quoted"', 'old:"quoted",owner', 'apns', '4455', now());
	`); err != nil {
		t.Fatal(err)
	}
	valid := legacyBackfillRow("live_activity", "active-fcm-la", "old:owner", owner, fcm)
	push := func(id, legacyUser string, owner, route uuid.UUID) string {
		return legacyBackfillRow("push", id, legacyUser, owner, route)
	}
	reject := func(t *testing.T, records ...string) string {
		t.Helper()
		before := legacyBackfillSnapshot(t, store, true)
		_, _, err := BackfillLegacyRegistrations(t.Context(), store.db, tenant, legacyBackfillInput(records...))
		if err == nil {
			t.Fatal("invalid batch succeeded")
		}
		for _, private := range []string{"old:owner", "active-fcm-la", "different:owner", "aabb", owner.String(), apns.String()} {
			if strings.Contains(err.Error(), private) {
				t.Fatal("backfill error exposed a source or destination field")
			}
		}
		if legacyBackfillSnapshot(t, store, true) != before {
			t.Fatal("invalid batch partially committed")
		}
		return err.Error()
	}
	for _, tc := range []struct {
		name, invalid string
	}{
		{"duplicate source", valid},
		{"wrong historical owner", push("normal", "different:owner", owner, apns)},
		{"deleted owner", push("normal", "old:owner", deletedOwner.UID, apns)},
		{"anonymous installation owner", push("normal", "old:owner", anonymousInstallation.UID, apns)},
		{"route platform mismatch", push("normal", "old:owner", owner, fcm)},
		{"native endpoint conflict", push("normal", "old:owner", owner, otherAPNS)},
		{"wrapped user UUID", fmt.Sprintf("push,normal,old:owner,x%sy,%s", owner, apns)},
		{"wrapped provider UUID", fmt.Sprintf("push,normal,old:owner,%s,x%sy", owner, apns)},
		{"normalized source line break", push("\"line\r\nsource\"", "old:owner", owner, apns)},
		{"normalized owner line break", push("line-owner", "\"line\r\nowner\"", owner, apns)},
		{"malformed CSV", `"sensitive,unclosed`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject(t, valid, tc.invalid)
		})
	}
	for _, tc := range []struct {
		name, firstBad, secondBad, reason string
	}{
		{"foreign owner", push("normal", "old:owner", foreignOwner, apns),
			push("dead-normal", "old:owner", uuid.New(), apns), "destination must be an existing identified user in this tenant"},
		{"foreign route", push("normal", "old:owner", owner, foreignAPNS),
			push("dead-normal", "old:owner", owner, uuid.New()), "provider route is missing in this tenant"},
		{"missing source across lanes", legacyBackfillRow("live_activity", "missing-la", "old:owner", owner, fcm),
			push("missing-normal", "old:owner", owner, apns), "source registration is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := reject(t, valid, tc.firstBad, tc.secondBad)
			if want := "legacy registration backfill line 2: " + tc.reason; got != want {
				t.Fatalf("diagnostic = %q, want %q", got, want)
			}
		})
	}
	if mapped, replay, err := BackfillLegacyRegistrations(ctx, store.db, tenant,
		legacyBackfillInput(push("normal", "old:owner", owner, apns))); err != nil || mapped != 1 || replay != 0 {
		t.Fatalf("valid mapping after failed batches = (%d, %d, %v)", mapped, replay, err)
	}
	t.Run("previously mapped to another owner", func(t *testing.T) {
		reject(t, valid, push("normal", "old:owner", otherOwner, apns))
	})
	t.Run("previously mapped to another route", func(t *testing.T) {
		reject(t, valid, push("normal", "old:owner", owner, otherAPNS))
	})
	t.Run("previously mapped from another owner", func(t *testing.T) {
		reject(t, valid, push("normal", "different:owner", owner, apns))
	})
	t.Run("quoted IDs and CRLF records", func(t *testing.T) {
		record := push(`"normal,""quoted"""`, `"old:""quoted"",owner"`, owner, apns)
		records := csv.NewReader(strings.NewReader(valid + "\r\n" + record + "\r\n"))
		mapped, replay, err := BackfillLegacyRegistrations(t.Context(), store.db, tenant, records)
		if err != nil || mapped != 2 || replay != 0 {
			t.Fatalf("quoted and CRLF mapping count = (%d, %d, %v)", mapped, replay, err)
		}
	})
}

func TestPostgresLegacyBackfillConcurrentReplays(t *testing.T) {
	store, tenant, owner := legacyBackfillFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	apns := pushRegistrationTestProvider(t, store, tenant, model.APNS, "production", "com.test.backfill")
	fcm := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	push := legacyBackfillRow("push", "normal", "old:owner", owner, apns)
	liveActivity := legacyBackfillRow("live_activity", "active-fcm-la", "old:owner", owner, fcm)
	type result struct {
		mapped, replay int64
		err            error
	}
	results, start := make(chan result, 2), make(chan struct{})
	for _, records := range [][]string{{push, liveActivity}, {liveActivity, push}} {
		go func() {
			<-start
			mapped, replay, err := BackfillLegacyRegistrations(ctx, store.db, tenant, legacyBackfillInput(records...))
			results <- result{mapped, replay, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.mapped < second.mapped {
		first, second = second, first
	}
	if first != (result{mapped: 2}) || second != (result{replay: 2}) {
		t.Fatalf("concurrent backfills = %+v, %+v", first, second)
	}
	var installations int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM devices WHERE tenant_id = $1`, tenant).Scan(&installations); err != nil || installations != 2 {
		t.Fatalf("concurrent backfills created %d installations, want two: %v", installations, err)
	}
}

func TestPostgresLegacyBackfillRequiresCleanSupportedSchema(t *testing.T) {
	store, tenant, owner := legacyBackfillFixture(t)
	apns := pushRegistrationTestProvider(t, store, tenant, model.APNS, "production", "com.test.backfill")
	record := legacyBackfillRow("push", "normal", "old:owner", owner, apns)
	before := legacyBackfillSnapshot(t, store, true)
	for _, tc := range []struct {
		name    string
		version int
		dirty   bool
	}{
		{"older", 48, false}, {"previous", 49, false}, {"dirty", 50, true}, {"newer", 51, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := store.db.ExecContext(ctx, `UPDATE schema_migrations SET version = $1, dirty = $2`, tc.version, tc.dirty); err != nil {
				t.Fatal(err)
			}
			mapped, replay, err := BackfillLegacyRegistrations(ctx, store.db, tenant, legacyBackfillInput(record))
			if err == nil || !strings.Contains(err.Error(), "requires a clean schema at version 50") || mapped != 0 || replay != 0 {
				t.Fatalf("backfill with unsupported schema = (%d, %d, %v)", mapped, replay, err)
			}
			if legacyBackfillSnapshot(t, store, true) != before {
				t.Fatal("backfill changed registrations on an unsupported schema")
			}
		})
	}
}
