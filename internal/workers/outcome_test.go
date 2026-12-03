package workers

import (
	"context"
	"errors"
	"testing"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

func TestPushOutcomeWorkerProcessOutcomeAppliesReceipts(t *testing.T) {
	storeErr := errors.New("push write failed")

	tests := []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "success"},
		{name: "error propagates", err: storeErr, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakePushOutcomeWriter{err: tt.err}
			worker := NewPushOutcomeWorker(store, nil, 10, 10)
			deliveries := []pipeline.Delivery[model.SendOutcome]{
				fakeOutcomeDelivery[model.SendOutcome]{outcome: sendOutcome("push-job")},
			}

			err := worker.processOutcome(context.Background(), deliveries)

			if tt.wantErr && !errors.Is(err, storeErr) {
				t.Fatalf("processOutcome error = %v, want %v", err, storeErr)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("processOutcome error = %v, want nil", err)
			}
			if len(store.receipts) != 1 {
				t.Fatalf("push receipts len = %d, want 1", len(store.receipts))
			}
			if got := store.receipts[0].JobID; got != "push-job" {
				t.Fatalf("push receipt JobID = %q, want push-job", got)
			}
		})
	}
}

func TestPushOutcomeWorkerClampsInvalidSettings(t *testing.T) {
	pushWorker := NewPushOutcomeWorker(&fakePushOutcomeWriter{}, nil, -1, 0)
	if pushWorker.queueSize != 1 || pushWorker.queueFlushTime != 1 {
		t.Fatalf("push worker settings = %d/%d, want 1/1", pushWorker.queueSize, pushWorker.queueFlushTime)
	}
}

type fakePushOutcomeWriter struct {
	err      error
	receipts []model.DeliveryReceipt
}

func (f *fakePushOutcomeWriter) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	f.receipts = append(f.receipts, receipts...)
	return f.err
}

type fakeOutcomeDelivery[T any] struct {
	outcome T
}

func (f fakeOutcomeDelivery[T]) Get() T {
	return f.outcome
}

func sendOutcome(jobID string) model.SendOutcome {
	return model.SendOutcome{
		Task: model.SendTask{
			Job: &model.JobItem{ID: jobID, JobType: model.JobTypePush},
		},
		Receipt: model.DeliveryReceipt{
			JobID:   jobID,
			TokenID: jobID + "-token",
			Status:  model.DeliveryStatusFailed,
		},
	}
}
