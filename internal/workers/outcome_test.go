package workers

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

func TestPushOutcomeWorkerProcessOutcomeAppliesReceipts(t *testing.T) {
	storeErr := errors.New("push write failed")

	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "success"},
		{name: "error propagates", err: storeErr, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakePushOutcomeWriter{err: tt.err}
			worker := NewPushOutcomeWorker(store, nil, 10, 10)
			batch := []pendingOutcome[model.SendOutcome]{
				{delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("push-job")}},
			}

			err := worker.processPending(context.Background(), batch)

			if tt.wantErr && !errors.Is(err, storeErr) {
				t.Fatalf("processPending error = %v, want %v", err, storeErr)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("processPending error = %v, want nil", err)
			}
			if len(store.receipts) != 1 {
				t.Fatalf("push receipts len = %d, want 1", len(store.receipts))
			}
			if got := store.receipts[0].JobID; got != "push-job" {
				t.Fatalf("push receipt JobID = %q, want push-job", got)
			}
		})
	}
}

func TestPushOutcomeWorkerClampsInvalidSettings(t *testing.T) {
	pushWorker := NewPushOutcomeWorker(&fakePushOutcomeWriter{}, nil, -1, 0)
	if pushWorker.queueSize != 1 || pushWorker.queueFlushTime != 1 {
		t.Fatalf("push worker settings = %d/%d, want 1/1", pushWorker.queueSize, pushWorker.queueFlushTime)
	}
}

func TestPushOutcomeWorkerRetriesFinalBatchOnClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ids := []string{"a", "b", "c", "d", "e", "f", "g"}
	pipe := pipeline.NewMemoryPipelineWithOptions(len(ids), pipeline.MemoryOptions[model.SendOutcome]{MaxAttempts: 1})
	for _, id := range ids {
		if err := pipe.Submit(ctx, sendOutcome(id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := pipe.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var availableAt time.Time
	var persisted []string
	store := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
		if availableAt.IsZero() {
			availableAt = time.Now().Add(350 * time.Millisecond)
		}
		if time.Now().Before(availableAt) {
			return errors.New("temporary write failure")
		}
		for _, receipt := range receipts {
			persisted = append(persisted, receipt.JobID)
		}
		return nil
	})
	worker := NewPushOutcomeWorker(store, pipe, 2, 60)
	worker.Start(ctx)
	slices.Sort(persisted)
	if !slices.Equal(persisted, ids) || ctx.Err() != nil {
		t.Fatalf("persisted %v, want %v within the graceful drain", persisted, ids)
	}
}

func TestPushOutcomeWorkerDrainsFreshBatchBeforeFailedBacklog(t *testing.T) {
	for _, freshCount := range []int{1, 2} {
		t.Run(strconv.Itoa(freshCount), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			const backlog = 100
			pipe := pipeline.NewMemoryPipeline[model.SendOutcome](backlog + freshCount)
			for range backlog {
				if err := pipe.Submit(ctx, sendOutcome("backlog")); err != nil {
					t.Fatal(err)
				}
			}
			for range freshCount {
				if err := pipe.Submit(ctx, sendOutcome("fresh")); err != nil {
					t.Fatal(err)
				}
			}
			if err := pipe.Close(ctx); err != nil {
				t.Fatal(err)
			}
			var fresh, recovered, failuresAfterFresh int
			writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
				if receipts[0].JobID == "fresh" {
					fresh += len(receipts)
					return nil
				}
				if fresh == 0 {
					return errors.New("temporary write failure on backlogged job")
				}
				if failuresAfterFresh < 5 {
					failuresAfterFresh++
					return errors.New("backlogged job still unavailable")
				}
				recovered += len(receipts)
				return nil
			})
			worker := NewPushOutcomeWorker(writer, pipe, 2, 60)
			worker.Start(ctx)
			if fresh != freshCount || recovered != backlog || ctx.Err() != nil {
				t.Fatalf("fresh=%d, recovered=%d, context=%v; want %d and %d within the drain deadline", fresh, recovered, ctx.Err(), freshCount, backlog)
			}
		})
	}
}

func TestPushOutcomeWorkerBoundsDrainWritesDuringOutage(t *testing.T) {
	for _, batchSize := range []int{501, 500, 250} {
		t.Run(strconv.Itoa(batchSize), func(t *testing.T) {
			t.Parallel()
			const count = 500
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			pipe := pipeline.NewMemoryPipeline[model.SendOutcome](count)
			for i := range count {
				if err := pipe.Submit(ctx, sendOutcome(strconv.Itoa(i))); err != nil {
					t.Fatal(err)
				}
			}
			if err := pipe.Close(ctx); err != nil {
				t.Fatal(err)
			}

			var availableAt time.Time
			var failedSizes []int
			applied := make(map[string]int, count)
			writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
				if availableAt.IsZero() {
					availableAt = time.Now().Add(time.Second)
				}
				if time.Now().Before(availableAt) {
					failedSizes = append(failedSizes, len(receipts))
					return errors.New("temporary write failure")
				}
				for _, receipt := range receipts {
					applied[receipt.JobID]++
				}
				return nil
			})
			worker := NewPushOutcomeWorker(writer, pipe, batchSize, 60)
			worker.Start(ctx)
			if len(failedSizes) > 13 {
				t.Fatalf("%d failed writes during a one-second outage, want at most 13", len(failedSizes))
			}
			if len(failedSizes) >= 2 && (failedSizes[0] != min(count, batchSize) || failedSizes[1] != min(count, batchSize)) {
				t.Fatalf("first two write sizes = %v, want the whole batch for both", failedSizes[:2])
			}
			for i := range count {
				if got := applied[strconv.Itoa(i)]; got != 1 {
					t.Fatalf("receipt %d applied %d times, want 1", i, got)
				}
			}
		})
	}
}

func TestPushOutcomeWorkerRetriesCanceledFinalWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pipe := pipeline.NewMemoryPipeline[model.SendOutcome](1)
	if err := pipe.Submit(ctx, sendOutcome("final")); err != nil {
		t.Fatal(err)
	}
	if err := pipe.Close(ctx); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	store := tenantPushOutcomeWriterFunc(func(writeCtx context.Context, _ []model.DeliveryReceipt) error {
		attempts++
		switch attempts {
		case 1, 2:
			return errors.New("temporary write failure")
		case 3:
			cancel()
		}
		return writeCtx.Err()
	})
	worker := NewPushOutcomeWorker(store, pipe, 10, 60)
	worker.Start(ctx)
	if attempts != 4 {
		t.Fatalf("final batch attempted %d times, want 4 including the canceled write", attempts)
	}
}

func TestPushOutcomeWorkerIsolatesPoisonReceiptAndDropsAfterMaxAttempts(t *testing.T) {
	var mu sync.Mutex
	applied := make([]string, 0)
	poisonAttempts := 0
	writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range receipts {
			if r.JobID == "poison" {
				if len(receipts) == 1 {
					poisonAttempts++
				}
				return errors.New("permanent failure")
			}
		}
		for _, r := range receipts {
			applied = append(applied, r.JobID)
		}
		return nil
	})

	worker := NewPushOutcomeWorker(writer, nil, 4, 10)
	batch := []pendingOutcome[model.SendOutcome]{
		{delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("ok-1")}},
		{delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("poison")}},
		{delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("ok-2")}},
		{delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("ok-3")}},
	}

	retry := worker.processChunkQueue(context.Background(), [][]pendingOutcome[model.SendOutcome]{batch}, true, maxOutcomeBisectCalls)
	if len(retry) != 1 || len(retry[0]) != 1 || retry[0][0].delivery.Get().Receipt.JobID != "poison" || retry[0][0].attempts != 1 {
		t.Fatalf("retry after first flush = %+v, want single poison item with attempts=1", retry)
	}
	mu.Lock()
	gotApplied := append([]string(nil), applied...)
	mu.Unlock()
	slices.Sort(gotApplied)
	if !slices.Equal(gotApplied, []string{"ok-1", "ok-2", "ok-3"}) {
		t.Fatalf("applied healthy receipts = %v, want [ok-1 ok-2 ok-3]", gotApplied)
	}

	// Exhaust remaining retry attempts; item must be dropped after maxOutcomeFlushAttempts.
	retry = worker.processChunkQueue(context.Background(), retry, true, maxOutcomeBisectCalls)
	if len(retry) != 1 || len(retry[0]) != 1 || retry[0][0].attempts != 2 {
		t.Fatalf("retry after second flush = %+v, want attempts=2", retry)
	}
	retry = worker.processChunkQueue(context.Background(), retry, true, maxOutcomeBisectCalls)
	if len(retry) != 0 {
		t.Fatalf("retry after third flush = %+v, want dropped", retry)
	}
	if poisonAttempts < maxOutcomeFlushAttempts {
		t.Fatalf("poisonAttempts = %d, want at least %d", poisonAttempts, maxOutcomeFlushAttempts)
	}
}

func TestPushOutcomeWorkerStartIsolatesPoisonAndDrainsCleanly(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	var mu sync.Mutex
	applied := make(map[string]int)
	writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
		mu.Lock()
		defer mu.Unlock()
		for _, r := range receipts {
			if r.JobID == "poison" {
				return errors.New("poison error")
			}
		}
		for _, r := range receipts {
			applied[r.JobID]++
		}
		return nil
	})

	pipe := pipeline.NewMemoryPipeline[model.SendOutcome](16)
	worker := NewPushOutcomeWorker(writer, pipe, 2, 10)

	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Start(ctx)
	}()

	for _, id := range []string{"ok-1", "poison", "ok-2", "ok-3", "ok-4", "ok-5"} {
		if err := pipe.Submit(context.Background(), sendOutcome(id)); err != nil {
			t.Fatalf("submit %s: %v", id, err)
		}
	}
	if err := pipe.Close(context.Background()); err != nil {
		t.Fatalf("close pipeline: %v", err)
	}

	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("outcome worker did not exit after pipeline close")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, id := range []string{"ok-1", "ok-2", "ok-3", "ok-4", "ok-5"} {
		if applied[id] != 1 {
			t.Fatalf("receipt %s applied %d times, want 1", id, applied[id])
		}
	}
	if applied["poison"] != 0 {
		t.Fatalf("poison receipt was unexpectedly applied %d times", applied["poison"])
	}
}

func TestPushOutcomeWorkerBoundsBisectCallsAndPreservesHealthyHalf(t *testing.T) {
	t.Run("distributed poison in large batch preserves all healthy receipts across ticks", func(t *testing.T) {
		applied := 0
		writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
			for _, r := range receipts {
				if r.JobID == "poison" {
					return errors.New("poison")
				}
			}
			applied += len(receipts)
			return nil
		})
		worker := NewPushOutcomeWorker(writer, nil, 1000, 10)
		batch := make([]pendingOutcome[model.SendOutcome], 1000)
		for i := range batch {
			id := "healthy"
			if i%50 == 0 {
				id = "poison"
			}
			batch[i] = pendingOutcome[model.SendOutcome]{
				delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome(id)},
			}
		}

		queue := [][]pendingOutcome[model.SendOutcome]{batch}
		for range 20 {
			if len(queue) == 0 {
				break
			}
			queue = worker.processChunkQueue(context.Background(), queue, true, maxOutcomeBisectCalls)
		}
		if len(queue) != 0 {
			t.Fatalf("unresolved queue chunks remaining = %d, want 0", len(queue))
		}
		if applied != 980 {
			t.Fatalf("applied healthy receipts = %d, want 980", applied)
		}
	})

	t.Run("systemic outage caps bisect calls", func(t *testing.T) {
		calls := 0
		writer := tenantPushOutcomeWriterFunc(func(_ context.Context, _ []model.DeliveryReceipt) error {
			calls++
			return errors.New("db down")
		})
		worker := NewPushOutcomeWorker(writer, nil, 64, 10)
		batch := make([]pendingOutcome[model.SendOutcome], 64)
		for i := range batch {
			batch[i] = pendingOutcome[model.SendOutcome]{
				delivery: fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("job")},
			}
		}

		retry := worker.processChunkQueue(context.Background(), [][]pendingOutcome[model.SendOutcome]{batch}, true, maxOutcomeBisectCalls)
		total := 0
		for _, chunk := range retry {
			total += len(chunk)
		}
		if total != 64 {
			t.Fatalf("remaining items = %d, want 64", total)
		}
		if calls > maxOutcomeBisectCalls {
			t.Fatalf("apply calls = %d, want <= %d", calls, maxOutcomeBisectCalls)
		}
	})
}

func TestPushOutcomeWorkerCapsRetryBufferOnPersistentFailure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	var mu sync.Mutex
	maxBatchSeen := 0
	writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
		mu.Lock()
		if len(receipts) > maxBatchSeen {
			maxBatchSeen = len(receipts)
		}
		mu.Unlock()
		return errors.New("db offline")
	})

	pipe := pipeline.NewMemoryPipeline[model.SendOutcome](32)
	worker := NewPushOutcomeWorker(writer, pipe, 3, 10)

	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Start(ctx)
	}()

	for i := 0; i < 12; i++ {
		if err := pipe.Submit(context.Background(), sendOutcome("job")); err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
	}
	if err := pipe.Close(context.Background()); err != nil {
		t.Fatalf("close pipeline: %v", err)
	}

	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("outcome worker did not exit after pipeline close")
	}

	mu.Lock()
	defer mu.Unlock()
	if maxBatchSeen > 3 {
		t.Fatalf("maxBatchSeen = %d, want <= queueSize (3)", maxBatchSeen)
	}
}

type fakePushOutcomeWriter struct {
	err      error
	receipts []model.DeliveryReceipt
}

func (f *fakePushOutcomeWriter) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	f.receipts = append(f.receipts, receipts...)
	return f.err
}

type fakeOutcomeDelivery[T any] struct {
	id      string
	attempt int
	outcome T
	acked   *int
	nacked  *int
}

func (f fakeOutcomeDelivery[T]) ID() string {
	return f.id
}

func (f fakeOutcomeDelivery[T]) Attempt() int {
	if f.attempt < 1 {
		return 1
	}
	return f.attempt
}

func (f fakeOutcomeDelivery[T]) Get() T {
	return f.outcome
}

func (f fakeOutcomeDelivery[T]) Ack(context.Context) error {
	if f.acked != nil {
		*f.acked++
	}
	return nil
}

func (f fakeOutcomeDelivery[T]) Nack(context.Context, error) (bool, error) {
	if f.nacked != nil {
		*f.nacked++
	}
	return false, nil
}

func sendOutcome(jobID string) model.SendOutcome {
	return model.SendOutcome{
		Task: model.SendTask{
			Job: &model.JobItem{ID: jobID, JobType: model.JobTypePush},
		},
		Receipt: model.DeliveryReceipt{
			JobID:   jobID,
			TokenID: jobID + "-token",
			Status:  model.DeliveryStatusFailed,
		},
	}
}
