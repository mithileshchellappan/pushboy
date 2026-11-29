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
}

func (s *installationWireStore) AuthenticateServerKey(_ context.Context, key string) (storage.ServerKeyAccess, error) {
	return storage.ServerKeyAccess{TenantID: s.tenantID, Scopes: []string{key}}, nil
}

func (s *installationWireStore) EnrollInstallation(_ context.Context, tenantID, deviceID uuid.UUID, obs storage.InstallationObservations) (storage.TenantInstallation, bool, error) {
	s.t.Helper()
	s.calls++
	if tenantID != s.tenantID || deviceID != s.deviceID || obs.Location == nil ||
		obs.Location.Latitude != 0 || obs.Location.Longitude != 0 || obs.Location.Source != "🌍" {
		s.t.Fatalf("enrollment observations or scope did not match")
	}
	return storage.TenantInstallation{ID: deviceID, UID: uuid.New(), OwnershipVersion: 1}, true, nil
}

func (s *installationWireStore) RegisterPush(_ context.Context, tenantID, deviceID uuid.UUID, req storage.TenantPushRegistrationChange) (storage.TenantPushRegistration, error) {
	s.t.Helper()
	s.calls++
	if tenantID != s.tenantID || deviceID != s.deviceID || req.ProviderConfigID != s.providerID ||
		req.ExpectedRegistrationID != nil || req.ExpectedRegistrationVersion != 0 ||
		req.Token != strings.Repeat("A", storage.MaxPushRegistrationTokenBytes) {
		s.t.Fatalf("registration request or scope did not match")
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
