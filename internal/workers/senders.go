package workers

import (
	"context"
	"errors"
	"log"

	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

type DispatchFunc[T any] func(
	ctx context.Context,
	task T,
) error

type SenderWorker[T any] struct {
	taskPipeline pipeline.Pipeline[T]
	dispatch     DispatchFunc[T]
	onSettled    func(T)
}

func NewSender[T any](taskPipeline pipeline.Pipeline[T], dispatchFunc DispatchFunc[T]) SenderWorker[T] {
	return SenderWorker[T]{
		taskPipeline: taskPipeline,
		dispatch:     dispatchFunc,
	}
}

// SetOnSettled registers a callback invoked once when a delivery reaches final
// settlement (acknowledged, dead-lettered, or abandoned on shutdown), not between retries.
func (s *SenderWorker[T]) SetOnSettled(fn func(T)) {
	s.onSettled = fn
}

func (s *SenderWorker[T]) Start(ctx context.Context) {
	for {
		delivery, err := s.taskPipeline.Receive(ctx)

		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, pipeline.ErrClosed) {
				return
			}

			log.Printf("Sender receiver error: %v", err)
			continue
		}

		task := delivery.Get()

		if err := s.dispatch(ctx, task); err != nil {
			log.Printf("Sender dispatch error (delivery=%s attempt=%d): %v", delivery.ID(), delivery.Attempt(), err)
			requeued := false
			if ctx.Err() == nil && !errors.Is(err, pipeline.ErrClosed) {
				nackCtx, cancel := context.WithTimeout(ctx, deliveryNackTimeout)
				var nackErr error
				requeued, nackErr = delivery.Nack(nackCtx, err)
				if nackErr != nil && !errors.Is(nackErr, pipeline.ErrClosed) {
					log.Printf("Sender nack error (delivery=%s): %v", delivery.ID(), nackErr)
				}
				cancel()
			}
			if !requeued && s.onSettled != nil {
				s.onSettled(task)
			}
			continue
		}

		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryAckTimeout)
		if ackErr := delivery.Ack(ackCtx); ackErr != nil {
			log.Printf("Sender ack error (delivery=%s): %v", delivery.ID(), ackErr)
		}
		cancel()
		if s.onSettled != nil {
			s.onSettled(task)
		}
	}
}
