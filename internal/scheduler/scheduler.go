package scheduler

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type schedulerStore interface {
	FailTenantJobDispatch(context.Context, uuid.UUID, string) error
	GetScheduledJobs(ctx context.Context) ([]storage.PublishJob, error)
	GetRecoverableTenantPushJobs(ctx context.Context, minAge time.Duration, limit int, excluded ...string) ([]storage.PublishJob, error)
	ReconcileTenantPushJobs(ctx context.Context, claimTimeout, minSettleAge time.Duration, limit int) error
}

const (
	pushRecoveryMinAge     = 30 * time.Second
	pushRecoveryBatchLimit = storage.ScheduledJobsBatchLimit
	pushTrackedCooldown    = 5 * time.Second
	minPushClaimTimeout    = 5 * time.Minute
	recoverySubmitTimeout  = 2 * time.Second
)

// ClaimTimeoutForOutcomeFlush returns a SENDING-claim expiration window that always
// exceeds OutcomeWorker's buffering and retry flush window so live buffered outcomes
// are not expired to UNKNOWN before they flush.
func ClaimTimeoutForOutcomeFlush(outcomeFlushSeconds int) time.Duration {
	if outcomeFlushSeconds < 1 {
		return minPushClaimTimeout
	}
	return max(minPushClaimTimeout, time.Duration(outcomeFlushSeconds)*time.Second*3+minPushClaimTimeout)
}

type pushJobProgress struct {
	queued        int
	activeFanouts int
	tasks         int
	cooldownUntil time.Time
}

type Scheduler struct {
	store         schedulerStore
	jobPipeline   pipeline.Pipeline[model.JobItem]
	stopChan      chan struct{}
	interval      int
	claimTimeout  time.Duration
	submitTimeout time.Duration
	stopOnce      sync.Once
	wg            sync.WaitGroup

	mu      sync.Mutex
	tracked map[string]*pushJobProgress
}

func New(store schedulerStore, jobPipeline pipeline.Pipeline[model.JobItem], interval int) *Scheduler {
	if interval < 1 {
		interval = 1
	}
	return &Scheduler{
		store:         store,
		jobPipeline:   jobPipeline,
		interval:      interval,
		claimTimeout:  minPushClaimTimeout,
		submitTimeout: recoverySubmitTimeout,
		stopChan:      make(chan struct{}),
		tracked:       make(map[string]*pushJobProgress),
	}
}

func (s *Scheduler) SetClaimTimeout(timeout time.Duration) {
	if timeout < minPushClaimTimeout {
		timeout = minPushClaimTimeout
	}
	s.claimTimeout = timeout
}

// WrapJobPipeline returns a pipeline wrapper that tracks externally submitted jobs
// (such as immediate HTTP sends) from enqueue until master fanout takes over.
func (s *Scheduler) WrapJobPipeline(next pipeline.Pipeline[model.JobItem]) pipeline.Pipeline[model.JobItem] {
	return &trackedJobPipeline{scheduler: s, next: next}
}

type trackedJobPipeline struct {
	scheduler *Scheduler
	next      pipeline.Pipeline[model.JobItem]
}

func (p *trackedJobPipeline) Submit(ctx context.Context, item model.JobItem) error {
	return p.SubmitWithID(ctx, item.ID, item)
}

func (p *trackedJobPipeline) SubmitWithID(ctx context.Context, id string, item model.JobItem) error {
	p.scheduler.markSubmitted(item.ID)
	if err := p.next.SubmitWithID(ctx, id, item); err != nil {
		p.scheduler.unmarkSubmitted(item.ID)
		return err
	}
	return nil
}

func (p *trackedJobPipeline) Receive(ctx context.Context) (pipeline.Delivery[model.JobItem], error) {
	return p.next.Receive(ctx)
}

func (p *trackedJobPipeline) Close(ctx context.Context) error {
	return p.next.Close(ctx)
}

func (s *Scheduler) FanoutStarted(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.tracked[jobID]
	if p == nil {
		p = &pushJobProgress{}
		s.tracked[jobID] = p
	}
	if p.queued > 0 {
		p.queued--
	}
	p.activeFanouts++
	p.cooldownUntil = time.Time{}
}

func (s *Scheduler) TaskQueued(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.tracked[jobID]
	if p == nil {
		p = &pushJobProgress{}
		s.tracked[jobID] = p
	}
	p.tasks++
	p.cooldownUntil = time.Time{}
}

func (s *Scheduler) TaskComplete(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.tracked[jobID]
	if p == nil {
		return
	}
	if p.tasks > 0 {
		p.tasks--
	}
	if p.queued == 0 && p.activeFanouts == 0 && p.tasks == 0 {
		p.cooldownUntil = time.Now().Add(pushTrackedCooldown)
	}
}

func (s *Scheduler) FanoutComplete(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.tracked[jobID]
	if p == nil {
		return
	}
	if p.activeFanouts > 0 {
		p.activeFanouts--
	}
	if p.queued == 0 && p.activeFanouts == 0 && p.tasks == 0 {
		p.cooldownUntil = time.Now().Add(pushTrackedCooldown)
	}
}

func (s *Scheduler) markSubmitted(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.tracked[jobID]
	if p == nil {
		p = &pushJobProgress{}
		s.tracked[jobID] = p
	}
	p.queued++
	p.cooldownUntil = time.Time{}
}

func (s *Scheduler) unmarkSubmitted(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.tracked[jobID]
	if p == nil {
		return
	}
	if p.queued > 0 {
		p.queued--
	}
	if p.queued == 0 && p.activeFanouts == 0 && p.tasks == 0 {
		delete(s.tracked, jobID)
	}
}

func (s *Scheduler) excludedJobIDs() []string {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	excluded := make([]string, 0, len(s.tracked))
	for id, p := range s.tracked {
		if p.queued == 0 && p.activeFanouts == 0 && p.tasks == 0 &&
			!p.cooldownUntil.IsZero() && !p.cooldownUntil.After(now) {
			delete(s.tracked, id)
			continue
		}
		excluded = append(excluded, id)
	}
	return excluded
}

func (s *Scheduler) stopping(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	case <-s.stopChan:
		return true
	default:
		return false
	}
}

func (s *Scheduler) Start(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(time.Duration(s.interval) * time.Second)
		defer ticker.Stop()

		if !s.stopping(ctx) {
			s.reconcileTenantPushJobs(ctx, 0)
			s.recoverTenantPushJobs(ctx, 0)
		}

		for {
			select {
			case <-ticker.C:
				if s.stopping(ctx) {
					return
				}
				s.processScheduledJobs(ctx)
				s.reconcileTenantPushJobs(ctx, pushRecoveryMinAge)
				s.recoverTenantPushJobs(ctx, pushRecoveryMinAge)
			case <-ctx.Done():
				return
			case <-s.stopChan:
				return
			}
		}
	}()
}

func (s *Scheduler) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopChan)
	})
	s.wg.Wait()
}

func (s *Scheduler) processScheduledJobs(ctx context.Context) {
	for {
		if s.stopping(ctx) {
			return
		}
		jobs, err := s.store.GetScheduledJobs(ctx)
		if err != nil {
			log.Printf("Error starting scheduled jobs: %v", err)
			return
		}
		if len(jobs) == 0 {
			return
		}

		submitFailed := false
		for _, job := range jobs {
			jobItem := model.JobItem{
				ID:       job.ID,
				TenantID: job.TenantID,
				JobType:  model.JobTypePush,
				Payload:  job.Payload,
				TopicID:  job.TopicID,
				UserID:   job.UserID,
			}

			s.markSubmitted(job.ID)
			if err := s.jobPipeline.SubmitWithID(ctx, job.ID, jobItem); err != nil {
				s.unmarkSubmitted(job.ID)
				submitFailed = true
				if s.stopping(ctx) {
					return
				}
				if aborter, ok := s.store.(interface {
					AbortPendingQueueHandoff(ctx context.Context, lane, stage, dedupeKey string) (bool, error)
				}); ok {
					abortCtx, abortCancel := context.WithTimeout(context.Background(), 2*time.Second)
					aborted, abortErr := aborter.AbortPendingQueueHandoff(abortCtx, storage.QueueLanePush, storage.QueueStageJob, job.ID)
					abortCancel()
					if abortErr == nil && !aborted {
						continue
					}
				}
				statusCtx, statusCancel := context.WithTimeout(context.Background(), 2*time.Second)
				updateErr := s.store.FailTenantJobDispatch(statusCtx, job.TenantID, job.ID)
				statusCancel()
				if updateErr != nil {
					log.Printf("Failed to mark job %s as FAILED after enqueue error: %v", jobItem.ID, updateErr)
				}
			} else if pub, ok := s.store.(interface {
				MarkQueueHandoffPublishedByDedupeKey(ctx context.Context, lane, stage, dedupeKey string) error
			}); ok {
				pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				_ = pub.MarkQueueHandoffPublishedByDedupeKey(pubCtx, storage.QueueLanePush, storage.QueueStageJob, job.ID)
				pubCancel()
			}
		}
		if submitFailed || len(jobs) < storage.ScheduledJobsBatchLimit {
			return
		}
	}
}

func (s *Scheduler) reconcileTenantPushJobs(ctx context.Context, minSettleAge time.Duration) {
	if s.stopping(ctx) {
		return
	}
	if err := s.store.ReconcileTenantPushJobs(ctx, s.claimTimeout, minSettleAge, pushRecoveryBatchLimit); err != nil && ctx.Err() == nil {
		log.Printf("Error reconciling tenant push jobs: %v", err)
	}
}

func (s *Scheduler) recoverTenantPushJobs(ctx context.Context, minAge time.Duration) {
	if s.stopping(ctx) {
		return
	}
	jobs, err := s.store.GetRecoverableTenantPushJobs(ctx, minAge, pushRecoveryBatchLimit, s.excludedJobIDs()...)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Error reading recoverable tenant push jobs: %v", err)
		}
		return
	}
	for _, job := range jobs {
		if s.stopping(ctx) {
			return
		}
		jobItem := model.JobItem{
			ID:       job.ID,
			TenantID: job.TenantID,
			JobType:  model.JobTypePush,
			Payload:  job.Payload,
			TopicID:  job.TopicID,
			UserID:   job.UserID,
		}
		s.markSubmitted(job.ID)
		submitCtx, cancel := context.WithTimeout(ctx, s.submitTimeout)
		err := s.jobPipeline.SubmitWithID(submitCtx, job.ID, jobItem)
		cancel()
		if err != nil {
			s.unmarkSubmitted(job.ID)
			return
		}
		if pub, ok := s.store.(interface {
			MarkQueueHandoffPublishedByDedupeKey(ctx context.Context, lane, stage, dedupeKey string) error
		}); ok {
			pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			_ = pub.MarkQueueHandoffPublishedByDedupeKey(pubCtx, storage.QueueLanePush, storage.QueueStageJob, job.ID)
			pubCancel()
		}
	}
}
