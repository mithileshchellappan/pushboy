package workers

import (
	"context"
	"errors"
	"log"

	"github.com/mithileshchellappan/pushboy/internal/pipeline"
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
}

func NewMaster[J any, T any](jobPipeline pipeline.Pipeline[J], taskPipeline pipeline.Pipeline[T], fanout FanoutFunc[J, T]) MasterWorker[J, T] {
	return MasterWorker[J, T]{
		jobPipeline:  jobPipeline,
		taskPipeline: taskPipeline,
		fanout:       fanout,
	}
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

		emit := func(ctx context.Context, item T) error {
			return m.taskPipeline.Submit(ctx, item)
		}

		if err := m.fanout(ctx, job, emit); err != nil {
			log.Printf("Master Fanout error: %v", err)
		}
		continue
	}
}
