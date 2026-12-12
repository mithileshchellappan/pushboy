package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestPushJobsRotateTenantsAndKeepSubmissionOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := NewPushJobs(4, 1, MemoryOptions[model.JobItem]{})
	a, b := uuid.New(), uuid.New()
	for _, job := range []model.JobItem{
		{ID: "a1", TenantID: a}, {ID: "a2", TenantID: a},
		{ID: "b1", TenantID: b}, {ID: "b2", TenantID: b},
	} {
		if err := q.Submit(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a1", "b1", "a2", "b2"} {
		d, err := q.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if d.ID() != want || d.Get().ID != want {
			t.Fatalf("received %q, want %q", d.ID(), want)
		}
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		q.Complete(d.Get().TenantID)
	}
	if _, err := q.Receive(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("receive after drain: %v", err)
	}
	if q.pending != 0 || q.active != 0 || len(q.tenants) != 0 {
		t.Fatal("retained finished tenants")
	}
}

func TestPushJobsRetryAdmissionBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := NewPushJobs(1, 1, MemoryOptions[model.JobItem]{})
	a := uuid.New()
	submit := func(id string, tenant uuid.UUID) {
		t.Helper()
		if err := q.Submit(ctx, model.JobItem{ID: id, TenantID: tenant}); err != nil {
			t.Fatalf("submit %s: %v", id, err)
		}
	}
	take := func() Delivery[model.JobItem] {
		t.Helper()
		d, err := q.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	submit("a1", a)
	first := take()
	submit("a2", a)
	second := take()
	submit("a3", a)
	for attempt := 2; attempt <= 3; attempt++ {
		other := make(chan error, 1)
		go func() { other <- q.Submit(ctx, model.JobItem{ID: "b", TenantID: uuid.New()}) }()
		third := take()
		if err := <-other; err != nil || third.ID() != "b" {
			t.Fatalf("direct handoff at capacity: %q, %v", third.ID(), err)
		}
		for _, d := range []Delivery[model.JobItem]{first, second, third} {
			if ok, err := d.Nack(ctx, errors.New("temporary")); err != nil || !ok {
				t.Fatalf("retry %q: %t, %v", d.ID(), ok, err)
			}
		}
		if q.active != 0 || q.pending != 4 {
			t.Fatalf("after requeue: %d active, %d pending", q.active, q.pending)
		}
		first = take()
		b := take()
		if first.Attempt() != attempt || b.ID() != "b" || b.Attempt() != 2 {
			t.Fatalf("wrong retry order: %q, %q", first.ID(), b.ID())
		}
		pending := make(chan Delivery[model.JobItem], 1)
		go func() { d, _ := q.Receive(ctx); pending <- d }()
		blocked, stop := context.WithTimeout(ctx, 20*time.Millisecond)
		err := q.Submit(blocked, model.JobItem{ID: "overflow", TenantID: uuid.New()})
		stop()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("admitted above total budget: %v", err)
		}
		q.Complete(b.Get().TenantID)
		second = <-pending
		if second == nil || second.Attempt() != attempt || first.ID() == second.ID() {
			t.Fatalf("missing second retry: %v", second)
		}
	}
	q.Complete(a)
	q.Complete(a)
	if d := take(); d.ID() != "a3" {
		t.Fatalf("queued job after retry: %q", d.ID())
	}
	q.Complete(a)
}

func TestPushJobsDirectHandoffAndClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	q := NewPushJobs(0, 1, MemoryOptions[model.JobItem]{})
	job := model.JobItem{ID: "push", TenantID: uuid.New()}
	result := make(chan error, 1)
	go func() { result <- q.Submit(ctx, job) }()
	d, err := q.Receive(ctx)
	if err != nil || d.ID() != job.ID {
		t.Fatalf("direct handoff: %v, %v", d, err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	q.Complete(job.TenantID)
	go func() { result <- q.Submit(ctx, job) }()
	if err := q.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, ErrClosed) {
		t.Fatalf("submit on close: %v", err)
	}
}
