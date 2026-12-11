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

	jobPipeline := newPushJobPipeline(ctx, cfg.JobQueueSize, store.RecordTenantPushFanoutFailure)
	taskPipeline := pipeline.NewMemoryPipeline[model.SendTask](cfg.TaskQueueSize)
	outcomePipeline := pipeline.NewMemoryPipeline[model.DeliveryReceipt](cfg.OutcomeQueueSize)

	pushScheduler := scheduler.New(store, jobPipeline, 10)
	pushScheduler.SetClaimTimeout(scheduler.ClaimTimeoutForOutcomeFlush(cfg.OutcomeFlushSeconds))
	scheduledJobs := pushScheduler.JobPipeline()
	httpServer := server.New(store, scheduledJobs, service.NewTenantLAChannels(store, tenantRoutes), tenantProviders)
	if err := httpServer.EnableAdmin(cfg.AdminOrigin); err != nil {
		_ = store.Close()
		log.Fatal(err)
	}
	pushScheduler.Start(workerCtx)

	var masterWg sync.WaitGroup
	var senderWg sync.WaitGroup

	for range cfg.WorkerCount {
		masterWg.Add(1)
		master := workers.NewMaster[model.JobItem, model.SendTask](jobPipeline, taskPipeline, func(ctx context.Context,
			job model.JobItem, emit func(context.Context, model.SendTask) error) error {
			return workers.FanoutTenantPush(ctx, store, cfg.BatchSize, job, func(ctx context.Context, task model.SendTask) error {
				pushScheduler.TaskQueued(job.ID)
				if err := emit(ctx, task); err != nil {
					pushScheduler.TaskComplete(job.ID)
					return err
				}
				return nil
			})
		})
		master.SetOnStart(func(job model.JobItem) {
			pushScheduler.FanoutStarted(job.ID)
		})
		master.SetOnSettled(func(job model.JobItem) {
			pushScheduler.FanoutComplete(job.ID)
		})
		go func(m workers.MasterWorker[model.JobItem, model.SendTask]) {
			defer masterWg.Done()
			m.Start(workerCtx)
		}(master)
	}

	for range cfg.SenderCount {
		senderWg.Add(1)
		sender := workers.NewSender(taskPipeline, func(ctx context.Context, task model.SendTask) error {
			return workers.DispatchTenantPush(ctx, store, tenantRoutes, task, outcomePipeline)
		})
		sender.SetOnSettled(func(task model.SendTask) {
			if task.Job != nil {
				pushScheduler.TaskComplete(task.Job.ID)
			}
		})
		go func(m workers.SenderWorker[model.SendTask]) {
			defer senderWg.Done()
			m.Start(workerCtx)
		}(sender)
	}

	outcomeWorker := workers.NewPushOutcomeWorker(store, outcomePipeline, cfg.OutcomeBatchSize, cfg.OutcomeFlushSeconds)
	var outcomeWg sync.WaitGroup
	outcomeWg.Add(1)
	go func(o workers.OutcomeWorker[model.DeliveryReceipt]) {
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

	pushStages := []drainStage{
		{name: "job pipeline", pipe: jobPipeline, workers: &masterWg},
		{name: "task pipeline", pipe: taskPipeline, workers: &senderWg},
		{name: "outcome pipeline", pipe: outcomePipeline, workers: &outcomeWg},
	}
	if shutdownWorkers(
		shutdownTimeout,
		workerStop,
		func() {
			handoffRelay.Stop()
			pushScheduler.Stop()
			stopLAScheduler()
		},
		[][]drainStage{pushStages, laStages},
		store.Close,
	) {
		log.Printf("Gracefully Shutdown all workers.")
	}

	log.Println("Pushboy exiting. See ya!")
}

func newPushJobPipeline(shutdownCtx context.Context, size int, recordFailure func(context.Context, uuid.UUID, string) error) *pipeline.MemoryPipeline[model.JobItem] {
	return pipeline.NewMemoryPipelineWithOptions(size, pipeline.MemoryOptions[model.JobItem]{
		OnDeadLetter: func(nackCtx context.Context, letter pipeline.DeadLetter[model.JobItem]) {
			if nackCtx.Err() != nil || shutdownCtx.Err() != nil || errors.Is(letter.Cause, workers.ErrTenantPushPublicationAcknowledgement) {
				return
			}
			failCtx, cancel := context.WithTimeout(shutdownCtx, 5*time.Second)
			defer cancel()
			job := letter.Item
			if err := recordFailure(failCtx, job.TenantID, job.ID); err != nil {
				log.Printf("Record push fanout failure (job=%s attempts=%d): %v", job.ID, letter.Attempts, err)
			}
		},
	})
}

func initTenantProviderStore(store *storage.PostgresStore, cfg *config.Config) (*storage.TenantProviderStore, error) {
	providers, err := storage.NewTenantProviderStore(store, cfg.ProviderEncryptionActiveKeyID, cfg.ProviderEncryptionKeys)
	if err != nil && (cfg.ProviderEncryptionActiveKeyID != "" || cfg.ProviderEncryptionKeys != "") {
		return nil, err
	}
	return providers, nil
}
