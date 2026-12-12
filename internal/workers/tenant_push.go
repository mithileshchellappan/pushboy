package workers

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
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
	FinalizeTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error
}

type PushFanout struct {
	active    atomic.Int64
	store     tenantPushFanoutStore
	readers   chan struct{}
	batchSize int
}

func NewPushFanout(store tenantPushFanoutStore, workers, batchSize int) *PushFanout {
	return &PushFanout{store: store, readers: make(chan struct{}, workers), batchSize: batchSize}
}

func (f *PushFanout) read(ctx context.Context, op func(context.Context) error) error {
	return storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		select {
		case f.readers <- struct{}{}:
			defer func() { <-f.readers }()
			return op(ctx)
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func (f *PushFanout) Run(ctx context.Context, job model.JobItem, emit func(context.Context, *model.JobItem, []string) error) error {
	if f.batchSize < 1 {
		return errors.New("tenant push batch size must be positive")
	}
	if err := f.read(ctx, func(ctx context.Context) error {
		return f.store.AcknowledgeTenantPushJobPublication(ctx, job.TenantID, job.ID)
	}); err != nil {
		return fmt.Errorf("%w: %w", ErrTenantPushPublicationAcknowledgement, err)
	}
	f.active.Add(1)
	defer f.active.Add(-1)
	cursor := ""
	for {
		// Share the reader page budget between active campaigns.
		limit := max(1, min(f.batchSize, f.batchSize*cap(f.readers)/int(f.active.Load())))
		var ids []string
		err := f.read(ctx, func(ctx context.Context) error {
			var err error
			ids, err = f.store.GetTenantPushRecipientBatch(ctx, job.TenantID, job.ID, cursor, limit)
			return err
		})
		if err != nil {
			return err
		}
		if len(ids) > 0 {
			cursor = ids[len(ids)-1]
			if err := emit(ctx, &job, ids); err != nil {
				return err
			}
		}
		if len(ids) < limit {
			break
		}
	}
	return f.read(ctx, func(ctx context.Context) error {
		return f.store.FinalizeTenantJobDispatch(ctx, job.TenantID, job.ID)
	})
}

type tenantPushDispatchStore interface {
	ClaimTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (storage.TenantPushAttempt, error)
	CheckTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (storage.TenantPushAttempt, error)
	ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error
}

type tenantPushDispatchRoutes interface {
	SendPush(ctx context.Context, attempt storage.TenantPushAttempt, payload *model.NotificationPayload, admit dispatch.TenantAdmission) error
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
	if err == nil {
		err = routes.SendPush(ctx, attempt, job.Payload, func(ctx context.Context, ref model.ProviderRef, version int64) error {
			current, e := checkTenantPushRecipient(ctx, store, job, id, claimID)
			switch {
			case errors.Is(e, storage.ErrTenantPushRecipientStale), errors.Is(e, storage.ErrTenantPushRecipientDone):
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
