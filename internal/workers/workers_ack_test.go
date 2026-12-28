package workers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

func TestPushWorkersSettleOnlyAfterFinalAttempt(t *testing.T) {
	for _, tt := range []struct {
		name     string
		failures int
		attempts int
	}{
		{"success", 0, 1},
		{"transient", 1, 2},
		{"exhausted", 3, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
			failure := errors.New("push failure")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()

			var letters []pipeline.DeadLetter[model.JobItem]
			jobs := pipeline.NewTenantPipeline(1, 1, func(j model.JobItem) uuid.UUID {
				return j.TenantID
			}, func(_ context.Context, dl pipeline.DeadLetter[model.JobItem]) {
				letters = append(letters, dl)
			})
			batches := pipeline.NewTenantPipeline(1, 1, func(b model.PushBatch) uuid.UUID {
				return b.Job.TenantID
			}, nil)
			starts, plans, settled := 0, 0, 0
			planner := NewMaster(jobs, batches, func(ctx context.Context, j model.JobItem, emit func(context.Context, model.PushBatch) error) error {
				plans++
				if plans <= tt.failures {
					return failure
				}
				return emit(ctx, model.PushBatch{Job: j})
			})
			planner.SetOnStart(func(model.JobItem) { starts++ })
			planCtx, stopPlanner := context.WithCancel(ctx)
			defer stopPlanner()
			planner.SetOnSettled(func(model.JobItem) {
				settled++
				stopPlanner()
			})
			if err := jobs.SubmitWithID(ctx, job.ID, job); err != nil {
				t.Fatal(err)
			}
			planner.StartShared(planCtx, 2)
			if starts != 1 || plans != tt.attempts || settled != 1 {
				t.Fatalf("planner starts=%d attempts=%d settled=%d", starts, plans, settled)
			}
			if tt.failures == tt.attempts {
				if len(letters) != 1 || letters[0].ID != job.ID || letters[0].Attempts != tt.attempts || !errors.Is(letters[0].Cause, failure) {
					t.Fatalf("dead letters = %+v", letters)
				}
			} else if len(letters) != 0 {
				t.Fatalf("successful job dead-lettered: %+v", letters)
			}

			tasks := pipeline.NewTenantPipeline(1, 1, func(task model.SendTask) uuid.UUID {
				return task.Job.TenantID
			}, nil)
			sends, completed := 0, 0
			sender := NewSender(tasks, func(context.Context, model.SendTask) error {
				sends++
				if sends <= tt.failures {
					return failure
				}
				return nil
			})
			sender.SetOnSettled(func(model.SendTask) {
				completed++
				cancel()
			})
			if err := tasks.Submit(ctx, model.SendTask{Job: &job}); err != nil {
				t.Fatal(err)
			}
			sender.Start(ctx)
			if sends != tt.attempts || completed != 1 {
				t.Fatalf("sender attempts=%d settled=%d", sends, completed)
			}
		})
	}
}

func TestOutcomeWorkerAcksSucceededAndNacksPoisonItems(t *testing.T) {
	ackedOK, nackedOK := 0, 0
	ackedPoison, nackedPoison := 0, 0

	writer := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
		for _, r := range receipts {
			if r.JobID == "poison" {
				return errors.New("poison")
			}
		}
		return nil
	})
	worker := NewPushOutcomeWorker(writer, nil, 4, 10)
	queue := [][]pendingOutcome[model.SendOutcome]{{
		{delivery: fakeOutcomeDelivery[model.SendOutcome]{id: "d-ok", outcome: sendOutcome("ok"), acked: &ackedOK, nacked: &nackedOK}},
		{delivery: fakeOutcomeDelivery[model.SendOutcome]{id: "d-poison", outcome: sendOutcome("poison"), acked: &ackedPoison, nacked: &nackedPoison}},
	}}

	for range maxOutcomeFlushAttempts + 1 {
		queue = worker.processChunkQueue(context.Background(), queue)
	}
	if len(queue) != 0 {
		t.Fatalf("remaining queue = %d, want 0", len(queue))
	}
	if ackedOK != 1 || nackedOK != 0 {
		t.Fatalf("ok delivery acked=%d nacked=%d, want 1/0", ackedOK, nackedOK)
	}
	if ackedPoison != 0 || nackedPoison != 1 {
		t.Fatalf("poison delivery acked=%d nacked=%d, want 0/1", ackedPoison, nackedPoison)
	}
}
