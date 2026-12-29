package fcm

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"golang.org/x/oauth2"
)

func TestParseFCMError(t *testing.T) {
	const fcmDetails = `"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError"`
	const unregisteredBody = `{"error":{"message":"secret-body-sentinel","details":[{` + fcmDetails + `,"errorCode":"UNREGISTERED"}]}}`
	for _, test := range []struct {
		name    string
		body    string
		status  int
		invalid bool
		want    string
	}{
		{"typed unregistered", unregisteredBody, http.StatusNotFound, true, "registration-token-not-registered"},
		{"wrong status", unregisteredBody, http.StatusBadRequest, false, "provider request failed"},
		{"wrong detail type", `{"error":{"details":[{"errorCode":"UNREGISTERED"}]}}`, http.StatusNotFound, false, "provider request failed"},
		{"third-party auth rejection", `{"error":{"status":"UNAUTHENTICATED","details":[{` + fcmDetails + `,"errorCode":"THIRD_PARTY_AUTH_ERROR"}]}}`, http.StatusUnauthorized, false, "third-party authorization failed"},
		{"wrong namespace", `{"error":{"status":"PERMISSION_DENIED","details":[{` + fcmDetails + `,"errorCode":"SENDER_ID_MISMATCH"}]}}`, http.StatusForbidden, false, "registration mismatch"},
		{"provider message only", `{"error":{"message":"secret-body-sentinel UNREGISTERED","status":"secret-status-sentinel"}}`, http.StatusNotFound, false, "provider request failed"},
		{"malformed json", `secret-error-sentinel`, http.StatusInternalServerError, false, "provider request failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := parseFCMError([]byte(test.body), test.status)
			if err == nil || err.Error() != test.want || errors.Is(err, model.ErrProviderInvalidToken) != test.invalid {
				t.Fatalf("FCM provider error = %v, want %q with invalid=%t", err, test.want, test.invalid)
			}
		})
	}
}

func TestSendWithAdmissionAndroidPayload(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload model.NotificationPayload
		want    AndroidConfig
	}{
		{"default", model.NotificationPayload{Title: "Alert"}, AndroidConfig{Priority: "HIGH"}},
		{"configured", model.NotificationPayload{Priority: "normal", CollapseID: "race", TTL: 30, Sound: "default", ThreadID: "laps", Category: "OPEN"},
			AndroidConfig{Priority: "NORMAL", CollapseKey: "race", TTL: "30s", Notification: &AndroidNotification{Sound: "default", Tag: "laps", ClickAction: "OPEN"}}},
		{"silent", model.NotificationPayload{Silent: true, Priority: "high", Sound: "default", Data: map[string]string{"lap": "1"}},
			AndroidConfig{Priority: "NORMAL"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got FcmRequest
			client := newClient("project", 1, 1)
			client.httpClients[0].Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
					t.Fatal(err)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			if err := client.SendWithAdmission(t.Context(), "token", &test.payload, nil); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Message.Android, &test.want) || (got.Message.Notification == nil) != test.payload.Silent {
				t.Fatalf("unexpected Android settings or visibility: %+v", got.Message)
			}
		})
	}
}

func TestSendMessageLeavesRetryToRange(t *testing.T) {
	var attempts, admissions atomic.Int32
	client := &Client{
		httpClients: []*http.Client{{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				attempts.Add(1)
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary"}}`)),
					Header:     make(http.Header),
				}, nil
			}),
		}},
		sem:       make(chan struct{}, 1),
		projectID: "project",

		oauthGate: make(chan struct{}, 1),
		loadToken: func(context.Context) (*oauth2.Token, error) {
			return &oauth2.Token{AccessToken: "fixture"}, nil
		},
	}

	err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error {
		admissions.Add(1)
		return nil
	})
	if !errors.Is(err, model.ErrProviderTransientRefusal) {
		t.Fatalf("SendWithAdmission error = %v, want transient refusal after one attempt", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want one attempt", got)
	}
	if got := admissions.Load(); got != 1 {
		t.Fatalf("admissions = %d, want one check per attempt", got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSendWithAdmissionRunsAfterCapacityAndCredentialsAndBeforeRetry(t *testing.T) {
	ctx := context.Background()
	attempts := 0
	checks := 0
	sem := make(chan struct{}, 1)
	client := &Client{
		httpClients: []*http.Client{{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			if checks != attempts || req.Header.Get("Authorization") != "Bearer synthetic" || req.GetBody != nil {
				t.Fatalf("request sent outside guarded attempt: checks=%d attempts=%d", checks, attempts)
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Status:     "503 secret-status-sentinel",
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"secret-provider-sentinel"}}`)),
				Header:     make(http.Header),
			}, nil
		})}},
		oauthGate: make(chan struct{}, 1),
		loadToken: func(context.Context) (*oauth2.Token, error) {
			return &oauth2.Token{AccessToken: "synthetic"}, nil
		},
		projectID: "configured-project",
		sem:       sem,
	}
	send := func() error {
		return client.SendWithAdmission(ctx, "device-token-sentinel", &model.NotificationPayload{Body: "secret-payload-sentinel"}, func(context.Context) error {
			if len(sem) != 1 {
				t.Fatal("admission ran before capacity was acquired")
			}
			checks++
			if checks == 2 {
				return errors.New("secret-admission-database-sentinel")
			}
			return nil
		})
	}
	err := send()
	if !errors.Is(err, model.ErrProviderTransientRefusal) {
		t.Fatalf("first attempt %v", err)
	}
	err = send()
	if !errors.Is(err, model.ErrProviderAdmissionCheck) || checks != 2 || attempts != 1 || len(sem) != 0 {
		t.Fatalf("dispatch returned %v, checks=%d attempts=%d capacity=%d", err, checks, attempts, len(sem))
	}
}

func TestFCMTenantPushClassifiesFinalProviderRefusal(t *testing.T) {
	for _, test := range []struct {
		status int
		want   error
	}{
		{http.StatusTooManyRequests, model.ErrProviderTransientRefusal},
		{http.StatusInternalServerError, model.ErrProviderTransientRefusal},
		{http.StatusServiceUnavailable, model.ErrProviderTransientRefusal},
		{http.StatusBadRequest, model.ErrProviderFailed},
		{0, model.ErrProviderOutcomeUnknown},
	} {
		t.Run(fmt.Sprint(test.status), func(t *testing.T) {
			t.Parallel()
			attempts, checks := 0, 0
			client := &Client{
				httpClients: []*http.Client{{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					attempts++
					status := http.StatusServiceUnavailable
					if attempts > 1 {
						status = test.status
					}
					if status == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{
						StatusCode: status,
						Body:       io.NopCloser(strings.NewReader("unstructured provider response")),
					}, nil
				})}},
				oauthGate: make(chan struct{}, 1),
				loadToken: func(context.Context) (*oauth2.Token, error) {
					return &oauth2.Token{AccessToken: "synthetic"}, nil
				},
				sem:       make(chan struct{}, 1),
				projectID: "configured-project",
			}
			send := func() error {
				return client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error {
					checks++
					return nil
				})
			}
			err := send()
			if !errors.Is(err, model.ErrProviderTransientRefusal) {
				t.Fatalf("first attempt %v", err)
			}
			err = send()
			if !errors.Is(err, test.want) || attempts != 2 || checks != 2 {
				t.Fatalf("send returned %v with %d attempts and %d admission checks, want %v and 2 each",
					err, attempts, checks, test.want)
			}
		})
	}
}

func TestFCMRejectedBearerRefresh(t *testing.T) {
	const rejectedBody = `{"error":{"status":"UNAUTHENTICATED","message":"secret-provider-sentinel"}}`
	const permissionDenied = `{"error":{"status":"PERMISSION_DENIED","message":"secret-provider-sentinel"}}`
	for _, tc := range []struct {
		name                        string
		repeat, stale, refreshed    bool
		denied                      bool
		attempts, checks, exchanges int
		want                        error
	}{
		{name: "refresh and re-admit", attempts: 2, checks: 2, exchanges: 2},
		{name: "stale after refresh", stale: true, attempts: 1, checks: 2, exchanges: 2, want: model.ErrProviderAdmission},
		{name: "one refresh per send", repeat: true, attempts: 2, checks: 2, exchanges: 2, want: model.ErrProviderUnavailable},
		{name: "late rejection keeps newer bearer", refreshed: true, attempts: 2, checks: 2, exchanges: 1},
		{name: "permanent IAM rejection", denied: true, attempts: 1, checks: 1, exchanges: 1, want: model.ErrProviderAuthorization},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts, checks, exchanges := 0, 0, 0
			client := newClient("target-project", 1, 1)
			client.oauthGate = make(chan struct{}, 1)
			client.loadToken = func(context.Context) (*oauth2.Token, error) {
				exchanges++
				return &oauth2.Token{AccessToken: fmt.Sprintf("bearer%d", exchanges)}, nil
			}
			client.httpClients[0].Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				attempts++
				wantBearer := fmt.Sprintf("Bearer bearer%d", attempts)
				if req.Header.Get("Authorization") != wantBearer || checks != attempts {
					t.Fatalf("send %d did not use a fresh, admitted bearer", attempts)
				}
				status, body := http.StatusOK, ""
				switch {
				case tc.denied:
					status, body = http.StatusForbidden, permissionDenied
				case attempts == 1 || tc.repeat:
					status, body = http.StatusUnauthorized, rejectedBody
				}
				if tc.refreshed && attempts == 1 {
					client.oauthToken.Store(&oauth2.Token{AccessToken: "bearer2"})
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			send := func() error {
				return client.SendWithAdmission(t.Context(), "registration", &model.NotificationPayload{}, func(context.Context) error {
					checks++
					if exchanges == 0 || len(client.sem) != 1 {
						t.Fatal("admission ran before OAuth credentials or capacity were ready")
					}
					if tc.stale && checks == 2 {
						return model.ErrProviderAdmission
					}
					return nil
				})
			}
			err := send()
			if !tc.denied {
				if !errors.Is(err, model.ErrProviderUnavailable) {
					t.Fatalf("first attempt %v", err)
				}
				err = send()
			}
			if !errors.Is(err, tc.want) || attempts != tc.attempts || checks != tc.checks || exchanges != tc.exchanges {
				t.Fatalf("send returned %v, attempts=%d checks=%d exchanges=%d", err, attempts, checks, exchanges)
			}
			if tc.repeat && client.oauthToken.Load() != nil {
				t.Fatal("the second rejected bearer remained cached")
			}
		})
	}
}

func TestFCMTransportAndOAuthErrorsRedactRawText(t *testing.T) {
	admit := func(context.Context) error { return nil }
	secret := errors.New("secret-transport-sentinel https://not-real/api/secret-token-sentinel")
	client := &Client{
		httpClients: []*http.Client{{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return nil, secret
		})}},
		oauthGate: make(chan struct{}, 1),
		loadToken: func(context.Context) (*oauth2.Token, error) {
			return &oauth2.Token{AccessToken: "synthetic"}, nil
		},
		sem:       make(chan struct{}, 1),
		projectID: "configured-project",
	}
	if err := client.SendWithAdmission(t.Context(), "device-token-sentinel", &model.NotificationPayload{}, admit); !errors.Is(err, model.ErrProviderOutcomeUnknown) || err.Error() != model.ErrProviderOutcomeUnknown.Error() {
		t.Fatalf("transport error = %v, want safe unknown outcome", err)
	}
	client.oauthToken.Store(nil)
	client.loadToken = func(context.Context) (*oauth2.Token, error) {
		return nil, &oauth2.RetrieveError{
			Response:  &http.Response{StatusCode: http.StatusBadRequest},
			Body:      []byte("oauth-body-sentinel"),
			ErrorCode: "invalid_grant",
		}
	}
	if err := client.SendWithAdmission(t.Context(), "device-token-sentinel", &model.NotificationPayload{}, admit); !errors.Is(err, model.ErrProviderUnavailable) || err.Error() != model.ErrProviderUnavailable.Error() {
		t.Fatalf("OAuth error = %v, want provider unavailable", err)
	}
	client.loadToken = func(context.Context) (*oauth2.Token, error) {
		return nil, fmt.Errorf("oauth-secret-sentinel: %w", context.DeadlineExceeded)
	}
	admit = func(context.Context) error {
		t.Fatal("admission ran after OAuth timeout")
		return nil
	}
	if err := client.SendWithAdmission(t.Context(), "device-token-sentinel", &model.NotificationPayload{}, admit); !errors.Is(err, model.ErrProviderUnavailable) || err.Error() != model.ErrProviderUnavailable.Error() {
		t.Fatalf("OAuth timeout = %v, want provider unavailable", err)
	}
}

func TestFCMLostReplyDoesNotRetryOrLoseUncertainty(t *testing.T) {
	attempts, checks := 0, 0
	client := &Client{
		httpClients: []*http.Client{{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			_, _ = io.Copy(io.Discard, req.Body)
			_ = req.Body.Close()
			return nil, io.ErrUnexpectedEOF
		})}},
		oauthGate: make(chan struct{}, 1),
		loadToken: func(context.Context) (*oauth2.Token, error) {
			return &oauth2.Token{AccessToken: "synthetic"}, nil
		},
		sem:       make(chan struct{}, 1),
		projectID: "configured-project",
	}
	err := client.SendWithAdmission(t.Context(), "device-token-sentinel", &model.NotificationPayload{}, func(context.Context) error {
		checks++
		if checks > 1 {
			return model.ErrProviderAdmission
		}
		return nil
	})
	if !errors.Is(err, model.ErrProviderOutcomeUnknown) || attempts != 1 || checks != 1 || len(client.sem) != 0 {
		t.Fatalf("lost reply returned %v, attempts=%d checks=%d capacity=%d", err, attempts, checks, len(client.sem))
	}
}

func TestFCMOAuthCredentialRejection(t *testing.T) {
	const invalidSignature = `{"error":"invalid_grant","error_description":"Invalid JWT Signature.","extra":"secret-body-sentinel"}`
	const disabledClient = `{"error":"disabled_client","error_description":"The OAuth client was disabled."}`
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		untrusted bool
		want      error
	}{
		{"invalid signature", http.StatusBadRequest, invalidSignature, false, model.ErrProviderAuthorization},
		{"disabled client", http.StatusBadRequest, disabledClient, false, model.ErrProviderAuthorization},
		{"deleted client", http.StatusBadRequest, `{"error":"deleted_client"}`, false, model.ErrProviderAuthorization},
		{"ambiguous disabled client", http.StatusBadRequest, `{"error":"disabled_client"}`, false, model.ErrProviderUnavailable},
		{"temporary HTTP failure", http.StatusServiceUnavailable, disabledClient, false, model.ErrProviderUnavailable},
		{"clock skew", http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Invalid JWT: Token must be a short-lived token (60 minutes) and in a reasonable timeframe."}`, false, model.ErrProviderUnavailable},
		{"generic invalid grant", http.StatusBadRequest, `{"error":"invalid_grant"}`, false, model.ErrProviderUnavailable},
		{"other grant error", http.StatusBadRequest, `{"error":"invalid_client","error_description":"Invalid JWT Signature."}`, false, model.ErrProviderUnavailable},
		{"other error description", http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Invalid JWT Signature. Extra text."}`, false, model.ErrProviderUnavailable},
		{"wrong status", http.StatusUnauthorized, invalidSignature, false, model.ErrProviderUnavailable},
		{"untrusted endpoint", http.StatusBadRequest, disabledClient, true, model.ErrProviderUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil || r.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || r.FormValue("assertion") == "" {
					t.Error("expected a service-account assertion exchange")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer auth.Close()

			endpoint := googleTokenEndpoint
			if tc.untrusted {
				endpoint = auth.URL
			}
			localURL, err := url.Parse(auth.URL)
			if err != nil {
				t.Fatal(err)
			}
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				localReq := req.Clone(req.Context())
				localReq.URL = localURL
				resp, err := http.DefaultTransport.RoundTrip(localReq)
				if err == nil {
					resp.Request = req
				}
				return resp, err
			})
			raw := oauthTestServiceAccount(t, endpoint)
			client, err := newClientForProject(t.Context(), raw, "routed-project", 1, 1, transport)
			if err != nil {
				t.Fatal(err)
			}
			client.httpClients[0].Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("FCM send ran after OAuth exchange failed")
				return nil, nil
			})
			err = client.SendWithAdmission(t.Context(), "device-token", &model.NotificationPayload{}, func(context.Context) error {
				t.Fatal("admission ran after OAuth exchange failed")
				return nil
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("OAuth exchange returned %v, want %v", err, tc.want)
			}
		})
	}
}

func oauthTestServiceAccount(t *testing.T, endpoint string) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "synthetic-project",
		"client_email": "test@synthetic-project.iam.gserviceaccount.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		"token_uri":    endpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestFCMOAuthRefreshAndWaitingSendersCanBeCanceled(t *testing.T) {
	var exchanges atomic.Int32
	refreshing := make(chan struct{})
	refreshCanceled := make(chan struct{})
	release := make(chan struct{})
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if exchanges.Add(1) == 1 {
			close(refreshing)
			select {
			case <-r.Context().Done():
				close(refreshCanceled)
			case <-release:
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"synthetic","token_type":"Bearer","expires_in":3600}`)
	}))
	defer auth.Close()
	defer close(release)

	raw := oauthTestServiceAccount(t, auth.URL)
	client, err := NewClientForProject(t.Context(), raw, "routed-project", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	var deliveries atomic.Int32
	client.httpClients[0].Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deliveries.Add(1)
		if req.URL.Path != "/v1/projects/routed-project/messages:send" {
			t.Error("FCM did not use the route project ID")
		}
		if req.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("FCM delivery used an unexpected OAuth token")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("")),
		}, nil
	})
	ctx, timeout := context.WithTimeout(t.Context(), 5*time.Second)
	defer timeout()

	send := func(ctx context.Context) error {
		return client.SendWithAdmission(ctx, "device-token-sentinel", &model.NotificationPayload{}, func(context.Context) error { return nil })
	}
	sendAsync := func() (context.CancelFunc, <-chan error) {
		sendCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- send(sendCtx) }()
		return cancel, done
	}
	waitCanceled := func(done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, model.ErrProviderUnavailable) {
				t.Fatalf("send returned %v, want provider unavailable", err)
			}
		case <-ctx.Done():
			t.Fatal("canceled send did not return")
		}
	}

	cancelRefresh, first := sendAsync()
	defer cancelRefresh()
	select {
	case <-refreshing:
	case <-ctx.Done():
		t.Fatal("FCM OAuth exchange did not start")
	}

	cancelWait, second := sendAsync()
	defer cancelWait()
	select {
	case err := <-second:
		t.Fatalf("send did not wait for OAuth: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancelWait()
	waitCanceled(second)
	if len(client.sem) != 0 || exchanges.Load() != 1 {
		t.Fatalf("waiting sender leaked capacity or started another exchange: capacity=%d exchanges=%d", len(client.sem), exchanges.Load())
	}

	cancelRefresh()
	waitCanceled(first)
	select {
	case <-refreshCanceled:
	case <-ctx.Done():
		t.Fatal("FCM OAuth exchange did not observe request cancellation")
	}
	if len(client.sem) != 0 || deliveries.Load() != 0 {
		t.Fatalf("canceled attempts left capacity=%d or delivered=%d", len(client.sem), deliveries.Load())
	}
	for range 2 {
		if err := send(ctx); err != nil {
			t.Fatalf("send after OAuth cancellation: %v", err)
		}
	}
	if exchanges.Load() != 2 || deliveries.Load() != 2 {
		t.Fatalf("expected one successful cached refresh and two deliveries, exchanges=%d deliveries=%d", exchanges.Load(), deliveries.Load())
	}
}

func TestPrivateLiveActivityFCMReturnsRetryableRefusalAfterOneSubmission(t *testing.T) {
	attempts, checks := 0, 0
	retryAt := time.Now().UTC().Truncate(time.Second).Add(75 * time.Second)
	var status int
	var retryAfter string
	identity := model.PrivateLiveActivityIdentity{
		InstanceID: uuid.New(), InstallationID: uuid.New(), OwnershipVersion: 12, DispatchVersion: 5,
	}
	client := &Client{
		httpClients: []*http.Client{{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts++
			var body FcmRequest
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			data := body.Message.Data
			if attempts != checks || req.Header.Get("Authorization") != "Bearer synthetic" ||
				req.URL.Path != "/v1/projects/tenant-project/messages:send" ||
				data["instance_id"] != identity.InstanceID.String() || data["activity_id"] != "order" ||
				data["installation_id"] != identity.InstallationID.String() ||
				data["ownership_version"] != strconv.FormatInt(identity.OwnershipVersion, 10) ||
				data["dispatch_version"] != strconv.FormatInt(identity.DispatchVersion, 10) ||
				data["state"] != "new" || data["action"] != "update" {
				t.Fatalf("unexpected private FCM data: %+v", data)
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": []string{retryAfter}},
				Body: io.NopCloser(strings.NewReader(`{"error":{"message":"device-token-sentinel"}}`))}, nil
		})}},
		oauthGate: make(chan struct{}, 1),
		loadToken: func(context.Context) (*oauth2.Token, error) {
			return &oauth2.Token{AccessToken: "synthetic"}, nil
		},
		projectID: "tenant-project",
		sem:       make(chan struct{}, 1),
	}
	request := &model.LiveActivityRequest{
		Action: model.LiveActivityActionUpdate, ActivityID: "order", ActivityType: "Order", Private: &identity,
		Payload: []byte(`{"state":"new","instance_id":"forged","installation_id":"first","installation_id":"second","ownership_version":99,"dispatch_version":100,"activity_id":"bogus","action":"end"}`),
	}
	for _, test := range []struct {
		name       string
		status     int
		retryAfter string
		delay      time.Duration
		backoff    time.Duration
	}{
		{"service unavailable with date hint", http.StatusServiceUnavailable, retryAt.Format(http.TimeFormat), 0, 10 * time.Second},
		{"server error without hint", http.StatusInternalServerError, "", 0, 10 * time.Second},
		{"rate limit without hint", http.StatusTooManyRequests, "", 0, time.Minute},
		{"rate limit with invalid hint", http.StatusTooManyRequests, "invalid", 0, time.Minute},
		{"rate limit with expired hint", http.StatusTooManyRequests, retryAt.Add(-time.Hour).Format(http.TimeFormat), 0, time.Minute},
		{"rate limit with zero hint", http.StatusTooManyRequests, "0", 0, time.Minute},
		{"rate limit with short hint", http.StatusTooManyRequests, "1", time.Second, time.Minute},
		{"rate limit with long hint", http.StatusTooManyRequests, "120", 2 * time.Minute, time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, retryAfter = test.status, test.retryAfter
			attempts, checks = 0, 0
			before := time.Now()
			err := client.SendLiveActivityWithAdmission(t.Context(), "device-token-sentinel", request, func(context.Context) error {
				checks++
				return nil
			})
			var hint *model.ProviderRetryAfter
			if !errors.Is(err, model.ErrProviderTransientRefusal) || !errors.As(err, &hint) || checks != 1 || attempts != 1 {
				t.Fatalf("private FCM send returned %v, attempts=%d checks=%d", err, attempts, checks)
			}
			if hint.Backoff != test.backoff {
				t.Fatalf("private FCM retry backoff = %s, want %s", hint.Backoff, test.backoff)
			}
			earliest, latest := before.Add(test.delay), time.Now().Add(test.delay)
			if test.retryAfter == retryAt.Format(http.TimeFormat) {
				earliest, latest = retryAt, retryAt
			} else if test.delay == 0 && test.retryAfter != "0" {
				earliest, latest = time.Time{}, time.Time{}
			}
			if hint.Time.Before(earliest) || hint.Time.After(latest) {
				t.Fatalf("private FCM retry time = %v, want between %v and %v", hint.Time, earliest, latest)
			}
		})
	}
}

func TestLiveActivityFCMCollapseKey(t *testing.T) {
	identity := &model.PrivateLiveActivityIdentity{
		InstanceID: uuid.New(), InstallationID: uuid.New(), OwnershipVersion: 1, DispatchVersion: 2,
	}
	for _, test := range []struct {
		name    string
		action  model.LiveActivityAction
		private *model.PrivateLiveActivityIdentity
		options json.RawMessage
		wantKey string
	}{
		{name: "private end default", action: model.LiveActivityActionEnd, private: identity},
		{name: "private end explicit", action: model.LiveActivityActionEnd, private: identity, options: json.RawMessage(`{"collapse_id":"shared"}`)},
		{name: "private update default", action: model.LiveActivityActionUpdate, private: identity, wantKey: "event"},
		{name: "private update explicit", action: model.LiveActivityActionUpdate, private: identity, options: json.RawMessage(`{"collapse_id":"shared"}`), wantKey: "shared"},
		{name: "legacy end default", action: model.LiveActivityActionEnd, wantKey: "event"},
		{name: "legacy end explicit", action: model.LiveActivityActionEnd, options: json.RawMessage(`{"collapse_id":"shared"}`), wantKey: "shared"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := &Client{
				httpClients: []*http.Client{{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					var wire struct {
						Message struct {
							Android map[string]json.RawMessage `json:"android"`
							Data    map[string]string          `json:"data"`
						} `json:"message"`
					}
					if err := json.NewDecoder(req.Body).Decode(&wire); err != nil {
						t.Fatal(err)
					}
					got, present := wire.Message.Android["collapse_key"]
					if present != (test.wantKey != "") || present && string(got) != strconv.Quote(test.wantKey) {
						t.Errorf("android collapse_key = %s (present=%t), want %q", got, present, test.wantKey)
					}
					if wire.Message.Data["action"] != string(test.action) {
						t.Errorf("wire action = %q, want %q", wire.Message.Data["action"], test.action)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})}},
				projectID: "tenant-project",
				sem:       make(chan struct{}, 1),
			}
			request := &model.LiveActivityRequest{
				Action: test.action, ActivityID: "event", ActivityType: "Order", Private: test.private, Options: test.options,
			}
			var admit model.ProviderAdmission
			if test.private != nil {
				admit = func(context.Context) error { return nil }
			}
			if err := client.SendLiveActivityWithAdmission(t.Context(), "synthetic-token", request, admit); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFCMRetryAfterWithoutInlineRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		delay      time.Duration
	}{
		{"zero", 503, "0", 0}, {"short", 429, "1", time.Second}, {"long", 429, "60", time.Minute}, {"fallback", 429, "", time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			client := &Client{
				httpClients: []*http.Client{{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					attempts++
					if attempts == 1 {
						header := http.Header{}
						if tc.retryAfter != "" {
							header.Set("Retry-After", tc.retryAfter)
						}
						return &http.Response{
							StatusCode: tc.status,
							Header:     header,
							Body:       io.NopCloser(strings.NewReader("{}")),
						}, nil
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})}},
				oauthGate: make(chan struct{}, 1),
				loadToken: func(context.Context) (*oauth2.Token, error) {
					return &oauth2.Token{AccessToken: "synthetic"}, nil
				},
				sem:       make(chan struct{}, 1),
				projectID: "project",
			}
			start := time.Now()
			err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error { return nil })
			var hint *model.ProviderRetryAfter
			if !errors.As(err, &hint) || attempts != 1 || time.Since(start) > 500*time.Millisecond {
				t.Fatalf("hint %v attempts %d", err, attempts)
			}
			if tc.retryAfter == "" {
				if !hint.Time.IsZero() || hint.Backoff != tc.delay {
					t.Fatalf("fallback %+v", hint)
				}
			} else if hint.Time.Before(start.Add(tc.delay)) || hint.Time.After(time.Now().Add(tc.delay)) {
				t.Fatalf("retry at %s", hint.Time)
			}
		})
	}
}

func TestFCMNotificationPayloadLimitAndRetry(t *testing.T) {
	id := uuid.NewString()
	client := newClient("target-project", 1, 1)
	client.oauthGate = make(chan struct{}, 1)
	client.loadToken = func(context.Context) (*oauth2.Token, error) {
		return &oauth2.Token{AccessToken: "synthetic"}, nil
	}
	attempts, checks := 0, 0
	client.httpClients[0].Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		attempts++
		var wire FcmRequest
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Fatal(err)
		}
		if wire.Message.Token != "device" || wire.Message.Data["notification_id"] != id || wire.Message.Android.CollapseKey != "thread" {
			t.Fatalf("wrong target, identity or collapse key on attempt %d", attempts)
		}
		response := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}
		if attempts == 1 {
			response.Header = http.Header{"Retry-After": {"0"}}
			response.StatusCode = http.StatusTooManyRequests
		}
		return response, nil
	})
	payload := &model.NotificationPayload{Silent: true, CollapseID: "thread", Data: map[string]string{"notification_id": id}}
	const empty = `{"data":{"notification_id":"","text":""},"android":{"collapse_key":"thread","priority":"NORMAL"}}`
	payload.Data["text"] = strings.Repeat("x", 4096-len(empty)-len(id))
	admit := func(context.Context) error { checks++; return nil }
	if err := client.SendWithAdmission(t.Context(), "device", payload, admit); !errors.Is(err, model.ErrProviderTransientRefusal) || attempts != 1 {
		t.Fatalf("first attempt %v", err)
	}
	if err := client.SendWithAdmission(t.Context(), "device", payload, admit); err != nil {
		t.Fatal(err)
	}
	payload.Data["text"] += "x"
	if err := client.SendWithAdmission(t.Context(), "device", payload, admit); !errors.Is(err, model.ErrProviderFailed) || attempts != 2 || checks != 2 {
		t.Fatalf("oversize FCM payload = %v, %d attempts, %d admissions", err, attempts, checks)
	}
}

func TestFCMExpiryWaitingForCapacity(t *testing.T) {
	client := newClient("project", 1, 1)
	client.oauthGate = make(chan struct{}, 1)
	client.loadToken = func(context.Context) (*oauth2.Token, error) { return &oauth2.Token{AccessToken: "synthetic"}, nil }
	client.sem <- struct{}{}
	client.httpClients[0].Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("expired request reached provider")
		return nil, nil
	})
	expires := time.Now().Add(25 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := client.SendWithAdmission(ctx, "device", &model.NotificationPayload{ExpiresAt: &expires}, func(context.Context) error {
		t.Fatal("expired request admitted")
		return nil
	})
	if !errors.Is(err, model.ErrProviderAdmission) || ctx.Err() != nil {
		t.Fatalf("expiry before admission = %v", err)
	}
}

func TestFCMExpiryWaitingForRefresh(t *testing.T) {
	client := newClient("project", 1, 1)
	client.oauthGate = make(chan struct{}, 1)
	var exchanges atomic.Int32
	client.loadToken = func(ctx context.Context) (*oauth2.Token, error) {
		exchanges.Add(1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	results := make(chan error, 50)
	expires := time.Now().Add(100 * time.Millisecond)
	for range cap(results) {
		go func() {
			results <- client.SendWithAdmission(ctx, "device", &model.NotificationPayload{ExpiresAt: &expires}, nil)
		}()
	}
	for range cap(results) {
		if err := <-results; !errors.Is(err, model.ErrProviderAdmission) {
			t.Fatalf("expiry during refresh = %v", err)
		}
	}
	if got := exchanges.Load(); got != 1 {
		t.Fatalf("expected one exchange before expiry, got %d", got)
	}
}
