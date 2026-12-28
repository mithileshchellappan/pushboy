package storage

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

func enrollScanDevices(t *testing.T, store *PostgresStore, tenant uuid.UUID, count int) uuid.UUID {
	t.Helper()
	ctx := t.Context()
	owner, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "scan", ExternalID: uuid.NewString()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "scan-project")
	os := "android"
	for range count {
		d, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{OS: &os}, &owner.UID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenant, d.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: d.ID.String()}); err != nil {
			t.Fatal(err)
		}
	}
	return owner.UID
}

func TestPostgresConcurrentPushScan(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 3)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Race"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	wins := make(chan PushReservation, 10)
	runConcurrently(10, func(_ int) {
		r, err := store.ReserveTenantPush(ctx, b, uuid.New(), 500, 3)
		if err != nil {
			t.Error(err)
		} else if !r.Done {
			wins <- r
		}
	})
	if len(wins) != 1 {
		t.Fatalf("%d winners", len(wins))
	}
	r := <-wins
	if len(r.Targets) != 3 {
		t.Fatal("missing targets")
	}
	runConcurrently(10, func(_ int) {
		if err := store.CheckpointTenantPush(ctx, b, r.ID, []PushResult{{Slot: 1, Status: model.DeliveryStatusSuccess}}); err != nil {
			t.Error(err)
		}
	})
	acceptTargets(t, store, b, r)
	finishBatch(t, store, b)
	if j, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || j.TotalCount != 3 || j.SuccessCount != 3 {
		t.Fatalf("totals %+v %v", j, err)
	}
}

func TestPostgresPushScanDoesNotFollowRecreatedTopic(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	const topic = "alerts"
	if _, err := store.CreateTenantTopic(ctx, tenant, topic, topic); err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantTopicJob(ctx, tenant, topic, &model.NotificationPayload{Title: "Original topic"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTenantTopic(ctx, tenant, topic); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantTopic(ctx, tenant, topic, topic); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, uid, topic, TopicMembershipLaneNormal, true); err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	reserveTargets(t, store, b, 500, 50, 0)
	finishBatch(t, store, b)
}

func TestPostgresPushExpiresAcrossRecovery(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 3)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Expiry"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	r := reserveTargets(t, store, b, 2, 1, 1)
	if _, err := store.db.ExecContext(ctx, "UPDATE publish_jobs SET expires_at=now() WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[0]); !errors.Is(err, ErrTenantPushExpired) {
		t.Fatalf("expired admission %v", err)
	}
	acceptTargets(t, store, b, r)
	finishBatch(t, store, b)
	j, err := store.GetTenantJob(ctx, tenant, job.ID)
	if err != nil || j.Coverage != "partial" || j.Status != model.NotificationJobStatusFailed || j.SuccessCount != 1 || j.SkippedCount != 1 || j.TotalCount != 2 {
		t.Fatalf("expired %+v %v", j, err)
	}
}

func TestPostgresPushScanRollbackRequiresDrain(t *testing.T) {
	m, db := newTenantMigrationFixture(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	store := &PostgresStore{db: db}
	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(t.Context(), tenant, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantUserJob(t.Context(), tenant, user.UID, &model.NotificationPayload{Title: "Pending"}, PushSchedule{}); err != nil {
		t.Fatal(err)
	}
	var migrationErr database.Error
	var pgErr *pq.Error
	if err := m.Steps(-1); !errors.As(err, &migrationErr) || !errors.As(migrationErr.OrigErr, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("rollback with an unscanned job = %v", err)
	}
}

func TestPostgresPushScanEndpointTransfer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	store.db.SetMaxOpenConns(1)
	tenant := tenantPushJobTestTenant(t, store)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "transfer-project")
	user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "one"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(id string) TenantInstallation {
		t.Helper()
		os := "android"
		d, _, err := store.EnrollInstallation(ctx, tenant, uuid.MustParse(id), InstallationObservations{OS: &os}, &user.UID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	first := enroll("10000000-0000-4000-8000-000000000001")
	next := enroll("20000000-0000-4000-8000-000000000002")
	other := enroll("30000000-0000-4000-8000-000000000003")
	if _, err := store.RegisterPush(ctx, tenant, other.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "other-endpoint"}); err != nil {
		t.Fatal(err)
	}
	change := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "shared-endpoint"}
	source, err := store.RegisterPush(ctx, tenant, first.ID, change)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, user.UID, &model.NotificationPayload{Title: "Transfer"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, _ := claimScanBatch(t, store, tenant, job.ID)
	firstPage := reserveTargets(t, store, batch, 1, 1, 1)
	if firstPage.Targets[0].Token != "shared-endpoint" {
		t.Fatal("unexpected first target")
	}
	acceptTargets(t, store, batch, firstPage)
	change.OperationID = uuid.New()
	_, err = store.ClaimPush(ctx, tenant, next.ID, change, TenantPushClaim{
		Source:                   TenantPushClaimSource{RegistrationID: source.ID, RegistrationVersion: source.RegistrationVersion, OwnershipVersion: first.OwnershipVersion},
		ExpectedOwnershipVersion: next.OwnershipVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := reserveTargets(t, store, batch, 2, 2, 1)
	if r.Targets[0].Token != "other-endpoint" {
		t.Fatal("duplicate transferred endpoint")
	}
	acceptTargets(t, store, batch, r)
	finishBatch(t, store, batch)
}

func TestPostgresPushAdmissionExpiresWaitingForDevice(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Deadline"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, _ := claimScanBatch(t, store, tenant, job.ID)
	r := reserveTargets(t, store, batch, 1, 1, 1)
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT id FROM devices WHERE tenant_id=$1 AND user_uid=$2 FOR UPDATE", tenant, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE publish_jobs SET expires_at = clock_timestamp() + interval '200 milliseconds' WHERE id = $1", job.ID); err != nil {
		t.Fatal(err)
	}
	release := time.AfterFunc(350*time.Millisecond, func() { _ = tx.Rollback() })
	defer release.Stop()
	if _, err := store.CheckTenantPushRecipient(ctx, batch, r.Targets[0]); !errors.Is(err, ErrTenantPushExpired) {
		t.Fatalf("admission after deadline = %v", err)
	}
}

func TestPostgresPushEmptyMemberPageAndDeviceTakeover(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	store.db.SetMaxOpenConns(1)
	tenant := tenantPushJobTestTenant(t, store)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "bulk-project")
	if _, err := store.CreateTenantTopic(ctx, tenant, "bulk", "Bulk"); err != nil {
		t.Fatal(err)
	}
	os, provider := "ios", model.FCM
	job, err := store.CreateTenantTopicJob(ctx, tenant, "bulk", &model.NotificationPayload{Title: "Bulk", OS: &os, Provider: &provider}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, epoch := claimScanBatch(t, store, tenant, job.ID)
	var members []string
	for range 501 {
		user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "bulk", ExternalID: uuid.NewString()}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetTenantTopicMembership(ctx, tenant, user.UID, "bulk", TopicMembershipLaneNormal, true); err != nil {
			t.Fatal(err)
		}
		members = append(members, user.UID.String())
	}
	slices.Sort(members)
	register := func(owner, platform string) string {
		t.Helper()
		uid := uuid.MustParse(owner)
		device, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{OS: &platform}, &uid)
		if err != nil {
			t.Fatal(err)
		}
		token := device.ID.String()
		if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: token}); err != nil {
			t.Fatal(err)
		}
		return token
	}
	register(members[0], "Android")
	var want []string
	for range 621 {
		want = append(want, register(members[500], "iOS"))
	}
	slices.Sort(want)
	if reserveTargets(t, store, batch, 500, 50, 0).Done {
		t.Fatal("premature completion")
	}
	var cursor string
	var device uuid.NullUUID
	if err := store.db.QueryRowContext(ctx, "SELECT cursor_uid, cursor_device FROM push_batches WHERE job_id=$1 AND tenant_id=$2 AND ordinal=0", job.ID, tenant).Scan(&cursor, &device); err != nil || cursor != members[499] || device.Valid {
		t.Fatalf("empty cursor = %s, %v, %v", cursor, device, err)
	}
	register(members[499], "ios")
	first := reserveTargets(t, store, batch, 500, 500, 500)
	acceptTargets(t, store, batch, first)
	if _, err := store.db.ExecContext(ctx, "UPDATE push_batches SET lease_until=now()-interval '1 minute' WHERE job_id=$1 AND ordinal=0", job.ID); err != nil {
		t.Fatal(err)
	}
	restart := tenantKeyManagementStore(t)
	plan, err := restart.PlanTenantPush(ctx, tenant, job.ID)
	if err != nil || !slices.Equal(plan.Ordinals, []int{0}) {
		t.Fatalf("restart plan = %+v, %v", plan, err)
	}
	batch.RouteVersions = plan.RouteVersions
	next, err := restart.ClaimTenantPushBatch(ctx, batch, time.Minute)
	if err != nil || next <= epoch {
		t.Fatalf("takeover = %d, %v", next, err)
	}
	batch.Generation = next
	rest := reserveTargets(t, restart, batch, 500, 500, 121)
	for i, attempt := range append(first.Targets, rest.Targets...) {
		if err != nil || attempt.Token != want[i] || attempt.Platform != model.FCM {
			t.Fatalf("unexpected recipient %d: %v", i, err)
		}
	}
	acceptTargets(t, restart, batch, rest)
	finishBatch(t, restart, batch)
	if current, err := restart.GetTenantJob(ctx, tenant, job.ID); err != nil || current.TotalCount != len(want) || current.SkippedCount != 0 {
		t.Fatalf("job totals = %+v, %v", current, err)
	}
	if stats := store.db.Stats(); stats.WaitCount != 0 || stats.InUse != 0 {
		t.Fatalf("single connection was held across pages: %+v", stats)
	}
}

func TestPostgresPushPlannedRoutes(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "one"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := make(map[uuid.UUID]int64)
	register := func() uuid.UUID {
		t.Helper()
		id := uuid.New()
		route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "route-"+id.String()[:18])
		os := "iOS"
		if _, _, err := store.EnrollInstallation(ctx, tenant, id, InstallationObservations{OS: &os}, &user.UID); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenant, id, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: id.String()}); err != nil {
			t.Fatal(err)
		}
		want[route] = 1
		return route
	}
	rotated := register()
	for range 65 {
		register()
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, user.UID, &model.NotificationPayload{Title: "Routes"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	batch, _ := claimScanBatch(t, store, tenant, job.ID)
	register()
	if _, err := store.db.ExecContext(ctx, "UPDATE provider_configs SET credential_version=2 WHERE tenant_id=$1 AND id=$2", tenant, rotated); err != nil {
		t.Fatal(err)
	}
	want[rotated] = 2
	r := reserveTargets(t, store, batch, 67, 67, len(want))
	if len(batch.RouteVersions) != 66 || batch.RouteVersions[rotated] != 1 {
		t.Fatal("planned routes changed")
	}
	for _, target := range r.Targets {
		attempt, err := store.CheckTenantPushRecipient(ctx, batch, target)
		if err != nil || want[attempt.ProviderRef.RouteID] != attempt.CredentialVersion {
			t.Fatalf("unexpected route %v at revision %d: %v", attempt.ProviderRef, attempt.CredentialVersion, err)
		}
		delete(want, attempt.ProviderRef.RouteID)
	}
	if current, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || current.SkippedCount != 0 || current.TotalCount != 67 {
		t.Fatalf("route totals %+v, %v", current, err)
	}
}

func TestPostgresPushPlatformTargets(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	user, err := store.CreateTenantUser(ctx, tenant, &TenantUserIdentity{Namespace: "account", ExternalID: "mixed"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTenantTopic(ctx, tenant, "updates", "Updates"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTenantTopicMembership(ctx, tenant, user.UID, "updates", TopicMembershipLaneNormal, true); err != nil {
		t.Fatal(err)
	}
	apple := pushRegistrationTestProvider(t, store, tenant, model.APNS, "sandbox", "com.example.push")
	firebase := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "mixed-project")
	apnsToken := strings.Repeat("a", 64)
	register := func(os string, route uuid.UUID, token string) {
		t.Helper()
		device, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{OS: &os}, &user.UID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.RegisterPush(ctx, tenant, device.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: token}); err != nil {
			t.Fatal(err)
		}
	}
	register("iOS", apple, apnsToken)
	register("ios", firebase, "ios")
	register("Android", firebase, "android")
	ios, android := "ios", "android"
	apns, fcm := model.APNS, model.FCM
	for _, target := range []struct {
		os       *string
		provider *model.Platform
		want     []string
	}{
		{nil, nil, []string{apnsToken, "android", "ios"}},
		{&ios, nil, []string{apnsToken, "ios"}},
		{nil, &fcm, []string{"android", "ios"}},
		{&ios, &fcm, []string{"ios"}},
		{&android, nil, []string{"android"}},
		{nil, &apns, []string{apnsToken}},
	} {
		payload := &model.NotificationPayload{Title: "Filter", OS: target.os, Provider: target.provider}
		due := time.Now().Add(-time.Minute)
		job, err := store.CreateTenantTopicJob(ctx, tenant, "updates", payload, PushSchedule{ScheduledAt: &due})
		if err != nil {
			t.Fatal(err)
		}
		direct, err := store.CreateTenantUserJob(ctx, tenant, user.UID, payload, PushSchedule{})
		if err != nil {
			t.Fatal(err)
		}
		if jobs, err := store.GetScheduledJobs(ctx); err != nil || len(jobs) != 1 || jobs[0].ID != job.ID || !reflect.DeepEqual(jobs[0].Payload, payload) {
			t.Fatalf("scheduled job lost targeting: %v, %v", jobs, err)
		}
		for _, id := range []string{job.ID, direct.ID} {
			b, _ := claimScanBatch(t, store, tenant, id)
			r := reserveTargets(t, store, b, 500, 50, len(target.want))
			var got []string
			for _, item := range r.Targets {
				attempt, err := store.CheckTenantPushRecipient(ctx, b, item)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, attempt.Token)
			}
			slices.Sort(got)
			if !slices.Equal(got, target.want) {
				t.Fatalf("got %v, want %v", got, target.want)
			}
		}
	}
}

func TestPostgresPushSkippedSelectionAcrossRanges(t *testing.T) {
	for _, name := range []string{"skipped", "lost window"} {
		t.Run(name, func(t *testing.T) {
			lost := name == "lost window"
			ctx := t.Context()
			store := tenantKeyManagementStore(t)
			tenant := tenantPushJobTestTenant(t, store)
			if _, err := store.CreateTenantTopic(ctx, tenant, "transfer", "Transfer"); err != nil {
				t.Fatal(err)
			}
			route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "range-transfer")
			early, late := uuid.UUID{1}, uuid.UUID{0xf0}
			for _, uid := range []uuid.UUID{early, late} {
				if _, err := store.db.ExecContext(ctx, `INSERT INTO users (tenant_id,uid,kind) VALUES ($1,$2,'identified')`, tenant, uid); err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.ExecContext(ctx, `INSERT INTO user_topic_subscriptions (tenant_id,user_uid,topic_id,normal_subscribed_at,normal_membership_id) VALUES ($1,$2,'transfer',now(),gen_random_uuid())`, tenant, uid); err != nil {
					t.Fatal(err)
				}
			}
			os := "android"
			enroll := func(uid uuid.UUID) TenantInstallation {
				t.Helper()
				d, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), InstallationObservations{OS: &os}, &uid)
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			first, second, receiver := enroll(early), enroll(early), enroll(late)
			register := func(d TenantInstallation, token string) TenantPushRegistration {
				t.Helper()
				reg, err := store.RegisterPush(ctx, tenant, d.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: token})
				if err != nil {
					t.Fatal(err)
				}
				return reg
			}
			source := register(first, "moving")
			old := register(second, "old")
			if _, err := store.db.ExecContext(ctx, `UPDATE topic_subscriber_counts SET subscribers=129 WHERE tenant_id=$1`, tenant); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(ctx, `UPDATE provider_configs SET enabled=$2 WHERE tenant_id=$1`, tenant, lost); err != nil {
				t.Fatal(err)
			}
			job, err := store.CreateTenantTopicJob(ctx, tenant, "transfer", &model.NotificationPayload{Title: "Once"}, PushSchedule{})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := store.PlanTenantPush(ctx, tenant, job.ID)
			if err != nil || len(plan.Ordinals) < 2 {
				t.Fatalf("missing ranges %v %v", plan, err)
			}
			for _, ordinal := range plan.Ordinals {
				b := model.PushBatch{Job: model.JobItem{TenantID: tenant, ID: job.ID}, Ordinal: ordinal, RouteVersions: plan.RouteVersions}
				b.Generation, err = store.ClaimTenantPushBatch(ctx, b, time.Minute)
				if err != nil || b.Generation != 1 {
					t.Fatalf("claim %d %v", b.Generation, err)
				}
				if lost && ordinal == 0 {
					r := reserveTargets(t, store, b, 500, 1, 1)
					acceptTargets(t, store, b, r)
					if _, err := store.db.ExecContext(ctx, `DELETE FROM push_windows WHERE tenant_id=$1 AND job_id=$2`, tenant, job.ID); err != nil {
						t.Fatal(err)
					}
				} else if !lost {
					reserveTargets(t, store, b, 500, 50, 0)
				}
				finishBatch(t, store, b)
				if ordinal != 0 {
					continue
				}
				if _, err := store.db.ExecContext(ctx, `UPDATE provider_configs SET enabled=true WHERE tenant_id=$1`, tenant); err != nil {
					t.Fatal(err)
				}
				if _, err := store.ClaimPush(ctx, tenant, receiver.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "moving"}, TenantPushClaim{
					Source:                   TenantPushClaimSource{RegistrationID: source.ID, RegistrationVersion: source.RegistrationVersion, OwnershipVersion: first.OwnershipVersion},
					ExpectedOwnershipVersion: receiver.OwnershipVersion}); err != nil {
					t.Fatal(err)
				}
				if _, err := store.db.ExecContext(ctx, `UPDATE devices SET user_uid=$3,ownership_version=ownership_version+1 WHERE tenant_id=$1 AND id=$2`, tenant, second.ID, late); err != nil {
					t.Fatal(err)
				}
				if _, err := store.RegisterPush(ctx, tenant, second.ID, TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "replacement", ExpectedRegistrationID: &old.ID, ExpectedRegistrationVersion: old.RegistrationVersion}); err != nil {
					t.Fatal(err)
				}
				other, err := store.CreateTenantUserJob(ctx, tenant, late, &model.NotificationPayload{Title: "Independent"}, PushSchedule{})
				if err != nil {
					t.Fatal(err)
				}
				active, _ := claimScanBatch(t, store, tenant, other.ID)
				targets := reserveTargets(t, store, active, 500, 50, 2)
				acceptTargets(t, store, active, targets)
				finishBatch(t, store, active)
			}
			final, err := store.GetTenantJob(ctx, tenant, job.ID)
			if err != nil || final.TotalCount != 2 {
				t.Fatalf("duplicate selection %+v %v", final, err)
			}
			if lost {
				if final.Status != model.NotificationJobStatusFailed || final.SuccessCount != 1 || final.SkippedCount != 1 || final.Coverage != "partial" {
					t.Fatalf("lost window %+v", final)
				}
			} else if final.SkippedCount != 2 || final.Coverage != "complete" {
				t.Fatalf("skipped selection %+v", final)
			}
		})
	}
}

func TestPostgresPushCorruptWindowStops(t *testing.T) {
	for _, tc := range []struct{ name, mutation string }{
		{"lost", `DELETE FROM push_windows WHERE job_id=$1`},
		{"reordered", `UPDATE push_windows SET slots=jsonb_build_array(slots->1,slots->0) WHERE job_id=$1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store := tenantKeyManagementStore(t)
			tenant := tenantPushJobTestTenant(t, store)
			uid := enrollScanDevices(t, store, tenant, 2)
			job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Recover"}, PushSchedule{})
			if err != nil {
				t.Fatal(err)
			}
			b, _ := claimScanBatch(t, store, tenant, job.ID)
			r := reserveTargets(t, store, b, 500, 1, 1)
			if _, err := store.db.ExecContext(ctx, tc.mutation, job.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[0]); !errors.Is(err, ErrTenantPushRecipientStale) {
				t.Fatalf("corrupt admission %v", err)
			}
			if tc.name == "lost" {
				acceptTargets(t, store, b, r)
			} else {
				if _, err := store.db.ExecContext(ctx, "UPDATE push_batches SET lease_until=now() WHERE job_id=$1", job.ID); err != nil {
					t.Fatal(err)
				}
				b, _ = claimScanBatch(t, store, tenant, job.ID)
			}
			finishBatch(t, store, b)
			if j, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || j.Status != model.NotificationJobStatusFailed || j.Coverage != "partial" || j.SuccessCount != 0 || j.UnknownCount != 1 || j.SkippedCount != 1 {
				t.Fatalf("corrupt window %+v %v", j, err)
			}
		})
	}
}

func TestPostgresPushAdmittedBeforeExpiry(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 1)
	job, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Deadline"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, job.ID)
	r := reserveTargets(t, store, b, 500, 50, 1)
	if _, err := store.CheckTenantPushRecipient(ctx, b, r.Targets[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, "UPDATE publish_jobs SET expires_at=now() WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	runConcurrently(8, func(_ int) {
		if err := store.CheckpointTenantPush(ctx, b, r.ID, []PushResult{{Status: model.DeliveryStatusSuccess}}); err != nil {
			t.Error(err)
		}
	})
	finishBatch(t, store, b)
	if j, err := store.GetTenantJob(ctx, tenant, job.ID); err != nil || j.Status != model.NotificationJobStatusCompleted || j.SuccessCount != 1 || j.Coverage != "complete" {
		t.Fatalf("last acceptance %+v %v", j, err)
	}
}

func TestPostgresPushSkippedWindowCommitReplyLost(t *testing.T) {
	ctx := t.Context()
	store := tenantKeyManagementStore(t)
	tenant := tenantPushJobTestTenant(t, store)
	uid := enrollScanDevices(t, store, tenant, 129)
	if _, err := store.db.ExecContext(ctx, "UPDATE provider_configs SET enabled=false WHERE tenant_id=$1", tenant); err != nil {
		t.Fatal(err)
	}
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "active-project")
	if _, err := store.db.ExecContext(ctx, `
        UPDATE tokens SET provider_config_id=$2 WHERE tenant_id=$1 AND device_id=(
            SELECT id FROM devices WHERE tenant_id=$1 AND user_uid=$3 ORDER BY id DESC LIMIT 1)`, tenant, route, uid); err != nil {
		t.Fatal(err)
	}
	j, err := store.CreateTenantUserJob(ctx, tenant, uid, &model.NotificationPayload{Title: "Skipped window"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := claimScanBatch(t, store, tenant, j.ID)
	id := uuid.New()
	reserve := func() PushReservation {
		t.Helper()
		r, err := store.ReserveTenantPush(ctx, b, id, 128, 50)
		if err != nil || r.Done {
			t.Fatalf("reservation %+v %v", r, err)
		}
		return r
	}
	if r := reserve(); len(r.Targets) != 0 {
		t.Fatal("disabled route sent")
	}
	if retried := reserve(); len(retried.Targets) != 0 || retried.ID != id {
		t.Fatalf("replayed empty window advanced: %+v", retried)
	}
	id = uuid.New()
	r := reserve()
	if len(r.Targets) != 1 || r.Targets[0].ProviderRef.RouteID != route {
		t.Fatalf("reservation after lost reply %+v", r)
	}
	if retried := reserve(); !reflect.DeepEqual(retried, r) {
		t.Fatal("replaced a live reservation")
	}
	acceptTargets(t, store, b, r)
	finishBatch(t, store, b)
	if got, err := store.GetTenantJob(ctx, tenant, j.ID); err != nil || got.TotalCount != 129 || got.SkippedCount != 128 || got.SuccessCount != 1 || got.Coverage != "complete" {
		t.Fatalf("final job %+v %v", got, err)
	}
}
