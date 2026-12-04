package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestMemoryPipelineSubmitReceive(t *testing.T) {
	p := NewMemoryPipeline[string](1)

	if err := p.Submit(context.Background(), "item"); err != nil {
		t.Fatalf("Submit error = %v", err)
	}
	delivery, err := p.Receive(context.Background())
	if err != nil {
		t.Fatalf("Receive error = %v", err)
	}
	if got := delivery.Get(); got != "item" {
		t.Fatalf("delivery.Get() = %q, want item", got)
	}
}

func TestMemoryPipelineNegativeBufferRoundTrip(t *testing.T) {
	p := NewMemoryPipeline[string](-10)

	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Submit(context.Background(), "item")
	}()

	delivery, err := p.Receive(context.Background())
	if err != nil {
		t.Fatalf("Receive error = %v", err)
	}
	if got := delivery.Get(); got != "item" {
		t.Fatalf("delivery.Get() = %q, want item", got)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Submit error = %v", err)
	}
}

func TestMemoryPipelineCloseIsIdempotent(t *testing.T) {
	p := NewMemoryPipeline[int](1)

	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("first Close error = %v", err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("second Close error = %v", err)
	}
}

func TestMemoryPipelineSubmitAfterClose(t *testing.T) {
	p := NewMemoryPipeline[int](1)
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	if err := p.Submit(context.Background(), 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("Submit after Close error = %v, want ErrClosed", err)
	}
}

func TestMemoryPipelineBlockedReceiveUnblocksOnClose(t *testing.T) {
	p := NewMemoryPipeline[int](0)
	errCh := make(chan error, 1)

	go func() {
		_, err := p.Receive(context.Background())
		errCh <- err
	}()

	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	if err := waitErr(t, errCh); !errors.Is(err, ErrClosed) {
		t.Fatalf("Receive error = %v, want ErrClosed", err)
	}
}

func TestMemoryPipelineBlockedSubmitUnblocksOnClose(t *testing.T) {
	p := NewMemoryPipeline[int](0)
	started := make(chan struct{})
	errCh := make(chan error, 1)

	go func() {
		close(started)
		errCh <- p.Submit(context.Background(), 1)
	}()

	<-started
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	if err := waitErr(t, errCh); !errors.Is(err, ErrClosed) {
		t.Fatalf("Submit error = %v, want ErrClosed", err)
	}
}

func TestMemoryPipelineBlockedSubmitUnblocksOnContextCancel(t *testing.T) {
	p := NewMemoryPipeline[int](0)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	errCh := make(chan error, 1)

	go func() {
		close(started)
		errCh <- p.Submit(ctx, 1)
	}()

	<-started
	cancel()

	if err := waitErr(t, errCh); !errors.Is(err, context.Canceled) {
		t.Fatalf("Submit error = %v, want context.Canceled", err)
	}
}

func waitErr(t *testing.T, errCh <-chan error) error {
	t.Helper()

	select {
	case err := <-errCh:
		return err
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for pipeline operation")
		return nil
	}
}

func TestMemoryPipelineReceiveDrainsBufferAfterClose(t *testing.T) {
	p := NewMemoryPipeline[int](3)

	for i := 1; i <= 3; i++ {
		if err := p.Submit(context.Background(), i); err != nil {
			t.Fatalf("Submit(%d) error = %v", i, err)
		}
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close error = %v", err)
	}

	for i := 1; i <= 3; i++ {
		delivery, err := p.Receive(context.Background())
		if err != nil {
			t.Fatalf("Receive after close (item %d) error = %v, buffered items must drain", i, err)
		}
		if got := delivery.Get(); got != i {
			t.Fatalf("delivery.Get() = %d, want %d", got, i)
		}
	}

	if _, err := p.Receive(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Receive on drained closed pipeline error = %v, want ErrClosed", err)
	}
}

func TestMemoryPipelineSubmitWithIDAndAckIsIdempotent(t *testing.T) {
	var deadLetters []DeadLetter[string]
	p := NewMemoryPipelineWithOptions(2, MemoryOptions[string]{
		MaxAttempts: 1,
		OnDeadLetter: func(_ context.Context, dl DeadLetter[string]) {
			deadLetters = append(deadLetters, dl)
		},
	})
	if err := p.SubmitWithID(context.Background(), "handoff-42", "payload"); err != nil {
		t.Fatalf("SubmitWithID error = %v", err)
	}

	d, err := p.Receive(context.Background())
	if err != nil {
		t.Fatalf("Receive error = %v", err)
	}
	if d.ID() != "handoff-42" || d.Attempt() != 1 || d.Get() != "payload" {
		t.Fatalf("got (%q, %d, %q), want (handoff-42, 1, payload)", d.ID(), d.Attempt(), d.Get())
	}
	if err := d.Ack(context.Background()); err != nil {
		t.Fatalf("Ack error = %v", err)
	}
	// Nack after Ack must be a no-op.
	if err := d.Nack(context.Background()); err != nil {
		t.Fatalf("Nack after Ack error = %v", err)
	}
	if len(deadLetters) != 0 {
		t.Fatalf("deadLetters = %v, want empty", deadLetters)
	}
}

func TestMemoryPipelineNackRetriesAndDeadLetters(t *testing.T) {
	var hookCalled []DeadLetter[string]
	p := NewMemoryPipelineWithOptions(2, MemoryOptions[string]{
		MaxAttempts: 3,
		OnDeadLetter: func(_ context.Context, dl DeadLetter[string]) {
			hookCalled = append(hookCalled, dl)
		},
	})

	if err := p.SubmitWithID(context.Background(), "msg-1", "job-1"); err != nil {
		t.Fatalf("SubmitWithID error = %v", err)
	}

	for wantAttempt := 1; wantAttempt <= 3; wantAttempt++ {
		d, err := p.Receive(context.Background())
		if err != nil {
			t.Fatalf("Receive attempt %d error = %v", wantAttempt, err)
		}
		if d.ID() != "msg-1" || d.Attempt() != wantAttempt {
			t.Fatalf("got (%q, %d), want (msg-1, %d)", d.ID(), d.Attempt(), wantAttempt)
		}
		if err := d.Nack(context.Background()); err != nil {
			t.Fatalf("Nack attempt %d error = %v", wantAttempt, err)
		}
		// Repeated Nack on same delivery must be idempotent.
		if err := d.Nack(context.Background()); err != nil {
			t.Fatalf("second Nack attempt %d error = %v", wantAttempt, err)
		}
	}

	if len(hookCalled) != 1 || hookCalled[0].ID != "msg-1" || hookCalled[0].Item != "job-1" || hookCalled[0].Attempts != 3 {
		t.Fatalf("OnDeadLetter = %+v, want [{ID:msg-1 Item:job-1 Attempts:3}]", hookCalled)
	}
}

func TestMemoryPipelineNackOnClosedPipelineReturnsErrClosed(t *testing.T) {
	p := NewMemoryPipelineWithOptions[string](1, MemoryOptions[string]{MaxAttempts: 2})
	if err := p.Submit(context.Background(), "item"); err != nil {
		t.Fatalf("Submit error = %v", err)
	}
	d, err := p.Receive(context.Background())
	if err != nil {
		t.Fatalf("Receive error = %v", err)
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatalf("Close error = %v", err)
	}
	if err := d.Nack(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Nack after Close error = %v, want ErrClosed", err)
	}
}
