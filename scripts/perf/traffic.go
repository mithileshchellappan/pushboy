package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

type campaign struct {
	name, topic, id, wireID                     string
	tenant, expected                            int
	start, due, first, last, outcome, completed time.Time
	acknowledged                                time.Duration
	wireSeen                                    bool
	seen                                        []bool
	count, retried, failed, unknown             int
}

var (
	mu          sync.Mutex
	campaigns   = map[string]*campaign{}
	started     = make(chan struct{})
	waveStarted int
	waveReady   = make(chan struct{})
	once        sync.Once
)

func provider(w http.ResponseWriter, r *http.Request) {
	arrival := time.Now()
	var p struct {
		Aps            struct{ Alert struct{ Title string } }
		NotificationID string `json:"notification_id"`
	}
	check(json.NewDecoder(r.Body).Decode(&p))
	time.Sleep(15 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	job := campaigns[p.Aps.Alert.Title]
	if job == nil || arrival.Before(job.due) || r.ProtoMajor != 2 || r.Method != "POST" || r.Header.Get("apns-topic") != fmt.Sprintf("com.test.perf%d", job.tenant) {
		log.Fatal("unexpected provider request")
	}
	if job.wireSeen && p.NotificationID != job.wireID {
		log.Fatal("notification identity changed on retry")
	}
	job.wireID, job.wireSeen = p.NotificationID, true
	switch job.record(r.RequestURI) {
	case http.StatusTooManyRequests:
		w.WriteHeader(http.StatusTooManyRequests)
		return
	case http.StatusGone:
		w.WriteHeader(http.StatusGone)
		_, _ = fmt.Fprintf(w, `{"reason":"Unregistered","timestamp":%d}`, time.Now().UnixMilli())
		return
	case 0:
		panic(http.ErrAbortHandler)
	case http.StatusOK:
	default:
		log.Fatalf("wrong or duplicate recipient on %s", job.name)
	}
	job.last = job.outcome
	if job.count == 1 {
		job.first = job.last
		if job.topic == "burst" {
			waveStarted++
			if waveStarted == 10 {
				close(waveReady)
			}
		}
	}
	once.Do(func() { close(started) })
	w.WriteHeader(http.StatusOK)
}

func (j *campaign) record(path string) int {
	token, ok := strings.CutPrefix(path, "/3/device/")
	if !ok || len(token) != 64 {
		return http.StatusBadRequest
	}
	value, err := strconv.ParseUint(token[56:], 16, 32)
	if err != nil || token != fmt.Sprintf("%08x%056x", j.tenant, value) {
		return http.StatusBadRequest
	}
	n := int(value)
	if j.topic == "new" {
		n -= 1 << 31
	}
	if j.name == "remaining" && n > 10 {
		if n <= 20 {
			return http.StatusBadRequest
		}
		n -= 10
	}
	if n < 1 || n > j.expected || j.seen[n-1] {
		return http.StatusBadRequest
	}
	if j.name == "errors" && n <= 10 && j.retried&(1<<n) == 0 {
		j.retried |= 1 << n
		return http.StatusTooManyRequests
	}
	j.seen[n-1] = true
	j.outcome = time.Now()
	if j.name == "errors" {
		if n >= 11 && n <= 20 {
			j.failed++
			return http.StatusGone
		}
		if n == 21 {
			j.unknown++
			return 0
		}
	}
	j.count++
	return http.StatusOK
}

func publish(tenant int, topic, title string, count int, due time.Time) *campaign {
	j := &campaign{name: title, topic: topic, tenant: tenant, expected: count, seen: make([]bool, count)}
	payload := map[string]string{"title": title, "body": "An event begins soon."}
	if !due.IsZero() {
		payload["scheduled_at"] = due.Format(time.RFC3339Nano)
	}
	var result struct {
		ID string `json:"job_id"`
	}
	j.start = time.Now()
	if due.IsZero() {
		due = j.start
	}
	j.due = due
	mu.Lock()
	campaigns[title] = j
	mu.Unlock()
	check(request(tenant, "POST", "topics/"+topic+"/publish", payload, &result))
	j.acknowledged = time.Since(j.start)
	if _, err := uuid.Parse(result.ID); err != nil {
		log.Fatal("missing job ID")
	}
	j.id = result.ID
	return j
}

func enroll(route, topicID string, i int) {
	device := "devices/" + uuid.NewString()
	var user struct{ UID string }
	check(request(1, "PUT", device, map[string]string{"os": "iOS", "notificationPermission": "authorized"}, &user))
	check(request(1, "PUT", device+"/push-registration", map[string]any{
		"providerConfigId": route, "operationId": uuid.NewString(), "expectedRegistrationVersion": 0,
		"token": fmt.Sprintf("%08x%056x", 1, 1<<31+i),
	}, nil))
	path := "users/" + user.UID + "/topics"
	for _, topic := range []string{topicID, "new"} {
		check(request(1, "PUT", path+"/"+topic+"?lane=normal", nil, nil))
	}
	var memberships []struct {
		TopicID            string
		NormalSubscribedAt *time.Time
	}
	check(request(1, "GET", path, nil, &memberships))
	if len(memberships) != 2 || memberships[0].TopicID != topicID || memberships[1].TopicID != "new" || memberships[0].NormalSubscribedAt == nil || memberships[1].NormalSubscribedAt == nil {
		log.Fatal("membership mismatch")
	}
}

type jobResult struct {
	ID, Status, Coverage, NotificationID                               string
	CompletedAt                                                        string
	PendingCount                                                       *int
	TotalCount, SuccessCount, FailureCount, UnknownCount, SkippedCount int
}

func (j *campaign) reconciled(job jobResult) bool {
	var failures, unknown, retried int
	if j.name == "errors" {
		failures, unknown, retried = 10, 1, (1<<11)-2
	}
	return job.ID == j.id && job.Status == "COMPLETED" && !j.completed.Before(j.outcome.Truncate(time.Microsecond)) &&
		job.TotalCount == j.expected && job.SuccessCount == j.count && job.FailureCount == failures && job.UnknownCount == unknown &&
		job.SkippedCount == 0 && j.failed == failures && j.unknown == unknown && j.retried == retried &&
		j.count+failures+unknown == j.expected && !slices.Contains(j.seen, false)
}

func verify(db *sql.DB, requireReceipts bool, j *campaign) {
	var job jobResult
	deadline := time.Now().Add(4 * time.Minute)
	if j.expected >= 1000000 {
		deadline = time.Now().Add(4 * time.Hour)
	}
	for {
		job = jobResult{}
		check(request(j.tenant, "GET", "notifications/"+j.id, nil, &job))
		if job.Status == "COMPLETED" {
			break
		}
		if job.Status == "FAILED" || time.Now().After(deadline) {
			log.Fatalf("incomplete %s %s %d", j.name, job.Status, job.SuccessCount)
		}
		time.Sleep(250 * time.Millisecond)
	}
	when, err := time.Parse(time.RFC3339Nano, job.CompletedAt)
	check(err)
	mu.Lock()
	j.completed = when
	if !j.reconciled(job) {
		log.Fatalf("unreconciled %s: accepted=%d failed=%d unknown=%d expected=%d api=%+v", j.name, j.count, j.failed, j.unknown, j.expected, job)
	}
	wireID := j.wireID
	mu.Unlock()
	if requireReceipts {
		verifyReceipts(db, j)
	} else {
		if job.Coverage != "complete" || job.PendingCount == nil || *job.PendingCount != 0 || job.NotificationID != j.id || wireID != j.id {
			log.Fatalf("incomplete or inconsistent notification %s %+v", j.name, job)
		}
		verifyExceptions(db, j)
	}
	fmt.Printf("job %s accepted=%d failed=%d unknown=%d ack_ms=%d first_ms=%d last_ms=%d completed_ms=%d\n", j.name, j.count, j.failed, j.unknown, j.acknowledged.Milliseconds(), j.first.Sub(j.due).Milliseconds(), j.last.Sub(j.due).Milliseconds(), j.completed.Sub(j.due).Milliseconds())
}

func verifyReceipts(db *sql.DB, j *campaign) {
	var total, successes, failed, unknown int
	check(db.QueryRow("SELECT count(*), count(*) FILTER (WHERE status='SUCCESS'), count(*) FILTER (WHERE status='FAILED'), count(*) FILTER (WHERE status='UNKNOWN') FROM delivery_receipts WHERE job_id=$1", j.id).Scan(&total, &successes, &failed, &unknown))
	if total != j.expected || successes != j.count || failed != j.failed || unknown != j.unknown {
		log.Fatalf("receipt mismatch on %s: total=%d success=%d failed=%d unknown=%d", j.name, total, successes, failed, unknown)
	}
	if j.name == "errors" {
		var invalid, matched int
		check(db.QueryRow(`
			SELECT count(*), count(DISTINCT t.id) FILTER (
				WHERE r.status = 'FAILED' AND r.status_reason = 'invalid_registration'
				AND t.token BETWEEN '00000003' || lpad('b', 56, '0') AND '00000003' || lpad('14', 56, '0'))
			FROM tokens t LEFT JOIN delivery_receipts r
				ON r.tenant_id = t.tenant_id AND r.token_id = t.id AND r.job_id = $1
			WHERE t.is_deleted AND t.invalidation_reason = 'provider_invalid_token'`, j.id).Scan(&invalid, &matched))
		if invalid != j.failed || matched != j.failed {
			log.Fatalf("invalidation mismatch: invalid=%d matched=%d", invalid, matched)
		}
	}
}

func verifyExceptions(db *sql.DB, j *campaign) {
	var retained, exceptions int
	check(db.QueryRow(`SELECT (SELECT count(*) FROM push_windows WHERE job_id=$1)
    +(SELECT count(*) FROM push_batches WHERE job_id=$1)
    +(SELECT count(*) FROM delivery_receipts WHERE job_id=$1),
    (SELECT count(*) FROM push_exceptions WHERE job_id=$1)`, j.id).Scan(&retained, &exceptions))
	if retained != 0 || exceptions != j.failed+j.unknown {
		log.Fatalf("unexpected recovery rows %d or exception count %d for %s", retained, exceptions, j.name)
	}
	expected := map[string]string{}
	if j.name == "errors" {
		for i := 11; i <= 21; i++ {
			reason := "invalid_registration"
			if i == 21 {
				reason = "delivery_unknown"
			}
			expected[fmt.Sprintf("00000003-0006-4000-8000-%012x", i)] = reason
		}
		var invalid, matched int
		check(db.QueryRow(`SELECT count(*),count(DISTINCT t.id) FILTER (
    WHERE e.status='FAILED' AND e.reason='invalid_registration'
    AND t.token BETWEEN '00000003' || lpad('b', 56, '0') AND '00000003' || lpad('14', 56, '0'))
    FROM tokens t LEFT JOIN push_exceptions e ON e.tenant_id=t.tenant_id AND (e.target->>'registration_id')::uuid=t.registration_id AND e.job_id=$1
    WHERE t.is_deleted AND t.invalidation_reason='provider_invalid_token'`, j.id).Scan(&invalid, &matched))
		if invalid != j.failed || matched != j.failed {
			log.Fatalf("invalidation mismatch: invalid=%d matched=%d", invalid, matched)
		}
	}
	cursor := ""
	for {
		var page struct {
			Items []struct {
				ID, RegistrationID, DeviceID, Status, StatusReason string
				RetryAt                                            *time.Time
			} `json:"items"`
			Next string `json:"next_cursor"`
			More bool   `json:"has_more"`
		}
		check(request(j.tenant, "GET", "notifications/"+j.id+"/receipts?limit=4&cursor="+cursor, nil, &page))
		if page.Items == nil || len(page.Items) != min(4, len(expected)) {
			log.Fatal("wrong exception page length")
		}
		for _, row := range page.Items {
			reason, ok := expected[row.RegistrationID]
			status := "FAILED"
			if reason == "delivery_unknown" {
				status = "UNKNOWN"
			}
			if !ok || row.ID <= cursor || row.DeviceID != strings.Replace(row.RegistrationID, "-0006-", "-0002-", 1) || row.Status != status || row.StatusReason != reason || row.RetryAt != nil {
				log.Fatalf("unexpected exception %+v", row)
			}
			delete(expected, row.RegistrationID)
			cursor = row.ID
		}
		if page.More != (len(expected) > 0) || page.More && page.Next != cursor {
			log.Fatal("inconsistent exception cursor")
		}
		if !page.More {
			return
		}
	}
}

func run(scenario string, requireReceipts bool) {
	db, err := sql.Open("postgres", "postgres://postgres@127.0.0.1/bench?sslmode=disable")
	check(err)
	defer func() { _ = db.Close() }()
	var route string
	check(db.QueryRow("SELECT id FROM provider_configs WHERE application_id='com.test.perf1'").Scan(&route))
	ln, err := net.Listen("tcp", "127.0.0.1:8443")
	check(err)
	server := http.Server{Handler: http.HandlerFunc(provider), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := server.ServeTLS(ln, "/lab/root.pem", "/lab/keys/test.key"); !errors.Is(err, http.ErrServerClosed) {
			check(err)
		}
	}()
	var submits, arrival sync.WaitGroup
	var tiny *campaign
	var jobs []*campaign
	enrollmentTopic := "all"
	switch scenario {
	case "solo":
		jobs = append(jobs, publish(2, "all", "solo", 5000, time.Time{}))
	case "full":
		enrollmentTopic = "burst"
		jobs = append(jobs, publish(1, "all", "million", 1000000, time.Time{}))
	default:
		jobs = make([]*campaign, 12)
		due := time.Now().Add(6 * time.Second)
		if scenario == "fixed" {
			arrival.Add(1)
			go func() {
				defer arrival.Done()
				time.Sleep(time.Until(due.Add(500 * time.Millisecond)))
				tiny = publish(3, "all", "late", 100, time.Time{})
			}()
		}
		for i := range jobs {
			submits.Add(1)
			go func() { defer submits.Done(); jobs[i] = publish(i%2+1, "burst", fmt.Sprintf("wave%02d", i), 500, due) }()
		}
		submits.Wait()
	}
	select {
	case <-started:
	case <-time.After(60 * time.Second):
		log.Fatal("no provider traffic")
	}
	anchor := time.Now()
	latencies := make([]time.Duration, 120)
	var enrollments sync.WaitGroup
	enrollments.Add(len(latencies))
	go func() {
		for i := range latencies {
			scheduled := anchor.Add(time.Duration(i) * 50 * time.Millisecond)
			time.Sleep(time.Until(scheduled))
			go func() {
				defer enrollments.Done()
				enroll(route, enrollmentTopic, i+1)
				latencies[i] = time.Since(scheduled)
			}()
		}
	}()
	switch scenario {
	case "fixed":
		arrival.Wait()
	case "mixed":
		select {
		case <-waveReady:
		case <-time.After(60 * time.Second):
			log.Fatal("ten distinct campaigns did not reach the provider")
		}
	default:
		time.Sleep(250 * time.Millisecond)
	}
	if tiny == nil {
		tiny = publish(3, "all", "late", 100, time.Time{})
	}
	verify(db, requireReceipts, tiny)
	for _, j := range jobs {
		verify(db, requireReceipts, j)
	}
	var ack time.Duration
	first, last, completed := jobs[0].first, jobs[0].last, jobs[0].completed
	mu.Lock()
	for _, j := range jobs {
		ack = max(ack, j.acknowledged)
		if j.first.Before(first) {
			first = j.first
		}
		if j.completed.After(completed) {
			completed = j.completed
		}
		if j.last.After(last) {
			last = j.last
		}
	}
	mu.Unlock()

	time.Sleep(time.Until(anchor.Add(6 * time.Second)))
	enrollments.Wait()
	slices.Sort(latencies)
	fmt.Printf("enrollments=%d p95_ms=%d p99_ms=%d\n", len(latencies), latencies[113].Milliseconds(), latencies[118].Milliseconds())
	verify(db, requireReceipts, publish(1, "new", "fresh", len(latencies), time.Time{}))
	verify(db, requireReceipts, publish(3, "all", "errors", 100, time.Time{}))
	verify(db, requireReceipts, publish(3, "all", "remaining", 90, time.Time{}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	check(server.Shutdown(ctx))
	data, err := json.Marshal(map[string]any{
		"arrival":             scenario,
		"offset_ms":           tiny.start.Sub(jobs[0].due).Milliseconds(),
		"accepted_per_second": float64(len(jobs)*jobs[0].expected) / last.Sub(jobs[0].due).Seconds(),
		"late_ack_ms":         tiny.acknowledged.Milliseconds(),
		"metrics": map[string]int64{
			"publish_ack":    ack.Milliseconds(),
			"first":          first.Sub(jobs[0].due).Milliseconds(),
			"wave":           last.Sub(jobs[0].due).Milliseconds(),
			"drain":          last.Sub(first).Milliseconds(),
			"completed":      completed.Sub(jobs[0].due).Milliseconds(),
			"late_first":     tiny.first.Sub(tiny.due).Milliseconds(),
			"late_last":      tiny.last.Sub(tiny.due).Milliseconds(),
			"late_completed": tiny.completed.Sub(tiny.due).Milliseconds(),
			"enrollment_p95": latencies[113].Milliseconds(),
			"enrollment_p99": latencies[118].Milliseconds(),
		},
	})
	check(err)
	fmt.Println("metrics", string(data))
}
