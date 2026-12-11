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

type outcomeReceiver[O any] interface {
	Receive(context.Context) (pipeline.Delivery[O], error)
	Closed() bool
}

type OutcomeApplyFunc[O any] func(ctx context.Context, outcomes []O) error

type OutcomeWorker[O any] struct {
	dlqPipeline    outcomeReceiver[O]
	apply          OutcomeApplyFunc[O]
	queueSize      int
	queueFlushTime int
}

func NewPushOutcomeWorker(store pushOutcomeWriter, dlqPipeline outcomeReceiver[model.SendOutcome], queueSize int, queueFlushTime int) OutcomeWorker[model.SendOutcome] {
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
	maxDrainFailuresPerPass = 4
)

type pendingOutcome[O any] struct {
	delivery pipeline.Delivery[O]
	attempts int
}

func (o *OutcomeWorker[O]) Start(ctx context.Context) {
	batch := make([]pendingOutcome[O], 0, o.queueSize)
	var retryQueue, closedBatches [][]pendingOutcome[O]

	flushBatch := func() {
		if len(batch) == 0 || o.dlqPipeline.Closed() {
			return
		}
		retries := o.processChunkQueue(ctx, [][]pendingOutcome[O]{batch}, true, maxOutcomeBisectCalls)
		if len(retries) == 0 {
			clear(batch)
			batch = batch[:0]
			return
		}
		retryQueue = trimRetryQueue(ctx, append(retryQueue, retries...), o.queueSize)
		batch = make([]pendingOutcome[O], 0, o.queueSize)
	}

	for ctx.Err() == nil {
		window, cancel := context.WithTimeout(ctx, time.Duration(o.queueFlushTime)*time.Second)
		closed := false
		for window.Err() == nil {
			delivery, err := o.dlqPipeline.Receive(window)
			if err != nil {
				if window.Err() != nil {
					break
				}
				if errors.Is(err, pipeline.ErrClosed) || errors.Is(err, context.Canceled) {
					closed = true
					break
				}
				log.Printf("Outcome receive error: %v", err)
				continue
			}
			// Keep the newest closed-queue batch for its first write at the front of the drain.
			if len(batch) == o.queueSize {
				closedBatches = append(closedBatches, batch)
				batch = make([]pendingOutcome[O], 0, o.queueSize)
			}
			batch = append(batch, pendingOutcome[O]{delivery: delivery})
			if len(batch) >= o.queueSize {
				flushBatch()
			}
		}
		cancel()
		if closed || ctx.Err() != nil {
			break
		}
		if !o.dlqPipeline.Closed() {
			retryQueue = o.processChunkQueue(ctx, retryQueue, true, maxOutcomeBisectCalls)
			flushBatch()
		}
	}

	if len(batch) > 0 {
		closedBatches = append([][]pendingOutcome[O]{batch}, closedBatches...)
	}
	pending := o.drainPending(ctx, append(closedBatches, retryQueue...))
	if len(pending) == 0 {
		return
	}
	drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	pending = o.drainPending(drainCtx, pending)
	for _, chunk := range pending {
		log.Printf("Outcome drain timed out with %d unsettled deliveries", len(chunk))
	}
}

func (o *OutcomeWorker[O]) drainPending(ctx context.Context, pending [][]pendingOutcome[O]) [][]pendingOutcome[O] {
	// Retry a failed chunk whole after the first backoff before isolating individual receipts.
	failureBudget := 1
	for delay := 100 * time.Millisecond; len(pending) > 0 && ctx.Err() == nil; delay = min(2*delay, time.Second) {
		pending = o.processChunkQueue(ctx, pending, false, failureBudget)
		failureBudget = maxDrainFailuresPerPass
		if len(pending) > 0 {
			select {
			case <-ctx.Done():
				return pending
			case <-time.After(delay):
			}
		}
	}
	return pending
}

func (o *OutcomeWorker[O]) processChunkQueue(ctx context.Context, queue [][]pendingOutcome[O], allowNack bool, budget int) [][]pendingOutcome[O] {
	var remaining [][]pendingOutcome[O]
	dropped := 0

	for len(queue) > 0 {
		if ctx.Err() != nil || budget <= 0 {
			break
		}
		chunk := queue[0]
		queue = queue[1:]
		if len(chunk) == 0 {
			continue
		}
		if err := o.processPending(ctx, chunk); err == nil {
			ackPendingOutcomes(ctx, chunk)
			if allowNack {
				budget--
			}
			continue
		} else {
			log.Printf("Error processing outcome batch (%d items): %v", len(chunk), err)
		}
		budget--
		if ctx.Err() != nil || (!allowNack && budget == 0) {
			remaining = append(remaining, chunk)
			break
		}
		if len(chunk) == 1 {
			item := chunk[0]
			item.attempts++
			if allowNack && item.attempts >= maxOutcomeFlushAttempts && nackPendingOutcome(ctx, item) {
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
	if allowNack {
		return append(remaining, queue...)
	}
	// Drain untried chunks before retrying this pass's failures.
	return append(queue, remaining...)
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

func nackPendingOutcome[O any](ctx context.Context, item pendingOutcome[O]) bool {
	nackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryNackTimeout)
	defer cancel()
	requeued, err := item.delivery.Nack(nackCtx, nil)
	if err != nil {
		if !errors.Is(err, pipeline.ErrClosed) {
			log.Printf("Outcome nack error (delivery=%s): %v", item.delivery.ID(), err)
		}
		return false
	}
	if !requeued {
		log.Printf("Outcome delivery exhausted retries (delivery=%s attempt=%d)", item.delivery.ID(), item.delivery.Attempt())
	}
	return true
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
	for excess > 0 && ctx.Err() == nil {
		if !nackPendingOutcome(ctx, queue[0][0]) {
			break
		}
		clear(queue[0][:1])
		queue[0] = queue[0][1:]
		excess--
		if len(queue[0]) == 0 {
			queue[0] = nil
			queue = queue[1:]
		}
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
