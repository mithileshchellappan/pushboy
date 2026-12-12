package workers

import (
	"container/list"
	"context"
	"errors"
	"log"

	"github.com/google/uuid"

	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
)

type pushProgress interface {
	FanoutStarted(string)
	FanoutComplete(string)
	TaskQueued(string)
	TaskComplete(string)
}

type PushDispatcher struct {
	fanout  *PushFanout
	tracker pushProgress
	ready   chan *pushPage
	settled chan uuid.UUID
}

type pushPage struct {
	job  *model.JobItem
	ids  []string
	emit func(context.Context, model.SendTask) error
	done chan error
}

type pushTenant struct {
	pages list.List
	busy  int
}

func NewPushDispatcher(fanout *PushFanout, tracker pushProgress, senders int) *PushDispatcher {
	return &PushDispatcher{fanout: fanout, tracker: tracker, ready: make(chan *pushPage), settled: make(chan uuid.UUID, senders)}
}

func (d *PushDispatcher) TaskComplete(task model.SendTask) {
	d.tracker.TaskComplete(task.Job.ID)
	// Outstanding tasks never exceed this buffer, including during shutdown.
	d.settled <- task.Job.TenantID
}

func (d *PushDispatcher) runJob(ctx context.Context, job model.JobItem, emit func(context.Context, model.SendTask) error) error {
	return d.fanout.Run(ctx, job, func(ctx context.Context, j *model.JobItem, ids []string) error {
		page := &pushPage{job: j, ids: ids, emit: emit, done: make(chan error, 1)}
		select {
		case d.ready <- page:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-page.done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	})
}

func (d *PushDispatcher) Start(ctx context.Context, jobs pipeline.Pipeline[model.JobItem], tasks pipeline.Pipeline[model.SendTask], maxJobs int) {
	master := NewMaster(jobs, tasks, d.runJob)
	master.SetOnStart(func(j model.JobItem) { d.tracker.FanoutStarted(j.ID) })
	master.SetOnSettled(func(j model.JobItem) { d.tracker.FanoutComplete(j.ID) })
	go d.admit(ctx, &master, max(maxJobs, 2*cap(d.fanout.readers)))
	d.dispatch(ctx)
}

func (d *PushDispatcher) admit(ctx context.Context, master *MasterWorker[model.JobItem, model.SendTask], limit int) {
	defer close(d.ready)
	finished := make(chan uuid.UUID, limit+1)
	tenants := make(map[uuid.UUID]int)
	active := 0
	wait := func() {
		id := <-finished
		active--
		tenants[id]--
		if tenants[id] == 0 {
			delete(tenants, id)
		}
	}
	for {
		if active > limit {
			wait()
		}
		delivery, err := master.jobPipeline.Receive(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, pipeline.ErrClosed) {
				break
			}
			log.Printf("Receive push job: %v", err)
			continue
		}
		id := delivery.Get().TenantID
		// Only a tenant without an active job can borrow the extra fanout slot.
		if active == limit && tenants[id] != 0 {
			wait()
		}
		active++
		tenants[id]++
		go func() {
			master.handle(ctx, delivery)
			finished <- id
		}()
	}
	for active > 0 {
		wait()
	}
}

func (d *PushDispatcher) dispatch(ctx context.Context) {
	var ready list.List
	tenants := make(map[uuid.UUID]*pushTenant)
	busy := 0
	next := make(chan struct{})
	close(next)
	for {
		var send <-chan struct{}
		if busy < cap(d.settled) && ready.Len() != 0 && ctx.Err() == nil {
			send = next
		}
		select {
		case p, ok := <-d.ready:
			if !ok {
				return
			}
			id := p.job.TenantID
			tenant := tenants[id]
			if tenant == nil {
				tenant = &pushTenant{}
				tenants[id] = tenant
			}
			if tenant.pages.Len() == 0 {
				ready.PushBack(tenant)
			}
			tenant.pages.PushBack(p)
		case id := <-d.settled:
			busy--
			t := tenants[id]
			t.busy--
			if t.busy == 0 && t.pages.Len() == 0 {
				delete(tenants, id)
			}
		case <-send:
			e := ready.Front()
			// A tenant can borrow unused senders when every ready tenant is at its share.
			for range ready.Len() {
				if e.Value.(*pushTenant).busy*len(tenants) < cap(d.settled) {
					break
				}
				ready.MoveToBack(e)
				e = ready.Front()
			}
			t := e.Value.(*pushTenant)
			item := t.pages.Front()
			p := item.Value.(*pushPage)
			task := model.SendTask{Job: p.job, Target: model.SendTarget{ReceiptID: p.ids[0]}}
			d.tracker.TaskQueued(p.job.ID)
			err := p.emit(ctx, task)
			if err != nil {
				d.tracker.TaskComplete(p.job.ID)
			} else {
				busy++
				t.busy++
			}
			p.ids = p.ids[1:]
			if err != nil || len(p.ids) == 0 {
				t.pages.Remove(item)
				p.done <- err
			} else {
				t.pages.MoveToBack(item)
			}
			if t.pages.Len() == 0 {
				ready.Remove(e)
				if t.busy == 0 {
					delete(tenants, p.job.TenantID)
				}
			} else {
				ready.MoveToBack(e)
			}
		}
	}
}
