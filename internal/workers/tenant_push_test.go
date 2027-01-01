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

func (r *fakeTenantPushRoutes) SendPush(ctx context.Context, ref model.ProviderRef, _ model.Platform, _ int64, _ string, _ *model.NotificationPayload, admit dispatch.TenantAdmission) error {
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
		{"payload too large", model.ErrProviderPayloadTooLarge, model.DeliveryStatusFailed, "payload_too_large"},
		{"third-party credentials", model.ErrProviderThirdPartyAuth, model.DeliveryStatusFailed, "third_party_auth_failed"},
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
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{model.ErrProviderInvalidToken, "invalid_registration"},
		{model.ErrProviderRegistrationMismatch, "registration_mismatch"},
	} {
		task, store := newTenantPushWorkerFixture()
		store.attempt.RegistrationVersion = 2
		store.admittedVersion = 3
		routes := &fakeTenantPushRoutes{err: tc.err}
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
			receipt.AdmittedRegistrationVersion != store.admittedVersion || receipt.StatusReason != tc.reason {
			t.Fatalf("provider rejection for the reconfirmed registration = %+v, %d sends", receipt, routes.calls)
		}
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

func TestPushPlanReplaysPendingReceiptsAndScansOnlyClaimedRanges(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store := &fakeTenantPushFanoutStore{finalizeError: &pq.Error{Code: "57014"}}
	job := model.JobItem{ID: uuid.NewString(), TenantID: uuid.New()}
	var emitted []string
	err := PlanTenantPush(ctx, store, job, func(ctx context.Context, batch model.PushBatch) error {
		if batch.Job != job || batch.EstimatedMembers != 500 {
			t.Fatalf("plan changed the job: %+v", batch)
		}
		if batch.RouteVersions[uuid.Nil] != 3 {
			t.Fatal("lost provider version on fanout")
		}
		return FanoutTenantPush(ctx, store, 2, batch, func(_ context.Context, task model.SendTask) error {
			emitted = append(emitted, task.Target.ReceiptID)
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.claimed, []int{2}) || !slices.Equal(store.scanLimits, []int{2, 2048}) {
		t.Fatalf("claims = %v, scan page limits = %v", store.claimed, store.scanLimits)
	}
	if !slices.Equal(emitted, []string{"a", "b", "c", "d"}) ||
		!slices.Equal(store.cursors, []string{"", "", "b", "b"}) || store.finalizeCalls != 3 {
		t.Fatalf("emitted %v with cursors %v and %d finalize attempts", emitted, store.cursors, store.finalizeCalls)
	}
}

type fakeTenantPushFanoutStore struct {
	publicationError error
	finalizeError    error
	cursors          []string
	claimed          []int
	scanLimits       []int
	finalizeCalls    int
	renew            func() bool
	renewErr         error
	failedGeneration int64
	scan             func(context.Context) ([]string, bool, error)
}

func (s *fakeTenantPushFanoutStore) AcknowledgeTenantPushJobPublication(context.Context, uuid.UUID, string) error {
	return s.publicationError
}

func (s *fakeTenantPushFanoutStore) PlanTenantPush(context.Context, uuid.UUID, string) (model.PushPlan, error) {
	return model.PushPlan{EstimatedMembers: 500, Ordinals: []int{model.PushBatchReplay, 2}, RouteVersions: map[uuid.UUID]int64{uuid.Nil: 3}}, nil
}

func (s *fakeTenantPushFanoutStore) ClaimTenantPushBatch(_ context.Context, batch model.PushBatch, _ time.Duration) (int64, error) {
	s.claimed = append(s.claimed, batch.Ordinal)
	if len(s.claimed) > 1 {
		return 0, nil
	}
	return 7, nil
}

func (s *fakeTenantPushFanoutStore) RenewTenantPushBatch(_ context.Context, _ model.PushBatch, generation int64, _ time.Duration) (bool, error) {
	if s.renewErr != nil {
		err := s.renewErr
		s.renewErr = nil
		return false, err
	}
	return generation == 7 && s.renew(), nil
}

func (s *fakeTenantPushFanoutStore) RecordTenantPushBatchFailure(_ context.Context, _ model.PushBatch, generation int64) error {
	s.failedGeneration = generation
	return nil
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

func (s *fakeTenantPushFanoutStore) ScanTenantPushPage(ctx context.Context, _ model.PushBatch, generation int64, limit int) ([]string, bool, error) {
	if generation != 7 {
		return nil, false, errors.New("wrong generation")
	}
	if s.scan != nil {
		return s.scan(ctx)
	}
	s.scanLimits = append(s.scanLimits, limit)
	if len(s.scanLimits) == 1 {
		return nil, false, nil
	}
	return []string{"d"}, true, nil
}

func (s *fakeTenantPushFanoutStore) FinalizeTenantJobDispatch(context.Context, uuid.UUID, string) error {
	s.finalizeCalls++
	if s.finalizeCalls == 1 {
		return s.finalizeError
	}
	return nil
}

func TestPlanTenantPushPublicationFailuresStayRecoverable(t *testing.T) {
	failure := errors.New("publication failed")
	for _, ackErr := range []error{failure, nil} {
		store := &fakeTenantPushFanoutStore{publicationError: ackErr}
		err := PlanTenantPush(t.Context(), store, model.JobItem{ID: uuid.NewString()}, func(context.Context, model.PushBatch) error {
			if ackErr != nil {
				t.Fatal("offered a batch without acknowledging publication")
			}
			return failure
		})
		if !errors.Is(err, failure) || !errors.Is(err, ErrTenantPushPublication) {
			t.Fatalf("plan returned %v, want a recoverable publication failure", err)
		}
	}
}

func TestBatchRedeliveryRetriesFinalizationWithoutRescanning(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	store := &fakeTenantPushFanoutStore{finalizeError: errors.New("finalize failed")}
	batches := pipeline.NewTenantPipeline(1, 1, func(b model.PushBatch) uuid.UUID {
		return b.Job.TenantID
	}, nil)
	tasks := pipeline.NewTenantPipeline(1, 1, func(t model.SendTask) uuid.UUID {
		return t.Job.TenantID
	}, nil)
	if err := batches.Submit(ctx, model.PushBatch{Ordinal: 2, EstimatedMembers: 5000}); err != nil {
		t.Fatal(err)
	}
	scanner := NewMaster(batches, tasks, func(ctx context.Context, batch model.PushBatch, emit func(context.Context, model.SendTask) error) error {
		return FanoutTenantPush(ctx, store, 500, batch, emit)
	})
	scanner.SetOnSettled(func(model.PushBatch) { stop() })
	scanner.StartShared(ctx, 2)
	if !slices.Equal(store.claimed, []int{2, 2}) || !slices.Equal(store.scanLimits, []int{64, 2048}) || store.finalizeCalls != 2 {
		t.Fatalf("claims = %v, page limits = %v, finalize calls = %d", store.claimed, store.scanLimits, store.finalizeCalls)
	}
}

func TestBatchRecordsPersistentScanError(t *testing.T) {
	failure := errors.New("page failed")
	store := &fakeTenantPushFanoutStore{scan: func(context.Context) ([]string, bool, error) {
		return nil, false, failure
	}}
	err := FanoutTenantPush(t.Context(), store, 2, model.PushBatch{}, func(context.Context, model.SendTask) error {
		t.Fatal("sent a failed page")
		return nil
	})
	if !errors.Is(err, failure) || store.failedGeneration != 7 {
		t.Fatalf("scan error %v recorded for generation %d", err, store.failedGeneration)
	}
}

func TestBatchRenewsWhileBackpressuredAndStopsOnLeaseLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	tasks := pipeline.NewMemoryPipeline[string](0)
	renewals := 0
	store := &fakeTenantPushFanoutStore{
		renewErr: driver.ErrBadConn,
		renew: func() bool {
			renewals++
			return renewals == 1
		},
		scan: func(context.Context) ([]string, bool, error) { return []string{"blocked"}, false, nil },
	}
	err := scanPushBatch(ctx, store, model.PushBatch{}, 1, 450*time.Millisecond, func(ctx context.Context, ids []string) error {
		return tasks.Submit(ctx, ids[0])
	})
	if !errors.Is(err, context.Canceled) || renewals != 2 {
		t.Fatalf("blocked offer ended with error=%v after %d renewals", err, renewals)
	}
}

func TestFinalPageOffersSurviveConcurrentLeaseCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store := &fakeTenantPushFanoutStore{
		renew: func() bool { return false },
		scan: func(ctx context.Context) ([]string, bool, error) {
			<-ctx.Done()
			return []string{"committed"}, true, nil
		},
	}
	tasks := pipeline.NewMemoryPipeline[string](1)
	err := scanPushBatch(ctx, store, model.PushBatch{}, 1, 60*time.Millisecond, func(ctx context.Context, ids []string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return tasks.Submit(ctx, ids[0])
	})
	if err != nil {
		t.Fatal(err)
	}
	item, err := tasks.Receive(ctx)
	if err != nil || item.Get() != "committed" {
		t.Fatalf("last offer = %v, %v", item, err)
	}
}

func TestFanoutReplaysPendingReceiptsAfterLostCommitReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	first := true
	store := &fakeTenantPushFanoutStore{scan: func(context.Context) ([]string, bool, error) {
		if first {
			first = false
			return nil, false, driver.ErrBadConn
		}
		return nil, true, nil
	}}
	var receipts []string
	err := FanoutTenantPush(ctx, store, 2, model.PushBatch{}, func(_ context.Context, task model.SendTask) error {
		receipts = append(receipts, task.Target.ReceiptID)
		return nil
	})
	if err != nil || !slices.Equal(receipts, []string{"a", "b", "c"}) {
		t.Fatalf("replayed %v after lost commit, err=%v", receipts, err)
	}
}
