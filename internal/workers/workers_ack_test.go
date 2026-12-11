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
	queue := [][]pendingOutcome[model.DeliveryReceipt]{{
		{delivery: fakeOutcomeDelivery[model.DeliveryReceipt]{id: "d-ok", outcome: sendOutcome("ok"), acked: &ackedOK, nacked: &nackedOK}},
		{delivery: fakeOutcomeDelivery[model.DeliveryReceipt]{id: "d-poison", outcome: sendOutcome("poison"), acked: &ackedPoison, nacked: &nackedPoison}},
	}}

	for range maxOutcomeFlushAttempts + 1 {
		queue = worker.processChunkQueue(context.Background(), queue, true, maxOutcomeBisectCalls)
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

func TestWorkersCallOnStartAndOnSettledOnceAcrossRetries(t *testing.T) {
	var (
		mu             sync.Mutex
		masterStarts   = make(map[string]int)
		masterSettled  = make(map[string]int)
		senderSettled  = make(map[string]int)
		masterAttempts = make(map[string]int)
		senderAttempts = make(map[string]int)
	)

	jobs := pipeline.NewMemoryPipelineWithOptions[string](1, pipeline.MemoryOptions[string]{MaxAttempts: 2})
	tasks := pipeline.NewMemoryPipelineWithOptions[string](1, pipeline.MemoryOptions[string]{MaxAttempts: 2})

	master := NewMaster(jobs, tasks, func(ctx context.Context, job string, emit func(context.Context, string) error) error {
		mu.Lock()
		masterAttempts[job]++
		a := masterAttempts[job]
		settledSoFar := masterSettled[job]
		mu.Unlock()
		if settledSoFar != 0 {
			t.Errorf("master job %s settled prematurely before attempt %d", job, a)
		}
		if a == 1 {
			return errors.New("transient fanout error")
		}
		if job == "dead" {
			return errors.New("permanent fanout error")
		}
		return emit(ctx, "task-"+job)
	})
	master.SetOnStart(func(job string) {
		mu.Lock()
		masterStarts[job]++
		mu.Unlock()
	})
	master.SetOnSettled(func(job string) {
		mu.Lock()
		masterSettled[job]++
		mu.Unlock()
	})

	sender := NewSender(tasks, func(_ context.Context, task string) error {
		mu.Lock()
		senderAttempts[task]++
		a := senderAttempts[task]
		settledSoFar := senderSettled[task]
		mu.Unlock()
		if settledSoFar != 0 {
			t.Errorf("sender task %s settled prematurely before attempt %d", task, a)
		}
		if a == 1 {
			return errors.New("transient dispatch error")
		}
		return nil
	})
	sender.SetOnSettled(func(task string) {
		mu.Lock()
		senderSettled[task]++
		mu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); master.Start(ctx) }()
	go func() { defer wg.Done(); sender.Start(ctx) }()

	if err := jobs.SubmitWithID(context.Background(), "j-ok", "ok"); err != nil {
		t.Fatalf("submit ok: %v", err)
	}
	if err := jobs.SubmitWithID(context.Background(), "j-dead", "dead"); err != nil {
		t.Fatalf("submit dead: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := masterSettled["ok"] == 1 && masterSettled["dead"] == 1 && senderSettled["task-ok"] == 1
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if masterStarts["ok"] != 1 || masterStarts["dead"] != 1 {
		t.Fatalf("masterStarts = %v, want ok=1 dead=1", masterStarts)
	}
	if masterSettled["ok"] != 1 || masterSettled["dead"] != 1 {
		t.Fatalf("masterSettled = %v, want ok=1 dead=1", masterSettled)
	}
	if senderAttempts["task-ok"] != 2 || senderSettled["task-ok"] != 1 {
		t.Fatalf("sender task-ok attempts=%d settled=%d, want 2/1", senderAttempts["task-ok"], senderSettled["task-ok"])
	}
}
