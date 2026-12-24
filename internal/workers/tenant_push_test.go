package workers

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"os"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type fakeTenantPushStore struct {
	attempt         storage.TenantPushAttempt
	claim           uuid.UUID
	claimCalls      int
	writeCalls      int
	written         model.DeliveryReceipt
	claimError      error
	writeError      error
	checkErrors     []error
	checkCalls      int
	admittedVersion int64
}

func (s *fakeTenantPushStore) ClaimTenantPushRecipient(_ context.Context, _ uuid.UUID, _, _ string, claimID uuid.UUID) (storage.TenantPushAttempt, error) {
	s.claimCalls++
	if s.claim == uuid.Nil {
		s.claim = claimID
		if s.claimError != nil {
			return storage.TenantPushAttempt{}, s.claimError
		}
	}
	if claimID != s.claim {
		return storage.TenantPushAttempt{}, storage.ErrTenantPushRecipientDone
	}
	return s.attempt, nil
}

func (s *fakeTenantPushStore) CheckTenantPushRecipient(_ context.Context, _ uuid.UUID, _, _ string, claimID uuid.UUID) (storage.TenantPushAttempt, error) {
	s.checkCalls++
	if s.checkCalls <= len(s.checkErrors) {
		return storage.TenantPushAttempt{}, s.checkErrors[s.checkCalls-1]
	}
	if claimID != s.claim {
		return storage.TenantPushAttempt{}, storage.ErrTenantPushRecipientStale
	}
	current := s.attempt
	if s.admittedVersion > 0 {
		current.RegistrationVersion = s.admittedVersion
	}
	return current, nil
}

func (s *fakeTenantPushStore) ApplyPushOutcomeBatch(_ context.Context, receipts []model.DeliveryReceipt) error {
	s.writeCalls++
	if s.writeCalls == 1 && s.writeError != nil {
		return s.writeError
	}
	s.written = receipts[0]
	return nil
}

type fakeTenantPushRoutes struct {
	calls int
	err   error
}

func (r *fakeTenantPushRoutes) SendPush(ctx context.Context, ref model.ProviderRef, _ model.Platform, _ string, _ *model.NotificationPayload, admit dispatch.TenantAdmission) error {
	if err := admit(ctx, ref, 1); err != nil {
		return err
	}
	r.calls++
	return r.err
}

func newTenantPushWorkerFixture() (model.SendTask, *fakeTenantPushStore) {
	tenant := uuid.New()
	task := model.SendTask{
		Job:    &model.JobItem{TenantID: tenant, ID: uuid.NewString()},
		Target: model.SendTarget{ReceiptID: uuid.NewString()},
	}
	store := &fakeTenantPushStore{attempt: storage.TenantPushAttempt{
		ProviderRef: model.ProviderRef{TenantID: tenant, RouteID: uuid.New()}, Platform: model.APNS, CredentialVersion: 1,
	}}
	return task, store
}

func TestDispatchTenantPushRecoversAmbiguousClaimAndOutcomeWrite(t *testing.T) {
	for _, tt := range []struct {
		name       string
		claimError error
		writeError error
	}{
		{"driver disconnect", driver.ErrBadConn, driver.ErrBadConn},
		{"temporary DNS and aborted connection", &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "server misbehaving", IsTemporary: true}},
			&net.OpError{Op: "write", Net: "tcp", Err: &os.SyscallError{Syscall: "write", Err: syscall.ECONNABORTED}}},
		{"temporary loss of hostname", &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", IsNotFound: true}}, driver.ErrBadConn},
		{"unclassified errors", errors.New("connection lost after commit"), errors.New("connection lost after outcome commit")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task, store := newTenantPushWorkerFixture()
			store.claimError = tt.claimError
			store.writeError = tt.writeError
			routes := &fakeTenantPushRoutes{}
			outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](1)
			if err := outcomes.Close(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := DispatchTenantPush(ctx, store, routes, task, outcomes); err != nil {
				t.Fatal(err)
			}
			if store.claimCalls != 2 || routes.calls != 1 || store.writeCalls != 2 ||
				store.written.Status != model.DeliveryStatusSuccess || store.written.ClaimID != store.claim {
				t.Fatalf("claim, provider send, and result writes = %d, %d, %d, %+v",
					store.claimCalls, routes.calls, store.writeCalls, store.written)
			}
			if err := DispatchTenantPush(ctx, store, routes, task, outcomes); err != nil {
				t.Fatal(err)
			}
			if routes.calls != 1 || store.writeCalls != 2 {
				t.Fatalf("duplicate task sent or wrote again: %d sends, %d writes", routes.calls, store.writeCalls)
			}
		})
	}
}

func TestDispatchTenantPushDistinguishesKnownFailuresFromUnknown(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		status model.DeliveryStatus
		reason string
	}{
		{"preflight", model.ErrProviderUnavailable, model.DeliveryStatusFailed, model.TenantPushReasonProviderUnavailable},
		{"preflight canceled", context.Canceled, model.DeliveryStatusFailed, model.TenantPushReasonProviderUnavailable},
		{"transient provider refusal", model.ErrProviderTransientRefusal, model.DeliveryStatusFailed, model.TenantPushReasonProviderUnavailable},
		{"permanent provider refusal", model.ErrProviderFailed, model.DeliveryStatusFailed, model.TenantPushReasonProviderRejected},
		{"provider outcome unknown", model.ErrProviderOutcomeUnknown, model.DeliveryStatusUnknown, model.TenantPushReasonDeliveryUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task, store := newTenantPushWorkerFixture()
			routes := &fakeTenantPushRoutes{err: tt.err}
			outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](1)
			if err := DispatchTenantPush(t.Context(), store, routes, task, outcomes); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			delivery, err := outcomes.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if receipt := delivery.Get().Receipt; routes.calls != 1 || receipt.Status != tt.status || receipt.StatusReason != tt.reason || receipt.InvalidateRegistration {
				t.Fatalf("receipt = %+v, want %q %q", receipt, tt.status, tt.reason)
			}
		})
	}
}

func TestDispatchTenantPushInvalidationUsesAdmissionVersion(t *testing.T) {
	task, store := newTenantPushWorkerFixture()
	store.attempt.RegistrationVersion = 2
	store.admittedVersion = 3
	routes := &fakeTenantPushRoutes{err: model.ErrProviderInvalidToken}
	outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := DispatchTenantPush(ctx, store, routes, task, outcomes); err != nil {
		t.Fatal(err)
	}
	delivery, err := outcomes.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if receipt := delivery.Get().Receipt; routes.calls != 1 || !receipt.InvalidateRegistration ||
		receipt.AdmittedRegistrationVersion != store.admittedVersion {
		t.Fatalf("provider rejection for the reconfirmed registration = %+v, %d sends", receipt, routes.calls)
	}
}

func TestPushOutcomeWorkerRetriesScopedResult(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](1)
	stored := make(chan model.DeliveryReceipt, 1)
	var attempts int
	store := tenantPushOutcomeWriterFunc(func(_ context.Context, receipts []model.DeliveryReceipt) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporary insert failure")
		}
		stored <- receipts[0]
		return nil
	})
	worker := NewPushOutcomeWorker(store, outcomes, 1, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	receipt := model.DeliveryReceipt{ID: uuid.NewString(), TenantID: uuid.New(), ClaimID: uuid.New(), Status: model.DeliveryStatusSuccess}
	if err := outcomes.Submit(ctx, model.SendOutcome{Receipt: receipt}); err != nil {
		t.Fatal(err)
	}
	select {
	case actual := <-stored:
		if actual != receipt {
			t.Fatalf("retry applied different outcome: %+v", actual)
		}
	case <-ctx.Done():
		t.Fatal("outcome worker did not retain the failed scoped batch")
	}
}

type tenantPushOutcomeWriterFunc func(context.Context, []model.DeliveryReceipt) error

func (f tenantPushOutcomeWriterFunc) ApplyPushOutcomeBatch(ctx context.Context, receipts []model.DeliveryReceipt) error {
	return f(ctx, receipts)
}

func TestDispatchTenantPushRetriesAdmissionBeforeSending(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lastError error
		reason    string
	}{
		{"recovers", nil, ""},
		{"fails closed after ownership changes", storage.ErrTenantPushRecipientStale, model.TenantPushReasonRecipientStale},
		{"expires before admission", storage.ErrTenantPushExpired, model.TenantPushReasonExpired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, store := newTenantPushWorkerFixture()
			store.checkErrors = []error{&pq.Error{Code: "53300"}, context.DeadlineExceeded}
			wantStatus, wantCalls := model.DeliveryStatusSuccess, 1
			if tc.lastError != nil {
				store.checkErrors = append(store.checkErrors, tc.lastError)
				wantStatus, wantCalls = model.DeliveryStatusSkipped, 0
			}
			routes := &fakeTenantPushRoutes{}
			outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](1)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := DispatchTenantPush(ctx, store, routes, task, outcomes); err != nil {
				t.Fatal(err)
			}
			delivery, err := outcomes.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if receipt := delivery.Get().Receipt; receipt.Status != wantStatus || receipt.StatusReason != tc.reason || routes.calls != wantCalls || store.checkCalls != 3 {
				t.Fatalf("receipt %+v, %d sends, %d admission checks", receipt, routes.calls, store.checkCalls)
			}
		})
	}
}

func TestFanoutTenantPushRetriesCurrentPageAndFinalization(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	store := &fakeTenantPushFanoutStore{}
	var emitted []string
	err := FanoutTenantPush(ctx, store, 2, model.JobItem{ID: uuid.NewString()}, func(_ context.Context, task model.SendTask) error {
		emitted = append(emitted, task.Target.ReceiptID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.scanLimits, []int{2, 2048}) {
		t.Fatalf("scan page limits = %v", store.scanLimits)
	}
	if !slices.Equal(emitted, []string{"a", "b", "c", "d"}) ||
		!slices.Equal(store.cursors, []string{"", "", "b", "b"}) || store.finalizeCalls != 2 {
		t.Fatalf("emitted %v with cursors %v and %d finalize attempts", emitted, store.cursors, store.finalizeCalls)
	}
}

type fakeTenantPushFanoutStore struct {
	publicationError error
	cursors          []string
	scanLimits       []int
	finalizeCalls    int
}

func (s *fakeTenantPushFanoutStore) AcknowledgeTenantPushJobPublication(context.Context, uuid.UUID, string) error {
	return s.publicationError
}

func (s *fakeTenantPushFanoutStore) GetTenantPushRecipientBatch(_ context.Context, _ uuid.UUID, _, cursor string, _ int) ([]string, error) {
	s.cursors = append(s.cursors, cursor)
	switch len(s.cursors) {
	case 1:
		return nil, &pq.Error{Code: "53300"}
	case 2:
		return []string{"a", "b"}, nil
	case 3:
		return []string{"c"}, driver.ErrBadConn
	default:
		return []string{"c"}, nil
	}
}

func (s *fakeTenantPushFanoutStore) ScanTenantPushPage(_ context.Context, _ uuid.UUID, _ string, limit int) ([]string, bool, error) {
	s.scanLimits = append(s.scanLimits, limit)
	if len(s.scanLimits) == 1 {
		return nil, false, nil
	}
	return []string{"d"}, true, nil
}

func (s *fakeTenantPushFanoutStore) FinalizeTenantJobDispatch(context.Context, uuid.UUID, string) error {
	s.finalizeCalls++
	if s.finalizeCalls == 1 {
		return &pq.Error{Code: "57014"}
	}
	return nil
}

func TestFanoutTenantPushPropagatesPublicationAcknowledgementFailure(t *testing.T) {
	failure := errors.New("publication write failed")
	store := &fakeTenantPushFanoutStore{publicationError: failure}
	err := FanoutTenantPush(t.Context(), store, 2, model.JobItem{ID: uuid.NewString()}, func(context.Context, model.SendTask) error {
		t.Fatal("sent a task without acknowledging publication")
		return nil
	})
	if !errors.Is(err, failure) || !errors.Is(err, ErrTenantPushPublicationAcknowledgement) {
		t.Fatalf("fanout returned %v, want the acknowledgement failure", err)
	}
}
