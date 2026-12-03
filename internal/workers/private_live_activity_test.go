package workers

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type privateLATestStore struct {
	attempt  storage.PrivateLAAttempt
	check    func() (storage.PrivateLAAttempt, error)
	claim    uuid.UUID
	receipts []model.DeliveryReceipt
}

func (s *privateLATestStore) ClaimPrivateLAAttempt(_ context.Context, tenant uuid.UUID, dispatchID, id string, claim uuid.UUID) (storage.PrivateLAAttempt, error) {
	if tenant != s.attempt.ProviderRef.TenantID || dispatchID != "dispatch" || id != "receipt" {
		return storage.PrivateLAAttempt{}, storage.ErrPrivateLAAttemptStale
	}
	s.claim = claim
	return s.attempt, nil
}

func (s *privateLATestStore) CheckPrivateLAAttempt(_ context.Context, tenant uuid.UUID, dispatchID, id string, claim uuid.UUID) (storage.PrivateLAAttempt, error) {
	if tenant != s.attempt.ProviderRef.TenantID || dispatchID != "dispatch" || id != "receipt" || claim != s.claim {
		return storage.PrivateLAAttempt{}, storage.ErrPrivateLAAttemptStale
	}
	return s.check()
}

func (s *privateLATestStore) AdmitPrivateLAAttempt(ctx context.Context, tenant uuid.UUID, dispatchID, id string, claim uuid.UUID, expected storage.PrivateLAAttempt) error {
	current, err := s.CheckPrivateLAAttempt(ctx, tenant, dispatchID, id, claim)
	if err != nil {
		return err
	}
	if !expected.MatchesAdmission(current) {
		return storage.ErrPrivateLAAttemptStale
	}
	return nil
}

func (s *privateLATestStore) ApplyPrivateLAOutcome(ctx context.Context, receipt model.DeliveryReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.receipts = append(s.receipts, receipt)
	return nil
}

type privateLARouteFunc func(context.Context, model.ProviderRef, model.Platform, string, *model.LiveActivityRequest, dispatch.TenantAdmission) error

func (f privateLARouteFunc) SendPrivateLiveActivity(ctx context.Context, ref model.ProviderRef, platform model.Platform, token string, req *model.LiveActivityRequest, admit dispatch.TenantAdmission) error {
	return f(ctx, ref, platform, token, req, admit)
}

func TestPrivateLASenderUsesStoredRequestAndSettlesOutcome(t *testing.T) {
	tenantID, routeID := uuid.New(), uuid.New()
	retryAt := time.Now().Add(time.Minute)
	identity := model.PrivateLiveActivityIdentity{
		InstanceID: uuid.New(), InstallationID: uuid.New(), OwnershipVersion: 2, DispatchVersion: 1,
	}
	for _, tc := range []struct {
		name        string
		change      func(storage.PrivateLAAttempt) (storage.PrivateLAAttempt, error)
		result      error
		want        model.DeliveryStatus
		reason      string
		wantCalls   int
		cancel      bool
		noRetries   bool
		wantRetry   int
		wantRetryAt time.Time
		wantBackoff time.Duration
	}{
		{name: "persists after sender cancellation", want: model.DeliveryStatusSuccess, wantCalls: 1, cancel: true},
		{name: "ownership changed", change: func(attempt storage.PrivateLAAttempt) (storage.PrivateLAAttempt, error) {
			return attempt, storage.ErrPrivateLAAttemptStale
		}, want: model.DeliveryStatusSkipped, reason: model.TenantPushReasonRecipientStale},
		{name: "credential version changed", change: func(attempt storage.PrivateLAAttempt) (storage.PrivateLAAttempt, error) {
			attempt.CredentialVersion++
			return attempt, nil
		}, want: model.DeliveryStatusSkipped, reason: model.TenantPushReasonRecipientStale},
		{name: "dispatch identity changed", change: func(attempt storage.PrivateLAAttempt) (storage.PrivateLAAttempt, error) {
			attempt.DispatchVersion++
			return attempt, nil
		}, want: model.DeliveryStatusSkipped, reason: model.TenantPushReasonRecipientStale},
		{name: "provider detail stays private", result: fmt.Errorf("token-secret and payload-secret"), want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderRejected, wantCalls: 1},
		{name: "uncertain provider result", result: fmt.Errorf("%w: %w", model.ErrProviderOutcomeUnknown, context.DeadlineExceeded), want: model.DeliveryStatusUnknown,
			reason: model.TenantPushReasonDeliveryUnknown, wantCalls: 1},
		{name: "transient provider refusal", result: model.ErrProviderTransientRefusal, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1, wantRetry: 3},
		{name: "pre-submission failure", result: model.ErrProviderUnavailable, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1, wantRetry: 3},
		{name: "provider authorization failure", result: model.ErrProviderAuthorization, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1},
		{name: "unclassified cancellation", result: context.Canceled, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1},
		{name: "unclassified timeout", result: context.DeadlineExceeded, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1},
		{name: "provider retry delay", result: &model.ProviderRetryAfter{Time: retryAt, Backoff: 10 * time.Second}, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1, wantRetry: 3, wantRetryAt: retryAt, wantBackoff: 10 * time.Second},
		{name: "invalid registration", result: model.ErrProviderInvalidToken, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonInvalidRegistration, wantCalls: 1},
		{name: "disabled retries", result: model.ErrProviderTransientRefusal, want: model.DeliveryStatusFailed,
			reason: model.TenantPushReasonProviderUnavailable, wantCalls: 1, noRetries: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &privateLATestStore{attempt: storage.PrivateLAAttempt{
				TenantPushAttempt: storage.TenantPushAttempt{Token: "token-secret", Platform: model.APNS,
					ProviderRef: model.ProviderRef{TenantID: tenantID, RouteID: routeID}, CredentialVersion: 3},
				PrivateLiveActivityIdentity: identity,
				Job:                         model.LAJobItem{Action: model.LiveActivityActionStart, ActivityID: "order", Activity: "Order", Payload: []byte(`{"private":true}`)},
				TokenID:                     "b7d38c10-1454-46ff-af18-82f047829664", SupportsBroadcastChannels: true,
			}}
			store.check = func() (storage.PrivateLAAttempt, error) {
				if tc.change != nil {
					return tc.change(store.attempt)
				}
				return store.attempt, nil
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			routes := privateLARouteFunc(func(ctx context.Context, ref model.ProviderRef, platform model.Platform, token string, req *model.LiveActivityRequest, admit dispatch.TenantAdmission) error {
				if req.ActivityID != "order" || req.Action != model.LiveActivityActionStart || string(req.Payload) != `{"private":true}` ||
					req.InputPushChannel != "" || !req.RequestUpdateToken || req.Private == nil || *req.Private != identity ||
					ref.TenantID != tenantID || ref.RouteID != routeID || platform != model.APNS || token != "token-secret" {
					t.Fatalf("sender prepared the wrong private provider request: %+v", req)
				}
				if err := admit(ctx, ref, 3); err != nil {
					return err
				}
				calls++
				if tc.cancel {
					cancel()
				}
				return tc.result
			})
			task := model.LASendTask{
				LAJob:     &model.LAJobItem{TenantID: tenantID, DispatchID: "dispatch", Action: model.LiveActivityActionEnd},
				Target:    model.SendTarget{ReceiptID: "receipt", Token: "untrusted"},
				ChannelID: "untrusted-channel",
			}
			maxRetries := 3
			if tc.noRetries {
				maxRetries = 0
			}
			if err := DispatchPrivateLA(ctx, store, routes, task, maxRetries); err != nil {
				t.Fatal(err)
			}
			if len(store.receipts) != 1 {
				t.Fatalf("sender persisted %d outcomes", len(store.receipts))
			}
			receipt := store.receipts[0]
			if calls != tc.wantCalls || receipt.ID != "receipt" || receipt.JobID != "dispatch" || receipt.TenantID != tenantID ||
				receipt.ClaimID == uuid.Nil || receipt.ClaimID != store.claim || receipt.Status != tc.want || receipt.StatusReason != tc.reason ||
				receipt.RetryLimit != tc.wantRetry || receipt.RetryBackoff != tc.wantBackoff || !receipt.RetryAt.Equal(tc.wantRetryAt) {
				t.Fatalf("provider calls=%d, receipt=%+v", calls, receipt)
			}
		})
	}
}
