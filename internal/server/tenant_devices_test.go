package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

type installationWireStore struct {
	tenantStore
	tenantID, deviceID, providerID uuid.UUID
	t                              *testing.T
	calls                          int
	source                         storage.TenantPushClaimSource
	owner                          *uuid.UUID
}

func (s *installationWireStore) AuthenticateServerKey(_ context.Context, key string) (storage.ServerKeyAccess, error) {
	return storage.ServerKeyAccess{TenantID: s.tenantID, Scopes: strings.Split(key, ",")}, nil
}

func (s *installationWireStore) EnrollInstallation(_ context.Context, tenantID, deviceID uuid.UUID, obs storage.InstallationObservations, owner *uuid.UUID) (storage.TenantInstallation, bool, error) {
	s.t.Helper()
	s.calls++
	if tenantID != s.tenantID || deviceID != s.deviceID || obs.Location == nil ||
		obs.Location.Latitude != 0 || obs.Location.Longitude != 0 || obs.Location.Source != "🌍" {
		s.t.Fatalf("enrollment observations or scope did not match")
	}
	uid := uuid.New()
	if (owner == nil) != (s.owner == nil) || owner != nil && *owner != *s.owner {
		s.t.Fatalf("enrollment owner = %v, want %v", owner, s.owner)
	}
	if owner != nil {
		uid = *owner
	}
	return storage.TenantInstallation{ID: deviceID, UID: uid, OwnershipVersion: 1}, true, nil
}

func (s *installationWireStore) RegisterPush(_ context.Context, tenantID, deviceID uuid.UUID, req storage.TenantPushRegistrationChange) (storage.TenantPushRegistration, error) {
	s.t.Helper()
	s.calls++
	if tenantID != s.tenantID || deviceID != s.deviceID || req.ProviderConfigID != s.providerID ||
		req.ExpectedRegistrationID != nil || req.ExpectedRegistrationVersion != 0 ||
		req.Token != strings.Repeat("A", storage.MaxPushRegistrationTokenBytes) {
		s.t.Fatalf("registration request or scope did not match")
	}
	if s.source.RegistrationID != uuid.Nil {
		return storage.TenantPushRegistration{}, &storage.PushEndpointBoundError{Source: s.source}
	}
	return storage.TenantPushRegistration{ID: uuid.New(), ProviderConfigID: s.providerID, Provider: model.FCM, RegistrationVersion: 1, Valid: true}, nil
}

func (s *installationWireStore) ClaimPush(_ context.Context, tenantID, deviceID uuid.UUID, change storage.TenantPushRegistrationChange, claim storage.TenantPushClaim) (storage.TenantPushRegistration, error) {
	s.t.Helper()
	s.calls++
	if tenantID != s.tenantID || deviceID != s.deviceID || change.ProviderConfigID != s.providerID ||
		change.ExpectedRegistrationID != nil || change.ExpectedRegistrationVersion != 0 ||
		change.Token != strings.Repeat("A", storage.MaxPushRegistrationTokenBytes) ||
		claim.Source != s.source || claim.ExpectedOwnershipVersion != 4 {
		s.t.Fatalf("claim request or scope did not match")
	}
	return storage.TenantPushRegistration{ID: uuid.New(), ProviderConfigID: s.providerID, Provider: model.FCM, RegistrationVersion: 1, Valid: true}, nil
}

func TestInstallationRequestValidation(t *testing.T) {
	store := &installationWireStore{tenantID: uuid.New(), deviceID: uuid.New(), providerID: uuid.New(), t: t}
	router := New(store, nil, nil, nil).setupRouter()
	base := "/v1/devices/" + strings.ToUpper(store.deviceID.String())
	tokenPayload := func(token, slot string) string {
		return fmt.Sprintf(`{"operationId":%q,"providerConfigId":%q,"token":"%s"%s}`,
			uuid.NewString(), store.providerID.String(), token, slot)
	}
	const firstSlot = `,"expectedRegistrationVersion":0`
	fullToken := strings.Repeat(`\u0041`, storage.MaxPushRegistrationTokenBytes)
	goodLocation := `{"location":{"latitude":0,"longitude":0,"source":"\ud83c\udf0d","observedAt":"2026-11-27\u005408:00:00Z"}}`
	for _, tc := range []struct {
		name, suffix, body string
		status, calls      int
	}{
		{"duplicate decoded field", "", `{"os":"iOS","\u006fs":"Android"}`, 400, 0},
		{"case-sensitive field", "", `{"OS":"iOS"}`, 400, 0},
		{"null observation", "", `{"os": null }`, 400, 0},
		{"null object", "", `null`, 400, 0},
		{"trailing object", "", `{} {}`, 400, 0},
		{"unpaired surrogate", "", `{"os":"\ud800"}`, 400, 0},
		{"invalid UTF-8", "", "{\"os\":\"\xff\"}", 400, 0},
		{"missing zero coordinate", "", strings.Replace(goodLocation, `"latitude":0,`, "", 1), 400, 0},
		{"zero coordinates and valid Unicode pair", "", goodLocation, 201, 1},
		{"omitted initial version", "/push-registration", tokenPayload("abcd", ""), 400, 0},
		{"positive version without ID", "/push-registration", tokenPayload("abcd", `,"expectedRegistrationVersion":1`), 400, 0},
		{"null current ID", "/push-registration", tokenPayload("abcd", firstSlot+`,"expectedRegistrationId":null`), 400, 0},
		{"fully escaped maximum token", "/push-registration", tokenPayload(fullToken, firstSlot), 200, 1},
		{"decoded token limit", "/push-registration", tokenPayload(fullToken+"A", firstSlot), 400, 0},
		{"encoded body limit", "/push-registration", tokenPayload("abcd", firstSlot) + strings.Repeat(" ", maxPushRegistrationRequestBytes), 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.t, store.calls = t, 0
			req := httptest.NewRequest(http.MethodPut, base+tc.suffix, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer devices:write")
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.status || store.calls != tc.calls {
				t.Fatalf("status = %d, calls = %d, want %d and %d: %s", res.Code, store.calls, tc.status, tc.calls, res.Body)
			}
		})
	}
}

func TestInstallationEnrollmentOwnerScope(t *testing.T) {
	owner := uuid.New()
	store := &installationWireStore{tenantID: uuid.New(), deviceID: uuid.New(), owner: &owner}
	router := New(store, nil, nil, nil).setupRouter()
	path := "/v1/devices/" + store.deviceID.String()
	body := fmt.Sprintf(`{"uid":%q,"location":{"latitude":0,"longitude":0,"source":"🌍","observedAt":"2026-11-27T08:00:00Z"}}`, owner)
	for _, tc := range []struct {
		name, scope, body string
		status            int
	}{
		{"both scopes", "devices:write,users:write", body, 201},
		{"device scope only", "devices:write", body, 403},
		{"user scope only", "users:write", body, 403},
		{"zero UID", "devices:write,users:write", strings.Replace(body, owner.String(), uuid.Nil.String(), 1), 400},
		{"null UID", "devices:write,users:write", `{"uid":null}`, 400},
		{"invalid UID", "devices:write,users:write", `{"uid":"not-a-uuid"}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.t, store.calls = t, 0
			req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.scope)
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", res.Code, tc.status, res.Body)
			}
			if tc.status == 201 {
				if store.calls != 1 || !strings.Contains(res.Body.String(), fmt.Sprintf(`"uid":%q`, owner)) {
					t.Fatalf("calls = %d, response = %s, want owner %s", store.calls, res.Body, owner)
				}
			} else if store.calls != 0 {
				t.Fatalf("unauthorized or invalid request reached the store")
			}
		})
	}
}

func TestPushClaimWire(t *testing.T) {
	store := &installationWireStore{
		tenantID: uuid.New(), deviceID: uuid.New(), providerID: uuid.New(),
		source: storage.TenantPushClaimSource{RegistrationID: uuid.New(), RegistrationVersion: 2, OwnershipVersion: 3},
	}
	router := New(store, nil, nil, nil).setupRouter()
	path := "/v1/devices/" + store.deviceID.String() + "/push-registration"
	source := fmt.Sprintf(`{"registrationId":%q,"registrationVersion":2,"ownershipVersion":3}`, store.source.RegistrationID)
	fields := fmt.Sprintf(`"operationId":%q,"providerConfigId":%q,"token":"%s","expectedRegistrationVersion":0`,
		uuid.New(), store.providerID, strings.Repeat(`\u0041`, storage.MaxPushRegistrationTokenBytes))
	claimBody := fmt.Sprintf(`{%s,"expectedOwnershipVersion":4,"source":%s}`, fields, source)
	for _, tc := range []struct {
		name, method, suffix, scope, body string
		status, calls                     int
	}{
		{"bound endpoint", http.MethodPut, "", "devices:write", "{" + fields + "}", 409, 1},
		{"fully escaped maximum token", http.MethodPost, "/claim", "devices:write", claimBody, 200, 1},
		{"requires device scope", http.MethodPost, "/claim", "read", claimBody, 403, 0},
		{"claim fields rejected on PUT", http.MethodPut, "", "devices:write", claimBody, 400, 0},
		{"missing source", http.MethodPost, "/claim", "devices:write", fmt.Sprintf(`{%s,"expectedOwnershipVersion":4}`, fields), 400, 0},
		{"null source", http.MethodPost, "/claim", "devices:write", strings.Replace(claimBody, source, "null", 1), 400, 0},
		{"duplicate source field", http.MethodPost, "/claim", "devices:write", strings.Replace(claimBody, `"ownershipVersion":3`, `"ownershipVersion":2,"ownershipVersion":3`, 1), 400, 0},
		{"zero source registration ID", http.MethodPost, "/claim", "devices:write", strings.Replace(claimBody, store.source.RegistrationID.String(), uuid.Nil.String(), 1), 400, 0},
		{"fractional source registration version", http.MethodPost, "/claim", "devices:write", strings.Replace(claimBody, `"registrationVersion":2`, `"registrationVersion":2.5`, 1), 400, 0},
		{"zero target ownership version", http.MethodPost, "/claim", "devices:write", strings.Replace(claimBody, `"expectedOwnershipVersion":4`, `"expectedOwnershipVersion":0`, 1), 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.t, store.calls = t, 0
			req := httptest.NewRequest(tc.method, path+tc.suffix, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+tc.scope)
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.status || store.calls != tc.calls {
				t.Fatalf("status = %d, calls = %d, want %d and %d: %s", res.Code, store.calls, tc.status, tc.calls, res.Body)
			}
			if tc.status == 409 && (res.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(res.Body.String()) != `{"source":`+source+`}`) {
				t.Fatalf("unexpected bound endpoint response: %s", res.Body)
			}
		})
	}
}
