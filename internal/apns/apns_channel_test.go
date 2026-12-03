package apns

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mithileshchellappan/pushboy/internal/model"
)

func TestCreateLiveActivityChannelUsesNoStorage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/1/apps/com.example.app/channels" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["message-storage-policy"] != float64(0) {
			t.Fatalf("message-storage-policy = %#v, want 0", body["message-storage-policy"])
		}
		if body["push-type"] != "LiveActivity" {
			t.Fatalf("push-type = %#v, want LiveActivity", body["push-type"])
		}
		w.Header().Set("apns-channel-id", "channel-1")
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	client := testChannelClient(server)
	channelID, err := client.CreateLiveActivityChannel(context.Background())
	if err != nil {
		t.Fatalf("CreateLiveActivityChannel error = %v", err)
	}
	if channelID != "channel-1" {
		t.Fatalf("channelID = %q, want channel-1", channelID)
	}
}

func TestCreateLiveActivityChannelIsOneShot(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := testChannelClient(server)
	client.maxRetries = 3
	if _, err := client.CreateLiveActivityChannel(context.Background()); err == nil {
		t.Fatal("CreateLiveActivityChannel error = nil, want APNs failure")
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want one-shot channel creation", attempts.Load())
	}
}

func TestDeleteLiveActivityChannelAPNsResponses(t *testing.T) {
	for _, tc := range []struct {
		status       int
		reason       string
		wantSuccess  bool
		wantRejected bool
		wantAuth     bool
	}{
		{http.StatusBadRequest, "ChannelNotRegistered", true, false, false},
		{http.StatusGone, "ChannelNotRegistered", false, false, false},
		{http.StatusInternalServerError, "ChannelNotRegistered", false, false, false},
		{http.StatusBadRequest, "FeatureNotEnabled", true, false, false},
		{http.StatusInternalServerError, "FeatureNotEnabled", false, false, false},
		{http.StatusForbidden, "InvalidProviderToken", false, true, true},
	} {
		t.Run(http.StatusText(tc.status)+" "+tc.reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Errorf("method = %s, want DELETE", r.Method)
				}
				if r.URL.Path != "/1/apps/com.example.app/channels" {
					t.Errorf("path = %q", r.URL.Path)
				}
				if got := r.Header.Get("apns-channel-id"); got != "channel-1" {
					t.Errorf("apns-channel-id = %q, want channel-1", got)
				}
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"reason": tc.reason, "debug": "raw-provider-response"})
			}))
			defer server.Close()

			client := testChannelClient(server)
			err := client.DeleteLiveActivityChannel(t.Context(), "channel-1")
			if (err == nil) != tc.wantSuccess {
				t.Fatalf("DeleteLiveActivityChannel error = %v, want success %t", err, tc.wantSuccess)
			}
			if errors.Is(err, ErrChannelRequestRejected) != tc.wantRejected {
				t.Fatalf("DeleteLiveActivityChannel error = %v, want definite rejection %t", err, tc.wantRejected)
			}
			if errors.Is(err, model.ErrProviderAuthorization) != tc.wantAuth {
				t.Fatalf("DeleteLiveActivityChannel error = %v, want authorization failure %t", err, tc.wantAuth)
			}
			if err != nil && strings.Contains(err.Error(), "raw-provider-response") {
				t.Fatalf("DeleteLiveActivityChannel error includes raw provider response: %v", err)
			}
		})
	}
}

func testChannelClient(server *httptest.Server) *Client {
	return &Client{
		httpClients:               []*http.Client{server.Client()},
		bundleID:                  "com.example.app",
		endpoint:                  server.URL,
		channelManagementEndpoint: server.URL,
		cachedJWT:                 "jwt",
		jwtExpiry:                 time.Now().Add(time.Hour),
		maxRetries:                1,
	}
}

type refusedChannelTransport struct {
	previousConnection bool
	wrapped            bool
}

func (t refusedChannelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.previousConnection {
		httptrace.ContextClientTrace(req.Context()).GotConn(httptrace.GotConnInfo{Reused: true})
	}
	dialErr := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	if t.wrapped {
		return nil, fmt.Errorf("transport: %w", dialErr)
	}
	return nil, dialErr
}

func TestCreateChannelRefusalAfterTransportRetryIsAmbiguous(t *testing.T) {
	for _, tc := range []struct {
		name               string
		previousConnection bool
		wrapped            bool
		wantRejected       bool
	}{
		{"first dial refused", false, false, true},
		{"wrapped transport error", false, true, false},
		{"dial refused after prior connection", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(nil, "", "", "com.example.app", false, "", 1, 1, 0)
			client.cachedJWT = "synthetic"
			client.jwtExpiry = time.Now().Add(time.Hour)
			client.httpClients[0].Transport = refusedChannelTransport{previousConnection: tc.previousConnection, wrapped: tc.wrapped}
			_, err := client.CreateLiveActivityChannel(context.Background())
			if err == nil || errors.Is(err, ErrChannelRequestRejected) != tc.wantRejected {
				t.Fatalf("create error = %v, want definitive rejection %t", err, tc.wantRejected)
			}
		})
	}
}
