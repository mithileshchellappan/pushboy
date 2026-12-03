package main

import (
	"context"
	"log"
	"sync"
	"time"
)

type pipelineCloser interface {
	Close(ctx context.Context) error
}

// drainStage is one hop of a worker chain: a pipeline feeding a pool of
// workers. Closing the pipeline tells the workers to finish; waiting on the
// WaitGroup confirms they have.
type drainStage struct {
	name    string
	pipe    pipelineCloser
	workers *sync.WaitGroup
}

const forcedShutdownJoinTimeout = 5 * time.Second

func newShutdownPhaseContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), timeout)
}

// shutdownWorkers stops upstream producers, drains pipelines upstream-first,
// and closes the store under a single bounded timeout. If the timeout expires,
// cancelWorkers unblocks any in-flight producer or worker and waits briefly so
// detached failure writes can complete before process exit.
func shutdownWorkers(
	timeout time.Duration,
	cancelWorkers func(),
	stopProducers func(),
	stages []drainStage,
	closeStore func() error,
) bool {
	shutdownCtx, cancel := newShutdownPhaseContext(timeout)
	defer cancel()
	gracefulDone := make(chan struct{})

	go func() {
		if stopProducers != nil {
			stopProducers()
		}
		drainChain(shutdownCtx, stages)
		if closeStore != nil {
			if err := closeStore(); err != nil {
				log.Printf("Error closing database: %v", err)
			}
		}
		close(gracefulDone)
	}()

	select {
	case <-gracefulDone:
		return true
	case <-shutdownCtx.Done():
		log.Printf("Timed out waiting for worker shutdown: %v", shutdownCtx.Err())
		if cancelWorkers != nil {
			cancelWorkers()
		}
		select {
		case <-gracefulDone:
		case <-time.After(forcedShutdownJoinTimeout):
		}
		return false
	}
}

// drainChain shuts a worker chain down upstream-first: each stage's pipeline
// is closed only after every producer feeding it has exited, so no worker
// ever submits into a closed pipeline.
func drainChain(ctx context.Context, stages []drainStage) {
	for _, stage := range stages {
		if err := stage.pipe.Close(ctx); err != nil {
			log.Printf("%s shutdown error: %v", stage.name, err)
		}
		stage.workers.Wait()
	}
}
