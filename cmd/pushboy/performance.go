package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"runtime"
	"sync/atomic"
	"time"
)

type timing struct {
	nanos, samples atomic.Int64
}

func (t *timing) observe(d time.Duration) {
	t.nanos.Add(int64(d))
	t.samples.Add(1)
}

func (t *timing) meanMS() float64 {
	n := t.samples.Load()
	if n == 0 {
		return -1
	}
	return float64(t.nanos.Load()) / float64(n) / float64(time.Millisecond)
}

func reportPerformance(pool sql.DBStats, planner, scanner, sender, provider *timing) {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	data, err := json.Marshal(map[string]any{
		"planner_wait_ms": planner.meanMS(), "scanner_wait_ms": scanner.meanMS(),
		"sender_wait_ms": sender.meanMS(), "provider_http_ms": provider.meanMS(),
		"pool_wait_ms": float64(pool.WaitDuration) / float64(time.Millisecond),
		"allocations":  mem.Mallocs, "allocated_bytes": mem.TotalAlloc,
	})
	if err == nil {
		fmt.Println("diagnostics", string(data))
	}
}
