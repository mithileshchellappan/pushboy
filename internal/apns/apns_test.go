package apns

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
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestChannelCreationFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		status                   int
		body                     string
		permanentAuth, safeRetry bool
	}{
		{http.StatusForbidden, `{"reason":"InvalidProviderToken"}`, true, true},
		{http.StatusForbidden, `{"reason":"ExpiredProviderToken"}`, false, true},
		{http.StatusForbidden, `{"reason":"ChannelNotRegistered"}`, false, false},
		{http.StatusForbidden, `{"reason":"unrecognized"}`, false, false},
		{http.StatusInternalServerError, `{"reason":"InvalidProviderToken"}`, false, false},
		{http.StatusForbidden, `{"reason":"TopicMismatch"}`, true, true},
		{http.StatusBadRequest, `{"reason":"TopicMismatch"}`, false, false},
		{http.StatusBadRequest, `{"reason":"CannotCreateChannelConfig"}`, false, true},
		{http.StatusBadRequest, `{"reason":"FeatureNotEnabled"}`, false, true},
		{http.StatusBadRequest, `{"reason":"BadRequestParams"}`, false, true},
		{http.StatusBadRequest, `{"reason":"MissingPushType"}`, false, true},
		{http.StatusBadRequest, `{"reason":"UnknownChannelRejection"}`, false, false},
		{http.StatusNotFound, `{"reason":"BadPath"}`, false, true},
		{http.StatusMethodNotAllowed, `{"reason":"MethodNotAllowed"}`, false, true},
		{http.StatusRequestEntityTooLarge, `{"reason":"PayloadTooLarge"}`, false, true},
		{http.StatusTooManyRequests, `{"reason":"TooManyProviderTokenUpdates"}`, false, true},
		{http.StatusServiceUnavailable, `{"reason":"CannotCreateChannelConfig"}`, false, false},
		{http.StatusBadRequest, `{"reason":"BadTopic"}`, false, true},
	} {
		err := newResponseError(tc.status, []byte(tc.body))
		if errors.Is(err, model.ErrProviderAuthorization) != tc.permanentAuth || errors.Is(err, ErrChannelRequestRejected) != tc.safeRetry {
			t.Errorf("[%d %s] auth=%t, safe retry=%t", tc.status, tc.body,
				errors.Is(err, model.ErrProviderAuthorization), errors.Is(err, ErrChannelRequestRejected))
		}
	}
}

func TestAPNsTenantPushRespectsMaxConcurrent(t *testing.T) {
	const maxConcurrent = 3
	const totalRequests = 12

	var inFlight, peak atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-release
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := testChannelClient(server)
	client.sem = make(chan struct{}, maxConcurrent)

	var wg sync.WaitGroup
	errs := make(chan error, totalRequests)
	for range totalRequests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error { return nil })
		}()
	}

	// Let requests pile up against the semaphore, then release the server.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("SendWithAdmission error = %v", err)
		}
	}
	if got := peak.Load(); got > maxConcurrent {
		t.Fatalf("peak in-flight requests = %d, want <= %d", got, maxConcurrent)
	}
}

func TestNewClientPoolAndConcurrencyDefaults(t *testing.T) {
	client := NewClient([]byte("key"), "kid", "team", "bundle", false, "", 8, 0, 2)
	if got := len(client.httpClients); got != 8 {
		t.Fatalf("pool size = %d, want 8", got)
	}
	if got := cap(client.sem); got != 8*900 {
		t.Fatalf("max concurrent = %d, want %d", got, 8*900)
	}
	if got := client.maxRetries; got != 2 {
		t.Fatalf("max retries = %d, want 2", got)
	}

	client = NewClient([]byte("key"), "kid", "team", "bundle", false, "", 0, 50, 0)
	if got := len(client.httpClients); got != 1 {
		t.Fatalf("pool size = %d, want 1 when configured below minimum", got)
	}
	if got := cap(client.sem); got != 50 {
		t.Fatalf("max concurrent = %d, want 50", got)
	}
}

type apnsTestRoundTripper func(*http.Request) (*http.Response, error)

func (f apnsTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAPNsAdmissionGuardsEachNormalPushAttempt(t *testing.T) {
	client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)

	attempts, checks := 0, 0
	client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		attempts++
		if attempts != checks || req.URL.Path != "/3/device/device-token-sentinel" || req.GetBody != nil {
			t.Errorf("attempt %d used an unguarded request (checks %d)", attempts, checks)
		}
		if req.Header.Get("Apns-Topic") != "com.example.app" || req.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("APNs request did not use the route topic and credentials")
		}
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": []string{"0"}},
			Body:       io.NopCloser(strings.NewReader(`{"reason":"provider-secret-sentinel"}`)),
		}, nil
	})
	admit := func(context.Context) error {
		if len(client.sem) != 1 || client.cachedJWT == "" {
			t.Error("admission ran before capacity and credentials")
		}
		checks++
		if checks == 2 {
			return fmt.Errorf("database-secret-sentinel: %w", model.ErrProviderAdmission)
		}
		return nil
	}
	client.cachedJWT = "synthetic"
	client.jwtExpiry = time.Now().Add(time.Hour)
	err := client.SendWithAdmission(t.Context(), "device-token-sentinel", &model.NotificationPayload{}, admit)
	if !errors.Is(err, model.ErrProviderAdmission) || attempts != 1 || checks != 2 || len(client.sem) != 0 {
		t.Fatalf("send returned %v, attempts=%d checks=%d capacity=%d", err, attempts, checks, len(client.sem))
	}
}

func TestAPNsCanceledAdmissionIsProviderUnavailable(t *testing.T) {
	client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)
	client.cachedJWT = "synthetic"
	client.jwtExpiry = time.Now().Add(time.Hour)
	client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("transport ran after admission was canceled")
		return nil, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := client.SendWithAdmission(ctx, "token", &model.NotificationPayload{}, func(context.Context) error {
		cancel()
		return nil
	})
	if !errors.Is(err, model.ErrProviderUnavailable) {
		t.Fatalf("send returned %v, want provider unavailable", err)
	}
}

func TestAPNsTenantPushClassifiesFinalProviderRefusal(t *testing.T) {
	for _, test := range []struct {
		name  string
		first int
		last  int
		want  error
	}{
		{"accepted", http.StatusOK, 0, nil},
		{"rate limit retry exhausted", http.StatusTooManyRequests, http.StatusTooManyRequests, model.ErrProviderTransientRefusal},
		{"internal server error", http.StatusInternalServerError, 0, model.ErrProviderTransientRefusal},
		{"service unavailable", http.StatusServiceUnavailable, 0, model.ErrProviderTransientRefusal},
		{"permanent refusal on retry", http.StatusTooManyRequests, http.StatusBadRequest, model.ErrProviderFailed},
		{"lost reply on retry", http.StatusTooManyRequests, 0, model.ErrProviderOutcomeUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)
			client.cachedJWT = "synthetic"
			client.jwtExpiry = time.Now().Add(time.Hour)
			attempts, checks := 0, 0
			client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
				attempts++
				status := test.first
				if attempts > 1 {
					status = test.last
				}
				if status == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Retry-After": []string{"0"}},
					Body:       io.NopCloser(strings.NewReader("unstructured provider response")),
				}, nil
			})
			err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error {
				checks++
				return nil
			})
			wantAttempts := 1
			if test.first == http.StatusTooManyRequests {
				wantAttempts++
			}
			if !errors.Is(err, test.want) || attempts != wantAttempts || checks != wantAttempts {
				t.Fatalf("send returned %v with %d attempts and %d admission checks, want %v and %d each",
					err, attempts, checks, test.want, wantAttempts)
			}
		})
	}
}

func TestAPNsInvalidationRequiresRecognizedStatusAndReason(t *testing.T) {
	for _, test := range []struct {
		status  int
		body    string
		invalid bool
	}{
		{400, `{"reason":"BadDeviceToken"}`, true},
		{410, `{"reason":"Unregistered"}`, true},
		{400, `{"reason":"DeviceTokenNotForTopic"}`, false},
		{400, `{"reason":"provider-secret-sentinel BadDeviceToken"}`, false},
		{400, `{"reason":"Unregistered"}`, false},
		{410, `{"reason":"BadDeviceToken"}`, false},
		{400, `{"reason":"ChannelNotRegistered"}`, false},
	} {
		err := newResponseError(test.status, []byte(test.body))
		if errors.Is(model.SafeProviderError(err), model.ErrProviderInvalidToken) != test.invalid {
			t.Errorf("%d %s returned %v, want invalid=%t", test.status, test.body, err, test.invalid)
		}
		if strings.Contains(err.Error(), "provider-secret-sentinel") {
			t.Errorf("APNs leaked its response body in %v", err)
		}
	}
}

func TestAPNsLostReplyOrDialRefusalPreserveDefinitiveOutcome(t *testing.T) {
	for _, test := range []struct {
		name          string
		connecting    bool
		gotConnection bool
		transportErr  error
		want          error
		wantChecks    int
	}{
		{"lost reply", true, true, io.ErrUnexpectedEOF, model.ErrProviderOutcomeUnknown, 1},
		{"dial refusal after transport reused connection", true, true, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, model.ErrProviderOutcomeUnknown, 1},
		{"timeout after connecting", true, true, context.DeadlineExceeded, model.ErrProviderOutcomeUnknown, 1},
		{"timeout before connecting", false, false, context.DeadlineExceeded, model.ErrProviderUnavailable, 1},
		{"TLS failure before connecting", true, false, io.ErrUnexpectedEOF, model.ErrProviderUnavailable, 1},
		{"first dial refused", true, false, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, model.ErrProviderAdmission, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempts, checks := 0, 0
			client := &Client{endpoint: "https://apns.example", maxRetries: 1, httpClients: []*http.Client{{
				Transport: apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					attempts++
					trace := httptrace.ContextClientTrace(req.Context())
					if test.connecting {
						trace.GetConn("apns.example:443")
					}
					if test.gotConnection {
						trace.GotConn(httptrace.GotConnInfo{})
					}
					return nil, test.transportErr
				}),
			}}}
			client.cachedJWT = "synthetic"
			client.jwtExpiry = time.Now().Add(time.Hour)
			err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error {
				checks++
				if checks > 1 {
					return model.ErrProviderAdmission
				}
				return nil
			})
			if !errors.Is(err, test.want) || attempts != 1 || checks != test.wantChecks {
				t.Fatalf("send returned %v, attempts=%d checks=%d; want %v and %d checks", err, attempts, checks, test.want, test.wantChecks)
			}
		})
	}
}

func TestPrivateLiveActivityAPNsReturnsRetryableRefusalAfterOneSubmission(t *testing.T) {
	client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)
	client.cachedJWT = "synthetic"
	client.jwtExpiry = time.Now().Add(time.Hour)
	attempts, checks := 0, 0
	var status int
	var retryAfter string
	identity := model.PrivateLiveActivityIdentity{
		InstanceID: uuid.New(), InstallationID: uuid.New(), OwnershipVersion: 8, DispatchVersion: 1,
	}
	client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		attempts++
		var body struct {
			APS struct {
				Attributes    map[string]any `json:"attributes"`
				Channel       string         `json:"input-push-channel"`
				RequestUpdate int            `json:"input-push-token"`
			} `json:"aps"`
		}
		decoder := json.NewDecoder(req.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&body); err != nil {
			t.Fatal(err)
		}
		attributes := body.APS.Attributes
		if checks != attempts || req.Header.Get("Authorization") != "Bearer synthetic" ||
			req.Header.Get("Apns-Topic") != "com.example.app.push-type.liveactivity" ||
			attributes["pushboyActivityId"] != "order" || attributes["pushboyInstanceId"] != identity.InstanceID.String() ||
			attributes["pushboyInstallationId"] != identity.InstallationID.String() ||
			attributes["pushboyOwnershipVersion"] != json.Number(strconv.FormatInt(identity.OwnershipVersion, 10)) ||
			attributes["customerLabel"] != "expected" || body.APS.RequestUpdate != 1 || body.APS.Channel != "" {
			t.Fatalf("unexpected private APNs request: %+v", body)
		}
		if got := attributes["eventId"]; got != json.Number("9007199254740993") {
			t.Errorf("private APNs attributes.eventId = %v, want the exact JSON number 9007199254740993", got)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": []string{retryAfter}},
			Body: io.NopCloser(strings.NewReader(`{"reason":"device-token-sentinel"}`))}, nil
	})
	request := &model.LiveActivityRequest{
		Action: model.LiveActivityActionStart, ActivityID: "order", Private: &identity, RequestUpdateToken: true,
		Payload: []byte(`{"state":"new"}`),
		Options: []byte(`{"alert":{"title":"Private event"},"attributesType":"Order","attributes":{"pushboyActivityId":"forged","pushboyInstanceId":"forged","pushboyInstallationId":"old","pushboyInstallationId":"forged","pushboyOwnershipVersion":99,"customerLabel":"expected","eventId":9007199254740993}}`),
	}
	admit := func(ctx context.Context) error {
		checks++
		return ctx.Err()
	}
	for _, test := range []struct {
		name       string
		status     int
		retryAfter string
		delay      time.Duration
	}{
		{"rate limit hint", http.StatusTooManyRequests, "30", 30 * time.Second},
		{"server error without hint", http.StatusInternalServerError, "", 15 * time.Minute},
		{"server unavailable with short hint", http.StatusServiceUnavailable, "30", 15 * time.Minute},
		{"server unavailable with longer hint", http.StatusServiceUnavailable, "1200", 20 * time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, retryAfter = test.status, test.retryAfter
			attempts, checks = 0, 0
			before := time.Now()
			err := client.SendLiveActivityWithAdmission(t.Context(), "device-token-sentinel", request, admit)
			var hint *model.ProviderRetryAfter
			if !errors.Is(err, model.ErrProviderTransientRefusal) || !errors.As(err, &hint) || attempts != 1 || checks != 1 {
				t.Fatalf("private APNs send returned %v, attempts=%d, checks=%d", err, attempts, checks)
			}
			if hint.Time.Before(before.Add(test.delay)) || hint.Time.After(time.Now().Add(test.delay)) {
				t.Fatalf("private APNs retry time = %v, want %s from response", hint.Time, test.delay)
			}
		})
	}
	request.InputPushChannel = "public-channel"
	attempts = 0
	if err := client.SendLiveActivityWithAdmission(t.Context(), "device-token-sentinel", request, admit); !errors.Is(err, model.ErrProviderFailed) || attempts != 0 {
		t.Fatalf("private APNs accepted broadcast channel or ran transport: err=%v attempts=%d", err, attempts)
	}
}

func TestAPNsDataCannotOverwriteAPS(t *testing.T) {
	client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 0)
	client.cachedJWT = "synthetic"
	client.jwtExpiry = time.Now().Add(time.Hour)

	var body map[string]any
	client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{
		Title: "Real Title",
		Body:  "Real Body",
		Data:  map[string]string{"aps": "forged", "custom": "kept"},
	}, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("SendWithAdmission error = %v", err)
	}
	apsMap, ok := body["aps"].(map[string]any)
	if !ok {
		t.Fatalf("aps field was overwritten: %#v", body["aps"])
	}
	alert, ok := apsMap["alert"].(map[string]any)
	if !ok || alert["title"] != "Real Title" || alert["body"] != "Real Body" {
		t.Fatalf("unexpected aps alert: %#v", apsMap["alert"])
	}
	if body["custom"] != "kept" {
		t.Fatalf("custom data = %#v, want kept", body["custom"])
	}
}

func TestAPNsLiveActivityEscapesDeviceTokenPath(t *testing.T) {
	client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 0)
	client.cachedJWT = "synthetic"
	client.jwtExpiry = time.Now().Add(time.Hour)

	var gotEscapedPath string
	client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		gotEscapedPath = req.URL.EscapedPath()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	err := client.SendLiveActivityWithAdmission(t.Context(), "tok/with?special#chars", &model.LiveActivityRequest{
		Action:     model.LiveActivityActionUpdate,
		ActivityID: "act-1",
		Payload:    []byte(`{"state":"ok"}`),
	}, func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("SendLiveActivityWithAdmission error = %v", err)
	}
	want := "/3/device/tok%2Fwith%3Fspecial%23chars"
	if gotEscapedPath != want {
		t.Fatalf("escaped path = %q, want %q", gotEscapedPath, want)
	}
}

func TestAPNsExpiredProviderTokenEvictsAndRetriesOnce(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	p8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})

	t.Run("normal push evicts and retries once with fresh JWT", func(t *testing.T) {
		client := NewClient(p8, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 0)
		client.cachedJWT = "stale-jwt"
		client.jwtExpiry = time.Now().Add(time.Hour)

		var authHeaders []string
		client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
			authHeaders = append(authHeaders, req.Header.Get("Authorization"))
			if len(authHeaders) == 1 {
				return &http.Response{
					StatusCode: http.StatusForbidden,
					Body:       io.NopCloser(strings.NewReader(`{"reason":"ExpiredProviderToken"}`)),
				}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		if err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error { return nil }); err != nil {
			t.Fatalf("SendWithAdmission error = %v", err)
		}
		if len(authHeaders) != 2 || authHeaders[0] != "Bearer stale-jwt" || authHeaders[1] == "Bearer stale-jwt" || !strings.HasPrefix(authHeaders[1], "Bearer ") {
			t.Fatalf("unexpected auth headers across refresh: %v", authHeaders)
		}
	})

	t.Run("repeated expired token stops after one retry and returns unavailable", func(t *testing.T) {
		client := NewClient(p8, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 0)
		client.cachedJWT = "stale-jwt"
		client.jwtExpiry = time.Now().Add(time.Hour)

		attempts := 0
		client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader(`{"reason":"ExpiredProviderToken"}`)),
			}, nil
		})

		err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error { return nil })
		if !errors.Is(err, model.ErrProviderUnavailable) || attempts != 2 {
			t.Fatalf("repeated expired token err=%v attempts=%d, want ErrProviderUnavailable after 2 attempts", err, attempts)
		}
		if client.cachedJWT != "" {
			t.Fatalf("cachedJWT = %q, want evicted after second rejection", client.cachedJWT)
		}
	})

	t.Run("private live activity evicts stale JWT without retrying inline", func(t *testing.T) {
		client := NewClient(p8, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)
		client.cachedJWT = "stale-jwt"
		client.jwtExpiry = time.Now().Add(time.Hour)

		attempts := 0
		client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Body:       io.NopCloser(strings.NewReader(`{"reason":"ExpiredProviderToken"}`)),
			}, nil
		})
		identity := model.PrivateLiveActivityIdentity{
			InstanceID: uuid.New(), InstallationID: uuid.New(), OwnershipVersion: 1, DispatchVersion: 1,
		}
		err := client.SendLiveActivityWithAdmission(t.Context(), "token", &model.LiveActivityRequest{
			Action:     model.LiveActivityActionUpdate,
			ActivityID: "act-1",
			Private:    &identity,
			Payload:    []byte(`{"state":"ok"}`),
		}, func(context.Context) error { return nil })
		if !errors.Is(err, model.ErrProviderUnavailable) || attempts != 1 {
			t.Fatalf("private send returned err=%v attempts=%d, want ErrProviderUnavailable after 1 attempt", err, attempts)
		}
		if client.cachedJWT != "" {
			t.Fatalf("cachedJWT = %q, want evicted", client.cachedJWT)
		}
	})
}

func TestAPNsRetryAfterClampedAndRespectsContext(t *testing.T) {
	t.Run("stops inline retry when Retry-After exceeds maxBackoff", func(t *testing.T) {
		client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 2)
		client.cachedJWT = "synthetic"
		client.jwtExpiry = time.Now().Add(time.Hour)

		attempts := 0
		client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"3600"}},
				Body:       io.NopCloser(strings.NewReader(`{"reason":"TooManyRequests"}`)),
			}, nil
		})

		start := time.Now()
		err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error { return nil })
		elapsed := time.Since(start)
		if !errors.Is(err, model.ErrProviderTransientRefusal) || attempts != 1 {
			t.Fatalf("SendWithAdmission err=%v attempts=%d, want ErrProviderTransientRefusal after 1 attempt", err, attempts)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("elapsed = %v, expected immediate refusal without waiting past inline cap", elapsed)
		}
	})

	t.Run("honors Retry-After within maxBackoff", func(t *testing.T) {
		client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)
		client.cachedJWT = "synthetic"
		client.jwtExpiry = time.Now().Add(time.Hour)

		attempts := 0
		client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": []string{"1"}},
					Body:       io.NopCloser(strings.NewReader(`{"reason":"TooManyRequests"}`)),
				}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		start := time.Now()
		err := client.SendWithAdmission(t.Context(), "token", &model.NotificationPayload{}, func(context.Context) error { return nil })
		elapsed := time.Since(start)
		if err != nil || attempts != 2 {
			t.Fatalf("SendWithAdmission err=%v attempts=%d, want nil and 2 attempts", err, attempts)
		}
		if elapsed < 900*time.Millisecond || elapsed > 2*time.Second {
			t.Fatalf("elapsed = %v, expected Retry-After wait around 1s", elapsed)
		}
	})

	t.Run("cancels during Retry-After wait", func(t *testing.T) {
		client := NewClient(nil, "kid", "team", "com.example.app", false, "https://apns.example", 1, 1, 1)
		client.cachedJWT = "synthetic"
		client.jwtExpiry = time.Now().Add(time.Hour)

		attempts := 0
		client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
			attempts++
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"1"}},
				Body:       io.NopCloser(strings.NewReader(`{"reason":"TooManyRequests"}`)),
			}, nil
		})

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		err := client.SendWithAdmission(ctx, "token", &model.NotificationPayload{}, func(context.Context) error { return nil })
		if !errors.Is(err, model.ErrProviderUnavailable) || attempts != 1 {
			t.Fatalf("canceled Retry-After err=%v attempts=%d, want ErrProviderUnavailable after 1 attempt", err, attempts)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("elapsed = %v, expected prompt cancellation", elapsed)
		}
	})
}

func TestAPNsSendLiveActivityBroadcastWithAdmission(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	p8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})

	t.Run("sends update and end to broadcast endpoint with channel headers", func(t *testing.T) {
		for _, action := range []model.LiveActivityAction{model.LiveActivityActionUpdate, model.LiveActivityActionEnd} {
			t.Run(string(action), func(t *testing.T) {
				var gotPath string
				var gotHeaders http.Header
				var gotRawBody string
				var gotBody map[string]any
				admitted := 0

				client := NewClient(p8, "KID1234567", "TEAM123456", "com.example.live", true, "https://broadcast.test", 1, 1, 1)
				client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					gotPath = req.URL.Path
					gotHeaders = req.Header.Clone()
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						t.Errorf("read body: %v", err)
					}
					gotRawBody = string(raw)
					if err := json.Unmarshal(raw, &gotBody); err != nil {
						t.Errorf("decode body: %v", err)
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
				})

				err := client.SendLiveActivityBroadcastWithAdmission(t.Context(), "Q2hhbm5lbDE=", &model.LiveActivityRequest{
					Action:     action,
					ActivityID: "match-1",
					Payload:    json.RawMessage(`{"score":"2-1","eventId":9007199254740993}`),
					CreatedAt:  time.Unix(1700000000, 0).UTC(),
				}, func(context.Context) error {
					admitted++
					return nil
				})
				if err != nil {
					t.Fatalf("SendLiveActivityBroadcastWithAdmission(%s) error = %v", action, err)
				}
				if admitted != 1 {
					t.Fatalf("admitted = %d, want 1", admitted)
				}
				if gotPath != "/4/broadcasts/apps/com.example.live" {
					t.Fatalf("path = %q, want /4/broadcasts/apps/com.example.live", gotPath)
				}
				if gotHeaders.Get("apns-channel-id") != "Q2hhbm5lbDE=" ||
					gotHeaders.Get("apns-push-type") != "liveactivity" ||
					gotHeaders.Get("apns-expiration") != "0" ||
					gotHeaders.Get("apns-topic") != "" ||
					gotHeaders.Get("apns-collapse-id") != "" {
					t.Fatalf("unexpected broadcast headers: %+v", gotHeaders)
				}
				aps, ok := gotBody["aps"].(map[string]any)
				if !ok || aps["event"] != string(action) {
					t.Fatalf("unexpected broadcast aps payload: %+v", gotBody)
				}
				if !strings.Contains(gotRawBody, `"eventId":9007199254740993`) {
					t.Fatalf("broadcast JSON did not preserve 64-bit integer precision: %s", gotRawBody)
				}
			})
		}
	})

	t.Run("rejects invalid inputs and stops on admission refusal", func(t *testing.T) {
		calls := 0
		client := NewClient(p8, "KID1234567", "TEAM123456", "com.example.live", true, "https://broadcast.test", 1, 1, 1)
		client.httpClients[0].Transport = apnsTestRoundTripper(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		if err := client.SendLiveActivityBroadcastWithAdmission(t.Context(), "chan", &model.LiveActivityRequest{Action: model.LiveActivityActionUpdate}, nil); !errors.Is(err, model.ErrProviderAdmissionCheck) {
			t.Fatalf("nil admit err = %v, want ErrProviderAdmissionCheck", err)
		}
		if err := client.SendLiveActivityBroadcastWithAdmission(t.Context(), "chan", &model.LiveActivityRequest{Action: model.LiveActivityActionStart}, func(context.Context) error { return nil }); !errors.Is(err, model.ErrProviderFailed) {
			t.Fatalf("start action err = %v, want ErrProviderFailed", err)
		}
		if err := client.SendLiveActivityBroadcastWithAdmission(t.Context(), "chan", &model.LiveActivityRequest{
			Action:  model.LiveActivityActionUpdate,
			Private: &model.PrivateLiveActivityIdentity{OwnershipVersion: 1},
		}, func(context.Context) error { return nil }); !errors.Is(err, model.ErrProviderFailed) {
			t.Fatalf("private identity err = %v, want ErrProviderFailed", err)
		}
		if err := client.SendLiveActivityBroadcastWithAdmission(t.Context(), "chan", &model.LiveActivityRequest{
			Action: model.LiveActivityActionUpdate,
		}, func(context.Context) error { return model.ErrProviderAdmission }); !errors.Is(err, model.ErrProviderAdmission) {
			t.Fatalf("admission refusal err = %v, want ErrProviderAdmission", err)
		}
		if calls != 0 {
			t.Fatalf("HTTP calls = %d, want 0", calls)
		}
	})
}

func TestAPNsSerializedLimitsAndProviderDiagnostics(t *testing.T) {
	client := NewClient(nil, "key", "team", "test.bundle", false, "https://test.invalid", 1, 1, 1)
	client.cachedJWT = "synthetic"
	client.jwtExpiry = time.Now().Add(time.Hour)
	var status, calls int
	var body string
	var sent int
	client.httpClients[0].Transport = apnsTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		calls++
		sent = int(req.ContentLength)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	admit := func(context.Context) error { return nil }
	payload := &model.NotificationPayload{Title: "x", CollapseID: strings.Repeat("é", 32)}
	status = http.StatusOK
	send := func() error { return client.SendWithAdmission(t.Context(), "token", payload, admit) }
	if err := send(); err != nil {
		t.Fatal(err)
	}
	payload.Title += strings.Repeat("x", 4096-sent)
	if err := send(); err != nil || sent != 4096 {
		t.Fatalf("at limit: bytes=%d error=%v", sent, err)
	}
	payload.Title += "x"
	if err := send(); !errors.Is(err, model.ErrProviderPayloadTooLarge) || calls != 2 {
		t.Fatalf("oversized: calls=%d error=%v", calls, err)
	}
	payload.Title = "ok"
	payload.CollapseID += "x"
	if err := send(); !errors.Is(err, model.ErrProviderBadCollapseID) || calls != 2 {
		t.Fatalf("oversized collapse ID: calls=%d error=%v", calls, err)
	}
	payload.CollapseID = ""
	for _, tc := range []struct {
		status int
		reason string
		want   error
	}{
		{400, "BadCollapseId", model.ErrProviderBadCollapseID},
		{400, "DeviceTokenNotForTopic", model.ErrProviderRegistrationMismatch},
		{413, "PayloadTooLarge", model.ErrProviderPayloadTooLarge},
	} {
		status = tc.status
		body = fmt.Sprintf(`{"reason":%q}`, tc.reason)
		if err := send(); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.reason, err)
		}
	}
	status = http.StatusTooManyRequests
	body = `{"reason":"TooManyProviderTokenUpdates"}`
	beforeCalls, before := calls, time.Now()
	var retry *model.ProviderRetryAfter
	if err := send(); !errors.As(err, &retry) || retry.Time.Before(before.Add(20*time.Minute)) || calls != beforeCalls+1 || client.cachedJWT != "synthetic" {
		t.Fatalf("token throttle: calls=%d, error=%v", calls-beforeCalls, err)
	}
	status = http.StatusGone
	for _, tc := range []struct {
		offset time.Duration
		valid  bool
	}{{-time.Minute, true}, {100 * time.Millisecond, true}, {time.Hour, false}} {
		before := time.Now()
		ts := before.Add(tc.offset).UnixMilli()
		body = fmt.Sprintf(`{"reason":"Unregistered","timestamp":%d}`, ts)
		err := send()
		var invalid *model.TokenInvalidSince
		if errors.As(err, &invalid) != tc.valid {
			t.Fatalf("410 offset %s: %v", tc.offset, err)
		}
		if invalid != nil && ((tc.offset < 0 && invalid.Time.UnixMilli() != ts) || (tc.offset > 0 && invalid.Time.After(time.Now().Add(-maxInvalidationClockSkew)))) {
			t.Fatalf("unsafe cutoff %v for offset %s", invalid.Time, tc.offset)
		}
	}
}
