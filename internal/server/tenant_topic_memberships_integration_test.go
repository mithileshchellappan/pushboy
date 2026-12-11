package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantTopicMembershipHTTP(t *testing.T) {
	ctx := t.Context()
	store := openTenantUserSendTestStore(t, ctx)
	router := New(store, nil, nil, nil).setupRouter()
	seed := func(name, topicID string) (storage.ServerKeyAccess, string, string) {
		t.Helper()
		var bearer string
		if err := store.BootstrapTenant(ctx, name, func(_ storage.Tenant, key string) error {
			bearer = key
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		actor, err := store.AuthenticateServerKey(ctx, bearer)
		if err != nil {
			t.Fatal(err)
		}
		user, err := store.CreateTenantUser(ctx, actor.TenantID, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateTenantTopic(ctx, actor.TenantID, topicID, name); err != nil {
			t.Fatal(err)
		}
		return actor, bearer, "/v1/users/" + user.UID.String()
	}
	const topicID = "release/%notes"
	actor, admin, user := seed("Tenant A", topicID)
	_, otherKey, otherUser := seed("Tenant B", "paddock")
	_, readKey, err := store.IssueServerKey(ctx, actor, []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, writeKey, err := store.IssueServerKey(ctx, actor, []string{"topics:write"}, nil)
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
		if res.Code != want || (want == http.StatusNoContent && res.Body.Len() != 0) {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.Code, want, res.Body)
		}
		return strings.TrimSpace(res.Body.String())
	}
	const encodedTopic = "/release%2F%25notes"
	topics := user + "/topics"
	member := topics + encodedTopic
	get := func() string {
		t.Helper()
		return request(http.MethodGet, topics, readKey, "", http.StatusOK)
	}
	membership := func(normal, liveActivity bool) storage.TenantTopicMembership {
		t.Helper()
		body := get()
		var list []storage.TenantTopicMembership
		if err := json.Unmarshal([]byte(body), &list); err != nil || len(list) != 1 || list[0].TopicID != topicID {
			t.Fatalf("unexpected memberships %s: %v", body, err)
		}
		if (list[0].NormalSubscribedAt != nil) != normal || (list[0].LiveActivitySubscribedAt != nil) != liveActivity ||
			(!normal && !strings.Contains(body, `"normalSubscribedAt":null`)) ||
			(!liveActivity && !strings.Contains(body, `"liveActivitySubscribedAt":null`)) {
			t.Fatalf("memberships = %s, want normal=%v and liveActivity=%v", body, normal, liveActivity)
		}
		return list[0]
	}

	request(http.MethodGet, topics, "", "", http.StatusUnauthorized)
	request(http.MethodPut, member, "", "", http.StatusUnauthorized)
	request(http.MethodPut, member, readKey, "", http.StatusForbidden)
	request(http.MethodDelete, member, readKey, "", http.StatusForbidden)
	request(http.MethodGet, topics, writeKey, "", http.StatusForbidden)
	request(http.MethodGet, topics, otherKey, "", http.StatusNotFound)
	request(http.MethodPut, member, otherKey, "", http.StatusNotFound)
	request(http.MethodPut, otherUser+"/topics"+encodedTopic, otherKey, "", http.StatusNotFound)
	request(http.MethodDelete, topics+"/paddock", writeKey, "", http.StatusNotFound)
	request(http.MethodPut, member, writeKey, `{"lane":"normal"}`, http.StatusBadRequest)
	if got := get(); got != "[]" {
		t.Fatalf("initial memberships = %s, want []", got)
	}

	request(http.MethodPut, member+"?lane=normal", writeKey, "", http.StatusNoContent)
	normal := membership(true, false).NormalSubscribedAt
	for _, query := range []string{"lane", "lane=", "lane=typo", "lan=normal", "lane=normal&unknown=1", "lane=normal&lane=normal", "lane=%zz"} {
		request(http.MethodPut, member+"?"+query, writeKey, "", http.StatusBadRequest)
		request(http.MethodDelete, member+"?"+query, writeKey, "", http.StatusBadRequest)
	}
	request(http.MethodDelete, member, writeKey, `{"lane":"liveActivity"}`, http.StatusBadRequest)
	membership(true, false)
	request(http.MethodPut, member, writeKey, "", http.StatusNoContent)
	both := membership(true, true)
	if !normal.Equal(*both.NormalSubscribedAt) {
		t.Fatalf("normal subscription changed on retry: %s to %s", normal, both.NormalSubscribedAt)
	}
	request(http.MethodDelete, member+"?lane=normal", writeKey, "", http.StatusNoContent)
	live := membership(false, true).LiveActivitySubscribedAt
	if !live.Equal(*both.LiveActivitySubscribedAt) {
		t.Fatalf("live activity subscription changed when removing normal lane: %s to %s", both.LiveActivitySubscribedAt, live)
	}
	request(http.MethodPut, member+"?lane=all", writeKey, "", http.StatusNoContent)
	request(http.MethodDelete, member+"?lane=liveActivity", writeKey, "", http.StatusNoContent)
	membership(true, false)
	request(http.MethodDelete, member, writeKey, "", http.StatusNoContent)
	request(http.MethodDelete, member+"?lane=all", writeKey, "", http.StatusNoContent)
	if got := get(); got != "[]" {
		t.Fatalf("unsubscribed memberships = %s, want []", got)
	}

	request(http.MethodPut, member+"?lane=liveActivity", writeKey, "", http.StatusNoContent)
	membership(false, true)
	request(http.MethodPost, "/v1/topics", admin, `{"id":"second","name":"Second"}`, http.StatusCreated)
	request(http.MethodPut, topics+"/second", writeKey, "", http.StatusNoContent)
	for _, tc := range []struct{ path, otherPath, idKey string }{
		{"/v1/topics", "/v1/topics", "ID"}, {topics, otherUser + "/topics", "topicId"},
	} {
		t.Run(tc.idKey, func(t *testing.T) {
			getPage := func(path string) listResponse[map[string]any] {
				t.Helper()
				raw := request(http.MethodGet, path, readKey, "", http.StatusOK)
				var page listResponse[map[string]any]
				if err := json.Unmarshal([]byte(raw), &page); err != nil {
					t.Fatal(err)
				}
				return page
			}
			first := getPage(tc.path + "?limit=1")
			if len(first.Items) != 1 || first.Items[0][tc.idKey] != topicID || !first.HasMore || first.NextCursor == "" {
				t.Fatalf("first page = %+v", first)
			}
			second := getPage(tc.path + "?limit=1&cursor=" + first.NextCursor)
			if len(second.Items) != 1 || second.Items[0][tc.idKey] != "second" || second.HasMore || second.NextCursor != "" {
				t.Fatalf("second page = %+v", second)
			}
			request(http.MethodGet, tc.otherPath+"?cursor="+first.NextCursor, otherKey, "", http.StatusBadRequest)
			request(http.MethodGet, tc.path+"?cursor=invalid!", readKey, "", http.StatusBadRequest)
			request(http.MethodGet, tc.path+"?limit=201", readKey, "", http.StatusBadRequest)
			request(http.MethodGet, tc.path+"?limit=1&limit=2", readKey, "", http.StatusBadRequest)
			var all []map[string]any
			if err := json.Unmarshal([]byte(request(http.MethodGet, tc.path, readKey, "", http.StatusOK)), &all); err != nil || len(all) != 2 {
				t.Fatalf("unpaged array: %v, %v", all, err)
			}
		})
	}

	request(http.MethodDelete, user, admin, "", http.StatusNoContent)
	request(http.MethodGet, topics, readKey, "", http.StatusNotFound)
	request(http.MethodPut, member, writeKey, "", http.StatusNotFound)
	request(http.MethodDelete, member, writeKey, "", http.StatusNotFound)
}
