package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type privateLAHTTPStore struct {
	tenantStore
	tenant   uuid.UUID
	scopes   []string
	creates  []storage.PrivateLADispatchRequest
	bindings []storage.PrivateLAUpdateBinding
	jobID    uuid.UUID
	dispatch uuid.UUID
}

func (s *privateLAHTTPStore) AuthenticateServerKey(_ context.Context, key string) (storage.ServerKeyAccess, error) {
	if key != "test-key" {
		return storage.ServerKeyAccess{}, storage.ErrInvalidServerKey
	}
	return storage.ServerKeyAccess{TenantID: s.tenant, Scopes: s.scopes}, nil
}

func (s *privateLAHTTPStore) CreatePrivateLADispatch(_ context.Context, req storage.PrivateLADispatchRequest) (*storage.LiveActivityJob, *storage.LiveActivityDispatch, error) {
	s.creates = append(s.creates, req)
	return &storage.LiveActivityJob{ID: s.jobID.String(), ActivityID: req.ActivityID, ActivityType: req.ActivityType,
			Status: model.LiveActivityJobStatusActive, LatestPayload: req.Payload},
		&storage.LiveActivityDispatch{ID: s.dispatch.String(), Action: req.Action, Status: "DISPATCHED"}, nil
}

func (s *privateLAHTTPStore) GetPrivateLAJob(_ context.Context, tenant uuid.UUID, id string) (*storage.LiveActivityJob, error) {
	if tenant != s.tenant || id != "order-1" {
		return nil, storage.Errors.NotFound
	}
	return &storage.LiveActivityJob{ID: s.jobID.String(), ActivityID: id, ActivityType: "Order",
		Status: model.LiveActivityJobStatusActive, LatestPayload: []byte(`{"private":"secret"}`)}, nil
}

func (s *privateLAHTTPStore) GetPrivateLADispatch(_ context.Context, tenant uuid.UUID, id, dispatchID string) (*storage.LiveActivityDispatch, error) {
	if tenant != s.tenant || id != "order-1" || dispatchID != s.dispatch.String() {
		return nil, storage.Errors.NotFound
	}
	return &storage.LiveActivityDispatch{ID: dispatchID, Action: model.LiveActivityActionStart, Status: "COMPLETED",
		TotalCount: 10, SuccessCount: 1, FailureCount: 9, SkippedCount: 2, UnknownCount: 3}, nil
}

func (s *privateLAHTTPStore) BindPrivateLAUpdate(_ context.Context, req storage.PrivateLAUpdateBinding) (storage.PrivateLAUpdateBindingResult, error) {
	s.bindings = append(s.bindings, req)
	registrationID := req.RegistrationID
	if registrationID == "" {
		registrationID = s.jobID.String()
	}
	return storage.PrivateLAUpdateBindingResult{BindingVersion: req.ExpectedBindingVersion + 1, RegistrationID: registrationID}, nil
}

func TestPrivateLiveActivityRoutes(t *testing.T) {
	store := &privateLAHTTPStore{tenant: uuid.New(), jobID: uuid.New(), dispatch: uuid.New()}
	router := New(store, nil, nil, nil).setupRouter()
	idempotencyKey := uuid.NewString()
	userID, installation, instance, registration := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	const base = "/v1/live-activity/activities/order-1"
	start := fmt.Sprintf(`{"activityType":"Order","userId":%q,"payload":{"state":"preparing","private":"secret"}}`, userID)
	bindingPath := "/v1/devices/" + installation.String() + "/live-activities/order-1/update-binding"
	binding := fmt.Sprintf(`{"instanceId":%q,"registrationId":%q,"localActivityId":"local-1","expectedOwnershipVersion":2,"expectedBindingVersion":0}`, instance, registration)
	tokenBinding := fmt.Sprintf(`{"instanceId":%q,"token":"apns-secret-token","localActivityId":"local-1","expectedOwnershipVersion":2}`, instance)
	request := func(method, path, body, key string, scopes []string) *httptest.ResponseRecorder {
		t.Helper()
		store.scopes = scopes
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if scopes != nil {
			req.Header.Set("Authorization", "Bearer test-key")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		result := httptest.NewRecorder()
		router.ServeHTTP(result, req)
		return result
	}
	for _, tc := range []struct {
		method, path, body, key string
		scopes                  []string
		want                    int
	}{
		{http.MethodPost, base + "/start", start, idempotencyKey, nil, 401},
		{http.MethodPost, base + "/start", start, idempotencyKey, []string{"read"}, 403},
		{http.MethodPost, base + "/start", start, "", []string{"send"}, 400},
		{http.MethodPost, base + "/start", strings.Replace(start, `"userId":`, `"topicId":"topic","userId":`, 1), idempotencyKey, []string{"send"}, 400},
		{http.MethodPost, base + "/start", strings.Replace(start, `"payload":`, `"public":true,"payload":`, 1), idempotencyKey, []string{"send"}, 400},
		{http.MethodPost, base + "/start", strings.Replace(start, `"payload":`, `"options":{"input-push-channel":"channel"},"payload":`, 1), idempotencyKey, []string{"send"}, 400},
		{http.MethodPost, base + "/start", strings.Replace(start, `"payload":`, `"options":{"timestamp":2.5},"payload":`, 1), idempotencyKey, []string{"send"}, 400},
		{http.MethodPost, base + "/start", strings.Replace(start, `"payload":`, `"options":{"expiration":true},"payload":`, 1), idempotencyKey, []string{"send"}, 400},
		{http.MethodPost, base + "/start", strings.Replace(start, `"payload":`, `"options":{"ttl":-1},"payload":`, 1), idempotencyKey, []string{"send"}, 400},
		{http.MethodPost, base + "/start", start, idempotencyKey, []string{"send"}, 202},
		{http.MethodPost, base + "/update", `{"payload":{"state":"new"}}`, uuid.NewString(), []string{"send"}, 202},
		{http.MethodPost, base + "/end", `{}`, uuid.NewString(), []string{"send"}, 202},
		{http.MethodGet, base, "", "", []string{"send"}, 403},
		{http.MethodGet, base, "", "", []string{"read"}, 200},
		{http.MethodGet, base + "/dispatches/" + store.dispatch.String(), "", "", []string{"read"}, 200},
		{http.MethodGet, base + "/dispatches/" + uuid.NewString(), "", "", []string{"read"}, 404},
		{http.MethodPut, bindingPath, binding, "", []string{"send"}, 403},
		{http.MethodPut, bindingPath, strings.Replace(binding, `"registrationId":`, `"token":"apns-secret-token","registrationId":`, 1), "", []string{"devices:write"}, 400},
		{http.MethodPut, bindingPath, strings.Replace(tokenBinding, `"localActivityId":`, `"providerConfigId":"untrusted","localActivityId":`, 1), "", []string{"devices:write"}, 400},
		{http.MethodPut, bindingPath, binding, "", []string{"devices:write"}, 200},
		{http.MethodPut, bindingPath, tokenBinding, "", []string{"devices:write"}, 200},
	} {
		result := request(tc.method, tc.path, tc.body, tc.key, tc.scopes)
		if result.Code != tc.want {
			t.Errorf("%s %s => %d (%s), want %d", tc.method, tc.path, result.Code, result.Body.String(), tc.want)
		}
		if strings.Contains(result.Body.String(), "secret") {
			t.Errorf("%s %s response exposed content state", tc.method, tc.path)
		}
	}
	result := request(http.MethodGet, base+"/dispatches/"+store.dispatch.String(), "", "", []string{"read"})
	var counts map[string]json.RawMessage
	if err := json.Unmarshal(result.Body.Bytes(), &counts); err != nil || string(counts["failedCount"]) != "4" ||
		string(counts["failureCount"]) != "9" || string(counts["skippedCount"]) != "2" || string(counts["unknownCount"]) != "3" {
		t.Errorf("unexpected dispatch outcomes: %s (%v)", result.Body, err)
	}
	if len(store.creates) != 3 || store.creates[0].UserUID != userID || store.creates[0].TenantID != store.tenant ||
		store.creates[0].OperationID.String() != idempotencyKey || store.creates[1].Action != model.LiveActivityActionUpdate ||
		store.creates[2].Action != model.LiveActivityActionEnd {
		t.Fatal("tenant dispatch requests did not reach storage as expected")
	}
	if len(store.bindings) != 2 || store.bindings[0].InstanceID != instance || store.bindings[0].DeviceID != installation ||
		store.bindings[0].TenantID != store.tenant || store.bindings[0].OwnershipVersion != 2 || store.bindings[0].ExpectedBindingVersion != 0 ||
		store.bindings[1].Token != "apns-secret-token" || store.bindings[1].ExpectedBindingVersion != 0 || store.bindings[1].RegistrationID != "" {
		t.Fatal("tenant instance binding did not reach storage as expected")
	}
}
