package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	_ "github.com/joho/godotenv/autoload"

	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/providerhttp"
	"github.com/mithileshchellappan/pushboy/internal/scheduler"
	"github.com/mithileshchellappan/pushboy/internal/server"
	"github.com/mithileshchellappan/pushboy/internal/service"
	"github.com/mithileshchellappan/pushboy/internal/storage"
	"github.com/mithileshchellappan/pushboy/internal/workers"
)

var (
	version  = "dev"
	revision = "unknown"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("pushboy %s (%s)\n", version, revision)
		return
	}

	upgrade := len(os.Args) == 2 && os.Args[1] == "migrate"
	bootstrap := len(os.Args) == 3 && os.Args[1] == "bootstrap"
	backfill := len(os.Args) == 4 && os.Args[1] == "backfill-registrations"
	adminCommand := len(os.Args) == 5 && os.Args[1] == "bootstrap-operator" ||
		len(os.Args) == 4 && os.Args[1] == "revoke-operator-membership" ||
		len(os.Args) == 3 && os.Args[1] == "rotate-operator-credential"
	if len(os.Args) > 1 && !upgrade && !bootstrap && !backfill && !adminCommand {
		fmt.Fprintln(os.Stderr, `usage: pushboy [migrate | bootstrap <app-name> | backfill-registrations <tenant-uuid> <mapping.csv> | --version]
       pushboy bootstrap-operator <operator-name> <tenant-uuid> <admin|viewer>
       pushboy revoke-operator-membership <operator-name> <tenant-uuid>
       pushboy rotate-operator-credential <operator-name>`)
		os.Exit(2)
	}
	if backfill {
		if err := runRegistrationBackfill(os.Args[2], os.Args[3]); err != nil {
			log.Fatalf("backfill-registrations: %v", err)
		}
		return
	}

	cfg := config.Load()
	store, err := storage.OpenPostgresStore(cfg.DatabaseURL, upgrade, cfg.DatabaseMaxOpenConns)
	if err != nil {
		log.Fatal(err)
	}
	if upgrade || bootstrap || adminCommand {
		defer func() {
			if err := store.Close(); err != nil {
				log.Print("error closing database")
			}
		}()
		if upgrade {
			return
		}
		signal.Ignore(syscall.SIGPIPE)
		if adminCommand {
			if err := runAdminOperatorCommand(context.Background(), store, os.Stdout, os.Args[1:]); err != nil {
				log.Fatalf("%s: %v", os.Args[1], err)
			}
			return
		}
		err = store.BootstrapTenant(context.Background(), os.Args[2], func(tenant storage.Tenant, key string) error {
			_, err := fmt.Fprintf(os.Stdout, "tenant_id: %s\nserver_key: %s\n", tenant.ID, key)
			return err
		})
		if err != nil {
			log.Fatalf("bootstrap: %v", err)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	workerCtx, workerStop := context.WithCancel(context.Background())
	defer workerStop()

	tenantProviders, err := initTenantProviderStore(store, cfg)
	if err != nil {
		_ = store.Close()
		log.Fatalf("Invalid tenant provider encryption configuration: %v", err)
	}
	tenantRoutes := dispatch.NewTenantChannelRouter(tenantProviders, cfg)

	jobPipeline := newPushJobPipeline(ctx, cfg.JobQueueSize, cfg.WorkerCount, store.RecordTenantPushFanoutFailure)
	batchPipeline := newPushBatchPipeline(cfg.JobQueueSize, cfg.WorkerCount)
	taskPipeline := newPushTaskPipeline(cfg.TaskQueueSize, cfg.SenderCount)
	dlqPipeline := pipeline.NewMemoryPipeline[model.SendOutcome](cfg.DLQQueueSize)

	if os.Getenv("PUSHBOY_PERF") == "1" {
		var planner, scanner, sender, provider timing
		jobPipeline.ObserveWait = planner.observe
		batchPipeline.ObserveWait = scanner.observe
		taskPipeline.ObserveWait = sender.observe
		providerhttp.ObserveResponse = provider.observe
		defer func() { reportPerformance(store.PoolStats(), &planner, &scanner, &sender, &provider) }()
	}

	pushScheduler := scheduler.New(store, jobPipeline, 10)
	pushScheduler.SetClaimTimeout(scheduler.ClaimTimeoutForOutcomeFlush(cfg.OutcomeFlushSeconds))
	scheduledJobs := pushScheduler.JobPipeline()
	httpServer := server.New(store, scheduledJobs, service.NewTenantLAChannels(store, tenantRoutes), tenantProviders)
	httpServer.OnPushScheduled = pushScheduler.NotifyScheduledPush
	if err := httpServer.EnableAdmin(cfg.AdminOrigin); err != nil {
		_ = store.Close()
		log.Fatal(err)
	}
	pushScheduler.Start(workerCtx)

	var masterWg, scannerWg, senderWg sync.WaitGroup

	master := workers.NewMaster(jobPipeline, batchPipeline, func(ctx context.Context, job model.JobItem, emit func(context.Context, model.PushBatch) error) error {
		return workers.PlanTenantPush(ctx, store, job, trackPushBatch(pushScheduler, emit))
	})
	master.SetOnStart(func(job model.JobItem) {
		pushScheduler.FanoutStarted(job.ID)
	})
	master.SetOnSettled(func(job model.JobItem) {
		pushScheduler.FanoutComplete(job.ID)
	})
	masterWg.Add(1)
	go func() {
		defer masterWg.Done()
		master.StartShared(workerCtx, cfg.WorkerCount+1)
	}()

	scanner := workers.NewMaster(batchPipeline, taskPipeline, func(ctx context.Context, batch model.PushBatch, emit func(context.Context, model.SendTask) error) error {
		return workers.FanoutTenantPush(ctx, store, cfg.BatchSize, batch, trackPushTask(pushScheduler, batch.Job.ID, emit))
	})
	scanner.SetOnStart(pushScheduler.BatchDequeued)
	scanner.SetOnSettled(func(batch model.PushBatch) {
		pushScheduler.TaskComplete(batch.Job.ID)
	})
	scannerWg.Add(1)
	go func() {
		defer scannerWg.Done()
		scanner.StartShared(workerCtx, cfg.WorkerCount+1)
	}()

	for range cfg.SenderCount {
		senderWg.Add(1)
		sender := workers.NewSender(taskPipeline, func(ctx context.Context, task model.SendTask) error {
			return workers.DispatchTenantPush(ctx, store, tenantRoutes, task, dlqPipeline)
		})
		sender.SetOnSettled(func(task model.SendTask) {
			if task.Job != nil {
				pushScheduler.TaskComplete(task.Job.ID)
			}
		})
		go func() {
			defer senderWg.Done()
			sender.Start(workerCtx)
		}()
	}

	outcomeWorker := workers.NewPushOutcomeWorker(store, dlqPipeline, cfg.OutcomeBatchSize, cfg.OutcomeFlushSeconds)
	var outcomeWg sync.WaitGroup
	outcomeWg.Add(1)
	go func(o workers.OutcomeWorker[model.SendOutcome]) {
		defer outcomeWg.Done()
		o.Start(workerCtx)
	}(outcomeWorker)

	laJobPipeline, laStages, stopLAScheduler := startPrivateLiveActivity(workerCtx, cfg, store, tenantRoutes)
	handoffRelay := scheduler.NewHandoffRelay(store, scheduledJobs, laJobPipeline)
	handoffRelay.Start(workerCtx)

	go func() {
		if err := httpServer.Start(cfg.ServerPort); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Could not start server: %v", err)
		}
	}()
	<-ctx.Done()

	log.Println("Shutdown signal received, stopping app")

	shutdownTimeout := time.Duration(cfg.ShutdownTimeoutSecs) * time.Second
	httpShutdownCtx, httpShutdownCancel := newShutdownPhaseContext(shutdownTimeout)

	if err := httpServer.Shutdown(httpShutdownCtx); err != nil {
		log.Printf("HTTP server shutdown error: %v", err)
	}
	httpShutdownCancel()

	if shutdownWorkers(
		shutdownTimeout,
		workerStop,
		func() {
			handoffRelay.Stop()
			pushScheduler.Stop()
			stopLAScheduler()
		},
		append([]drainStage{
			{name: "job pipeline", pipe: jobPipeline, workers: &masterWg},
			{name: "batch pipeline", pipe: batchPipeline, workers: &scannerWg},
			{name: "task pipeline", pipe: taskPipeline, workers: &senderWg},
			{name: "outcome pipeline", pipe: dlqPipeline, workers: &outcomeWg},
		}, laStages...),
		store.Close,
	) {
		log.Printf("Gracefully Shutdown all workers.")
	}

	log.Println("Pushboy exiting. See ya!")
}

func trackPushBatch(sched *scheduler.Scheduler, emit func(context.Context, model.PushBatch) error) func(context.Context, model.PushBatch) error {
	return func(ctx context.Context, batch model.PushBatch) error {
		if !sched.TryQueueBatch(batch) {
			return nil
		}
		if err := emit(ctx, batch); err != nil {
			sched.BatchDequeued(batch)
			sched.TaskComplete(batch.Job.ID)
			return err
		}
		return nil
	}
}

func trackPushTask(sched *scheduler.Scheduler, jobID string, emit func(context.Context, model.SendTask) error) func(context.Context, model.SendTask) error {
	return func(ctx context.Context, item model.SendTask) error {
		sched.TaskQueued(jobID)
		if err := emit(ctx, item); err != nil {
			sched.TaskComplete(jobID)
			return err
		}
		return nil
	}
}

func newPushBatchPipeline(size, readers int) *pipeline.TenantPipeline[model.PushBatch] {
	return pipeline.NewTenantPipeline(size, readers, func(batch model.PushBatch) uuid.UUID {
		return batch.Job.TenantID
	}, nil)
}

func newPushTaskPipeline(size, readers int) *pipeline.TenantPipeline[model.SendTask] {
	return pipeline.NewTenantPipeline(size, readers, func(task model.SendTask) uuid.UUID {
		return task.Job.TenantID
	}, nil)
}

func newPushJobPipeline(shutdownCtx context.Context, size, readers int, recordFailure func(context.Context, uuid.UUID, string) error) *pipeline.TenantPipeline[model.JobItem] {
	return pipeline.NewTenantPipeline(size, readers, func(job model.JobItem) uuid.UUID {
		return job.TenantID
	}, func(nackCtx context.Context, letter pipeline.DeadLetter[model.JobItem]) {
		if nackCtx.Err() != nil || shutdownCtx.Err() != nil || errors.Is(letter.Cause, workers.ErrTenantPushPublication) {
			return
		}
		failCtx, cancel := context.WithTimeout(shutdownCtx, 5*time.Second)
		defer cancel()
		job := letter.Item
		if err := recordFailure(failCtx, job.TenantID, job.ID); err != nil {
			log.Printf("Record push fanout failure (job=%s attempts=%d): %v", job.ID, letter.Attempts, err)
		}
	})
}

func initTenantProviderStore(store *storage.PostgresStore, cfg *config.Config) (*storage.TenantProviderStore, error) {
	providers, err := storage.NewTenantProviderStore(store, cfg.ProviderEncryptionActiveKeyID, cfg.ProviderEncryptionKeys)
	if err != nil && (cfg.ProviderEncryptionActiveKeyID != "" || cfg.ProviderEncryptionKeys != "") {
		return nil, err
	}
	return providers, nil
}
