package workers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

var ErrTenantPushPublication = errors.New("tenant push publication failed")

type tenantPushPlanStore interface {
	PlanTenantPush(ctx context.Context, tenantID uuid.UUID, jobID string) (model.PushPlan, error)
}

func PlanTenantPush(ctx context.Context, store tenantPushPlanStore, job model.JobItem, emit func(context.Context, model.PushBatch) error) error {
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
	ReserveTenantPush(context.Context, model.PushBatch, uuid.UUID, int, int) (storage.PushReservation, error)
	CheckpointTenantPush(context.Context, model.PushBatch, uuid.UUID, []storage.PushResult) error
	FinalizeTenantJobDispatch(context.Context, uuid.UUID, string) error
}

type PushTask struct {
	Batch   *model.PushBatch
	Target  storage.PushTarget
	results chan<- storage.PushResult
	lease   context.Context
}

func FanoutTenantPush(ctx context.Context, store tenantPushFanoutStore, batchSize, senders int, batch model.PushBatch, emit func(context.Context, PushTask) error) error {
	return scanPushBatch(ctx, store, batch, batchSize, min(50, senders), 30*time.Second, emit)
}

func scanPushBatch(ctx context.Context, store tenantPushFanoutStore, batch model.PushBatch, batchSize, group int, ttl time.Duration, emit func(context.Context, PushTask) error) error {
	var generation int64
	if err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
		var err error
		generation, err = store.ClaimTenantPushBatch(ctx, batch, ttl)
		return err
	}); err != nil || generation == 0 {
		return err
	}
	batch.Generation = generation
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
	for ; ; limit = 500 {
		id := uuid.New()
		var r storage.PushReservation
		err := storage.RetryTenantPushReservation(lease, func(ctx context.Context) error {
			var err error
			r, err = store.ReserveTenantPush(ctx, batch, id, limit, group)
			return err
		})
		if err != nil {
			if lease.Err() != nil {
				return context.Cause(lease)
			}
			return errors.Join(err, storage.RetryTenantPushDB(ctx, func(ctx context.Context) error { return store.RecordTenantPushBatchFailure(ctx, batch, generation) }))
		}
		if r.Done {
			cancel(nil)
			return storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
				return store.FinalizeTenantJobDispatch(ctx, batch.Job.TenantID, batch.Job.ID)
			})
		}
		if len(r.Targets) == 0 {
			continue
		}
		if err := sendPushGroup(lease, store, batch, r, emit); err != nil {
			return err
		}
	}
}

func sendPushGroup(ctx context.Context, store tenantPushFanoutStore, batch model.PushBatch, r storage.PushReservation, emit func(context.Context, PushTask) error) error {
	if batch.Job.Payload != nil {
		payload := *batch.Job.Payload
		payload.ExpiresAt = r.ExpiresAt
		batch.Job.Payload = &payload
	}
	replies := make(chan storage.PushResult, len(r.Targets))
	var offerErr error
	for _, target := range r.Targets {
		if offerErr == nil {
			offerErr = emit(ctx, PushTask{Batch: &batch, Target: target, results: replies, lease: ctx})
		}
		if offerErr != nil {
			replies <- pushResult(target, model.ErrProviderUnavailable, 0)
		}
	}
	results := make([]storage.PushResult, 0, len(r.Targets))
	done := ctx.Done()
	var timeout <-chan time.Time
drain:
	for len(results) < len(r.Targets) {
		select {
		case result := <-replies:
			results = append(results, result)
		case <-done:
			offerErr = context.Cause(ctx)
			done = nil
			timeout = time.After(500 * time.Millisecond)
		case <-timeout:
			break drain
		}
	}
	if len(results) == 0 {
		return offerErr
	}
	persist := func(ctx context.Context) error { return store.CheckpointTenantPush(ctx, batch, r.ID, results) }
	write, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := storage.RetryTenantPushClaimOrOutcome(write, persist)
	if err != nil && ctx.Err() != nil {
		flush, stop := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer stop()
		err = storage.RetryTenantPushClaimOrOutcome(flush, persist)
	}
	return errors.Join(offerErr, err)
}

type tenantPushDispatchStore interface {
	CheckTenantPushRecipient(context.Context, model.PushBatch, storage.PushTarget) (storage.TenantPushAttempt, error)
}

type tenantPushDispatchRoutes interface {
	SendPush(context.Context, model.ProviderRef, model.Platform, int64, string, *model.NotificationPayload, dispatch.TenantAdmission) error
}

func DispatchTenantPush(store tenantPushDispatchStore, routes tenantPushDispatchRoutes, task PushTask) {
	ctx := task.lease
	t := task.Target
	var admitted int64
	admit := func(ctx context.Context, ref model.ProviderRef, version int64) error {
		var a storage.TenantPushAttempt
		err := storage.RetryTenantPushDB(ctx, func(ctx context.Context) error {
			var err error
			a, err = store.CheckTenantPushRecipient(ctx, *task.Batch, t)
			return err
		})
		if errors.Is(err, storage.ErrTenantPushRecipientStale) {
			return model.ErrProviderAdmission
		}
		if err != nil {
			return model.ErrProviderAdmissionCheck
		}
		if a.ProviderRef != ref || a.CredentialVersion != version || t.Token != a.Token || t.Platform != a.Platform {
			return model.ErrProviderAdmission
		}
		admitted = a.RegistrationVersion
		return nil
	}
	err := model.ErrProviderAdmission
	if t.Token != "" && task.Batch.Job.Payload != nil {
		err = routes.SendPush(ctx, t.ProviderRef, t.Platform, t.CredentialVersion, t.Token, task.Batch.Job.Payload, admit)
		if errors.Is(err, model.ErrProviderRouteUnavailable) && errors.Is(admit(ctx, t.ProviderRef, t.CredentialVersion), model.ErrProviderAdmission) {
			err = model.ErrProviderAdmission
		}
	}
	task.results <- pushResult(t, err, admitted)
}

func pushResult(t storage.PushTarget, err error, admitted int64) storage.PushResult {
	r := storage.PushResult{Slot: t.Slot, Status: model.DeliveryStatusFailed}
	switch {
	case err == nil:
		r.Status = model.DeliveryStatusSuccess
	case errors.Is(err, model.ErrProviderAdmission):
		r.Status = model.DeliveryStatusSkipped
	case errors.Is(err, model.ErrProviderOutcomeUnknown):
		r.Status = model.DeliveryStatusUnknown
		r.Reason = model.TenantPushReasonDeliveryUnknown
	case errors.Is(err, model.ErrProviderMismatch):
		r.Reason = model.TenantPushReasonMismatch
		r.AdmittedVersion = admitted
	case errors.Is(err, model.ErrThirdPartyAuth):
		r.Reason = model.TenantPushReasonThirdPartyAuth
	case errors.Is(err, model.ErrProviderInvalidToken):
		r.Reason = model.TenantPushReasonInvalidRegistration
		r.AdmittedVersion = admitted
		var dated *model.TokenInvalidSince
		if errors.As(err, &dated) {
			r.InvalidSince = &dated.Time
		}
	case errors.Is(err, model.ErrProviderUnavailable), errors.Is(err, model.ErrProviderAdmissionCheck), errors.Is(err, model.ErrProviderTransientRefusal):
		r.Reason = model.TenantPushReasonProviderUnavailable
		if t.Attempts < t.RetryLimit {
			now := time.Now()
			delay := min(30*time.Second, 100*time.Millisecond<<min(10, t.Attempts))
			var hint *model.ProviderRetryAfter
			if errors.As(err, &hint) {
				if !hint.Time.IsZero() {
					delay = max(delay, hint.Time.Sub(now))
				} else {
					delay = max(delay, hint.Backoff)
				}
			}
			retry := now.Add(delay).Add(rand.N(min(delay/4, time.Second)))
			r.RetryAt = &retry
			r.Status = model.DeliveryStatusPending
		}
	case errors.Is(err, model.ErrProviderAuthorization), errors.Is(err, model.ErrProviderRouteUnavailable):
		r.Reason = model.TenantPushReasonProviderUnavailable
	default:
		r.Reason = model.TenantPushReasonProviderRejected
	}
	return r
}
