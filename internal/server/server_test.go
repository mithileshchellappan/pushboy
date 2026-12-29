package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mithileshchellappan/pushboy/internal/model"
	"github.com/mithileshchellappan/pushboy/internal/pipeline"
	"github.com/mithileshchellappan/pushboy/internal/storage"
)

func TestRouterRequiresTenantKeyForEveryDataRoute(t *testing.T) {
	router := New(nil, nil, nil, nil).setupRouter()
	parameter := regexp.MustCompile(`\{[^}]+\}`)
	routes := 0
	if err := chi.Walk(router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(pattern, "/v1/") {
			return fmt.Errorf("unexpected route: %s %s", method, pattern)
		}
		if method == http.MethodGet && pattern == "/v1/ping" {
			return nil
		}
		routes++
		path := parameter.ReplaceAllString(pattern, "32a9bc2e-22fa-4a69-9a67-a3a198984ccb")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
		if response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") != "Bearer" {
			return fmt.Errorf("%s %s without a key = %d, want 401 with Bearer challenge", method, path, response.Code)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if routes == 0 {
		t.Fatal("no tenant data routes are mounted")
	}

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if response.Code != http.StatusOK || response.Body.String() != "pong" {
		t.Fatalf("GET /v1/ping = %d %q, want 200 pong", response.Code, response.Body.String())
	}
}

func newTenantJobQueue(size int) *pipeline.TenantPipeline[model.JobItem] {
	return pipeline.NewTenantPipeline(size, 1, func(job model.JobItem) uuid.UUID {
		return job.TenantID
	}, nil)
}

type notificationRequestStore struct {
	tenantStore
	job storage.PublishJob
}

func (*notificationRequestStore) AuthenticateServerKey(context.Context, string) (storage.ServerKeyAccess, error) {
	return storage.ServerKeyAccess{TenantID: uuid.New(), Scopes: []string{"send"}}, nil
}

func (s *notificationRequestStore) CreateTenantUserJob(_ context.Context, _ uuid.UUID, userID uuid.UUID, payload *model.NotificationPayload, schedule storage.PushSchedule) (*storage.PublishJob, error) {
	s.job = storage.PublishJob{ID: uuid.NewString(), UserID: userID.String(), Payload: payload, ScheduledAt: schedule.ScheduledAt, ExpiresAt: schedule.ExpiresAt}
	return &s.job, nil
}

func (s *notificationRequestStore) CreateTenantTopicJob(_ context.Context, _ uuid.UUID, topicID string, payload *model.NotificationPayload, schedule storage.PushSchedule) (*storage.PublishJob, error) {
	s.job = storage.PublishJob{ID: uuid.NewString(), TopicID: topicID, Payload: payload, ScheduledAt: schedule.ScheduledAt, ExpiresAt: schedule.ExpiresAt}
	return &s.job, nil
}

func TestNotificationRequestJSON(t *testing.T) {
	future := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	expiry := future.Add(time.Hour)
	scheduled := `{"title":"Sale","scheduled_at":"` + future.Format(time.RFC3339) + `","expires_at":"` + expiry.Format(time.RFC3339) + `","ttl":120,"badge":null,"data":{"scheduledAt":"app value","SCHEDULED_AT":"another value"}}`
	atLimit := scheduled + strings.Repeat(" ", (16<<10)-len(scheduled))
	userID := uuid.NewString()
	for _, route := range []struct {
		path, userID, topicID string
	}{
		{path: "/v1/users/" + userID + "/send", userID: userID},
		{path: "/v1/topics/promo/publish", topicID: "promo"},
	} {
		t.Run(route.path, func(t *testing.T) {
			store := &notificationRequestStore{}
			srv := New(store, newTenantJobQueue(1), nil, nil)
			wakes := 0
			srv.OnPushScheduled = func() { wakes++ }
			router := srv.setupRouter()
			request := func(body string) *httptest.ResponseRecorder {
				store.job = storage.PublishJob{}
				req := httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer test-key")
				res := httptest.NewRecorder()
				router.ServeHTTP(res, req)
				return res
			}
			for _, tc := range []struct {
				name, body, message string
			}{
				{"camelCase schedule", `{"title":"Sale","scheduledAt":"` + future.Format(time.RFC3339) + `"}`, "Bad request"},
				{"uppercase schedule", `{"title":"Sale","SCHEDULED_AT":"` + future.Format(time.RFC3339) + `"}`, "Bad request"},
				{"duplicate schedule", `{"title":"Sale","scheduled_at":null,"scheduled_at":"` + future.Format(time.RFC3339) + `"}`, "Bad request"},
				{"duplicate title", `{"title":"Sale","title":"Sale"}`, "Bad request"},
				{"unknown field", `{"title":"Sale","imageUrl":"https://example.com/image.jpg"}`, "Bad request"},
				{"second object", scheduled + `{}`, "Bad request"},
				{"trailing malformed JSON", scheduled + `{`, "Bad request"},
				{"over byte limit", atLimit + " ", "Bad request"},
				{"empty schedule", `{"title":"Sale","scheduled_at":""}`, "invalid scheduled_at format"},
				{"null schedule", `{"title":"Sale","scheduled_at":null}`, "invalid scheduled_at format"},
				{"invalid schedule", `{"title":"Sale","scheduled_at":"tomorrow"}`, "invalid scheduled_at format"},
				{"offset hour out of range", `{"title":"Sale","scheduled_at":"2035-01-02T03:04:05+24:00"}`, "invalid scheduled_at format"},
				{"offset minute out of range", `{"title":"Sale","scheduled_at":"2035-01-02T03:04:05-01:60"}`, "invalid scheduled_at format"},
				{"NUL in data key", `{"title":"x","data":{"a\u0000b":"value"}}`, "Bad request"},
				{"NUL in data value", `{"title":"x","data":{"key":"a\u0000b"}}`, "Bad request"},
				{"NUL in title", `{"title":"a\u0000b"}`, "Bad request"},
				{"past schedule", `{"title":"Sale","scheduled_at":"2000-01-01T00:00:00Z"}`, "scheduled_at must be in the future"},
				{"null expiry", `{"title":"Sale","expires_at":null}`, "invalid expires_at format"},
				{"invalid expiry", `{"title":"Sale","expires_at":"2035-01-02T03:04:05+24:00"}`, "invalid expires_at format"},
				{"past expiry", `{"title":"Sale","expires_at":"2000-01-01T00:00:00Z"}`, "expires_at must be in the future"},
				{"expiry before schedule", `{"title":"Sale","scheduled_at":"2035-01-02T03:00:00Z","expires_at":"2035-01-02T03:30:00+01:00"}`, "expires_at must be after scheduled_at"},
				{"expiry at schedule", `{"title":"Sale","scheduled_at":"2035-01-02T03:00:00Z","expires_at":"2035-01-02T04:00:00+01:00"}`, "expires_at must be after scheduled_at"},
				{"long collapse key", `{"title":"Sale","collapse_id":"` + strings.Repeat("é", 33) + `"}`, "collapse_id exceeds 64 bytes"},
				{"unsupported OS", `{"title":"Sale","os":"apns"}`, "Invalid push target"},
				{"unsupported provider", `{"title":"Sale","provider":"ios"}`, "Invalid push target"},
				{"empty provider", `{"title":"Sale","provider":""}`, "Invalid push target"},
				{"empty OS", `{"title":"Sale","os":""}`, "Invalid push target"},
				{"APNs on Android", `{"title":"Sale","provider":"apns","os":"android"}`, "Invalid push target"},
				{"reserved notification ID", `{"title":"Sale","data":{"notification_id":"client value"}}`, "data.notification_id is reserved"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					res := request(tc.body)
					if res.Code != http.StatusBadRequest || !strings.HasPrefix(res.Body.String(), tc.message) || store.job.ID != "" {
						t.Fatalf("got %d %q and job ID %q, want 400 with %q and no job", res.Code, res.Body.String(), store.job.ID, tc.message)
					}
				})
			}
			for _, target := range []string{`"os":"ios"`, `"os":"android"`, `"provider":"apns"`, `"provider":"fcm"`, `"os":"ios","provider":"fcm"`, `"os":"ios","provider":"apns"`, `"os":"android","provider":"fcm"`} {
				if res := request(`{"title":"Sale",` + target + `}`); res.Code != http.StatusAccepted {
					t.Fatalf("target %s returned %d %q", target, res.Code, res.Body)
				}
			}
			for _, body := range []string{`{"title":"Sale"}`, `{"title":"Sale","data":{"literal":"\\u0000"}}`} {
				res := request(body)
				if res.Code != http.StatusAccepted || store.job.ID == "" || store.job.ScheduledAt != nil || store.job.ExpiresAt != nil || wakes != 0 {
					t.Fatalf("got %d %q and job %+v, want an immediate job when scheduled_at is omitted", res.Code, res.Body.String(), store.job)
				}
			}
			res := request(`{"title":"Sale","expires_at":"` + expiry.Format(time.RFC3339) + `"}`)
			if res.Code != http.StatusAccepted || store.job.ScheduledAt != nil || store.job.ExpiresAt == nil || !store.job.ExpiresAt.Equal(expiry) || wakes != 0 {
				t.Fatalf("got %d %q and job %+v, want an immediate job with a deadline", res.Code, res.Body.String(), store.job)
			}
			res = request(atLimit)
			job := store.job
			if res.Code != http.StatusAccepted || job.UserID != route.userID || job.TopicID != route.topicID ||
				job.ScheduledAt == nil || !job.ScheduledAt.Equal(future) || job.ExpiresAt == nil || !job.ExpiresAt.Equal(expiry) ||
				wakes != 1 || job.Payload.TTL != 120 || job.Payload.Badge != nil ||
				job.Payload.Data["scheduledAt"] != "app value" || job.Payload.Data["SCHEDULED_AT"] != "another value" {
				t.Fatalf("got %d %q and job %+v, want a scheduled job with custom data", res.Code, res.Body.String(), job)
			}
		})
	}
}

func TestNewHTTPServerConfiguresTimeouts(t *testing.T) {
	srv := New(nil, nil, nil, nil).newHTTPServer("127.0.0.1:8080")

	if srv.Addr != "127.0.0.1:8080" || srv.Handler == nil {
		t.Fatalf("unexpected server config: addr=%q handler=%v", srv.Addr, srv.Handler)
	}
	if srv.ReadHeaderTimeout != httpReadHeaderTimeout ||
		srv.ReadTimeout != httpReadTimeout ||
		srv.WriteTimeout != httpWriteTimeout ||
		srv.IdleTimeout != httpIdleTimeout {
		t.Fatalf("unexpected HTTP timeouts: readHeader=%v read=%v write=%v idle=%v",
			srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}

func TestServerShutdownBeforeStart(t *testing.T) {
	srv := New(nil, nil, nil, nil)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown before Start returned %v, want nil", err)
	}
	if err := srv.Start("127.0.0.1:0"); !errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("Start after Shutdown returned %v, want %v", err, http.ErrServerClosed)
	}
}

func TestServerStartAndShutdownConcurrently(t *testing.T) {
	srv := New(nil, nil, nil, nil)
	done := make(chan error, 1)
	go func() {
		done <- srv.Start("127.0.0.1:0")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned %v, want nil", err)
	}

	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Start returned %v, want %v", err, http.ErrServerClosed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after Shutdown")
	}
}
