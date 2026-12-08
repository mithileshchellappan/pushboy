package config

import (
	"os"
	"strconv"
)

type Config struct {
	ServerPort  string
	AdminOrigin string

	// Worker pool configuration
	WorkerCount   int // Number of master (fanout) goroutines
	SenderCount   int // Number of sender goroutines; sends are synchronous, so this caps in-flight requests
	JobQueueSize  int // Size of the job queue buffer
	TaskQueueSize int // Size of the task queue buffer between fanout and senders
	DLQQueueSize  int // Size of the outcome queue buffer between senders and the outcome worker
	BatchSize     int // Number of tokens to fetch per batch from DB

	// Outcome persistence batching
	OutcomeBatchSize    int // Outcomes per DB flush
	OutcomeFlushSeconds int // Max seconds between DB flushes
	ShutdownTimeoutSecs int // Max seconds to drain in-memory work during shutdown

	// Live Activity worker pool configuration (separate lane from push notifications)
	LAWorkerCount   int // Number of LA master goroutines
	LASenderCount   int // Number of LA sender goroutines
	LAJobQueueSize  int // Size of the LA job queue buffer
	LATaskQueueSize int // Size of the LA task queue buffer between fanout and senders

	MaxRetryNotification int

	DatabaseURL          string
	DatabaseMaxOpenConns int

	ProviderEncryptionActiveKeyID string
	ProviderEncryptionKeys        string

	APNSEndpoint        string // test override; empty = real APNs
	APNSClientPool      int    // HTTP clients in the push APNs pool (~1000 streams each)
	APNSMaxConcurrent   int    // cap on in-flight push APNs requests; 0 = pool * 900
	LAAPNSClientPool    int    // HTTP clients in the Live Activity APNs pool
	LAAPNSMaxConcurrent int    // cap on in-flight Live Activity APNs requests; 0 = pool * 900

	FCMClientPool      int // HTTP clients in the push FCM pool (~100 streams each)
	FCMMaxConcurrent   int // cap on in-flight push FCM requests
	LAFCMClientPool    int // HTTP clients in the Live Activity FCM pool
	LAFCMMaxConcurrent int // cap on in-flight Live Activity FCM requests
}

func Load() *Config {
	laJobQueueDefault := 1000
	laTaskQueueDefault := 5000
	if legacyQueueSize, ok := getOptionalNonNegativeIntEnv("LA_QUEUE_SIZE"); ok {
		laJobQueueDefault = legacyQueueSize
		laTaskQueueDefault = legacyQueueSize
	}

	apnsClientPool := getPositiveIntEnv("APNS_CLIENT_POOL", 8)
	apnsMaxConcurrent := getNonNegativeIntEnv("APNS_MAX_CONCURRENT", 0)
	fcmClientPool := getPositiveIntEnv("FCM_CLIENT_POOL", 4)
	fcmMaxConcurrent := getNonNegativeIntEnv("FCM_MAX_CONCURRENT", 360)

	return &Config{
		ServerPort:           getEnv("SERVER_PORT", ":8080"),
		AdminOrigin:          getEnv("ADMIN_ORIGIN", ""),
		WorkerCount:          getPositiveIntEnv("WORKER_COUNT", 10),
		SenderCount:          getPositiveIntEnv("SENDER_COUNT", 2000),
		JobQueueSize:         getNonNegativeIntEnv("JOB_QUEUE_SIZE", 1000),
		TaskQueueSize:        getNonNegativeIntEnv("TASK_QUEUE_SIZE", 10000),
		DLQQueueSize:         getNonNegativeIntEnv("DLQ_QUEUE_SIZE", 50000),
		BatchSize:            getPositiveIntEnv("BATCH_SIZE", 5000),
		OutcomeBatchSize:     getPositiveIntEnv("OUTCOME_BATCH_SIZE", 1000),
		OutcomeFlushSeconds:  getPositiveIntEnv("OUTCOME_FLUSH_SECONDS", 10),
		ShutdownTimeoutSecs:  getPositiveIntEnv("SHUTDOWN_TIMEOUT_SECONDS", 120),
		LAWorkerCount:        getPositiveIntEnv("LA_WORKER_COUNT", 5),
		LASenderCount:        getPositiveIntEnv("LA_SENDER_COUNT", 300),
		LAJobQueueSize:       getNonNegativeIntEnv("LA_JOB_QUEUE_SIZE", laJobQueueDefault),
		LATaskQueueSize:      getNonNegativeIntEnv("LA_TASK_QUEUE_SIZE", laTaskQueueDefault),
		MaxRetryNotification: getNonNegativeIntEnv("MAX_RETRY_NOTIFICATION", 3),
		DatabaseURL:          getEnv("DATABASE_URL", "postgres://localhost:5432/pushboy?sslmode=disable"),
		DatabaseMaxOpenConns: getPositiveIntEnv("DATABASE_MAX_OPEN_CONNS", 50),
		APNSEndpoint:         getEnv("APNS_ENDPOINT", ""),
		APNSClientPool:       apnsClientPool,
		APNSMaxConcurrent:    apnsMaxConcurrent,
		LAAPNSClientPool:     getPositiveIntEnv("LA_APNS_CLIENT_POOL", apnsClientPool),
		LAAPNSMaxConcurrent:  getNonNegativeIntEnv("LA_APNS_MAX_CONCURRENT", apnsMaxConcurrent),
		FCMClientPool:        fcmClientPool,
		FCMMaxConcurrent:     fcmMaxConcurrent,
		LAFCMClientPool:      getPositiveIntEnv("LA_FCM_CLIENT_POOL", fcmClientPool),
		LAFCMMaxConcurrent:   getNonNegativeIntEnv("LA_FCM_MAX_CONCURRENT", fcmMaxConcurrent),

		ProviderEncryptionActiveKeyID: getEnv("PROVIDER_ENCRYPTION_ACTIVE_KEY_ID", ""),
		ProviderEncryptionKeys:        getEnv("PROVIDER_ENCRYPTION_KEYS", ""),
	}
}

func getEnv(key, defaultVal string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return defaultVal
}

func getIntEnv(key string, defaultVal int) int {
	valueStr := getEnv(key, "")
	if value, err := strconv.Atoi(valueStr); err == nil {
		return value
	}
	return defaultVal
}

func getPositiveIntEnv(key string, defaultVal int) int {
	value := getIntEnv(key, defaultVal)
	if value < 1 {
		return defaultVal
	}
	return value
}

func getNonNegativeIntEnv(key string, defaultVal int) int {
	value := getIntEnv(key, defaultVal)
	if value < 0 {
		return defaultVal
	}
	return value
}

func getOptionalNonNegativeIntEnv(key string) (int, bool) {
	valueStr, ok := os.LookupEnv(key)
	if !ok {
		return 0, false
	}
	value, err := strconv.Atoi(valueStr)
	if err != nil || value < 0 {
		return 0, false
	}
	return value, true
}
