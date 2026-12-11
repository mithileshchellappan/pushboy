package config

import (
	"os"
	"strings"
	"testing"
)

func isolateEnv(t *testing.T) {
	t.Helper()

	previous := os.Environ()
	os.Clearenv()
	t.Cleanup(func() {
		os.Clearenv()
		for _, entry := range previous {
			key, value, ok := strings.Cut(entry, "=")
			if ok {
				_ = os.Setenv(key, value)
			}
		}
	})
}

func TestLoadDefaults(t *testing.T) {
	isolateEnv(t)

	cfg := Load()

	if cfg.ServerPort != ":8080" {
		t.Fatalf("ServerPort = %q, want :8080", cfg.ServerPort)
	}
	if cfg.WorkerCount != 10 || cfg.SenderCount != 2000 || cfg.JobQueueSize != 1000 || cfg.BatchSize != 5000 {
		t.Fatalf("worker defaults = %d/%d/%d/%d", cfg.WorkerCount, cfg.SenderCount, cfg.JobQueueSize, cfg.BatchSize)
	}
	if cfg.TaskQueueSize != 10000 || cfg.OutcomeQueueSize != 50000 {
		t.Fatalf("queue defaults = %d/%d, want 10000/50000", cfg.TaskQueueSize, cfg.OutcomeQueueSize)
	}
	if cfg.OutcomeBatchSize != 1000 || cfg.OutcomeFlushSeconds != 10 {
		t.Fatalf("outcome defaults = %d/%d, want 1000/10", cfg.OutcomeBatchSize, cfg.OutcomeFlushSeconds)
	}
	if cfg.ShutdownTimeoutSecs != 120 {
		t.Fatalf("ShutdownTimeoutSecs = %d, want 120", cfg.ShutdownTimeoutSecs)
	}
	if cfg.LAWorkerCount != 5 || cfg.LASenderCount != 300 {
		t.Fatalf("LA worker counts = %d/%d, want 5/300", cfg.LAWorkerCount, cfg.LASenderCount)
	}
	if cfg.LAJobQueueSize != 1000 || cfg.LATaskQueueSize != 5000 {
		t.Fatalf("LA queue defaults = %d/%d, want 1000/5000", cfg.LAJobQueueSize, cfg.LATaskQueueSize)
	}
	if cfg.APNSClientPool != 8 || cfg.APNSMaxConcurrent != 0 || cfg.LAAPNSClientPool != 8 || cfg.LAAPNSMaxConcurrent != 0 {
		t.Fatalf("APNs lane defaults = %d/%d and %d/%d, want 8/0 for both lanes", cfg.APNSClientPool, cfg.APNSMaxConcurrent, cfg.LAAPNSClientPool, cfg.LAAPNSMaxConcurrent)
	}
	if cfg.FCMClientPool != 4 || cfg.FCMMaxConcurrent != 360 || cfg.LAFCMClientPool != 4 || cfg.LAFCMMaxConcurrent != 360 {
		t.Fatalf("FCM lane defaults = %d/%d and %d/%d, want 4/360 for both lanes", cfg.FCMClientPool, cfg.FCMMaxConcurrent, cfg.LAFCMClientPool, cfg.LAFCMMaxConcurrent)
	}
	if cfg.MaxRetryNotification != 3 {
		t.Fatalf("MaxRetryNotification = %d, want 3", cfg.MaxRetryNotification)
	}
	if cfg.DatabaseURL != "postgres://localhost:5432/pushboy?sslmode=disable" {
		t.Fatalf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if cfg.DatabaseMaxOpenConns != 50 {
		t.Fatalf("DatabaseMaxOpenConns = %d, want 50", cfg.DatabaseMaxOpenConns)
	}
}

func TestLoadEnvOverrides(t *testing.T) {
	isolateEnv(t)
	setEnv(t, map[string]string{
		"SERVER_PORT":                       ":9090",
		"WORKER_COUNT":                      "2",
		"SENDER_COUNT":                      "3",
		"JOB_QUEUE_SIZE":                    "4",
		"TASK_QUEUE_SIZE":                   "40",
		"OUTCOME_QUEUE_SIZE":                "41",
		"DLQ_QUEUE_SIZE":                    "17",
		"BATCH_SIZE":                        "5",
		"OUTCOME_BATCH_SIZE":                "6",
		"OUTCOME_FLUSH_SECONDS":             "7",
		"SHUTDOWN_TIMEOUT_SECONDS":          "8",
		"LA_WORKER_COUNT":                   "18",
		"LA_SENDER_COUNT":                   "19",
		"LA_JOB_QUEUE_SIZE":                 "9",
		"LA_TASK_QUEUE_SIZE":                "10",
		"MAX_RETRY_NOTIFICATION":            "6",
		"DATABASE_URL":                      "postgres://example/pushboy",
		"DATABASE_MAX_OPEN_CONNS":           "17",
		"APNS_ENDPOINT":                     "https://example.test",
		"PROVIDER_ENCRYPTION_ACTIVE_KEY_ID": "test-key",
		"PROVIDER_ENCRYPTION_KEYS":          "{\"test-key\":\"example\"}",
		"APNS_CLIENT_POOL":                  "12",
		"APNS_MAX_CONCURRENT":               "345",
		"LA_APNS_CLIENT_POOL":               "13",
		"LA_APNS_MAX_CONCURRENT":            "346",
		"FCM_CLIENT_POOL":                   "14",
		"FCM_MAX_CONCURRENT":                "347",
		"LA_FCM_CLIENT_POOL":                "15",
		"LA_FCM_MAX_CONCURRENT":             "348",
	})

	cfg := Load()

	if cfg.ServerPort != ":9090" ||
		cfg.WorkerCount != 2 ||
		cfg.SenderCount != 3 ||
		cfg.JobQueueSize != 4 ||
		cfg.TaskQueueSize != 40 ||
		cfg.OutcomeQueueSize != 41 ||
		cfg.BatchSize != 5 ||
		cfg.OutcomeBatchSize != 6 ||
		cfg.OutcomeFlushSeconds != 7 ||
		cfg.ShutdownTimeoutSecs != 8 ||
		cfg.LAWorkerCount != 18 ||
		cfg.LASenderCount != 19 ||
		cfg.LAJobQueueSize != 9 ||
		cfg.LATaskQueueSize != 10 ||
		cfg.MaxRetryNotification != 6 ||
		cfg.DatabaseURL != "postgres://example/pushboy" ||
		cfg.DatabaseMaxOpenConns != 17 ||
		cfg.APNSEndpoint != "https://example.test" ||
		cfg.ProviderEncryptionActiveKeyID != "test-key" ||
		cfg.ProviderEncryptionKeys != "{\"test-key\":\"example\"}" ||
		cfg.APNSClientPool != 12 ||
		cfg.APNSMaxConcurrent != 345 ||
		cfg.LAAPNSClientPool != 13 ||
		cfg.LAAPNSMaxConcurrent != 346 ||
		cfg.FCMClientPool != 14 ||
		cfg.FCMMaxConcurrent != 347 ||
		cfg.LAFCMClientPool != 15 ||
		cfg.LAFCMMaxConcurrent != 348 {
		t.Fatalf("Load() did not apply expected env overrides: %+v", cfg)
	}
}

func TestLegacyOutcomeQueueSize(t *testing.T) {
	t.Setenv("OUTCOME_QUEUE_SIZE", "")
	t.Setenv("DLQ_QUEUE_SIZE", "0")
	if cfg := Load(); cfg.OutcomeQueueSize != 0 {
		t.Fatalf("legacy queue size = %d, want 0", cfg.OutcomeQueueSize)
	}
}

func TestLoadInvalidEnvFallsBack(t *testing.T) {
	isolateEnv(t)
	setEnv(t, map[string]string{
		"WORKER_COUNT":             "not-an-int",
		"DATABASE_MAX_OPEN_CONNS":  "0",
		"SENDER_COUNT":             "",
		"JOB_QUEUE_SIZE":           "1.5",
		"TASK_QUEUE_SIZE":          "-1",
		"DLQ_QUEUE_SIZE":           "-1",
		"BATCH_SIZE":               " ",
		"OUTCOME_BATCH_SIZE":       "-1",
		"OUTCOME_FLUSH_SECONDS":    "0",
		"SHUTDOWN_TIMEOUT_SECONDS": "0",
		"LA_WORKER_COUNT":          "0",
		"LA_SENDER_COUNT":          "-1",
		"LA_JOB_QUEUE_SIZE":        "-1",
		"LA_TASK_QUEUE_SIZE":       "-1",
		"MAX_RETRY_NOTIFICATION":   "-1",
		"APNS_CLIENT_POOL":         "0",
		"APNS_MAX_CONCURRENT":      "-1",
		"LA_APNS_CLIENT_POOL":      "-1",
		"LA_APNS_MAX_CONCURRENT":   "-1",
		"FCM_CLIENT_POOL":          "0",
		"FCM_MAX_CONCURRENT":       "-1",
		"LA_FCM_CLIENT_POOL":       "-1",
		"LA_FCM_MAX_CONCURRENT":    "-1",
	})

	cfg := Load()

	if cfg.DatabaseMaxOpenConns != 50 {
		t.Fatalf("DatabaseMaxOpenConns = %d, want 50", cfg.DatabaseMaxOpenConns)
	}

	if cfg.WorkerCount != 10 || cfg.SenderCount != 2000 || cfg.JobQueueSize != 1000 || cfg.BatchSize != 5000 {
		t.Fatalf("invalid integer envs should fall back, got %d/%d/%d/%d", cfg.WorkerCount, cfg.SenderCount, cfg.JobQueueSize, cfg.BatchSize)
	}
	if cfg.TaskQueueSize != 10000 || cfg.OutcomeQueueSize != 50000 {
		t.Fatalf("invalid queue envs should fall back, got %d/%d", cfg.TaskQueueSize, cfg.OutcomeQueueSize)
	}
	if cfg.OutcomeBatchSize != 1000 || cfg.OutcomeFlushSeconds != 10 || cfg.ShutdownTimeoutSecs != 120 {
		t.Fatalf("invalid timing envs should fall back, got %d/%d/%d", cfg.OutcomeBatchSize, cfg.OutcomeFlushSeconds, cfg.ShutdownTimeoutSecs)
	}
	if cfg.LAWorkerCount != 5 || cfg.LASenderCount != 300 {
		t.Fatalf("LA worker counts = %d/%d, want 5/300", cfg.LAWorkerCount, cfg.LASenderCount)
	}
	if cfg.LAJobQueueSize != 1000 || cfg.LATaskQueueSize != 5000 {
		t.Fatalf("invalid LA queue envs should fall back, got %d/%d", cfg.LAJobQueueSize, cfg.LATaskQueueSize)
	}
	if cfg.MaxRetryNotification != 3 {
		t.Fatalf("invalid retry count should fall back, got %d", cfg.MaxRetryNotification)
	}
	if cfg.APNSClientPool != 8 || cfg.APNSMaxConcurrent != 0 || cfg.LAAPNSClientPool != 8 || cfg.LAAPNSMaxConcurrent != 0 {
		t.Fatalf("invalid APNs lane settings should fall back, got %d/%d and %d/%d", cfg.APNSClientPool, cfg.APNSMaxConcurrent, cfg.LAAPNSClientPool, cfg.LAAPNSMaxConcurrent)
	}
	if cfg.FCMClientPool != 4 || cfg.FCMMaxConcurrent != 360 || cfg.LAFCMClientPool != 4 || cfg.LAFCMMaxConcurrent != 360 {
		t.Fatalf("invalid FCM lane settings should fall back, got %d/%d and %d/%d", cfg.FCMClientPool, cfg.FCMMaxConcurrent, cfg.LAFCMClientPool, cfg.LAFCMMaxConcurrent)
	}
}

func TestLoadAllowsZeroProviderRetries(t *testing.T) {
	isolateEnv(t)
	setEnv(t, map[string]string{"MAX_RETRY_NOTIFICATION": "0"})

	if got := Load().MaxRetryNotification; got != 0 {
		t.Fatalf("MaxRetryNotification = %d, want 0", got)
	}
}

func TestLoadNonPositiveWorkerAndNegativeQueueEnvFallsBack(t *testing.T) {
	isolateEnv(t)
	setEnv(t, map[string]string{
		"WORKER_COUNT":   "0",
		"SENDER_COUNT":   "-5",
		"BATCH_SIZE":     "0",
		"JOB_QUEUE_SIZE": "-1",
	})

	cfg := Load()
	if cfg.WorkerCount != 10 || cfg.SenderCount != 2000 || cfg.BatchSize != 5000 || cfg.JobQueueSize != 1000 {
		t.Fatalf("got worker=%d sender=%d batch=%d jobQueue=%d, want 10/2000/5000/1000",
			cfg.WorkerCount, cfg.SenderCount, cfg.BatchSize, cfg.JobQueueSize)
	}

	setEnv(t, map[string]string{"JOB_QUEUE_SIZE": "0"})
	if got := Load().JobQueueSize; got != 0 {
		t.Fatalf("JobQueueSize = %d, want 0 for unbuffered queue", got)
	}
}

func TestLAProviderCapacityFallsBackToPushLaneSettings(t *testing.T) {
	isolateEnv(t)
	setEnv(t, map[string]string{
		"APNS_CLIENT_POOL":    "12",
		"APNS_MAX_CONCURRENT": "345",
		"FCM_CLIENT_POOL":     "14",
		"FCM_MAX_CONCURRENT":  "347",
	})

	cfg := Load()
	if cfg.LAAPNSClientPool != 12 || cfg.LAAPNSMaxConcurrent != 345 {
		t.Fatalf("LA APNs fallback = %d/%d, want 12/345", cfg.LAAPNSClientPool, cfg.LAAPNSMaxConcurrent)
	}
	if cfg.LAFCMClientPool != 14 || cfg.LAFCMMaxConcurrent != 347 {
		t.Fatalf("LA FCM fallback = %d/%d, want 14/347", cfg.LAFCMClientPool, cfg.LAFCMMaxConcurrent)
	}
}

func TestLegacyLAQueueSizeSuppliesSpecificQueueDefaults(t *testing.T) {
	isolateEnv(t)
	setEnv(t, map[string]string{
		"LA_QUEUE_SIZE":      "42",
		"LA_TASK_QUEUE_SIZE": "84",
	})

	cfg := Load()

	if cfg.LAJobQueueSize != 42 || cfg.LATaskQueueSize != 84 {
		t.Fatalf("legacy LA queue fallback = %d/%d, want 42/84", cfg.LAJobQueueSize, cfg.LATaskQueueSize)
	}
}

func setEnv(t *testing.T, values map[string]string) {
	t.Helper()
	for key, value := range values {
		if err := os.Setenv(key, value); err != nil {
			t.Fatalf("set env %s: %v", key, err)
		}
	}
}
