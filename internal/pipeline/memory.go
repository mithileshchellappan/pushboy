package pipeline

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const memoryMaxAttempts = 3

type DeadLetter[T any] struct {
	ID       string
	Item     T
	Attempts int
	Cause    error
}

type memoryMessage[T any] struct {
	queuedAt time.Time
	id       string
	item     T
	attempt  int
}

type MemoryPipeline[T any] struct {
	channel       chan memoryMessage[T]
	requeueNotify chan struct{}
	done          chan struct{}
	once          sync.Once
	seq           atomic.Uint64
	policy        memoryPolicy[T]

	mu      sync.Mutex
	closed  bool
	requeue []memoryMessage[T]
}

func NewMemoryPipeline[T any](bufferSize int) *MemoryPipeline[T] {
	if bufferSize < 0 {
		bufferSize = 0
	}
	p := &MemoryPipeline[T]{
		channel:       make(chan memoryMessage[T], bufferSize),
		requeueNotify: make(chan struct{}, 1),
		done:          make(chan struct{}),
	}
	p.policy = memoryPolicy[T]{retry: p.enqueueRetry}
	return p
}

func (p *MemoryPipeline[T]) Submit(ctx context.Context, item T) error {
	return p.SubmitWithID(ctx, "", item)
}

func (p *MemoryPipeline[T]) SubmitWithID(ctx context.Context, id string, item T) error {
	if id == "" {
		id = fmt.Sprintf("mem-%d", p.seq.Add(1))
	}
	msg := memoryMessage[T]{id: id, item: item, attempt: 1}
	select {
	case <-p.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	select {
	case p.channel <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.done:
		return ErrClosed
	}
}

func (p *MemoryPipeline[T]) enqueueRetry(msg memoryMessage[T]) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrClosed
	}
	p.requeue = append(p.requeue, msg)
	p.mu.Unlock()

	select {
	case p.requeueNotify <- struct{}{}:
	default:
	}
	return nil
}

func (p *MemoryPipeline[T]) popRequeue() (memoryMessage[T], bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.requeue) == 0 {
		return memoryMessage[T]{}, false
	}
	msg := p.requeue[0]
	var zero memoryMessage[T]
	p.requeue[0] = zero
	p.requeue = p.requeue[1:]
	if len(p.requeue) == 0 {
		p.requeue = nil
	}
	return msg, true
}

func (p *MemoryPipeline[T]) Receive(ctx context.Context) (Delivery[T], error) {
	for {
		if ctx.Err() != nil {
			return nil, ErrClosed
		}
		if msg, ok := p.popRequeue(); ok {
			return &memoryDelivery[T]{policy: &p.policy, msg: msg}, nil
		}

		select {
		case <-ctx.Done():
			return nil, ErrClosed
		case <-p.requeueNotify:
			continue
		case <-p.done:
			if msg, ok := p.popRequeue(); ok {
				return &memoryDelivery[T]{policy: &p.policy, msg: msg}, nil
			}
			select {
			case msg := <-p.channel:
				return &memoryDelivery[T]{policy: &p.policy, msg: msg}, nil
			default:
				return nil, ErrClosed
			}
		case msg, ok := <-p.channel:
			if !ok {
				return nil, ErrClosed
			}
			return &memoryDelivery[T]{policy: &p.policy, msg: msg}, nil
		}
	}
}

func (p *MemoryPipeline[T]) Close(ctx context.Context) error {
	p.once.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		close(p.done)
	})

	return nil
}

type memoryPolicy[T any] struct {
	onDeadLetter func(context.Context, DeadLetter[T])
	retry        func(memoryMessage[T]) error
	release      func(T)
}

type memoryDelivery[T any] struct {
	policy  *memoryPolicy[T]
	msg     memoryMessage[T]
	settled atomic.Bool
}

func (md *memoryDelivery[T]) ID() string {
	return md.msg.id
}

func (md *memoryDelivery[T]) Attempt() int {
	return md.msg.attempt
}

func (md *memoryDelivery[T]) Get() T {
	return md.msg.item
}

func (md *memoryDelivery[T]) Ack(ctx context.Context) error {
	md.ReleaseLocal()
	return nil
}

func (md *memoryDelivery[T]) ReleaseLocal() {
	if md.settled.CompareAndSwap(false, true) && md.policy.release != nil {
		md.policy.release(md.msg.item)
	}
}

func (md *memoryDelivery[T]) Nack(ctx context.Context, cause error) (bool, error) {
	if !md.settled.CompareAndSwap(false, true) {
		return false, nil
	}
	if md.msg.attempt >= memoryMaxAttempts {
		if md.policy.release != nil {
			defer md.policy.release(md.msg.item)
		}
		if md.policy.onDeadLetter == nil {
			return false, nil
		}
		md.policy.onDeadLetter(ctx, DeadLetter[T]{
			ID:       md.msg.id,
			Item:     md.msg.item,
			Attempts: md.msg.attempt,
			Cause:    cause,
		})
		return false, nil
	}
	next := memoryMessage[T]{
		id:      md.msg.id,
		item:    md.msg.item,
		attempt: md.msg.attempt + 1,
	}
	if err := md.policy.retry(next); err != nil {
		return false, err
	}
	return true, nil
}
