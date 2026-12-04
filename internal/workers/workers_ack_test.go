package workers

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

func TestMasterWorkerAcksOnSuccessAndNacksToDeadLetterOnFailure(t *testing.T) {
	var (
		mu          sync.Mutex
		deadLetters []pipeline.DeadLetter[string]
		emitted     []string
	)
	jobs := pipeline.NewMemoryPipelineWithOptions(4, pipeline.MemoryOptions[string]{
		MaxAttempts: 2,
		OnDeadLetter: func(_ context.Context, dl pipeline.DeadLetter[string]) {
			mu.Lock()
			deadLetters = append(deadLetters, dl)
			mu.Unlock()
		},
	})
	tasks := pipeline.NewMemoryPipeline[string](4)

	attempts := make(map[string]int)
	master := NewMaster(jobs, tasks, func(ctx context.Context, job string, emit func(context.Context, string) error) error {
		mu.Lock()
		attempts[job]++
		a := attempts[job]
		mu.Unlock()
		if job == "always-fail" {
			return errors.New("boom")
		}
		if job == "flaky" && a == 1 {
			return errors.New("transient")
		}
		if err := emit(ctx, "task-"+job); err != nil {
			return err
		}
		mu.Lock()
		emitted = append(emitted, job)
		mu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		master.Start(ctx)
	}()

	for _, id := range []string{"ok", "flaky", "always-fail"} {
		if err := jobs.SubmitWithID(context.Background(), "id-"+id, id); err != nil {
			t.Fatalf("submit %s: %v", id, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ready := len(emitted) == 2 && len(deadLetters) == 1
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if attempts["ok"] != 1 || attempts["flaky"] != 2 || attempts["always-fail"] != 2 {
		t.Fatalf("attempts = %v, want ok=1 flaky=2 always-fail=2", attempts)
	}
	if len(deadLetters) != 1 || deadLetters[0].ID != "id-always-fail" || deadLetters[0].Attempts != 2 {
		t.Fatalf("deadLetters = %+v, want [{ID:id-always-fail Attempts:2}]", deadLetters)
	}
}

func TestSenderWorkerAcksOnSuccessAndNacksToDeadLetterOnFailure(t *testing.T) {
	var (
		mu          sync.Mutex
		deadLetters []pipeline.DeadLetter[string]
		attempts    = make(map[string]int)
	)
	tasks := pipeline.NewMemoryPipelineWithOptions(4, pipeline.MemoryOptions[string]{
		MaxAttempts: 2,
		OnDeadLetter: func(_ context.Context, dl pipeline.DeadLetter[string]) {
			mu.Lock()
			deadLetters = append(deadLetters, dl)
			mu.Unlock()
		},
	})

	sender := NewSender(tasks, func(_ context.Context, task string) error {
		mu.Lock()
		attempts[task]++
		a := attempts[task]
		mu.Unlock()
		if task == "fail" {
			return errors.New("provider error")
		}
		if task == "retry-once" && a == 1 {
			return errors.New("temporary")
		}
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sender.Start(ctx)
	}()

	for _, task := range []string{"ok", "retry-once", "fail"} {
		if err := tasks.SubmitWithID(context.Background(), "task-"+task, task); err != nil {
			t.Fatalf("submit %s: %v", task, err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		ready := attempts["ok"] == 1 && attempts["retry-once"] == 2 && len(deadLetters) == 1
		mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if attempts["ok"] != 1 || attempts["retry-once"] != 2 || attempts["fail"] != 2 {
		t.Fatalf("attempts = %v, want ok=1 retry-once=2 fail=2", attempts)
	}
	if len(deadLetters) != 1 || deadLetters[0].ID != "task-fail" || deadLetters[0].Attempts != 2 {
		t.Fatalf("deadLetters = %+v, want [{ID:task-fail Attempts:2}]", deadLetters)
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
