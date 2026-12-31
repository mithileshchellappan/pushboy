package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
	"github.com/mithileshchellappan/pushboy/internal/workers"
)

func testAPNsKey(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}))
	return key, privateKey
}

func newAPNsCredentials(t *testing.T, kid string) (*ecdsa.PrivateKey, json.RawMessage, string) {
	t.Helper()
	key, privateKey := testAPNsKey(t)
	credentials, err := json.Marshal(storage.APNsCredentials{KeyID: kid, TeamID: "Z1Y2X3W4V5", PrivateKey: privateKey})
	if err != nil {
		t.Fatal(err)
	}
	return key, credentials, strings.SplitN(privateKey, "\n", 3)[1]
}

func TestTenantUserSendIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store := openTenantUserSendTestStore(t, ctx)
	providers, err := storage.NewTenantProviderStore(store, "test-key", `{"test-key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if err != nil {
		t.Fatal(err)
	}

	jobs := newTenantJobQueue(4)
	router := New(store, jobs, nil, providers).setupRouter()

	const providersPath = "/v1/providers"
	const providerKeyID = "test-key"
	const invalidCredential = "malformed-fixture-private-key"
	secrets := []string{providerKeyID, invalidCredential, "Z1Y2X3W4V5"}
	var routeIDs []string
	requestRouter := func(reqCtx context.Context, method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(reqCtx, method, path, strings.NewReader(body))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	request := func(method, path, bearer, body string, want int, response any) *httptest.ResponseRecorder {
		t.Helper()
		res := requestRouter(ctx, method, path, bearer, body)
		responseBody := res.Body.String()
		for _, secret := range secrets {
			if strings.Contains(responseBody, secret) {
				t.Fatalf("%s %s leaked provider or key material", method, path)
			}
		}
		if path == providersPath || strings.HasPrefix(path, providersPath+"/") {
			if res.Header().Get("Cache-Control") != "no-store" ||
				strings.Contains(responseBody, "PRIVATE KEY") ||
				strings.Contains(responseBody, `"credentials"`) || strings.Contains(responseBody, `"privateKey"`) ||
				strings.Contains(responseBody, `"credentialCiphertext"`) || strings.Contains(responseBody, `"credentialNonce"`) {
				t.Fatalf("%s %s returned cacheable provider data or credential material", method, path)
			}
		} else if !strings.HasSuffix(path, "/push-registration") {
			for _, routeID := range routeIDs {
				if strings.Contains(responseBody, routeID) {
					t.Fatalf("%s %s exposed a provider route ID", method, path)
				}
			}
		}
		if res.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.Code, want, responseBody)
		}
		if response != nil {
			if err := json.Unmarshal(res.Body.Bytes(), response); err != nil {
				t.Fatal(err)
			}
		}
		return res
	}

	const usersPath = "/v1/users"
	const identityBody = `{"identity":{"namespace":"account","externalId":"shared-customer"}}`
	const identifiedRequest = `{"requestId":"27ab5444-384b-4a2e-bd05-f91a73e1a60c","identity":{"namespace":"account","externalId":"shared-customer"}}`
	const anonymousRequest = `{"requestId":"6751e98e-ca46-48e7-8854-5b7e60160cc9"}`
	const bundle = "com.example.shared"
	const lostTitle = "received-without-reply"
	const retryTitle = "ownership-changed-before-retry"
	const movedTitle = "existing second account"
	const providerRejectedTitle = "provider rejected credentials"
	const mixedReadinessTitle = "mixed provider readiness"
	const healthyBundle = "com.example.healthy"
	type tenantFixture struct {
		id, uid, routeID uuid.UUID
		bearer, kid      string
		signingKey       *ecdsa.PrivateKey
	}
	createProviderBody := func(appID string, credentials json.RawMessage) string {
		return fmt.Sprintf(`{"provider":"apns","environment":"production","applicationId":%q,"credentials":%s}`, appID, credentials)
	}
	credentialsFor := func(kid string) (*ecdsa.PrivateKey, json.RawMessage) {
		t.Helper()
		key, credentials, secret := newAPNsCredentials(t, kid)
		secrets = append(secrets, kid, secret)
		return key, credentials
	}
	createTenant := func(name, kid string) tenantFixture {
		t.Helper()
		f := tenantFixture{kid: kid}
		err := store.BootstrapTenant(ctx, name, func(tenant storage.Tenant, bearer string) error {
			f.id, f.bearer = tenant.ID, bearer
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, f.bearer)
		var user storage.TenantUser
		request(http.MethodPost, usersPath, f.bearer, identifiedRequest, http.StatusCreated, &user)
		if user.UID == uuid.Nil || user.Kind != "identified" {
			t.Fatalf("unexpected created user: %+v", user)
		}
		var replay storage.TenantUser
		request(http.MethodPost, usersPath, f.bearer, identifiedRequest, http.StatusCreated, &replay)
		if replay != user {
			t.Fatalf("identified user replay = %+v, want %+v", replay, user)
		}
		var fetched storage.TenantUser
		request(http.MethodGet, usersPath+"/"+user.UID.String(), f.bearer, "", http.StatusOK, &fetched)
		if fetched != user {
			t.Fatalf("fetched user %+v differs from created user %+v", fetched, user)
		}
		f.uid = user.UID
		key, credentials := credentialsFor(kid)
		f.signingKey = key
		var route storage.TenantProvider
		response := request(http.MethodPost, providersPath, f.bearer, createProviderBody(bundle, credentials), http.StatusCreated, &route)
		if route.ID == uuid.Nil || !route.Ready || !route.Enabled || route.CredentialVersion != 1 ||
			route.Provider != "apns" || route.Environment != "production" || route.ApplicationID != bundle ||
			response.Header().Get("Location") != providersPath+"/"+route.ID.String() {
			t.Fatalf("unexpected created APNs route: %+v", route)
		}
		f.routeID = route.ID
		routeIDs = append(routeIDs, route.ID.String())
		return f
	}
	a := createTenant("user-send-a", "AAAA000001")
	b := createTenant("user-send-b", "BBBB000002")
	if a.uid == b.uid || a.routeID == b.routeID {
		t.Fatal("tenants with the same identity and provider namespaces share a user or route ID")
	}

	aUserPath := usersPath + "/" + a.uid.String()
	bUserPath := usersPath + "/" + b.uid.String()
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		request(method, aUserPath, b.bearer, "", http.StatusNotFound, nil)
		request(method, bUserPath, a.bearer, "", http.StatusNotFound, nil)
		request(method, usersPath+"/invalid-uid", a.bearer, "", http.StatusNotFound, nil)
		request(method, usersPath+"/"+uuid.NewString(), a.bearer, "", http.StatusNotFound, nil)
		request(method, aUserPath, "", "", http.StatusUnauthorized, nil)
	}
	request(http.MethodGet, usersPath, "", "", http.StatusUnauthorized, nil)
	request(http.MethodPost, usersPath, "", "{}", http.StatusUnauthorized, nil)
	request(http.MethodPost, usersPath, a.bearer, identityBody, http.StatusConflict, nil)
	request(http.MethodPost, usersPath, a.bearer, strings.Replace(identifiedRequest, "shared-customer", "other-customer", 1), http.StatusConflict, nil)
	request(http.MethodPost, usersPath, a.bearer, `{"requestId":"27ab5444-384b-4a2e-bd05-f91a73e1a60c"}`, http.StatusConflict, nil)
	for _, body := range []string{
		`{"id":"chosen-id"}`,
		`{"uid":"chosen-uid"}`,
		`{"requestId":""}`,
		`{"requestId":"00000000-0000-0000-0000-000000000000"}`,
		`{"requestId":"27AB5444-384B-4A2E-BD05-F91A73E1A60C"}`,
		`{"requestId":"27ab5444384b4a2ebd05f91a73e1a60c"}`,
		`{"requestId":42}`,
		`{"identity":{"namespace":"account","externalId":"customer","extra":true}}`,
		`{"identity":{"namespace":"account"}}`,
		`{} {}`,
		`null`,
	} {
		request(http.MethodPost, usersPath, a.bearer, body, http.StatusBadRequest, nil)
	}

	actor, err := store.AuthenticateServerKey(ctx, a.bearer)
	if err != nil {
		t.Fatal(err)
	}
	_, readKey, err := store.IssueServerKey(ctx, actor, []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, writeKey, err := store.IssueServerKey(ctx, actor, []string{"users:write"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, devicesKey, err := store.IssueServerKey(ctx, actor, []string{"devices:write"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, manageKey, err := store.IssueServerKey(ctx, actor, []string{"providers:manage"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	secrets = append(secrets, readKey, writeKey, devicesKey, manageKey)
	request(http.MethodGet, aUserPath, readKey, "", http.StatusOK, nil)
	request(http.MethodGet, aUserPath, writeKey, "", http.StatusForbidden, nil)
	request(http.MethodGet, usersPath, writeKey, "", http.StatusForbidden, nil)
	request(http.MethodPost, usersPath, readKey, "{}", http.StatusForbidden, nil)
	request(http.MethodDelete, aUserPath, readKey, "", http.StatusForbidden, nil)

	aProviderPath := providersPath + "/" + a.routeID.String()
	var route storage.TenantProvider
	request(http.MethodGet, aProviderPath, readKey, "", http.StatusOK, &route)
	if route.ID != a.routeID || !route.Ready || route.ReadinessReason != "" {
		t.Fatalf("unexpected ready route: %+v", route)
	}
	for _, fixture := range []tenantFixture{a, b} {
		var listed []storage.TenantProvider
		request(http.MethodGet, providersPath, fixture.bearer, "", http.StatusOK, &listed)
		if len(listed) != 1 || listed[0].ID != fixture.routeID {
			t.Fatalf("provider list did not isolate its tenant: %+v", listed)
		}
	}
	request(http.MethodGet, providersPath, manageKey, "", http.StatusForbidden, nil)
	request(http.MethodPost, providersPath, readKey, "{}", http.StatusForbidden, nil)
	request(http.MethodPut, aProviderPath, readKey, `{"credentialVersion":1,"enabled":false}`, http.StatusForbidden, nil)
	request(http.MethodGet, aProviderPath, b.bearer, "", http.StatusNotFound, nil)
	request(http.MethodPut, aProviderPath, b.bearer, `{"credentialVersion":1,"enabled":false}`, http.StatusNotFound, nil)
	nextKey, nextCredentials := credentialsFor("AAAA000003")
	request(http.MethodPost, providersPath, manageKey, createProviderBody(bundle, nextCredentials), http.StatusConflict, nil)
	request(http.MethodPost, providersPath, manageKey, createProviderBody("com.example.invalid",
		json.RawMessage(fmt.Sprintf(`{"keyId":"AAAA000003","teamId":"Z1Y2X3W4V5","privateKey":%q}`, invalidCredential))), http.StatusBadRequest, nil)

	var anonymous, otherAnonymous storage.TenantUser
	for _, tenant := range []struct {
		bearer string
		user   *storage.TenantUser
	}{{writeKey, &anonymous}, {b.bearer, &otherAnonymous}} {
		request(http.MethodPost, usersPath, tenant.bearer, anonymousRequest, http.StatusCreated, tenant.user)
		if tenant.user.Kind != "anonymous" || tenant.user.UID == uuid.Nil {
			t.Fatalf("unexpected anonymous user: %+v", tenant.user)
		}
		var replay storage.TenantUser
		request(http.MethodPost, usersPath, tenant.bearer, anonymousRequest, http.StatusCreated, &replay)
		if replay != *tenant.user {
			t.Fatalf("anonymous user replay = %+v, want %+v", replay, *tenant.user)
		}
	}
	if anonymous.UID == otherAnonymous.UID {
		t.Fatal("tenants with the same request ID share an anonymous UID")
	}
	request(http.MethodPost, usersPath, writeKey, `{"requestId":"6751e98e-ca46-48e7-8854-5b7e60160cc9","identity":{"namespace":"account","externalId":"other-customer"}}`, http.StatusConflict, nil)

	for _, body := range []string{"", "{}", `{"identity":null,"requestId":null}`} {
		var user storage.TenantUser
		request(http.MethodPost, usersPath, writeKey, body, http.StatusCreated, &user)
		if user.Kind != "anonymous" || user.UID == uuid.Nil || user.UID == anonymous.UID {
			t.Fatalf("unexpected anonymous user: %+v", user)
		}
		path := usersPath + "/" + user.UID.String()
		request(http.MethodDelete, path, writeKey, "", http.StatusNoContent, nil)
		request(http.MethodGet, path, readKey, "", http.StatusNotFound, nil)
		request(http.MethodDelete, path, writeKey, "", http.StatusNoContent, nil)
	}

	var firstPage, secondPage listResponse[storage.TenantUser]
	request(http.MethodGet, usersPath+"?limit=1", readKey, "", http.StatusOK, &firstPage)
	if len(firstPage.Items) != 1 || firstPage.Items[0] != anonymous || !firstPage.HasMore || firstPage.NextCursor == "" {
		t.Fatalf("unexpected first user page: %+v", firstPage)
	}
	nextUsers := usersPath + "?limit=1&cursor=" + url.QueryEscape(firstPage.NextCursor)
	request(http.MethodGet, nextUsers, readKey, "", http.StatusOK, &secondPage)
	if len(secondPage.Items) != 1 || secondPage.Items[0].UID != a.uid || secondPage.HasMore || secondPage.NextCursor != "" {
		t.Fatalf("unexpected second user page: %+v", secondPage)
	}
	request(http.MethodGet, nextUsers, b.bearer, "", http.StatusBadRequest, nil)
	request(http.MethodGet, usersPath+"?cursor=not-a-cursor", readKey, "", http.StatusBadRequest, nil)

	var secondUser storage.TenantUser
	request(http.MethodPost, usersPath, a.bearer, `{"identity":{"namespace":"account","externalId":"second-account"}}`, http.StatusCreated, &secondUser)
	secondAccount := a
	secondAccount.uid = secondUser.UID

	const linkedIdentity = `{"namespace":"crm","externalId":"customer-42"}`
	linkPath := usersPath + "/" + secondUser.UID.String() + "/identities"
	request(http.MethodPost, linkPath, readKey, linkedIdentity, http.StatusForbidden, nil)
	request(http.MethodPost, linkPath, b.bearer, linkedIdentity, http.StatusNotFound, nil)
	request(http.MethodPost, linkPath, writeKey, `{"namespace":"crm","externalId":"a","externalId":"b"}`, http.StatusBadRequest, nil)
	request(http.MethodPost, usersPath+"/"+anonymous.UID.String()+"/identities", writeKey, linkedIdentity, http.StatusConflict, nil)
	if res := request(http.MethodPost, linkPath, writeKey, linkedIdentity, http.StatusNoContent, nil); res.Body.Len() != 0 {
		t.Fatalf("link returned a response body: %s", res.Body)
	}
	request(http.MethodPost, linkPath, writeKey, linkedIdentity, http.StatusNoContent, nil)
	request(http.MethodPost, aUserPath+"/identities", writeKey, linkedIdentity, http.StatusConflict, nil)

	devicePath := func(id uuid.UUID) string { return "/v1/devices/" + id.String() }
	ownershipBody := func(version int64, uid uuid.UUID) string {
		fields := fmt.Sprintf(`"operationId":%q,"expectedOwnershipVersion":%d`, uuid.New(), version)
		if uid != uuid.Nil {
			fields += fmt.Sprintf(`,"uid":%q`, uid)
		}
		return "{" + fields + "}"
	}
	registrationBody := func(routeID uuid.UUID, token string, previous storage.TenantPushRegistration) string {
		fields := fmt.Sprintf(`"operationId":%q,"providerConfigId":%q,"token":%q,"expectedRegistrationVersion":%d`,
			uuid.New(), routeID, token, previous.RegistrationVersion)
		if previous.ID != uuid.Nil {
			fields += fmt.Sprintf(`,"expectedRegistrationId":%q`, previous.ID)
		}
		return "{" + fields + "}"
	}
	replaceRegistration := func(f tenantFixture, id uuid.UUID, token string, previous storage.TenantPushRegistration) storage.TenantPushRegistration {
		t.Helper()
		var registration storage.TenantPushRegistration
		request(http.MethodPut, devicePath(id)+"/push-registration", f.bearer,
			registrationBody(f.routeID, token, previous), http.StatusOK, &registration)
		if !registration.Valid || registration.ID == uuid.Nil || registration.ProviderConfigID != f.routeID ||
			registration.Provider != model.APNS || registration.RegistrationVersion != previous.RegistrationVersion+1 {
			t.Fatalf("unexpected push registration: %+v", registration)
		}
		return registration
	}
	getRegistration := func(f tenantFixture, id uuid.UUID) storage.TenantPushRegistration {
		t.Helper()
		var registration storage.TenantPushRegistration
		request(http.MethodGet, devicePath(id)+"/push-registration", f.bearer, "", http.StatusOK, &registration)
		return registration
	}
	enroll := func(f tenantFixture, id uuid.UUID, token string) (storage.TenantInstallation, storage.TenantPushRegistration) {
		t.Helper()
		path := devicePath(id)
		var device, refreshed storage.TenantInstallation
		request(http.MethodPut, path, f.bearer, `{"os":"iOS"}`, http.StatusCreated, &device)
		if device.ID != id || device.UID == uuid.Nil || device.UID == f.uid || device.OwnershipVersion != 1 {
			t.Fatalf("unexpected enrolled installation: %+v", device)
		}
		request(http.MethodPut, path, f.bearer, `{"osVersion":"26.2"}`, http.StatusOK, &refreshed)
		if refreshed != device {
			t.Fatalf("metadata refresh changed owner or version: before=%+v after=%+v", device, refreshed)
		}
		request(http.MethodGet, path+"/push-registration", f.bearer, "", http.StatusNotFound, nil)
		request(http.MethodPost, path+"/identify", f.bearer, ownershipBody(device.OwnershipVersion, f.uid), http.StatusOK, &device)
		if device.ID != id || device.UID != f.uid || device.OwnershipVersion != 2 {
			t.Fatalf("installation did not identify to existing user: %+v", device)
		}
		return device, replaceRegistration(f, id, token, storage.TenantPushRegistration{})
	}
	phoneID, tabletID := uuid.New(), uuid.New()
	aPhoneToken, aTabletToken, bPhoneToken := strings.Repeat("a1", 32), strings.Repeat("a2", 32), strings.Repeat("b1", 32)
	healthyToken := strings.Repeat("a3", 32)
	secrets = append(secrets, aPhoneToken, aTabletToken, bPhoneToken, healthyToken)
	aPhone, aPhoneReg := enroll(a, phoneID, aPhoneToken)
	aTablet, aTabletReg := enroll(a, tabletID, aTabletToken)
	bPhone, bPhoneReg := enroll(b, phoneID, bPhoneToken)
	if bPhone.UID == aPhone.UID || bPhoneReg.ID == aPhoneReg.ID {
		t.Fatal("tenants with the same installation UUID share an owner or registration")
	}
	phonePath, tabletPath := devicePath(phoneID), devicePath(tabletID)

	identifyTablet := ownershipBody(aTablet.OwnershipVersion, a.uid)
	request(http.MethodPost, tabletPath+"/identify", devicesKey, identifyTablet, http.StatusForbidden, nil)
	request(http.MethodPost, tabletPath+"/identify", writeKey, identifyTablet, http.StatusForbidden, nil)
	request(http.MethodPost, tabletPath+"/identify", a.bearer, ownershipBody(aTablet.OwnershipVersion, b.uid), http.StatusNotFound, nil)
	request(http.MethodPost, tabletPath+"/identify", b.bearer, ownershipBody(aTablet.OwnershipVersion, b.uid), http.StatusNotFound, nil)
	request(http.MethodPost, tabletPath+"/logout", b.bearer, ownershipBody(aTablet.OwnershipVersion, uuid.Nil), http.StatusNotFound, nil)
	request(http.MethodGet, tabletPath+"/push-registration", b.bearer, "", http.StatusNotFound, nil)
	request(http.MethodPut, tabletPath+"/push-registration", b.bearer,
		registrationBody(b.routeID, bPhoneToken, storage.TenantPushRegistration{}), http.StatusNotFound, nil)
	request(http.MethodGet, phonePath+"/push-registration", devicesKey, "", http.StatusForbidden, nil)

	healthy := a
	healthy.kid, healthy.signingKey = "AAAA000003", nextKey
	deliveryKeys := map[string]tenantFixture{
		"/3/device/" + aPhoneToken:  a,
		"/3/device/" + aTabletToken: a,
		"/3/device/" + bPhoneToken:  b,
		"/3/device/" + healthyToken: healthy,
	}
	var invalidSince atomic.Int64
	var healthyCalls atomic.Int32
	calls := make(chan string, 10)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected, ok := deliveryKeys[r.URL.Path]
		topic := bundle
		if r.URL.Path == "/3/device/"+healthyToken {
			topic = healthyBundle
		}
		if !ok || r.Method != http.MethodPost || r.Header.Get("apns-topic") != topic {
			t.Error("unexpected APNs path, method, or topic")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, err := jwt.Parse(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), func(token *jwt.Token) (any, error) {
			if token.Header["kid"] != expected.kid {
				return nil, fmt.Errorf("JWT key does not match the token's tenant")
			}
			return &expected.signingKey.PublicKey, nil
		}, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer("Z1Y2X3W4V5"))
		if err != nil {
			t.Errorf("verify tenant APNs signature: %v", err)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var payload struct {
			APS struct {
				Alert *struct {
					Title string `json:"title"`
				} `json:"alert"`
				ContentAvailable int `json:"content-available"`
			} `json:"aps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode APNs payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var call string
		switch {
		case r.URL.Path == "/3/device/"+healthyToken && payload.APS.Alert != nil && payload.APS.Alert.Title == mixedReadinessTitle:
			healthyCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		case expected.id == a.id && payload.APS.Alert != nil && payload.APS.Alert.Title == providerRejectedTitle:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"reason":"InvalidProviderToken"}`))
			return
		case expected.id == b.id && payload.APS.Alert != nil && payload.APS.Alert.Title == "expired":
			w.WriteHeader(http.StatusGone)
			if ts := invalidSince.Load(); ts > 0 {
				_, _ = fmt.Fprintf(w, `{"reason":"Unregistered","timestamp":%d}`, ts)
			} else {
				_, _ = fmt.Fprint(w, `{"reason":"Unregistered"}`)
			}
			return
		case r.URL.Path == "/3/device/"+aTabletToken && payload.APS.Alert != nil && payload.APS.Alert.Title == "tenant A":
			call = "tenant A tablet"
		case r.URL.Path == "/3/device/"+aTabletToken && payload.APS.Alert != nil && payload.APS.Alert.Title == retryTitle:
			call = "rate-limited tablet"
		case r.URL.Path == "/3/device/"+aPhoneToken && payload.APS.Alert != nil && payload.APS.Alert.Title == movedTitle:
			call = "second account phone"
		case expected.id == b.id && payload.APS.Alert == nil && payload.APS.ContentAvailable == 1 && r.Header.Get("apns-push-type") == "background":
			call = "tenant B phone"
		case expected.id == b.id && payload.APS.Alert != nil && payload.APS.Alert.Title == lostTitle:
			call = "lost reply"
		default:
			t.Error("APNs payload went to the wrong tenant or used the wrong push type")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case calls <- call:
		default:
			t.Error("unexpected extra APNs request")
		}
		switch call {
		case "lost reply":
			panic(http.ErrAbortHandler)
		case "rate-limited tablet":
			res := requestRouter(r.Context(), http.MethodPost, tabletPath+"/logout", devicesKey, ownershipBody(aTablet.OwnershipVersion, uuid.Nil))
			if res.Code != http.StatusOK {
				t.Errorf("log out tablet before returning 429: got %d, want 200", res.Code)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer stub.Close()

	routes := dispatch.NewTenantChannelRouter(providers, &config.Config{
		APNSEndpoint: stub.URL, APNSClientPool: 1, APNSMaxConcurrent: 1, MaxRetryNotification: 1,
	})
	userSendPath := func(uid string) string { return "/v1/users/" + uid + "/send" }
	jobPath := func(jobID string) string { return "/v1/notifications/" + jobID }
	diagnoseJob := func(jobID, bearer string) publishJobResponse {
		t.Helper()
		var result publishJobResponse
		request(http.MethodGet, jobPath(jobID), bearer, "", http.StatusOK, &result)
		return result
	}
	submit := func(f tenantFixture, body string) model.JobItem {
		t.Helper()
		var queue struct {
			ID             string `json:"job_id"`
			NotificationID string `json:"notification_id"`
			Status         string `json:"status"`
		}
		request(http.MethodPost, userSendPath(f.uid.String()), f.bearer, body, http.StatusAccepted, &queue)
		d, err := jobs.Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		job := d.Get()
		if err := d.Ack(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := uuid.Parse(queue.ID); err != nil || job.ID != queue.ID || queue.NotificationID != job.ID || queue.Status != "queued" || job.TenantID != f.id || job.UserID != f.uid.String() {
			t.Fatal("HTTP response and queued tenant job disagree")
		}
		status := diagnoseJob(job.ID, f.bearer)
		if status.NotificationID != job.ID || status.Status != model.NotificationJobStatusQueued || status.TotalCount != 0 || status.SkippedCount != 0 {
			t.Fatalf("unexpected tenant job before dispatch: %+v", status)
		}
		return job
	}
	fanout := func(job model.JobItem, recipients int) []model.SendTask {
		t.Helper()
		var tasks []model.SendTask
		err := fanoutPushJob(ctx, store, job, func(_ context.Context, task model.SendTask) error {
			tasks = append(tasks, task)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.Job.Payload.Data["notification_id"] != job.ID {
				t.Fatalf("missing notification_id on queued task for %s", job.ID)
			}
		}
		if len(tasks) != recipients {
			t.Fatalf("fanout emitted %d tasks, want %d", len(tasks), recipients)
		}
		return tasks
	}
	dispatchTasks := func(tasks []model.SendTask) {
		t.Helper()
		outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](len(tasks))
		for _, task := range tasks {
			if err := workers.DispatchTenantPush(ctx, store, routes, task, outcomes); err != nil {
				t.Fatal(err)
			}
		}
		var receipts []model.DeliveryReceipt
		for range tasks {
			d, err := outcomes.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			receipts = append(receipts, d.Get().Receipt)
		}
		if err := store.ApplyPushOutcomeBatch(ctx, receipts); err != nil {
			t.Fatal(err)
		}
	}

	validBody := `{"title":"tenant A"}`
	request(http.MethodPost, userSendPath(a.uid.String()), a.bearer, `{}`, http.StatusBadRequest, nil)
	request(http.MethodPost, userSendPath(a.uid.String()), "", validBody, http.StatusUnauthorized, nil)
	request(http.MethodPost, userSendPath(a.uid.String()), "invalid-key", validBody, http.StatusUnauthorized, nil)
	request(http.MethodPost, userSendPath(b.uid.String()), a.bearer, validBody, http.StatusNotFound, nil)
	request(http.MethodPost, userSendPath(uuid.NewString()), a.bearer, validBody, http.StatusNotFound, nil)
	request(http.MethodPost, userSendPath("invalid-uid"), a.bearer, validBody, http.StatusNotFound, nil)

	aJob := submit(a, validBody)
	bJob := submit(b, `{"silent":true,"data":{"event":"refresh"}}`)

	firstProperties := aUserPath + "/properties"
	secondProperties := usersPath + "/" + secondAccount.uid.String() + "/properties"
	const firstUpdate = `{"traits":{"subscriptionLevel":"basic","onboardingComplete":true},"preferences":{"theme":"light"}}`
	const secondUpdate = `{"traits":{"subscriptionLevel":"trial"},"preferences":{"theme":"dark"}}`
	assertProperties := func(path, traits, preferences string) {
		t.Helper()
		var properties storage.TenantUserProperties
		request(http.MethodGet, path, readKey, "", http.StatusOK, &properties)
		if string(properties.Traits) != traits || string(properties.Preferences) != preferences {
			t.Fatalf("GET %s returned traits=%s preferences=%s", path, properties.Traits, properties.Preferences)
		}
	}
	assertProperties(firstProperties, "{}", "{}")
	request(http.MethodGet, firstProperties, writeKey, "", http.StatusForbidden, nil)
	request(http.MethodPatch, firstProperties, readKey, firstUpdate, http.StatusForbidden, nil)
	request(http.MethodGet, firstProperties, b.bearer, "", http.StatusNotFound, nil)
	request(http.MethodPatch, firstProperties, b.bearer, firstUpdate, http.StatusNotFound, nil)
	request(http.MethodPatch, firstProperties, writeKey, `{}`, http.StatusBadRequest, nil)
	request(http.MethodPatch, firstProperties, writeKey, `{"traits":{},"preferences":null}`, http.StatusBadRequest, nil)
	request(http.MethodPatch, firstProperties, writeKey, firstUpdate, http.StatusNoContent, nil)
	request(http.MethodPatch, secondProperties, writeKey, secondUpdate, http.StatusNoContent, nil)

	aTasks := fanout(aJob, 2)
	var loggedOut, moved, refreshed, returned storage.TenantInstallation
	logoutPhone := ownershipBody(aPhone.OwnershipVersion, uuid.Nil)
	request(http.MethodPost, phonePath+"/logout", devicesKey, logoutPhone, http.StatusOK, &loggedOut)
	if loggedOut.ID != phoneID || loggedOut.UID == uuid.Nil || loggedOut.UID == a.uid ||
		loggedOut.UID == secondAccount.uid || loggedOut.OwnershipVersion != aPhone.OwnershipVersion+1 {
		t.Fatalf("logout did not put installation under a new anonymous owner: %+v", loggedOut)
	}
	identifySecond := fmt.Sprintf(`{"operationId":%q,"expectedOwnershipVersion":%d,"identity":%s}`,
		uuid.New(), loggedOut.OwnershipVersion, linkedIdentity)
	request(http.MethodPost, phonePath+"/identify", a.bearer, identifySecond, http.StatusOK, &moved)
	if moved.ID != phoneID || moved.UID != secondAccount.uid || moved.OwnershipVersion != loggedOut.OwnershipVersion+1 {
		t.Fatalf("identify did not move the phone to the existing account: %+v", moved)
	}
	request(http.MethodPatch, firstProperties, writeKey, `{"traits":{"subscriptionLevel":"premium"}}`, http.StatusNoContent, nil)

	var pendingID string
	queueUnavailable := errors.New("task queue unavailable")
	err = fanoutPushJob(ctx, store, bJob, func(_ context.Context, task model.SendTask) error {
		pendingID = task.Target.ReceiptID
		return queueUnavailable
	})
	if !errors.Is(err, queueUnavailable) || pendingID == "" {
		t.Fatalf("first fanout did not reach a pending recipient: id=%q err=%v", pendingID, err)
	}
	retried := fanout(bJob, 1)
	if retried[0].Target.ReceiptID != pendingID {
		t.Fatalf("retry selected receipt %q, want %q", retried[0].Target.ReceiptID, pendingID)
	}
	dispatchTasks(append(aTasks, retried...))
	confirmedPhone := replaceRegistration(a, phoneID, aPhoneToken, aPhoneReg)
	if confirmedPhone.ID != aPhoneReg.ID {
		t.Fatalf("refresh changed the registration ID: before=%s after=%s", aPhoneReg.ID, confirmedPhone.ID)
	}
	request(http.MethodPut, phonePath, devicesKey, `{"appVersion":"2.0"}`, http.StatusOK, &refreshed)
	if refreshed != moved {
		t.Fatalf("registration and metadata refresh changed the current owner: before=%+v after=%+v", moved, refreshed)
	}
	assertProperties(firstProperties, `{"subscriptionLevel":"premium"}`, `{"theme":"light"}`)
	assertProperties(secondProperties, `{"subscriptionLevel":"trial"}`, `{"theme":"dark"}`)
	movedJob := submit(secondAccount, fmt.Sprintf(`{"title":%q}`, movedTitle))
	dispatchTasks(fanout(movedJob, 1))
	oversizeJob := submit(b, fmt.Sprintf(`{"title":%q}`, strings.Repeat("x", 4096)))
	dispatchTasks(fanout(oversizeJob, 1))
	lostJob := submit(b, fmt.Sprintf(`{"title":%q}`, lostTitle))
	dispatchTasks(fanout(lostJob, 1))
	retryJob := submit(a, fmt.Sprintf(`{"title":%q}`, retryTitle))
	dispatchTasks(fanout(retryJob, 1))

	request(http.MethodPost, phonePath+"/identify", a.bearer, ownershipBody(moved.OwnershipVersion, a.uid), http.StatusOK, &returned)
	if returned.ID != phoneID || returned.UID != a.uid || returned.OwnershipVersion != moved.OwnershipVersion+1 {
		t.Fatalf("phone did not move back to first user: %+v", returned)
	}
	request(http.MethodPost, phonePath+"/identify", a.bearer, identifySecond, http.StatusConflict, nil)
	request(http.MethodPost, phonePath+"/logout", devicesKey, logoutPhone, http.StatusConflict, nil)
	request(http.MethodPut, phonePath, devicesKey, `{}`, http.StatusOK, &refreshed)
	if refreshed != returned {
		t.Fatalf("stale ownership replay changed the phone: before=%+v after=%+v", returned, refreshed)
	}

	counts := make(map[string]int)
	for len(calls) > 0 {
		counts[<-calls]++
	}
	for _, want := range []string{"tenant A tablet", "tenant B phone", "second account phone", "lost reply", "rate-limited tablet"} {
		if counts[want] != 1 {
			t.Errorf("APNs saw %d requests for %s, want one", counts[want], want)
		}
	}
	for _, check := range []struct {
		job              model.JobItem
		bearer           string
		success, skipped int
		unknown          int
	}{
		{aJob, a.bearer, 1, 1, 0},
		{bJob, b.bearer, 1, 0, 0},
		{movedJob, secondAccount.bearer, 1, 0, 0},
		{lostJob, b.bearer, 0, 0, 1},
		{retryJob, a.bearer, 0, 1, 0},
	} {
		status := diagnoseJob(check.job.ID, check.bearer)
		if status.Status != model.NotificationJobStatusCompleted || status.CompletedAt == "" ||
			status.TotalCount != check.success+check.skipped+check.unknown || status.SuccessCount != check.success || status.SkippedCount != check.skipped || status.UnknownCount != check.unknown || status.FailureCount != 0 {
			t.Errorf("job %s has unexpected status or delivery counters: %+v", check.job.ID, status)
		}
	}

	aReceipts := jobPath(aJob.ID) + "/receipts"
	var page1, page2 listResponse[storage.TenantJobReceipt]
	request(http.MethodGet, aReceipts+"?limit=1", a.bearer, "", http.StatusOK, &page1)
	if len(page1.Items) != 1 || !page1.HasMore || page1.NextCursor != page1.Items[0].ID {
		t.Fatalf("unexpected first receipt page: %+v", page1)
	}
	request(http.MethodGet, aReceipts+"?limit=1&cursor="+url.QueryEscape(page1.NextCursor), a.bearer, "", http.StatusOK, &page2)
	if len(page2.Items) != 1 || page2.HasMore || page2.NextCursor != "" || page1.Items[0].ID == page2.Items[0].ID {
		t.Fatalf("unexpected second receipt page: %+v", page2)
	}
	receipts := map[uuid.UUID]storage.TenantJobReceipt{
		page1.Items[0].DeviceID: page1.Items[0],
		page2.Items[0].DeviceID: page2.Items[0],
	}
	assertReceipt := func(receipt storage.TenantJobReceipt, deviceID, regID uuid.UUID, status model.DeliveryStatus, reason string) {
		t.Helper()
		if receipt.DeviceID != deviceID || receipt.RegistrationID != regID || receipt.Status != status ||
			receipt.StatusReason != reason || receipt.DispatchedAt == nil {
			t.Errorf("unexpected %s receipt: %+v", status, receipt)
		}
	}
	assertReceipt(receipts[phoneID], phoneID, aPhoneReg.ID, model.DeliveryStatusSkipped, model.TenantPushReasonRecipientStale)
	assertReceipt(receipts[tabletID], tabletID, aTabletReg.ID, model.DeliveryStatusSuccess, "")
	var retryReceipts listResponse[storage.TenantJobReceipt]
	request(http.MethodGet, jobPath(retryJob.ID)+"/receipts", a.bearer, "", http.StatusOK, &retryReceipts)
	if len(retryReceipts.Items) != 1 {
		t.Fatalf("unexpected retry job receipt count: %d", len(retryReceipts.Items))
	}
	assertReceipt(retryReceipts.Items[0], tabletID, aTabletReg.ID, model.DeliveryStatusSkipped, model.TenantPushReasonRecipientStale)
	for _, check := range []struct {
		jobID, bearer string
		registration  uuid.UUID
		status        model.DeliveryStatus
		reason        string
	}{
		{bJob.ID, b.bearer, bPhoneReg.ID, model.DeliveryStatusSuccess, ""},
		{oversizeJob.ID, b.bearer, bPhoneReg.ID, model.DeliveryStatusFailed, "payload_too_large"},
		{movedJob.ID, secondAccount.bearer, confirmedPhone.ID, model.DeliveryStatusSuccess, ""},
		{lostJob.ID, b.bearer, bPhoneReg.ID, model.DeliveryStatusUnknown, model.TenantPushReasonDeliveryUnknown},
	} {
		var page listResponse[storage.TenantJobReceipt]
		request(http.MethodGet, jobPath(check.jobID)+"/receipts", check.bearer, "", http.StatusOK, &page)
		if len(page.Items) != 1 {
			t.Fatalf("unexpected receipt count for %s: %d", check.jobID, len(page.Items))
		}
		assertReceipt(page.Items[0], phoneID, check.registration, check.status, check.reason)
	}
	if registration := getRegistration(b, phoneID); registration != bPhoneReg {
		t.Fatalf("unknown outcome changed tenant B registration: %+v", registration)
	}

	priorInvalidation := time.Now().UnixMilli()
	replaceRegistration(b, phoneID, bPhoneToken, bPhoneReg)
	confirmedBy := time.Now()
	assertGone := func(ts int64, preserve bool) {
		t.Helper()
		invalidSince.Store(ts)
		job := submit(b, `{"title":"expired"}`)
		dispatchTasks(fanout(job, 1))
		current := getRegistration(b, phoneID)
		if current.Valid != preserve || diagnoseJob(job.ID, b.bearer).FailureCount != 1 {
			t.Fatalf("APNs 410 timestamp %d: valid=%t, want %t", ts, current.Valid, preserve)
		}
	}
	assertGone(priorInvalidation, true)
	assertGone(0, true)
	time.Sleep(time.Until(confirmedBy.Truncate(time.Millisecond).Add(time.Millisecond)))
	assertGone(time.Now().UnixMilli(), false)

	for _, suffix := range []string{"", "/receipts"} {
		request(http.MethodGet, jobPath(aJob.ID)+suffix, b.bearer, "", http.StatusNotFound, nil)
		request(http.MethodGet, jobPath(bJob.ID)+suffix, a.bearer, "", http.StatusNotFound, nil)
		request(http.MethodGet, jobPath(uuid.NewString())+suffix, a.bearer, "", http.StatusNotFound, nil)
		request(http.MethodGet, jobPath(aJob.ID)+suffix, "invalid-key", "", http.StatusUnauthorized, nil)
	}
	request(http.MethodGet, jobPath(aJob.ID), "", "", http.StatusUnauthorized, nil)
	request(http.MethodGet, aReceipts, "", "", http.StatusUnauthorized, nil)
	request(http.MethodGet, aReceipts+"?cursor=not-a-uuid", a.bearer, "", http.StatusBadRequest, nil)

	rejectedJob := submit(a, fmt.Sprintf(`{"title":%q}`, providerRejectedTitle))
	dispatchTasks(fanout(rejectedJob, 1))
	request(http.MethodGet, aProviderPath, readKey, "", http.StatusOK, &route)
	if route.Ready || route.ReadinessReason != "provider_authorization_failed" ||
		!getRegistration(a, phoneID).Valid || diagnoseJob(rejectedJob.ID, a.bearer).FailureCount != 1 {
		t.Fatalf("provider rejection did not preserve the registration and mark its route unready: %+v", route)
	}
	var otherRoute storage.TenantProvider
	request(http.MethodGet, providersPath+"/"+b.routeID.String(), b.bearer, "", http.StatusOK, &otherRoute)
	if !otherRoute.Ready {
		t.Fatalf("credential rejection affected the other tenant's route: %+v", otherRoute)
	}

	var healthyRoute storage.TenantProvider
	request(http.MethodPost, providersPath, manageKey, createProviderBody(healthyBundle, nextCredentials), http.StatusCreated, &healthyRoute)
	healthy.routeID = healthyRoute.ID
	healthyID := uuid.New()
	_, healthyRegistration := enroll(healthy, healthyID, healthyToken)
	assertMixedReadiness := func(reason string) {
		t.Helper()
		before := healthyCalls.Load()
		job := submit(a, fmt.Sprintf(`{"title":%q}`, mixedReadinessTitle))
		dispatchTasks(fanout(job, 1))
		status := diagnoseJob(job.ID, a.bearer)
		if status.Status != model.NotificationJobStatusCompleted || status.TotalCount != 2 ||
			status.SuccessCount != 1 || status.SkippedCount != 1 || status.FailureCount != 0 || healthyCalls.Load()-before != 1 {
			t.Fatalf("unexpected mixed delivery for %s: %+v", reason, status)
		}
		var page listResponse[storage.TenantJobReceipt]
		request(http.MethodGet, jobPath(job.ID)+"/receipts", a.bearer, "", http.StatusOK, &page)
		if len(page.Items) != 2 {
			t.Fatalf("unexpected mixed delivery receipt count: %d", len(page.Items))
		}
		results := map[uuid.UUID]storage.TenantJobReceipt{
			page.Items[0].DeviceID: page.Items[0],
			page.Items[1].DeviceID: page.Items[1],
		}
		assertReceipt(results[phoneID], phoneID, confirmedPhone.ID, model.DeliveryStatusSkipped, reason)
		assertReceipt(results[healthyID], healthyID, healthyRegistration.ID, model.DeliveryStatusSuccess, "")
		if !getRegistration(a, phoneID).Valid {
			t.Fatalf("skipping %s invalidated the registration", reason)
		}
	}
	assertMixedReadiness("provider_authorization_failed")

	rotation := fmt.Sprintf(`{"credentialVersion":1,"credentials":%s}`, nextCredentials)
	route = storage.TenantProvider{}
	request(http.MethodPut, aProviderPath, manageKey, rotation, http.StatusOK, &route)
	if route.ID != a.routeID || !route.Ready || !route.Enabled || route.CredentialVersion != 2 || route.ReadinessReason != "" {
		t.Fatalf("provider rotation did not restore readiness: %+v", route)
	}
	request(http.MethodPut, aProviderPath, manageKey, rotation, http.StatusConflict, nil)
	request(http.MethodPut, aProviderPath, manageKey, `{"credentialVersion":1,"enabled":false}`, http.StatusConflict, nil)

	unavailable, err := storage.NewTenantProviderStore(store, "", "")
	if err != nil {
		t.Fatal(err)
	}
	router = New(store, jobs, nil, unavailable).setupRouter()
	request(http.MethodGet, aProviderPath, readKey, "", http.StatusOK, &route)
	if route.Ready || route.ReadinessReason != "encryption_key_unavailable" {
		t.Fatalf("provider read with missing encryption key = %+v", route)
	}
	request(http.MethodPost, providersPath, manageKey, createProviderBody("com.example.unavailable", nextCredentials), http.StatusServiceUnavailable, nil)
	request(http.MethodPut, aProviderPath, manageKey, fmt.Sprintf(`{"credentialVersion":2,"credentials":%s}`, nextCredentials), http.StatusServiceUnavailable, nil)
	request(http.MethodPut, aProviderPath, manageKey, `{"credentialVersion":2,"enabled":false}`, http.StatusOK, &route)
	if route.ID != a.routeID || route.Ready || route.Enabled || route.ReadinessReason != "disabled" || route.CredentialVersion != 2 {
		t.Fatalf("unexpected disabled route with missing encryption key: %+v", route)
	}
	router = New(store, jobs, nil, providers).setupRouter()
	assertMixedReadiness("provider_disabled")

	request(http.MethodPost, phonePath+"/identify", a.bearer, ownershipBody(returned.OwnershipVersion, secondAccount.uid), http.StatusOK, &moved)
	pending := submit(a, `{"title":"erase this payload","data":{"account":"shared-customer"}}`)
	fanout(pending, 1)
	otherRegistration := getRegistration(b, phoneID)

	for range 2 {
		if res := request(http.MethodDelete, aUserPath, writeKey, "", http.StatusNoContent, nil); res.Body.Len() != 0 {
			t.Fatalf("delete returned a response body: %s", res.Body)
		}
	}
	request(http.MethodDelete, aUserPath, b.bearer, "", http.StatusNotFound, nil)
	request(http.MethodGet, aUserPath, readKey, "", http.StatusNotFound, nil)
	request(http.MethodGet, firstProperties, readKey, "", http.StatusNotFound, nil)
	request(http.MethodPatch, firstProperties, writeKey, firstUpdate, http.StatusNotFound, nil)
	request(http.MethodPost, userSendPath(a.uid.String()), a.bearer, validBody, http.StatusNotFound, nil)
	request(http.MethodPut, devicePath(healthyID), devicesKey, `{}`, http.StatusGone, nil)
	request(http.MethodGet, devicePath(healthyID)+"/push-registration", readKey, "", http.StatusGone, nil)
	request(http.MethodPut, phonePath, devicesKey, `{}`, http.StatusOK, &refreshed)
	if refreshed != moved || refreshed.UID != secondAccount.uid || getRegistration(a, phoneID) != confirmedPhone ||
		getRegistration(b, phoneID) != otherRegistration {
		t.Fatal("account deletion changed an installation or registration belonging to another user")
	}
	request(http.MethodPut, phonePath, b.bearer, `{}`, http.StatusOK, &refreshed)
	if refreshed != bPhone {
		t.Fatalf("account deletion changed the other tenant's installation: %+v", refreshed)
	}

	if status := diagnoseJob(aJob.ID, a.bearer); status.Payload != nil || status.SuccessCount != 1 || status.SkippedCount != 1 {
		t.Fatalf("account deletion changed delivery history or retained its payload: %+v", status)
	}
	if status := diagnoseJob(pending.ID, a.bearer); status.Payload != nil || status.Status != model.NotificationJobStatusCompleted ||
		status.TotalCount != 1 || status.SkippedCount != 1 || status.CompletedAt == "" {
		t.Fatalf("account deletion did not redact and settle the pending job: %+v", status)
	}
	var redactedReceipts listResponse[storage.TenantJobReceipt]
	request(http.MethodGet, jobPath(pending.ID)+"/receipts", a.bearer, "", http.StatusOK, &redactedReceipts)
	if len(redactedReceipts.Items) != 1 {
		t.Fatalf("unexpected receipt count after account deletion: %d", len(redactedReceipts.Items))
	}
	assertReceipt(redactedReceipts.Items[0], healthyID, healthyRegistration.ID, model.DeliveryStatusSkipped, model.TenantPushReasonRecipientStale)
	if status := diagnoseJob(bJob.ID, b.bearer); status.Payload == nil || status.SuccessCount != 1 {
		t.Fatalf("account deletion changed the other tenant's job: %+v", status)
	}

	var recreated, otherReplay storage.TenantUser
	request(http.MethodPost, usersPath, writeKey, identifiedRequest, http.StatusCreated, &recreated)
	request(http.MethodPost, usersPath, b.bearer, identifiedRequest, http.StatusCreated, &otherReplay)
	if recreated.UID == uuid.Nil || recreated.UID == a.uid || recreated.Kind != "identified" || otherReplay.UID != b.uid {
		t.Fatalf("account deletion did not release its own identity and creation request ID: new=%+v other=%+v", recreated, otherReplay)
	}
}

func fanoutPushJob(ctx context.Context, store *storage.PostgresStore, job model.JobItem, emit func(context.Context, model.SendTask) error) error {
	return workers.PlanTenantPush(ctx, store, job, func(ctx context.Context, batch model.PushBatch) error {
		return workers.FanoutTenantPush(ctx, store, 1, batch, emit)
	})
}

func openTenantUserSendTestStore(t *testing.T, ctx context.Context) *storage.PostgresStore {
	t.Helper()
	return openServerTestStore(t, tenantUserSendTestDSN(t, ctx))
}

func tenantUserSendTestDSN(t *testing.T, ctx context.Context) string {
	t.Helper()
	databaseURL := os.Getenv("PUSHBOY_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set PUSHBOY_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	dsn, err := url.Parse(databaseURL)
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") {
		t.Fatal("PUSHBOY_TEST_DATABASE_URL must be a PostgreSQL URL")
	}
	admin, err := sql.Open("postgres", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := "tenant_user_send_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop isolated tenant send schema: %v", err)
		}
	})
	params := dsn.Query()
	params.Set("search_path", schema)
	dsn.RawQuery = params.Encode()
	return dsn.String()
}

func TestPushRetryAdmission(t *testing.T) {
	dsn := tenantUserSendTestDSN(t, t.Context())
	t.Chdir("../..")
	store, err := storage.OpenPostgresStore(dsn, false, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	providers, err := storage.NewTenantProviderStore(store, "test", `{"test":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if err != nil {
		t.Fatal(err)
	}
	_, credentials, _ := newAPNsCredentials(t, "AAAA000001")
	_, replacement, _ := newAPNsCredentials(t, "AAAA000002")
	for _, change := range []string{"direct", "topic", "logout", "transfer", "unsubscribe", "delete", "OS", "registration", "rotate", "disable", "authorization", "suspend"} {
		t.Run(change, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var tenant uuid.UUID
			var key string
			if err := store.BootstrapTenant(ctx, change, func(a storage.Tenant, k string) error {
				tenant, key = a.ID, k
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			route, err := providers.Create(ctx, tenant, storage.TenantProviderNamespace{Provider: "apns", Environment: "production", ApplicationID: "com.example.app"}, true, credentials)
			if err != nil {
				t.Fatal(err)
			}
			createUser := func() uuid.UUID {
				t.Helper()
				user, err := store.CreateTenantUser(ctx, tenant, &storage.TenantUserIdentity{Namespace: "account", ExternalID: uuid.NewString()}, nil)
				if err != nil {
					t.Fatal(err)
				}
				return user.UID
			}
			uid, other := createUser(), createUser()
			os := "iOS"
			device, _, err := store.EnrollInstallation(ctx, tenant, uuid.New(), storage.InstallationObservations{OS: &os}, &uid)
			if err != nil {
				t.Fatal(err)
			}
			token := strings.Repeat("a", 64)
			registration, err := store.RegisterPush(ctx, tenant, device.ID, storage.TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route.ID, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			path := "/v1/users/" + uid.String() + "/send"
			if change != "direct" {
				if _, err := store.CreateTenantTopic(ctx, tenant, "news", "News"); err != nil {
					t.Fatal(err)
				}
				if err := store.SetTenantTopicMembership(ctx, tenant, uid, "news", storage.TopicMembershipLaneNormal, true); err != nil {
					t.Fatal(err)
				}
				path = "/v1/topics/news/publish"
			}
			jobs := newTenantJobQueue(1)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(`{"silent":true,"os":"ios","provider":"apns","collapse_id":"thread","data":{"key":"value"}}`))
			req.Header.Set("Authorization", "Bearer "+key)
			response := httptest.NewRecorder()
			New(store, jobs, nil, providers).setupRouter().ServeHTTP(response, req)
			var accepted map[string]string
			if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &accepted) != nil {
				t.Fatalf("send failed: %d %s", response.Code, response.Body)
			}
			delivery, err := jobs.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			job := delivery.Get()
			if err := delivery.Ack(ctx); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data map[string]any
				if err := json.NewDecoder(r.Body).Decode(&data); err != nil || data["notification_id"] != accepted["notification_id"] || data["notification_id"] != job.ID || data["key"] != "value" || r.Header.Get("apns-collapse-id") != "thread" || r.URL.Path != "/3/device/"+token {
					t.Error("unexpected APNs target, ID, collapse key or data")
				}
				if calls.Add(1) != 1 {
					return
				}
				var err error
				ownership := storage.InstallationOwnershipChange{OperationID: uuid.New(), ExpectedOwnershipVersion: device.OwnershipVersion}
				switch change {
				case "logout":
					_, err = store.LogoutInstallation(ctx, tenant, device.ID, ownership)
				case "transfer":
					_, err = store.IdentifyInstallation(ctx, tenant, device.ID, ownership, storage.InstallationIdentification{UID: &other})
				case "unsubscribe":
					err = store.SetTenantTopicMembership(ctx, tenant, uid, "news", storage.TopicMembershipLaneNormal, false)
				case "delete":
					err = store.DeleteTenantUser(ctx, tenant, uid)
				case "OS":
					android := "Android"
					_, _, err = store.EnrollInstallation(ctx, tenant, device.ID, storage.InstallationObservations{OS: &android}, &uid)
				case "registration":
					_, err = store.RegisterPush(ctx, tenant, device.ID, storage.TenantPushRegistrationChange{OperationID: uuid.New(), ProviderConfigID: route.ID, Token: strings.Repeat("b", 64), ExpectedRegistrationID: &registration.ID, ExpectedRegistrationVersion: registration.RegistrationVersion})
				case "rotate":
					_, err = providers.Update(ctx, tenant, route.ID, 1, nil, replacement)
				case "disable":
					disabled := false
					_, err = providers.Update(ctx, tenant, route.ID, 1, &disabled, nil)
				case "authorization":
					err = providers.MarkAuthorizationFailed(ctx, model.ProviderRef{TenantID: tenant, RouteID: route.ID}, 1)
				case "suspend":
					var db *sql.DB
					db, err = sql.Open("postgres", dsn)
					if err == nil {
						defer func() {
							if err := db.Close(); err != nil {
								t.Error(err)
							}
						}()
						_, err = db.ExecContext(ctx, "UPDATE tenants SET disabled_at=clock_timestamp() WHERE id=$1", tenant)
					}
				}
				if err != nil {
					t.Errorf("mutation while sending: %v", err)
				}
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer mock.Close()
			routes := dispatch.NewTenantChannelRouter(providers, &config.Config{APNSEndpoint: mock.URL, APNSClientPool: 1, APNSMaxConcurrent: 1, MaxRetryNotification: 1})
			outcomes := pipeline.NewMemoryPipeline[model.SendOutcome](1)
			if err := fanoutPushJob(ctx, store, job, func(ctx context.Context, task model.SendTask) error {
				return workers.DispatchTenantPush(ctx, store, routes, task, outcomes)
			}); err != nil {
				t.Fatal(err)
			}
			outcome, err := outcomes.Receive(ctx)
			if err != nil {
				t.Fatal(err)
			}
			result := outcome.Get().Receipt
			if err := store.ApplyPushOutcomeBatch(ctx, []model.DeliveryReceipt{result}); err != nil {
				t.Fatal(err)
			}
			if change == "direct" || change == "topic" {
				if result.Status != model.DeliveryStatusSuccess || calls.Load() != 2 {
					t.Fatalf("retry = %+v after %d calls", result, calls.Load())
				}
			} else if result.Status != model.DeliveryStatusSkipped || result.StatusReason != model.TenantPushReasonRecipientStale || calls.Load() != 1 {
				t.Fatalf("stale retry = %+v after %d calls", result, calls.Load())
			}
		})
	}
}
