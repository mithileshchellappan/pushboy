package pipeline

import (
	"context"
	"errors"
)

var ErrClosed = errors.New("pipeline closed")

type Delivery[T any] interface {
	Get() T
}

type Pipeline[T any] interface {
	Submit(ctx context.Context, item T) error
	Receive(ctx context.Context) (Delivery[T], error)
	Close(ctx context.Context) error
}
