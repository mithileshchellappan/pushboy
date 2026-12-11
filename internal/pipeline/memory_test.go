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
	if requeued, err := d.Nack(context.Background(), nil); err != nil || requeued {
		t.Fatalf("Nack after Ack = (%v, %v), want (false, nil)", requeued, err)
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
		if wantAttempt == 3 {
			if err := p.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		requeued, err := d.Nack(context.Background(), nil)
		if err != nil {
			t.Fatalf("Nack attempt %d error = %v", wantAttempt, err)
		}
		wantRequeued := wantAttempt < 3
		if requeued != wantRequeued {
			t.Fatalf("Nack attempt %d requeued = %v, want %v", wantAttempt, requeued, wantRequeued)
		}
		// Repeated Nack on same delivery must be idempotent.
		if requeued2, err := d.Nack(context.Background(), nil); err != nil || requeued2 {
			t.Fatalf("second Nack attempt %d = (%v, %v), want (false, nil)", wantAttempt, requeued2, err)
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
	if requeued, err := d.Nack(context.Background(), nil); !errors.Is(err, ErrClosed) || requeued {
		t.Fatalf("Nack after Close = (%v, %v), want (false, ErrClosed)", requeued, err)
	}
}

func TestMemoryPipelineSingleConsumerNackWithFullAndZeroBuffer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		buffer int
	}{
		{name: "full buffer", buffer: 1},
		{name: "zero capacity", buffer: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewMemoryPipelineWithOptions[string](tc.buffer, MemoryOptions[string]{MaxAttempts: 2})
			if tc.buffer == 1 {
				if err := p.SubmitWithID(context.Background(), "first", "a"); err != nil {
					t.Fatalf("Submit first: %v", err)
				}
			} else {
				go func() {
					_ = p.SubmitWithID(context.Background(), "first", "a")
				}()
			}

			d1, err := p.Receive(context.Background())
			if err != nil {
				t.Fatalf("Receive first: %v", err)
			}
			// Refill the buffer completely before nacking.
			if tc.buffer == 1 {
				if err := p.SubmitWithID(context.Background(), "second", "b"); err != nil {
					t.Fatalf("Submit second: %v", err)
				}
			}

			requeued, err := d1.Nack(context.Background(), nil)
			if err != nil || !requeued {
				t.Fatalf("Nack on %s = (%v, %v), want (true, nil)", tc.name, requeued, err)
			}

			d2, err := p.Receive(context.Background())
			if err != nil {
				t.Fatalf("Receive retry: %v", err)
			}
			if d2.ID() != "first" || d2.Attempt() != 2 || d2.Get() != "a" {
				t.Fatalf("retry delivery = (%q, %d, %q), want (first, 2, a)", d2.ID(), d2.Attempt(), d2.Get())
			}
			if err := d2.Ack(context.Background()); err != nil {
				t.Fatalf("Ack retry: %v", err)
			}

			if tc.buffer == 1 {
				d3, err := p.Receive(context.Background())
				if err != nil {
					t.Fatalf("Receive second: %v", err)
				}
				if d3.ID() != "second" || d3.Get() != "b" {
					t.Fatalf("second delivery = (%q, %q), want (second, b)", d3.ID(), d3.Get())
				}
			}
		})
	}
}
