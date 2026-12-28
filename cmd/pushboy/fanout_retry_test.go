package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/scheduler"
	"github.com/mithileshchellappan/pushboy/internal/workers"
)

func TestPushJobAdmissionUnderBacklog(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := newPushJobPipeline(ctx, 2, 1, nil)
	s := scheduler.New(nil, q, 10)
	tenant := uuid.New()
	a := model.JobItem{ID: "one", TenantID: tenant}
	b := model.JobItem{ID: "two", TenantID: tenant}
	late := model.JobItem{ID: "late", TenantID: uuid.New()}
	submit := func(job model.JobItem) error {
		return s.JobPipeline().TrySubmitWithID(ctx, job.ID, job)
	}
	for _, job := range []model.JobItem{a, b, a, late} {
		if err := submit(job); err != nil {
			t.Fatalf("admit %s: %v", job.ID, err)
		}
	}
	if err := submit(model.JobItem{ID: "excess", TenantID: uuid.New()}); !errors.Is(err, pipeline.ErrFull) {
		t.Fatalf("exceeded shared queue bound: %v", err)
	}
	if err := q.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, job := range []model.JobItem{a, late, b} {
		d, err := q.Receive(ctx)
		if err != nil || d.ID() != job.ID {
			t.Fatalf("expected job %s, got %v, %v", job.ID, d, err)
		}
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.Receive(ctx); !errors.Is(err, pipeline.ErrClosed) {
		t.Fatalf("drained queue: %v", err)
	}
}

func TestPushRecoveryLeavesQueuedRangesAndReceiptsAlone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
	s := scheduler.New(nil, pipeline.NewMemoryPipeline[model.JobItem](1), 1)
	queue := newPushBatchPipeline(2, 2)
	offer := trackPushBatch(s, func(ctx context.Context, batch model.PushBatch) error {
		return queue.TrySubmitWithID(ctx, "", batch)
	})
	submit := func(ordinal int) {
		t.Helper()
		if err := offer(ctx, model.PushBatch{Job: job, Ordinal: ordinal}); err != nil {
			t.Fatalf("offer range %d: %v", ordinal, err)
		}
	}
	receive := func(want int) pipeline.Delivery[model.PushBatch] {
		t.Helper()
		d, err := queue.Receive(ctx)
		if err != nil || d.Get().Ordinal != want {
			t.Fatalf("expected range %d, received %v, %v", want, d, err)
		}
		s.BatchDequeued(d.Get())
		return d
	}
	settle := func(d pipeline.Delivery[model.PushBatch]) {
		t.Helper()
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		s.TaskComplete(job.ID)
	}
	submit(0)
	submit(model.PushBatchReplay)
	submit(0)
	submit(1)
	if err := offer(ctx, model.PushBatch{Job: job, Ordinal: 2}); !errors.Is(err, pipeline.ErrFull) {
		t.Fatalf("expected a full queue, got %v", err)
	}
	oldOwner := receive(0)
	submit(2)
	settle(receive(1))
	submit(0)
	settle(receive(2))
	settle(receive(0))
	s.TaskQueued(job.ID)
	settle(oldOwner)
	submit(model.PushBatchReplay)
	submit(3)
	settle(receive(3))
	s.TaskComplete(job.ID)
	submit(model.PushBatchReplay)
	settle(receive(model.PushBatchReplay))
}

func TestPushJobMasterRecordsFailureOnlyAfterFanoutRetries(t *testing.T) {
	for _, tt := range []struct {
		name               string
		failures           int
		shutdown           bool
		publicationFailure bool
		wantAttempts       int
		wantRecorded       bool
	}{
		{name: "second attempt succeeds", failures: 1, wantAttempts: 2},
		{name: "attempts exhausted", failures: 3, wantAttempts: 3, wantRecorded: true},
		{name: "publication attempts exhausted", failures: 3, publicationFailure: true, wantAttempts: 3},
		{name: "shutdown during last attempt", failures: 3, shutdown: true, wantAttempts: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workerCtx, stopWorker := context.WithTimeout(t.Context(), 2*time.Second)
			defer stopWorker()
			shutdownCtx, beginShutdown := context.WithCancel(t.Context())
			defer beginShutdown()

			job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
			attempts := 0
			recorded := false
			jobs := newPushJobPipeline(shutdownCtx, 1, 1, func(ctx context.Context, tenantID uuid.UUID, jobID string) error {
				if ctx.Err() != nil || tenantID != job.TenantID || jobID != job.ID || attempts != 3 || recorded {
					t.Fatalf("unexpected terminal write for tenant %s, job %s, attempt %d, already recorded %t, context error %v", tenantID, jobID, attempts, recorded, ctx.Err())
				}
				recorded = true
				return nil
			})
			tasks := pipeline.NewMemoryPipeline[model.PushBatch](1)
			master := workers.NewMaster(jobs, tasks, func(context.Context, model.JobItem, func(context.Context, model.PushBatch) error) error {
				attempts++
				if tt.shutdown && attempts == tt.wantAttempts {
					beginShutdown()
				}
				if tt.publicationFailure {
					return workers.ErrTenantPushPublication
				}
				if attempts <= tt.failures {
					return errors.New("injected push fanout failure")
				}
				return nil
			})
			master.SetOnSettled(func(model.JobItem) { stopWorker() })
			if err := jobs.SubmitWithID(workerCtx, job.ID, job); err != nil {
				t.Fatal(err)
			}
			master.Start(workerCtx)
			if attempts != tt.wantAttempts || recorded != tt.wantRecorded {
				t.Fatalf("attempts=%d, terminal failure recorded=%t, want %d/%t", attempts, recorded, tt.wantAttempts, tt.wantRecorded)
			}
		})
	}
}

func TestPushRangesShareCapacityWhileSendersAreBusy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	batches := newPushBatchPipeline(2, 2)
	tasks := newPushTaskPipeline(2, 1)
	busy := model.JobItem{ID: "busy", TenantID: uuid.New()}
	late := model.JobItem{ID: "late", TenantID: uuid.New()}
	for range 2 {
		if err := tasks.Submit(ctx, model.SendTask{Job: &busy}); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan model.PushBatch, 5)
	scanner := workers.NewMaster(batches, tasks, func(ctx context.Context, batch model.PushBatch, emit func(context.Context, model.SendTask) error) error {
		if batch.Job.ID == busy.ID {
			started <- batch
		}
		err := emit(ctx, model.SendTask{Job: &batch.Job})
		if batch.Job.ID == late.ID && err == nil {
			started <- batch
		}
		return err
	})
	drained := make(chan struct{})
	go func() {
		scanner.StartShared(ctx, 3)
		close(drained)
	}()
	start := func(job model.JobItem, ordinal int) {
		t.Helper()
		if err := batches.TrySubmitWithID(ctx, "", model.PushBatch{Job: job, Ordinal: ordinal}); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(job model.JobItem) {
		t.Helper()
		select {
		case b := <-started:
			if b.Job.ID != job.ID {
				t.Fatalf("started %s while waiting for %s", b.Job.ID, job.ID)
			}
		case <-ctx.Done():
			t.Fatalf("range for %s stalled", job.ID)
		}
	}
	start(busy, 0)
	start(busy, 1)
	wait(busy)
	wait(busy)
	start(busy, 2)
	start(busy, 3)
	start(late, 0)
	wait(late)
	if err := batches.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 7 {
		d, err := tasks.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if (i == 1) != (d.Get().Job.ID == late.ID) {
			t.Fatalf("task %d dispatched %s", i, d.Get().Job.ID)
		}
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-drained:
	case <-ctx.Done():
		t.Fatal("range workers failed to drain")
	}
}

func TestClosedDownstreamReleasesActiveRange(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := newPushBatchPipeline(2, 1)
	for i := range 2 {
		if err := q.Submit(ctx, model.PushBatch{Ordinal: i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Close(ctx); err != nil {
		t.Fatal(err)
	}
	calls := 0
	w := workers.NewSender(q, func(context.Context, model.PushBatch) error {
		calls++
		return pipeline.ErrClosed
	})
	w.Start(ctx)
	if calls != 2 || ctx.Err() != nil {
		t.Fatalf("drained %d ranges: %v", calls, ctx.Err())
	}
}
