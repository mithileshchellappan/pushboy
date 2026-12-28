package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type fakeHandoffStore struct {
	laHandoffs   []storage.QueueHandoff
	laPending    map[string]bool
	laLookup     func(context.Context) (bool, error)
	publishedIDs []uuid.UUID
	failedIDs    []uuid.UUID
	failStatus   string
	prunedCalls  int
}

func (f *fakeHandoffStore) ClaimPendingQueueHandoffs(_ context.Context, lane, _, _ string, _ time.Duration, _ int) ([]storage.QueueHandoff, error) {
	if lane != storage.QueueLaneLiveActivity {
		return nil, errors.New("unexpected handoff lane")
	}
	out := f.laHandoffs
	f.laHandoffs = nil
	return out, nil
}

func (f *fakeHandoffStore) MarkQueueHandoffPublished(_ context.Context, id uuid.UUID, _ string) error {
	f.publishedIDs = append(f.publishedIDs, id)
	return nil
}

func (f *fakeHandoffStore) RecordQueueHandoffFailure(_ context.Context, id uuid.UUID, _ string, _ time.Duration, _ string) (string, error) {
	f.failedIDs = append(f.failedIDs, id)
	return f.failStatus, nil
}

func (f *fakeHandoffStore) PrunePublishedQueueHandoffs(_ context.Context, _ time.Duration, _ int) (int64, error) {
	f.prunedCalls++
	return 1, nil
}

func (f *fakeHandoffStore) HasPendingPrivateLADispatch(ctx context.Context, _ uuid.UUID, dispatchID string) (bool, error) {
	if f.laLookup != nil {
		return f.laLookup(ctx)
	}
	return f.laPending[dispatchID], nil
}

func TestHandoffRelayRecordsFailureWhenPublishFails(t *testing.T) {
	id := uuid.New()
	store := &fakeHandoffStore{laPending: map[string]bool{"dispatch": true}, laHandoffs: []storage.QueueHandoff{
		{ID: id, DedupeKey: "dispatch", TenantID: uuid.New()}, {ID: uuid.New(), DedupeKey: "done"},
	}}
	queue := pipeline.NewMemoryPipeline[model.LAJobItem](1)
	relay := NewHandoffRelay(store, &failedLAPipeline{queue})
	relay.relayLiveActivityOnce(t.Context())
	if len(store.failedIDs) != 1 || store.failedIDs[0] != id || len(store.publishedIDs) != 1 {
		t.Fatalf("failed %v published %v", store.failedIDs, store.publishedIDs)
	}
}

type failedLAPipeline struct {
	pipeline.Pipeline[model.LAJobItem]
}

func (*failedLAPipeline) SubmitWithID(context.Context, string, model.LAJobItem) error {
	return pipeline.ErrFull
}

func TestHandoffRelayStopDoesNotRecordCanceledLiveActivityLookup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	started := make(chan struct{})
	store := &fakeHandoffStore{
		laHandoffs: []storage.QueueHandoff{{ID: uuid.New(), DedupeKey: "la"}},
		laLookup: func(ctx context.Context) (bool, error) {
			close(started)
			<-ctx.Done()
			return false, ctx.Err()
		},
	}
	relay := NewHandoffRelay(store, nil)
	relay.Start(ctx)
	defer relay.Stop()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("relay never started the Live Activity lookup")
	}
	relay.Stop()
	if len(store.failedIDs) != 0 {
		t.Fatalf("canceled lookup recorded failure for %v", store.failedIDs)
	}
}

func TestTrackedLAJobPipelinePreventsDuplicateRelayAndPollerEnqueue(t *testing.T) {
	queue := pipeline.NewMemoryPipeline[model.LAJobItem](4)
	sched := NewPrivateLiveActivity(nil, queue)
	wrapped := sched.WrapJobPipeline(queue)

	item := model.LAJobItem{TenantID: uuid.New(), DispatchID: "disp-1"}
	if err := wrapped.SubmitWithID(context.Background(), "handoff-1", item); err != nil {
		t.Fatalf("first SubmitWithID: %v", err)
	}
	if err := wrapped.SubmitWithID(context.Background(), "handoff-1", item); err != nil {
		t.Fatalf("second SubmitWithID: %v", err)
	}

	d, err := queue.Receive(context.Background())
	if err != nil || d.Get().DispatchID != "disp-1" {
		t.Fatalf("Receive = (%+v, %v), want disp-1", d, err)
	}
	_ = queue.Close(context.Background())
	if _, err := queue.Receive(context.Background()); !errors.Is(err, pipeline.ErrClosed) {
		t.Fatalf("expected queue to have only 1 delivery, got err=%v", err)
	}
}

func TestHandoffRelayPruneOnceDrainsMultipleFullBatches(t *testing.T) {
	batches := []int64{defaultHandoffPruneLimit, defaultHandoffPruneLimit, 12}
	idx := 0
	store := &fakeHandoffPruneStore{
		pruneFn: func() int64 {
			n := batches[idx]
			idx++
			return n
		},
	}
	relay := NewHandoffRelay(store, nil)
	relay.PruneOnce(context.Background())
	if idx != 3 {
		t.Fatalf("prune batches = %d, want 3", idx)
	}
}

type fakeHandoffPruneStore struct {
	fakeHandoffStore
	pruneFn func() int64
}

func (f *fakeHandoffPruneStore) PrunePublishedQueueHandoffs(_ context.Context, _ time.Duration, _ int) (int64, error) {
	return f.pruneFn(), nil
}
