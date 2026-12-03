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
}

type Scheduler struct {
	store       schedulerStore
	jobPipeline pipeline.Pipeline[model.JobItem]
	stopChan    chan struct{}
	interval    int
	stopOnce    sync.Once
	wg          sync.WaitGroup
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
	}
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

		for {
			select {
			case <-ticker.C:
				if s.stopping(ctx) {
					return
				}
				s.processScheduledJobs(ctx)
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

			if err := s.jobPipeline.Submit(ctx, jobItem); err != nil {
				submitFailed = true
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
