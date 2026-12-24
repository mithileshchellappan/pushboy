package workers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

var ErrTenantPushPublicationAcknowledgement = errors.New("tenant push publication acknowledgement failed")

type tenantPushFanoutStore interface {
	AcknowledgeTenantPushJobPublication(ctx context.Context, tenantID uuid.UUID, jobID string) error
	GetTenantPushRecipientBatch(ctx context.Context, tenantID uuid.UUID, jobID, cursor string, batchSize int) ([]string, error)
	ScanTenantPushPage(ctx context.Context, tenantID uuid.UUID, jobID string, limit int) ([]string, bool, error)
	FinalizeTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error
}

func FanoutTenantPush(ctx context.Context, store tenantPushFanoutStore, batchSize int, job model.JobItem, emit func(context.Context, model.SendTask) error) error {
	if batchSize < 1 {
		return errors.New("tenant push batch size must be positive")
	}
	if err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		return store.AcknowledgeTenantPushJobPublication(ctx, job.TenantID, job.ID)
	}); err != nil {
		return fmt.Errorf("%w: %w", ErrTenantPushPublicationAcknowledgement, err)
	}
	cursor := ""
	scanSize := min(batchSize, 256)
	replay, done := true, false
	for !done {
		var ids []string
		err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			var err error
			if replay {
				ids, err = store.GetTenantPushRecipientBatch(ctx, job.TenantID, job.ID, cursor, batchSize)
				if err == nil {
					replay = len(ids) == batchSize
					if replay {
						cursor = ids[len(ids)-1]
					}
				}
			} else {
				ids, done, err = store.ScanTenantPushPage(ctx, job.TenantID, job.ID, scanSize)
				if err != nil {
					cursor, replay, done = "", true, false
				} else {
					scanSize = 2048
				}
			}
			return err
		})
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := emit(ctx, model.SendTask{Job: &job, Target: model.SendTarget{ReceiptID: id}}); err != nil {
				return err
			}
		}
	}
	return storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		return store.FinalizeTenantJobDispatch(ctx, job.TenantID, job.ID)
	})
}

type tenantPushDispatchStore interface {
	ClaimTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (storage.TenantPushAttempt, error)
	CheckTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (storage.TenantPushAttempt, error)
	ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error
}

type tenantPushDispatchRoutes interface {
	SendPush(ctx context.Context, ref model.ProviderRef, platform model.Platform, token string, payload *model.NotificationPayload, admit dispatch.TenantAdmission) error
}

func DispatchTenantPush(ctx context.Context, store tenantPushDispatchStore, routes tenantPushDispatchRoutes, task model.SendTask, outcomes pipeline.Pipeline[model.SendOutcome]) error {
	job := task.Job
	id := task.Target.ReceiptID
	claimID := uuid.New()
	var attempt storage.TenantPushAttempt
	err := storage.RetryTenantPushClaimOrOutcome(ctx, func(attemptCtx context.Context) error {
		var err error
		attempt, err = store.ClaimTenantPushRecipient(attemptCtx, job.TenantID, job.ID, id, claimID)
		return err
	})
	if errors.Is(err, storage.ErrTenantPushRecipientDone) {
		return nil
	}
	if err != nil && !errors.Is(err, storage.ErrTenantPushRecipientStale) {
		return err
	}
	var admittedRegistrationVersion int64
	var expired bool
	if err == nil {
		err = routes.SendPush(ctx, attempt.ProviderRef, attempt.Platform, attempt.Token, job.Payload, func(ctx context.Context, ref model.ProviderRef, version int64) error {
			current, e := checkTenantPushRecipient(ctx, store, job, id, claimID)
			switch {
			case errors.Is(e, storage.ErrTenantPushRecipientStale), errors.Is(e, storage.ErrTenantPushRecipientDone):
				expired = errors.Is(e, storage.ErrTenantPushExpired)
				return model.ErrProviderAdmission
			case e != nil:
				return model.ErrProviderAdmissionCheck
			case ref != current.ProviderRef || version != current.CredentialVersion || attempt.Token != current.Token:
				return model.ErrProviderAdmission
			}
			admittedRegistrationVersion = current.RegistrationVersion
			return nil
		})
		if errors.Is(err, model.ErrProviderRouteUnavailable) {
			if _, e := checkTenantPushRecipient(ctx, store, job, id, claimID); errors.Is(e, storage.ErrTenantPushRecipientStale) {
				err = e
			}
		}
	}
	receipt := model.DeliveryReceipt{
		ID: id, TenantID: job.TenantID, JobID: job.ID, ClaimID: claimID,
		DispatchedAt: time.Now().UTC(), Status: model.DeliveryStatusFailed,
	}
	switch {
	case err == nil:
		receipt.Status = model.DeliveryStatusSuccess
	case errors.Is(err, storage.ErrTenantPushRecipientStale), errors.Is(err, model.ErrProviderAdmission):
		receipt.Status = model.DeliveryStatusSkipped
		receipt.StatusReason = model.TenantPushReasonRecipientStale
		if expired || errors.Is(err, storage.ErrTenantPushExpired) {
			receipt.StatusReason = model.TenantPushReasonExpired
		}
	case errors.Is(err, model.ErrProviderOutcomeUnknown):
		receipt.Status = model.DeliveryStatusUnknown
		receipt.StatusReason = model.TenantPushReasonDeliveryUnknown
	case errors.Is(err, model.ErrProviderInvalidToken):
		receipt.StatusReason = model.TenantPushReasonInvalidRegistration
		receipt.InvalidateRegistration = true
		receipt.AdmittedRegistrationVersion = admittedRegistrationVersion
		var dated *model.TokenInvalidSince
		if errors.As(err, &dated) {
			receipt.TokenInvalidSince = &dated.Time
		}
	case errors.Is(err, model.ErrProviderRouteUnavailable), errors.Is(err, model.ErrProviderAuthorization),
		errors.Is(err, model.ErrProviderAdmissionCheck), errors.Is(err, model.ErrProviderUnavailable),
		errors.Is(err, model.ErrProviderTransientRefusal),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		receipt.StatusReason = model.TenantPushReasonProviderUnavailable
	default:
		receipt.StatusReason = model.TenantPushReasonProviderRejected
	}
	submitCtx, cancelSubmit := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	err = outcomes.Submit(submitCtx, model.SendOutcome{Task: task, Receipt: receipt})
	cancelSubmit()
	if err == nil {
		return nil
	}

	persist := func(ctx context.Context) error {
		return store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{receipt})
	}
	err = storage.RetryTenantPushClaimOrOutcome(ctx, persist)
	if err == nil || ctx.Err() == nil {
		return err
	}
	flushCtx, cancelFlush := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFlush()
	return storage.RetryTenantPushClaimOrOutcome(flushCtx, persist)
}

func checkTenantPushRecipient(ctx context.Context, store tenantPushDispatchStore, job *model.JobItem, id string, claimID uuid.UUID) (storage.TenantPushAttempt, error) {
	var current storage.TenantPushAttempt
	err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		var err error
		current, err = store.CheckTenantPushRecipient(ctx, job.TenantID, job.ID, id, claimID)
		return err
	})
	return current, err
}
