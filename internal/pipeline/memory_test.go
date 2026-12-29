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
	p := NewMemoryPipeline[string](2)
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
	if requeued, err := d.Nack(context.Background(), nil); err != nil || requeued {
		t.Fatalf("Nack after Ack = (%v, %v), want (false, nil)", requeued, err)
	}
}

func TestMemoryPipelineNackOnClosedPipelineReturnsErrClosed(t *testing.T) {
	p := NewMemoryPipeline[string](1)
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
			p := NewMemoryPipeline[string](tc.buffer)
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
