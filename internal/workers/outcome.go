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
	outcomeIdleFlush        = 100 * time.Millisecond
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
	var retryQueue [][]pendingOutcome[O]
	ticker := time.NewTicker(time.Duration(o.queueFlushTime) * time.Second)
	defer ticker.Stop()
	idle := time.NewTimer(outcomeIdleFlush)
	idle.Stop()
	defer idle.Stop()

	flushContext := func() (context.Context, context.CancelFunc) {
		if ctx.Err() != nil {
			return context.WithTimeout(context.Background(), 5*time.Second)
		}
		return ctx, func() {}
	}

	enqueueRetry := func(chunks [][]pendingOutcome[O]) {
		if len(chunks) == 0 {
			return
		}
		retryQueue = trimRetryQueue(ctx, append(retryQueue, chunks...), o.queueSize)
	}

	flushFresh := func() {
		if len(outcomeBatch) == 0 {
			return
		}
		flushCtx, cancel := flushContext()
		defer cancel()

		idle.Stop()
		batch := append([]pendingOutcome[O](nil), outcomeBatch...)
		clear(outcomeBatch)
		outcomeBatch = outcomeBatch[:0]
		enqueueRetry(o.processChunkQueue(flushCtx, [][]pendingOutcome[O]{batch}))
	}

	flushRetry := func() {
		if len(retryQueue) == 0 {
			return
		}
		flushCtx, cancel := flushContext()
		defer cancel()

		retryQueue = trimRetryQueue(ctx, o.processChunkQueue(flushCtx, retryQueue), o.queueSize)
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
			} else {
				idle.Reset(outcomeIdleFlush)
			}
		case <-idle.C:
			flushFresh()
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

func (o *OutcomeWorker[O]) processChunkQueue(ctx context.Context, queue [][]pendingOutcome[O]) [][]pendingOutcome[O] {
	budget := maxOutcomeBisectCalls
	var remaining [][]pendingOutcome[O]
	dropped := 0

	for len(queue) > 0 {
		chunk := queue[0]
		queue = queue[1:]
		if len(chunk) == 0 {
			continue
		}
		if ctx.Err() != nil || budget <= 0 {
			remaining = append(remaining, chunk)
			continue
		}
		budget--
		if err := o.processPending(ctx, chunk); err == nil {
			ackPendingOutcomes(ctx, chunk)
			continue
		} else {
			log.Printf("Error processing outcome batch (%d items): %v", len(chunk), err)
		}
		if len(chunk) == 1 {
			item := chunk[0]
			item.attempts++
			if item.attempts >= maxOutcomeFlushAttempts {
				nackPendingOutcome(ctx, item)
				dropped++
				continue
			}
			remaining = append(remaining, []pendingOutcome[O]{item})
			continue
		}
		mid := len(chunk) / 2
		queue = append(queue, chunk[:mid], chunk[mid:])
	}

	if dropped > 0 {
		log.Printf("Nacked %d outcomes after %d failed attempts", dropped, maxOutcomeFlushAttempts)
	}
	return remaining
}

func ackPendingOutcomes[O any](ctx context.Context, chunk []pendingOutcome[O]) {
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryAckTimeout)
	defer cancel()
	for _, item := range chunk {
		if err := item.delivery.Ack(ackCtx); err != nil {
			log.Printf("Outcome ack error (delivery=%s): %v", item.delivery.ID(), err)
		}
	}
}

func nackPendingOutcome[O any](ctx context.Context, item pendingOutcome[O]) {
	if ctx.Err() != nil {
		return
	}
	nackCtx, cancel := context.WithTimeout(ctx, deliveryNackTimeout)
	defer cancel()
	if _, err := item.delivery.Nack(nackCtx, nil); err != nil && !errors.Is(err, pipeline.ErrClosed) {
		log.Printf("Outcome nack error (delivery=%s): %v", item.delivery.ID(), err)
	}
}

func trimRetryQueue[O any](ctx context.Context, queue [][]pendingOutcome[O], maxItems int) [][]pendingOutcome[O] {
	total := 0
	for _, chunk := range queue {
		total += len(chunk)
	}
	if total <= maxItems {
		return queue
	}
	excess := total - maxItems
	log.Printf("Outcome retry buffer full; nacking %d oldest outcomes", excess)
	for excess > 0 && len(queue) > 0 {
		if len(queue[0]) <= excess {
			for _, item := range queue[0] {
				nackPendingOutcome(ctx, item)
			}
			excess -= len(queue[0])
			clear(queue[0])
			queue[0] = nil
			queue = queue[1:]
			continue
		}
		for _, item := range queue[0][:excess] {
			nackPendingOutcome(ctx, item)
		}
		clear(queue[0][:excess])
		queue[0] = queue[0][excess:]
		excess = 0
	}
	return queue
}

func (o *OutcomeWorker[O]) processPending(ctx context.Context, batch []pendingOutcome[O]) error {
	outcomes := make([]O, 0, len(batch))
	for _, item := range batch {
		outcomes = append(outcomes, item.delivery.Get())
	}
	return o.apply(ctx, outcomes)
}
