package pipeline

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

type TenantPipeline[T any] struct {
	ObserveWait        func(time.Duration)
	mu                 sync.Mutex
	tenant             func(T) uuid.UUID
	policy             memoryPolicy[T]
	size, readers      int
	pending, active    int
	sequence           uint64
	closed             bool
	receivers, writers list.List
	turns              list.List
	last               *tenantTurn
	tenants            map[uuid.UUID]*tenantTurn
}

type tenantTurn struct {
	key       uuid.UUID
	messages  list.List
	lastRetry *list.Element
	active    int
}

type timedMessage[T any] struct {
	msg      memoryMessage[T]
	queuedAt time.Time
}

type queueWaiter[T any] struct {
	ctx  context.Context
	msg  memoryMessage[T]
	done chan struct{}
	err  error
}

func NewTenantPipeline[T any](size, readers int, tenant func(T) uuid.UUID, onDeadLetter func(context.Context, DeadLetter[T])) *TenantPipeline[T] {
	q := &TenantPipeline[T]{
		size: max(0, size), readers: max(1, readers), tenant: tenant,
		tenants: make(map[uuid.UUID]*tenantTurn),
	}
	q.policy = memoryPolicy[T]{onDeadLetter: onDeadLetter, retry: q.retry, release: q.release}
	return q
}

func (q *TenantPipeline[T]) Submit(ctx context.Context, item T) error {
	return q.SubmitWithID(ctx, "", item)
}

func (q *TenantPipeline[T]) SubmitWithID(ctx context.Context, id string, item T) error {
	return q.submit(ctx, id, item, true)
}

func (q *TenantPipeline[T]) TrySubmitWithID(ctx context.Context, id string, item T) error {
	return q.submit(ctx, id, item, false)
}

func (q *TenantPipeline[T]) submit(ctx context.Context, id string, item T, wait bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		q.sequence++
		id = fmt.Sprintf("mem-%d", q.sequence)
	}
	msg := memoryMessage[T]{id: id, item: item, attempt: 1}
	if q.admit(msg) {
		q.dispatch()
		return nil
	}
	if !wait {
		return ErrFull
	}
	w := &queueWaiter[T]{ctx: ctx, msg: msg, done: make(chan struct{})}
	return q.wait(&q.writers, w)
}

func (q *TenantPipeline[T]) wait(line *list.List, w *queueWaiter[T]) error {
	e := line.PushBack(w)
	q.dispatch()
	q.mu.Unlock()
	select {
	case <-w.done:
	case <-w.ctx.Done():
	}
	q.mu.Lock()
	select {
	case <-w.done:
		return w.err
	default:
		line.Remove(e)
		return w.ctx.Err()
	}
}

func (q *TenantPipeline[T]) admit(msg memoryMessage[T]) bool {
	if q.pending+q.active >= q.size+q.readers+1 {
		return false
	}
	key := q.tenant(msg.item)
	t := q.tenants[key]
	if q.size == 0 {
		if !q.canStart(t) {
			return false
		}
		for e := q.receivers.Front(); e != nil; e = q.receivers.Front() {
			r := q.receivers.Remove(e).(*queueWaiter[T])
			if r.ctx.Err() != nil {
				r.err = ErrClosed
				close(r.done)
				continue
			}
			q.enqueue(key, msg)
			r.msg = q.take()
			close(r.done)
			return true
		}
		return false
	}
	if q.pending < q.size || (q.pending == q.size && t == nil) {
		q.enqueue(key, msg)
		return true
	}
	return false
}

func (q *TenantPipeline[T]) canStart(t *tenantTurn) bool {
	return q.active < q.readers || (q.active == q.readers && (t == nil || t.active == 0))
}

func (q *TenantPipeline[T]) enqueue(key uuid.UUID, msg memoryMessage[T]) {
	var value any
	if q.ObserveWait == nil {
		value = msg
	} else {
		value = timedMessage[T]{msg: msg, queuedAt: time.Now()}
	}
	t := q.tenants[key]
	if t == nil {
		t = &tenantTurn{key: key}
		q.tenants[key] = t
	}
	if t.messages.Len() == 0 {
		q.turns.PushBack(t)
	}
	if msg.attempt == 1 {
		t.messages.PushBack(value)
	} else if t.lastRetry == nil {
		t.lastRetry = t.messages.PushFront(value)
	} else {
		t.lastRetry = t.messages.InsertAfter(value, t.lastRetry)
	}
	q.pending++
}

func (q *TenantPipeline[T]) take() memoryMessage[T] {
	if q.active > q.readers {
		return memoryMessage[T]{}
	}
	if e := q.turns.Front(); e != nil && e.Value == q.last {
		q.turns.MoveToBack(e)
	}
	for e := q.turns.Front(); e != nil; e = e.Next() {
		t := e.Value.(*tenantTurn)
		if !q.canStart(t) {
			continue
		}
		if t.messages.Front() == t.lastRetry {
			t.lastRetry = nil
		}
		value := t.messages.Remove(t.messages.Front())
		if t.messages.Len() == 0 {
			q.turns.Remove(e)
		} else {
			q.turns.MoveToBack(e)
		}
		q.last = t
		t.active++
		q.active++
		q.pending--
		if timed, ok := value.(timedMessage[T]); ok {
			q.ObserveWait(time.Since(timed.queuedAt))
			return timed.msg
		}
		return value.(memoryMessage[T])
	}
	return memoryMessage[T]{}
}

func (q *TenantPipeline[T]) Receive(ctx context.Context) (Delivery[T], error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ctx.Err() != nil || q.closed && q.pending == 0 {
		return nil, ErrClosed
	}
	if msg := q.take(); msg.attempt != 0 {
		q.dispatch()
		return &memoryDelivery[T]{policy: &q.policy, msg: msg}, nil
	}
	w := &queueWaiter[T]{ctx: ctx, done: make(chan struct{})}
	if err := q.wait(&q.receivers, w); err != nil {
		return nil, ErrClosed
	}
	return &memoryDelivery[T]{policy: &q.policy, msg: w.msg}, nil
}

func (q *TenantPipeline[T]) dispatch() {
	for {
		for e := q.receivers.Front(); e != nil; e = q.receivers.Front() {
			r := e.Value.(*queueWaiter[T])
			if r.ctx.Err() != nil || q.closed && q.pending == 0 {
				r.err = ErrClosed
			} else {
				r.msg = q.take()
				if r.msg.attempt == 0 {
					break
				}
			}
			q.receivers.Remove(e)
			close(r.done)
		}
		if q.size == 0 && q.last != nil && q.receivers.Len() > 0 {
			q.rotateWriters()
		}
		admitted := false
		for e := q.writers.Front(); e != nil; {
			next := e.Next()
			w := e.Value.(*queueWaiter[T])
			if q.closed {
				w.err = ErrClosed
			} else if w.ctx.Err() != nil {
				w.err = w.ctx.Err()
			} else if q.admit(w.msg) {
				admitted = true
			} else {
				e = next
				continue
			}
			q.writers.Remove(e)
			close(w.done)
			e = next
		}
		if !admitted || q.receivers.Len() == 0 {
			return
		}
	}
}

func (q *TenantPipeline[T]) rotateWriters() {
	e := q.writers.Front()
	for range q.writers.Len() {
		next := e.Next()
		if q.tenant(e.Value.(*queueWaiter[T]).msg.item) == q.last.key {
			q.writers.MoveToBack(e)
		}
		e = next
	}
}

func (q *TenantPipeline[T]) release(item T) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.finish(q.tenant(item))
	q.dispatch()
}

func (q *TenantPipeline[T]) retry(msg memoryMessage[T]) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	key := q.tenant(msg.item)
	q.finish(key)
	if q.closed {
		q.dispatch()
		return ErrClosed
	}
	q.enqueue(key, msg)
	q.dispatch()
	return nil
}

func (q *TenantPipeline[T]) finish(key uuid.UUID) {
	t := q.tenants[key]
	q.active--
	t.active--
	if t.active == 0 && t.messages.Len() == 0 {
		delete(q.tenants, key)
	}
}

func (q *TenantPipeline[T]) Close(context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.dispatch()
	return nil
}
