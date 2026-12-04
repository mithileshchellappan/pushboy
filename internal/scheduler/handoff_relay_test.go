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
	jobs         map[string]*storage.PublishJob
	publishedIDs []uuid.UUID
	failedIDs    []uuid.UUID
	failStatus   string
	prunedCalls  int
}

func (f *fakeHandoffStore) ClaimPendingQueueHandoffs(_ context.Context, _, _, _ string, _ time.Duration, _ int) ([]storage.QueueHandoff, error) {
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
	relay := NewHandoffRelay(store, pipe)

	relay.RelayOnce(context.Background())

	d, err := pipe.Receive(context.Background())
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if d.ID() != hQueued.String() || d.Get().ID != "job-queued" {
		t.Fatalf("delivered (%q, %q), want (%q, job-queued)", d.ID(), d.Get().ID, hQueued.String())
	}
	if len(store.publishedIDs) != 2 {
		t.Fatalf("publishedIDs = %v, want 2 (queued published + completed converged)", store.publishedIDs)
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
	relay := NewHandoffRelay(store, pipe)
	relay.RelayOnce(context.Background())

	if len(store.failedIDs) != 1 || store.failedIDs[0] != hID {
		t.Fatalf("failedIDs = %v, want [%s]", store.failedIDs, hID)
	}
	if len(store.publishedIDs) != 0 {
		t.Fatalf("publishedIDs = %v, want empty", store.publishedIDs)
	}
}
