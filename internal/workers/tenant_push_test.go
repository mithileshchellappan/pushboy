package workers

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"os"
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
	attempt          storage.TenantPushAttempt
	claim            uuid.UUID
	claimCalls       int
	writeCalls       int
	written          storage.PushResult
	renew            func() bool
	renewErr         error
	failedGeneration int64
	finalized        int
	claimError       error
	writeError       error
	checkErrors      []error
	checkCalls       int
	admittedVersion  int64
}

func (s *fakeTenantPushStore) PlanTenantPush(context.Context, uuid.UUID, string) (model.PushPlan, error) {
	return model.PushPlan{Ordinals: []int{2, 3}, EstimatedMembers: 500, RouteVersions: map[uuid.UUID]int64{uuid.Nil: 3}}, nil
}
func (s *fakeTenantPushStore) ClaimTenantPushBatch(context.Context, model.PushBatch, time.Duration) (int64, error) {
	return 7, nil
}
func (s *fakeTenantPushStore) RenewTenantPushBatch(_ context.Context, _ model.PushBatch, generation int64, _ time.Duration) (bool, error) {
	if s.renewErr != nil {
		err := s.renewErr
		s.renewErr = nil
		return false, err
	}
	return generation == 7 && s.renew(), nil
}

func (s *fakeTenantPushStore) RecordTenantPushBatchFailure(_ context.Context, _ model.PushBatch, generation int64) error {
	s.failedGeneration = generation
	return nil
}

func (s *fakeTenantPushStore) ReserveTenantPush(_ context.Context, b model.PushBatch, id uuid.UUID, limit, group int) (storage.PushReservation, error) {
	if b.Generation != 7 || limit < 1 || group < 1 {
		return storage.PushReservation{}, storage.ErrInvalidTenantResource
	}
	if s.written.Status != "" {
		return storage.PushReservation{Done: true}, nil
	}
	s.claimCalls++
	if s.claim == uuid.Nil {
		s.claim = id
		if s.claimError != nil {
			return storage.PushReservation{}, s.claimError
		}
	}
	if id != s.claim {
		return storage.PushReservation{}, storage.ErrInvalidTenantResource
	}
	return storage.PushReservation{ID: id, Targets: []storage.PushTarget{{TenantPushAttempt: s.attempt, RetryLimit: b.RetryLimit}}}, nil
}

func (s *fakeTenantPushStore) FinalizeTenantJobDispatch(context.Context, uuid.UUID, string) error {
	s.finalized++
	return nil
}

func (s *fakeTenantPushStore) CheckTenantPushRecipient(_ context.Context, _ model.PushBatch, _ storage.PushTarget) (storage.TenantPushAttempt, error) {
	s.checkCalls++
	if s.checkCalls <= len(s.checkErrors) {
		return storage.TenantPushAttempt{}, s.checkErrors[s.checkCalls-1]
	}

	current := s.attempt
	if s.admittedVersion > 0 {
		current.RegistrationVersion = s.admittedVersion
	}
	return current, nil
}

func (s *fakeTenantPushStore) CheckpointTenantPush(ctx context.Context, b model.PushBatch, id uuid.UUID, results []storage.PushResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.Generation != 7 || id != s.claim || len(results) != 1 {
		return storage.ErrInvalidTenantResource
	}
	s.writeCalls++
	s.written = results[0]
	if s.writeCalls == 1 {
		return s.writeError
	}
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

func newTenantPushWorkerFixture() (model.PushBatch, *fakeTenantPushStore) {
	tenant := uuid.New()
	b := model.PushBatch{Job: model.JobItem{TenantID: tenant, ID: uuid.NewString(), Payload: &model.NotificationPayload{Title: "Test"}}}
	s := &fakeTenantPushStore{attempt: storage.TenantPushAttempt{Token: "token", ProviderRef: model.ProviderRef{TenantID: tenant, RouteID: uuid.New()}, Platform: model.APNS, CredentialVersion: 1}, renew: func() bool { return true }}
	return b, s
}

func (s *fakeTenantPushStore) run(t *testing.T, b model.PushBatch, routes *fakeTenantPushRoutes) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := FanoutTenantPush(ctx, s, 500, 50, b, func(_ context.Context, task PushTask) error {
		DispatchTenantPush(s, routes, task)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if s.finalized != 1 {
		t.Fatal("missing completion")
	}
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
			store.run(t, task, routes)
			if store.claimCalls != 2 || store.writeCalls != 2 || routes.calls != 1 || store.written.Status != model.DeliveryStatusSuccess {
				t.Fatalf("reservations=%d checkpoints=%d sends=%d result=%v", store.claimCalls, store.writeCalls, routes.calls, store.written)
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
		{"preflight canceled", model.SafeProviderError(context.Canceled), model.DeliveryStatusFailed, model.TenantPushReasonProviderUnavailable},
		{"transient provider refusal", model.ErrProviderTransientRefusal, model.DeliveryStatusFailed, model.TenantPushReasonProviderUnavailable},
		{"permanent provider refusal", model.ErrProviderFailed, model.DeliveryStatusFailed, model.TenantPushReasonProviderRejected},
		{"provider outcome unknown", model.ErrProviderOutcomeUnknown, model.DeliveryStatusUnknown, model.TenantPushReasonDeliveryUnknown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task, store := newTenantPushWorkerFixture()
			routes := &fakeTenantPushRoutes{err: tt.err}
			store.run(t, task, routes)
			if store.written.Status != tt.status || store.written.Reason != tt.reason || store.written.RetryAt != nil || routes.calls != 1 {
				t.Fatalf("outcome %+v, calls %d", store.written, routes.calls)
			}
		})
	}
}

func TestDispatchTenantPushInvalidationUsesAdmissionVersion(t *testing.T) {
	b, s := newTenantPushWorkerFixture()
	s.admittedVersion = 4
	now := time.Now()
	s.run(t, b, &fakeTenantPushRoutes{err: &model.TokenInvalidSince{Time: now}})
	if s.written.AdmittedVersion != 4 || s.written.InvalidSince == nil || !s.written.InvalidSince.Equal(now) || s.written.Reason != model.TenantPushReasonInvalidRegistration {
		t.Fatalf("invalidation %+v", s.written)
	}
}

func TestDurablePushRetryBudget(t *testing.T) {
	due := time.Now().Add(20 * time.Minute)
	for _, tc := range []struct {
		err      error
		attempts int
		want     model.DeliveryStatus
	}{
		{&model.ProviderRetryAfter{Time: due}, 0, model.DeliveryStatusPending},
		{model.ErrProviderUnavailable, 0, model.DeliveryStatusPending},
		{model.ErrProviderUnavailable, 1, model.DeliveryStatusFailed},
		{model.ErrProviderOutcomeUnknown, 0, model.DeliveryStatusUnknown},
		{model.ErrProviderAuthorization, 0, model.DeliveryStatusFailed},
	} {
		r := pushResult(storage.PushTarget{RetryLimit: 1, Attempts: tc.attempts}, tc.err, 1)
		if r.Status != tc.want || (r.RetryAt != nil) != (tc.want == model.DeliveryStatusPending) {
			t.Fatalf("result %+v for %v", r, tc.err)
		}
		if errors.Is(tc.err, model.ErrProviderTransientRefusal) && r.RetryAt.Before(due) {
			t.Fatalf("early retry %+v", r)
		}
	}
}

func TestDispatchTenantPushRetriesAdmissionBeforeSending(t *testing.T) {
	for _, last := range []error{nil, storage.ErrTenantPushRecipientStale, storage.ErrTenantPushExpired} {
		b, s := newTenantPushWorkerFixture()
		s.checkErrors = []error{&pq.Error{Code: "53300"}, context.DeadlineExceeded}
		expected, calls := model.DeliveryStatusSuccess, 1
		if last != nil {
			s.checkErrors = append(s.checkErrors, last)
			expected, calls = model.DeliveryStatusSkipped, 0
		}
		routes := &fakeTenantPushRoutes{}
		s.run(t, b, routes)
		if routes.calls != calls || s.checkCalls != 3 || s.written.Status != expected {
			t.Fatalf("admission %v calls %d checks %d result %+v", last, routes.calls, s.checkCalls, s.written)
		}
	}
}

func TestPlanTenantPushPublicationFailuresStayRecoverable(t *testing.T) {
	b, s := newTenantPushWorkerFixture()
	failure := errors.New("publication failed")
	for _, fail := range []int{2, 3} {
		err := PlanTenantPush(t.Context(), s, b.Job, func(_ context.Context, batch model.PushBatch) error {
			if batch.Job.Payload.Data["notification_id"] != b.Job.ID || batch.RouteVersions[uuid.Nil] != 3 || batch.EstimatedMembers != 500 {
				t.Fatalf("batch %+v", batch)
			}
			if batch.Ordinal == fail {
				return failure
			}
			return nil
		})
		if !errors.Is(err, failure) || !errors.Is(err, ErrTenantPushPublication) || b.Job.Payload.Data != nil {
			t.Fatalf("offer %v", err)
		}
	}
}

func TestBatchRecordsPersistentScanError(t *testing.T) {
	b, s := newTenantPushWorkerFixture()
	s.claimError = &pq.Error{Code: "23514"}
	if err := FanoutTenantPush(t.Context(), s, 1, 1, b, nil); !errors.Is(err, s.claimError) || s.failedGeneration != 7 {
		t.Fatalf("failure %v generation %d", err, s.failedGeneration)
	}
}

func TestBatchRenewsWhileBackpressuredAndStopsOnLeaseLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	tasks := pipeline.NewMemoryPipeline[string](0)
	renewals := 0
	store := &fakeTenantPushStore{
		renewErr: driver.ErrBadConn,
		renew: func() bool {
			renewals++
			return renewals == 1
		},
	}
	err := scanPushBatch(ctx, store, model.PushBatch{}, 1, 1, 450*time.Millisecond, func(ctx context.Context, task PushTask) error {
		return tasks.Submit(ctx, task.Target.Token)
	})
	if !errors.Is(err, context.Canceled) || renewals != 2 {
		t.Fatalf("blocked offer ended with error=%v after %d renewals", err, renewals)
	}
}

func TestFanoutRecoversReservationAfterLostCommitReply(t *testing.T) {
	b, s := newTenantPushWorkerFixture()
	s.claimError = driver.ErrBadConn
	routes := &fakeTenantPushRoutes{}
	s.run(t, b, routes)
	if s.claimCalls != 2 || routes.calls != 1 || s.writeCalls != 1 || s.written.Status != model.DeliveryStatusSuccess {
		t.Fatalf("store %+v sends %d", s, routes.calls)
	}
}

func TestShutdownDrainsKnownPushResultAfterLostReply(t *testing.T) {
	b, s := newTenantPushWorkerFixture()
	s.writeError = driver.ErrBadConn
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	routes := &fakeTenantPushRoutes{}
	err := FanoutTenantPush(ctx, s, 500, 50, b, func(_ context.Context, task PushTask) error {
		DispatchTenantPush(s, routes, task)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || routes.calls != 1 || s.writeCalls != 2 || s.written.Status != model.DeliveryStatusSuccess {
		t.Fatalf("shutdown %v sends %d writes %d result %v", err, routes.calls, s.writeCalls, s.written)
	}
}

func TestShutdownWaitsForInflightPush(t *testing.T) {
	b, s := newTenantPushWorkerFixture()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := FanoutTenantPush(ctx, s, 500, 50, b, func(_ context.Context, task PushTask) error {
		cancel()
		go func() {
			<-task.lease.Done()
			time.Sleep(10 * time.Millisecond)
			task.results <- storage.PushResult{Slot: task.Target.Slot, Status: model.DeliveryStatusSuccess}
		}()
		return nil
	})
	if !errors.Is(err, context.Canceled) || s.writeCalls != 1 || s.written.Status != model.DeliveryStatusSuccess {
		t.Fatalf("late result %v %v", err, s.written)
	}
}
