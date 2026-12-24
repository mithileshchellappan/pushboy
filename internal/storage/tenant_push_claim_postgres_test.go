package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPostgresCompetingPushClaims(t *testing.T) {
	store := tenantKeyManagementStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tenant := pushRegistrationTestTenant(t, store)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	source := enrollPushRegistrationTestDevice(t, store, tenant)
	targets := []TenantInstallation{
		enrollPushRegistrationTestDevice(t, store, tenant),
		enrollPushRegistrationTestDevice(t, store, tenant),
	}
	original := TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route, Token: "reinstalled"}
	prior, err := store.RegisterPush(ctx, tenant, source.ID, original)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := TenantPushClaimSource{
		RegistrationID: prior.ID, RegistrationVersion: prior.RegistrationVersion, OwnershipVersion: source.OwnershipVersion,
	}
	var changes [2]TenantPushRegistrationChange
	for i, target := range targets {
		changes[i] = original
		changes[i].OperationID = uuid.New()
		var bound *PushEndpointBoundError
		if _, err := store.RegisterPush(ctx, tenant, target.ID, changes[i]); !errors.Is(err, ErrPushRegistrationConflict) ||
			!errors.As(err, &bound) || bound.Source != snapshot {
			t.Fatalf("discover bound endpoint for target %d: %+v, %v", i, bound, err)
		}
		changes[i].OperationID = uuid.New()
	}
	claim := TenantPushClaim{Source: snapshot, ExpectedOwnershipVersion: targets[0].OwnershipVersion}
	var registrations [2]TenantPushRegistration
	var errs [2]error
	runConcurrently(2, func(i int) {
		registrations[i], errs[i] = store.ClaimPush(ctx, tenant, targets[i].ID, changes[i], claim)
	})
	winner, loser := 0, 1
	if errs[1] == nil {
		winner, loser = 1, 0
	}
	registered, targetChange := registrations[winner], changes[winner]
	if errs[winner] != nil || !registered.Valid || registered.ID == uuid.Nil || registered.ID == prior.ID ||
		registered.RegistrationVersion != 1 || !errors.Is(errs[loser], ErrPushRegistrationConflict) ||
		!registered.ConfirmedAt.After(prior.ConfirmedAt) || !registered.InvalidatedAt.IsZero() || registered.InvalidationReason != "" {
		t.Fatalf("competing claims: %+v, %v", registrations, errs)
	}
	if _, err := store.GetPushRegistration(ctx, tenant, targets[loser].ID); !errors.Is(err, Errors.NotFound) {
		t.Fatalf("losing target registration: %v", err)
	}
	prior.Valid = false
	prior.RegistrationVersion++
	current, err := store.GetPushRegistration(ctx, tenant, source.ID)
	prior.InvalidatedAt = current.InvalidatedAt
	prior.InvalidationReason = "endpoint_claimed"
	if err != nil || current != prior || current.InvalidatedAt.IsZero() || current.InvalidatedAt.Before(current.ConfirmedAt) {
		t.Fatalf("displaced source registration: %+v, %v", current, err)
	}
	if _, err := store.RegisterPush(ctx, tenant, source.ID, original); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("ordinary source retry: %v", err)
	}
	if replay, err := store.ClaimPush(ctx, tenant, targets[winner].ID, targetChange, claim); err != nil || replay != registered {
		t.Fatalf("exact claim retry: %+v, %v", replay, err)
	}
	if _, err := store.RegisterPush(ctx, tenant, targets[winner].ID, targetChange); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("claim operation reused by ordinary registration: %v", err)
	}
	if err := store.DeleteTenantUser(ctx, tenant, source.UID); err != nil {
		t.Fatal(err)
	}
	if replay, err := store.ClaimPush(ctx, tenant, targets[winner].ID, targetChange, claim); err != nil || replay != registered {
		t.Fatalf("exact claim retry after source deletion: %+v, %v", replay, err)
	}
	if current, err := store.GetPushRegistration(ctx, tenant, targets[winner].ID); err != nil || current != registered {
		t.Fatalf("target registration after source deletion: %+v, %v", current, err)
	}
}

func TestPostgresPushClaimGenerationsAndScope(t *testing.T) {
	store := tenantKeyManagementStore(t)
	ctx := t.Context()
	tenant, foreignTenant := tenantPushJobTestTenant(t, store), pushRegistrationTestTenant(t, store)
	route := pushRegistrationTestProvider(t, store, tenant, model.FCM, "production", "test-project")
	foreignRoute := pushRegistrationTestProvider(t, store, foreignTenant, model.FCM, "production", "test-project")
	identify := func(device TenantInstallation, identification InstallationIdentification) TenantInstallation {
		t.Helper()
		updated, err := store.IdentifyInstallation(ctx, tenant, device.ID, InstallationOwnershipChange{
			OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion,
		}, identification)
		if err != nil {
			t.Fatal(err)
		}
		return updated
	}
	account := InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "account", ExternalID: "one"}}
	other := InstallationIdentification{Identity: &TenantUserIdentity{Namespace: "account", ExternalID: "two"}}
	source := identify(enrollPushRegistrationTestDevice(t, store, tenant), account)
	target := identify(enrollPushRegistrationTestDevice(t, store, tenant), account)
	sibling := identify(enrollPushRegistrationTestDevice(t, store, tenant), account)
	foreignDevice := enrollPushRegistrationTestDevice(t, store, foreignTenant)
	register := func(tenant, device, route uuid.UUID, token string) TenantPushRegistration {
		t.Helper()
		registration, err := store.RegisterPush(ctx, tenant, device, TenantPushRegistrationChange{
			OperationID: uuid.New(), ProviderConfigID: route, Token: token,
		})
		if err != nil {
			t.Fatal(err)
		}
		return registration
	}
	sourceRegistration := register(tenant, source.ID, route, "common-endpoint")
	oldTarget := register(tenant, target.ID, route, "previous-target-endpoint")
	siblingRegistration := register(tenant, sibling.ID, route, "separate-sibling-endpoint")
	foreignRegistration := register(foreignTenant, foreignDevice.ID, foreignRoute, "common-endpoint")
	change := TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: "common-endpoint",
		ExpectedRegistrationID: &oldTarget.ID, ExpectedRegistrationVersion: oldTarget.RegistrationVersion,
	}
	initialSourceOwner, initialTargetOwner := source.OwnershipVersion, target.OwnershipVersion
	foreignChange := TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: foreignRoute, Token: change.Token,
		ExpectedRegistrationID: &foreignRegistration.ID, ExpectedRegistrationVersion: foreignRegistration.RegistrationVersion,
	}
	foreignClaim := TenantPushClaim{
		Source: TenantPushClaimSource{
			RegistrationID: sourceRegistration.ID, RegistrationVersion: sourceRegistration.RegistrationVersion,
			OwnershipVersion: initialSourceOwner,
		},
		ExpectedOwnershipVersion: foreignDevice.OwnershipVersion,
	}
	if _, err := store.ClaimPush(ctx, foreignTenant, foreignDevice.ID, foreignChange, foreignClaim); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("claim using a foreign source: %v", err)
	}

	source = identify(identify(source, other), account)
	target = identify(identify(target, other), account)
	confirmed, err := store.RegisterPush(ctx, tenant, source.ID, TenantPushRegistrationChange{
		OperationID: uuid.New(), ProviderConfigID: route, Token: change.Token,
		ExpectedRegistrationID: &sourceRegistration.ID, ExpectedRegistrationVersion: sourceRegistration.RegistrationVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	currentClaim := TenantPushClaim{
		Source: TenantPushClaimSource{
			RegistrationID: confirmed.ID, RegistrationVersion: confirmed.RegistrationVersion, OwnershipVersion: source.OwnershipVersion,
		},
		ExpectedOwnershipVersion: target.OwnershipVersion,
	}
	staleSourceOwner, staleSourceRegistration, staleTargetOwner := currentClaim, currentClaim, currentClaim
	staleSourceOwner.Source.OwnershipVersion = initialSourceOwner
	staleSourceRegistration.Source.RegistrationVersion = sourceRegistration.RegistrationVersion
	staleTargetOwner.ExpectedOwnershipVersion = initialTargetOwner
	for name, stale := range map[string]TenantPushClaim{
		"source ownership": staleSourceOwner, "source registration": staleSourceRegistration, "target ownership": staleTargetOwner,
	} {
		if _, err := store.ClaimPush(ctx, tenant, target.ID, change, stale); !errors.Is(err, ErrPushRegistrationConflict) {
			t.Fatalf("claim with stale %s: %v", name, err)
		}
	}
	staleTarget := change
	staleID := uuid.New()
	staleTarget.ExpectedRegistrationID = &staleID
	if _, err := store.ClaimPush(ctx, tenant, target.ID, staleTarget, currentClaim); !errors.Is(err, ErrPushRegistrationConflict) {
		t.Fatalf("claim with stale target registration: %v", err)
	}
	job, err := store.CreateTenantUserJob(ctx, tenant, target.UID, &model.NotificationPayload{Title: "Before claim"}, PushSchedule{})
	if err != nil {
		t.Fatal(err)
	}
	scanTenantPushJob(t, store, tenant, job.ID, 3)
	recipients, err := store.ListTenantJobReceipts(ctx, tenant, job.ID, "", 4)
	if err != nil || len(recipients) != 3 {
		t.Fatalf("recipients before claim: %+v, %v", recipients, err)
	}
	var late []model.DeliveryReceipt
	for _, recipient := range recipients {
		if recipient.DeviceID == sibling.ID {
			continue
		}
		outcome := model.DeliveryReceipt{
			TenantID: tenant, JobID: job.ID, ID: recipient.ID, ClaimID: uuid.New(), Status: model.DeliveryStatusFailed,
			StatusReason: model.TenantPushReasonInvalidRegistration, InvalidateRegistration: true, DispatchedAt: time.Now().UTC(),
		}
		if _, err := store.ClaimTenantPushRecipient(ctx, tenant, job.ID, recipient.ID, outcome.ClaimID); err != nil {
			t.Fatal(err)
		}
		admitted, err := store.CheckTenantPushRecipient(ctx, tenant, job.ID, recipient.ID, outcome.ClaimID)
		if err != nil {
			t.Fatal(err)
		}
		outcome.AdmittedRegistrationVersion = admitted.RegistrationVersion
		late = append(late, outcome)
	}
	claimed, err := store.ClaimPush(ctx, tenant, target.ID, change, currentClaim)
	if err != nil || !claimed.Valid || claimed.ID == oldTarget.ID || claimed.ID == confirmed.ID ||
		claimed.RegistrationVersion != oldTarget.RegistrationVersion+1 {
		t.Fatalf("replace target registration: %+v, %v", claimed, err)
	}
	if err := store.ApplyPushOutcomeBatch(ctx, late); err != nil {
		t.Fatal(err)
	}
	active, err := store.ListTenantUserPushRegistrations(ctx, tenant, target.UID)
	want := map[uuid.UUID]TenantUserPushRegistration{
		claimed.ID:             {TenantPushRegistration: claimed, OwnershipVersion: target.OwnershipVersion},
		siblingRegistration.ID: {TenantPushRegistration: siblingRegistration, OwnershipVersion: sibling.OwnershipVersion},
	}
	if err != nil || len(active) != len(want) {
		t.Fatalf("same-account registrations after old provider callbacks: %+v, %v", active, err)
	}
	for _, registration := range active {
		if registration != want[registration.ID] {
			t.Fatalf("unexpected registration after old provider callbacks: %+v", registration)
		}
		delete(want, registration.ID)
	}
	if current, err := store.GetPushRegistration(ctx, foreignTenant, foreignDevice.ID); err != nil || current != foreignRegistration {
		t.Fatalf("foreign registration after claim: %+v, %v", current, err)
	}
}
