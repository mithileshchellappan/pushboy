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
	// Nack returns true when the delivery was queued for another attempt.
	Nack(ctx context.Context, cause error) (requeued bool, err error)
}

type Pipeline[T any] interface {
	Submit(ctx context.Context, item T) error
	SubmitWithID(ctx context.Context, id string, item T) error
	Receive(ctx context.Context) (Delivery[T], error)
	Close(ctx context.Context) error
}
