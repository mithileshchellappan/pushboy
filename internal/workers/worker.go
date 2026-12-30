package workers

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

const (
	deliveryAckTimeout  = 5 * time.Second
	deliveryNackTimeout = 2 * time.Second
)

type Worker[T any] struct {
	role      string
	queue     pipeline.Pipeline[T]
	process   func(context.Context, T) error
	onStart   func(T)
	onSettled func(T)
}

func NewMaster[J, T any](
	jobs pipeline.Pipeline[J],
	tasks pipeline.Pipeline[T],
	fanout func(context.Context, J, func(context.Context, T) error) error,
) Worker[J] {
	return Worker[J]{
		role:  "Master",
		queue: jobs,
		process: func(ctx context.Context, job J) error {
			return fanout(ctx, job, tasks.Submit)
		},
	}
}

func NewSender[T any](tasks pipeline.Pipeline[T], dispatch func(context.Context, T) error) Worker[T] {
	return Worker[T]{role: "Sender", queue: tasks, process: dispatch}
}

func (w *Worker[T]) SetOnStart(fn func(T)) {
	w.onStart = fn
}

func (w *Worker[T]) SetOnSettled(fn func(T)) {
	w.onSettled = fn
}

func (w *Worker[T]) Start(ctx context.Context) {
	w.receive(ctx, w.handle)
}

func (w *Worker[T]) StartShared(ctx context.Context, limit int) {
	var active sync.WaitGroup
	slots := make(chan struct{}, max(1, limit))
	w.receive(ctx, func(ctx context.Context, delivery pipeline.Delivery[T]) {
		slots <- struct{}{}
		active.Add(1)
		go func() {
			defer active.Done()
			defer func() { <-slots }()
			w.handle(ctx, delivery)
		}()
	})
	active.Wait()
}

func (w *Worker[T]) receive(ctx context.Context, handle func(context.Context, pipeline.Delivery[T])) {
	for {
		delivery, err := w.queue.Receive(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, pipeline.ErrClosed) {
				return
			}
			log.Printf("%s receive error: %v", w.role, err)
			continue
		}

		handle(ctx, delivery)
	}
}

func (w *Worker[T]) handle(ctx context.Context, delivery pipeline.Delivery[T]) {
	item := delivery.Get()
	if w.onStart != nil && delivery.Attempt() == 1 {
		w.onStart(item)
	}
	err := w.process(ctx, item)
	if w.settle(ctx, delivery, err) && w.onSettled != nil {
		w.onSettled(item)
	}
}

func (w *Worker[T]) settle(ctx context.Context, delivery pipeline.Delivery[T], cause error) bool {
	if cause == nil {
		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryAckTimeout)
		defer cancel()
		if err := delivery.Ack(ackCtx); err != nil {
			log.Printf("%s ack error (delivery=%s): %v", w.role, delivery.ID(), err)
		}
		return true
	}

	log.Printf("%s error (delivery=%s attempt=%d): %v", w.role, delivery.ID(), delivery.Attempt(), cause)
	if ctx.Err() != nil || errors.Is(cause, pipeline.ErrClosed) {
		if local, ok := delivery.(interface{ ReleaseLocal() }); ok {
			local.ReleaseLocal()
		}
		return true
	}
	nackCtx, cancel := context.WithTimeout(ctx, deliveryNackTimeout)
	defer cancel()
	requeued, err := delivery.Nack(nackCtx, cause)
	if err != nil && !errors.Is(err, pipeline.ErrClosed) {
		log.Printf("%s nack error (delivery=%s): %v", w.role, delivery.ID(), err)
	}
	return !requeued
}
