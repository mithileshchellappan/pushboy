package workers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

var ErrTenantPushPublication = errors.New("tenant push publication failed")

type tenantPushPlanStore interface {
	AcknowledgeTenantPushJobPublication(ctx context.Context, tenantID uuid.UUID, jobID string) error
	PlanTenantPush(ctx context.Context, tenantID uuid.UUID, jobID string) (model.PushPlan, error)
}

func PlanTenantPush(ctx context.Context, store tenantPushPlanStore, job model.JobItem, emit func(context.Context, model.PushBatch) error) error {
	if err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		return store.AcknowledgeTenantPushJobPublication(ctx, job.TenantID, job.ID)
	}); err != nil {
		return fmt.Errorf("%w: acknowledge job: %w", ErrTenantPushPublication, err)
	}
	var plan model.PushPlan
	if err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		var err error
		plan, err = store.PlanTenantPush(ctx, job.TenantID, job.ID)
		return err
	}); err != nil {
		return err
	}
	if job.Payload != nil {
		payload := *job.Payload
		payload.Data = make(map[string]string, len(job.Payload.Data)+1)
		maps.Copy(payload.Data, job.Payload.Data)
		payload.Data["notification_id"] = job.ID
		job.Payload = &payload
	}
	for _, ordinal := range plan.Ordinals {
		if err := emit(ctx, model.PushBatch{Job: job, Ordinal: ordinal, EstimatedMembers: plan.EstimatedMembers, RouteVersions: plan.RouteVersions}); err != nil {
			return fmt.Errorf("%w: offer batch %d: %w", ErrTenantPushPublication, ordinal, err)
		}
	}
	return nil
}

type tenantPushFanoutStore interface {
	ClaimTenantPushBatch(ctx context.Context, batch model.PushBatch, ttl time.Duration) (int64, error)
	RenewTenantPushBatch(ctx context.Context, batch model.PushBatch, generation int64, ttl time.Duration) (bool, error)
	RecordTenantPushBatchFailure(ctx context.Context, batch model.PushBatch, generation int64) error
	ScanTenantPushPage(ctx context.Context, batch model.PushBatch, generation int64, limit int) ([]string, bool, error)
	GetTenantPushRecipientBatch(ctx context.Context, tenantID uuid.UUID, jobID, cursor string, batchSize int) ([]string, error)
	FinalizeTenantJobDispatch(ctx context.Context, tenantID uuid.UUID, jobID string) error
}

func FanoutTenantPush(ctx context.Context, store tenantPushFanoutStore, batchSize int, batch model.PushBatch, emit func(context.Context, model.SendTask) error) error {
	if batchSize < 1 {
		return errors.New("tenant push batch size must be positive")
	}
	offer := func(ctx context.Context, ids []string) error {
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(ctx, model.SendTask{Job: &batch.Job, Target: model.SendTarget{ReceiptID: id}}); err != nil {
				return err
			}
		}
		return nil
	}
	if batch.Ordinal == model.PushBatchReplay {
		if err := replayPushReceipts(ctx, store, batch.Job, batchSize, offer); err != nil {
			return err
		}
	} else if err := scanPushBatch(ctx, store, batch, batchSize, 30*time.Second, offer); err != nil {
		return err
	}
	return storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		return store.FinalizeTenantJobDispatch(ctx, batch.Job.TenantID, batch.Job.ID)
	})
}

func replayPushReceipts(ctx context.Context, store tenantPushFanoutStore, job model.JobItem, batchSize int, offer func(context.Context, []string) error) error {
	cursor := ""
	for {
		var ids []string
		if err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			var err error
			ids, err = store.GetTenantPushRecipientBatch(ctx, job.TenantID, job.ID, cursor, batchSize)
			return err
		}); err != nil {
			return err
		}
		if err := offer(ctx, ids); err != nil {
			return err
		}
		if len(ids) < batchSize {
			return nil
		}
		cursor = ids[len(ids)-1]
	}
}

func scanPushBatch(ctx context.Context, store tenantPushFanoutStore, batch model.PushBatch, batchSize int, ttl time.Duration, offer func(context.Context, []string) error) error {
	var generation int64
	if err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		var err error
		generation, err = store.ClaimTenantPushBatch(ctx, batch, ttl)
		return err
	}); err != nil || generation == 0 {
		return err
	}
	lease, cancel := context.WithCancelCause(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(ttl / 3)
		defer ticker.Stop()
		for {
			select {
			case <-lease.Done():
				return
			case <-ticker.C:
				renew, stop := context.WithTimeout(lease, ttl/2)
				var ok bool
				err := storage.RetryTenantPushDB(renew, func(ctx context.Context) error {
					var err error
					ok, err = store.RenewTenantPushBatch(ctx, batch, generation, ttl)
					return err
				})
				stop()
				if err != nil || !ok {
					cancel(err)
					return
				}
			}
		}
	}()
	defer func() {
		cancel(nil)
		<-stopped
	}()
	limit := min(batchSize, 128)
	if batch.EstimatedMembers > 1024 {
		limit = min(limit, 64)
	}
	for ; ; limit = 2048 {
		var ids []string
		var done, retry bool
		err := storage.RetryTenantPushDB(lease, func(ctx context.Context) error {
			if retry {
				retry = false
				if err := replayPushReceipts(ctx, store, batch.Job, batchSize, offer); err != nil {
					return err
				}
			}
			var err error
			ids, done, err = store.ScanTenantPushPage(ctx, batch, generation, limit)
			retry = err != nil
			return err
		})
		if err != nil && retry && lease.Err() == nil {
			recordErr := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
				return store.RecordTenantPushBatchFailure(ctx, batch, generation)
			})
			return errors.Join(err, recordErr)
		}
		if err == nil && done {
			cancel(nil)
			return offer(ctx, ids)
		}
		if err == nil {
			err = offer(lease, ids)
		}
		if err != nil {
			if lease.Err() != nil {
				return context.Cause(lease)
			}
			return err
		}
	}
}

type tenantPushDispatchStore interface {
	ClaimTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (storage.TenantPushAttempt, error)
	CheckTenantPushRecipient(ctx context.Context, tenantID uuid.UUID, jobID, receiptID string, claimID uuid.UUID) (storage.TenantPushAttempt, error)
	ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error
}

type tenantPushDispatchRoutes interface {
	SendPush(ctx context.Context, ref model.ProviderRef, platform model.Platform, version int64, token string, payload *model.NotificationPayload, admit dispatch.TenantAdmission) error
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
		err = routes.SendPush(ctx, attempt.ProviderRef, attempt.Platform, attempt.CredentialVersion, attempt.Token, job.Payload, func(ctx context.Context, ref model.ProviderRef, version int64) error {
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
	case errors.Is(err, model.ErrProviderPayloadTooLarge):
		receipt.StatusReason = model.TenantPushReasonPayloadTooLarge
	case errors.Is(err, model.ErrProviderThirdPartyAuth):
		receipt.StatusReason = model.TenantPushReasonThirdPartyAuth
	case errors.Is(err, model.ErrProviderRegistrationMismatch):
		receipt.StatusReason = model.TenantPushReasonRegistrationMismatch
		receipt.InvalidateRegistration = true
		receipt.AdmittedRegistrationVersion = admittedRegistrationVersion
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
