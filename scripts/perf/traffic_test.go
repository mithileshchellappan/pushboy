package main

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func devicePath(tenant, n int) string {
	return fmt.Sprintf("/3/device/%08x%056x", tenant, n)
}

func TestProviderIdentities(t *testing.T) {
	j := campaign{tenant: 3, expected: 1, seen: make([]bool, 1)}
	path := devicePath(3, 1)
	for _, bad := range []string{fmt.Sprintf("/3/device/%08x%055x!", 3, 1), devicePath(2, 1), devicePath(3, 0), devicePath(3, 2), path[1:], path + "0"} {
		if j.record(bad) != http.StatusBadRequest {
			t.Fatal("accepted malformed or foreign identity")
		}
	}
	if j.record(path) != http.StatusOK || j.record(path) != http.StatusBadRequest {
		t.Fatal("expected exactly one acceptance")
	}
	j = campaign{tenant: 1, topic: "new", expected: 1, seen: make([]bool, 1)}
	if j.record(devicePath(1, 1)) != http.StatusBadRequest || j.record(devicePath(1, 1<<31+1)) != http.StatusOK {
		t.Fatal("mixed seeded and enrolled devices")
	}
}

func TestReconciliationWithoutReceipts(t *testing.T) {
	errors := campaign{name: "errors", id: "original", tenant: 3, expected: 100, seen: make([]bool, 100)}
	remaining := campaign{name: "remaining", id: "republished", tenant: 3, expected: 90, seen: make([]bool, 90)}
	for i := 1; i <= 100; i++ {
		path := devicePath(3, i)
		if i <= 10 && errors.record(path) != http.StatusTooManyRequests {
			t.Fatal("missing initial refusal")
		}
		want, again := http.StatusOK, http.StatusOK
		if i >= 11 && i <= 20 {
			want, again = http.StatusGone, http.StatusBadRequest
		}
		if i == 21 {
			want = 0
		}
		if errors.record(path) != want || errors.record(path) != http.StatusBadRequest || remaining.record(path) != again {
			t.Fatalf("unexpected delivery or retry for device %d", i)
		}
	}
	errors.completed = errors.outcome
	remaining.completed = remaining.outcome
	job := jobResult{ID: errors.id, Status: "COMPLETED", TotalCount: 100, SuccessCount: 89, FailureCount: 10, UnknownCount: 1}
	if !errors.reconciled(job) || !remaining.reconciled(jobResult{ID: remaining.id, Status: "COMPLETED", TotalCount: 90, SuccessCount: 90}) {
		t.Fatal("expected exact matches")
	}
	for _, change := range []func(*jobResult){
		func(j *jobResult) { j.ID = remaining.id },
		func(j *jobResult) { j.Status = "FAILED" },
		func(j *jobResult) { j.TotalCount-- },
		func(j *jobResult) { j.SuccessCount++ },
		func(j *jobResult) { j.UnknownCount--; j.FailureCount++ },
		func(j *jobResult) { j.SkippedCount++ },
	} {
		got := job
		change(&got)
		if errors.reconciled(got) {
			t.Fatalf("accepted mismatched API response: %+v", got)
		}
	}
	errors.completed = errors.outcome.Add(-time.Microsecond)
	if errors.reconciled(job) {
		t.Fatal("completion preceded provider outcome")
	}
	errors.completed = errors.outcome
	errors.retried ^= 2
	if errors.reconciled(job) {
		t.Fatal("accepted a missing retry")
	}
	errors.retried ^= 2
	errors.seen[98] = false
	if errors.reconciled(job) {
		t.Fatal("matched counts hid a missing device")
	}
}
