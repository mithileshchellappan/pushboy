package workers

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

type pushOutcomeWriter interface {
	ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error
}

type OutcomeApplyFunc[O any] func(ctx context.Context, outcomes []O) error

type OutcomeWorker[O any] struct {
	dlqPipeline    pipeline.Pipeline[O]
	apply          OutcomeApplyFunc[O]
	queueSize      int
	queueFlushTime int
}

func NewPushOutcomeWorker(store pushOutcomeWriter, dlqPipeline pipeline.Pipeline[model.SendOutcome], queueSize int, queueFlushTime int) OutcomeWorker[model.SendOutcome] {
	queueSize, queueFlushTime = normalizeOutcomeSettings(queueSize, queueFlushTime)
	return OutcomeWorker[model.SendOutcome]{
		dlqPipeline:    dlqPipeline,
		queueSize:      queueSize,
		queueFlushTime: queueFlushTime,
		apply: func(ctx context.Context, outcomes []model.SendOutcome) error {
			receipts := make([]model.DeliveryReceipt, 0, len(outcomes))
			for _, outcome := range outcomes {
				receipts = append(receipts, outcome.Receipt)
			}
			return store.ApplyPushOutcomeBatch(ctx, receipts)
		},
	}
}

func normalizeOutcomeSettings(queueSize int, queueFlushTime int) (int, int) {
	if queueSize < 1 {
		queueSize = 1
	}
	if queueFlushTime < 1 {
		queueFlushTime = 1
	}
	return queueSize, queueFlushTime
}

const (
	maxOutcomeFlushAttempts = 3
	maxOutcomeBisectCalls   = 32
)

type pendingOutcome[O any] struct {
	delivery pipeline.Delivery[O]
	attempts int
}

func (o *OutcomeWorker[O]) Start(ctx context.Context) {
	deliveryCh := make(chan pipeline.Delivery[O])

	go func() {
		defer close(deliveryCh)
		for {
			d, err := o.dlqPipeline.Receive(ctx)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, pipeline.ErrClosed) {
					return
				}
				log.Printf("Outcome receive error: %v", err)
				continue
			}
			select {
			case deliveryCh <- d:
			case <-ctx.Done():
				return
			}
		}
	}()

	outcomeBatch := make([]pendingOutcome[O], 0, o.queueSize)
	retryBatch := make([]pendingOutcome[O], 0, o.queueSize)
	ticker := time.NewTicker(time.Duration(o.queueFlushTime) * time.Second)
	defer ticker.Stop()

	flushContext := func() (context.Context, context.CancelFunc) {
		if ctx.Err() != nil {
			return context.WithTimeout(context.Background(), 5*time.Second)
		}
		return ctx, func() {}
	}

	enqueueRetry := func(failed []pendingOutcome[O]) {
		if len(failed) == 0 {
			return
		}
		retryBatch = append(retryBatch, failed...)
		if len(retryBatch) > o.queueSize {
			excess := len(retryBatch) - o.queueSize
			log.Printf("Outcome retry buffer full; dropping %d oldest outcomes", excess)
			copy(retryBatch, retryBatch[excess:])
			clear(retryBatch[o.queueSize:])
			retryBatch = retryBatch[:o.queueSize]
		}
	}

	flushFresh := func() {
		if len(outcomeBatch) == 0 {
			return
		}
		flushCtx, cancel := flushContext()
		defer cancel()

		failed := o.flushBatch(flushCtx, outcomeBatch)
		clear(outcomeBatch)
		outcomeBatch = outcomeBatch[:0]
		enqueueRetry(failed)
	}

	flushRetry := func() {
		if len(retryBatch) == 0 {
			return
		}
		flushCtx, cancel := flushContext()
		defer cancel()

		failed := o.flushBatch(flushCtx, retryBatch)
		clear(retryBatch)
		retryBatch = append(retryBatch[:0], failed...)
	}

	for {
		select {
		case delivery, ok := <-deliveryCh:
			if !ok {
				flushRetry()
				flushFresh()
				return
			}
			outcomeBatch = append(outcomeBatch, pendingOutcome[O]{delivery: delivery})
			if len(outcomeBatch) >= o.queueSize {
				flushFresh()
			}
		case <-ticker.C:
			flushRetry()
			flushFresh()
		case <-ctx.Done():
			flushRetry()
			flushFresh()
			return
		}
	}
}

func (o *OutcomeWorker[O]) flushBatch(ctx context.Context, batch []pendingOutcome[O]) []pendingOutcome[O] {
	if len(batch) == 0 {
		return nil
	}
	if err := o.processPending(ctx, batch); err == nil {
		return nil
	} else {
		log.Printf("Error processing outcome batch (%d items): %v", len(batch), err)
	}

	budget := maxOutcomeBisectCalls
	failed := o.isolateFailed(ctx, batch, &budget)
	retry := make([]pendingOutcome[O], 0, len(failed))
	dropped := 0
	for _, item := range failed {
		item.attempts++
		if item.attempts >= maxOutcomeFlushAttempts {
			dropped++
			continue
		}
		retry = append(retry, item)
	}
	if dropped > 0 {
		log.Printf("Dropping %d outcomes after %d failed attempts", dropped, maxOutcomeFlushAttempts)
	}
	return retry
}

func (o *OutcomeWorker[O]) isolateFailed(ctx context.Context, batch []pendingOutcome[O], budget *int) []pendingOutcome[O] {
	queue := [][]pendingOutcome[O]{batch}
	var failed []pendingOutcome[O]
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if len(current) <= 1 || ctx.Err() != nil || *budget <= 0 {
			failed = append(failed, current...)
			continue
		}
		mid := len(current) / 2
		for _, half := range [][]pendingOutcome[O]{current[:mid], current[mid:]} {
			if ctx.Err() != nil || *budget <= 0 {
				failed = append(failed, half...)
				continue
			}
			*budget--
			if err := o.processPending(ctx, half); err != nil {
				queue = append(queue, half)
			}
		}
	}
	return failed
}

func (o *OutcomeWorker[O]) processPending(ctx context.Context, batch []pendingOutcome[O]) error {
	outcomes := make([]O, 0, len(batch))
	for _, item := range batch {
		outcomes = append(outcomes, item.delivery.Get())
	}
	return o.apply(ctx, outcomes)
}
