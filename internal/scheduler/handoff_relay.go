package scheduler

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

const (
	defaultHandoffPollInterval  = time.Second
	defaultHandoffLeaseTTL      = 30 * time.Second
	defaultHandoffBatchLimit    = 100
	defaultHandoffPruneInterval = 5 * time.Minute
	defaultHandoffRetention     = 24 * time.Hour
	defaultHandoffPruneLimit    = 500
	handoffPruneCatchupInterval = 5 * time.Second
	maxHandoffPruneBatches      = 20
	maxHandoffRetryBackoff      = 30 * time.Second
	handoffAttemptTimeout       = 2 * time.Second
	handoffUpdateTimeout        = 5 * time.Second
)

// PushJobHandoffStore coordinates fast-path publication with the relay.
type PushJobHandoffStore interface {
	ClaimPushJobHandoff(ctx context.Context, tenantID uuid.UUID, jobID, leaseOwner string, leaseTTL time.Duration) (uuid.UUID, error)
	MarkQueueHandoffPublished(ctx context.Context, id uuid.UUID, leaseOwner string) error
	RecordQueueHandoffFailure(ctx context.Context, id uuid.UUID, leaseOwner string, retryDelay time.Duration, errMsg string) (string, error)
}

// PublishPushJob attempts to publish a durably accepted job ahead of the relay.
func PublishPushJob(ctx context.Context, store PushJobHandoffStore, queue pipeline.Pipeline[model.JobItem], job model.JobItem, timeout time.Duration) error {
	submitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	owner := "fast-" + uuid.NewString()
	id, err := store.ClaimPushJobHandoff(submitCtx, job.TenantID, job.ID, owner, defaultHandoffLeaseTTL)
	if err != nil || id == uuid.Nil {
		return err
	}
	err = queue.SubmitWithID(submitCtx, job.ID, job)
	updateCtx, cancelUpdate := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancelUpdate()
	if err == nil {
		return store.MarkQueueHandoffPublished(updateCtx, id, owner)
	}
	if !errors.Is(err, pipeline.ErrClosed) && ctx.Err() == nil {
		_, recordErr := store.RecordQueueHandoffFailure(updateCtx, id, owner, handoffRetryBackoff(0), err.Error())
		return errors.Join(err, recordErr)
	}
	return err
}

type handoffRelayStore interface {
	ClaimPendingQueueHandoffs(ctx context.Context, lane, stage, leaseOwner string, leaseTTL time.Duration, limit int) ([]storage.QueueHandoff, error)
	MarkQueueHandoffPublished(ctx context.Context, id uuid.UUID, leaseOwner string) error
	RecordQueueHandoffFailure(ctx context.Context, id uuid.UUID, leaseOwner string, retryDelay time.Duration, errMsg string) (string, error)
	PrunePublishedQueueHandoffs(ctx context.Context, olderThan time.Duration, limit int) (int64, error)
	GetTenantPublishJobByID(ctx context.Context, tenantID uuid.UUID, jobID string) (*storage.PublishJob, error)
	HasPendingPrivateLADispatch(ctx context.Context, tenantID uuid.UUID, dispatchID string) (bool, error)
}

// HandoffRelay publishes pending transactional queue_handoffs rows onto the
// configured push and Live Activity job pipelines, with lease-based claiming,
// bounded exponential retries, dead-lettering, and periodic retention pruning.
type HandoffRelay struct {
	store         handoffRelayStore
	jobPipeline   pipeline.Pipeline[model.JobItem]
	laJobPipeline pipeline.Pipeline[model.LAJobItem]
	leaseOwner    string
	pollInterval  time.Duration
	leaseTTL      time.Duration
	batchLimit    int
	pruneInterval time.Duration
	retention     time.Duration

	stopOnce sync.Once
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func NewHandoffRelay(store handoffRelayStore, jobPipeline pipeline.Pipeline[model.JobItem], laJobPipeline pipeline.Pipeline[model.LAJobItem]) *HandoffRelay {
	return &HandoffRelay{
		store:         store,
		jobPipeline:   jobPipeline,
		laJobPipeline: laJobPipeline,
		leaseOwner:    "relay-" + uuid.NewString(),
		pollInterval:  defaultHandoffPollInterval,
		leaseTTL:      defaultHandoffLeaseTTL,
		batchLimit:    defaultHandoffBatchLimit,
		pruneInterval: defaultHandoffPruneInterval,
		retention:     defaultHandoffRetention,
	}
}

func (r *HandoffRelay) Start(ctx context.Context) {
	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.wg.Add(3)
	go r.run(runCtx, r.relayPushOnce)
	go r.run(runCtx, r.relayLiveActivityOnce)
	go r.runPruning(runCtx)
}

func (r *HandoffRelay) Stop() {
	r.stopOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
	})
	r.wg.Wait()
}

func (r *HandoffRelay) run(ctx context.Context, relayOnce func(context.Context)) {
	defer r.wg.Done()
	pollTicker := time.NewTicker(r.pollInterval)
	defer pollTicker.Stop()

	relayOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			relayOnce(ctx)
		}
	}
}

func (r *HandoffRelay) runPruning(ctx context.Context) {
	defer r.wg.Done()
	timer := time.NewTimer(r.pruneInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			delay := r.pruneInterval
			if r.PruneOnce(ctx) {
				delay = handoffPruneCatchupInterval
			}
			timer.Reset(delay)
		}
	}
}

func (r *HandoffRelay) relayPushOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	leaseDeadline := time.Now().Add(r.leaseTTL)
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	owner := "relay-" + uuid.NewString()
	handoffs, err := r.store.ClaimPendingQueueHandoffs(
		claimCtx, storage.QueueLanePush, storage.QueueStageJob, owner, r.leaseTTL, r.batchLimit,
	)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Handoff relay claim error: %v", err)
		}
		return
	}

	for _, handoff := range handoffs {
		if ctx.Err() != nil || time.Until(leaseDeadline) < handoffAttemptTimeout+handoffUpdateTimeout {
			return
		}
		r.relayPushJob(ctx, handoff, owner)
	}
}

func (r *HandoffRelay) relayLiveActivityOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	handoffs, err := r.store.ClaimPendingQueueHandoffs(
		claimCtx, storage.QueueLaneLiveActivity, storage.QueueStageJob, r.leaseOwner, r.leaseTTL, r.batchLimit,
	)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Handoff relay LA claim error: %v", err)
		}
		return
	}

	for _, handoff := range handoffs {
		if ctx.Err() != nil {
			return
		}
		pending, err := r.store.HasPendingPrivateLADispatch(ctx, handoff.TenantID, handoff.DedupeKey)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			r.recordFailure(ctx, handoff, r.leaseOwner, err)
			continue
		}
		if !pending {
			r.markPublished(ctx, handoff.ID, r.leaseOwner)
			continue
		}
		if r.laJobPipeline == nil {
			continue
		}
		submitCtx, cancelSubmit := context.WithTimeout(ctx, 2*time.Second)
		err = r.laJobPipeline.SubmitWithID(submitCtx, handoff.ID.String(), model.LAJobItem{
			TenantID:   handoff.TenantID,
			DispatchID: handoff.DedupeKey,
		})
		cancelSubmit()
		if err != nil {
			if errors.Is(err, pipeline.ErrClosed) || ctx.Err() != nil {
				return
			}
			r.recordFailure(ctx, handoff, r.leaseOwner, err)
			continue
		}
		r.markPublished(ctx, handoff.ID, r.leaseOwner)
	}
}

func (r *HandoffRelay) relayPushJob(ctx context.Context, handoff storage.QueueHandoff, owner string) {
	workCtx, cancel := context.WithTimeout(ctx, handoffAttemptTimeout)
	defer cancel()
	job, err := r.store.GetTenantPublishJobByID(workCtx, handoff.TenantID, handoff.DedupeKey)
	if ctx.Err() != nil {
		return
	}
	if errors.Is(err, storage.Errors.NotFound) {
		r.markPublished(ctx, handoff.ID, owner)
		return
	}
	if err != nil {
		r.recordFailure(ctx, handoff, owner, err)
		return
	}

	// Only active queued/in-progress/dispatched jobs need publication; terminal
	// or still-scheduled jobs converge without re-enqueueing.
	switch job.Status {
	case model.NotificationJobStatusQueued, model.NotificationJobStatusInProgress, model.NotificationJobStatusDispatched:
	default:
		r.markPublished(ctx, handoff.ID, owner)
		return
	}

	jobItem := model.JobItem{
		ID:       job.ID,
		TenantID: job.TenantID,
		TopicID:  job.TopicID,
		UserID:   job.UserID,
		Payload:  job.Payload,
		JobType:  model.JobTypePush,
	}

	if err := workCtx.Err(); err != nil {
		r.recordFailure(ctx, handoff, owner, err)
		return
	}
	err = r.jobPipeline.SubmitWithID(workCtx, job.ID, jobItem)
	if err != nil {
		if errors.Is(err, pipeline.ErrClosed) || ctx.Err() != nil {
			return
		}
		r.recordFailure(ctx, handoff, owner, err)
		return
	}
	r.markPublished(ctx, handoff.ID, owner)
}

func (r *HandoffRelay) markPublished(ctx context.Context, id uuid.UUID, owner string) {
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handoffUpdateTimeout)
	defer cancel()
	if err := r.store.MarkQueueHandoffPublished(pubCtx, id, owner); err != nil {
		log.Printf("Handoff relay mark published error (id=%s): %v", id, err)
	}
}

func (r *HandoffRelay) recordFailure(ctx context.Context, handoff storage.QueueHandoff, owner string, cause error) {
	backoff := handoffRetryBackoff(handoff.AttemptCount)
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handoffUpdateTimeout)
	defer cancel()
	status, err := r.store.RecordQueueHandoffFailure(failCtx, handoff.ID, owner, backoff, cause.Error())
	if err != nil {
		log.Printf("Handoff relay record failure error (id=%s): %v", handoff.ID, err)
		return
	}
	if status == storage.QueueHandoffDeadLettered {
		log.Printf("Handoff %s (%s/%s/%s) dead-lettered after %d attempts",
			handoff.ID, handoff.Lane, handoff.Stage, handoff.DedupeKey, handoff.AttemptCount+1)
	}
}

func (r *HandoffRelay) PruneOnce(ctx context.Context) (batchBudgetExhausted bool) {
	for range maxHandoffPruneBatches {
		if ctx.Err() != nil {
			return false
		}
		pruneCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		pruned, err := r.store.PrunePublishedQueueHandoffs(pruneCtx, r.retention, defaultHandoffPruneLimit)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("Handoff relay prune error: %v", err)
			}
			return false
		}
		if pruned < defaultHandoffPruneLimit {
			return false
		}
	}
	return true
}

func handoffRetryBackoff(attemptCount int) time.Duration {
	if attemptCount < 0 {
		attemptCount = 0
	}
	shift := min(attemptCount, 5)
	delay := time.Second << shift
	if delay > maxHandoffRetryBackoff {
		return maxHandoffRetryBackoff
	}
	return delay
}
