package workers

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

const (
	deliveryAckTimeout  = 5 * time.Second
	deliveryNackTimeout = 2 * time.Second
)

type FanoutFunc[J any, T any] func(
	ctx context.Context,
	job J,
	emit func(context.Context, T) error,
) error

type MasterWorker[J any, T any] struct {
	jobPipeline  pipeline.Pipeline[J]
	taskPipeline pipeline.Pipeline[T]
	fanout       FanoutFunc[J, T]
	onStart      func(J)
	onSettled    func(J)
}

func NewMaster[J any, T any](jobPipeline pipeline.Pipeline[J], taskPipeline pipeline.Pipeline[T], fanout FanoutFunc[J, T]) MasterWorker[J, T] {
	return MasterWorker[J, T]{
		jobPipeline:  jobPipeline,
		taskPipeline: taskPipeline,
		fanout:       fanout,
	}
}

// SetOnStart registers a callback invoked once when a delivery begins its first attempt.
func (m *MasterWorker[J, T]) SetOnStart(fn func(J)) {
	m.onStart = fn
}

// SetOnSettled registers a callback invoked once when a delivery reaches final
// settlement (acknowledged, dead-lettered, or abandoned on shutdown), not between retries.
func (m *MasterWorker[J, T]) SetOnSettled(fn func(J)) {
	m.onSettled = fn
}

func (m *MasterWorker[J, T]) Start(ctx context.Context) {
	for {
		delivery, err := m.jobPipeline.Receive(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, pipeline.ErrClosed) {
				return
			}
			log.Printf("Master receive error: %v", err)
			continue
		}

		job := delivery.Get()
		if m.onStart != nil && delivery.Attempt() == 1 {
			m.onStart(job)
		}

		emit := func(ctx context.Context, item T) error {
			return m.taskPipeline.Submit(ctx, item)
		}

		if err := m.fanout(ctx, job, emit); err != nil {
			log.Printf("Master Fanout error (delivery=%s attempt=%d): %v", delivery.ID(), delivery.Attempt(), err)
			requeued := false
			if ctx.Err() == nil && !errors.Is(err, pipeline.ErrClosed) {
				nackCtx, cancel := context.WithTimeout(ctx, deliveryNackTimeout)
				var nackErr error
				requeued, nackErr = delivery.Nack(nackCtx, err)
				if nackErr != nil && !errors.Is(nackErr, pipeline.ErrClosed) {
					log.Printf("Master nack error (delivery=%s): %v", delivery.ID(), nackErr)
				}
				cancel()
			}
			if !requeued && m.onSettled != nil {
				m.onSettled(job)
			}
			continue
		}

		ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryAckTimeout)
		if ackErr := delivery.Ack(ackCtx); ackErr != nil {
			log.Printf("Master ack error (delivery=%s): %v", delivery.ID(), ackErr)
		}
		cancel()
		if m.onSettled != nil {
			m.onSettled(job)
		}
	}
}
