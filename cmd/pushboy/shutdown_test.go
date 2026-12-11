package main

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/scheduler"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

type recordingPipe struct {
	name  string
	inner pipelineCloser
	log   *eventLog
}

func (p recordingPipe) Close(ctx context.Context) error {
	p.log.add("close:" + p.name)
	return p.inner.Close(ctx)
}

func TestShutdownWorkersClosesStoreAfterDrainingStagesInOrder(t *testing.T) {
	log := &eventLog{}
	var stages []drainStage
	for _, name := range []string{"job", "task", "dlq"} {
		pipe := pipeline.NewMemoryPipeline[int](1)
		wg := new(sync.WaitGroup)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := pipe.Receive(t.Context()); !errors.Is(err, pipeline.ErrClosed) {
				t.Errorf("receive on %s = %v, want closed", name, err)
			}
			log.add("workers-exited:" + name)
		}()
		stages = append(stages, drainStage{name: name, pipe: recordingPipe{name, pipe, log}, workers: wg})
	}

	graceful := shutdownWorkers(5*time.Second,
		func() { log.add("cancel-workers") },
		func() { log.add("stop-producers") },
		[][]drainStage{stages},
		func() error {
			log.add("close-store")
			return nil
		},
	)
	if !graceful {
		t.Fatal("workers did not shut down gracefully")
	}
	want := []string{
		"stop-producers",
		"close:job", "workers-exited:job",
		"close:task", "workers-exited:task",
		"close:dlq", "workers-exited:dlq",
		"close-store",
	}
	if got := log.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("shutdown events = %v, want %v", got, want)
	}
}

func TestShutdownWorkersDrainsIndependentLanesTogether(t *testing.T) {
	push := pipeline.NewMemoryPipeline[int](1)
	activity := pipeline.NewMemoryPipeline[int](1)
	var pushWorkers, activityWorkers sync.WaitGroup
	pushWorkers.Add(1)
	done := make(chan bool, 1)
	go func() {
		done <- shutdownWorkers(3*time.Second, nil, nil, [][]drainStage{
			{{name: "push", pipe: push, workers: &pushWorkers}},
			{{name: "activities", pipe: activity, workers: &activityWorkers}},
		}, nil)
	}()
	defer func() {
		pushWorkers.Done()
		if !<-done {
			t.Error("shutdown exceeded its timeout")
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := activity.Receive(ctx); !errors.Is(err, pipeline.ErrClosed) {
		t.Fatalf("activity lane did not close while push workers were draining: %v", err)
	}
}

func TestDrainChainToleratesAlreadyClosedPipeline(t *testing.T) {
	p := pipeline.NewMemoryPipeline[int](1)
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("first close: %v", err)
	}

	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		drainChain(context.Background(), []drainStage{
			{name: "job", pipe: p, workers: &wg},
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("drainChain hung on an already-closed pipeline")
	}
}

func TestShutdownPhasesReceiveIndependentTimeoutBudgets(t *testing.T) {
	const timeout = 20 * time.Millisecond

	httpCtx, httpCancel := newShutdownPhaseContext(timeout)
	<-httpCtx.Done()
	httpCancel()

	drainCtx, drainCancel := newShutdownPhaseContext(timeout)
	defer drainCancel()
	if err := drainCtx.Err(); err != nil {
		t.Fatalf("drain context started expired after HTTP phase: %v", err)
	}
}

func TestShutdownWorkersBoundsBlockedSchedulerAndCancelsIt(t *testing.T) {
	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()

	// Unbuffered queue with no reader forces scheduler Submit to block until workerCtx is canceled.
	fullPipe := pipeline.NewMemoryPipeline[model.JobItem](0)
	tid := uuid.New()
	inSubmit := make(chan struct{})
	var failedCount atomic.Int32
	store := &blockedShutdownSchedulerStore{
		jobs: []storage.PublishJob{{ID: "blocked-job", TenantID: tid}},
		onFetch: func() {
			select {
			case <-inSubmit:
			default:
				close(inSubmit)
			}
		},
		onFail: func() { failedCount.Add(1) },
	}
	sched := scheduler.New(store, fullPipe, 1)
	sched.Start(workerCtx)

	select {
	case <-inSubmit:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler tick did not begin in time")
	}

	var emptyWg sync.WaitGroup
	start := time.Now()
	graceful := shutdownWorkers(
		100*time.Millisecond,
		workerCancel,
		sched.Stop,
		[][]drainStage{{{name: "job pipeline", pipe: fullPipe, workers: &emptyWg}}},
		nil,
	)
	if graceful {
		t.Fatal("shutdownWorkers returned graceful=true despite blocked scheduler submission")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdownWorkers took %v, expected bounded timeout + prompt cancel", elapsed)
	}
	if failedCount.Load() != 0 {
		t.Fatalf("RecordQueueHandoffFailure calls = %d, want 0 so startup recovery can redeliver queued jobs", failedCount.Load())
	}
}

type blockedShutdownSchedulerStore struct {
	jobs    []storage.PublishJob
	onFetch func()
	onFail  func()
}

func (b *blockedShutdownSchedulerStore) GetScheduledJobs(_ context.Context) ([]storage.PublishJob, error) {
	b.onFetch()
	return b.jobs, nil
}

func (b *blockedShutdownSchedulerStore) GetRecoverableTenantPushJobs(_ context.Context, _ time.Duration, _ int, _ ...string) ([]storage.PublishJob, error) {
	return nil, nil
}

func (b *blockedShutdownSchedulerStore) ReconcileTenantPushJobs(_ context.Context, _, _ time.Duration, _ int) error {
	return nil
}

func (b *blockedShutdownSchedulerStore) RepairDeadLetteredPushHandoffs(_ context.Context, _ int) (bool, error) {
	return true, nil
}

func (b *blockedShutdownSchedulerStore) ClaimPushJobHandoff(context.Context, uuid.UUID, string, string, time.Duration) (uuid.UUID, error) {
	return uuid.New(), nil
}

func (b *blockedShutdownSchedulerStore) MarkQueueHandoffPublished(context.Context, uuid.UUID, string) error {
	return nil
}

func (b *blockedShutdownSchedulerStore) RecordQueueHandoffFailure(context.Context, uuid.UUID, string, time.Duration, string) (string, error) {
	b.onFail()
	return storage.QueueHandoffPending, nil
}
