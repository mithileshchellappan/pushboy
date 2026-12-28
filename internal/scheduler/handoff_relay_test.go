package scheduler

import (
	"context"
	"errors"
	"slices"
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
	lookups      []string
	laPending    map[string]bool
	laLookup     func(context.Context) (bool, error)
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

func (f *fakeHandoffStore) ReleasePushJobHandoffs(_ context.Context, _ string, handoffs []storage.QueueHandoff) error {
	f.handoffs = append(f.handoffs, handoffs...)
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
	f.lookups = append(f.lookups, jobID)
	job, ok := f.jobs[jobID]
	if !ok {
		return nil, storage.Errors.NotFound
	}
	return job, nil
}

func (f *fakeHandoffStore) HasPendingPrivateLADispatch(ctx context.Context, _ uuid.UUID, dispatchID string) (bool, error) {
	if f.laLookup != nil {
		return f.laLookup(ctx)
	}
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

	relay.relayPushOnce(context.Background())
	relay.relayLiveActivityOnce(context.Background())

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
	relay.relayPushOnce(context.Background())

	if len(store.failedIDs) != 1 || store.failedIDs[0] != hID {
		t.Fatalf("failedIDs = %v, want [%s]", store.failedIDs, hID)
	}
	if len(store.publishedIDs) != 0 {
		t.Fatalf("publishedIDs = %v, want empty", store.publishedIDs)
	}
}

func TestPushOfferWhileRelayIsSubmitting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New(), JobType: model.JobTypePush}
	handoff := storage.QueueHandoff{ID: uuid.New(), TenantID: job.TenantID, DedupeKey: job.ID}
	store := &fakeHandoffStore{
		handoffs: []storage.QueueHandoff{handoff},
		jobs:     map[string]*storage.PublishJob{job.ID: {ID: job.ID, TenantID: job.TenantID, Status: model.NotificationJobStatusQueued}},
	}
	started := make(chan struct{})
	release := make(chan struct{})
	pipe := &fakeJobPipeline{onSubmit: func() {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	queue := New(&fakeSchedulerStore{}, pipe, 10).JobPipeline()
	relay := NewHandoffRelay(store, queue, nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		relay.relayPushOnce(ctx)
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("relay did not begin submission")
	}
	if err := queue.TrySubmitWithID(ctx, job.ID, job); !errors.Is(err, pipeline.ErrFull) {
		t.Fatalf("simultaneous offer = %v, want ErrFull", err)
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("relay did not finish")
	}
	if err := queue.TrySubmitWithID(ctx, job.ID, job); err != nil {
		t.Fatal(err)
	}
	if len(pipe.submitted) != 1 || len(store.publishedIDs) != 1 || len(store.failedIDs) != 0 {
		t.Fatalf("submitted=%d published=%v failed=%v", len(pipe.submitted), store.publishedIDs, store.failedIDs)
	}
}

func TestHandoffRelayRetriesOnlyBlockedTenantOnNextPoll(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tenant := uuid.New()
	store := &fakeHandoffStore{jobs: make(map[string]*storage.PublishJob)}
	for _, id := range []string{"first", "full", "other", "unattempted"} {
		tid := tenant
		if id == "other" {
			tid = uuid.New()
		}
		store.handoffs = append(store.handoffs, storage.QueueHandoff{ID: uuid.New(), TenantID: tid, DedupeKey: id})
		store.jobs[id] = &storage.PublishJob{ID: id, TenantID: tid, Status: model.NotificationJobStatusQueued}
	}
	queue := New(&fakeSchedulerStore{}, newTenantJobQueue(), 10).JobPipeline()
	relay := NewHandoffRelay(store, queue, nil)
	for i, ids := range [][]string{{"first", "other"}, {"full"}, {"unattempted"}} {
		relay.relayPushOnce(ctx)
		if len(store.failedIDs) != 0 || len(store.publishedIDs) != i+2 || len(store.handoffs) != 2-i {
			t.Fatalf("poll %d published=%d pending=%d failed=%d", i+1, len(store.publishedIDs), len(store.handoffs), len(store.failedIDs))
		}
		if i == 0 && !slices.Equal(store.lookups, []string{"first", "full", "other"}) {
			t.Fatalf("first poll job lookups = %v", store.lookups)
		}
		for _, id := range ids {
			receiveAndAckJob(t, ctx, queue, id)
		}
	}
}

func TestHandoffRelayCancellationReturnsBlockedAndUnattemptedJobsOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &fakeHandoffStore{jobs: make(map[string]*storage.PublishJob)}
	for _, id := range []string{"full", "gone", "canceled", "tail"} {
		tenant := uuid.New()
		store.handoffs = append(store.handoffs, storage.QueueHandoff{ID: uuid.New(), TenantID: tenant, DedupeKey: id})
		if id != "gone" {
			store.jobs[id] = &storage.PublishJob{ID: id, TenantID: tenant, Status: model.NotificationJobStatusQueued}
		}
	}
	claimed := store.handoffs
	pipe := &fakeJobPipeline{submitErr: pipeline.ErrFull}
	pipe.onSubmit = func() { pipe.onSubmit = cancel }
	NewHandoffRelay(store, pipe, nil).relayPushOnce(ctx)
	if !slices.Equal(store.handoffs, []storage.QueueHandoff{claimed[0], claimed[2], claimed[3]}) ||
		!slices.Equal(store.publishedIDs, []uuid.UUID{claimed[1].ID}) || len(store.failedIDs) != 0 ||
		!slices.Equal(store.lookups, []string{"full", "gone", "canceled"}) {
		t.Fatalf("pending=%v published=%v failed=%v lookups=%v", store.handoffs, store.publishedIDs, store.failedIDs, store.lookups)
	}
}

func TestHandoffRelayDefersPushWithoutFullAttemptAndUpdateBudget(t *testing.T) {
	id := uuid.New()
	store := &fakeHandoffStore{
		handoffs: []storage.QueueHandoff{{ID: id, DedupeKey: "push"}},
	}
	relay := NewHandoffRelay(store, nil, nil)
	relay.leaseTTL = handoffAttemptTimeout + handoffUpdateTimeout - time.Millisecond
	relay.relayPushOnce(t.Context())
	if len(store.publishedIDs) != 0 || len(store.failedIDs) != 0 || len(store.handoffs) != 1 {
		t.Fatalf("short lease produced published=%v failed=%v pending=%v", store.publishedIDs, store.failedIDs, store.handoffs)
	}
}

func TestHandoffRelayKeepsPollingPushWhileLiveActivityQueueIsBlocked(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	pushID, laID, tenantID := uuid.New(), uuid.New(), uuid.New()
	pushAvailable := make(chan struct{})
	store := &gatedPushHandoffStore{
		pushAvailable: pushAvailable,
		fakeHandoffStore: fakeHandoffStore{
			handoffs:   []storage.QueueHandoff{{ID: pushID, TenantID: tenantID, DedupeKey: "push"}},
			jobs:       map[string]*storage.PublishJob{"push": {ID: "push", TenantID: tenantID, Status: model.NotificationJobStatusQueued}},
			laHandoffs: []storage.QueueHandoff{{ID: laID, TenantID: tenantID, DedupeKey: "la"}},
			laPending:  map[string]bool{"la": true},
		},
	}
	push := pipeline.NewMemoryPipeline[model.JobItem](1)
	la := &blockedLAJobPipeline{
		Pipeline: pipeline.NewMemoryPipeline[model.LAJobItem](0),
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
	}
	relay := NewHandoffRelay(store, push, la)
	relay.pollInterval = 5 * time.Millisecond
	relay.Start(ctx)
	defer relay.Stop()

	select {
	case <-la.started:
	case <-ctx.Done():
		t.Fatal("relay never attempted the Live Activity publication")
	}
	close(pushAvailable)
	delivery, err := push.Receive(ctx)
	if err != nil || delivery.ID() != "push" {
		t.Fatalf("push delivery while Live Activity was blocked = (%v, %v)", delivery, err)
	}
	select {
	case <-la.canceled:
		t.Fatal("Live Activity publication already stopped")
	default:
	}
	relay.Stop()
	select {
	case <-la.canceled:
	default:
		t.Fatal("relay Stop returned before canceling the Live Activity lane")
	}
	if len(store.publishedIDs) != 1 || store.publishedIDs[0] != pushID || len(store.failedIDs) != 0 {
		t.Fatalf("published=%v failed=%v, want only push published", store.publishedIDs, store.failedIDs)
	}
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
	relay := NewHandoffRelay(store, nil, nil)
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

type gatedPushHandoffStore struct {
	fakeHandoffStore
	pushAvailable <-chan struct{}
}

func (s *gatedPushHandoffStore) ClaimPendingQueueHandoffs(ctx context.Context, lane, stage, owner string, leaseTTL time.Duration, limit int) ([]storage.QueueHandoff, error) {
	if lane == storage.QueueLanePush {
		select {
		case <-s.pushAvailable:
		default:
			return nil, nil
		}
	}
	return s.fakeHandoffStore.ClaimPendingQueueHandoffs(ctx, lane, stage, owner, leaseTTL, limit)
}

type blockedLAJobPipeline struct {
	pipeline.Pipeline[model.LAJobItem]
	started  chan struct{}
	canceled chan struct{}
}

func (p *blockedLAJobPipeline) SubmitWithID(ctx context.Context, id string, item model.LAJobItem) error {
	close(p.started)
	err := p.Pipeline.SubmitWithID(ctx, id, item)
	close(p.canceled)
	return err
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
