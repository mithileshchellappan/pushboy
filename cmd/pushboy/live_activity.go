package main

import (
	"context"
	"sync"

	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/scheduler"
	"github.com/mithileshchellappan/pushboy/internal/storage"
	"github.com/mithileshchellappan/pushboy/internal/workers"
)

func startPrivateLiveActivity(ctx context.Context, cfg *config.Config, store *storage.PostgresStore, routes *dispatch.TenantChannelRouter) (pipeline.Pipeline[model.LAJobItem], []drainStage, func()) {
	jobs := pipeline.NewMemoryPipeline[model.LAJobItem](cfg.LAJobQueueSize)
	tasks := pipeline.NewMemoryPipeline[model.LASendTask](cfg.LATaskQueueSize)
	pending := scheduler.NewPrivateLiveActivity(store, jobs)

	var masters, senders, polling sync.WaitGroup
	for range cfg.LAWorkerCount {
		master := workers.NewMaster(jobs, tasks, func(ctx context.Context, job model.LAJobItem, emit func(context.Context, model.LASendTask) error) error {
			return workers.FanoutPrivateLA(ctx, store, job, cfg.BatchSize, func(ctx context.Context, task model.LASendTask) error {
				pending.TaskQueued(job.DispatchID)
				err := emit(ctx, task)
				if err != nil {
					pending.TaskComplete(job.DispatchID)
				}
				return err
			})
		})
		master.SetOnSettled(func(job model.LAJobItem) {
			pending.FanoutComplete(job.DispatchID)
		})
		masters.Add(1)
		go func(m workers.MasterWorker[model.LAJobItem, model.LASendTask]) {
			defer masters.Done()
			m.Start(ctx)
		}(master)
	}
	for range cfg.LASenderCount {
		sender := workers.NewSender(tasks, func(ctx context.Context, task model.LASendTask) error {
			return workers.DispatchPrivateLA(ctx, store, routes, task, cfg.MaxRetryNotification)
		})
		sender.SetOnSettled(func(task model.LASendTask) {
			if task.LAJob != nil {
				pending.TaskComplete(task.LAJob.DispatchID)
			}
		})
		senders.Add(1)
		go func(s workers.SenderWorker[model.LASendTask]) {
			defer senders.Done()
			s.Start(ctx)
		}(sender)
	}
	pollCtx, stopPoll := context.WithCancel(ctx)
	polling.Add(1)
	go func() {
		defer polling.Done()
		pending.Run(pollCtx)
	}()
	return pending.WrapJobPipeline(jobs), []drainStage{
			{name: "Live Activity job pipeline", pipe: jobs, workers: &masters},
			{name: "Live Activity task pipeline", pipe: tasks, workers: &senders},
		}, func() {
			stopPoll()
			polling.Wait()
		}
}
