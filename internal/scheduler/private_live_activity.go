package scheduler

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type privateLAScheduleStore interface {
	GetPendingPrivateLADispatches(context.Context, int, ...string) ([]model.LAJobItem, error)
	ExpirePrivateLAClaims(context.Context, int) error
}

type PrivateLiveActivityScheduler struct {
	store privateLAScheduleStore
	queue pipeline.Pipeline[model.LAJobItem]

	mu        sync.Mutex
	submitted map[string]*privateLADispatchProgress
}

// WrapJobPipeline returns a pipeline wrapper that coordinates external LA handoff
// submissions with the scheduler's in-flight tracking so the poller and relay never
// enqueue duplicate fanout for the same dispatch.
func (s *PrivateLiveActivityScheduler) WrapJobPipeline(next pipeline.Pipeline[model.LAJobItem]) pipeline.Pipeline[model.LAJobItem] {
	return &trackedLAJobPipeline{scheduler: s, next: next}
}

type trackedLAJobPipeline struct {
	scheduler *PrivateLiveActivityScheduler
	next      pipeline.Pipeline[model.LAJobItem]
}

func (p *trackedLAJobPipeline) Submit(ctx context.Context, item model.LAJobItem) error {
	return p.SubmitWithID(ctx, item.DispatchID, item)
}

func (p *trackedLAJobPipeline) SubmitWithID(ctx context.Context, id string, item model.LAJobItem) error {
	p.scheduler.mu.Lock()
	if _, exists := p.scheduler.submitted[item.DispatchID]; exists {
		p.scheduler.mu.Unlock()
		return nil
	}
	p.scheduler.submitted[item.DispatchID] = &privateLADispatchProgress{}
	p.scheduler.mu.Unlock()

	if err := p.next.SubmitWithID(ctx, id, item); err != nil {
		p.scheduler.mu.Lock()
		delete(p.scheduler.submitted, item.DispatchID)
		p.scheduler.mu.Unlock()
		return err
	}
	return nil
}

func (p *trackedLAJobPipeline) Receive(ctx context.Context) (pipeline.Delivery[model.LAJobItem], error) {
	return p.next.Receive(ctx)
}

func (p *trackedLAJobPipeline) Close(ctx context.Context) error {
	return p.next.Close(ctx)
}

type privateLADispatchProgress struct {
	fanoutDone bool
	tasks      int
	retryAfter time.Time
}

func NewPrivateLiveActivity(store privateLAScheduleStore, queue pipeline.Pipeline[model.LAJobItem]) *PrivateLiveActivityScheduler {
	return &PrivateLiveActivityScheduler{store: store, queue: queue, submitted: make(map[string]*privateLADispatchProgress)}
}

func (s *PrivateLiveActivityScheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	cleanup := time.NewTicker(5 * time.Second)
	defer cleanup.Stop()
	s.poll(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.poll(ctx)
		case <-cleanup.C:
			cleanupCtx, cancel := context.WithTimeout(ctx, time.Second)
			err := s.store.ExpirePrivateLAClaims(cleanupCtx, 128)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Printf("Error reconciling expired private Live Activity claims: %v", err)
			}
		}
	}
}

func (s *PrivateLiveActivityScheduler) TaskQueued(dispatchID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	progress := s.submitted[dispatchID]
	if progress == nil {
		return
	}
	progress.tasks++
}

func (s *PrivateLiveActivityScheduler) TaskComplete(dispatchID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	progress := s.submitted[dispatchID]
	if progress == nil {
		return
	}
	if progress.tasks > 0 {
		progress.tasks--
	}
	if progress.fanoutDone && progress.tasks == 0 {
		progress.retryAfter = time.Now().Add(time.Second)
	}
}

func (s *PrivateLiveActivityScheduler) FanoutComplete(dispatchID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	progress := s.submitted[dispatchID]
	if progress == nil {
		return
	}
	progress.fanoutDone = true
	if progress.tasks == 0 {
		progress.retryAfter = time.Now().Add(time.Second)
	}
}

func (s *PrivateLiveActivityScheduler) poll(ctx context.Context) {
	pollCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	now := time.Now()
	s.mu.Lock()
	excluded := make([]string, 0, len(s.submitted))
	for id, progress := range s.submitted {
		if !progress.retryAfter.IsZero() && !progress.retryAfter.After(now) {
			delete(s.submitted, id)
		} else {
			excluded = append(excluded, id)
		}
	}
	s.mu.Unlock()

	jobs, err := s.store.GetPendingPrivateLADispatches(pollCtx, 128, excluded...)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("Error reading private Live Activity dispatches: %v", err)
		}
		return
	}

	for _, job := range jobs {
		s.mu.Lock()
		if _, exists := s.submitted[job.DispatchID]; exists {
			s.mu.Unlock()
			continue
		}
		s.submitted[job.DispatchID] = &privateLADispatchProgress{}
		s.mu.Unlock()
		if err := s.queue.SubmitWithID(pollCtx, job.DispatchID, job); err != nil {
			s.mu.Lock()
			delete(s.submitted, job.DispatchID)
			s.mu.Unlock()
			return
		}
		if pub, ok := s.store.(interface {
			MarkQueueHandoffPublishedByDedupeKey(ctx context.Context, lane, stage, dedupeKey string) error
		}); ok {
			pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			_ = pub.MarkQueueHandoffPublishedByDedupeKey(pubCtx, storage.QueueLaneLiveActivity, storage.QueueStageJob, job.DispatchID)
			pubCancel()
		}
	}
}
