package workers

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

type pushTracking struct {
	started, finished, queued, completed atomic.Int64
}

func (p *pushTracking) FanoutStarted(string)  { p.started.Add(1) }
func (p *pushTracking) FanoutComplete(string) { p.finished.Add(1) }
func (p *pushTracking) TaskQueued(string)     { p.queued.Add(1) }
func (p *pushTracking) TaskComplete(string)   { p.completed.Add(1) }

func TestPushDispatcherTurns(t *testing.T) {
	for _, tc := range []struct {
		name  string
		slots int
		want  []string
	}{
		{"rotate tenants then jobs", 1, []string{"a1", "b", "a2", "b", "a1", "a2"}},
		{"late tenant gets available slots while three sends stay busy", 4, []string{"b", "b", "a1", "a2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			d := NewPushDispatcher(nil, &pushTracking{}, tc.slots)
			tasks := pipeline.NewMemoryPipeline[model.SendTask](20)
			stopped := make(chan struct{})
			go func() { d.dispatch(ctx); close(stopped) }()
			defer func() { cancel(); close(d.ready); <-stopped }()
			offer := func(tenant uuid.UUID, job string, n int) {
				t.Helper()
				page := &pushPage{job: &model.JobItem{ID: job, TenantID: tenant}, ids: make([]string, n), emit: tasks.Submit, done: make(chan error, 1)}
				select {
				case d.ready <- page:
				case <-ctx.Done():
					t.Fatal("failed to admit a ready page")
				}
			}
			take := func(want string) model.SendTask {
				t.Helper()
				item, err := tasks.Receive(ctx)
				if err != nil {
					t.Fatal(err)
				}
				task := item.Get()
				if task.Job.ID != want {
					t.Fatalf("received %q, want %q", task.Job.ID, want)
				}
				return task
			}
			tenant := uuid.New()
			offer(tenant, "a1", 16)
			var task model.SendTask
			for range tc.slots {
				task = take("a1")
			}
			offer(tenant, "a2", 16)
			offer(uuid.New(), "b", 2)
			for _, want := range tc.want {
				d.TaskComplete(task)
				task = take(want)
			}
		})
	}
}

type pushPageStore struct {
	reads chan string
	retry atomic.Bool
}

func (s *pushPageStore) AcknowledgeTenantPushJobPublication(context.Context, uuid.UUID, string) error {
	return nil
}
func (s *pushPageStore) GetTenantPushRecipientBatch(ctx context.Context, _ uuid.UUID, job, cursor string, limit int) ([]string, error) {
	if s.retry.Swap(false) {
		return nil, errors.New("first read failed")
	}
	if cursor != "" {
		return nil, nil
	}
	select {
	case s.reads <- job:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return []string{"1", "2", "3"}[:min(limit, 3)], nil
}
func (s *pushPageStore) FinalizeTenantJobDispatch(context.Context, uuid.UUID, string) error {
	return nil
}

func TestPushDispatcherReleasesReadersAndDrains(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	const n = 12
	store := &pushPageStore{reads: make(chan string, n)}
	store.retry.Store(true)
	tracker := &pushTracking{}
	d := NewPushDispatcher(NewPushFanout(store, 1, 64), tracker, 2)
	jobs := pipeline.NewPushJobs(n, 1, pipeline.MemoryOptions[model.JobItem]{})
	tasks := pipeline.NewMemoryPipeline[model.SendTask](3 * n)
	for i := range n {
		job := model.JobItem{ID: fmt.Sprint(i), TenantID: uuid.New()}
		if err := jobs.Submit(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	stopped := make(chan struct{})
	go func() { d.Start(ctx, jobs, tasks); close(stopped) }()
	loaded := map[string]bool{}
	for range n {
		select {
		case id := <-store.reads:
			loaded[id] = true
		case <-ctx.Done():
			t.Fatalf("only loaded %d ready jobs with two busy senders", len(loaded))
		}
	}
	if len(loaded) != n || tracker.queued.Load() > 2 {
		t.Fatalf("loaded %d, queued %d", len(loaded), tracker.queued.Load())
	}
	if err := jobs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for range 3 * n {
		delivery, err := tasks.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		task := delivery.Get()
		seen[task.Job.ID+"-"+task.Target.ReceiptID] = true
		d.TaskComplete(task)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("job dispatcher did not drain")
	}
	if len(seen) != 3*n || tracker.started.Load() != n || tracker.finished.Load() != n || tracker.queued.Load() != 3*n || tracker.completed.Load() != 3*n {
		t.Fatalf("unique tasks %d, jobs started %d, finished %d, tasks queued %d, completed %d", len(seen), tracker.started.Load(), tracker.finished.Load(), tracker.queued.Load(), tracker.completed.Load())
	}
}

func TestPushDispatcherCancelsBusyJob(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracker := &pushTracking{}
	store := &pushPageStore{reads: make(chan string, 2)}
	d := NewPushDispatcher(NewPushFanout(store, 1, 8), tracker, 1)
	tasks := pipeline.NewMemoryPipeline[model.SendTask](0)
	const capacity = 16
	jobs := pipeline.NewPushJobs(capacity, 1, pipeline.MemoryOptions[model.JobItem]{})
	tenant := uuid.New()
	for i := range capacity {
		if err := jobs.Submit(ctx, model.JobItem{ID: fmt.Sprint(i), TenantID: tenant}); err != nil {
			t.Fatal(err)
		}
	}
	stopped := make(chan struct{})
	go func() { d.Start(ctx, jobs, tasks); close(stopped) }()
	timeout, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	delivery, err := tasks.Receive(timeout)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-store.reads:
		case <-timeout.Done():
			t.Fatal("expected two active jobs before cancellation")
		}
	}
	if err := jobs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation stuck with one outstanding task")
	}
	d.TaskComplete(delivery.Get())
	if tracker.started.Load() != 2 || tracker.finished.Load() != 2 || tracker.queued.Load() != 1 || tracker.completed.Load() != 1 {
		t.Fatal("unbalanced shutdown accounting")
	}
}

func TestPushDispatcherAdmitsNewTenantAtJobLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	store := &pushPageStore{reads: make(chan string, 3)}
	tracker := &pushTracking{}
	d := NewPushDispatcher(NewPushFanout(store, 1, 16), tracker, 1)
	jobs := pipeline.NewPushJobs(1, 1, pipeline.MemoryOptions[model.JobItem]{})
	tasks := pipeline.NewMemoryPipeline[model.SendTask](1)
	stopped := make(chan struct{})
	go func() { d.Start(ctx, jobs, tasks); close(stopped) }()
	defer func() { cancel(); <-stopped }()

	tenant := uuid.New()
	for _, job := range []model.JobItem{
		{ID: "a1", TenantID: tenant},
		{ID: "a2", TenantID: tenant},
		{ID: "b", TenantID: uuid.New()},
	} {
		if err := jobs.Submit(ctx, job); err != nil {
			t.Fatal(err)
		}
		select {
		case id := <-store.reads:
			if id != job.ID {
				t.Fatalf("read %q, want %q", id, job.ID)
			}
		case <-ctx.Done():
			t.Fatalf("job %q stalled behind two unfinished jobs", job.ID)
		}
	}
	if tracker.finished.Load() != 0 || tracker.queued.Load() > 1 {
		t.Fatal("late tenant admission required finishing another job or overfilling the sender")
	}
}

func TestPushDispatcherBypassesDeepTenantBacklog(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	const capacity = 32
	store := &pushPageStore{reads: make(chan string, capacity+3)}
	tracker := &pushTracking{}
	d := NewPushDispatcher(NewPushFanout(store, 1, 64), tracker, 1)
	jobs := pipeline.NewPushJobs(capacity, 1, pipeline.MemoryOptions[model.JobItem]{})
	tasks := pipeline.NewMemoryPipeline[model.SendTask](1)
	stopped := make(chan struct{})
	go func() { d.Start(ctx, jobs, tasks); close(stopped) }()
	defer func() { cancel(); <-stopped }()

	tenant := uuid.New()
	for i := 0; i < capacity+2; i++ {
		job := model.JobItem{ID: fmt.Sprint(i), TenantID: tenant}
		if err := jobs.Submit(ctx, job); err != nil {
			t.Fatalf("submit job %d: %v", i, err)
		}
	}
	if err := jobs.Submit(ctx, model.JobItem{ID: "late", TenantID: uuid.New()}); err != nil {
		t.Fatalf("late tenant blocked by pending jobs: %v", err)
	}
	seen := map[string]bool{}
	for range 3 {
		select {
		case id := <-store.reads:
			seen[id] = true
		case <-ctx.Done():
			t.Fatalf("admitted only %v", seen)
		}
	}
	if !seen["0"] || !seen["1"] || !seen["late"] || tracker.started.Load() != 3 || tracker.queued.Load() > 1 {
		t.Fatalf("admitted %v, %d fanouts, %d sends", seen, tracker.started.Load(), tracker.queued.Load())
	}
	if err := jobs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	completed := map[string]bool{}
	for range 3 * (capacity + 3) {
		delivery, err := tasks.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		task := delivery.Get()
		completed[task.Job.ID+"-"+task.Target.ReceiptID] = true
		d.TaskComplete(task)
	}
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal("dispatcher did not drain pending jobs")
	}
	if len(completed) != 3*(capacity+3) || tracker.finished.Load() != capacity+3 {
		t.Fatalf("%d unique tasks, %d completed jobs", len(completed), tracker.finished.Load())
	}
}
