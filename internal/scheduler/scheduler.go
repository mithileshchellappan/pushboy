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

type schedulerStore interface {
	NextScheduledPush(context.Context) (time.Duration, bool, error)
	GetScheduledJobs(ctx context.Context) ([]storage.PublishJob, error)
	GetRecoverableTenantPushJobs(ctx context.Context, minAge time.Duration, limit int, excluded ...string) ([]storage.PublishJob, error)
}

const (
	pushRecoveryMinAge     = 1 * time.Second
	pushRecoveryBatchLimit = storage.ScheduledJobsBatchLimit
	pushTrackedCooldown    = 1 * time.Second
	recoverySubmitTimeout  = 2 * time.Second
)

type pushJobProgress struct {
	submission    *pushJobSubmission
	queued        int
	activeFanouts int
	queuedBatches map[int]bool
	tasks         int
	cooldownUntil time.Time
}

type pushJobSubmission struct {
	done chan struct{}
	err  error
}

type PushJobPipeline interface {
	pipeline.Pipeline[model.JobItem]
	TrySubmitWithID(context.Context, string, model.JobItem) error
}

type Scheduler struct {
	store         schedulerStore
	jobPipeline   *trackedJobPipeline
	stopChan      chan struct{}
	wakeScheduled chan struct{}
	interval      int
	submitTimeout time.Duration
	stopOnce      sync.Once
	wg            sync.WaitGroup

	mu      sync.Mutex
	tracked map[string]*pushJobProgress
}

func New(store schedulerStore, jobPipeline PushJobPipeline, interval int) *Scheduler {
	if interval < 1 {
		interval = 1
	}
	scheduler := &Scheduler{
		store:         store,
		interval:      interval,
		submitTimeout: recoverySubmitTimeout,
		stopChan:      make(chan struct{}),
		wakeScheduled: make(chan struct{}, 1),
		tracked:       make(map[string]*pushJobProgress),
	}
	scheduler.jobPipeline = &trackedJobPipeline{scheduler: scheduler, next: jobPipeline}
	return scheduler
}

func (s *Scheduler) JobPipeline() PushJobPipeline {
	return s.jobPipeline
}

type trackedJobPipeline struct {
	scheduler *Scheduler
	next      PushJobPipeline
}

func (p *trackedJobPipeline) Submit(ctx context.Context, item model.JobItem) error {
	return p.SubmitWithID(ctx, item.ID, item)
}

func (p *trackedJobPipeline) SubmitWithID(ctx context.Context, _ string, item model.JobItem) error {
	return p.submit(ctx, item, true, false)
}

func (p *trackedJobPipeline) TrySubmitWithID(ctx context.Context, _ string, item model.JobItem) error {
	return p.submit(ctx, item, false, false)
}

func (p *trackedJobPipeline) submit(ctx context.Context, item model.JobItem, wait, recovery bool) error {
	s := p.scheduler
	s.mu.Lock()
	progress := s.progressLocked(item.ID)
	current := progress.submission
	if current != nil && (!recovery || progress.queued != 0 || progress.activeFanouts != 0) {
		s.mu.Unlock()
		if !wait {
			select {
			case <-current.done:
				return current.err
			default:
				return pipeline.ErrFull
			}
		}
		select {
		case <-current.done:
			return current.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	submission := &pushJobSubmission{done: make(chan struct{})}
	progress.submission = submission
	progress.queued++
	progress.cooldownUntil = time.Time{}
	s.mu.Unlock()

	if wait {
		submission.err = p.next.SubmitWithID(ctx, item.ID, item)
	} else {
		submission.err = p.next.TrySubmitWithID(ctx, item.ID, item)
	}
	s.mu.Lock()
	if submission.err != nil && progress.submission == submission {
		progress.submission = current
		progress.queued--
		if progress.activeFanouts == 0 && progress.tasks == 0 {
			delete(s.tracked, item.ID)
		}
	}
	close(submission.done)
	s.mu.Unlock()
	return submission.err
}

func (p *trackedJobPipeline) Receive(ctx context.Context) (pipeline.Delivery[model.JobItem], error) {
	return p.next.Receive(ctx)
}

func (p *trackedJobPipeline) Close(ctx context.Context) error {
	return p.next.Close(ctx)
}

func (s *Scheduler) progressLocked(jobID string) *pushJobProgress {
	p := s.tracked[jobID]
	if p == nil {
		p = &pushJobProgress{}
		s.tracked[jobID] = p
	}
	return p
}

func (s *Scheduler) FanoutStarted(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.progressLocked(jobID)
	if p.queued > 0 {
		p.queued--
	}
	p.activeFanouts++
	p.cooldownUntil = time.Time{}
}

func (s *Scheduler) TryQueueBatch(batch model.PushBatch) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.progressLocked(batch.Job.ID)
	if p.queuedBatches[batch.Ordinal] {
		return false
	}
	if p.queuedBatches == nil {
		p.queuedBatches = make(map[int]bool)
	}
	p.queuedBatches[batch.Ordinal] = true
	p.tasks++
	p.cooldownUntil = time.Time{}
	return true
}

func (s *Scheduler) BatchDequeued(batch model.PushBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.tracked[batch.Job.ID]; p != nil {
		delete(p.queuedBatches, batch.Ordinal)
	}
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
		p.submission = nil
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
		p.submission = nil
		p.cooldownUntil = time.Now().Add(pushTrackedCooldown)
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
	s.wg.Add(2)
	go s.runScheduled(ctx)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(time.Duration(s.interval) * time.Second)
		defer ticker.Stop()

		if !s.stopping(ctx) {
			s.recoverTenantPushJobs(ctx, 0)
		}

		for {
			select {
			case <-ticker.C:
				if s.stopping(ctx) {
					return
				}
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

func (s *Scheduler) NotifyScheduledPush() {
	select {
	case s.wakeScheduled <- struct{}{}:
	default:
	}
}

func (s *Scheduler) runScheduled(ctx context.Context) {
	defer s.wg.Done()
	interval := time.Duration(s.interval) * time.Second
	for !s.stopping(ctx) {
		wait := interval
		delay, found, err := s.store.NextScheduledPush(ctx)
		switch {
		case err != nil:
			if !s.stopping(ctx) {
				log.Printf("Error checking next scheduled push: %v", err)
			}
		case found && delay <= 0:
			promoted, err := s.processScheduledJobs(ctx)
			if err != nil {
				log.Printf("Error starting scheduled jobs: %v", err)
			} else if promoted {
				continue
			} else {
				wait = 200 * time.Millisecond
			}
		case found:
			wait = min(delay, interval)
		}
		select {
		case <-time.After(wait):
		case <-s.wakeScheduled:
		case <-s.stopChan:
			return
		case <-ctx.Done():
			return
		}
	}
}

func pushJobItem(job storage.PublishJob) model.JobItem {
	return model.JobItem{
		ID:       job.ID,
		TenantID: job.TenantID,
		Payload:  job.Payload,
	}
}

func (s *Scheduler) processScheduledJobs(ctx context.Context) (bool, error) {
	progress := false
	for {
		if s.stopping(ctx) {
			return false, nil
		}
		jobs, err := s.store.GetScheduledJobs(ctx)
		if err != nil {
			return false, err
		}
		if len(jobs) == 0 {
			return progress, nil
		}
		progress = true

		blocked := make(map[uuid.UUID]bool)
		for _, job := range jobs {
			if blocked[job.TenantID] {
				continue
			}
			if err := s.jobPipeline.TrySubmitWithID(ctx, job.ID, pushJobItem(job)); err != nil {
				if s.stopping(ctx) {
					return false, nil
				}
				if errors.Is(err, pipeline.ErrFull) {
					blocked[job.TenantID] = true
					continue
				}
				log.Printf("Scheduled push queue offer (job=%s): %v", job.ID, err)
				return true, nil
			}
		}
		if len(blocked) > 0 || len(jobs) < storage.ScheduledJobsBatchLimit {
			return true, nil
		}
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
	blocked := make(map[uuid.UUID]bool)
	var pending []model.JobItem
	for _, job := range jobs {
		if s.stopping(ctx) {
			return
		}
		item := pushJobItem(job)
		if !blocked[job.TenantID] {
			err := s.jobPipeline.submit(ctx, item, false, true)
			if err == nil {
				continue
			}
			if !errors.Is(err, pipeline.ErrFull) {
				return
			}
			blocked[job.TenantID] = true
		}
		pending = append(pending, item)
	}
	if len(pending) == 0 {
		return
	}
	submitCtx, cancel := context.WithTimeout(ctx, s.submitTimeout)
	defer cancel()
	for _, item := range pending {
		if s.stopping(submitCtx) || s.jobPipeline.submit(submitCtx, item, true, true) != nil {
			return
		}
	}
}
