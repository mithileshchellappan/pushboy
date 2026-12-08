package pipeline

import (
	"context"
	"errors"
)

var ErrClosed = errors.New("pipeline closed")

type Delivery[T any] interface {
	ID() string
	Attempt() int
	Get() T
	Ack(ctx context.Context) error
	// Nack rejects a delivery. It returns requeued=true if the pipeline scheduled
	// another attempt, or requeued=false if the delivery was terminally settled
	// (for example dead-lettered after exhausting MaxAttempts) or rejected on error.
	Nack(ctx context.Context, cause error) (requeued bool, err error)
}

type Pipeline[T any] interface {
	Submit(ctx context.Context, item T) error
	SubmitWithID(ctx context.Context, id string, item T) error
	Receive(ctx context.Context) (Delivery[T], error)
	Close(ctx context.Context) error
}
