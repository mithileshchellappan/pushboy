package pipeline

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

const (
	defaultMemoryMaxAttempts = 3
)

type DeadLetter[T any] struct {
	ID       string
	Item     T
	Attempts int
}

type MemoryOptions[T any] struct {
	MaxAttempts  int
	OnDeadLetter func(ctx context.Context, dl DeadLetter[T])
}

type memoryMessage[T any] struct {
	id      string
	item    T
	attempt int
}

type MemoryPipeline[T any] struct {
	channel      chan memoryMessage[T]
	done         chan struct{}
	once         sync.Once
	seq          atomic.Uint64
	maxAttempts  int
	onDeadLetter func(ctx context.Context, dl DeadLetter[T])
}

func NewMemoryPipeline[T any](bufferSize int) *MemoryPipeline[T] {
	return NewMemoryPipelineWithOptions(bufferSize, MemoryOptions[T]{})
}

func NewMemoryPipelineWithOptions[T any](bufferSize int, opts MemoryOptions[T]) *MemoryPipeline[T] {
	if bufferSize < 0 {
		bufferSize = 0
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = defaultMemoryMaxAttempts
	}
	return &MemoryPipeline[T]{
		channel:      make(chan memoryMessage[T], bufferSize),
		done:         make(chan struct{}),
		maxAttempts:  maxAttempts,
		onDeadLetter: opts.OnDeadLetter,
	}
}

func (p *MemoryPipeline[T]) Submit(ctx context.Context, item T) error {
	return p.SubmitWithID(ctx, "", item)
}

func (p *MemoryPipeline[T]) SubmitWithID(ctx context.Context, id string, item T) error {
	if id == "" {
		id = fmt.Sprintf("mem-%d", p.seq.Add(1))
	}
	return p.enqueue(ctx, memoryMessage[T]{id: id, item: item, attempt: 1})
}

func (p *MemoryPipeline[T]) enqueue(ctx context.Context, msg memoryMessage[T]) error {
	select {
	case <-p.done:
		return ErrClosed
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

func (p *MemoryPipeline[T]) Receive(ctx context.Context) (Delivery[T], error) {
	select {
	case <-ctx.Done():
		return nil, ErrClosed
	case <-p.done:
		// Closed pipelines still drain buffered items so graceful shutdown
		// does not drop queued work; ErrClosed only once the buffer is empty.
		select {
		case msg := <-p.channel:
			return &memoryDelivery[T]{pipeline: p, msg: msg}, nil
		default:
			return nil, ErrClosed
		}
	case msg, ok := <-p.channel:
		if !ok {
			return nil, ErrClosed
		}
		return &memoryDelivery[T]{pipeline: p, msg: msg}, nil
	}
}

func (p *MemoryPipeline[T]) Close(ctx context.Context) error {
	p.once.Do(func() {
		close(p.done)
	})

	return nil
}

func (p *MemoryPipeline[T]) recordDeadLetter(ctx context.Context, dl DeadLetter[T]) {
	if p.onDeadLetter != nil {
		p.onDeadLetter(ctx, dl)
	}
}

type memoryDelivery[T any] struct {
	pipeline *MemoryPipeline[T]
	msg      memoryMessage[T]
	settled  atomic.Bool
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
	md.settled.Store(true)
	return nil
}

func (md *memoryDelivery[T]) Nack(ctx context.Context) error {
	if !md.settled.CompareAndSwap(false, true) {
		return nil
	}
	if md.msg.attempt >= md.pipeline.maxAttempts {
		md.pipeline.recordDeadLetter(ctx, DeadLetter[T]{
			ID:       md.msg.id,
			Item:     md.msg.item,
			Attempts: md.msg.attempt,
		})
		return nil
	}
	next := memoryMessage[T]{
		id:      md.msg.id,
		item:    md.msg.item,
		attempt: md.msg.attempt + 1,
	}
	if err := md.pipeline.enqueue(ctx, next); err != nil {
		md.settled.Store(false)
		return err
	}
	return nil
}
