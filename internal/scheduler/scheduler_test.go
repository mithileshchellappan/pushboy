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

func TestProcessScheduledJobsSkipsFailWhenStopping(t *testing.T) {
	tid := uuid.New()
	ctx, cancel := context.WithCancel(context.Background())
	store := &fakeSchedulerStore{
		jobs: []storage.PublishJob{{ID: "stopping-job", TenantID: tid}},
	}
	pipe := &fakeJobPipeline{
		onSubmit:  cancel,
		submitErr: context.Canceled,
	}
	s := New(store, pipe, 10)
	s.processScheduledJobs(ctx)

	if len(store.statusUpdates) != 0 {
		t.Fatalf("status updates = %#v, want none when stopping so crash recovery can pick it up", store.statusUpdates)
	}
}

func TestSchedulerRecoversOrphanedJobsAndExcludesInFlight(t *testing.T) {
	tid := uuid.New()
	payload := &model.NotificationPayload{Title: "recovered"}
	var gotExcluded [][]string
	var gotMinAges []time.Duration
	reconcileCalls := 0

	store := &fakeSchedulerStore{
		onReconcile: func(claimTimeout, minSettleAge time.Duration, limit int) error {
			reconcileCalls++
			if claimTimeout != minPushClaimTimeout {
				t.Errorf("claimTimeout = %v, want %v", claimTimeout, minPushClaimTimeout)
			}
			return nil
		},
		onRecover: func(minAge time.Duration, limit int, excluded ...string) ([]storage.PublishJob, error) {
			gotMinAges = append(gotMinAges, minAge)
			copied := append([]string(nil), excluded...)
			gotExcluded = append(gotExcluded, copied)
			for _, id := range excluded {
				if id == "orphan-1" {
					return nil, nil
				}
			}
			return []storage.PublishJob{{ID: "orphan-1", TenantID: tid, UserID: "u1", Payload: payload}}, nil
		},
	}
	pipe := &fakeJobPipeline{}
	s := New(store, pipe, 10)

	s.reconcileTenantPushJobs(context.Background(), 0)
	s.recoverTenantPushJobs(context.Background(), 0)

	if reconcileCalls != 1 {
		t.Fatalf("reconcileCalls = %d, want 1", reconcileCalls)
	}
	if len(pipe.submitted) != 1 || pipe.submitted[0].ID != "orphan-1" {
		t.Fatalf("submitted = %#v, want orphan-1", pipe.submitted)
	}

	// Simulate master starting fanout and queueing a task; second recovery pass must exclude orphan-1.
	s.FanoutStarted("orphan-1")
	s.TaskQueued("orphan-1")
	s.FanoutComplete("orphan-1")

	s.recoverTenantPushJobs(context.Background(), pushRecoveryMinAge)
	if len(pipe.submitted) != 1 {
		t.Fatalf("submitted = %d, want 1 while task still in flight", len(pipe.submitted))
	}
	if len(gotExcluded) != 2 || len(gotExcluded[1]) != 1 || gotExcluded[1][0] != "orphan-1" {
		t.Fatalf("excluded calls = %#v, want orphan-1 excluded on second pass", gotExcluded)
	}
	if gotMinAges[0] != 0 || gotMinAges[1] != pushRecoveryMinAge {
		t.Fatalf("minAges = %v, want [0 %v]", gotMinAges, pushRecoveryMinAge)
	}

	// Complete the task and expire cooldown; orphan-1 is no longer excluded.
	s.TaskComplete("orphan-1")
	s.mu.Lock()
	s.tracked["orphan-1"].cooldownUntil = time.Now().Add(-time.Second)
	s.mu.Unlock()

	if excluded := s.excludedJobIDs(); len(excluded) != 0 {
		t.Fatalf("excluded after cooldown = %v, want empty", excluded)
	}

	// Submit failure during recovery must NOT fail the job in storage.
	failPipe := &fakeJobPipeline{submitErr: errors.New("queue full")}
	s2 := New(store, failPipe, 10)
	s2.recoverTenantPushJobs(context.Background(), 0)
	if len(store.statusUpdates) != 0 {
		t.Fatalf("status updates = %#v, want none when recovery submit fails", store.statusUpdates)
	}
}

func TestClaimTimeoutForOutcomeFlush(t *testing.T) {
	if got := ClaimTimeoutForOutcomeFlush(0); got != 5*time.Minute {
		t.Fatalf("ClaimTimeoutForOutcomeFlush(0) = %v, want 5m", got)
	}
	if got := ClaimTimeoutForOutcomeFlush(10); got != 5*time.Minute+30*time.Second {
		t.Fatalf("ClaimTimeoutForOutcomeFlush(10) = %v, want 5m30s", got)
	}
	if got := ClaimTimeoutForOutcomeFlush(600); got != 35*time.Minute {
		t.Fatalf("ClaimTimeoutForOutcomeFlush(600) = %v, want 35m", got)
	}
}

func TestWrapJobPipelineTracksImmediateJobsAndReleasesOnError(t *testing.T) {
	tid := uuid.New()
	var seenExcluded [][]string
	store := &fakeSchedulerStore{
		onRecover: func(_ time.Duration, _ int, excluded ...string) ([]storage.PublishJob, error) {
			seenExcluded = append(seenExcluded, append([]string(nil), excluded...))
			for _, id := range excluded {
				if id == "imm-1" {
					return nil, nil
				}
			}
			return []storage.PublishJob{{ID: "imm-1", TenantID: tid}}, nil
		},
	}
	backing := pipeline.NewMemoryPipeline[model.JobItem](1)
	s := New(store, backing, 10)
	wrapped := s.WrapJobPipeline(backing)

	// Submit an immediate job that sits buffered waiting for a master worker.
	if err := wrapped.Submit(context.Background(), model.JobItem{ID: "imm-1", TenantID: tid}); err != nil {
		t.Fatalf("wrapped Submit error: %v", err)
	}
	// A periodic recovery sweep must see imm-1 in excluded and NOT enqueue a duplicate copy.
	s.recoverTenantPushJobs(context.Background(), pushRecoveryMinAge)
	if len(seenExcluded) != 1 || len(seenExcluded[0]) != 1 || seenExcluded[0][0] != "imm-1" {
		t.Fatalf("excluded = %#v, want [[imm-1]]", seenExcluded)
	}

	// Failed submission (queue full) must release the reservation immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := wrapped.Submit(ctx, model.JobItem{ID: "imm-failed", TenantID: tid}); err == nil {
		t.Fatal("expected Submit to fail on full queue")
	}
	for _, id := range s.excludedJobIDs() {
		if id == "imm-failed" {
			t.Fatal("failed Submit left imm-failed tracked")
		}
	}
}

func TestRecoverTenantPushJobsRespectsSubmitTimeout(t *testing.T) {
	tid := uuid.New()
	fullPipe := pipeline.NewMemoryPipeline[model.JobItem](0)
	store := &fakeSchedulerStore{
		onRecover: func(_ time.Duration, _ int, _ ...string) ([]storage.PublishJob, error) {
			return []storage.PublishJob{{ID: "backlog-1", TenantID: tid}}, nil
		},
	}
	s := New(store, fullPipe, 10)
	s.submitTimeout = 50 * time.Millisecond

	start := time.Now()
	s.recoverTenantPushJobs(context.Background(), 0)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("recoverTenantPushJobs blocked %v on full queue, want bounded timeout", elapsed)
	}
	if excluded := s.excludedJobIDs(); len(excluded) != 0 {
		t.Fatalf("timed-out recovery left job tracked: %v", excluded)
	}
}

type fakeSchedulerStore struct {
	jobs            []storage.PublishJob
	getScheduledErr error
	onFetch         func() ([]storage.PublishJob, error)
	onRecover       func(minAge time.Duration, limit int, excluded ...string) ([]storage.PublishJob, error)
	onReconcile     func(claimTimeout, minSettleAge time.Duration, limit int) error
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

func (f *fakeSchedulerStore) GetRecoverableTenantPushJobs(_ context.Context, minAge time.Duration, limit int, excluded ...string) ([]storage.PublishJob, error) {
	if f.onRecover != nil {
		return f.onRecover(minAge, limit, excluded...)
	}
	return nil, nil
}

func (f *fakeSchedulerStore) ReconcileTenantPushJobs(_ context.Context, claimTimeout, minSettleAge time.Duration, limit int) error {
	if f.onReconcile != nil {
		return f.onReconcile(claimTimeout, minSettleAge, limit)
	}
	return nil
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
	return f.SubmitWithID(ctx, item.ID, item)
}

func (f *fakeJobPipeline) SubmitWithID(ctx context.Context, _ string, item model.JobItem) error {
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
