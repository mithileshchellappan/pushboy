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
	ReconcileTenantPushJobs(ctx context.Context, minSettleAge time.Duration, limit int) error
}

const (
	pushRecoveryMinAge     = 30 * time.Second
	pushRecoveryBatchLimit = storage.ScheduledJobsBatchLimit
	pushTrackedCooldown    = 5 * time.Second
)

type pushJobProgress struct {
	queued        int
	activeFanouts int
	tasks         int
	cooldownUntil time.Time
}

type Scheduler struct {
	store       schedulerStore
	jobPipeline pipeline.Pipeline[model.JobItem]
	stopChan    chan struct{}
	interval    int
	stopOnce    sync.Once
	wg          sync.WaitGroup

	mu      sync.Mutex
	tracked map[string]*pushJobProgress
}

func New(store schedulerStore, jobPipeline pipeline.Pipeline[model.JobItem], interval int) *Scheduler {
	if interval < 1 {
		interval = 1
	}
	return &Scheduler{
		store:       store,
		jobPipeline: jobPipeline,
		interval:    interval,
		stopChan:    make(chan struct{}),
		tracked:     make(map[string]*pushJobProgress),
	}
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
			if err := s.jobPipeline.Submit(ctx, jobItem); err != nil {
				s.unmarkSubmitted(job.ID)
				submitFailed = true
				if s.stopping(ctx) {
					return
				}
				statusCtx, statusCancel := context.WithTimeout(context.Background(), 2*time.Second)
				updateErr := s.store.FailTenantJobDispatch(statusCtx, job.TenantID, job.ID)
				statusCancel()
				if updateErr != nil {
					log.Printf("Failed to mark job %s as FAILED after enqueue error: %v", jobItem.ID, updateErr)
				}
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
	if err := s.store.ReconcileTenantPushJobs(ctx, minSettleAge, pushRecoveryBatchLimit); err != nil && ctx.Err() == nil {
		log.Printf("Error reconciling tenant push jobs: %v", err)
	}
}

func (s *Scheduler) recoverTenantPushJobs(ctx context.Context, minAge time.Duration) {
	for {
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
		if len(jobs) == 0 {
			return
		}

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
			if err := s.jobPipeline.Submit(ctx, jobItem); err != nil {
				s.unmarkSubmitted(job.ID)
				return
			}
		}
		if len(jobs) < pushRecoveryBatchLimit {
			return
		}
	}
}
