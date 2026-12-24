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

func TestPushRecoveryLeavesQueuedRangesAndReceiptsAlone(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
	s := scheduler.New(nil, pipeline.NewMemoryPipeline[model.JobItem](1), 1)
	queue := pipeline.NewMemoryPipeline[model.PushBatch](2)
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
			jobs := newPushJobPipeline(shutdownCtx, 1, func(ctx context.Context, tenantID uuid.UUID, jobID string) error {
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
