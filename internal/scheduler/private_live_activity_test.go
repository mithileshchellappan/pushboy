package scheduler

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

type pendingPrivateLATestStore []model.LAJobItem

func (s pendingPrivateLATestStore) GetPendingPrivateLADispatches(_ context.Context, limit int, excluded ...string) ([]model.LAJobItem, error) {
	var batch []model.LAJobItem
	for _, job := range s {
		if !slices.Contains(excluded, job.DispatchID) {
			batch = append(batch, job)
			if len(batch) == limit {
				break
			}
		}
	}
	return batch, nil
}

func (pendingPrivateLATestStore) ExpirePrivateLAClaims(context.Context, int) error { return nil }

func TestPrivateLASchedulerReservesThroughSenderCompletion(t *testing.T) {
	store := make(pendingPrivateLATestStore, 129)
	for i := range store {
		store[i] = model.LAJobItem{DispatchID: fmt.Sprintf("dispatch-%d", i)}
	}
	queue := pipeline.NewMemoryPipeline[model.LAJobItem](129)
	scheduler := NewPrivateLiveActivity(store, queue)

	take := func(want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		delivery, err := queue.Receive(ctx)
		if err != nil || delivery.Get().DispatchID != want {
			t.Fatalf("private LA queue did not return %q: %v", want, err)
		}
	}

	scheduler.poll(t.Context())
	for _, job := range store[:128] {
		take(job.DispatchID)
		scheduler.TaskQueued(job.DispatchID)
		scheduler.FanoutComplete(job.DispatchID)
	}
	scheduler.poll(t.Context())
	take(store[128].DispatchID)

	first := store[0].DispatchID
	scheduler.TaskComplete(first)
	scheduler.submitted[first].retryAfter = time.Now().Add(-time.Second)
	scheduler.poll(t.Context())
	take(first)
}
