package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

type campaign struct {
	name, topic, id                             string
	tenant, expected                            int
	start, due, first, last, outcome, completed time.Time
	acknowledged                                time.Duration
	seen                                        []bool
	count, retried, failed                      int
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
		Aps struct{ Alert struct{ Title string } }
	}
	check(json.NewDecoder(r.Body).Decode(&p))
	time.Sleep(15 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	job := campaigns[p.Aps.Alert.Title]
	if job == nil || arrival.Before(job.due) || r.ProtoMajor != 2 || r.Method != "POST" || r.Header.Get("apns-topic") != fmt.Sprintf("com.test.perf%d", job.tenant) {
		log.Fatal("unexpected provider request")
	}
	token := strings.TrimPrefix(r.URL.Path, "/3/device/")
	var tenant, n int
	if len(token) != 64 {
		log.Fatal("invalid provider token")
	}
	_, err := fmt.Sscanf(token, "%08x%056x", &tenant, &n)
	check(err)
	if job.topic == "new" {
		n -= 1 << 31
	}
	if tenant != job.tenant || n < 1 || n > job.expected || job.seen[n-1] {
		log.Fatalf("wrong or duplicate recipient on %s", job.name)
	}
	if job.name == "errors" && n <= 10 && job.retried&(1<<n) == 0 {
		job.retried |= 1 << n
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	job.seen[n-1] = true
	job.outcome = time.Now()
	if job.name == "errors" && n >= 11 && n <= 20 {
		job.failed++
		w.WriteHeader(http.StatusGone)
		_, _ = fmt.Fprintf(w, `{"reason":"Unregistered","timestamp":%d}`, time.Now().UnixMilli())
		return
	}
	job.count++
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

func verify(db *sql.DB, j *campaign) {
	var job struct {
		ID, Status                                                         string
		CompletedAt                                                        string
		TotalCount, SuccessCount, FailureCount, UnknownCount, SkippedCount int
	}
	deadline := time.Now().Add(4 * time.Minute)
	if j.expected >= 1000000 {
		deadline = time.Now().Add(4 * time.Hour)
	}
	for {
		check(request(j.tenant, "GET", "notifications/"+j.id, nil, &job))
		if job.Status == "COMPLETED" {
			break
		}
		if job.Status == "FAILED" || time.Now().After(deadline) {
			log.Fatalf("incomplete %s %s %d", j.name, job.Status, job.SuccessCount)
		}
		time.Sleep(250 * time.Millisecond)
	}
	var total, receipts, failed int
	check(db.QueryRow("SELECT count(*), count(*) FILTER (WHERE status='SUCCESS'), count(*) FILTER (WHERE status='FAILED') FROM delivery_receipts WHERE job_id=$1", j.id).Scan(&total, &receipts, &failed))
	mu.Lock()
	defer mu.Unlock()
	wantFailed := 0
	if j.name == "errors" {
		wantFailed = 10
		var invalid, matched int
		check(db.QueryRow(`
			SELECT count(*), count(DISTINCT t.id) FILTER (
				WHERE r.status = 'FAILED' AND r.status_reason = 'invalid_registration'
				AND t.token BETWEEN '00000003' || lpad('b', 56, '0') AND '00000003' || lpad('14', 56, '0'))
			FROM tokens t LEFT JOIN delivery_receipts r
				ON r.tenant_id = t.tenant_id AND r.token_id = t.id AND r.job_id = $1
			WHERE t.is_deleted AND t.invalidation_reason = 'provider_invalid_token'`, j.id).Scan(&invalid, &matched))
		if invalid != wantFailed || matched != wantFailed || j.retried != (1<<11)-2 {
			log.Fatalf("retry or invalidation mismatch: invalid=%d matched=%d retries=%b", invalid, matched, j.retried)
		}
	}
	when, err := time.Parse(time.RFC3339Nano, job.CompletedAt)
	check(err)
	j.completed = when
	if job.ID != j.id || total != j.expected || job.TotalCount != j.expected || job.SuccessCount != j.expected-wantFailed ||
		job.FailureCount != wantFailed || job.UnknownCount+job.SkippedCount != 0 || receipts != j.count ||
		failed != j.failed || receipts != job.SuccessCount || failed != job.FailureCount || j.completed.Before(j.outcome.Truncate(time.Microsecond)) {
		log.Fatalf("unreconciled %s db=%d mock=%d failed=%d want=%d", j.name, receipts, j.count, failed, j.expected)
	}
	fmt.Printf("job %s accepted=%d failed=%d ack_ms=%d first_ms=%d last_ms=%d completed_ms=%d\n", j.name, j.count, j.failed, j.acknowledged.Milliseconds(), j.first.Sub(j.due).Milliseconds(), j.last.Sub(j.due).Milliseconds(), j.completed.Sub(j.due).Milliseconds())
}

func run(scenario string) {
	db, err := sql.Open("postgres", "postgres://postgres@127.0.0.1/bench?sslmode=disable")
	check(err)
	defer func() { _ = db.Close() }()
	var route string
	check(db.QueryRow("SELECT id FROM provider_configs WHERE application_id='com.test.perf1'").Scan(&route))
	ln, err := net.Listen("tcp", "127.0.0.1:8443")
	check(err)
	server := http.Server{Handler: http.HandlerFunc(provider), ReadHeaderTimeout: 5 * time.Second}
	go func() { log.Fatal(server.ServeTLS(ln, "/lab/root.pem", "/lab/keys/test.key")) }()
	var submits sync.WaitGroup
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
	if scenario == "mixed" {
		select {
		case <-waveReady:
		case <-time.After(60 * time.Second):
			log.Fatal("ten distinct campaigns did not reach the provider")
		}
	} else {
		time.Sleep(250 * time.Millisecond)
	}
	tiny := publish(3, "all", "late", 100, time.Time{})
	verify(db, tiny)
	for _, j := range jobs {
		verify(db, j)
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
	verify(db, publish(1, "new", "fresh", len(latencies), time.Time{}))
	verify(db, publish(3, "all", "errors", 100, time.Time{}))
	data, err := json.Marshal(map[string]int64{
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
	})
	check(err)
	fmt.Println("metrics", string(data))
}
