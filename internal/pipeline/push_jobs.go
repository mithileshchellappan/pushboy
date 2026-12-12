package pipeline

import (
	"container/list"
	"context"
	"sync"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

// PushJobs keeps waiting jobs grouped by tenant until they can start fanout.
type PushJobs struct {
	mu      sync.Mutex
	changed chan struct{}
	closed  bool
	waiting bool

	size, limit, perTenant int
	pending, active        int
	turns                  list.List
	tenants                map[uuid.UUID]*jobTenant
	retry                  memoryRetry[model.JobItem]
}

type jobTenant struct {
	active int
	jobs   list.List
}

func NewPushJobs(size, readers int, opts MemoryOptions[model.JobItem]) *PushJobs {
	perTenant := max(1, 2*readers)
	q := &PushJobs{
		size: size, limit: max(perTenant, size), perTenant: perTenant,
		changed: make(chan struct{}), tenants: make(map[uuid.UUID]*jobTenant),
	}
	q.retry = memoryRetry[model.JobItem]{options: opts, enqueue: q.enqueueRetry}
	return q
}

func (q *PushJobs) signal() {
	close(q.changed)
	q.changed = make(chan struct{})
}

func (q *PushJobs) wait(ctx context.Context) {
	changed := q.changed
	q.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-changed:
	}
	q.mu.Lock()
}

func (q *PushJobs) Submit(ctx context.Context, item model.JobItem) error {
	return q.SubmitWithID(ctx, item.ID, item)
}

func (q *PushJobs) SubmitWithID(ctx context.Context, id string, item model.JobItem) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.closed {
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Retries can occupy the pending queue while retaining their original admission budget.
		direct := q.waiting && q.active+q.pending < q.size+q.limit+1 && q.eligible(q.tenants[item.TenantID])
		if q.pending < q.size || direct {
			q.enqueue(memoryMessage[model.JobItem]{id: id, item: item, attempt: 1})
			return nil
		}
		q.wait(ctx)
	}
}

func (q *PushJobs) enqueueRetry(msg memoryMessage[model.JobItem]) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrClosed
	}
	q.release(msg.item.TenantID)
	q.enqueue(msg)
	return nil
}

func (q *PushJobs) enqueue(msg memoryMessage[model.JobItem]) {
	id := msg.item.TenantID
	t := q.tenants[id]
	if t == nil {
		t = &jobTenant{}
		q.tenants[id] = t
	}
	if t.jobs.Len() == 0 {
		q.turns.PushBack(t)
	}
	if msg.attempt > 1 {
		t.jobs.PushFront(msg)
	} else {
		t.jobs.PushBack(msg)
	}
	q.waiting = false
	q.pending++
	q.signal()
}

func (q *PushJobs) eligible(t *jobTenant) bool {
	if t == nil || t.active == 0 {
		return q.active <= q.limit
	}
	return q.active < q.limit && t.active < q.perTenant
}

func (q *PushJobs) Receive(ctx context.Context) (Delivery[model.JobItem], error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if ctx.Err() != nil || q.closed && q.pending == 0 {
			return nil, ErrClosed
		}
		for e := q.turns.Front(); e != nil; e = e.Next() {
			t := e.Value.(*jobTenant)
			if !q.eligible(t) {
				continue
			}
			msg := t.jobs.Remove(t.jobs.Front()).(memoryMessage[model.JobItem])
			if t.jobs.Len() == 0 {
				q.turns.Remove(e)
			} else {
				q.turns.MoveToBack(e)
			}
			q.pending--
			t.active++
			q.active++
			q.signal()
			return &memoryDelivery[model.JobItem]{retry: &q.retry, msg: msg}, nil
		}
		// A waiting receiver can take an eligible job directly, including at zero capacity.
		q.waiting = true
		q.signal()
		q.wait(ctx)
		q.waiting = false
	}
}

// Complete releases a terminal delivery. A retry already returned its slot on requeue.
func (q *PushJobs) Complete(id uuid.UUID) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.release(id)
	q.signal()
}

func (q *PushJobs) release(id uuid.UUID) {
	t := q.tenants[id]
	t.active--
	q.active--
	if t.active == 0 && t.jobs.Len() == 0 {
		delete(q.tenants, id)
	}
}

func (q *PushJobs) Close(context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.signal()
	return nil
}
