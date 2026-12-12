package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/workers"
)

func TestPushJobMasterRecordsFailureOnlyAfterFanoutRetries(t *testing.T) {
	for _, tt := range []struct {
		name         string
		failures     int
		shutdown     bool
		ackFailure   bool
		wantAttempts int
		wantRecorded bool
	}{
		{name: "second attempt succeeds", failures: 1, wantAttempts: 2},
		{name: "attempts exhausted", failures: 3, wantAttempts: 3, wantRecorded: true},
		{name: "acknowledgement attempts exhausted", failures: 3, ackFailure: true, wantAttempts: 3},
		{name: "shutdown during last attempt", failures: 3, shutdown: true, wantAttempts: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			workerCtx, stopWorker := context.WithTimeout(t.Context(), 2*time.Second)
			defer stopWorker()
			shutdownCtx, beginShutdown := context.WithCancel(t.Context())
			defer beginShutdown()

			job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
			attempts := 0
			recorded := false
			jobs := newPushJobPipeline(shutdownCtx, 1, 1, func(ctx context.Context, tenantID uuid.UUID, jobID string) error {
				if ctx.Err() != nil || tenantID != job.TenantID || jobID != job.ID || attempts != 3 || recorded {
					t.Fatalf("unexpected terminal write for tenant %s, job %s, attempt %d, already recorded %t, context error %v", tenantID, jobID, attempts, recorded, ctx.Err())
				}
				recorded = true
				return nil
			})
			tasks := pipeline.NewMemoryPipeline[model.SendTask](1)
			master := workers.NewMaster(jobs, tasks, func(context.Context, model.JobItem, func(context.Context, model.SendTask) error) error {
				attempts++
				if tt.shutdown && attempts == tt.wantAttempts {
					beginShutdown()
				}
				if tt.ackFailure {
					return workers.ErrTenantPushPublicationAcknowledgement
				}
				if attempts <= tt.failures {
					return errors.New("injected push fanout failure")
				}
				return nil
			})
			master.SetOnSettled(func(job model.JobItem) {
				jobs.Complete(job.TenantID)
				stopWorker()
			})
			if err := jobs.SubmitWithID(workerCtx, job.ID, job); err != nil {
				t.Fatal(err)
			}
			master.Start(workerCtx)
			if attempts != tt.wantAttempts || recorded != tt.wantRecorded {
				t.Fatalf("attempts=%d, terminal failure recorded=%t, want %d/%t", attempts, recorded, tt.wantAttempts, tt.wantRecorded)
			}
		})
	}
}
