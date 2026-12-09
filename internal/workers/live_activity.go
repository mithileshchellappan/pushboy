package workers

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type privateLAFanoutStore interface {
	PrivateLARecipients(context.Context, uuid.UUID, string, string, int) ([]string, error)
}

func FanoutPrivateLA(ctx context.Context, store privateLAFanoutStore, job model.LAJobItem, batchSize int, emit func(context.Context, model.LASendTask) error) error {
	if batchSize < 1 {
		return errors.New("private live activity batch size must be positive")
	}
	cursor := ""
	for {
		var ids []string
		err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			var err error
			ids, err = store.PrivateLARecipients(ctx, job.TenantID, job.DispatchID, cursor, batchSize)
			return err
		})
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := emit(ctx, model.LASendTask{LAJob: &job, Target: model.SendTarget{ReceiptID: id}}); err != nil {
				return err
			}
		}
		if len(ids) < batchSize {
			return nil
		}
		cursor = ids[len(ids)-1]
	}
}

type privateLADispatchStore interface {
	ClaimPrivateLAAttempt(context.Context, uuid.UUID, string, string, uuid.UUID) (storage.PrivateLAAttempt, error)
	CheckPrivateLAAttempt(context.Context, uuid.UUID, string, string, uuid.UUID) (storage.PrivateLAAttempt, error)
	AdmitPrivateLAAttempt(context.Context, uuid.UUID, string, string, uuid.UUID, storage.PrivateLAAttempt) error
	ApplyPrivateLAOutcome(context.Context, model.DeliveryReceipt) error
}

type privateLARoutes interface {
	SendPrivateLiveActivity(context.Context, model.ProviderRef, model.Platform, string, *model.LiveActivityRequest, dispatch.TenantAdmission) error
}

func DispatchPrivateLA(ctx context.Context, store privateLADispatchStore, routes privateLARoutes, task model.LASendTask, maxRetries int) error {
	job := task.LAJob
	id := task.Target.ReceiptID
	claimID := uuid.New()
	claimCtx, cancelClaim := context.WithTimeout(ctx, 30*time.Second)
	var attempt storage.PrivateLAAttempt
	var claimErr error
	err := storage.RetryTenantPushClaimOrOutcome(claimCtx, func(ctx context.Context) error {
		attempt, claimErr = store.ClaimPrivateLAAttempt(ctx, job.TenantID, job.DispatchID, id, claimID)
		if errors.Is(claimErr, storage.ErrPrivateLAAttemptDone) || errors.Is(claimErr, storage.ErrPrivateLAAttemptStale) {
			return nil
		}
		return claimErr
	})
	cancelClaim()
	if err != nil {
		return err
	}
	err = claimErr
	if errors.Is(err, storage.ErrPrivateLAAttemptDone) {
		return nil
	}
	if err == nil {
		sendCtx, cancelSend := context.WithTimeout(ctx, time.Minute)
		err = sendPrivateLA(sendCtx, store, routes, job, id, claimID, attempt)
		cancelSend()
	}

	receipt := privateLAReceipt(job, id, claimID, err, maxRetries)

	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancelPersist()
	return storage.RetryTenantPushClaimOrOutcome(persistCtx, func(ctx context.Context) error {
		return store.ApplyPrivateLAOutcome(ctx, receipt)
	})
}

func sendPrivateLA(ctx context.Context, store privateLADispatchStore, routes privateLARoutes, job *model.LAJobItem, id string, claimID uuid.UUID, attempt storage.PrivateLAAttempt) error {
	request := &model.LiveActivityRequest{
		Action: attempt.Job.Action, ActivityID: attempt.Job.ActivityID, ActivityType: attempt.Job.Activity,
		Payload: attempt.Job.Payload, Options: attempt.Job.Options, CreatedAt: attempt.Job.CreatedAt,
		Private:            &attempt.PrivateLiveActivityIdentity,
		RequestUpdateToken: attempt.Platform == model.APNS && attempt.Job.Action == model.LiveActivityActionStart && attempt.SupportsBroadcastChannels,
	}
	err := routes.SendPrivateLiveActivity(ctx, attempt.ProviderRef, attempt.Platform, attempt.Token, request, func(ctx context.Context, ref model.ProviderRef, version int64) error {
		if ref != attempt.ProviderRef || version != attempt.CredentialVersion {
			return model.ErrProviderAdmission
		}
		err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			return store.AdmitPrivateLAAttempt(ctx, job.TenantID, job.DispatchID, id, claimID, attempt)
		})
		switch {
		case errors.Is(err, storage.ErrPrivateLAAttemptStale), errors.Is(err, storage.ErrPrivateLAAttemptDone):
			return model.ErrProviderAdmission
		case err != nil:
			return model.ErrProviderAdmissionCheck
		}
		return nil
	})
	if errors.Is(err, model.ErrProviderRouteUnavailable) {
		checkErr := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			_, err := store.CheckPrivateLAAttempt(ctx, job.TenantID, job.DispatchID, id, claimID)
			return err
		})
		if errors.Is(checkErr, storage.ErrPrivateLAAttemptStale) {
			return checkErr
		}
	}
	return err
}

func privateLAReceipt(job *model.LAJobItem, id string, claimID uuid.UUID, err error, maxRetries int) model.DeliveryReceipt {
	receipt := model.DeliveryReceipt{
		ID: id, TenantID: job.TenantID, JobID: job.DispatchID, ClaimID: claimID,
		DispatchedAt: time.Now().UTC(), Status: model.DeliveryStatusFailed,
	}
	switch {
	case err == nil:
		receipt.Status = model.DeliveryStatusSuccess
	case errors.Is(err, storage.ErrPrivateLAAttemptStale), errors.Is(err, model.ErrProviderAdmission):
		receipt.Status = model.DeliveryStatusSkipped
		receipt.StatusReason = model.TenantPushReasonRecipientStale
	case errors.Is(err, model.ErrProviderOutcomeUnknown):
		receipt.Status = model.DeliveryStatusUnknown
		receipt.StatusReason = model.TenantPushReasonDeliveryUnknown
	case errors.Is(err, model.ErrProviderInvalidToken):
		receipt.StatusReason = model.TenantPushReasonInvalidRegistration
		receipt.InvalidateRegistration = true
		var dated *model.TokenInvalidSince
		if errors.As(err, &dated) {
			receipt.TokenInvalidSince = &dated.Time
		}
	case errors.Is(err, model.ErrProviderAuthorization):
		receipt.StatusReason = model.TenantPushReasonProviderUnavailable
	case errors.Is(err, model.ErrProviderRouteUnavailable), errors.Is(err, model.ErrProviderAdmissionCheck),
		errors.Is(err, model.ErrProviderUnavailable), errors.Is(err, model.ErrProviderTransientRefusal):
		receipt.StatusReason = model.TenantPushReasonProviderUnavailable
		receipt.RetryLimit = maxRetries
		var retryAfter *model.ProviderRetryAfter
		if errors.As(err, &retryAfter) {
			receipt.RetryAt = retryAfter.Time.UTC()
			receipt.RetryBackoff = retryAfter.Backoff
		}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		receipt.StatusReason = model.TenantPushReasonProviderUnavailable
	default:
		receipt.StatusReason = model.TenantPushReasonProviderRejected
	}
	return receipt
}
