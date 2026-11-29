package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantTopicCRUD(t *testing.T) {
	ctx := t.Context()
	store := openTenantUserSendTestStore(t, ctx)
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
	if err := store.CreateTopic(ctx, &legacy); err != nil {
		t.Fatal(err)
	}
	const (
		topics    = "/v1/topics"
		topic     = topics + "/release%2F%25notes"
		body      = `{"id":"release/%notes","name":"Release notes"}`
		topicJSON = `{"ID":"release/%notes","Name":"Release notes"}`
	)
	request(http.MethodGet, topics, "", "", http.StatusUnauthorized)
	request(http.MethodPost, topics, readKey, body, http.StatusForbidden)
	request(http.MethodGet, topics+"/"+legacy.ID, a, "", http.StatusNotFound)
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

	var list []storage.Topic
	got := request(http.MethodGet, topics, readKey, "", http.StatusOK)
	if err := json.Unmarshal([]byte(got), &list); err != nil || len(list) != 1 || list[0].ID != "release/%notes" {
		t.Fatalf("first tenant topics = %s, err = %v", got, err)
	}
	request(http.MethodDelete, topic, readKey, "", http.StatusForbidden)
	request(http.MethodDelete, topic, a, "", http.StatusNoContent)
	request(http.MethodGet, topic, a, "", http.StatusNotFound)
	if got := request(http.MethodGet, topic, b, "", http.StatusOK); got != topicJSON {
		t.Fatalf("second tenant topic = %s, want %s", got, topicJSON)
	}
}
