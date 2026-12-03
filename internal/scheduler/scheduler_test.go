package scheduler

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestProcessScheduledJobsEnqueuesReturnedJobs(t *testing.T) {
	tid := uuid.New()
	payload := &model.NotificationPayload{Title: "hello"}
	store := &fakeSchedulerStore{
		jobs: []storage.PublishJob{

			{ID: "job-2", TenantID: tid, UserID: "user-1", Payload: payload},
		},
	}
	jobPipeline := &fakeJobPipeline{}
	s := New(store, jobPipeline, 10)

	s.processScheduledJobs(context.Background())

	want := []model.JobItem{

		{ID: "job-2", TenantID: tid, JobType: model.JobTypePush, UserID: "user-1", Payload: payload},
	}
	if !reflect.DeepEqual(jobPipeline.submitted, want) {
		t.Fatalf("submitted jobs = %#v, want %#v", jobPipeline.submitted, want)
	}
	if len(store.statusUpdates) != 0 {
		t.Fatalf("status updates = %#v, want none", store.statusUpdates)
	}
}

func TestProcessScheduledJobsFetchErrorDoesNotEnqueue(t *testing.T) {
	store := &fakeSchedulerStore{getScheduledErr: errors.New("db down")}
	jobPipeline := &fakeJobPipeline{}
	s := New(store, jobPipeline, 10)

	s.processScheduledJobs(context.Background())

	if len(jobPipeline.submitted) != 0 {
		t.Fatalf("submitted jobs = %#v, want none", jobPipeline.submitted)
	}
	if len(store.statusUpdates) != 0 {
		t.Fatalf("status updates = %#v, want none", store.statusUpdates)
	}
}

func TestProcessScheduledJobsMarksFailedWhenSubmitFails(t *testing.T) {
	tid := uuid.New()
	store := &fakeSchedulerStore{
		jobs: []storage.PublishJob{{ID: "scoped", TenantID: tid}},
	}
	jobPipeline := &fakeJobPipeline{submitErr: errors.New("queue closed")}
	s := New(store, jobPipeline, 10)

	s.processScheduledJobs(context.Background())

	if len(store.statusUpdates) != 1 || store.statusUpdates[0].tenant != tid || store.statusUpdates[0].jobID != "scoped" {
		t.Fatalf("unexpected failed jobs %#v", store.statusUpdates)
	}
}

func TestProcessScheduledJobsDrainsFullBurstBatches(t *testing.T) {
	tid := uuid.New()
	fullBatch := make([]storage.PublishJob, storage.ScheduledJobsBatchLimit)
	for i := range fullBatch {
		fullBatch[i] = storage.PublishJob{ID: "batch1", TenantID: tid}
	}
	tailBatch := []storage.PublishJob{{ID: "batch2", TenantID: tid}}

	fetches := 0
	store := &fakeSchedulerStore{
		onFetch: func() ([]storage.PublishJob, error) {
			fetches++
			if fetches == 1 {
				return fullBatch, nil
			}
			return tailBatch, nil
		},
	}
	pipe := &fakeJobPipeline{}
	s := New(store, pipe, 10)
	s.processScheduledJobs(context.Background())

	if fetches != 2 {
		t.Fatalf("fetches = %d, want 2", fetches)
	}
	if len(pipe.submitted) != storage.ScheduledJobsBatchLimit+1 {
		t.Fatalf("submitted = %d, want %d", len(pipe.submitted), storage.ScheduledJobsBatchLimit+1)
	}
}

func TestSchedulerStopWaitsForInFlightTick(t *testing.T) {
	tid := uuid.New()
	inFetch := make(chan struct{})
	releaseFetch := make(chan struct{})
	var notifyFetch, releaseOnce sync.Once
	var submitted atomic.Int32

	store := &fakeSchedulerStore{
		onFetch: func() ([]storage.PublishJob, error) {
			notifyFetch.Do(func() { close(inFetch) })
			<-releaseFetch
			return []storage.PublishJob{{ID: "due-job", TenantID: tid}}, nil
		},
	}
	pipe := &fakeJobPipeline{onSubmit: func() { submitted.Add(1) }}
	s := New(store, pipe, 1)
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseFetch) })
		s.Stop()
	})
	s.Start(context.Background())

	select {
	case <-inFetch:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler tick did not start in time")
	}

	stopDone := make(chan struct{})
	go func() {
		s.Stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
		t.Fatal("Stop returned while scheduled job tick was still in flight")
	case <-time.After(50 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(releaseFetch) })

	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return after in-flight tick completed")
	}
	if submitted.Load() != 1 {
		t.Fatalf("submitted = %d, want 1 before Stop returned", submitted.Load())
	}
}

func TestSchedulerClampsIntervalAndExitsOnContextCancel(t *testing.T) {
	for _, interval := range []int{-5, 0} {
		s := New(&fakeSchedulerStore{}, &fakeJobPipeline{}, interval)
		if s.interval != 1 {
			t.Fatalf("New(..., %d).interval = %d, want 1", interval, s.interval)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := New(&fakeSchedulerStore{}, &fakeJobPipeline{}, 0)
	s.Start(ctx)
	cancel()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler goroutine did not exit when context was canceled")
	}
}

type fakeSchedulerStore struct {
	jobs            []storage.PublishJob
	getScheduledErr error
	onFetch         func() ([]storage.PublishJob, error)
	statusUpdates   []statusUpdate
	updateStatusErr error
}

type statusUpdate struct {
	tenant uuid.UUID
	jobID  string
	status model.NotificationJobStatus
}

func (f *fakeSchedulerStore) GetScheduledJobs(ctx context.Context) ([]storage.PublishJob, error) {
	if f.onFetch != nil {
		return f.onFetch()
	}
	return f.jobs, f.getScheduledErr
}

func (f *fakeSchedulerStore) FailTenantJobDispatch(_ context.Context, tenant uuid.UUID, id string) error {
	f.statusUpdates = append(f.statusUpdates, statusUpdate{tenant: tenant, jobID: id, status: model.NotificationJobStatusFailed})
	return f.updateStatusErr
}

type fakeJobPipeline struct {
	submitted []model.JobItem
	submitErr error
	onSubmit  func()
}

func (f *fakeJobPipeline) Submit(ctx context.Context, item model.JobItem) error {
	if f.onSubmit != nil {
		f.onSubmit()
	}
	if f.submitErr != nil {
		return f.submitErr
	}
	f.submitted = append(f.submitted, item)
	return nil
}

func (f *fakeJobPipeline) Receive(ctx context.Context) (pipeline.Delivery[model.JobItem], error) {
	return nil, pipeline.ErrClosed
}

func (f *fakeJobPipeline) Close(ctx context.Context) error {
	return nil
}
