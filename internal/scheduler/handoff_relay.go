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
	maxHandoffPruneBatches      = 20
	maxHandoffRetryBackoff      = 30 * time.Second
)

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
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.run(runCtx)
	}()
}

func (r *HandoffRelay) Stop() {
	r.stopOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
	})
	r.wg.Wait()
}

func (r *HandoffRelay) run(ctx context.Context) {
	pollTicker := time.NewTicker(r.pollInterval)
	defer pollTicker.Stop()
	pruneTicker := time.NewTicker(r.pruneInterval)
	defer pruneTicker.Stop()

	r.RelayOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-pollTicker.C:
			r.RelayOnce(ctx)
		case <-pruneTicker.C:
			r.PruneOnce(ctx)
		}
	}
}

func (r *HandoffRelay) RelayOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	handoffs, err := r.store.ClaimPendingQueueHandoffs(
		claimCtx, storage.QueueLanePush, storage.QueueStageJob, r.leaseOwner, r.leaseTTL, r.batchLimit,
	)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Handoff relay claim error: %v", err)
		}
		return
	}

	for _, handoff := range handoffs {
		if ctx.Err() != nil {
			return
		}
		r.relayOne(ctx, handoff)
	}

	r.relayLiveActivityOnce(ctx)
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
		if err != nil {
			r.recordFailure(ctx, handoff, err)
			continue
		}
		if !pending {
			r.markPublished(ctx, handoff.ID)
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
			r.recordFailure(ctx, handoff, err)
			continue
		}
		r.markPublished(ctx, handoff.ID)
	}
}

func (r *HandoffRelay) relayOne(ctx context.Context, handoff storage.QueueHandoff) {
	job, err := r.store.GetTenantPublishJobByID(ctx, handoff.TenantID, handoff.DedupeKey)
	if errors.Is(err, storage.Errors.NotFound) {
		r.markPublished(ctx, handoff.ID)
		return
	}
	if err != nil {
		r.recordFailure(ctx, handoff, err)
		return
	}

	// Only active queued/in-progress/dispatched jobs need publication; terminal
	// or still-scheduled jobs converge without re-enqueueing.
	switch job.Status {
	case model.NotificationJobStatusQueued, model.NotificationJobStatusInProgress, model.NotificationJobStatusDispatched:
	default:
		r.markPublished(ctx, handoff.ID)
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

	submitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	err = r.jobPipeline.SubmitWithID(submitCtx, handoff.ID.String(), jobItem)
	cancel()
	if err != nil {
		if errors.Is(err, pipeline.ErrClosed) || ctx.Err() != nil {
			return
		}
		r.recordFailure(ctx, handoff, err)
		return
	}
	r.markPublished(ctx, handoff.ID)
}

func (r *HandoffRelay) markPublished(ctx context.Context, id uuid.UUID) {
	pubCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.store.MarkQueueHandoffPublished(pubCtx, id, r.leaseOwner); err != nil {
		log.Printf("Handoff relay mark published error (id=%s): %v", id, err)
	}
}

func (r *HandoffRelay) recordFailure(ctx context.Context, handoff storage.QueueHandoff, cause error) {
	backoff := handoffRetryBackoff(handoff.AttemptCount)
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	status, err := r.store.RecordQueueHandoffFailure(failCtx, handoff.ID, r.leaseOwner, backoff, cause.Error())
	if err != nil {
		log.Printf("Handoff relay record failure error (id=%s): %v", handoff.ID, err)
		return
	}
	if status == storage.QueueHandoffDeadLettered {
		log.Printf("Handoff %s (%s/%s/%s) dead-lettered after %d attempts",
			handoff.ID, handoff.Lane, handoff.Stage, handoff.DedupeKey, handoff.AttemptCount+1)
	}
}

func (r *HandoffRelay) PruneOnce(ctx context.Context) {
	for range maxHandoffPruneBatches {
		if ctx.Err() != nil {
			return
		}
		pruneCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		pruned, err := r.store.PrunePublishedQueueHandoffs(pruneCtx, r.retention, defaultHandoffPruneLimit)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("Handoff relay prune error: %v", err)
			}
			return
		}
		if pruned < defaultHandoffPruneLimit {
			return
		}
	}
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
