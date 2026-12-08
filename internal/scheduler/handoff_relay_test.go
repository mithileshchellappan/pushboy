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
	handoffs     []storage.QueueHandoff
	laHandoffs   []storage.QueueHandoff
	jobs         map[string]*storage.PublishJob
	laPending    map[string]bool
	publishedIDs []uuid.UUID
	failedIDs    []uuid.UUID
	failStatus   string
	prunedCalls  int
}

func (f *fakeHandoffStore) ClaimPendingQueueHandoffs(_ context.Context, lane, _, _ string, _ time.Duration, _ int) ([]storage.QueueHandoff, error) {
	if lane == storage.QueueLaneLiveActivity {
		out := append([]storage.QueueHandoff(nil), f.laHandoffs...)
		f.laHandoffs = nil
		return out, nil
	}
	out := append([]storage.QueueHandoff(nil), f.handoffs...)
	f.handoffs = nil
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

func (f *fakeHandoffStore) GetTenantPublishJobByID(_ context.Context, _ uuid.UUID, jobID string) (*storage.PublishJob, error) {
	job, ok := f.jobs[jobID]
	if !ok {
		return nil, storage.Errors.NotFound
	}
	return job, nil
}

func (f *fakeHandoffStore) HasPendingPrivateLADispatch(_ context.Context, _ uuid.UUID, dispatchID string) (bool, error) {
	return f.laPending[dispatchID], nil
}

func TestHandoffRelayRecoversPendingAndSkipsTerminalJobs(t *testing.T) {
	tenantID := uuid.New()
	hQueued := uuid.New()
	hDone := uuid.New()

	store := &fakeHandoffStore{
		handoffs: []storage.QueueHandoff{
			{ID: hQueued, TenantID: tenantID, Lane: storage.QueueLanePush, Stage: storage.QueueStageJob, DedupeKey: "job-queued"},
			{ID: hDone, TenantID: tenantID, Lane: storage.QueueLanePush, Stage: storage.QueueStageJob, DedupeKey: "job-done"},
		},
		jobs: map[string]*storage.PublishJob{
			"job-queued": {
				ID:       "job-queued",
				TenantID: tenantID,
				Status:   model.NotificationJobStatusQueued,
				Payload:  &model.NotificationPayload{Title: "Hi"},
			},
			"job-done": {
				ID:       "job-done",
				TenantID: tenantID,
				Status:   model.NotificationJobStatusCompleted,
				Payload:  &model.NotificationPayload{Title: "Done"},
			},
		},
	}

	pipe := pipeline.NewMemoryPipeline[model.JobItem](4)
	laPipe := pipeline.NewMemoryPipeline[model.LAJobItem](4)
	hLAPending := uuid.New()
	hLADone := uuid.New()
	store.laHandoffs = []storage.QueueHandoff{
		{ID: hLAPending, TenantID: tenantID, Lane: storage.QueueLaneLiveActivity, Stage: storage.QueueStageJob, DedupeKey: "la-pending"},
		{ID: hLADone, TenantID: tenantID, Lane: storage.QueueLaneLiveActivity, Stage: storage.QueueStageJob, DedupeKey: "la-done"},
	}
	store.laPending = map[string]bool{"la-pending": true, "la-done": false}
	relay := NewHandoffRelay(store, pipe, laPipe)

	relay.RelayOnce(context.Background())

	d, err := pipe.Receive(context.Background())
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if d.ID() != "job-queued" || d.Get().ID != "job-queued" {
		t.Fatalf("delivered (%q, %q), want (job-queued, job-queued)", d.ID(), d.Get().ID)
	}
	laD, err := laPipe.Receive(context.Background())
	if err != nil {
		t.Fatalf("LA Receive: %v", err)
	}
	if laD.ID() != hLAPending.String() || laD.Get().DispatchID != "la-pending" {
		t.Fatalf("LA delivered (%q, %q), want (%q, la-pending)", laD.ID(), laD.Get().DispatchID, hLAPending.String())
	}
	if len(store.publishedIDs) != 4 {
		t.Fatalf("publishedIDs = %v, want 4 (2 push + 2 LA converged)", store.publishedIDs)
	}
	if len(store.failedIDs) != 0 {
		t.Fatalf("failedIDs = %v, want empty", store.failedIDs)
	}

	relay.PruneOnce(context.Background())
	if store.prunedCalls != 1 {
		t.Fatalf("prunedCalls = %d, want 1", store.prunedCalls)
	}
}

func TestHandoffRelayRecordsFailureWhenPublishFails(t *testing.T) {
	tenantID := uuid.New()
	hID := uuid.New()
	store := &fakeHandoffStore{
		handoffs: []storage.QueueHandoff{
			{ID: hID, TenantID: tenantID, Lane: storage.QueueLanePush, Stage: storage.QueueStageJob, DedupeKey: "job-fail"},
		},
		jobs: map[string]*storage.PublishJob{
			"job-fail": {
				ID:       "job-fail",
				TenantID: tenantID,
				Status:   model.NotificationJobStatusQueued,
				Payload:  &model.NotificationPayload{Title: "Fail"},
			},
		},
		failStatus: storage.QueueHandoffDeadLettered,
	}

	pipe := &fakeJobPipeline{submitErr: errors.New("queue down")}
	relay := NewHandoffRelay(store, pipe, nil)
	relay.RelayOnce(context.Background())

	if len(store.failedIDs) != 1 || store.failedIDs[0] != hID {
		t.Fatalf("failedIDs = %v, want [%s]", store.failedIDs, hID)
	}
	if len(store.publishedIDs) != 0 {
		t.Fatalf("publishedIDs = %v, want empty", store.publishedIDs)
	}
}

func TestHandoffRelaySkipsExpiredPushBatchAndProcessesLiveActivity(t *testing.T) {
	pushID, laID := uuid.New(), uuid.New()
	store := &fakeHandoffStore{
		handoffs:   []storage.QueueHandoff{{ID: pushID, DedupeKey: "push"}},
		laHandoffs: []storage.QueueHandoff{{ID: laID, DedupeKey: "la"}},
	}
	relay := NewHandoffRelay(store, nil, nil)
	relay.leaseTTL = time.Millisecond
	relay.RelayOnce(t.Context())
	if len(store.publishedIDs) != 1 || store.publishedIDs[0] != laID {
		t.Fatalf("published handoffs = %v, want only LA handoff %s", store.publishedIDs, laID)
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
	// Second submission for the same in-flight dispatch must be a no-op.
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
	relay := NewHandoffRelay(store, nil, nil)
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
