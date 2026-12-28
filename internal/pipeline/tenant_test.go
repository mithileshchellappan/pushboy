package pipeline

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestTenantHandoffCancellation(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	q := NewTenantPipeline(0, 1, func(n int) uuid.UUID { return uuid.UUID{byte(n)} }, nil)
	for _, before := range []bool{true, false} {
		reader, cancel := context.WithCancel(ctx)
		result := make(chan error, 1)
		go func() {
			d, err := q.Receive(reader)
			if err == nil {
				err = d.Ack(ctx)
			}
			result <- err
		}()
		waitForTenantQueue(t, ctx, q, 1, 0)
		if before {
			cancel()
		}
		sent := q.TrySubmitWithID(ctx, "handoff", 1)
		cancel()
		received := <-result
		if before && (!errors.Is(sent, ErrFull) || !errors.Is(received, ErrClosed)) ||
			!before && (sent != nil || received != nil) {
			t.Fatalf("cancel before offer = %v, submit = %v, receive = %v", before, sent, received)
		}
	}
}

func TestTenantRetriesRetainCapacityAndOrder(t *testing.T) {
	t.Run("default", func(t *testing.T) { testTenantRetries(t, false) })
	t.Run("timed", func(t *testing.T) { testTenantRetries(t, true) })
}

func testTenantRetries(t *testing.T, timed bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := NewTenantPipeline(1, 2, func(n int) uuid.UUID { return uuid.UUID{byte(n / 10)} }, nil)
	samples := 0
	if timed {
		started := time.Now()
		q.ObserveWait = func(wait time.Duration) {
			if wait < 0 || wait > time.Since(started) {
				t.Fatalf("invalid queue wait %v", wait)
			}
			samples++
		}
	}
	receive := func(item, attempt int) Delivery[int] {
		t.Helper()
		d, err := q.Receive(ctx)
		if err != nil || d.Get() != item || d.Attempt() != attempt {
			t.Fatalf("receive %d attempt %d: %v, %v", item, attempt, d, err)
		}
		return d
	}
	var held []Delivery[int]
	for _, item := range []int{1, 2, 3, 10} {
		if err := q.TrySubmitWithID(ctx, "", item); err != nil {
			t.Fatal(err)
		}
		if item <= 2 {
			held = append(held, receive(item, 1))
		}
	}
	for _, d := range held {
		if retried, err := d.Nack(ctx, errors.New("retry")); err != nil || !retried {
			t.Fatalf("requeue: %v, %v", retried, err)
		}
		if again, err := d.Nack(ctx, nil); err != nil || again {
			t.Fatalf("duplicate nack = %v, %v", again, err)
		}
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.TrySubmitWithID(ctx, "", 20); !errors.Is(err, ErrFull) {
		t.Fatalf("retry allowed an additional offer: %v", err)
	}
	for _, item := range []int{10, 1, 2, 3} {
		attempt := 1
		if item <= 2 {
			attempt = 2
		}
		if err := receive(item, attempt).Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if timed && samples != 6 {
		t.Fatalf("got %d waits, want four submissions and two retries", samples)
	}
}

func waitForTenantQueue(t *testing.T, ctx context.Context, q *TenantPipeline[int], readers, writers int) {
	t.Helper()
	for {
		q.mu.Lock()
		ready := q.receivers.Len() == readers && q.writers.Len() == writers
		q.mu.Unlock()
		if ready {
			return
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		runtime.Gosched()
	}
}

func TestTenantHandoffRotation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := NewTenantPipeline(0, 1, func(n int) uuid.UUID { return uuid.UUID{byte(n / 10)} }, nil)
	result := make(chan error, 6)
	for i, item := range []int{11, 12, 13, 21, 22, 31} {
		go func() { result <- q.Submit(ctx, item) }()
		waitForTenantQueue(t, ctx, q, 0, i+1)
	}
	for _, want := range []int{11, 21, 31, 12, 22, 13} {
		d, err := q.Receive(ctx)
		if err != nil || d.Get() != want {
			t.Fatalf("want %d received %v, %v", want, d, err)
		}
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
}
