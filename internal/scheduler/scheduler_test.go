package scheduler

import (
	"context"
	"errors"
	"fmt"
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

	if promoted, err := s.processScheduledJobs(context.Background()); err != nil || !promoted {
		t.Fatalf("promotion result = %t, %v", promoted, err)
	}

	want := []model.JobItem{
		{ID: "job-2", TenantID: tid, JobType: model.JobTypePush, UserID: "user-1", Payload: payload},
	}
	if !reflect.DeepEqual(jobPipeline.submitted, want) {
		t.Fatalf("submitted jobs = %#v, want %#v", jobPipeline.submitted, want)
	}
	if !reflect.DeepEqual(jobPipeline.ids, []string{"job-2"}) {
		t.Fatalf("scheduled message IDs = %v", jobPipeline.ids)
	}
}

func TestProcessScheduledJobsFetchErrorDoesNotEnqueue(t *testing.T) {
	store := &fakeSchedulerStore{getScheduledErr: errors.New("db down")}
	jobPipeline := &fakeJobPipeline{}
	s := New(store, jobPipeline, 10)

	if promoted, err := s.processScheduledJobs(context.Background()); !errors.Is(err, store.getScheduledErr) || promoted {
		t.Fatalf("promotion result = %t, %v", promoted, err)
	}

	if len(jobPipeline.submitted) != 0 {
		t.Fatalf("submitted jobs = %#v, want none", jobPipeline.submitted)
	}
}

func newTenantJobQueue() *pipeline.TenantPipeline[model.JobItem] {
	return pipeline.NewTenantPipeline(1, 1, func(job model.JobItem) uuid.UUID {
		return job.TenantID
	}, pipeline.MemoryOptions[model.JobItem]{})
}

func TestScheduledBurstLeavesOverflowForRelayAndAdmitsAnotherTenant(t *testing.T) {
	jobs := make([]storage.PublishJob, storage.ScheduledJobsBatchLimit)
	tenant := uuid.New()
	for i := range jobs {
		jobs[i] = storage.PublishJob{ID: uuid.NewString(), TenantID: tenant}
	}
	jobs[len(jobs)-1].TenantID = uuid.New()
	store := &fakeSchedulerStore{jobs: jobs}
	queue := newTenantJobQueue()
	s := New(store, queue, 10)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	first, second := jobs[0], jobs[1]
	if promoted, err := s.processScheduledJobs(ctx); err != nil || !promoted || ctx.Err() != nil {
		t.Fatalf("promotion waited on a full queue: %t, %v, %v", promoted, err, ctx.Err())
	}
	if tracked := s.excludedJobIDs(); len(tracked) != 2 {
		t.Fatalf("scheduled overflow left tracked jobs %v", tracked)
	}
	for _, id := range []string{first.ID, jobs[len(jobs)-1].ID} {
		delivery, err := queue.Receive(ctx)
		if err != nil || delivery.ID() != id {
			t.Fatalf("scheduled delivery = %v, %v, want %s", delivery, err, id)
		}
		if err := delivery.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.JobPipeline().SubmitWithID(ctx, second.ID, model.JobItem{ID: second.ID, TenantID: tenant}); err != nil {
		t.Fatalf("resubmitting overflow: %v", err)
	}
}

func TestProcessScheduledJobsDrainsFullBurstBatches(t *testing.T) {
	tid := uuid.New()
	fullBatch := make([]storage.PublishJob, storage.ScheduledJobsBatchLimit)
	for i := range fullBatch {
		fullBatch[i] = storage.PublishJob{ID: fmt.Sprintf("batch1-%d", i), TenantID: tid}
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
	if promoted, err := s.processScheduledJobs(context.Background()); err != nil || !promoted {
		t.Fatalf("promotion result = %t, %v", promoted, err)
	}

	if fetches != 2 {
		t.Fatalf("fetches = %d, want 2", fetches)
	}
	if len(pipe.submitted) != storage.ScheduledJobsBatchLimit+1 {
		t.Fatalf("submitted = %d, want %d", len(pipe.submitted), storage.ScheduledJobsBatchLimit+1)
	}
}

func TestScheduledPushWakesForEarlierDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var next atomic.Pointer[time.Time]
	past, later := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	next.Store(&past)
	seen := make(chan *time.Time, 8)
	var reconciled atomic.Int32
	store := &fakeSchedulerStore{
		onNext: func() (time.Duration, bool, error) {
			at := next.Load()
			select {
			case seen <- at:
			default:
			}
			if at == nil {
				return 0, false, nil
			}
			return time.Until(*at), true, nil
		},
		onFetch: func() ([]storage.PublishJob, error) {
			at := next.Swap(nil)
			if at == nil || time.Now().Before(*at) {
				t.Errorf("unexpected promotion at %v for %v", time.Now(), at)
				return nil, nil
			}
			return []storage.PublishJob{{ID: at.String(), TenantID: uuid.New()}}, nil
		},
		onReconcile: func(time.Duration, time.Duration, int) error {
			reconciled.Add(1)
			return nil
		},
	}
	queue := pipeline.NewMemoryPipeline[model.JobItem](2)
	s := New(store, queue, 10)
	s.Start(ctx)
	defer s.Stop()
	expectJob := func(at time.Time) {
		t.Helper()
		delivery, err := queue.Receive(ctx)
		if err != nil || delivery.Get().ID != at.String() {
			t.Fatalf("expected job for %v before recovery tick, got %v, %v", at, delivery, err)
		}
	}
	expectDeadline := func(at *time.Time) {
		t.Helper()
		for {
			select {
			case got := <-seen:
				if got == at {
					return
				}
			case <-ctx.Done():
				t.Fatalf("scheduler never checked deadline %v", at)
			}
		}
	}
	expectJob(past)
	expectDeadline(nil)
	next.Store(&later)
	s.NotifyScheduledPush()
	expectDeadline(&later)
	earlier := time.Now().Add(25 * time.Millisecond)
	next.Store(&earlier)
	s.NotifyScheduledPush()
	expectJob(earlier)
	s.Stop()
	if count := reconciled.Load(); count != 1 {
		t.Fatalf("reconciled %d times, want startup only", count)
	}
}

func TestScheduledPushChecksNextDeadlineAfterPublicationFailure(t *testing.T) {
	due, later := time.Now().Add(-time.Minute), time.Now().Add(25*time.Millisecond)
	jobs := []storage.PublishJob{
		{ID: "full", TenantID: uuid.New(), ScheduledAt: &due},
		{ID: "next", TenantID: uuid.New(), ScheduledAt: &later},
	}
	pipe := &fakeJobPipeline{submitErr: context.DeadlineExceeded}
	drained := make(chan struct{}, 1)
	store := &fakeSchedulerStore{
		onNext: func() (time.Duration, bool, error) {
			if len(jobs) == 0 {
				drained <- struct{}{}
				return 0, false, nil
			}
			return time.Until(*jobs[0].ScheduledAt), true, nil
		},
		onFetch: func() ([]storage.PublishJob, error) {
			job := jobs[0]
			jobs = jobs[1:]
			if job.ID == "next" {
				pipe.submitErr = nil
			}
			return []storage.PublishJob{job}, nil
		},
	}
	s := New(store, pipe, 10)
	s.Start(t.Context())
	defer s.Stop()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("publication failure delayed the next scheduled job until the recovery poll")
	}
	if !reflect.DeepEqual(pipe.ids, []string{"next"}) {
		t.Fatalf("submitted %v, want the next scheduled job", pipe.ids)
	}
}

func TestScheduledPushRetriesWhenEarliestJobIsLocked(t *testing.T) {
	pipe := &fakeJobPipeline{}
	drained := make(chan struct{}, 1)
	fetches := 0
	store := &fakeSchedulerStore{
		onNext: func() (time.Duration, bool, error) {
			if fetches == 2 {
				drained <- struct{}{}
				return 0, false, nil
			}
			return -time.Second, true, nil
		},
		onFetch: func() ([]storage.PublishJob, error) {
			fetches++
			if fetches == 1 {
				return nil, nil
			}
			return []storage.PublishJob{{ID: "unlocked", TenantID: uuid.New()}}, nil
		},
	}
	s := New(store, pipe, 10)
	s.Start(t.Context())
	defer s.Stop()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("a locked job delayed an unrelated scheduled push until the recovery poll")
	}
	if !reflect.DeepEqual(pipe.ids, []string{"unlocked"}) {
		t.Fatalf("submitted %v", pipe.ids)
	}
}

func TestScheduledPushBacksOffOnFailure(t *testing.T) {
	for _, failure := range []string{"deadline", "promotion", "locked"} {
		t.Run(failure, func(t *testing.T) {
			checked := make(chan struct{}, 2)
			store := &fakeSchedulerStore{
				onNext: func() (time.Duration, bool, error) {
					select {
					case checked <- struct{}{}:
					default:
					}
					if failure == "deadline" {
						return 0, false, errors.New("db down")
					}
					return 0, true, nil
				},
			}
			if failure == "promotion" {
				store.getScheduledErr = errors.New("db down")
			}
			s := New(store, &fakeJobPipeline{}, 10)
			s.Start(t.Context())
			defer s.Stop()
			select {
			case <-checked:
			case <-time.After(time.Second):
				t.Fatal("no startup check")
			}
			select {
			case <-checked:
				t.Fatal("retried without waiting for a notification or recovery interval")
			case <-time.After(30 * time.Millisecond):
			}
		})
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

func TestScheduledOfferStopsOnCancellation(t *testing.T) {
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
	if promoted, err := s.processScheduledJobs(ctx); err != nil || promoted {
		t.Fatalf("promotion while stopping = %t, %v", promoted, err)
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

	s.TaskComplete("orphan-1")
	s.mu.Lock()
	s.tracked["orphan-1"].cooldownUntil = time.Now().Add(-time.Second)
	s.mu.Unlock()

	if excluded := s.excludedJobIDs(); len(excluded) != 0 {
		t.Fatalf("excluded after cooldown = %v, want empty", excluded)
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

func TestJobPipelineTracksImmediateJobsAndReleasesOnError(t *testing.T) {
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
	wrapped := s.JobPipeline()

	if err := wrapped.TrySubmitWithID(t.Context(), "imm-1", model.JobItem{ID: "imm-1", TenantID: tid}); err != nil {
		t.Fatal(err)
	}
	s.recoverTenantPushJobs(context.Background(), pushRecoveryMinAge)
	if len(seenExcluded) != 1 || len(seenExcluded[0]) != 1 || seenExcluded[0][0] != "imm-1" {
		t.Fatalf("excluded = %#v, want [[imm-1]]", seenExcluded)
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := wrapped.TrySubmitWithID(ctx, "imm-failed", model.JobItem{ID: "imm-failed", TenantID: tid}); !errors.Is(err, pipeline.ErrFull) {
		t.Fatalf("full queue offer = %v, want ErrFull", err)
	}
	for _, id := range s.excludedJobIDs() {
		if id == "imm-failed" {
			t.Fatal("failed offer left imm-failed tracked")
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

func TestRecoveryAdmitsAnotherTenantBeforeWaitingOnBacklog(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	tenant := uuid.New()
	store := &fakeSchedulerStore{
		onRecover: func(_ time.Duration, _ int, _ ...string) ([]storage.PublishJob, error) {
			return []storage.PublishJob{{ID: "blocked", TenantID: tenant}, {ID: "other", TenantID: uuid.New()}}, nil
		},
	}
	queue := newTenantJobQueue()
	s := New(store, queue, 10)
	if err := queue.Submit(ctx, model.JobItem{ID: "active", TenantID: tenant}); err != nil {
		t.Fatal(err)
	}
	active, err := queue.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.SubmitWithID(ctx, "pending", model.JobItem{ID: "pending", TenantID: tenant}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.recoverTenantPushJobs(ctx, 0)
	}()
	for _, id := range []string{"other", "pending", "blocked"} {
		delivery, err := queue.Receive(ctx)
		if err != nil || delivery.ID() != id {
			t.Fatalf("recovery delivery = %v, %v, want %s", delivery, err, id)
		}
		if err := delivery.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		if id == "other" {
			if err := active.Ack(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	<-done
}

type fakeSchedulerStore struct {
	jobs            []storage.PublishJob
	getScheduledErr error
	onNext          func() (time.Duration, bool, error)
	onFetch         func() ([]storage.PublishJob, error)
	onRecover       func(minAge time.Duration, limit int, excluded ...string) ([]storage.PublishJob, error)
	onReconcile     func(claimTimeout, minSettleAge time.Duration, limit int) error
}

func (f *fakeSchedulerStore) NextScheduledPush(context.Context) (time.Duration, bool, error) {
	if f.onNext != nil {
		return f.onNext()
	}
	return 0, true, nil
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

func (f *fakeSchedulerStore) RepairDeadLetteredPushHandoffs(_ context.Context, _ int) (bool, error) {
	return true, nil
}

type fakeJobPipeline struct {
	submitted []model.JobItem
	ids       []string
	submitErr error
	onSubmit  func()
}

func (f *fakeJobPipeline) Submit(ctx context.Context, item model.JobItem) error {
	return f.SubmitWithID(ctx, item.ID, item)
}

func (f *fakeJobPipeline) TrySubmitWithID(ctx context.Context, id string, item model.JobItem) error {
	return f.SubmitWithID(ctx, id, item)
}

func (f *fakeJobPipeline) SubmitWithID(ctx context.Context, id string, item model.JobItem) error {
	if f.onSubmit != nil {
		f.onSubmit()
	}
	if f.submitErr != nil {
		return f.submitErr
	}
	f.submitted = append(f.submitted, item)
	f.ids = append(f.ids, id)
	return nil
}

func (f *fakeJobPipeline) Receive(ctx context.Context) (pipeline.Delivery[model.JobItem], error) {
	return nil, pipeline.ErrClosed
}

func (f *fakeJobPipeline) Close(ctx context.Context) error {
	return nil
}

func TestPushJobAdmissionDeduplicatesWhileFanoutAndTasksAreActive(t *testing.T) {
	backing := pipeline.NewMemoryPipeline[model.JobItem](4)
	s := New(&fakeSchedulerStore{}, backing, 10)
	queue := s.JobPipeline()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
	submit := func() {
		t.Helper()
		if err := queue.SubmitWithID(ctx, "another-handoff-id", job); err != nil {
			t.Fatal(err)
		}
	}
	submit()
	submit()
	if d, err := queue.Receive(ctx); err != nil || d.ID() != job.ID {
		t.Fatalf("delivery = (%v, %v), want job ID %s", d, err, job.ID)
	} else if err := d.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	s.FanoutStarted(job.ID)
	submit()
	s.TaskQueued(job.ID)
	s.FanoutComplete(job.ID)
	submit()
	s.TaskComplete(job.ID)
	if got := s.tracked[job.ID].queued; got != 0 {
		t.Fatalf("duplicate admissions left queued count = %d", got)
	}
	submit()
	if _, err := queue.Receive(ctx); err != nil {
		t.Fatalf("settled job can be resubmitted for recovery: %v", err)
	}
	if err := queue.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if d, err := queue.Receive(ctx); !errors.Is(err, pipeline.ErrClosed) {
		t.Fatalf("duplicate delivery = (%v, %v)", d, err)
	}
}

func TestSchedulerRecoversExpiredBatchAlongsideActiveTasks(t *testing.T) {
	job := storage.PublishJob{ID: uuid.NewString(), TenantID: uuid.New()}
	store := &fakeSchedulerStore{onRecover: func(_ time.Duration, _ int, excluded ...string) ([]storage.PublishJob, error) {
		if len(excluded) != 1 || excluded[0] != job.ID {
			t.Fatalf("untracked job %v", excluded)
		}
		return []storage.PublishJob{job}, nil
	}}
	queue := &fakeJobPipeline{}
	s := New(store, queue, 10)
	if err := s.JobPipeline().Submit(t.Context(), model.JobItem{ID: job.ID, TenantID: job.TenantID}); err != nil {
		t.Fatal(err)
	}
	s.FanoutStarted(job.ID)
	s.TaskQueued(job.ID)
	s.FanoutComplete(job.ID)
	s.recoverTenantPushJobs(t.Context(), 0)
	s.recoverTenantPushJobs(t.Context(), 0)
	if len(queue.submitted) != 2 || queue.submitted[1].ID != job.ID {
		t.Fatalf("expected one new range planning pass, got %v", queue.submitted)
	}
}
