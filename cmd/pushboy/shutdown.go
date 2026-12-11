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

type drainStage struct {
	name    string
	pipe    pipelineCloser
	workers *sync.WaitGroup
}

const forcedShutdownJoinTimeout = 5 * time.Second

func newShutdownPhaseContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), timeout)
}

func shutdownWorkers(
	timeout time.Duration,
	cancelWorkers func(),
	stopProducers func(),
	lanes [][]drainStage,
	closeStore func() error,
) bool {
	shutdownCtx, cancel := newShutdownPhaseContext(timeout)
	defer cancel()
	gracefulDone := make(chan struct{})

	go func() {
		if stopProducers != nil {
			stopProducers()
		}
		var drains sync.WaitGroup
		for _, stages := range lanes {
			drains.Add(1)
			go func() {
				defer drains.Done()
				drainChain(shutdownCtx, stages)
			}()
		}
		drains.Wait()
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

// Drain upstream workers before closing the next pipeline.
func drainChain(ctx context.Context, stages []drainStage) {
	for _, stage := range stages {
		if err := stage.pipe.Close(ctx); err != nil {
			log.Printf("%s shutdown error: %v", stage.name, err)
		}
		stage.workers.Wait()
	}
}
