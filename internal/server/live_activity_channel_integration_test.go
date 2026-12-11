package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/config"
	"github.com/mithileshchellappan/pushboy/internal/dispatch"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/service"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestTenantLiveActivityChannelHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store := openTenantUserSendTestStore(t, ctx)
	providers, err := storage.NewTenantProviderStore(store, "test-key", `{"test-key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`)
	if err != nil {
		t.Fatal(err)
	}
	signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes, err := x509.MarshalECPrivateKey(signingKey)
	if err != nil {
		t.Fatal(err)
	}
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}))

	type tenantFixture struct {
		id, route uuid.UUID
		key       string
	}
	bootstrap := func(name, bundle string) tenantFixture {
		t.Helper()
		var f tenantFixture
		if err := store.BootstrapTenant(ctx, name, func(tenant storage.Tenant, key string) error {
			f.id, f.key = tenant.ID, key
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateTenantTopic(ctx, f.id, "race", "Race"); err != nil {
			t.Fatal(err)
		}
		credentials, err := json.Marshal(storage.APNsCredentials{
			KeyID: "AAAA000001", TeamID: "Z1Y2X3W4V5", PrivateKey: privateKey,
		})
		if err != nil {
			t.Fatal(err)
		}
		route, err := providers.Create(ctx, f.id, storage.TenantProviderNamespace{
			Provider: "apns", Environment: "production", ApplicationID: bundle,
		}, true, credentials)
		if err != nil {
			t.Fatal(err)
		}
		f.route = route.ID
		return f
	}
	const appA = "com.example.RaceA"
	const appB = "com.example.RaceB"
	a, b := bootstrap("Channel A", appA), bootstrap("Channel B", appB)

	var calls, createsA, broadcastsA atomic.Int32
	var rejectNextBroadcast atomic.Bool
	var broadcastSize atomic.Int64
	apns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/1/apps/"+appA+"/channels":
			if createsA.Add(1) == 1 {
				w.Header().Set("apns-channel-id", "channel-a")
			}
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/1/apps/"+appB+"/channels":
			w.Header().Set("apns-channel-id", "channel-b")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete && r.URL.Path == "/1/apps/"+appB+"/channels" &&
			r.Header.Get("apns-channel-id") == "channel-b":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/4/broadcasts/apps/"+appA &&
			r.Header.Get("apns-channel-id") == "channel-a" &&
			r.Header.Get("apns-push-type") == "liveactivity" &&
			r.Header.Get("apns-topic") == "":
			broadcastsA.Add(1)
			broadcastSize.Store(r.ContentLength)
			if got := r.Header.Get("apns-expiration"); got != "0" {
				t.Errorf("broadcast apns-expiration = %q, want 0", got)
			}
			if rejectNextBroadcast.Swap(false) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"reason":"InvalidProviderToken"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected local APNs request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(apns.Close)
	channelService := service.NewTenantLAChannels(store, dispatch.NewTenantChannelRouter(providers, &config.Config{
		APNSEndpoint: apns.URL, LAAPNSClientPool: 1, LAAPNSMaxConcurrent: 1,
	}))
	router := New(store, nil, channelService, providers).setupRouter()
	request := func(method, path, key, body string, want int) string {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("%s %s returned %d, want %d: %s", method, path, res.Code, want, res.Body)
		}
		return res.Body.String()
	}
	assertChannel := func(raw string, activityID, channelID string, route uuid.UUID, state storage.TenantLAChannelState) storage.TenantLAChannel {
		t.Helper()
		var got storage.TenantLAChannel
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.ActivityID != activityID ||
			got.TopicID != "race" || got.ProviderConfigID != route || got.ProvisioningID == uuid.Nil ||
			got.State != state || got.ChannelID != channelID || got.CreatedAt.IsZero() ||
			(state != storage.TenantLAChannelActive && strings.Contains(raw, `"channelId"`)) {
			t.Fatalf("channel response = %s, err = %v", raw, err)
		}
		return got
	}
	const pathPrefix = "/v1/live-activity/channels/"
	const activity = "race/%week"
	path := pathPrefix + url.PathEscape(activity)
	body := func(route uuid.UUID, public bool) string {
		return fmt.Sprintf(`{"topicId":"race","providerConfigId":%q,"public":%t}`, route, public)
	}

	request(http.MethodPut, path, a.key, body(a.route, false), http.StatusBadRequest)
	request(http.MethodPut, path, b.key, body(a.route, true), http.StatusNotFound)
	first := assertChannel(request(http.MethodPut, path, a.key, body(a.route, true), http.StatusCreated),
		activity, "channel-a", a.route, storage.TenantLAChannelActive)
	replay := assertChannel(request(http.MethodPut, path, a.key, body(a.route, true), http.StatusOK),
		activity, "channel-a", a.route, storage.TenantLAChannelActive)
	if replay.ProvisioningID != first.ProvisioningID || !replay.CreatedAt.Equal(first.CreatedAt) || calls.Load() != 1 {
		t.Fatalf("replayed provision changed metadata or contacted APNs: first=%+v replay=%+v calls=%d", first, replay, calls.Load())
	}
	request(http.MethodGet, path, b.key, "", http.StatusNotFound)
	request(http.MethodDelete, path, b.key, "", http.StatusNotFound)
	assertChannel(request(http.MethodPut, path, b.key, body(b.route, true), http.StatusCreated),
		activity, "channel-b", b.route, storage.TenantLAChannelActive)

	const uncertainActivity = "uncertain"
	ambiguousPath := pathPrefix + uncertainActivity
	uncertain := assertChannel(request(http.MethodPut, ambiguousPath, a.key, body(a.route, true), http.StatusAccepted),
		uncertainActivity, "", a.route, storage.TenantLAChannelAmbiguous)
	assertChannel(request(http.MethodGet, ambiguousPath, a.key, "", http.StatusOK),
		uncertainActivity, "", a.route, storage.TenantLAChannelAmbiguous)
	replay = assertChannel(request(http.MethodPut, ambiguousPath, a.key, body(a.route, true), http.StatusAccepted),
		uncertainActivity, "", a.route, storage.TenantLAChannelAmbiguous)
	if replay.ProvisioningID != uncertain.ProvisioningID || !replay.CreatedAt.Equal(uncertain.CreatedAt) || createsA.Load() != 2 {
		t.Fatalf("ambiguous replay changed metadata or contacted APNs: first=%+v replay=%+v creates=%d", uncertain, replay, createsA.Load())
	}
	privateStart := storage.PrivateLADispatchRequest{
		TenantID: a.id, TopicID: "race", OperationID: uuid.New(), ActivityID: uncertainActivity,
		ActivityType: "Race", Action: model.LiveActivityActionStart, Payload: []byte(`{"lap":1}`),
	}
	if _, _, err := store.CreatePrivateLADispatch(ctx, privateStart); !errors.Is(err, storage.Errors.Conflict) {
		t.Fatalf("private start while reserved = %v, want conflict", err)
	}
	request(http.MethodDelete, ambiguousPath, b.key, "", http.StatusNotFound)
	request(http.MethodDelete, ambiguousPath, a.key, "", http.StatusNoContent)
	request(http.MethodGet, ambiguousPath, a.key, "", http.StatusNotFound)
	if _, _, err := store.CreatePrivateLADispatch(ctx, privateStart); err != nil {
		t.Fatalf("private start after explicit recovery: %v", err)
	}
	request(http.MethodPut, ambiguousPath, a.key, body(a.route, true), http.StatusConflict)

	pending, reserved, err := store.ReserveTenantLAChannel(ctx, a.id, storage.TenantLAChannel{
		ActivityID: "known", TopicID: "race", ProviderConfigID: a.route,
	}, 1)
	if err != nil || !reserved {
		t.Fatalf("reserve channel: reserved = %t, err = %v", reserved, err)
	}
	knownPath := pathPrefix + pending.ActivityID
	assertChannel(request(http.MethodPut, knownPath, a.key, body(a.route, true), http.StatusAccepted),
		pending.ActivityID, "", a.route, storage.TenantLAChannelProvisioning)
	if _, err := store.RecordTenantLAChannel(ctx, a.id, pending, "unconfirmed-channel", storage.TenantLAChannelAmbiguous); err != nil {
		t.Fatal(err)
	}
	assertChannel(request(http.MethodGet, knownPath, a.key, "", http.StatusOK),
		pending.ActivityID, "", a.route, storage.TenantLAChannelAmbiguous)
	assertChannel(request(http.MethodPut, knownPath, a.key, body(a.route, true), http.StatusAccepted),
		pending.ActivityID, "", a.route, storage.TenantLAChannelAmbiguous)

	request(http.MethodDelete, path, b.key, "", http.StatusNoContent)
	request(http.MethodGet, path, b.key, "", http.StatusNotFound)
	assertChannel(request(http.MethodGet, path, a.key, "", http.StatusOK),
		activity, "channel-a", a.route, storage.TenantLAChannelActive)

	// Broadcast update and end on tenant A's active public channel; verify isolation, state, payload object validation, and auth failure handling.
	request(http.MethodPost, path+"/update", b.key, `{"payload":{"lap":2}}`, http.StatusNotFound)
	request(http.MethodPost, knownPath+"/update", a.key, `{"payload":{"lap":2}}`, http.StatusConflict)
	for _, invalid := range []string{
		`{}`,
		`{"payload":null}`,
		`{"payload":[]}`,
		`{"payload":"not-an-object"}`,
		`{"payload":{"lap":2},"options":{"timestamp":"not-a-time"}}`,
		`{"payload":{"lap":2},"options":{"expiration":"not-a-time"}}`,
		`{"payload":{"lap":2},"options":{"expiration":""}}`,
		`{"payload":{"lap":2},"options":{"expiration":" \t"}}`,
		`{"payload":{"lap":2},"options":{"ttl":60}}`,
		`{"payload":{"lap":2},"options":{"expiration":"2030-01-01T00:00:00Z"}}`,
		`{"payload":{"lap":2},"options":{"expiration":0.5}}`,
		`{"payload":{"lap":2},"options":{"ttl":-1}}`,
		`{"payload":{"lap":2},"options":{"expiration":1700000000,"ttl":-1}}`,
	} {
		request(http.MethodPost, path+"/update", a.key, invalid, http.StatusBadRequest)
		request(http.MethodPost, path+"/end", a.key, invalid, http.StatusBadRequest)
	}

	for _, action := range []string{"/update", "/end"} {
		alert := "x"
		send := func(status int) {
			body := fmt.Sprintf(`{"payload":{"lap":2},"options":{"alert":{"body":%q},"timestamp":1700000000}}`, alert)
			request(http.MethodPost, path+action, a.key, body, status)
		}
		send(http.StatusOK)
		alert += strings.Repeat("x", 5120-int(broadcastSize.Load()))
		send(http.StatusOK)
		if got := broadcastSize.Load(); got != 5120 {
			t.Fatalf("%s broadcast body was %d bytes, want 5120", action, got)
		}
		alert += "x"
		send(http.StatusRequestEntityTooLarge)
		alert = strings.Repeat("x", maxTenantObjectRequestBytes)
		send(http.StatusRequestEntityTooLarge)
	}
	updateResp := request(http.MethodPost, path+"/update", a.key, `{"payload":{"lap":2},"options":{"expiration":null,"ttl":0,"timestamp":"","staleDate":" ","dismissalDate":"\t"}}`, http.StatusOK)
	if !strings.Contains(updateResp, `"channelId":"channel-a"`) || !strings.Contains(updateResp, `"action":"update"`) || !strings.Contains(updateResp, `"status":"sent"`) {
		t.Fatalf("unexpected broadcast update response: %s", updateResp)
	}
	endResp := request(http.MethodPost, path+"/end", a.key, `{"payload":{"lap":5},"options":{"expiration":"0","ttl":null}}`, http.StatusOK)
	if !strings.Contains(endResp, `"channelId":"channel-a"`) || !strings.Contains(endResp, `"action":"end"`) || !strings.Contains(endResp, `"status":"sent"`) {
		t.Fatalf("unexpected broadcast end response: %s", endResp)
	}

	// APNs auth failure marks route unready; subsequent broadcast fails closed (503) without contacting APNs.
	rejectNextBroadcast.Store(true)
	request(http.MethodPost, path+"/update", a.key, `{"payload":{"lap":6}}`, http.StatusBadGateway)
	request(http.MethodPost, path+"/update", a.key, `{"payload":{"lap":7}}`, http.StatusServiceUnavailable)

	if got := broadcastsA.Load(); got != 7 {
		t.Fatalf("APNs broadcast calls = %d, want 7", got)
	}
	if got := calls.Load(); got != 11 {
		t.Fatalf("APNs calls = %d, want three provisions, one deletion, and seven broadcasts", got)
	}
}

func openServerTestStore(t *testing.T, databaseURL string) *storage.PostgresStore {
	t.Helper()
	t.Chdir("../..")
	store, err := storage.OpenPostgresStore(databaseURL, false, 50)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}
