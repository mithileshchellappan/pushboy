package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantLiveActivityRegistrationHTTP(t *testing.T) {
	ctx := t.Context()
	store := openTenantUserSendTestStore(t, ctx)
	providers, err := storage.NewTenantProviderStore(store, "fixture", `{"fixture":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if err != nil {
		t.Fatal(err)
	}
	router := New(store, nil, nil, providers).setupRouter()

	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := json.Marshal(map[string]string{
		"type": "service_account", "project_id": "dummy-project", "private_key_id": "fixture",
		"client_email": "push@dummy-project.iam.gserviceaccount.com", "token_uri": "https://oauth2.googleapis.com/token",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})),
	})
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := func(name string) (storage.ServerKeyAccess, string, uuid.UUID) {
		t.Helper()
		var key string
		if err := store.BootstrapTenant(ctx, name, func(_ storage.Tenant, issued string) error {
			key = issued
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		actor, err := store.AuthenticateServerKey(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		route, err := providers.Create(ctx, actor.TenantID, storage.TenantProviderNamespace{
			Provider: "fcm", Environment: "production", ApplicationID: "dummy-project",
		}, true, credentials)
		if err != nil {
			t.Fatal(err)
		}
		return actor, key, route.ID
	}
	actor, key, routeID := bootstrap("tenant-a")
	_, foreignKey, foreignRoute := bootstrap("tenant-b")
	_, readKey, err := store.IssueServerKey(ctx, actor, []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	const firstToken, secondToken, siblingToken = "fcm-fixture-first", "fcm-fixture-rotated", "fcm-fixture-sibling"
	request := func(method, path, key, body string, status int, out any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != status || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got status %d, want %d", method, path, res.Code, status)
		}
		if strings.Contains(res.Body.String(), firstToken) || strings.Contains(res.Body.String(), secondToken) ||
			strings.Contains(res.Body.String(), siblingToken) || strings.Contains(res.Body.String(), `"token"`) {
			t.Fatalf("%s %s exposed registration token material", method, path)
		}
		if out != nil {
			if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	devicePath, siblingPath := "/v1/devices/"+uuid.NewString(), "/v1/devices/"+uuid.NewString()
	var owner storage.TenantUser
	request("POST", "/v1/users", key, `{"identity":{"namespace":"accounts","externalId":"first"}}`, 201, &owner)
	var device storage.TenantInstallation
	enrollment := fmt.Sprintf(`{"uid":%q}`, owner.UID)
	request("PUT", devicePath, key, enrollment, 201, &device)
	request("PUT", siblingPath, key, enrollment, 201, nil)
	registrations := devicePath + "/live-activity-registrations"
	siblingRegistrations := siblingPath + "/live-activity-registrations"
	firstType := devicePath + "/live-activity-settings/Match"
	secondType := devicePath + "/live-activity-settings/Qualifying"
	membershipPath := "/v1/users/" + device.UID.String() + "/topics"
	if _, err := store.CreateTenantTopic(ctx, actor.TenantID, "events", "Events"); err != nil {
		t.Fatal(err)
	}
	request("PUT", membershipPath+"/events?lane=liveActivity", key, "", 204, nil)
	checkDefaults := func() {
		t.Helper()
		var setting storage.TenantLiveActivitySetting
		request("GET", firstType, readKey, "", 200, &setting)
		if setting.AutoStartEnabled || setting.BindingVersion != 0 || setting.SelectedStartRegistrationID != nil {
			t.Fatalf("unexpected default setting: %+v", setting)
		}
		var memberships []storage.TenantTopicMembership
		request("GET", membershipPath, readKey, "", 200, &memberships)
		if len(memberships) != 1 || memberships[0].TopicID != "events" ||
			memberships[0].LiveActivitySubscribedAt == nil || memberships[0].NormalSubscribedAt != nil {
			t.Fatalf("LA-only membership was altered: %+v", memberships)
		}
	}
	checkDefaults()

	registerBody := func(route uuid.UUID, role, token string) string {
		return fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":%d,"expectedRegistrationVersion":0,"providerConfigId":%q,"role":%q,"token":%q}`,
			uuid.New(), device.OwnershipVersion, route, role, token)
	}
	signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encodedKey, err := x509.MarshalECPrivateKey(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	apnsCredentials, err := json.Marshal(storage.APNsCredentials{
		KeyID: "AAAAAAAAAA", TeamID: "BBBBBBBBBB",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: encodedKey})),
	})
	if err != nil {
		t.Fatal(err)
	}
	apns, err := providers.Create(ctx, actor.TenantID, storage.TenantProviderNamespace{
		Provider: "apns", Environment: "sandbox", ApplicationID: "com.example.fixture",
	}, true, apnsCredentials)
	if err != nil {
		t.Fatal(err)
	}
	request("PUT", registrations, key, registerBody(apns.ID, "update", "deadbeef"), 400, nil)
	apnsBody := strings.TrimSuffix(registerBody(apns.ID, "start", "aabb"), "}") + `,"supportsUpdateToken":true}`
	var apnsStart storage.TenantLiveActivityRegistration
	request("PUT", siblingRegistrations, key, apnsBody, 200, &apnsStart)
	if !apnsStart.SupportsUpdateToken || apnsStart.SupportsBroadcastChannels {
		t.Fatalf("private APNs capability: %+v", apnsStart)
	}
	var apnsReplay storage.TenantLiveActivityRegistration
	request("PUT", siblingRegistrations, key, apnsBody, 200, &apnsReplay)
	if apnsReplay != apnsStart {
		t.Fatalf("APNs capability replay: %+v", apnsReplay)
	}
	request("PUT", siblingRegistrations, key, strings.Replace(apnsBody, `"supportsUpdateToken":true`, `"supportsUpdateToken":false`, 1), 409, nil)

	start := registerBody(routeID, "update", firstToken)
	request("GET", registrations, "", "", 401, nil)
	request("GET", firstType, foreignKey, "", 404, nil)
	request("GET", registrations, foreignKey, "", 404, nil)
	request("PUT", registrations, readKey, start, 403, nil)
	request("PUT", registrations, key, registerBody(foreignRoute, "update", firstToken), 404, nil)
	request("PUT", registrations, key, registerBody(routeID, "start", firstToken), 400, nil)
	request("PUT", registrations, key, strings.TrimSuffix(start, "}")+`,"supportsUpdateToken":false}`, 400, nil)
	var first, replay storage.TenantLiveActivityRegistration
	request("PUT", registrations, key, start, 200, &first)
	request("PUT", registrations, key, start, 200, &replay)
	if first.ID == uuid.Nil || first.RegistrationVersion != 1 || !first.Valid || first != replay {
		t.Fatalf("first or replayed registration: %+v / %+v", first, replay)
	}
	checkDefaults()
	request("GET", devicePath+"/push-registration", readKey, "", 404, nil)
	request("PUT", siblingRegistrations, key, start, 409, nil)
	var sibling storage.TenantLiveActivityRegistration
	request("PUT", siblingRegistrations, key, registerBody(routeID, "update", siblingToken), 200, &sibling)

	settingBody := func(enabled bool, version int64, registrationID uuid.UUID) string {
		body := fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":%d,"expectedBindingVersion":%d,"autoStartEnabled":%t`,
			uuid.New(), device.OwnershipVersion, version, enabled)
		if registrationID != uuid.Nil {
			body += fmt.Sprintf(`,"selectedStartRegistrationId":%q`, registrationID)
		}
		return body + "}"
	}
	firstEnable, secondEnable := settingBody(true, 0, first.ID), settingBody(true, 0, first.ID)
	request("PUT", firstType, readKey, firstEnable, 403, nil)
	request("PUT", firstType, key, settingBody(true, 0, uuid.Nil), 400, nil)
	request("PUT", siblingPath+"/live-activity-settings/Match", key, firstEnable, 404, nil)
	request("PUT", firstType, key, firstEnable, 200, nil)
	request("PUT", firstType, key, firstEnable, 200, nil)
	request("PUT", firstType, key, settingBody(false, 0, uuid.Nil), 409, nil)
	request("PUT", secondType, key, secondEnable, 200, nil)

	rotate := fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":%d,"expectedRegistrationId":%q,"expectedRegistrationVersion":1,"providerConfigId":%q,"role":"update","token":%q}`,
		uuid.New(), device.OwnershipVersion, first.ID, routeID, secondToken)
	var rotated storage.TenantLiveActivityRegistration
	request("PUT", registrations, key, rotate, 200, &rotated)
	if rotated.ID == first.ID || rotated.RegistrationVersion != 2 || !rotated.Valid {
		t.Fatalf("rotation did not issue a new registration: %+v", rotated)
	}
	assertSetting := func(path string, enabled bool, version int64, id uuid.UUID) {
		t.Helper()
		var setting storage.TenantLiveActivitySetting
		request("GET", path, key, "", 200, &setting)
		if setting.AutoStartEnabled != enabled || setting.BindingVersion != version ||
			(enabled && (setting.SelectedStartRegistrationID == nil || *setting.SelectedStartRegistrationID != id)) ||
			(!enabled && setting.SelectedStartRegistrationID != nil) {
			t.Fatalf("setting: %+v", setting)
		}
	}
	assertSetting(firstType, true, 2, rotated.ID)
	assertSetting(secondType, true, 2, rotated.ID)
	request("PUT", firstType, key, firstEnable, 409, nil)
	request("PUT", registrations, key, start, 409, nil)

	firstDisable := settingBody(false, 2, uuid.Nil)
	request("PUT", firstType, key, firstDisable, 200, nil)
	assertSetting(firstType, false, 3, uuid.Nil)
	assertSetting(secondType, true, 2, rotated.ID)
	disable := fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":%d,"expectedRegistrationId":%q,"expectedRegistrationVersion":2,"disable":true}`,
		uuid.New(), device.OwnershipVersion, rotated.ID)
	request("PUT", registrations, key, disable, 200, nil)
	request("PUT", registrations, key, disable, 200, &replay)
	assertSetting(secondType, false, 3, uuid.Nil)
	var active []storage.TenantLiveActivityRegistration
	request("GET", registrations, key, "", 200, &active)
	if len(active) != 1 || active[0] != replay || replay.ID != rotated.ID || replay.Valid || replay.InvalidatedAt.IsZero() {
		t.Fatalf("disabled current registration: %+v", active)
	}
	request("PUT", firstType, key, settingBody(true, 3, rotated.ID), 404, nil)
	request("PUT", siblingRegistrations, key, registerBody(routeID, "update", secondToken), 409, nil)

	claimTargetPath := "/v1/devices/" + uuid.NewString()
	request("PUT", claimTargetPath, key, "{}", 201, nil)
	claimTarget := claimTargetPath + "/live-activity-registrations"
	var bound struct {
		Source storage.TenantPushClaimSource `json:"source"`
	}
	claimRequest := registerBody(routeID, "update", secondToken)
	request("PUT", claimTarget, key, claimRequest, 409, &bound)
	if bound.Source.RegistrationID != rotated.ID || bound.Source.RegistrationVersion != 3 ||
		bound.Source.OwnershipVersion != device.OwnershipVersion {
		t.Fatalf("unexpected bound endpoint evidence: %+v", bound.Source)
	}
	withSource := func(source storage.TenantPushClaimSource) string {
		t.Helper()
		value, err := json.Marshal(source)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(claimRequest, "}") + `,"source":` + string(value) + "}"
	}
	stale := bound.Source
	stale.OwnershipVersion++
	request("POST", claimTarget+"/claim", key, withSource(stale), 409, nil)
	request("POST", claimTarget+"/claim", foreignKey, withSource(bound.Source), 404, nil)
	foreignDevicePath := "/v1/devices/" + uuid.NewString()
	request("PUT", foreignDevicePath, foreignKey, "{}", 201, nil)
	var foreignRegistration storage.TenantLiveActivityRegistration
	request("PUT", foreignDevicePath+"/live-activity-registrations", foreignKey, registerBody(foreignRoute, "update", secondToken), 200, &foreignRegistration)
	foreignSource := storage.TenantPushClaimSource{RegistrationID: foreignRegistration.ID, RegistrationVersion: 1, OwnershipVersion: 1}
	request("POST", claimTarget+"/claim", key, withSource(foreignSource), 409, nil)
	request("POST", claimTarget+"/claim", readKey, withSource(bound.Source), 403, nil)
	var claimed storage.TenantLiveActivityRegistration
	request("POST", claimTarget+"/claim", key, withSource(bound.Source), 200, &claimed)
	if !claimed.Valid || claimed.ID == rotated.ID || claimed.RegistrationVersion != 1 {
		t.Fatalf("claimed endpoint metadata: %+v", claimed)
	}
	var claimReplay storage.TenantLiveActivityRegistration
	request("POST", claimTarget+"/claim", key, withSource(bound.Source), 200, &claimReplay)
	if claimReplay != claimed {
		t.Fatalf("claim replay: %+v, want %+v", claimReplay, claimed)
	}
	assertSetting(claimTargetPath+"/live-activity-settings/Match", false, 0, uuid.Nil)

	var nextOwner storage.TenantUser
	request("POST", "/v1/users", key, `{"identity":{"namespace":"accounts","externalId":"second"}}`, 201, &nextOwner)
	identify := fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":%d,"uid":%q}`,
		uuid.New(), device.OwnershipVersion, nextOwner.UID)
	request("POST", devicePath+"/identify", key, identify, 200, nil)
	request("PUT", registrations, key, disable, 409, nil)
	request("PUT", firstType, key, firstDisable, 409, nil)
	request("DELETE", "/v1/users/"+nextOwner.UID.String(), key, "", 204, nil)
	request("GET", registrations, key, "", 410, nil)
	request("GET", firstType, key, "", 410, nil)
	active = nil
	request("GET", siblingRegistrations, key, "", 200, &active)
	if len(active) != 2 || !slices.Contains(active, sibling) || !slices.Contains(active, apnsStart) {
		t.Fatalf("sibling registration changed: %+v", active)
	}
	request("POST", claimTarget+"/claim", key, withSource(bound.Source), 200, &claimReplay)
	if claimReplay != claimed {
		t.Fatalf("claim retry after source deletion: %+v", claimReplay)
	}
}
