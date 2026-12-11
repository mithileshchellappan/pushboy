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

func TestPostgresPrivateLAEndRetriesOnlyUnsettledRecipients(t *testing.T) {
	store, tenant := privateLAFixture(t)
	ctx := t.Context()
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	start := privateLARequest(tenant, "match", model.LiveActivityActionStart)
	start.TopicID, start.ActivityType = "match", "match"
	var now time.Time
	if err := store.db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	expiresAt := now.Add(14*time.Minute + 45*time.Second)
	start.ExpiresAt = &expiresAt
	if _, err := store.CreateTenantTopic(ctx, tenant, start.TopicID, "Match"); err != nil {
		t.Fatal(err)
	}
	tokens := make(map[string]string)
	for _, name := range []string{"success", "transient", "unknown"} {
		device := privateLADevice(t, store, tenant, nil)
		if err := store.SetTenantTopicMembership(ctx, tenant, device.UID, start.TopicID, TopicMembershipLaneAll, true); err != nil {
			t.Fatal(err)
		}
		tokens[name] = privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", name, start.ActivityType)
	}
	for _, receipt := range privateLAClaims(t, store, privateLADispatch(t, store, start, 3)) {
		if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
			t.Fatal(err)
		}
	}

	end := privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd)
	dispatch := privateLADispatch(t, store, end, 3)
	receipts := privateLAClaims(t, store, dispatch)
	success, transient, unknown := receipts[tokens["success"]], receipts[tokens["transient"]], receipts[tokens["unknown"]]
	transient.Status = model.DeliveryStatusFailed
	transient.StatusReason = model.TenantPushReasonProviderUnavailable
	transient.RetryLimit = 3
	transient.DispatchedAt = now.Add(-30 * time.Second)
	transient.RetryAt = transient.DispatchedAt.Add(15 * time.Minute)
	transient.RetryBackoff = 10 * time.Second
	unknown.Status = model.DeliveryStatusUnknown
	unknown.RetryLimit = 3
	for _, receipt := range []model.DeliveryReceipt{transient, success, unknown, transient} {
		if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
			t.Fatal(err)
		}
	}

	waiting, err := store.GetPrivateLADispatch(ctx, tenant, end.ActivityID, dispatch.ID)
	if err != nil || waiting.Status != "DISPATCHED" || waiting.SuccessCount != 1 || waiting.FailureCount != 1 ||
		waiting.UnknownCount != 1 || waiting.CompletedAt != nil {
		t.Fatalf("end waiting for retry = %+v, %v", waiting, err)
	}
	job, err := store.GetPrivateLAJob(ctx, tenant, end.ActivityID)
	if err != nil || job.Status != model.LiveActivityJobStatusActive || job.ClosedAt != nil {
		t.Fatalf("job waiting for end retry = %+v, %v", job, err)
	}
	if _, replay, err := store.CreatePrivateLADispatch(ctx, end); err != nil || replay.ID != dispatch.ID {
		t.Fatalf("end idempotency replay = %+v, %v", replay, err)
	}

	restarted := &PostgresStore{db: store.db}
	jobs, err := restarted.GetPendingPrivateLADispatches(ctx, 10)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("dispatch scheduled before retry is due = %+v, %v", jobs, err)
	}
	ids, err := restarted.PrivateLARecipients(ctx, tenant, dispatch.ID, "", 10)
	if err != nil || len(ids) != 0 {
		t.Fatalf("recipients before retry is due = %v, %v", ids, err)
	}
	if _, err := restarted.ClaimPrivateLAAttempt(ctx, tenant, dispatch.ID, transient.ID, uuid.New()); !errors.Is(err, ErrPrivateLAAttemptDone) {
		t.Fatalf("claim before retry is due = %v", err)
	}
	var retryAt time.Time
	var attemptCount int
	var claimCleared, admissionCleared bool
	if err := restarted.db.QueryRowContext(ctx, `
		SELECT la_retry_at, la_attempt_count, claim_id IS NULL, la_admitted_at IS NULL
		FROM delivery_receipts WHERE tenant_id = $1 AND id = $2`, tenant, transient.ID).
		Scan(&retryAt, &attemptCount, &claimCleared, &admissionCleared); err != nil ||
		!retryAt.Equal(transient.RetryAt) || attemptCount != 1 || !claimCleared || !admissionCleared {
		t.Fatalf("persisted retry = %v, want %v (attempt %d, cleared claim %t, cleared admission %t), %v",
			retryAt, transient.RetryAt, attemptCount, claimCleared, admissionCleared, err)
	}
	makePrivateLARetryDue(t, restarted, tenant, transient.ID)
	jobs, err = restarted.GetPendingPrivateLADispatches(ctx, 10)
	if err != nil || len(jobs) != 1 || jobs[0].DispatchID != dispatch.ID {
		t.Fatalf("scheduled retry after restart = %+v, %v", jobs, err)
	}
	ids, err = restarted.PrivateLARecipients(ctx, tenant, dispatch.ID, "", 10)
	if err != nil || !slices.Equal(ids, []string{transient.ID}) {
		t.Fatalf("retry recipients = %v, %v", ids, err)
	}

	claim := uuid.New()
	attempt, err := restarted.ClaimPrivateLAAttempt(ctx, tenant, dispatch.ID, transient.ID, claim)
	if err != nil || attempt.TokenID != tokens["transient"] {
		t.Fatalf("retry claim = %+v, %v", attempt, err)
	}
	if err := restarted.AdmitPrivateLAAttempt(ctx, tenant, dispatch.ID, transient.ID, claim, attempt); err != nil {
		t.Fatal(err)
	}
	transient.Status = model.DeliveryStatusSuccess
	if err := restarted.ApplyPrivateLAOutcome(ctx, transient); err != nil {
		t.Fatal(err)
	}
	waiting, err = restarted.GetPrivateLADispatch(ctx, tenant, end.ActivityID, dispatch.ID)
	if err != nil || waiting.Status != "DISPATCHED" || waiting.SuccessCount != 1 {
		t.Fatalf("late result from old claim settled the retry = %+v, %v", waiting, err)
	}

	transient.ClaimID = claim
	for _, receipt := range []model.DeliveryReceipt{transient, transient, success, unknown} {
		if err := restarted.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
			t.Fatal(err)
		}
	}
	done, err := restarted.GetPrivateLADispatch(ctx, tenant, end.ActivityID, dispatch.ID)
	if err != nil || done.Status != "COMPLETED" || done.SuccessCount != 2 || done.FailureCount != 1 ||
		done.UnknownCount != 1 || done.CompletedAt == nil {
		t.Fatalf("settled end = %+v, %v", done, err)
	}
	job, err = restarted.GetPrivateLAJob(ctx, tenant, end.ActivityID)
	if err != nil || job.Status != model.LiveActivityJobStatusClosed || job.ClosedAt == nil {
		t.Fatalf("closed job = %+v, %v", job, err)
	}
}

func makePrivateLARetryDue(t *testing.T, store *PostgresStore, tenant uuid.UUID, id string) {
	t.Helper()
	if _, err := store.db.ExecContext(t.Context(), `
		UPDATE delivery_receipts SET la_retry_at = now() - INTERVAL '1 second'
		WHERE tenant_id = $1 AND id = $2`, tenant, id); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresPrivateLAEndRetryBudgetAndOwnership(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit       int
		loseOwner   bool
		expiresIn   time.Duration
		retryAfter  time.Duration
		backoff     time.Duration
		observedAgo time.Duration
	}{
		{name: "disabled"},
		{name: "exhausted", limit: 3},
		{name: "ownership changed", limit: 3, loseOwner: true},
		{name: "backoff exceeds activity expiry", limit: 3, expiresIn: 2 * time.Minute, retryAfter: 15 * time.Minute},
		{name: "provider exponential backoff", limit: 6, backoff: 10 * time.Second},
		{name: "FCM quota refusal persisted late without a hint", limit: 1, expiresIn: 45 * time.Second, backoff: time.Minute, observedAgo: 50 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, tenant := privateLAFixture(t)
			ctx := t.Context()
			device := privateLADevice(t, store, tenant, nil)
			route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
			token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")
			start := privateLARequest(tenant, "match", model.LiveActivityActionStart)
			start.UserUID, start.ActivityType = device.UID, "match"
			if tc.expiresIn > 0 {
				expiresAt := time.Now().Add(tc.expiresIn)
				start.ExpiresAt = &expiresAt
			}
			started := privateLAClaims(t, store, privateLADispatch(t, store, start, 1))[token]
			if err := store.ApplyPrivateLAOutcome(ctx, started); err != nil {
				t.Fatal(err)
			}
			end := privateLADispatch(t, store, privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd), 1)
			receipt := privateLAClaims(t, store, end)[token]
			receipt.Status = model.DeliveryStatusFailed
			receipt.StatusReason = model.TenantPushReasonProviderUnavailable
			receipt.RetryLimit = tc.limit
			receipt.RetryBackoff = tc.backoff

			wantAttempts := 1 + tc.limit
			if tc.loseOwner {
				wantAttempts = 2
			}
			if tc.retryAfter > 0 {
				receipt.RetryAt = time.Now().Add(tc.retryAfter)
				wantAttempts = 1
			}
			for attemptNum := 1; attemptNum <= wantAttempts; attemptNum++ {
				if attemptNum > 1 {
					makePrivateLARetryDue(t, store, tenant, receipt.ID)
					receipt.ClaimID = uuid.New()
					attempt, err := store.ClaimPrivateLAAttempt(ctx, tenant, end.ID, receipt.ID, receipt.ClaimID)
					if err != nil {
						t.Fatal(err)
					}
					if tc.loseOwner {
						owner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "new"}, nil)
						if err != nil {
							t.Fatal(err)
						}
						if _, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
							OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
						}, InstallationIdentification{UID: &owner.UID}); err != nil {
							t.Fatal(err)
						}
						receipt.Status = model.DeliveryStatusSkipped
						receipt.StatusReason = model.TenantPushReasonRecipientStale
					}
					err = store.AdmitPrivateLAAttempt(ctx, tenant, end.ID, receipt.ID, receipt.ClaimID, attempt)
					if tc.loseOwner && !errors.Is(err, ErrPrivateLAAttemptStale) || !tc.loseOwner && err != nil {
						t.Fatalf("admission after fresh claim = %v", err)
					}
				}
				if attemptNum == 1 {
					if _, err := store.ClaimPrivateLAAttempt(ctx, tenant, end.ID, receipt.ID, receipt.ClaimID); err != nil {
						t.Fatalf("repeat same claim = %v", err)
					}
				}
				var before, after time.Time
				if err := store.db.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
					t.Fatal(err)
				}
				if tc.observedAgo > 0 {
					receipt.DispatchedAt = before.Add(-tc.observedAgo)
				}
				if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
					t.Fatal(err)
				}
				var gotAttempts int
				var status model.DeliveryStatus
				var reason *string
				var retryAt *time.Time
				err := store.db.QueryRowContext(ctx, `
					SELECT la_attempt_count, status, status_reason, la_retry_at, clock_timestamp() FROM delivery_receipts
					WHERE tenant_id = $1 AND id = $2`, tenant, receipt.ID).Scan(&gotAttempts, &status, &reason, &retryAt, &after)
				if err != nil || gotAttempts != attemptNum {
					t.Fatalf("attempt %d counted as %d: %v", attemptNum, gotAttempts, err)
				}
				if attemptNum < wantAttempts {
					delay := time.Second
					if attemptNum > 1 {
						delay = 4 * time.Second
					}
					var jitter time.Duration
					if tc.backoff > 0 {
						delay = tc.backoff << min(attemptNum-1, 4)
						jitter = delay / 4
					}
					earliest, latest := before.Add(delay-tc.observedAgo), after.Add(delay+jitter-tc.observedAgo)
					if status != model.DeliveryStatusPending || retryAt == nil ||
						retryAt.Before(earliest) || retryAt.After(latest) {
						t.Fatalf("attempt %d: status %s, retry at %v, want pending between %v and %v", attemptNum, status, retryAt, earliest, latest)
					}
				} else if status != receipt.Status || reason == nil || *reason != receipt.StatusReason || retryAt != nil {
					t.Fatalf("settled receipt = %s, reason %v, retry at %v", status, reason, retryAt)
				}
			}
			done, err := store.GetPrivateLADispatch(ctx, tenant, start.ActivityID, end.ID)
			if err != nil || done.Status != "COMPLETED" || done.FailureCount != 1 || done.UnknownCount != 0 ||
				(done.SkippedCount == 1) != tc.loseOwner {
				t.Fatalf("end after terminal attempt = %+v, %v", done, err)
			}
		})
	}
}

func TestPostgresPrivateLARetryMigrationPreservesClaims(t *testing.T) {
	migration, db := newTenantMigrationFixture(t)
	if err := migration.Migrate(40); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store := &PostgresStore{db: db}
	tenant := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO tenants (id, name) VALUES ($1, 'Migration')`, tenant); err != nil {
		t.Fatal(err)
	}
	device := privateLADevice(t, store, tenant, nil)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "project")
	token := privateLAToken(t, store, tenant, device.ID, route, model.FCM, "update", "endpoint", "match")
	start := privateLARequest(tenant, "in-flight", model.LiveActivityActionStart)
	start.UserUID, start.ActivityType = device.UID, "match"
	dispatch := privateLADispatch(t, store, start, 1)
	if err := migration.Migrate(37); err != nil {
		t.Fatal(err)
	}
	claim := uuid.New()
	var id string
	if err := db.QueryRowContext(ctx, `
		UPDATE delivery_receipts SET status = 'SENDING', claim_id = $3,
		    la_claimed_at = now() - INTERVAL '6 minutes', la_admitted_at = now() - INTERVAL '6 minutes'
		WHERE tenant_id = $1 AND la_dispatch_id = $2 RETURNING id`, tenant, dispatch.ID, claim).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := migration.Up(); err != nil {
		t.Fatal(err)
	}
	var migratedClaim uuid.UUID
	var retryAt *time.Time
	var attempts int
	var admitted bool
	if err := db.QueryRowContext(ctx, `
		SELECT claim_id, la_retry_at, la_attempt_count, la_admitted_at IS NOT NULL
		FROM delivery_receipts WHERE id = $1`, id).Scan(&migratedClaim, &retryAt, &attempts, &admitted); err != nil ||
		migratedClaim != claim || retryAt != nil || attempts != 0 || !admitted {
		t.Fatalf("migrated claim = %v, retry at %v, attempts %d, admitted %t, %v", migratedClaim, retryAt, attempts, admitted, err)
	}
	if err := store.ExpirePrivateLAClaims(ctx, 10); err != nil {
		t.Fatal(err)
	}
	result, err := store.GetPrivateLADispatch(ctx, tenant, start.ActivityID, dispatch.ID)
	if err != nil || result.Status != "COMPLETED" || result.UnknownCount != 1 {
		t.Fatalf("in-flight receipt after migration and restart = %+v, %v", result, err)
	}

	if err := migration.Migrate(40); err != nil {
		t.Fatal(err)
	}
	privateLADispatch(t, store, privateLARequest(tenant, start.ActivityID, model.LiveActivityActionEnd), 0)
	start.ActivityID, start.OperationID = "retry", uuid.New()
	retried := privateLADispatch(t, store, start, 1)
	if err := migration.Migrate(38); err != nil {
		t.Fatal(err)
	}
	receipt := privateLAClaims(t, store, retried)[token]
	receipt.Status = model.DeliveryStatusFailed
	receipt.StatusReason = model.TenantPushReasonProviderUnavailable
	receipt.RetryLimit = 1
	receipt.RetryAt = time.Now().Add(time.Minute)
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	checkBlocked := func(state string) {
		t.Helper()
		err := migration.Migrate(37)
		var migrationErr database.Error
		var postgresErr *pq.Error
		if !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &postgresErr) || postgresErr.Code != "55000" {
			t.Fatalf("downgrade with %s retry = %v", state, err)
		}
		if err := migration.Force(38); err != nil {
			t.Fatal(err)
		}
		if err := migration.Up(); err != nil {
			t.Fatal(err)
		}
	}
	checkBlocked("pending")
	makePrivateLARetryDue(t, store, tenant, receipt.ID)
	receipt.ClaimID = uuid.New()
	if _, err := store.ClaimPrivateLAAttempt(ctx, tenant, retried.ID, receipt.ID, receipt.ClaimID); err != nil {
		t.Fatal(err)
	}
	checkBlocked("in-flight")
	if err := store.ApplyPrivateLAOutcome(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	if err := migration.Migrate(37); err != nil {
		t.Fatalf("downgrade after retry settles: %v", err)
	}
	for _, row := range []struct {
		id, dispatchID string
		status         model.DeliveryStatus
		claimID        uuid.UUID
	}{
		{id, dispatch.ID, model.DeliveryStatusUnknown, claim},
		{receipt.ID, retried.ID, model.DeliveryStatusFailed, receipt.ClaimID},
	} {
		var status model.DeliveryStatus
		err := db.QueryRowContext(ctx, `
			SELECT status FROM delivery_receipts WHERE id = $1 AND la_dispatch_id = $2 AND claim_id = $3`,
			row.id, row.dispatchID, row.claimID).Scan(&status)
		if err != nil || status != row.status {
			t.Fatalf("receipt %s after downgrade = %s, %v", row.id, status, err)
		}
	}
}
