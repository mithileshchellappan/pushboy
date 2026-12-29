package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/scheduler"
	"github.com/mithileshchellappan/pushboy/internal/storage"
	"github.com/mithileshchellappan/pushboy/internal/workers"
)

func TestTenantTopicCRUD(t *testing.T) {
	ctx := t.Context()
	dsn := tenantUserSendTestDSN(t, ctx)
	store := openServerTestStore(t, dsn)
	router := New(store, nil, nil, nil).setupRouter()
	var keys []string
	for _, name := range []string{"Topic A", "Topic B"} {
		err := store.BootstrapTenant(ctx, name, func(_ storage.Tenant, key string) error {
			keys = append(keys, key)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	a, b := keys[0], keys[1]
	actor, err := store.AuthenticateServerKey(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	_, readKey, err := store.IssueServerKey(ctx, actor, []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, key, body string, want int) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.Code, want, res.Body)
		}
		return strings.TrimSpace(res.Body.String())
	}

	legacy := storage.Topic{ID: uuid.NewString(), Name: "Legacy topic"}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, `INSERT INTO topics (id, name) VALUES ($1, $2)`, legacy.ID, legacy.Name); err != nil {
		t.Fatal(err)
	}
	const (
		topics    = "/v1/topics"
		topic     = topics + "/release%2F%25notes"
		body      = `{"id":"release/%notes","name":"Release notes"}`
		topicJSON = `{"ID":"release/%notes","Name":"Release notes","NormalSubscriberCount":0}`
	)
	request(http.MethodGet, topics, "", "", http.StatusUnauthorized)
	request(http.MethodPost, topics, readKey, body, http.StatusForbidden)
	request(http.MethodPost, topics, a, `{"id":"test","name":"Test","NormalSubscriberCount":100}`, http.StatusBadRequest)
	request(http.MethodGet, topics+"/"+legacy.ID, a, "", http.StatusNotFound)
	request(http.MethodPost, topics+"/"+legacy.ID+"/publish", a, `{"title":"Legacy topic"}`, http.StatusNotFound)
	if got := request(http.MethodPost, topics, a, body, http.StatusCreated); got != topicJSON {
		t.Fatalf("created topic = %s, want %s", got, topicJSON)
	}
	request(http.MethodGet, topic, b, "", http.StatusNotFound)
	request(http.MethodDelete, topic, b, "", http.StatusNotFound)
	if got := request(http.MethodGet, topics, b, "", http.StatusOK); got != "[]" {
		t.Fatalf("second tenant topics = %s, want []", got)
	}

	request(http.MethodPost, topics, b, body, http.StatusCreated)
	request(http.MethodPost, topics, a, `{"id":"release/%notes","name":"Other name"}`, http.StatusConflict)
	request(http.MethodPost, topics, b, `{"id":"other-id","name":"Release notes"}`, http.StatusConflict)

	user, err := store.CreateTenantUser(ctx, actor.TenantID, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	membership := "/v1/users/" + user.UID.String() + "/topics/release%2F%25notes"
	request(http.MethodPut, membership+"?lane=liveActivity", a, "", http.StatusNoContent)
	if got := request(http.MethodGet, topic, readKey, "", http.StatusOK); got != topicJSON {
		t.Fatalf("live-activity-only subscription changed normal count: %s", got)
	}
	request(http.MethodPut, membership, a, "", http.StatusNoContent)
	request(http.MethodPut, membership, a, "", http.StatusNoContent)
	const subscribed = `{"ID":"release/%notes","Name":"Release notes","NormalSubscriberCount":1}`
	if got := request(http.MethodGet, topic, readKey, "", http.StatusOK); got != subscribed {
		t.Fatalf("topic after subscription = %s, want %s", got, subscribed)
	}
	if got := request(http.MethodGet, topics, readKey, "", http.StatusOK); got != "["+subscribed+"]" {
		t.Fatalf("first tenant topics = %s", got)
	}
	if got := request(http.MethodGet, topic, b, "", http.StatusOK); got != topicJSON {
		t.Fatalf("subscription leaked to another tenant: %s", got)
	}
	oldID := strings.Repeat("a", 129)
	if _, err := db.ExecContext(ctx, `INSERT INTO topics (tenant_id, id, name) VALUES ($1, '', 'Imported empty'), ($1, $2, 'Imported long')`, actor.TenantID, oldID); err != nil {
		t.Fatal(err)
	}
	path := topics + "?limit=1"
	for i, want := range []storage.Topic{
		{Name: "Imported empty"},
		{ID: oldID, Name: "Imported long"},
		{ID: "release/%notes", Name: "Release notes", NormalSubscriberCount: 1},
	} {
		page, next := readTopicPage[storage.Topic](t, router, path, readKey)
		if len(page) != 1 || page[0] != want || (next != nil) != (i < 2) {
			t.Fatalf("imported topic page = %+v, next = %v, expected %+v", page, next, want)
		}
		if next != nil {
			path = next.RequestURI()
		}
	}
	request(http.MethodDelete, topic, readKey, "", http.StatusForbidden)
	request(http.MethodDelete, topic, a, "", http.StatusNoContent)
	request(http.MethodGet, topic, a, "", http.StatusNotFound)
	if got := request(http.MethodGet, topic, b, "", http.StatusOK); got != topicJSON {
		t.Fatalf("second tenant topic = %s, want %s", got, topicJSON)
	}
}

func TestTenantTopicPublish(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store := openTenantUserSendTestStore(t, ctx)
	janitor := scheduler.New(store, newTenantJobQueue(1), 10)
	jobs := janitor.JobPipeline()
	router := New(store, jobs, nil, nil).setupRouter()
	bootstrap := func(name string) string {
		t.Helper()
		var key string
		if err := store.BootstrapTenant(ctx, name, func(_ storage.Tenant, issued string) error {
			key = issued
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return key
	}
	admin, other := bootstrap("Publisher"), bootstrap("Other tenant")
	actor, err := store.AuthenticateServerKey(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(scope string) string {
		t.Helper()
		_, key, err := store.IssueServerKey(ctx, actor, []string{scope}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	sender, reader, writer := issue("send"), issue("read"), issue("topics:write")
	request := func(method, path, key, body string, want int, response any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s returned %d, want %d with no-store: %s", method, path, res.Code, want, res.Body)
		}
		if response != nil {
			if err := json.Unmarshal(res.Body.Bytes(), response); err != nil {
				t.Fatal(err)
			}
		}
	}
	const topicID, topicPath = "release/%notes", "/v1/topics/release%2F%25notes"
	const publishPath, body = topicPath + "/publish", `{"title":"Release notes","data":{"version":"1"}}`
	request(http.MethodPost, "/v1/topics", writer, `{"id":"release/%notes","name":"Release notes"}`, http.StatusCreated, nil)
	request(http.MethodPost, publishPath, "", body, http.StatusUnauthorized, nil)
	request(http.MethodPost, publishPath, reader, body, http.StatusForbidden, nil)
	request(http.MethodPost, publishPath, writer, body, http.StatusForbidden, nil)
	request(http.MethodPost, publishPath, other, body, http.StatusNotFound, nil)
	for _, invalid := range []string{`{`, `{}`, `{"title":"Release notes","scheduled_at":"tomorrow"}`, `{"title":"Release notes","scheduled_at":"2000-01-01T00:00:00Z"}`, `{"title":"` + strings.Repeat("a", 16<<10) + `"}`} {
		request(http.MethodPost, publishPath, sender, invalid, http.StatusBadRequest, nil)
	}
	var accepted map[string]string
	request(http.MethodPost, publishPath, sender, body, http.StatusAccepted, &accepted)
	jobID := accepted["job_id"]
	if _, err := uuid.Parse(jobID); err != nil || accepted["status"] != "queued" || accepted["job_status"] != "QUEUED" || accepted["notification_id"] != jobID {
		t.Fatalf("unexpected acceptance response: %+v", accepted)
	}
	var overflow map[string]string
	request(http.MethodPost, publishPath, sender, body, http.StatusAccepted, &overflow)
	if overflow["job_id"] == "" || overflow["job_id"] == jobID || overflow["status"] != "queued" {
		t.Fatalf("unexpected acceptance with a full queue: %+v", overflow)
	}
	delivery, err := jobs.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if item := delivery.Get(); item.ID != jobID || item.TenantID != actor.TenantID {
		t.Fatalf("unexpected queued topic job: %+v", item)
	}
	if err := delivery.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	jobPath := "/v1/notifications/" + jobID
	var immediate publishJobResponse
	request(http.MethodGet, jobPath, reader, "", http.StatusOK, &immediate)
	if immediate.NotificationID != jobID || immediate.TopicID != topicID || immediate.UserID != "" || immediate.TotalCount != 0 || immediate.ScheduledAt != "" || immediate.ExpiresAt != "" || immediate.Payload == nil || immediate.Payload.Title != "Release notes" || immediate.Payload.Data["version"] != "1" {
		t.Fatalf("unexpected persisted topic job: %+v", immediate)
	}
	request(http.MethodGet, jobPath, sender, "", http.StatusForbidden, nil)
	request(http.MethodGet, jobPath, other, "", http.StatusNotFound, nil)
	request(http.MethodGet, jobPath+"/receipts", other, "", http.StatusNotFound, nil)

	janitor.Start(ctx)
	defer janitor.Stop()
	recovered, err := jobs.Receive(ctx)
	if err != nil || recovered.ID() != overflow["job_id"] || recovered.Get().ID != overflow["notification_id"] {
		t.Fatalf("expected the janitor to recover only the overflow job, got %v, %v", recovered, err)
	}
	if err := recovered.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	janitor.Stop()
	for _, job := range []model.JobItem{delivery.Get(), recovered.Get()} {
		if err := fanoutPushJob(ctx, store, job, func(context.Context, workers.PushTask) error {
			return errors.New("empty topic produced a task")
		}); err != nil {
			t.Fatal(err)
		}
		var completed publishJobResponse
		request(http.MethodGet, "/v1/notifications/"+job.ID, reader, "", http.StatusOK, &completed)
		if completed.Status != model.NotificationJobStatusCompleted || completed.TotalCount != 0 {
			t.Fatalf("empty topic did not complete after dispatch: %+v", completed)
		}
	}
	var receipts listResponse[storage.TenantJobReceipt]
	request(http.MethodGet, jobPath+"/receipts", reader, "", http.StatusOK, &receipts)
	if receipts.Items == nil || len(receipts.Items) != 0 {
		t.Fatalf("unexpected receipts for empty topic: %+v", receipts)
	}

	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	expiry := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	request(http.MethodPost, publishPath, sender, `{"silent":true,"scheduled_at":"`+future+`","expires_at":"`+expiry+`"}`, http.StatusAccepted, &accepted)
	if accepted["job_id"] == "" || accepted["job_id"] == jobID || accepted["status"] != "scheduled" || accepted["job_status"] != "SCHEDULED" || accepted["notification_id"] != accepted["job_id"] {
		t.Fatalf("unexpected scheduled job id: %+v", accepted)
	}
	var scheduled publishJobResponse
	request(http.MethodGet, "/v1/notifications/"+accepted["job_id"], reader, "", http.StatusOK, &scheduled)
	if scheduled.Status != model.NotificationJobStatusScheduled || scheduled.ScheduledAt != future || scheduled.ExpiresAt != expiry || scheduled.NotificationID != accepted["notification_id"] || scheduled.TopicID != topicID || scheduled.Payload == nil || !scheduled.Payload.Silent {
		t.Fatalf("unexpected scheduled job: %+v", scheduled)
	}
	if err := jobs.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if item, err := jobs.Receive(ctx); !errors.Is(err, pipeline.ErrClosed) {
		t.Fatalf("scheduled job entered the immediate queue: %v, %v", item, err)
	}
}
