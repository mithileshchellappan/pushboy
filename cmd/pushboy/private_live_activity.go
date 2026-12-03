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

func startPrivateLiveActivity(ctx context.Context, cfg *config.Config, store *storage.PostgresStore, routes *dispatch.TenantChannelRouter) ([]drainStage, func()) {
	jobs := pipeline.NewMemoryPipeline[model.LAJobItem](cfg.LAJobQueueSize)
	tasks := pipeline.NewMemoryPipeline[model.LASendTask](cfg.LATaskQueueSize)
	pending := scheduler.NewPrivateLiveActivity(store, jobs)

	var masters, senders, polling sync.WaitGroup
	for range cfg.LAWorkerCount {
		master := workers.NewMaster(jobs, tasks, func(ctx context.Context, job model.LAJobItem, emit func(context.Context, model.LASendTask) error) error {
			defer pending.FanoutComplete(job.DispatchID)
			return workers.FanoutPrivateLA(ctx, store, job, cfg.BatchSize, func(ctx context.Context, task model.LASendTask) error {
				pending.TaskQueued(job.DispatchID)
				err := emit(ctx, task)
				if err != nil {
					pending.TaskComplete(job.DispatchID)
				}
				return err
			})
		})
		masters.Add(1)
		go func() {
			defer masters.Done()
			master.Start(ctx)
		}()
	}
	for range cfg.LASenderCount {
		sender := workers.NewSender[model.LASendTask, model.LASendOutcome](tasks, nil, func(ctx context.Context, task model.LASendTask) error {
			defer pending.TaskComplete(task.LAJob.DispatchID)
			return workers.DispatchPrivateLA(ctx, store, routes, task, cfg.MaxRetryNotification)
		})
		senders.Add(1)
		go func() {
			defer senders.Done()
			sender.Start(ctx)
		}()
	}
	pollCtx, stopPoll := context.WithCancel(ctx)
	polling.Add(1)
	go func() {
		defer polling.Done()
		pending.Run(pollCtx)
	}()
	return []drainStage{
			{name: "Live Activity job pipeline", pipe: jobs, workers: &masters},
			{name: "Live Activity task pipeline", pipe: tasks, workers: &senders},
		}, func() {
			stopPoll()
			polling.Wait()
		}
}
