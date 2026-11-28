package scheduler

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestProcessScheduledJobsEnqueuesReturnedJobs(t *testing.T) {
	tid := uuid.New()
	payload := &model.NotificationPayload{Title: "hello"}
	store := &fakeSchedulerStore{
		jobs: []storage.PublishJob{

			{ID: "job-2", TenantID: tid, UserID: "user-1", Payload: payload},
		},
	}
	jobPipeline := &fakeJobPipeline{}
	s := New(store, jobPipeline, 10)

	s.processScheduledJobs(context.Background())

	want := []model.JobItem{

		{ID: "job-2", TenantID: tid, JobType: model.JobTypePush, UserID: "user-1", Payload: payload},
	}
	if !reflect.DeepEqual(jobPipeline.submitted, want) {
		t.Fatalf("submitted jobs = %#v, want %#v", jobPipeline.submitted, want)
	}
	if len(store.statusUpdates) != 0 {
		t.Fatalf("status updates = %#v, want none", store.statusUpdates)
	}
}

func TestProcessScheduledJobsFetchErrorDoesNotEnqueue(t *testing.T) {
	store := &fakeSchedulerStore{getScheduledErr: errors.New("db down")}
	jobPipeline := &fakeJobPipeline{}
	s := New(store, jobPipeline, 10)

	s.processScheduledJobs(context.Background())

	if len(jobPipeline.submitted) != 0 {
		t.Fatalf("submitted jobs = %#v, want none", jobPipeline.submitted)
	}
	if len(store.statusUpdates) != 0 {
		t.Fatalf("status updates = %#v, want none", store.statusUpdates)
	}
}

func TestProcessScheduledJobsMarksFailedWhenSubmitFails(t *testing.T) {
	tid := uuid.New()
	store := &fakeSchedulerStore{
		jobs: []storage.PublishJob{{ID: "scoped", TenantID: tid}},
	}
	jobPipeline := &fakeJobPipeline{submitErr: errors.New("queue closed")}
	s := New(store, jobPipeline, 10)

	s.processScheduledJobs(context.Background())

	if len(store.statusUpdates) != 1 || store.statusUpdates[0].tenant != tid || store.statusUpdates[0].jobID != "scoped" {
		t.Fatalf("unexpected failed jobs %#v", store.statusUpdates)
	}
}

type fakeSchedulerStore struct {
	jobs            []storage.PublishJob
	getScheduledErr error
	statusUpdates   []statusUpdate
	updateStatusErr error
}

type statusUpdate struct {
	tenant uuid.UUID
	jobID  string
	status model.NotificationJobStatus
}

func (f *fakeSchedulerStore) GetScheduledJobs(ctx context.Context) ([]storage.PublishJob, error) {
	return f.jobs, f.getScheduledErr
}

func (f *fakeSchedulerStore) FailTenantJobDispatch(_ context.Context, tenant uuid.UUID, id string) error {
	f.statusUpdates = append(f.statusUpdates, statusUpdate{tenant: tenant, jobID: id, status: model.NotificationJobStatusFailed})
	return f.updateStatusErr
}

type fakeJobPipeline struct {
	submitted []model.JobItem
	submitErr error
}

func (f *fakeJobPipeline) Submit(ctx context.Context, item model.JobItem) error {
	if f.submitErr != nil {
		return f.submitErr
	}
	f.submitted = append(f.submitted, item)
	return nil
}

func (f *fakeJobPipeline) Receive(ctx context.Context) (pipeline.Delivery[model.JobItem], error) {
	return nil, pipeline.ErrClosed
}

func (f *fakeJobPipeline) Close(ctx context.Context) error {
	return nil
}
